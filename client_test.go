package redisgo

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"
)

func TestClientPoolLifecycleAndStats(t *testing.T) {
	var now time.Time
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
	cli.nowfunc = func() time.Time { return now }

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
	now = now.Add(2 * time.Second)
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
	now = now.Add(3 * time.Second)
	if err := cli.WithConn(ctx, func(c *Conn) error { return nil }); err != nil {
		t.Fatal(err)
	}
	// Dialed just now? Wait: reused was dialed at now=2s, then now became 5s (>2s lifetime),
	// so get closed it and dialed a fresh one at 5s. Advance again inside WithConn:
	if err := cli.WithConn(ctx, func(c *Conn) error {
		now = now.Add(3 * time.Second)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if st := cli.Stats(); st.Open != 0 || st.Idle != 0 {
		t.Fatalf("conn exceeding maxConnTime should be closed on put: %+v", st)
	}
}

func TestClientHealthCheck(t *testing.T) {
	var now time.Time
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
	cli.nowfunc = func() time.Time { return now }
	ctx := context.Background()

	if err := cli.Exec(ctx, "SET", "k", "v"); err != nil {
		t.Fatal(err)
	}
	if dials != 1 {
		t.Fatalf("expect 1 dial, got %d", dials)
	}
	// Advance past healthCheck interval: conn 1 fails PING -> replaced with conn 2.
	now = now.Add(6 * time.Second)
	if s, err := cli.String(ctx, "PING"); err != nil || s != "PONG" {
		t.Fatalf("expect healthy redial, got %q %v", s, err)
	}
	if dials != 2 {
		t.Fatalf("expect 2 dials after failed health check, got %d", dials)
	}
	// Within healthCheck interval: no PING probe is sent, directly consumes "+OK\r\n".
	now = now.Add(1 * time.Second)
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
	if err := cli2.Exec(ctx, "SELECT", 2); err != nil {
		t.Fatal(err)
	}
	if st := cli2.Stats(); st.Idle != 0 || st.Open != 0 {
		t.Fatalf("session-changed conn should not be pooled: %+v", st)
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
	now := time.Unix(1000, 0)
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
	cli.nowfunc = func() time.Time { return now }

	if err := cli.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	if dials != 1 {
		t.Fatalf("expect 1 dial, got %d", dials)
	}

	now = now.Add(2 * time.Second)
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
	if err := c.Run(ctx, nilScript.Cmd(nil)); err != ErrInvalidArgType {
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
	if st := cli.Stats(); st != (PoolStats{Open: 1, Idle: 1}) {
		t.Fatalf("expect one idle conn, got %+v", st)
	}
	// Stats samples the two counters apart: here a conn is put back between
	// reading a stale Open of 0 and reading Idle.
	cli.active.Add(-1)
	st := cli.Stats()
	cli.active.Add(1)
	if st != (PoolStats{}) {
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
