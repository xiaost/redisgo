package redisgo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestClientPoolLifecycleAndStats(t *testing.T) {
	var now time.Duration
	ctx := context.Background()
	cli, err := Open("",
		WithDialer(func(ctx context.Context) (*Conn, error) {
			return NewConn(&FakeConn{reply: []byte("+OK\r\n")}, WithReadTimeout(0), WithWriteTimeout(0))
		}),
		WithMaxIdle(1), WithMaxActive(2),
		WithMaxIdleTime(time.Second), WithMaxConnTime(2*time.Second),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	cli.clock = func() time.Duration { return now }

	// Hold 2 connections concurrently via WithConn; a 3rd times out.
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	var wg sync.WaitGroup
	var conn0 *Conn
	var mu sync.Mutex
	for i := range 2 {
		wg.Go(func() {
			err := cli.WithConn(ctx, func(c *Conn) error {
				if i == 0 {
					mu.Lock()
					conn0 = c
					mu.Unlock()
				}
				ready <- struct{}{}
				<-release
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	<-ready
	<-ready

	if st := cli.Stats(); st.Open != 2 || st.InUse != 2 || st.Idle != 0 {
		t.Fatalf("unexpected stats while 2 active: %+v", st)
	}
	tctx, cancel := context.WithTimeout(ctx, 15*time.Millisecond)
	err = cli.Exec(tctx, "PING")
	cancel()
	if err != context.DeadlineExceeded {
		t.Fatalf("expect DeadlineExceeded waiting for slot, got %v", err)
	}

	// Client.Dial must NOT block on MaxActive slots!
	dedicated, err := cli.Dial(ctx, WithReadTimeout(0))
	if err != nil {
		t.Fatalf("Client.Dial should not consume MaxActive slot: %v", err)
	}
	dedicated.Close()

	close(release)
	wg.Wait()

	// MaxIdle=1 keeps 1 idle and closes the second.
	if st := cli.Stats(); st.Open != 1 || st.InUse != 0 || st.Idle != 1 {
		t.Fatalf("unexpected stats after release: %+v", st)
	}

	// Expire idle conn via maxIdleTime.
	now += 2 * time.Second
	var reused *Conn
	if err := cli.WithConn(ctx, func(c *Conn) error {
		reused = c
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if reused == conn0 {
		t.Fatal("expired idle conn should have been closed and replaced")
	}

	// Expire conn lifetime via maxConnTime on put.
	now += 3 * time.Second
	if err := cli.WithConn(ctx, func(c *Conn) error { return nil }); err != nil {
		t.Fatal(err)
	}
	// Dialed just now? Wait: reused was dialed at now=2s, then now became 5s (>2s lifetime),
	// so get closed it and dialed a fresh one at 5s. Advance again inside WithConn:
	if err := cli.WithConn(ctx, func(c *Conn) error {
		now += 3 * time.Second
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st := cli.Stats()
	if st.Open != 0 || st.Idle != 0 {
		t.Fatalf("conn exceeding maxConnTime should be closed on put: %+v", st)
	}
	if st.Dials != 4 || st.WaitCount != 1 || st.WaitDuration <= 0 ||
		st.MaxIdleClosed != 1 || st.MaxIdleTimeClosed != 2 || st.MaxConnTimeClosed != 1 {
		t.Fatalf("unexpected totals: %+v", st)
	}
}

func TestClientHealthCheck(t *testing.T) {
	var now time.Duration
	dials := 0
	cli, err := Open("",
		WithDialer(func(ctx context.Context) (*Conn, error) {
			dials++
			if dials == 1 {
				// First conn responds to initial Exec, then fails PING health check (EOF).
				return newTestConn("+OK\r\n", 0), nil
			}
			return newTestConn("+PONG\r\n+OK\r\n", 0), nil
		}),
		WithMaxIdle(1),
		WithHealthCheck(5*time.Second),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	cli.clock = func() time.Duration { return now }
	ctx := context.Background()

	if err := cli.Exec(ctx, "SET", "k", "v"); err != nil {
		t.Fatal(err)
	}
	if dials != 1 {
		t.Fatalf("expect 1 dial, got %d", dials)
	}
	// Advance past healthCheck interval: conn 1 fails PING -> replaced with conn 2.
	now += 6 * time.Second
	if s, err := cli.String(ctx, "PING"); err != nil || s != "PONG" {
		t.Fatalf("expect healthy redial, got %q %v", s, err)
	}
	if dials != 2 {
		t.Fatalf("expect 2 dials after failed health check, got %d", dials)
	}
	// Within healthCheck interval: no PING probe is sent, directly consumes "+OK\r\n".
	now += 1 * time.Second
	if err := cli.Exec(ctx, "SET", "k2", "v2"); err != nil {
		t.Fatalf("unexpected health probe inside interval: %v", err)
	}
	if dials != 2 {
		t.Fatalf("expect still 2 dials, got %d", dials)
	}
}

func TestClientEndDoesNotMisattributeUnrelatedDeadlineError(t *testing.T) {
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return NewConn(&FakeConn{reply: []byte("+OK\r\n")}, WithReadTimeout(0), WithWriteTimeout(0))
	}), WithMaxIdle(1))
	defer cli.Close()

	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()

	// Unrelated external os.ErrDeadlineExceeded returned by fn when Redis conn is healthy
	// must NOT be rewritten to context.DeadlineExceeded.
	extErr := os.ErrDeadlineExceeded
	err := cli.WithConn(ctx, func(c *Conn) error {
		if err := c.Exec(ctx, "PING"); err != nil {
			return err
		}
		return extErr
	})
	if err != extErr || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unrelated os.ErrDeadlineExceeded was misattributed: %v", err)
	}
	if st := cli.Stats(); st.Idle != 1 {
		t.Fatalf("healthy conn should be pooled: %+v", st)
	}
}

func TestClientExecMethodsAndSessionIsolation(t *testing.T) {
	const resp = "+OK\r\n$5\r\nhello\r\n$5\r\nworld\r\n:42\r\n*2\r\n$1\r\na\r\n$-1\r\n-ERR boom\r\n"
	dials := 0
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		dials++
		return newTestConn(resp, 3), nil
	}))
	defer cli.Close()
	ctx := context.Background()

	if err := cli.Exec(ctx, "SET", "k", "hello"); err != nil {
		t.Fatal(err)
	}
	if b, err := cli.Bytes(ctx, "GET", "k"); err != nil || string(b) != "hello" {
		t.Fatal(string(b), err)
	}
	if s, err := cli.String(ctx, "GET", "k"); err != nil || s != "world" {
		t.Fatal(s, err)
	}
	if n, err := cli.Int64(ctx, "INCR", "n"); err != nil || n != 42 {
		t.Fatal(n, err)
	}
	if bb, err := cli.BytesSlice(ctx, "MGET", "a", "b"); err != nil || len(bb) != 2 || string(bb[0]) != "a" || bb[1] != nil {
		t.Fatal(bb, err)
	}
	_, err := cli.Bytes(ctx, "GET", "k")
	var re RedisError
	if !errors.As(err, &re) || re.Error() != "ERR boom" {
		t.Fatalf("expect RedisError, got %v", err)
	}
	if dials != 1 || cli.Stats().Idle != 1 {
		t.Fatalf("dials=%d stats=%+v", dials, cli.Stats())
	}
	// Stream exhausted -> conn closed and removed from pool.
	if err := cli.Exec(ctx, "PING"); err != io.EOF {
		t.Fatalf("expect io.EOF, got %v", err)
	}
	if st := cli.Stats(); st.Idle != 0 || st.Open != 0 {
		t.Fatalf("failed conn kept: %+v", st)
	}

	// SELECT marks stateChanged -> conn closed instead of pooled.
	cli2, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return NewConn(&FakeConn{reply: []byte("+OK\r\n")}, WithReadTimeout(0), WithWriteTimeout(0))
	}))
	defer cli2.Close()
	if err := cli2.WithConn(ctx, func(conn *Conn) error { return conn.Exec(ctx, "SELECT", 2) }); err != nil {
		t.Fatal(err)
	}
	if st := cli2.Stats(); st.Idle != 0 || st.Open != 0 {
		t.Fatalf("session-changed conn should not be pooled: %+v", st)
	}
}

func TestClientSessionCommands(t *testing.T) {
	// A command that changes the state of its connection would do nothing
	// in a call that runs one command, since the next may use another
	// connection: it is refused, with what to use instead.
	var conns []*captureWriteConn
	reply := "+OK\r\n"
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		cw := &captureWriteConn{FakeConn: FakeConn{reply: []byte(reply)}}
		conns = append(conns, cw)
		return NewConn(cw, WithReadTimeout(0), WithWriteTimeout(0))
	}))
	defer cli.Close()
	ctx := context.Background()
	for _, tc := range []struct {
		cmd  string
		args []any
		use  string
	}{
		{"SELECT", []any{1}, "WithDB or WithConn"},
		{"select", []any{"1"}, "WithDB or WithConn"},
		{"AUTH", []any{"user", "password"}, "WithPassword, WithUsername, or WithConn"},
		{"CLIENT", []any{"SETNAME", "worker"}, "WithClientName or WithConn"},
		{"CLIENT", []any{[]string{"setname", "worker"}}, "WithClientName or WithConn"},
		{"CLIENT", []any{"TRACKING", "ON"}, "WithConn"},
		{"CLIENT", []any{"NO-EVICT", "ON"}, "WithConn"},
		{"CLIENT", []any{"NO-TOUCH", "ON"}, "WithConn"},
		{"CLIENT", []any{"SETINFO", "LIB-NAME", "x"}, "WithConn"},
		{"CLIENT", []any{"CACHING", "YES"}, "WithConn"},
		{"MULTI", nil, "Tx"},
		{"WATCH", []any{"k1", "k2"}, "Watch"},
		{"HELLO", []any{2, "AUTH", "user", "password"}, "WithPassword, WithUsername, WithClientName, or WithConn"},
		{"hello", []any{"2", "SETNAME", "worker"}, "WithPassword, WithUsername, WithClientName, or WithConn"},
		{"HELLO", []any{2.0, "SETNAME", "worker"}, "WithPassword, WithUsername, WithClientName, or WithConn"},
		{"HELLO", []any{"AUTH", "user", "password"}, "WithPassword, WithUsername, WithClientName, or WithConn"},
		{"READONLY", nil, "WithConn"},
		{"READWRITE", nil, "WithConn"},
		{"ASKING", nil, "WithConn"},
		{"RESET", nil, "WithConn"},
		{"QUIT", nil, "WithConn"},
		{"SCRIPT", []any{"DEBUG", "YES"}, "WithConn"},
	} {
		err := cli.Exec(ctx, tc.cmd, tc.args...)
		want := "redisgo: command changes one pooled connection only: " + strings.ToUpper(tc.cmd) + ": use " + tc.use
		if !errors.Is(err, ErrSessionCommand) || err.Error() != want {
			t.Errorf("%s %v: got %v, want %q", tc.cmd, tc.args, err, want)
		}
	}
	// By every method that runs one command.
	var s string
	sc := NewScript("return 1")
	for name, call := range map[string]func() error{
		"OK":          func() error { _, err := cli.OK(ctx, "SELECT", 1); return err },
		"String":      func() error { _, err := cli.String(ctx, "SELECT", 1); return err },
		"Bytes":       func() error { _, err := cli.Bytes(ctx, "SELECT", 1); return err },
		"AppendBytes": func() error { _, err := cli.AppendBytes(ctx, nil, "SELECT", 1); return err },
		"Int":         func() error { _, err := cli.Int(ctx, "SELECT", 1); return err },
		"Int64":       func() error { _, err := cli.Int64(ctx, "SELECT", 1); return err },
		"Float64":     func() error { _, err := cli.Float64(ctx, "SELECT", 1); return err },
		"Bool":        func() error { _, err := cli.Bool(ctx, "SELECT", 1); return err },
		"Strings":     func() error { _, err := cli.Strings(ctx, "SELECT", 1); return err },
		"BytesSlice":  func() error { _, err := cli.BytesSlice(ctx, "SELECT", 1); return err },
		"StringMap":   func() error { _, err := cli.StringMap(ctx, "SELECT", 1); return err },
		"ScanPage":    func() error { _, _, err := cli.ScanPage(ctx, "SELECT", 1); return err },
		"Run":         func() error { return cli.Run(ctx, Cmd("MULTI")) },
		"Scan":        func() error { return cli.Scan(ctx, Cmd("WATCH", "k"), &s) },
		"WithReply": func() error {
			return cli.WithReply(ctx, Cmd("SELECT", 1), func(*Reply) error { t.Error("called for a refused command"); return nil })
		},
	} {
		if err := call(); !errors.Is(err, ErrSessionCommand) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	// Nothing of them was sent, so the one connection they were refused on
	// is as it was, and pooled. A pub/sub command is refused as on a Conn,
	// as is a protocol that this package does not read.
	if err := cli.Exec(ctx, "SUBSCRIBE", "ch"); !errors.Is(err, ErrPushMode) {
		t.Fatalf("SUBSCRIBE: got %v", err)
	}
	for _, ver := range []any{3, "3", int64(4), 3.0, true, uint8(1)} {
		if err := cli.Exec(ctx, "HELLO", ver, "AUTH", "user", "password"); !errors.Is(err, ErrInvalidArgType) ||
			!strings.HasSuffix(err.Error(), "HELLO takes 2 here: this package reads RESP2 only") {
			t.Fatalf("HELLO %v: got %v", ver, err)
		}
	}
	// Nor is a protocol that a map holds, in which it may not come first.
	if err := cli.Exec(ctx, "HELLO", map[string]string{"3": "SETNAME"}, "name"); !errors.Is(err, ErrInvalidArgType) ||
		!strings.HasSuffix(err.Error(), "a map has no order: pass its keys and values in a []any") {
		t.Fatalf("HELLO with a map: got %v", err)
	}
	if st := cli.Stats(); len(conns) != 1 || conns[0].buf.Len() != 0 || st.Idle != 1 || st.Open != 1 {
		t.Fatalf("expect one conn, pooled, with nothing sent: %d dials, %q, %+v", len(conns), conns[0].buf.String(), st)
	}
	// What ends a state that cannot be there, or only asks, is sent for
	// Redis to answer.
	for _, tc := range [][]any{
		{"SET", "k", "v"}, {"UNWATCH"}, {"DISCARD"}, {"EXEC"}, {"SCRIPT", "FLUSH"}, {"SELECTED"},
		{"HELLO"}, {"HELLO", 2}, {"hello", "2"}, {"HELLO", 2.0}, {"HELLO", "x"}, {"HELLO", 2.5},
		// CLIENT subcommands that are not about the connection they run on,
		// and CLIENT alone, which is an error of Redis's.
		{"CLIENT", "ID"}, {"CLIENT", "INFO"}, {"CLIENT", "LIST"}, {"CLIENT", "GETNAME"}, {"CLIENT", "GETREDIR"},
		{"CLIENT", "TRACKINGINFO"}, {"CLIENT", "PAUSE", 10}, {"CLIENT", "UNPAUSE"},
		{"CLIENT", "unblock", 7}, {"CLIENT", "HELP"}, {"CLIENT", "REPLY", "ON"}, {"CLIENT"},
	} {
		if err := cli.Exec(ctx, tc[0].(string), tc[1:]...); err != nil {
			t.Fatalf("%v: %v", tc, err)
		}
	}
	if st := cli.Stats(); len(conns) != 1 || st.Idle != 1 || st.Open != 1 {
		t.Fatalf("expect no dial and the conn pooled, got %d dials, %+v", len(conns), st)
	}
	// CLIENT KILL may be of the connection it runs on, which is closed.
	if err := cli.Exec(ctx, "CLIENT", "KILL", "ID", 7); err != nil {
		t.Fatal(err)
	}
	if st := cli.Stats(); st.Idle != 0 || st.Open != 0 {
		t.Fatalf("expect the conn that ran CLIENT KILL closed: %+v", st)
	}
	reply = tstr(sc.Hash())
	if err := cli.LoadScript(ctx, sc); err != nil {
		t.Fatal(err)
	}
	reply = "+OK\r\n"

	// On a connection held for more than one command they work, and it is
	// closed afterwards instead of pooled.
	for name, call := range map[string]func() error{
		"WithConn": func() error {
			return cli.WithConn(ctx, func(conn *Conn) error {
				if err := conn.Exec(ctx, "SELECT", 1); err != nil {
					return err
				}
				return conn.Exec(ctx, "CLIENT", "SETNAME", "worker")
			})
		},
		"Pipeline": func() error {
			return cli.Pipeline(ctx, func(p *Pipeline) error {
				p.Send("SELECT", 1)
				p.Send("SET", "k", "v")
				return nil
			})
		},
		"WithConn Send": func() error {
			return cli.WithConn(ctx, func(conn *Conn) error {
				if err := conn.Send(ctx, "AUTH", "password"); err != nil {
					return err
				}
				return conn.Flush(ctx)
			})
		},
	} {
		if err := call(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if st := cli.Stats(); st.Idle != 0 || st.Open != 0 {
			t.Fatalf("%s: the conn should be closed, not pooled: %+v", name, st)
		}
	}
	// A call that runs one command on a connection that was held before,
	// and pooled since, refuses them again.
	if err := cli.WithConn(ctx, func(conn *Conn) error { return conn.Exec(ctx, "GET", "k") }); err != nil {
		t.Fatal(err)
	}
	dials := len(conns)
	for range 3 {
		if err := cli.Exec(ctx, "SELECT", 1); !errors.Is(err, ErrSessionCommand) {
			t.Fatalf("after WithConn: got %v", err)
		}
		if err := cli.Exec(ctx, "RESET"); !errors.Is(err, ErrSessionCommand) {
			t.Fatalf("after WithConn: got %v", err)
		}
	}
	if st := cli.Stats(); len(conns) != dials || st.Idle != 1 || st.Open != 1 {
		t.Fatalf("expect the conn of a refused command pooled: %d dials, %+v", len(conns)-dials, st)
	}
	if err := cli.Exec(ctx, "SET", "k", "v"); err != nil {
		t.Fatal(err)
	}

	// A Tx and a Watch send MULTI and WATCH themselves.
	txc, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return newTestConn("+OK\r\n+OK\r\n+QUEUED\r\n*1\r\n+OK\r\n+OK\r\n+QUEUED\r\n*1\r\n+OK\r\n", 0), nil
	}))
	defer txc.Close()
	if err := txc.Watch(ctx, []string{"k"}, func(conn *Conn) error {
		return conn.Tx(ctx, func(tx *Tx) error { tx.Send("SET", "k", "v"); return nil })
	}); err != nil {
		t.Fatal(err)
	}
	if err := txc.Tx(ctx, func(tx *Tx) error { tx.Send("SELECT", 1); return nil }); err != nil {
		t.Fatal(err)
	}
	if st := txc.Stats(); st.Idle != 0 || st.Open != 0 {
		t.Fatalf("expect the conn that ran SELECT closed: %+v", st)
	}

	// A Conn of its own is nobody else's: one of Dial, and one of Client.Dial.
	own, err := cli.Dial(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer own.Close()
	for _, tc := range [][]any{{"SELECT", 1}, {"MULTI"}, {"DISCARD"}, {"WATCH", "k"}, {"UNWATCH"}} {
		if err := own.Exec(ctx, tc[0].(string), tc[1:]...); err != nil {
			t.Fatalf("on a Conn: %v: %v", tc, err)
		}
	}
}

func TestClientScanIteratorsPerPageBorrow(t *testing.T) {
	// MaxActive=1 proves ScanKeys releases its connection between pages so
	// nested client.Int64 calls inside the range loop never deadlock!
	resp := tcmd(tstr("5"), tcmd(tstr("k1"))) +
		":10\r\n" +
		tcmd(tstr("0"), tcmd(tstr("k2"))) +
		":20\r\n"
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return newTestConn(resp, 0), nil
	}), WithMaxActive(1), WithMaxIdle(1))
	defer cli.Close()
	ctx := context.Background()

	var sum int64
	for k, err := range cli.ScanKeys(ctx, WithMatch("k*"), WithCount(1)) {
		if err != nil {
			t.Fatal(err)
		}
		v, err := cli.Int64(ctx, "TTL", k)
		if err != nil {
			t.Fatal(err)
		}
		sum += v
	}
	if sum != 30 {
		t.Fatalf("expect sum=30, got %d", sum)
	}
}

func TestClientCloseConcurrentAndNoAlloc(t *testing.T) {
	for range 20 {
		cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
			return NewConn(&FakeConn{reply: []byte("+OK\r\n")}, WithReadTimeout(0), WithWriteTimeout(0))
		}), WithMaxIdle(4))
		ctx := context.Background()
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				for range 100 {
					if err := cli.Exec(ctx, "SET", "k", "v"); err == ErrClosed {
						return
					} else if err != nil {
						t.Error(err)
						return
					}
				}
			})
		}
		if err := cli.Close(); err != nil {
			t.Fatal(err)
		}
		if err := cli.Close(); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		if st := cli.Stats(); st.Idle != 0 || st.Open != 0 {
			t.Fatalf("leaked after Close: %+v", st)
		}
	}

	// Zero-alloc check with Background and timeout ctx.
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return NewConn(&FakeConn{reply: []byte("+OK\r\n")}, WithReadTimeout(0), WithWriteTimeout(0))
	}))
	defer cli.Close()
	dctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	for _, ctx := range []context.Context{context.Background(), dctx} {
		allocs := testing.AllocsPerRun(500, func() {
			if err := cli.Exec(ctx, "SET", "k", "v"); err != nil {
				t.Fatal(err)
			}
		})
		if allocs != 0 {
			t.Fatalf("Client.Exec expect 0 allocs, got %v", allocs)
		}
	}
}

func TestClientWithReplyZeroCopyNoAlloc(t *testing.T) {
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return NewConn(&FakeConn{reply: []byte(tstr("payload-bytes"))}, WithReadTimeout(0), WithWriteTimeout(0))
	}))
	defer cli.Close()
	ctx := context.Background()

	allocs := testing.AllocsPerRun(200, func() {
		var n int
		err := cli.WithReply(ctx, Cmd("GET", "k"), func(r *Reply) error {
			raw, err := r.RawBytes()
			if err != nil {
				return err
			}
			n = len(raw)
			return nil
		})
		if err != nil || n != len("payload-bytes") {
			t.Fatal(n, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("Client.WithReply + RawBytes expect 0 allocs, got %v", allocs)
	}
}

func TestClientDeadlineInterruptsBlockedCommand(t *testing.T) {
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		client, server := net.Pipe()
		go io.Copy(io.Discard, server)
		return NewConn(client)
	}))
	defer cli.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	if err := cli.Exec(ctx, "BLPOP", "k", 0); err != context.DeadlineExceeded {
		t.Fatalf("expect DeadlineExceeded, got %v", err)
	}
	if st := cli.Stats(); st.Open != 0 {
		t.Fatalf("timed-out conn not closed: %+v", st)
	}
}

func TestClientCheckHealthDeadlineDoesNotRedial(t *testing.T) {
	now := 1000 * time.Second
	dials := 0
	cli, err := Open("",
		WithDialer(func(ctx context.Context) (*Conn, error) {
			dials++
			client, server := net.Pipe()
			go func() {
				defer server.Close()
				buf := make([]byte, 128)
				// Answer first PING, then hang on the health-check PING.
				if _, err := server.Read(buf); err != nil {
					return
				}
				_, _ = server.Write([]byte("+PONG\r\n"))
				_, _ = io.Copy(io.Discard, server)
			}()
			return NewConn(client, WithReadTimeout(5*time.Second), WithWriteTimeout(5*time.Second))
		}),
		WithMaxIdle(1),
		WithHealthCheck(time.Second),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	cli.clock = func() time.Duration { return now }

	if err := cli.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	if dials != 1 {
		t.Fatalf("expect 1 dial, got %d", dials)
	}

	now += 2 * time.Second
	tctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := cli.Exec(tctx, "GET", "k"); err != context.DeadlineExceeded {
		t.Fatalf("expect context.DeadlineExceeded, got %v", err)
	}
	if dials != 1 {
		t.Fatalf("checkHealth deadline should not redial; dials=%d", dials)
	}
	if st := cli.Stats(); st.Open != 0 {
		t.Fatalf("expect 0 open conns, got %+v", st)
	}
}

func TestClientDialCustomPreservesTimeouts(t *testing.T) {
	dials := 0
	cli, err := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		dials++
		return NewConn(&FakeConn{}, WithReadTimeout(7*time.Second), WithWriteTimeout(9*time.Second))
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	// Invalid option fails before invoking custom dialer.
	if _, err := cli.Dial(context.Background(), WithReadTimeout(-time.Second)); err == nil {
		t.Fatal("expect error on negative read timeout")
	}
	if dials != 0 {
		t.Fatalf("invalid option should fail before dialing; dials=%d", dials)
	}

	// Overriding only read timeout preserves custom write timeout.
	conn, err := cli.Dial(context.Background(), WithReadTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if conn.br.timeout != 0 || conn.wtimeout != 9*time.Second {
		t.Fatalf("expect rtimeout=0 wtimeout=9s, got r=%v w=%v", conn.br.timeout, conn.wtimeout)
	}
}

func TestClientDialCustomAppliesBufferSizes(t *testing.T) {
	ctx := context.Background()
	unsent := false
	cli, err := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		nc := &FakeConn{reply: []byte("+OK\r\n+OK\r\n")}
		conn, err := NewConn(nc, WithReadBuffer(3072), WithWriteBuffer(3072), WithTimeout(0))
		if err != nil {
			return nil, err
		}
		// Leave a reply buffered, as a pipelined handshake could.
		if err := conn.Exec(ctx, "PING"); err != nil || !unsent {
			return conn, err
		}
		return conn, conn.Send(ctx, "SUBSCRIBE", "ch")
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	sizes := func(conn *Conn) [3]int {
		return [3]int{conn.br.sz, len(conn.br.b), conn.bw.Size()}
	}

	conn, err := cli.Dial(ctx, WithReadBuffer(8192), WithWriteBuffer(4096))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if got := sizes(conn); got != [3]int{8192, 8192, 4096} {
		t.Fatalf("expect rbuf=8192 wbuf=4096, got %v", got)
	}
	if n := conn.br.buffered(); n != len("+OK\r\n") {
		t.Fatalf("expect the buffered reply to be kept, got %d bytes", n)
	}
	if err := conn.Exec(ctx, "PING"); err != nil {
		t.Fatal(err)
	}

	// Overriding a timeout only leaves the buffers of the custom dialer alone.
	conn2, err := cli.Dial(ctx, WithReadTimeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	if got := sizes(conn2); got != [3]int{3072, 3072, 3072} {
		t.Fatalf("expect untouched 3072 buffers, got %v", got)
	}

	// Zero selects the defaults.
	conn3, err := cli.Dial(ctx, WithReadBuffer(0), WithWriteBuffer(0))
	if err != nil {
		t.Fatal(err)
	}
	defer conn3.Close()
	if got := sizes(conn3); got != [3]int{defaultConnOptions.rbuf, defaultConnOptions.rbuf, defaultConnOptions.wbuf} {
		t.Fatalf("expect default buffers, got %v", got)
	}

	// A command the dialer left unsent is neither dropped nor sent early: the
	// read buffer is resized around it, the write buffer holding it is not.
	unsent = true
	conn4, err := cli.Dial(ctx, WithReadBuffer(8192))
	if err != nil {
		t.Fatal(err)
	}
	defer conn4.Close()
	if got := sizes(conn4); got != [3]int{8192, 8192, 3072} || conn4.bw.Buffered() == 0 {
		t.Fatalf("expect rbuf=8192 and the command kept, got %v buffered=%d", got, conn4.bw.Buffered())
	}
	if _, err := cli.Dial(ctx, WithWriteBuffer(4096)); err == nil {
		t.Fatal("expect an error resizing a write buffer with unsent commands")
	}
}

func TestNilSafetyAndNilDialerConn(t *testing.T) {
	ctx := context.Background()

	// Nil *Client methods behave safely.
	var nilCli *Client
	if st := nilCli.Stats(); st != (PoolStats{}) {
		t.Fatalf("nil Client Stats: %+v", st)
	}
	if err := nilCli.Close(); err != nil {
		t.Fatalf("nil Client Close: %v", err)
	}
	if err := nilCli.Exec(ctx, "PING"); err != ErrClosed {
		t.Fatalf("nil Client Exec: %v", err)
	}
	if _, err := nilCli.Dial(ctx); err != ErrClosed {
		t.Fatalf("nil Client Dial: %v", err)
	}

	// Nil *Script methods behave safely.
	var nilScript *Script
	if nilScript.Hash() != "" || nilScript.Src() != "" {
		t.Fatal("nil Script Hash/Src should be empty")
	}
	c := newTestConn("+OK\r\n", 0)
	if err := c.Run(ctx, nilScript.Cmd(nil)); !errors.Is(err, ErrInvalidArgType) {
		t.Fatalf("nil Script Cmd Run: %v", err)
	}

	// Custom dialer returning (nil, nil) does not panic or leak MaxActive slots.
	cli, err := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return nil, nil
	}), WithMaxActive(1))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	if err := cli.Exec(ctx, "PING"); err == nil {
		t.Fatal("expect error when dialer returns (nil, nil)")
	}
	if err := cli.Exec(ctx, "PING"); err == nil {
		t.Fatal("expect second call not to deadlock and to return error")
	}
	if st := cli.Stats(); st.Open != 0 {
		t.Fatalf("nil dialer conn leaked slot/open: %+v", st)
	}
	if _, err := cli.Dial(ctx); err == nil {
		t.Fatal("expect Client.Dial error when dialer returns (nil, nil)")
	}
}

func TestStatsKeepsIdleWithinOpen(t *testing.T) {
	cli, err := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return NewConn(&FakeConn{reply: []byte("+OK\r\n")})
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	if err := cli.Exec(context.Background(), "PING"); err != nil {
		t.Fatal(err)
	}
	if st := cli.Stats(); st != (PoolStats{Open: 1, Idle: 1, Dials: 1}) {
		t.Fatalf("expect one idle conn, got %+v", st)
	}
	// Stats samples the two counters apart: here a conn is put back between
	// reading a stale Open of 0 and reading Idle.
	cli.active.Add(-1)
	st := cli.Stats()
	cli.active.Add(1)
	if st != (PoolStats{Dials: 1}) {
		t.Fatalf("expect Idle within Open, got %+v", st)
	}
}

func TestDialerPanicReleasesSlot(t *testing.T) {
	dials := 0
	cli, err := Open("", WithMaxActive(1), WithDialer(func(ctx context.Context) (*Conn, error) {
		if dials++; dials == 1 {
			panic("boom")
		}
		return NewConn(&FakeConn{reply: []byte("+OK\r\n")})
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expect the panic of the DialFunc")
			}
		}()
		_ = cli.Exec(context.Background(), "PING")
	}()
	if st := cli.Stats(); st != (PoolStats{}) {
		t.Fatalf("expect no conn owned after the panic, got %+v", st)
	}
	// The only slot is free again, so this neither waits nor fails.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := cli.Exec(ctx, "PING"); err != nil {
		t.Fatal(err)
	}
}

func TestClientDefaultMaxIdleTime(t *testing.T) {
	var (
		now        time.Duration
		clockReads int
		dials      int
	)
	open := func(ops ...Option) *Client {
		dials, clockReads = 0, 0
		ops = append(ops, WithDialer(func(context.Context) (*Conn, error) {
			dials++
			return NewConn(&FakeConn{reply: []byte("+OK\r\n")})
		}))
		cli, err := Open("", ops...)
		if err != nil {
			t.Fatal(err)
		}
		cli.clock = func() time.Duration { clockReads++; return now }
		return cli
	}
	ctx := context.Background()
	exec := func(cli *Client) {
		t.Helper()
		if err := cli.Exec(ctx, "PING"); err != nil {
			t.Fatal(err)
		}
	}

	// By default a conn unused for over 5 minutes is replaced.
	cli := open()
	defer cli.Close()
	exec(cli)
	now += 5 * time.Minute
	exec(cli)
	if dials != 1 {
		t.Fatalf("expect the conn reused within 5m, got %d dials", dials)
	}
	now += 5*time.Minute + 1
	exec(cli)
	if st := cli.Stats(); dials != 2 || st.MaxIdleTimeClosed != 1 || st.Dials != 2 || st.Open != 1 {
		t.Fatalf("expect the idle conn replaced, got %d dials, %+v", dials, st)
	}
	// Reusing a conn reads the clock once per call.
	clockReads = 0
	for range 10 {
		exec(cli)
	}
	if clockReads != 10 {
		t.Fatalf("expect 1 clock read per call, got %d for 10 calls", clockReads)
	}

	// WithMaxIdleTime(0) keeps idle conns and the clock is never read.
	cli0 := open(WithMaxIdleTime(0))
	defer cli0.Close()
	exec(cli0)
	now += 24 * time.Hour
	exec(cli0)
	if dials != 1 || clockReads != 0 {
		t.Fatalf("expect 1 dial and no clock read, got %d and %d", dials, clockReads)
	}
}

func TestClientBlockingCommand(t *testing.T) {
	// The server takes longer to reply than the read timeout, like it does
	// for a blocking command.
	const readTimeout, serverDelay = 20 * time.Millisecond, 100 * time.Millisecond
	cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			buf := make([]byte, 128)
			for {
				if _, err := server.Read(buf); err != nil {
					return
				}
				time.Sleep(serverDelay)
				if _, err := server.Write([]byte("*-1\r\n")); err != nil {
					return
				}
			}
		}()
		return NewConn(client, WithReadTimeout(readTimeout))
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	ctx := context.Background()

	// Its own timeout extends the read timeout, with or without a deadline.
	if _, err := cli.Strings(ctx, "BLPOP", "queue", 1); err != ErrNil {
		t.Fatalf("expect BLPOP to outlast the read timeout, got %v", err)
	}
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := cli.Strings(dctx, "BLPOP", "queue", 1); err != ErrNil {
		t.Fatalf("expect BLPOP to outlast the read timeout, got %v", err)
	}
	if st := cli.Stats(); st.Dials != 1 {
		t.Fatalf("expect the conn reused, got %+v", st)
	}
	// An earlier context deadline bounds it.
	sctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	if _, err := cli.Strings(sctx, "BLPOP", "queue", 1); err != context.DeadlineExceeded {
		t.Fatalf("expect context.DeadlineExceeded, got %v", err)
	}
	// Any other command is bounded by the read timeout, even under a later
	// context deadline, and that is not reported as the context's.
	for _, ctx := range []context.Context{ctx, dctx} {
		_, err = cli.Strings(ctx, "LPOP", "queue", 1)
		if !errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expect the read timeout, got %v", err)
		}
	}
}

func TestClientNilContext(t *testing.T) {
	cli, err := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		if ctx == nil {
			t.Error("the DialFunc got a nil context")
		}
		return NewConn(&FakeConn{reply: []byte("+OK\r\n")})
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	var ctx context.Context
	if err := cli.Exec(ctx, "PING"); err != nil {
		t.Fatal(err)
	}
	if err := cli.Pipeline(ctx, func(p *Pipeline) error {
		p.Send("PING")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	conn, err := cli.Dial(ctx)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
}

// slowConn replies +OK to each command, while hold passes on the clock of
// the test, and counts the PINGs written.
type slowConn struct {
	FakeConn
	now, hold *time.Duration
	pings     *int
}

func (c *slowConn) Read(b []byte) (int, error) {
	*c.now += *c.hold
	return c.FakeConn.Read(b)
}

func (c *slowConn) Write(b []byte) (int, error) {
	*c.pings += bytes.Count(b, []byte("PING"))
	return len(b), nil
}

// The idle time of a conn runs from when it was last used, however long that
// call took, and a call that did not use it does not restart it.
func TestClientIdleTimeSinceLastUse(t *testing.T) {
	var (
		now, hold                time.Duration
		clockReads, dials, pings int
	)
	open := func(readTimeout time.Duration, ops ...Option) *Client {
		now, hold, clockReads, dials, pings = 0, 0, 0, 0, 0
		ops = append(ops, WithDialer(func(context.Context) (*Conn, error) {
			dials++
			nc := &slowConn{FakeConn: FakeConn{reply: []byte("+OK\r\n")}, now: &now, hold: &hold, pings: &pings}
			return NewConn(nc, WithReadTimeout(readTimeout))
		}))
		cli, err := Open("", ops...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cli.Close() })
		cli.clock = func() time.Duration { clockReads++; return now }
		return cli
	}
	ctx := context.Background()
	exec := func(cli *Client, cmd string, args ...any) {
		t.Helper()
		if err := cli.Exec(ctx, cmd, args...); err != nil {
			t.Fatal(err)
		}
	}

	// Borrowed and not used: the conn is as idle as before.
	cli := open(30 * time.Second)
	exec(cli, "GET", "k")
	now += 4 * time.Minute
	if err := cli.WithConn(ctx, func(*Conn) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := cli.Pipeline(ctx, func(*Pipeline) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := cli.Exec(ctx, "GET", struct{}{}); !errors.Is(err, ErrInvalidArgType) {
		t.Fatal(err)
	}
	now += 4 * time.Minute
	exec(cli, "GET", "k")
	if st := cli.Stats(); dials != 2 || st.MaxIdleTimeClosed != 1 {
		t.Fatalf("expect the conn idle for 8m replaced, got %d dials, %+v", dials, st)
	}

	// A blocking command that took longer than the idle time: the conn was
	// in use all along, and is reused.
	clockReads, hold = 0, 6*time.Minute
	exec(cli, "BLPOP", "queue", 600)
	if clockReads != 2 {
		t.Fatalf("expect the clock read again after a blocking command, got %d reads", clockReads)
	}
	hold = 0
	exec(cli, "GET", "k")
	if dials != 2 {
		t.Fatalf("expect the conn reused after a long blocking command, got %d dials", dials)
	}
	// So was it during several round trips.
	clockReads, hold = 0, 3*time.Minute
	if err := cli.WithConn(ctx, func(c *Conn) error {
		if err := c.Exec(ctx, "GET", "k"); err != nil {
			return err
		}
		return c.Exec(ctx, "GET", "k")
	}); err != nil {
		t.Fatal(err)
	}
	if clockReads != 2 {
		t.Fatalf("expect the clock read again after 2 round trips, got %d reads", clockReads)
	}
	hold = 0
	exec(cli, "GET", "k")
	if st := cli.Stats(); dials != 2 || st.MaxIdleTimeClosed != 1 {
		t.Fatalf("expect the conn reused after long round trips, got %d dials, %+v", dials, st)
	}
	// A single quick round trip reads the clock once.
	clockReads = 0
	exec(cli, "GET", "k")
	if clockReads != 1 {
		t.Fatalf("expect 1 clock read, got %d", clockReads)
	}

	// The same goes for the health check: no probe right after a long call.
	cli = open(30*time.Second, WithHealthCheck(time.Minute))
	exec(cli, "GET", "k")
	hold = 2 * time.Minute
	exec(cli, "BLPOP", "queue", 120)
	hold = 0
	exec(cli, "GET", "k")
	if pings != 0 {
		t.Fatalf("expect no health check after a call that just ended, got %d", pings)
	}
	now += time.Minute
	if err := cli.WithConn(ctx, func(*Conn) error { return nil }); err != nil || pings != 1 {
		t.Fatalf("expect a health check after 1m idle, got %d %v", pings, err)
	}
	// The probe used the conn, even though the call did not.
	now += 30 * time.Second
	exec(cli, "GET", "k")
	if pings != 1 || dials != 1 {
		t.Fatalf("expect no health check 30s after one, got %d, %d dials", pings, dials)
	}
}

func TestClientMaxConnTimeOnBorrow(t *testing.T) {
	var now time.Duration
	cli, err := Open("", WithMaxIdleTime(0), WithMaxConnTime(time.Minute),
		WithDialer(func(context.Context) (*Conn, error) {
			return NewConn(&FakeConn{reply: []byte("+OK\r\n")})
		}))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	cli.clock = func() time.Duration { return now }
	ctx := context.Background()
	for _, step := range []time.Duration{0, time.Minute, 1} {
		now += step
		if err := cli.Exec(ctx, "PING"); err != nil {
			t.Fatal(err)
		}
	}
	if st := cli.Stats(); st.Dials != 2 || st.MaxConnTimeClosed != 1 || st.MaxIdleTimeClosed != 0 {
		t.Fatalf("expect the idle conn past its lifetime replaced when borrowed, got %+v", st)
	}
}

// The health check PING is bounded by the read timeout, like any command,
// so a conn that went dead is replaced well within a later context deadline.
func TestClientHealthCheckWithinReadTimeout(t *testing.T) {
	var now time.Duration
	dials := 0
	cli, err := Open("",
		WithDialer(func(context.Context) (*Conn, error) {
			if dials++; dials > 1 {
				return NewConn(&FakeConn{reply: []byte("+OK\r\n")})
			}
			client, server := net.Pipe()
			go func() {
				defer server.Close()
				buf := make([]byte, 128)
				if _, err := server.Read(buf); err != nil {
					return
				}
				_, _ = server.Write([]byte("+OK\r\n"))
				_, _ = io.Copy(io.Discard, server) // then goes silent
			}()
			return NewConn(client, WithReadTimeout(30*time.Millisecond))
		}),
		WithHealthCheck(time.Second),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	cli.clock = func() time.Duration { return now }

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := cli.Exec(ctx, "GET", "k"); err != nil {
		t.Fatal(err)
	}
	now += 2 * time.Second
	start := time.Now()
	if err := cli.Exec(ctx, "GET", "k"); err != nil || dials != 2 {
		t.Fatalf("expect the dead conn replaced, got %v with %d dials", err, dials)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("expect the read timeout to bound the health check, took %v", d)
	}
}

func TestClientWaitStats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		cli, err := Open("", WithMaxActive(1), WithDialer(func(context.Context) (*Conn, error) {
			return NewConn(&FakeConn{reply: []byte("+OK\r\n")})
		}))
		if err != nil {
			t.Fatal(err)
		}
		defer cli.Close()

		// hold borrows the only conn until the returned func is called,
		// with fail making the pool close it.
		hold := func(fail bool) (release func()) {
			held, done := make(chan struct{}), make(chan struct{})
			go func() {
				_ = cli.WithConn(ctx, func(c *Conn) error {
					close(held)
					<-done
					if fail {
						return c.Exec(ctx, "SELECT", 1) // changes the session
					}
					return nil
				})
			}()
			<-held
			return func() { close(done) }
		}
		// A wait is served by the conn once it is returned, or by its slot
		// once it is closed.
		for i, fail := range []bool{false, true} {
			release := hold(fail)
			errc := make(chan error, 1)
			go func() { errc <- cli.Exec(ctx, "PING") }()
			synctest.Wait() // until Exec waits
			time.Sleep(time.Second)
			release()
			if err := <-errc; err != nil {
				t.Fatal(err)
			}
			want := PoolStats{Open: 1, Idle: 1, Dials: uint64(i + 1), WaitCount: uint64(i + 1), WaitDuration: time.Duration(i+1) * time.Second}
			if st := cli.Stats(); st != want {
				t.Fatalf("after wait %d: got %+v, want %+v", i+1, st, want)
			}
		}
		// No wait, no count.
		if err := cli.Exec(ctx, "PING"); err != nil {
			t.Fatal(err)
		}
		if st := cli.Stats(); st.WaitCount != 2 || st.WaitDuration != 2*time.Second {
			t.Fatalf("expect 2 waits of 1s, got %+v", st)
		}
	})
}

// blockingClient returns a Client of a server that replies to GET and WATCH, and
// sends on blocked for each write of the Client that has a blocking command.
func blockingClient(t *testing.T) (cli *Client, blocked <-chan struct{}, dials *atomic.Int32) {
	t.Helper()
	blockedc := make(chan struct{}, 16)
	dials = new(atomic.Int32)
	cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) {
		dials.Add(1)
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			buf := make([]byte, 256)
			for {
				n, err := server.Read(buf)
				if err != nil {
					return
				}
				if bytes.Contains(buf[:n], []byte("\r\nGET\r\n")) || bytes.Contains(buf[:n], []byte("\r\nWATCH\r\n")) {
					if _, err := server.Write([]byte("+OK\r\n")); err != nil {
						return
					}
				}
				if bytes.Contains(buf[:n], []byte("\r\nB")) || bytes.Contains(buf[:n], []byte("\r\nXREAD")) {
					blockedc <- struct{}{}
				}
			}
		}()
		return NewConn(client, WithTimeout(5*time.Second))
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cli.Close() })
	return cli, blockedc, dials
}

// A blocking command waits for its reply for as long as it says, or for good:
// the end of the context ends the wait.
func TestClientBlockingCommandCanceled(t *testing.T) {
	bg := context.Background()

	for name, call := range map[string]func(cli *Client, ctx context.Context) error{
		"an array reply": func(cli *Client, ctx context.Context) error {
			_, err := cli.Strings(ctx, "BLPOP", "q", 0)
			return err
		},
		"a string reply": func(cli *Client, ctx context.Context) error {
			_, err := cli.String(ctx, "BLMOVE", "a", "b", "LEFT", "RIGHT", 0)
			return err
		},
		"a Conn": func(cli *Client, ctx context.Context) error {
			return cli.WithConn(bg, func(c *Conn) error {
				return c.Exec(ctx, "XREAD", "BLOCK", 0, "STREAMS", "s", "$")
			})
		},
		"a Pipeline": func(cli *Client, ctx context.Context) error {
			return cli.Pipeline(ctx, func(p *Pipeline) error {
				p.Send("GET", "k")
				p.Send("BRPOP", "q", 0)
				return nil
			})
		},
		"a Pipeline drained by WithConn": func(cli *Client, ctx context.Context) error {
			return cli.WithConn(bg, func(conn *Conn) error {
				pipe, err := conn.Pipeline(ctx)
				if err != nil {
					return err
				}
				pipe.Send("BRPOP", "q", 0)
				return nil
			})
		},
	} {
		for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
			cli, blocked, _ := blockingClient(t)
			ctx, cancel := context.WithCancel(bg)
			if want == context.DeadlineExceeded {
				ctx, cancel = context.WithTimeout(bg, 20*time.Millisecond)
			} else {
				go func() {
					<-blocked // the command was sent
					cancel()
				}()
			}
			errc := make(chan error, 1)
			go func() { errc <- call(cli, ctx) }()
			select {
			case err := <-errc:
				if err != want {
					t.Fatalf("%s: expect %v, got %v", name, want, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: the end of the context did not end the wait", name)
			}
			cancel()
			if st := cli.Stats(); st.Open != 0 {
				t.Fatalf("%s: expect the conn closed with its reply pending, got %+v", name, st)
			}
		}
	}

	cli, _, dials := blockingClient(t)
	// A context that ends after the reply came changes nothing, and the conn
	// stays good for the next call.
	dials.Store(0)
	ctx, cancel := context.WithCancel(bg)
	var conn *Conn
	if err := cli.WithConn(ctx, func(c *Conn) error {
		conn = c
		// A call on the Conn under another context gives way to this one.
		ctx2, cancel2 := context.WithCancel(bg)
		defer cancel2()
		if err := c.Exec(ctx2, "GET", "k"); err != nil || c.ctx != nil || c.cctx != ctx {
			t.Errorf("expect the context of WithConn alone on the conn, got %v, %v %v", c.ctx, c.cctx, err)
		}
		return c.WithReply(ctx2, Cmd("GET", "k"), func(*Reply) error { return nil })
	}); err != nil {
		t.Fatal(err)
	}
	if conn.ctx != nil || conn.cctx != nil {
		t.Fatalf("expect a pooled conn to keep no context, got %v, %v", conn.ctx, conn.cctx)
	}
	cancel()
	if err := cli.Exec(bg, "GET", "k"); err != nil || dials.Load() != 1 {
		t.Fatalf("expect the conn reused, got %v with %d dials", err, dials.Load())
	}

	// A Pipeline whose callback fails is not drained of the reply to a
	// blocking command, which could take as long.
	failed := errors.New("failed")
	errc := make(chan error, 1)
	go func() {
		errc <- cli.Pipeline(bg, func(p *Pipeline) error {
			p.Send("GET", "k")
			p.Send("BLPOP", "q", 0)
			if _, err := p.RecvOK(); err != nil {
				return err
			}
			return failed
		})
	}()
	select {
	case err := <-errc:
		if err != failed {
			t.Fatalf("expect the error of the callback, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Pipeline waits for the reply to a blocking command after its callback failed")
	}
	if st := cli.Stats(); st.Open != 0 {
		t.Fatalf("expect the conn closed, got %+v", st)
	}
}

// Close ends the wait of a blocking command, which nothing else might.
func TestClientCloseEndsBlockingCommand(t *testing.T) {
	bg := context.Background()
	for name, call := range map[string]func(cli *Client, ctx context.Context) error{
		"a Client call": func(cli *Client, ctx context.Context) error {
			_, err := cli.Strings(bg, "BLPOP", "q", 0)
			return err
		},
		"a Client call that can be canceled": func(cli *Client, ctx context.Context) error {
			_, err := cli.Strings(ctx, "BLPOP", "q", 0)
			return err
		},
		"a Conn call that can be canceled": func(cli *Client, ctx context.Context) error {
			return cli.WithConn(bg, func(c *Conn) error { return c.Exec(ctx, "BLPOP", "q", 0) })
		},
		"RecvReply that can be canceled": func(cli *Client, ctx context.Context) error {
			return cli.WithConn(bg, func(c *Conn) error {
				if err := c.Send(ctx, "BLPOP", "q", 0); err != nil {
					return err
				}
				return c.RecvReply(ctx, func(*Reply) error { return nil })
			})
		},
	} {
		cli, blocked, _ := blockingClient(t)
		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		errc := make(chan error, 1)
		go func() { errc <- call(cli, ctx) }()
		<-blocked
		cli.Close()
		select {
		case err := <-errc:
			if err != ErrClosed {
				t.Fatalf("%s: expect ErrClosed, got %v", name, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: Close did not end the wait of a blocking command", name)
		}
		if st := cli.Stats(); st.Open != 0 {
			t.Fatalf("%s: expect the conn closed, got %+v", name, st)
		}
	}
}

// Close before a blocking command waits ends the wait as well, and leaves
// alone a call that does not block.
func TestClientCloseBeforeBlockingCommand(t *testing.T) {
	bg := context.Background()
	cli, _, _ := blockingClient(t)
	errc := make(chan error, 1)
	go func() {
		errc <- cli.WithConn(bg, func(c *Conn) error {
			cli.Close()
			time.Sleep(20 * time.Millisecond) // let Close tell the conn
			if err := c.Exec(bg, "GET", "k"); err != nil {
				return fmt.Errorf("GET: %w", err)
			}
			return c.Exec(bg, "BLPOP", "q", 0)
		})
	}()
	select {
	case err := <-errc:
		if err != ErrClosed {
			t.Fatalf("expect ErrClosed from BLPOP, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a blocking command waits on a closed Client")
	}
}

// A conn the pool closes is no longer told of the end of its Client.
func TestClientForgetsClosedConn(t *testing.T) {
	ctx := context.Background()
	cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) {
		return NewConn(&FakeConn{reply: []byte("+OK\r\n")})
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	var conn *Conn
	if err := cli.WithConn(ctx, func(c *Conn) error {
		conn = c
		return c.Exec(ctx, "SELECT", 1) // changes the session
	}); err != nil {
		t.Fatal(err)
	}
	if st := cli.Stats(); st.Open != 0 {
		t.Fatalf("expect the conn closed, got %+v", st)
	}
	if conn.disown() {
		t.Fatal("expect the Client to forget a conn it closed")
	}
}

// Close ends the wait for a connection at the WithMaxActive limit.
func TestClientCloseEndsWaitForConn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		cli, err := Open("", WithMaxActive(1), WithDialer(func(context.Context) (*Conn, error) {
			return NewConn(&FakeConn{reply: []byte("+OK\r\n")})
		}))
		if err != nil {
			t.Fatal(err)
		}
		release := make(chan struct{})
		held := make(chan struct{})
		go func() {
			_ = cli.WithConn(ctx, func(*Conn) error {
				close(held)
				<-release
				return nil
			})
		}()
		<-held
		errc := make(chan error, 1)
		go func() { errc <- cli.Exec(ctx, "PING") }()
		synctest.Wait() // until Exec waits
		cli.Close()
		if err := <-errc; err != ErrClosed {
			t.Fatalf("expect ErrClosed, got %v", err)
		}
		close(release)
	})
}

// A nil context is the background context for an address-based Client and
// for Dial as well, which a custom dialer bypasses.
func TestNilContextDial(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skip(err)
	}
	defer ln.Close()
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer nc.Close()
				buf := make([]byte, 512)
				for {
					if _, err := nc.Read(buf); err != nil {
						return
					}
					if _, err := nc.Write([]byte("+OK\r\n")); err != nil {
						return
					}
				}
			}()
		}
	}()
	var ctx context.Context
	conn, err := Dial(ctx, ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.Exec(ctx, "PING"); err != nil {
		t.Fatal(err)
	}
	cli, err := Open(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	if err := cli.Exec(ctx, "PING"); err != nil {
		t.Fatal(err)
	}
	// The fake server confirms nothing, which Subscribe finds out.
	if _, err := cli.Subscribe(ctx, "ch"); !errors.Is(err, ErrTypeMismatch) {
		t.Fatalf("expect ErrTypeMismatch, got %v", err)
	}
}

func TestClientCallbackSettlesSends(t *testing.T) {
	// A command that the callback of WithConn or Watch only sent is not
	// dropped with the connection when the callback returns nil: it is
	// flushed and its reply read, as in a Pipeline, and an error reply is
	// returned.
	var conns []*captureWriteConn
	reply := "+OK\r\n"
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		cw := &captureWriteConn{FakeConn: FakeConn{reply: []byte(reply)}}
		conns = append(conns, cw)
		return NewConn(cw, WithReadTimeout(0), WithWriteTimeout(0))
	}))
	defer cli.Close()
	ctx := context.Background()
	set := tcmd(tstr("SET"), tstr("k"), tstr("v"))
	for name, call := range map[string]func(fn func(conn *Conn) error) error{
		"WithConn": func(fn func(conn *Conn) error) error { return cli.WithConn(ctx, fn) },
		"Watch":    func(fn func(conn *Conn) error) error { return cli.Watch(ctx, []string{"w"}, fn) },
	} {
		for how, fn := range map[string]func(conn *Conn) error{
			"Send": func(conn *Conn) error {
				if err := conn.Send(ctx, "SET", "k", "v"); err != nil {
					return err
				}
				return conn.Send(ctx, "SET", "k", "v")
			},
			"Pipeline": func(conn *Conn) error {
				p, err := conn.Pipeline(ctx)
				if err != nil {
					return err
				}
				p.Send("SET", "k", "v")
				p.Send("SET", "k", "v")
				return nil
			},
		} {
			if len(conns) > 0 {
				conns[0].buf.Reset()
			}
			if err := call(fn); err != nil {
				t.Fatalf("%s, %s: %v", name, how, err)
			}
			st := cli.Stats()
			if got := conns[0].buf.String(); strings.Count(got, set) != 2 || st.Idle != 1 || st.Open != 1 {
				t.Fatalf("%s, %s: expect both commands sent and the conn pooled, got %q, %+v", name, how, got, st)
			}
		}
	}
	if len(conns) != 1 {
		t.Fatalf("expect one conn for all, got %d", len(conns))
	}
	// An error reply to one of them is the error of the call.
	errc, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return newTestConn("+OK\r\n-ERR boom\r\n-ERR later\r\n", 0), nil
	}))
	defer errc.Close()
	var re RedisError
	err := errc.WithConn(ctx, func(conn *Conn) error {
		for range 3 {
			if err := conn.Send(ctx, "SET", "k", "v"); err != nil {
				return err
			}
		}
		return nil
	})
	if !errors.As(err, &re) || re != "ERR boom" {
		t.Fatalf("expect the first error reply, got %v", err)
	}
	if st := errc.Stats(); st.Idle != 1 {
		t.Fatalf("expect the conn pooled, all replies read: %+v", st)
	}
	// What the callback returns an error for is dropped, as before.
	boom := errors.New("boom")
	if err := cli.WithConn(ctx, func(conn *Conn) error {
		if err := conn.Send(ctx, "SET", "k", "v"); err != nil {
			return err
		}
		return boom
	}); err != boom {
		t.Fatalf("got %v", err)
	}
	if st := cli.Stats(); st.Idle != 0 || st.Open != 0 {
		t.Fatalf("expect the conn with an unread reply closed: %+v", st)
	}
	err = cli.WithConn(ctx, func(conn *Conn) error {
		if err := conn.Send(ctx, "SET", "k", "v"); err != nil {
			return err
		}
		return conn.Close()
	})
	if !errors.Is(err, ErrClosed) || conns[len(conns)-1].buf.Len() != 0 {
		t.Fatalf("closing with a buffered SET: err=%v, sent=%q", err, conns[len(conns)-1].buf.String())
	}
}

func TestCallbackHonorsPipelineContext(t *testing.T) {
	bg := context.Background()
	for _, name := range []string{"WithConn", "Watch", "Pipeline"} {
		t.Run(name, func(t *testing.T) {
			wire := &captureWriteConn{FakeConn: FakeConn{reply: []byte("+OK\r\n")}}
			cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) {
				return NewConn(wire)
			}))
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			ctx, cancel := context.WithCancel(bg)
			defer cancel()
			queue := func(pipe *Pipeline) error {
				pipe.Send("SET", "k", "v")
				cancel()
				return nil
			}
			borrow := func(conn *Conn) error {
				pipe, err := conn.Pipeline(ctx)
				if err != nil {
					return err
				}
				return queue(pipe)
			}
			switch name {
			case "WithConn":
				err = cli.WithConn(bg, borrow)
			case "Watch":
				err = cli.Watch(bg, []string{"k"}, borrow)
			case "Pipeline":
				err = cli.Pipeline(ctx, queue)
			}
			if !errors.Is(err, context.Canceled) || strings.Contains(wire.buf.String(), "SET") || cli.Stats().Open != 0 {
				t.Fatalf("err=%v, sent=%q, pool=%+v", err, wire.buf.String(), cli.Stats())
			}
		})
	}

	cli := benchClient("+OK\r\n")
	defer cli.Close()
	var completed *Pipeline
	err := cli.WithConn(bg, func(conn *Conn) error {
		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		var err error
		completed, err = conn.Pipeline(ctx)
		if err != nil {
			return err
		}
		completed.Send("SET", "k", "v")
		if err := completed.Drain(); err != nil {
			return err
		}
		return conn.Send(bg, "PING")
	})
	if err != nil || completed.ctx != nil || completed.c != nil || cli.Stats().Idle != 1 {
		t.Fatalf("finished pipeline: err=%v, pipeline=%+v, pool=%+v", err, completed, cli.Stats())
	}
}

func TestOuterCancelDuringPipelineDrain(t *testing.T) {
	for _, name := range []string{"WithConn", "Watch"} {
		t.Run(name, func(t *testing.T) {
			cli, blocked, _ := blockingClient(t)
			outer, cancel := context.WithCancel(t.Context())
			defer cancel()
			inner, stop := context.WithCancel(t.Context())
			defer stop()
			borrow := func(conn *Conn) error {
				pipe, err := conn.Pipeline(inner)
				if err == nil {
					pipe.Send("BLPOP", "q", 0)
				}
				return err
			}
			result := make(chan error, 1)
			go func() {
				if name == "Watch" {
					result <- cli.Watch(outer, []string{"k"}, borrow)
				} else {
					result <- cli.WithConn(outer, borrow)
				}
			}()
			select {
			case <-blocked:
			case err := <-result:
				t.Fatalf("returned before BLPOP: %v", err)
			case <-time.After(2 * time.Second):
				t.Fatal("BLPOP not sent")
			}
			cancel()
			select {
			case err := <-result:
				if err != context.Canceled || inner.Err() != nil || cli.Stats().Open != 0 {
					t.Fatalf("outer canceled: err=%v, inner=%v, pool=%+v", err, inner.Err(), cli.Stats())
				}
			case <-time.After(2 * time.Second):
				t.Fatal("outer cancellation did not interrupt BLPOP")
			}
		})
	}
}

func TestWatchCanceledBeforeUnwatch(t *testing.T) {
	wire := &captureWriteConn{FakeConn: FakeConn{reply: []byte("+OK\r\n")}}
	cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) { return NewConn(wire) }))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	failed := errors.New("callback failed")
	err = cli.Watch(ctx, []string{"watched"}, func(*Conn) error {
		cancel()
		return failed
	})
	if err != failed || strings.Contains(wire.buf.String(), "UNWATCH") || cli.Stats().Open != 0 {
		t.Fatalf("err=%v, sent=%q, pool=%+v", err, wire.buf.String(), cli.Stats())
	}
}

func TestWithConnCanceledBeforeFlush(t *testing.T) {
	wire := &captureWriteConn{FakeConn: FakeConn{reply: []byte("+OK\r\n")}}
	cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) { return NewConn(wire) }))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err = cli.WithConn(ctx, func(conn *Conn) error {
		if err := conn.Send(context.Background(), "SET", "k", "v"); err != nil {
			return err
		}
		cancel()
		return conn.Flush(context.Background())
	})
	if err != context.Canceled || wire.buf.Len() != 0 || cli.Stats().Open != 0 {
		t.Fatalf("err=%v, sent=%q, pool=%+v", err, wire.buf.String(), cli.Stats())
	}
}

func TestCallbackPanicReleasesContexts(t *testing.T) {
	ctx := t.Context()
	cli := benchClient("+OK\r\n")
	defer cli.Close()
	borrow := func(fn func(*Conn) error) error { return cli.Watch(ctx, []string{"k"}, fn) }
	for _, call := range []func(func(*Conn) error) error{
		func(fn func(*Conn) error) error { return cli.WithConn(ctx, fn) }, borrow,
	} {
		var conn *Conn
		func() {
			defer func() {
				if recover() != "callback" {
					t.Error("callback panic not propagated")
				}
			}()
			_ = call(func(c *Conn) error {
				conn = c
				if _, err := c.Pipeline(ctx); err != nil {
					return err
				}
				panic("callback")
			})
		}()
		if conn == nil || conn.cctx != nil || conn.pipe.c != nil || cli.Stats().Open != 0 {
			t.Fatal("callback panic retained its contexts or pool slot")
		}
	}
}

func TestClientConnAfterCallback(t *testing.T) {
	// A Conn kept from a callback is the pool's once the callback returns,
	// and then somebody else's: using it fails instead of running commands
	// on a connection in the pool, and closing it does nothing.
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return NewConn(&FakeConn{reply: []byte("+OK\r\n")}, WithReadTimeout(0), WithWriteTimeout(0))
	}))
	defer cli.Close()
	ctx := context.Background()
	var kept *Conn
	var keptPipe *Pipeline
	if err := cli.WithConn(ctx, func(conn *Conn) error { kept = conn; return conn.Exec(ctx, "PING") }); err != nil {
		t.Fatal(err)
	}
	if err := cli.Pipeline(ctx, func(p *Pipeline) error { keptPipe = p; p.Send("PING"); return nil }); err != nil {
		t.Fatal(err)
	}
	const want = "redisgo: closed: the callback this Conn was lent to has returned: use Client.Dial for a Conn to keep"
	for name, call := range map[string]func() error{
		"Exec":      func() error { return kept.Exec(ctx, "SELECT", 1) },
		"Send":      func() error { return kept.Send(ctx, "PING") },
		"Flush":     func() error { return kept.Flush(ctx) },
		"String":    func() error { _, err := kept.String(ctx, "GET", "k"); return err },
		"Tx":        func() error { return kept.Tx(ctx, func(*Tx) error { return nil }) },
		"Pipeline":  func() error { _, err := kept.Pipeline(ctx); return err },
		"RecvReply": func() error { return kept.RecvReply(ctx, func(*Reply) error { return nil }) },
		"Err":       kept.Err,
	} {
		if err := call(); !errors.Is(err, ErrClosed) || err.Error() != want {
			t.Errorf("%s: got %v, want %q", name, err, want)
		}
	}
	keptPipe.Send("PING")
	if err := keptPipe.Flush(); !errors.Is(err, ErrClosed) {
		t.Errorf("Pipeline: got %v", err)
	}
	if err := kept.Close(); err != nil {
		t.Fatal(err)
	}
	// The connection is as good as it was for the next call, which gets it.
	if err := cli.Exec(ctx, "PING"); err != nil {
		t.Fatal(err)
	}
	if st := cli.Stats(); st.Dials != 1 || st.Idle != 1 || st.Open != 1 {
		t.Fatalf("expect the one conn still pooled: %+v", st)
	}
	// Closing the Client closes it, and it says so.
	cli.Close()
	if err := kept.Exec(ctx, "PING"); err != ErrClosed {
		t.Fatalf("after Close: got %v", err)
	}
}

func TestClientCallbackLeftovers(t *testing.T) {
	// What the callback of WithConn or Watch left undone without having
	// seen an error for it is the error of the call when it returns nil:
	// nil would say that its commands took effect.
	ctx := context.Background()
	open := func(conn func() net.Conn) *Client {
		cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
			return NewConn(conn(), WithReadTimeout(0), WithWriteTimeout(0), WithWriteBuffer(16))
		}))
		t.Cleanup(func() { cli.Close() })
		return cli
	}
	loop := func() net.Conn { return &FakeConn{reply: []byte("+OK\r\n")} }
	once := func(replies string) func() net.Conn {
		return func() net.Conn { return &chunkConn{data: []byte(replies)} }
	}
	for name, call := range map[string]func(cli *Client, fn func(conn *Conn) error) error{
		"WithConn": func(cli *Client, fn func(conn *Conn) error) error { return cli.WithConn(ctx, fn) },
		"Watch":    func(cli *Client, fn func(conn *Conn) error) error { return cli.Watch(ctx, []string{"w"}, fn) },
	} {
		watch := ""
		if name == "Watch" {
			watch = "+OK\r\n"
		}
		// The error that a Send of a Pipeline kept, which returns none,
		// whether or not a command was sent before it.
		for _, sent := range []int{0, 1} {
			cli := open(loop)
			err := call(cli, func(conn *Conn) error {
				p, err := conn.Pipeline(ctx)
				if err != nil {
					return err
				}
				for range sent {
					p.Send("SET", "a", "1")
				}
				p.Send("SET", "b", time.Second) // refused, as is what comes after it
				p.Send("SET", "c", "3")
				return nil
			})
			if !errors.Is(err, ErrInvalidArgType) || !strings.Contains(err.Error(), "args[1] (time.Duration)") {
				t.Errorf("%s, %d sent: expect the error of the Pipeline, got %v", name, sent, err)
			}
			if st := cli.Stats(); st.Idle != 1 {
				t.Errorf("%s, %d sent: expect the replies read and the conn pooled, got %+v", name, sent, st)
			}
		}
		// Not one that the callback was given, and returned nil for.
		for how, seen := range map[string]func(p *Pipeline) error{
			"Err":   (*Pipeline).Err,
			"Flush": (*Pipeline).Flush,
			"Drain": (*Pipeline).Drain,
			"Skip":  func(p *Pipeline) error { return p.Skip(0) },
			"Recv":  func(p *Pipeline) error { _, err := p.RecvString(); return err },
		} {
			cli := open(loop)
			err := call(cli, func(conn *Conn) error {
				p, err := conn.Pipeline(ctx)
				if err != nil {
					return err
				}
				p.Send("SET", "b", time.Second)
				if err := seen(p); !errors.Is(err, ErrInvalidArgType) {
					t.Errorf("%s, %s: got %v", name, how, err)
				}
				return nil
			})
			if err != nil {
				t.Errorf("%s, %s: the callback saw the error and returned nil, got %v", name, how, err)
			}
		}
		// A transaction sent by hand. An error in the array of its EXEC is
		// one of the call, and so is a MULTI that no EXEC followed: its
		// commands did not run. After WATCH, only the reply of EXEC says
		// whether it ran: left unread, it is not sent on, whatever it would
		// have been.
		for _, tc := range []struct {
			replies string
			cmds    []string
			sent    error // of the call, if the callback only sent them
			read    error // and if it read the reply to each
			pooled  bool  // the connection, unless the call is refused
		}{
			{"+OK\r\n+QUEUED\r\n*1\r\n+OK\r\n", []string{"MULTI", "SET", "EXEC"}, nil, nil, true},
			{"+OK\r\n+QUEUED\r\n*1\r\n-ERR inner\r\n", []string{"MULTI", "SET", "EXEC"}, RedisError("ERR inner"), RedisError("ERR inner"), true},
			{"+OK\r\n+QUEUED\r\n+OK\r\n", []string{"MULTI", "SET", "DISCARD"}, nil, nil, true},
			{"+OK\r\n+QUEUED\r\n*1\r\n+OK\r\n+OK\r\n+QUEUED\r\n*1\r\n+OK\r\n", []string{"MULTI", "SET", "EXEC", "MULTI", "SET", "EXEC"}, nil, nil, true},
			{"$-1\r\n*-1\r\n+OK\r\n", []string{"GET", "BLPOP"}, nil, ErrNil, true}, // nil, of no EXEC, and UNWATCH
			{"+OK\r\n+QUEUED\r\n", []string{"MULTI", "SET"}, errTxOpen, errTxOpen, false},
			{"+OK\r\n-ERR boom\r\n", []string{"MULTI", "SET"}, RedisError("ERR boom"), RedisError("ERR boom"), false},
		} {
			for _, sendOnly := range []bool{true, false} {
				cli := open(once(watch + tc.replies))
				err := call(cli, func(conn *Conn) error {
					for _, cmd := range tc.cmds {
						var args []any
						switch cmd {
						case "SET":
							args = []any{"k", "v"}
						case "GET", "BLPOP":
							args = []any{"k", 1}
						}
						send := conn.Exec
						if sendOnly {
							send = conn.Send
						}
						if err := send(ctx, cmd, args...); err != nil {
							return err
						}
					}
					return nil
				})
				want, pooled := tc.read, tc.pooled
				if sendOnly {
					want = tc.sent
					if name == "Watch" && tc.cmds[0] == "MULTI" {
						want, pooled = errTxUnread, false
					}
				}
				if err != want {
					t.Errorf("%s, %v, only sent %v: got %v, want %v", name, tc.cmds, sendOnly, err, want)
				}
				if st := cli.Stats(); (st.Idle == 1) != pooled {
					t.Errorf("%s, %v, only sent %v: expect pooled %v, got %+v", name, tc.cmds, sendOnly, pooled, st)
				}
			}
		}
		// Leaving UNWATCH unread is fine once the callback has read EXEC.
		for _, readExec := range []bool{false, true} {
			cli := open(once("+OK\r\n+OK\r\n+QUEUED\r\n*-1\r\n+OK\r\n"))
			err := call(cli, func(conn *Conn) error {
				if name == "WithConn" {
					if err := conn.Exec(ctx, "WATCH", "w"); err != nil {
						return err
					}
				}
				for _, cmd := range [][]any{{"MULTI"}, {"SET", "k", "v"}, {"EXEC"}, {"UNWATCH"}} {
					if err := conn.Send(ctx, cmd[0].(string), cmd[1:]...); err != nil {
						return err
					}
				}
				for range 3 {
					if !readExec {
						break
					}
					if err := conn.RecvReply(ctx, func(*Reply) error { return nil }); err != nil {
						return err
					}
				}
				return nil
			})
			var want error
			if !readExec {
				want = errTxUnread
			}
			if err != want || (cli.Stats().Idle == 1) != readExec {
				t.Errorf("%s, EXEC read %v: got %v, want %v; pool %+v", name, readExec, err, want, cli.Stats())
			}
		}
	}

	// Client.Pipeline ends a transaction sent by hand the same way.
	for _, tc := range []struct {
		replies string
		cmds    []string
		want    error
	}{
		{"+OK\r\n+QUEUED\r\n*1\r\n+OK\r\n", []string{"MULTI", "SET", "EXEC"}, nil},
		{"+OK\r\n+QUEUED\r\n*1\r\n-ERR inner\r\n", []string{"MULTI", "SET", "EXEC"}, RedisError("ERR inner")},
		{"+OK\r\n+QUEUED\r\n", []string{"MULTI", "SET"}, errTxOpen},
		{"+OK\r\n+OK\r\n+QUEUED\r\n*1\r\n+OK\r\n", []string{"WATCH", "MULTI", "SET", "EXEC"}, errTxUnread},
		{"+OK\r\n+OK\r\n", []string{"WATCH", "UNWATCH"}, nil},
	} {
		cli := open(once(tc.replies))
		err := cli.Pipeline(ctx, func(p *Pipeline) error {
			for _, cmd := range tc.cmds {
				switch cmd {
				case "SET":
					p.Send(cmd, "k", "v")
				case "WATCH":
					p.Send(cmd, "k")
				default:
					p.Send(cmd)
				}
			}
			return nil
		})
		if err != tc.want {
			t.Errorf("Pipeline, %v: got %v, want %v", tc.cmds, err, tc.want)
		}
		if st := cli.Stats(); (st.Idle == 1) != (tc.want == nil || tc.want == RedisError("ERR inner")) {
			t.Errorf("Pipeline, %v: got %+v", tc.cmds, st)
		}
	}

	// A Send that was refused does not make it send a transaction after
	// WATCH that it would not send otherwise.
	for name, call := range map[string]func(cli *Client, fn func(p *Pipeline)) error{
		"Pipeline": func(cli *Client, fn func(p *Pipeline)) error {
			return cli.Pipeline(ctx, func(p *Pipeline) error { fn(p); return nil })
		},
		"WithConn": func(cli *Client, fn func(p *Pipeline)) error {
			return cli.WithConn(ctx, func(conn *Conn) error {
				p, err := conn.Pipeline(ctx)
				if err != nil {
					return err
				}
				fn(p)
				return nil
			})
		},
	} {
		cw := &captureWriteConn{FakeConn: FakeConn{reply: []byte("+OK\r\n")}}
		cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
			return NewConn(cw, WithReadTimeout(0), WithWriteTimeout(0))
		}))
		t.Cleanup(func() { cli.Close() })
		err := call(cli, func(p *Pipeline) {
			p.Send("SET", "a", "1") // not sent either
			p.Send("WATCH", "k")
			p.Send("MULTI")
			p.Send("SET", "k", "v")
			p.Send("EXEC")
			p.Send("SET", "b", time.Second)
		})
		if !errors.Is(err, ErrInvalidArgType) || cw.buf.Len() != 0 {
			t.Errorf("%s: got %v, with %q written", name, err, cw.buf.String())
		}
	}

	// The error of a Send that the Pipeline kept comes before an error
	// reply, and a reply that does not come is the error of the call.
	cli := open(once("-ERR boom\r\n"))
	err := cli.WithConn(ctx, func(conn *Conn) error {
		p, err := conn.Pipeline(ctx)
		if err != nil {
			return err
		}
		p.Send("SET", "a", "1")
		p.Send("SET", "b", time.Second)
		return nil
	})
	if !errors.Is(err, ErrInvalidArgType) {
		t.Errorf("expect the error of the Send, got %v", err)
	}
	cli = open(once("+OK\r\n"))
	err = cli.WithConn(ctx, func(conn *Conn) error {
		for range 2 {
			if err := conn.Send(ctx, "SET", "a", "1"); err != nil {
				return err
			}
		}
		return nil
	})
	if err != io.EOF {
		t.Errorf("expect the error of the read, got %v", err)
	}
	// An error at any depth of a reply that is discarded is the error of
	// the call.
	cli = open(once("*2\r\n:1\r\n*1\r\n*2\r\n+OK\r\n-ERR deep\r\n"))
	err = cli.WithConn(ctx, func(conn *Conn) error {
		return conn.Send(ctx, "EVAL", "return {1, {{'OK', redis.pcall('INCR', 's')}}}", 0)
	})
	if err != RedisError("ERR deep") {
		t.Errorf("expect the error in the reply, got %v", err)
	}
	// The end of the context of one Pipeline is not that of the next one,
	// whose caller asks errors.Is about its own.
	cli = open(loop)
	err = cli.WithConn(ctx, func(conn *Conn) error {
		ctx1, cancel := context.WithCancel(ctx)
		defer cancel()
		p1, err := conn.Pipeline(ctx1)
		if err != nil {
			return err
		}
		cancel()
		p1.Send("SET", "a", "1")
		_, err = conn.Pipeline(ctx)
		if err == nil || errors.Is(err, context.Canceled) || err.Error() != "redisgo: a Send of the Pipeline before this one failed: context canceled" {
			t.Errorf("expect the error of the first Pipeline, which is not context.Canceled, got %v", err)
		}
		return nil
	})
	if err != nil {
		t.Errorf("expect nil after the callback saw the error, got %v", err)
	}
	for _, of := range []error{context.Canceled, context.DeadlineExceeded, fmt.Errorf("send: %w", context.DeadlineExceeded)} {
		if err := error(&sendError{of}); errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%v: expect neither context error", err)
		}
	}
	if err := error(&sendError{fmt.Errorf("send: %w", ErrPending)}); !errors.Is(err, ErrPending) {
		t.Errorf("%v: expect ErrPending", err)
	}
	// A second Pipeline of the Conn returns the error that the first one
	// kept and no call returned, which would be lost with it.
	cli = open(loop)
	err = cli.WithConn(ctx, func(conn *Conn) error {
		p1, err := conn.Pipeline(ctx)
		if err != nil {
			return err
		}
		p1.Send("SET", "b", time.Second)
		if _, err := conn.Pipeline(ctx); !errors.Is(err, ErrInvalidArgType) ||
			!strings.HasPrefix(err.Error(), "redisgo: a Send of the Pipeline before this one failed: redisgo: invalid argument: args[1] (time.Duration)") {
			t.Errorf("expect the error of the first Pipeline, got %v", err)
		}
		p2, err := conn.Pipeline(ctx) // which the callback has seen now
		if err != nil {
			return err
		}
		p2.Send("SET", "a", "1")
		return nil
	})
	if st := cli.Stats(); err != nil || st.Idle != 1 {
		t.Errorf("got %v, %+v", err, st)
	}
	// A Pipeline kept after the callback returned does nothing to the
	// call that gets its connection next.
	var kept *Pipeline
	_ = cli.WithConn(ctx, func(conn *Conn) error {
		kept, _ = conn.Pipeline(ctx)
		return nil
	})
	kept.Send("SET", "a", "b")
	if err := kept.Err(); !errors.Is(err, ErrClosed) {
		t.Errorf("a Pipeline kept: got %v", err)
	}
	kept.Send("SET", "a", "b")
	for range 2 {
		if err := cli.WithConn(ctx, func(conn *Conn) error { return conn.Exec(ctx, "PING") }); err != nil {
			t.Errorf("after a Pipeline kept: got %v", err)
		}
	}

	// A write that failed in a Send of the Pipeline, which kept the error.
	for _, seen := range []bool{false, true} {
		cli := open(func() net.Conn { return &failConn{} })
		err := cli.WithConn(ctx, func(conn *Conn) error {
			p, err := conn.Pipeline(ctx)
			if err != nil {
				return err
			}
			p.Send("SET", "k", strings.Repeat("v", 64)) // more than the buffer holds
			if seen && p.Err() == nil {
				t.Error("expect the write to fail")
			}
			return nil
		})
		if seen && err != nil || !seen && (err == nil || err.Error() != "write failed") {
			t.Errorf("seen %v: got %v", seen, err)
		}
	}
	// A callback in push mode must read its own command replies.
	cli = open(func() net.Conn { return &FakeConn{} })
	if err := cli.WithConn(ctx, func(conn *Conn) error { return conn.Send(ctx, "SUBSCRIBE", "ch") }); !errors.Is(err, ErrPending) {
		t.Fatalf("SUBSCRIBE: got %v", err)
	}
}
