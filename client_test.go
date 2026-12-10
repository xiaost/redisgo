package redisgo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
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

// blockingClient returns a Client of a server that replies to GET alone, and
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
				if bytes.Contains(buf[:n], []byte("\r\nGET\r\n")) {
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
