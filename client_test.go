package redisgo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type slowConn struct {
	FakeConn
	now, hold *time.Duration
	pings     *int
	pong      bool
}

func (c *slowConn) Read(b []byte) (int, error) {
	*c.now += *c.hold
	if c.pong {
		c.pong = false
		return copy(b, "+PONG\r\n"), nil
	}
	return c.FakeConn.Read(b)
}

func (c *slowConn) Write(b []byte) (int, error) {
	n := bytes.Count(b, []byte("PING"))
	*c.pings += n
	c.pong = n > 0
	return len(b), nil
}

func hangAfterFirst(firstReply string) net.Conn {
	client, server := net.Pipe()
	go func() {
		defer server.Close()
		buf := make([]byte, 128)
		if _, err := server.Read(buf); err != nil {
			return
		}
		_, _ = server.Write([]byte(firstReply))
		_, _ = io.Copy(io.Discard, server)
	}()
	return client
}

// blockingClient returns a Client of a server that replies to GET and WATCH, and
// sends on blocked for each write of the Client that has a blocking command.
func blockingClient(t *testing.T) (cli *Client, blocked <-chan struct{}, dials *atomic.Int32) {
	t.Helper()
	blockedc := make(chan struct{}, 16)
	dials = new(atomic.Int32)
	cli = openDialClient(t, func(context.Context) (*Conn, error) {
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
		return NewConn(client, WithReadTimeout(5*time.Second), WithWriteTimeout(5*time.Second))
	})
	return cli, blockedc, dials
}

func TestClientPoolLifecycleAndStats(t *testing.T) {
	ctx := context.Background()

	t.Run("MaxActive, Stats, and dedicated Dial", func(t *testing.T) {
		cli := openFakeClient(t, "+OK\r\n", WithMaxIdle(1), WithMaxActive(2))
		ready, release := make(chan struct{}, 2), make(chan struct{})
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() {
				if err := cli.WithConn(ctx, func(*Conn) error { ready <- struct{}{}; <-release; return nil }); err != nil {
					t.Error(err)
				}
			})
		}
		<-ready
		<-ready
		if st := cli.Stats(); st.Open != 2 || st.InUse != 2 || st.Idle != 0 {
			t.Fatalf("active stats: %+v", st)
		}
		tctx, cancel := context.WithTimeout(ctx, 15*time.Millisecond)
		err := cli.Exec(tctx, Cmd("PING"))
		cancel()
		if err != context.DeadlineExceeded {
			t.Fatalf("waiting for slot: %v", err)
		}
		dedicated, err := cli.Dial(ctx, WithReadTimeout(0))
		if err != nil {
			t.Fatalf("Client.Dial blocked: %v", err)
		}
		dedicated.Close()
		close(release)
		wg.Wait()
		if st := cli.Stats(); st.Open != 1 || st.InUse != 0 || st.Idle != 1 ||
			st.Dials != 2 || st.WaitCount != 1 || st.WaitDuration <= 0 || st.MaxIdleClosed != 1 {
			t.Fatalf("after release: %+v", st)
		}
		cli.active.Add(-1)
		st := cli.Stats()
		cli.active.Add(1)
		if st != (PoolStats{Dials: 2, WaitCount: 1, WaitDuration: st.WaitDuration, MaxIdleClosed: 1}) {
			t.Fatalf("clamped Idle: %+v", st)
		}
	})

	t.Run("WaitStats", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cli := openFakeClient(t, "+OK\r\n", WithMaxActive(1))
			for i, fail := range []bool{false, true} {
				held, done := make(chan struct{}), make(chan struct{})
				go func() {
					_ = cli.WithConn(ctx, func(c *Conn) error {
						close(held)
						<-done
						if fail {
							return c.Exec(ctx, Cmd("SELECT", 1))
						}
						return nil
					})
				}()
				<-held
				errc := make(chan error, 1)
				go func() { errc <- cli.Exec(ctx, Cmd("PING")) }()
				synctest.Wait()
				time.Sleep(time.Second)
				close(done)
				mustNoErr(t, <-errc)
				want := PoolStats{Open: 1, Idle: 1, Dials: uint64(i + 1), WaitCount: uint64(i + 1), WaitDuration: time.Duration(i+1) * time.Second}
				if st := cli.Stats(); st != want {
					t.Fatalf("wait %d: %+v want %+v", i+1, st, want)
				}
			}
			mustExec(t, cli, ctx, Cmd("PING"))
			if st := cli.Stats(); st.WaitCount != 2 || st.WaitDuration != 2*time.Second {
				t.Fatalf("waits=%+v", st)
			}
		})
	})

	t.Run("race and state guards", func(t *testing.T) {
		wire1 := &scriptedConn{data: []byte("+PONG\r\n")}
		var c1 *Client
		c1 = openDialClient(t, func(context.Context) (*Conn, error) { c1.Close(); return NewConn(wire1) })
		if err := c1.Exec(ctx, Cmd("PING")); err != ErrClosed || wire1.written.Len() != 0 || !wire1.closed || c1.Stats().Open != 0 {
			t.Fatalf("closed while dialing: err=%v closed=%v %+v", err, wire1.closed, c1.Stats())
		}

		c2 := openDialClient(t, func(ctx context.Context) (*Conn, error) {
			conn, _ := NewConn(&scriptedConn{data: []byte(":1\r\n+PONG\r\n")})
			if err := conn.Exec(ctx, Cmd("CLIENT", "KILL", "ID", 7)); err != nil {
				conn.Close()
				return nil, err
			}
			return conn, nil
		})
		if s, err := c2.String(ctx, Cmd("PING")); err != nil || s != "PONG" || c2.Stats().Dials != 1 || c2.Stats().Open != 0 {
			t.Fatalf("dialer state: s=%q err=%v %+v", s, err, c2.Stats())
		}

		synctest.Test(t, func(t *testing.T) {
			wire := &scriptedConn{data: []byte("+PONG\r\n")}
			var armed atomic.Bool
			wctx, cancel := context.WithCancel(ctx)
			defer cancel()
			cli := openDialClient(t, func(context.Context) (*Conn, error) { return NewConn(wire) }, WithMaxActive(1))
			cli.clock = func() time.Duration {
				if armed.Load() {
					cancel()
				}
				return 0
			}
			held, release, heldErr, errc := make(chan struct{}), make(chan struct{}), make(chan error, 1), make(chan error, 1)
			go func() { heldErr <- cli.WithConn(ctx, func(*Conn) error { close(held); <-release; return nil }) }()
			<-held
			go func() { errc <- cli.Exec(wctx, Cmd("PING")) }()
			synctest.Wait()
			armed.Store(true)
			close(release)
			if err, herr := <-errc, <-heldErr; err != context.Canceled || herr != nil || wire.written.Len() != 0 || cli.Stats().Idle != 1 {
				t.Fatalf("wait ctx: err=%v herr=%v sent=%q %+v", err, herr, wire.written.String(), cli.Stats())
			}
		})

		c3 := openFakeClient(t, "+OK\r\n", WithMaxIdle(0))
		mustExec(t, c3, ctx, Cmd("PING"))
		if err := c3.WithConn(ctx, func(*Conn) error { return c3.Close() }); err != nil || c3.Stats().MaxIdleClosed != 1 || c3.Stats().Open != 0 {
			t.Fatalf("return after Close: err=%v %+v", err, c3.Stats())
		}

		wire4 := &scriptedConn{}
		c4 := openDialClient(t, func(context.Context) (*Conn, error) { return NewConn(wire4) }, WithMaxConnTime(time.Hour))
		var closeOnPut atomic.Bool
		c4.clock = func() time.Duration {
			if closeOnPut.Swap(false) {
				c4.Close()
			}
			return 0
		}
		if err := c4.WithConn(ctx, func(*Conn) error { closeOnPut.Store(true); return nil }); err != nil || c4.Stats().Open != 0 || !wire4.closed {
			t.Fatalf("closed on put: err=%v %+v closed=%v", err, c4.Stats(), wire4.closed)
		}

		wire5 := &scriptedConn{data: []byte("+OK\r\n")}
		c5 := openDialClient(t, func(context.Context) (*Conn, error) { return NewConn(wire5) }, WithMaxIdleTime(time.Hour))
		mustExec(t, c5, ctx, Cmd("SET", "k", "v"))
		written := wire5.written.Len()
		closeOnGet := true
		c5.clock = func() time.Duration {
			if closeOnGet {
				closeOnGet = false
				c5.Close()
			}
			return 0
		}
		if err := c5.Exec(ctx, Cmd("SET", "k", "w")); err != ErrClosed || wire5.written.Len() != written || !wire5.closed || c5.Stats().Open != 0 {
			t.Fatalf("closed on take: err=%v closed=%v %+v", err, wire5.closed, c5.Stats())
		}

		dctx, dcancel := context.WithCancel(ctx)
		defer dcancel()
		wire6 := &scriptedConn{data: []byte("+OK\r\n")}
		c6 := openDialClient(t, func(context.Context) (*Conn, error) {
			dcancel()
			return NewConn(wire6, WithReadTimeout(0), WithWriteTimeout(0))
		})
		if err := c6.Exec(dctx, Cmd("SET", "k", "v")); err != context.Canceled || wire6.written.Len() != 0 {
			t.Fatalf("dial ended ctx: err=%v wrote=%q", err, wire6.written.String())
		}

		wire7 := &FakeConn{reply: []byte("+OK\r\n")}
		c7 := openDialClient(t, func(context.Context) (*Conn, error) { return NewConn(wire7) })
		var kept *Conn
		if err := c7.WithConn(ctx, func(c *Conn) error { kept = c; c.pd++; return nil }); err != nil || !wire7.closed || c7.Stats().Idle != 0 || kept.disown() {
			t.Fatalf("unread reply: err=%v closed=%v %+v", err, wire7.closed, c7.Stats())
		}

		synctest.Test(t, func(t *testing.T) {
			resume, canceled, result := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			cli := openDialClient(t, func(ctx context.Context) (*Conn, error) {
				<-ctx.Done()
				close(canceled)
				<-resume
				return nil, ctx.Err()
			}, WithMaxActive(1))
			go func() { result <- cli.Exec(t.Context(), Cmd("PING")) }()
			synctest.Wait()
			cli.Close()
			synctest.Wait()
			<-canceled
			if cli.Stats().Open != 1 || len(cli.slots) != 1 {
				t.Fatalf("slot released early: %+v", cli.Stats())
			}
			close(resume)
			if err := <-result; err != ErrClosed || cli.Stats().Open != 0 || len(cli.slots) != 0 {
				t.Fatalf("after dial returned: err=%v %+v", err, cli.Stats())
			}
		})

		dials := 0
		c8 := openDialClient(t, func(context.Context) (*Conn, error) {
			if dials++; dials == 1 {
				panic("boom")
			}
			return NewConn(&FakeConn{reply: []byte("+OK\r\n")})
		}, WithMaxActive(1))
		func() { defer func() { _ = recover() }(); _ = c8.Exec(ctx, Cmd("PING")) }()
		if c8.Stats() != (PoolStats{}) {
			t.Fatalf("after panic: %+v", c8.Stats())
		}
		mustExec(t, c8, ctx, Cmd("PING"))
	})
}

func TestClientPoolExpiration(t *testing.T) {
	ctx := context.Background()

	t.Run("MaxIdleTime and MaxConnTime", func(t *testing.T) {
		var now time.Duration
		cli := openClockClient(t, &now, func(context.Context) (*Conn, error) {
			return NewConn(&FakeConn{reply: []byte("+OK\r\n")}, WithReadTimeout(0), WithWriteTimeout(0))
		}, WithMaxIdle(1), WithMaxIdleTime(time.Second), WithMaxConnTime(2*time.Second))

		var c0, reused *Conn
		_ = cli.WithConn(ctx, func(c *Conn) error { c0 = c; return nil })
		now += 2 * time.Second
		_ = cli.WithConn(ctx, func(c *Conn) error { reused = c; return nil })
		if reused == c0 {
			t.Fatal("expired idle conn reused")
		}
		now += 3 * time.Second
		mustNoErr(t, cli.WithConn(ctx, func(*Conn) error { now += 3 * time.Second; return nil }))
		if st := cli.Stats(); st.Open != 0 || st.Idle != 0 || st.Dials != 3 || st.MaxIdleTimeClosed != 2 || st.MaxConnTimeClosed != 1 {
			t.Fatalf("stats=%+v", st)
		}

		now = 0
		cli2 := openClockClient(t, &now, func(context.Context) (*Conn, error) { return NewConn(&FakeConn{reply: []byte("+OK\r\n")}) }, WithMaxIdleTime(0), WithMaxConnTime(time.Minute))
		for _, step := range []time.Duration{0, time.Minute, 1} {
			now += step
			mustExec(t, cli2, ctx, Cmd("PING"))
		}
		if st := cli2.Stats(); st.Dials != 2 || st.MaxConnTimeClosed != 1 || st.MaxIdleTimeClosed != 0 {
			t.Fatalf("MaxConnTime borrow: %+v", st)
		}
	})

	t.Run("Default MaxIdleTime and clock reads", func(t *testing.T) {
		var now time.Duration
		var clockReads, dials int
		open := func(ops ...Option) *Client {
			dials, clockReads = 0, 0
			cli := openDialClient(t, func(context.Context) (*Conn, error) { dials++; return NewConn(&FakeConn{reply: []byte("+OK\r\n")}) }, ops...)
			cli.clock = func() time.Duration { clockReads++; return now }
			return cli
		}
		cli := open()
		mustExec(t, cli, ctx, Cmd("PING"))
		now += 5 * time.Minute
		mustExec(t, cli, ctx, Cmd("PING"))
		if dials != 1 {
			t.Fatalf("within 5m: dials=%d", dials)
		}
		now += 5*time.Minute + 1
		mustExec(t, cli, ctx, Cmd("PING"))
		if dials != 2 || cli.Stats().MaxIdleTimeClosed != 1 {
			t.Fatalf("past 5m: dials=%d %+v", dials, cli.Stats())
		}
		clockReads = 0
		for range 10 {
			mustExec(t, cli, ctx, Cmd("PING"))
		}
		if clockReads != 10 {
			t.Fatalf("clockReads=%d", clockReads)
		}

		cli0 := open(WithMaxIdleTime(0))
		mustExec(t, cli0, ctx, Cmd("PING"))
		now += 24 * time.Hour
		mustExec(t, cli0, ctx, Cmd("PING"))
		if dials != 1 || clockReads != 0 {
			t.Fatalf("MaxIdleTime(0): dials=%d clockReads=%d", dials, clockReads)
		}
	})

	t.Run("Idle time since last use", func(t *testing.T) {
		var now, hold time.Duration
		var clockReads, dials, pings int
		open := func(ops ...Option) *Client {
			now, hold, clockReads, dials, pings = 0, 0, 0, 0, 0
			cli := openDialClient(t, func(context.Context) (*Conn, error) {
				dials++
				return NewConn(&slowConn{FakeConn: FakeConn{reply: []byte("+OK\r\n")}, now: &now, hold: &hold, pings: &pings}, WithReadTimeout(30*time.Second))
			}, ops...)
			cli.clock = func() time.Duration { clockReads++; return now }
			return cli
		}

		cli := open()
		mustExec(t, cli, ctx, Cmd("GET", "k"))
		now += 4 * time.Minute
		_ = cli.WithConn(ctx, func(*Conn) error { return nil })
		_ = cli.Pipeline(ctx, func(Pipeline) error { return nil })
		if err := cli.Exec(ctx, Cmd("GET", struct{}{})); !errors.Is(err, ErrInvalidArgument) {
			t.Fatal(err)
		}
		now += 4 * time.Minute
		mustExec(t, cli, ctx, Cmd("GET", "k"))
		if dials != 2 || cli.Stats().MaxIdleTimeClosed != 1 {
			t.Fatalf("unused reset idle: dials=%d %+v", dials, cli.Stats())
		}

		bctx, bcancel := context.WithCancel(ctx)
		defer bcancel()
		clockReads, hold = 0, 6*time.Minute
		mustExec(t, cli, bctx, Cmd("BLPOP", "queue", 600).Blocking())
		hold = 0
		mustExec(t, cli, ctx, Cmd("GET", "k"))
		if clockReads != 3 || dials != 2 { // 2 for BLPOP + 1 for GET
			t.Fatalf("after BLPOP: clockReads=%d dials=%d", clockReads, dials)
		}

		clockReads, hold = 0, 3*time.Minute
		if err := cli.WithConn(ctx, func(c *Conn) error {
			if err := c.Exec(ctx, Cmd("GET", "k")); err != nil {
				return err
			}
			return c.Exec(ctx, Cmd("GET", "k"))
		}); err != nil || clockReads != 2 {
			t.Fatalf("multi-trip clockReads=%d err=%v", clockReads, err)
		}
		hold, clockReads = 0, 0
		mustExec(t, cli, ctx, Cmd("GET", "k"))
		if dials != 2 || clockReads != 1 {
			t.Fatalf("after multi-trip: dials=%d clockReads=%d", dials, clockReads)
		}

		cli = open(WithHealthCheck(time.Minute))
		mustExec(t, cli, ctx, Cmd("GET", "k"))
		hold = 2 * time.Minute
		mustExec(t, cli, bctx, Cmd("BLPOP", "queue", 120).Blocking())
		hold = 0
		mustExec(t, cli, ctx, Cmd("GET", "k"))
		if pings != 0 {
			t.Fatalf("unexpected probe: %d", pings)
		}
		now += time.Minute
		if err := cli.WithConn(ctx, func(*Conn) error { return nil }); err != nil || pings != 1 {
			t.Fatalf("probe after 1m idle: pings=%d err=%v", pings, err)
		}
		now += 30 * time.Second
		mustExec(t, cli, ctx, Cmd("GET", "k"))
		if pings != 1 || dials != 1 {
			t.Fatalf("probe 30s later: pings=%d dials=%d", pings, dials)
		}
	})
}

func TestClientHealthCheck(t *testing.T) {
	ctx := context.Background()

	t.Run("replace dead and bound by read timeout", func(t *testing.T) {
		var now time.Duration
		dials := 0
		cli := openClockClient(t, &now, func(context.Context) (*Conn, error) {
			if dials++; dials == 1 {
				return newTestConn("+OK\r\n", 0), nil
			}
			return newTestConn("+PONG\r\n+OK\r\n", 0), nil
		}, WithMaxIdle(1), WithHealthCheck(5*time.Second))

		mustExec(t, cli, ctx, Cmd("SET", "k", "v"))
		now += 6 * time.Second
		if s, err := cli.String(ctx, Cmd("PING")); err != nil || s != "PONG" || dials != 2 {
			t.Fatalf("s=%q err=%v dials=%d", s, err, dials)
		}
		now += time.Second
		mustExec(t, cli, ctx, Cmd("SET", "k2", "v2"))
		if dials != 2 {
			t.Fatalf("unexpected probe: dials=%d", dials)
		}

		synctest.Test(t, func(t *testing.T) {
			var now2 time.Duration
			dials2 := 0
			cli2 := openClockClient(t, &now2, func(context.Context) (*Conn, error) {
				if dials2++; dials2 > 1 {
					return NewConn(&FakeConn{reply: []byte("+OK\r\n")})
				}
				return NewConn(hangAfterFirst("+OK\r\n"), WithReadTimeout(30*time.Millisecond))
			}, WithHealthCheck(time.Second))
			lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			mustExec(t, cli2, lctx, Cmd("GET", "k"))
			now2 += 2 * time.Second
			start := time.Now()
			mustExec(t, cli2, lctx, Cmd("GET", "k"))
			if dials2 != 2 || time.Since(start) > time.Second {
				t.Fatalf("dials=%d took=%v", dials2, time.Since(start))
			}
		})
	})

	t.Run("deadline does not redial or probe second conn", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			now := 1000 * time.Second
			dials := 0
			cli := openClockClient(t, &now, func(context.Context) (*Conn, error) {
				dials++
				return NewConn(hangAfterFirst("+PONG\r\n"), WithReadTimeout(5*time.Second), WithWriteTimeout(5*time.Second))
			}, WithMaxIdle(1), WithHealthCheck(time.Second))
			mustExec(t, cli, ctx, Cmd("PING"))
			now += 2 * time.Second
			tctx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
			defer cancel()
			if err := cli.Exec(tctx, Cmd("GET", "k")); err != context.DeadlineExceeded || dials != 1 || cli.Stats().Open != 0 {
				t.Fatalf("err=%v dials=%d %+v", err, dials, cli.Stats())
			}
		})

		defer func(lag time.Duration) { ctxLag = lag }(ctxLag)
		ctxLag = 5 * time.Millisecond
		var now time.Duration
		cli := openClockClient(t, &now, func(context.Context) (*Conn, error) {
			return NewConn(&scriptedConn{data: []byte("+OK\r\n"), loop: true, enforceDeadline: true}, WithReadTimeout(0), WithWriteTimeout(0))
		}, WithHealthCheck(time.Second))
		mustNoErr(t, cli.WithConn(ctx, func(*Conn) error { return cli.Exec(ctx, Cmd("PING")) }))
		now += 2 * time.Second
		pctx := &fakeCtx{deadline: time.Now().Add(-time.Second), done: make(chan struct{})}
		if err := cli.Exec(pctx, Cmd("PING")); err != context.DeadlineExceeded {
			t.Fatalf("got %v", err)
		}
		if st := cli.Stats(); st.Dials != 2 || st.Open != 1 || st.Idle != 1 {
			t.Fatalf("expect one conn probed and closed, got %+v", st)
		}
	})

	t.Run("cancellation during and after probe", func(t *testing.T) {
		wire := &scriptedConn{data: []byte("+PONG\r\n+PONG\r\n+OK\r\n"), chunk: len("+PONG\r\n")}
		hook := &hookConn{Conn: wire}
		var now time.Duration
		cli := openClockClient(t, &now, func(context.Context) (*Conn, error) { return NewConn(hook) }, WithHealthCheck(time.Second))
		mustExec(t, cli, t.Context(), Cmd("PING"))
		now += 2 * time.Second
		cctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		hook.afterRead = cancel
		if err := cli.Exec(cctx, Cmd("SET", "k", "v")); err != context.Canceled || strings.Contains(wire.written.String(), "SET") {
			t.Fatalf("canceled during read: err=%v sent=%q", err, wire.written.String())
		}

		for _, end := range []string{"cancel", "Close"} {
			w := &scriptedConn{data: []byte("+OK\r\n+PONG\r\n+OK\r\n")}
			var now2 time.Duration
			c := openClockClient(t, &now2, func(context.Context) (*Conn, error) { return NewConn(w) }, WithHealthCheck(time.Second))
			mustExec(t, c, ctx, Cmd("SET", "k", "v"))
			w.written.Reset()
			now2 += 2 * time.Second
			ectx := newEndingCtx()
			want, then, idle := error(context.Canceled), ectx.cancel, 1
			if end == "Close" {
				want, then, idle = ErrClosed, func() { c.Close() }, 0
			}
			ectx.arm(1, then)
			if err := c.Exec(ectx, Cmd("SET", "k", "v")); err != want || w.written.String() != tcmd(tstr("PING")) || c.Stats().Dials != 1 || c.Stats().Idle != idle {
				t.Fatalf("%s: err=%v sent=%q %+v", end, err, w.written.String(), c.Stats())
			}
		}

		const ping = "*1\r\n$4\r\nPING\r\n"
		for _, stage := range []string{"writing PING", "waiting for PONG", "partial PONG"} {
			for _, end := range []string{"cancel", "close"} {
				t.Run(stage+"/"+end, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						local, peer := net.Pipe()
						defer peer.Close()
						dials := 0
						cli := openDialClient(t, func(context.Context) (*Conn, error) {
							if dials++; dials == 1 {
								return NewConn(local, WithReadTimeout(0), WithWriteTimeout(0))
							}
							return newTestConn("+PONG\r\n", 0), nil
						}, WithMaxActive(1), WithHealthCheck(time.Second))
						_ = cli.WithConn(t.Context(), func(*Conn) error { return nil })
						time.Sleep(2 * time.Second)
						bctx, cancel := context.WithCancel(t.Context())
						defer cancel()
						if end == "close" {
							bctx = context.Background()
						}
						result := make(chan error, 1)
						go func() { result <- cli.Exec(bctx, Cmd("SET", "k", "v")) }()
						frame := make([]byte, len(ping))
						if stage == "writing PING" {
							frame = frame[:1]
						}
						if _, err := io.ReadFull(peer, frame); err != nil || string(frame) != ping[:len(frame)] {
							t.Fatalf("probe: %q, %v", frame, err)
						}
						if stage == "partial PONG" {
							_, _ = io.WriteString(peer, "+PO")
						}
						synctest.Wait()
						want := context.Canceled
						if end == "close" {
							cli.Close()
							want = ErrClosed
						} else {
							cancel()
						}
						synctest.Wait()
						select {
						case err := <-result:
							if err != want {
								t.Fatalf("got %v, want %v", err, want)
							}
						default:
							t.Fatal("still blocked")
						}
						if st := cli.Stats(); st.Open != 0 || st.Idle != 0 || st.Dials != 1 || len(cli.slots) != 0 {
							t.Fatalf("after probe: %+v slots=%d", st, len(cli.slots))
						}
						if rest, err := io.ReadAll(peer); len(rest) != 0 || err != nil {
							t.Fatalf("expected EOF: %q, %v", rest, err)
						}
						if end == "cancel" {
							mustExec(t, cli, t.Context(), Cmd("PING"))
							if dials != 2 {
								t.Fatalf("dials=%d", dials)
							}
						}
					})
				})
			}
		}
	})
}

func TestClientBlockingCommands(t *testing.T) {
	bg := context.Background()
	awaitErr := func(t *testing.T, errc <-chan error, want error, what string) {
		t.Helper()
		select {
		case err := <-errc:
			if err != want {
				t.Fatalf("%s: got %v, want %v", what, err, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: timed out", what)
		}
	}

	t.Run("extends read timeout and respects ctx deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const readTimeout, serverDelay = 20 * time.Millisecond, 100 * time.Millisecond
			cli := openDialClient(t, func(context.Context) (*Conn, error) {
				client, server := net.Pipe()
				go func() {
					defer server.Close()
					for buf := make([]byte, 128); ; {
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
			})
			cctx, cancel0 := context.WithCancel(bg)
			defer cancel0()
			if _, err := cli.Strings(cctx, Cmd("BLPOP", "queue", 1).Blocking()); err != ErrNil {
				t.Fatalf("BLPOP without deadline: %v", err)
			}
			dctx, cancel := context.WithTimeout(bg, 10*time.Second)
			defer cancel()
			if _, err := cli.Strings(dctx, Cmd("BLPOP", "queue", 1).Blocking()); err != ErrNil || cli.Stats().Dials != 1 {
				t.Fatalf("BLPOP 10s deadline: err=%v %+v", err, cli.Stats())
			}
			sctx, cancel2 := context.WithTimeout(bg, readTimeout)
			defer cancel2()
			if _, err := cli.Strings(sctx, Cmd("BLPOP", "queue", 1).Blocking()); err != context.DeadlineExceeded {
				t.Fatalf("BLPOP shorter deadline: %v", err)
			}
			for _, c := range []context.Context{bg, dctx} {
				if _, err := cli.Strings(c, Cmd("LPOP", "queue", 1)); !errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("LPOP read timeout: %v", err)
				}
			}
			cli.Close()
			time.Sleep(serverDelay)
		})
	})

	t.Run("canceled or deadline exceeded", func(t *testing.T) {
		for name, call := range map[string]func(*Client, context.Context) error{
			"Exec": func(c *Client, ctx context.Context) error { return c.Exec(ctx, Cmd("BLPOP", "q", 0).Blocking()) },
			"array": func(c *Client, ctx context.Context) error {
				_, e := c.Strings(ctx, Cmd("BLPOP", "q", 0).Blocking())
				return e
			},
			"string": func(c *Client, ctx context.Context) error {
				_, e := c.String(ctx, Cmd("BLMOVE", "a", "b", "LEFT", "RIGHT", 0).Blocking())
				return e
			},
			"Conn": func(c *Client, ctx context.Context) error {
				return c.WithConn(bg, func(cn *Conn) error { return cn.Exec(ctx, Cmd("XREAD", "BLOCK", 0, "STREAMS", "s", "$").Blocking()) })
			},
		} {
			for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
				synctest.Test(t, func(t *testing.T) {
					cli, blocked, _ := blockingClient(t)
					defer cli.Close()
					ctx, cancel := context.WithCancel(bg)
					if want == context.DeadlineExceeded {
						ctx, cancel = context.WithTimeout(bg, 20*time.Millisecond)
					} else {
						go func() { <-blocked; cancel() }()
					}
					errc := make(chan error, 1)
					go func() { errc <- call(cli, ctx) }()
					awaitErr(t, errc, want, name)
					cancel()
					if cli.Stats().Open != 0 {
						t.Fatalf("%s: open=%d", name, cli.Stats().Open)
					}
				})
			}
		}

		cli, _, dials := blockingClient(t)
		dials.Store(0)
		ctx, cancel := context.WithCancel(bg)
		var conn *Conn
		if err := cli.WithConn(ctx, func(c *Conn) error {
			conn = c
			ctx2, cancel2 := context.WithCancel(bg)
			defer cancel2()
			if err := c.Exec(ctx2, Cmd("GET", "k")); err != nil || c.ctx != nil || c.cctx != ctx {
				t.Errorf("WithConn ctx: %v %v %v", c.ctx, c.cctx, err)
			}
			return c.WithReply(ctx2, Cmd("GET", "k"), func(*Reply) error { return nil })
		}); err != nil || conn.ctx != nil || conn.cctx != nil {
			t.Fatalf("WithConn ctx leak: %v (%v %v)", err, conn.ctx, conn.cctx)
		}
		cancel()
		mustExec(t, cli, bg, Cmd("GET", "k"))
		if dials.Load() != 1 {
			t.Fatalf("dials=%d", dials.Load())
		}
	})

	t.Run("Close ends blocking command and wait for conn", func(t *testing.T) {
		for name, call := range map[string]func(*Client, context.Context) error{
			"Client ctx": func(c *Client, ctx context.Context) error {
				_, e := c.Strings(ctx, Cmd("BLPOP", "q", 0).Blocking())
				return e
			},
			"Conn ctx": func(c *Client, ctx context.Context) error {
				return c.WithConn(bg, func(cn *Conn) error { return cn.Exec(ctx, Cmd("BLPOP", "q", 0).Blocking()) })
			},
		} {
			cli, blocked, _ := blockingClient(t)
			ctx, cancel := context.WithCancel(bg)
			defer cancel()
			errc := make(chan error, 1)
			go func() { errc <- call(cli, ctx) }()
			<-blocked
			cli.Close()
			awaitErr(t, errc, ErrClosed, name)
			if cli.Stats().Open != 0 {
				t.Fatalf("%s: open=%d", name, cli.Stats().Open)
			}
		}

		synctest.Test(t, func(t *testing.T) {
			cli, blocked, _ := blockingClient(t)
			bctx, bcancel := context.WithCancel(bg)
			defer bcancel()
			errc := make(chan error, 1)
			go func() {
				errc <- cli.WithConn(bg, func(c *Conn) error {
					cli.Close()
					synctest.Wait()
					if err := c.Exec(bg, Cmd("GET", "k")); err != nil {
						return fmt.Errorf("GET: %w", err)
					}
					return c.Exec(bctx, Cmd("BLPOP", "q", 0).Blocking())
				})
			}()
			if err := <-errc; err != ErrClosed {
				t.Fatalf("Close before BLPOP: %v", err)
			}
			select {
			case <-blocked:
				t.Fatal("BLPOP was sent after Client.Close")
			default:
			}
		})

		synctest.Test(t, func(t *testing.T) {
			cli := openFakeClient(t, "+OK\r\n", WithMaxActive(1))
			release, held, errc := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			go func() { _ = cli.WithConn(bg, func(*Conn) error { close(held); <-release; return nil }) }()
			<-held
			go func() { errc <- cli.Exec(bg, Cmd("PING")) }()
			synctest.Wait()
			cli.Close()
			if err := <-errc; err != ErrClosed {
				t.Fatalf("Close wait: %v", err)
			}
			close(release)
		})
	})
}

func TestClientCloseAndNilSafety(t *testing.T) {
	ctx := context.Background()

	t.Run("nil Client, Script, and nil dialer conn", func(t *testing.T) {
		var nilCli *Client
		if nilCli.Stats() != (PoolStats{}) || nilCli.Close() != nil || nilCli.Exec(ctx, Cmd("PING")) != ErrClosed {
			t.Fatal("nil Client behavior")
		}
		if _, err := nilCli.Dial(ctx); err != ErrClosed {
			t.Fatalf("nil Dial: %v", err)
		}
		var nilScript *Script
		if nilScript.Hash() != "" || nilScript.Src() != "" {
			t.Fatal("nil Script non-empty")
		}
		c := newTestConn("+OK\r\n", 0)
		defer c.Close()
		if err := c.Exec(ctx, nilScript.Cmd(nil)); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("nil Script Cmd: %v", err)
		}

		cli := openDialClient(t, func(context.Context) (*Conn, error) { return nil, nil }, WithMaxActive(1))
		for range 2 {
			if err := cli.Exec(ctx, Cmd("PING")); err == nil {
				t.Fatal("expected error on (nil, nil)")
			}
		}
		if _, err := cli.Dial(ctx); err == nil || cli.Stats().Open != 0 {
			t.Fatalf("nil dialer: err=%v %+v", err, cli.Stats())
		}
	})

	t.Run("concurrent Close and zero allocs", func(t *testing.T) {
		for range 20 {
			cli := openFakeClient(t, "+OK\r\n", WithMaxIdle(4))
			var wg sync.WaitGroup
			for range 8 {
				wg.Go(func() {
					for range 100 {
						if err := cli.Exec(ctx, Cmd("SET", "k", "v")); err == ErrClosed {
							return
						} else if err != nil {
							t.Error(err)
							return
						}
					}
				})
			}
			if err := cli.Close(); err != nil || cli.Close() != nil {
				t.Fatal("Close failed")
			}
			wg.Wait()
			if st := cli.Stats(); st.Idle != 0 || st.Open != 0 {
				t.Fatalf("leaked: %+v", st)
			}
		}

		cli := openFakeClient(t, "+OK\r\n")
		if allocs := testing.AllocsPerRun(500, func() { mustExec(t, cli, ctx, Cmd("SET", "k", "v")) }); allocs != 0 {
			t.Fatalf("Client.Exec(Background) allocs=%v", allocs)
		}
	})

	t.Run("Client.Dial and creation cancellation", func(t *testing.T) {
		cli := openDialClient(t, func(context.Context) (*Conn, error) { return newTestConn("+PONG\r\n+PONG\r\n", 0), nil }, WithMaxActive(1))
		dctx, dcancel := context.WithCancel(t.Context())
		defer dcancel()
		independent, err := cli.Dial(dctx)
		mustNoErr(t, err)
		defer independent.Close()
		mustExec(t, cli, dctx, Cmd("PING"))
		dcancel()
		mustExec(t, cli, t.Context(), Cmd("PING"))
		if cli.Stats().Dials != 1 {
			t.Fatalf("dials=%d", cli.Stats().Dials)
		}
		cli.Close()
		if pong, err := independent.String(t.Context(), Cmd("PING")); err != nil || pong != "PONG" {
			t.Fatalf("independent conn: %q %v", pong, err)
		}

		synctest.Test(t, func(t *testing.T) {
			wire := newChanConn()
			cli := openDialClient(t, func(context.Context) (*Conn, error) { return NewConn(wire, WithReadTimeout(0), WithWriteTimeout(0)) })
			cctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			conn, err := cli.Dial(cctx)
			mustNoErr(t, err)
			defer conn.Close()
			result := make(chan error, 1)
			go func() { result <- conn.Exec(cctx, Cmd("BLPOP", "q", 0).Blocking()) }()
			synctest.Wait()
			cli.Close()
			synctest.Wait()
			select {
			case err := <-result:
				t.Fatalf("Client.Close ended Client.Dial wait: %v", err)
			default:
			}
			cancel()
			if err := <-result; err != context.Canceled {
				t.Fatalf("got %v", err)
			}
		})

		for _, before := range []bool{true, false} {
			cctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wire := new(scriptedConn)
			calls := 0
			cli := openDialClient(t, func(context.Context) (*Conn, error) { calls++; cancel(); return NewConn(wire) })
			if before {
				cancel()
			}
			conn, err := cli.Dial(cctx)
			if conn != nil {
				defer conn.Close()
			}
			if err != context.Canceled || conn != nil || before && calls != 0 || !before && (calls != 1 || !wire.closed) {
				t.Fatalf("before=%v: conn=%p err=%v calls=%d closed=%v", before, conn, err, calls, wire.closed)
			}
		}

		wire := new(scriptedConn)
		var dc *Client
		dc = openDialClient(t, func(context.Context) (*Conn, error) { dc.Close(); return NewConn(wire) })
		if conn, err := dc.Dial(t.Context()); err != ErrClosed || conn != nil || !wire.closed {
			t.Fatalf("close during dial: conn=%p err=%v closed=%v", conn, err, wire.closed)
		}

		for _, tc := range []struct {
			name string
			call func(*Client) error
		}{
			{"Exec", func(c *Client) error { return c.Exec(t.Context(), Cmd("PING")) }},
			{"Dial", func(c *Client) error { _, e := c.Dial(t.Context()); return e }},
			{"Subscribe", func(c *Client) error { _, e := c.Subscribe(t.Context(), "ch"); return e }},
			{"PSubscribe", func(c *Client) error { _, e := c.PSubscribe(t.Context(), "ch*"); return e }},
		} {
			synctest.Test(t, func(t *testing.T) {
				local, peer := net.Pipe()
				defer peer.Close()
				client, err := Open("cache:6379", WithPassword("pw"), WithMaxActive(1), WithReadTimeout(0), WithWriteTimeout(0), WithDialTimeout(0), netDialConn(local))
				mustNoErr(t, err)
				defer client.Close()
				result := make(chan error, 1)
				go func() { result <- tc.call(client) }()
				frame := tcmd(tstr("AUTH"), tstr("pw"))
				if buf := make([]byte, len(frame)); func() error { _, e := io.ReadFull(peer, buf); return e }() != nil {
					t.Fatalf("%s AUTH read failed", tc.name)
				}
				client.Close()
				synctest.Wait()
				if err := <-result; err != ErrClosed || client.Stats().Open != 0 || len(client.slots) != 0 {
					t.Fatalf("%s: err=%v %+v slots=%d", tc.name, err, client.Stats(), len(client.slots))
				}
				if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
					t.Fatalf("%s: expected EOF, got %v", tc.name, err)
				}
			})
		}
	})
}

func TestClientDialCustomOverrides(t *testing.T) {
	ctx := context.Background()
	dials, unsent := 0, false
	cli := openDialClient(t, func(ctx context.Context) (*Conn, error) {
		dials++
		conn, err := NewConn(&FakeConn{reply: []byte("+OK\r\n+OK\r\n")}, WithReadBuffer(3072), WithWriteBuffer(3072), WithReadTimeout(7*time.Second), WithWriteTimeout(9*time.Second))
		if err != nil {
			return nil, err
		}
		if err := conn.Exec(ctx, Cmd("PING")); err != nil || !unsent {
			return conn, err
		}
		return conn, conn.enqueue(&Command{name: "PING"}, sendQueued)
	})

	for _, op := range []ConnOption{WithReadTimeout(-time.Second), WithReadBuffer(0), WithWriteBuffer(0), WithReadBuffer(-1)} {
		if conn, err := cli.Dial(ctx, op); !errors.Is(err, ErrInvalidArgument) || conn != nil {
			t.Fatalf("invalid option: conn=%v err=%v", conn, err)
		}
	}
	if dials != 0 {
		t.Fatalf("invalid options dialed %d times", dials)
	}

	sizes := func(conn *Conn) [3]int { return [3]int{conn.br.sz, len(conn.br.b), conn.bw.Size()} }
	conn, err := cli.Dial(ctx, WithReadTimeout(0), WithReadBuffer(8192), WithWriteBuffer(4096))
	mustNoErr(t, err)
	if conn.br.timeout != 0 || conn.wtimeout != 9*time.Second || sizes(conn) != ([3]int{8192, 8192, 4096}) || conn.br.buffered() != len("+OK\r\n") || conn.Exec(ctx, Cmd("PING")) != nil {
		t.Fatalf("override failed: rt=%v wt=%v sizes=%v buf=%d", conn.br.timeout, conn.wtimeout, sizes(conn), conn.br.buffered())
	}
	conn.Close()

	conn2, err := cli.Dial(ctx, WithReadTimeout(time.Second))
	if err != nil || sizes(conn2) != ([3]int{3072, 3072, 3072}) {
		t.Fatalf("untouched sizes: err=%v %v", err, sizes(conn2))
	}
	conn2.Close()

	unsent = true
	conn4, err := cli.Dial(ctx, WithReadBuffer(8192))
	if err != nil || sizes(conn4) != ([3]int{8192, 8192, 3072}) || conn4.bw.Buffered() == 0 {
		t.Fatalf("unsent rbuf: err=%v %v buffered=%d", err, sizes(conn4), conn4.bw.Buffered())
	}
	conn4.Close()
	if _, err := cli.Dial(ctx, WithWriteBuffer(4096)); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("unsent wbuf: %v", err)
	}

	// Unusable *Conn from WithDialer (closed, pooled, or callback-active) is refused with ErrInvalidArgument.
	checkBadDialer := func(name string, df DialFunc, want error) {
		t.Helper()
		bad, err := Open("", WithDialer(df))
		mustNoErr(t, err)
		defer bad.Close()
		if c, derr := bad.Dial(ctx); c != nil || derr != want {
			t.Fatalf("%s Dial: conn=%v err=%v, want %v", name, c, derr, want)
		}
		if eerr := bad.Exec(ctx, Cmd("PING")); eerr != want {
			t.Fatalf("%s Exec: err=%v, want %v", name, eerr, want)
		}
	}
	checkBadDialer("closed", func(context.Context) (*Conn, error) {
		c := newTestConn("+PONG\r\n", 0)
		c.Close()
		return c, nil
	}, errClosedDialConn)
	mustNoErr(t, cli.WithConn(ctx, func(borrowed *Conn) error {
		checkBadDialer("pooled", func(context.Context) (*Conn, error) { return borrowed, nil }, errInUseDialConn)
		return nil
	}))
	activeConn := newTestConn("+PONG\r\n", 0)
	defer activeConn.Close()
	mustNoErr(t, activeConn.Pipeline(ctx, func(Pipeline) error {
		checkBadDialer("active pipeline", func(context.Context) (*Conn, error) { return activeConn, nil }, errInUseDialConn)
		return nil
	}))
}

func TestClientCallbacksAndSessionIsolation(t *testing.T) {
	ctx := context.Background()

	t.Run("getters, EOF, and ScanKeys per-page borrow", func(t *testing.T) {
		const resp = "+OK\r\n$5\r\nhello\r\n$5\r\nworld\r\n:42\r\n*2\r\n$1\r\na\r\n$-1\r\n-ERR boom\r\n"
		dials := 0
		cli := openDialClient(t, func(context.Context) (*Conn, error) { dials++; return newTestConn(resp, 3), nil })

		mustExec(t, cli, ctx, Cmd("SET", "k", "hello"))
		if b, err := cli.Bytes(ctx, Cmd("GET", "k")); err != nil || string(b) != "hello" {
			t.Fatal(string(b), err)
		}
		if s, err := cli.String(ctx, Cmd("GET", "k")); err != nil || s != "world" {
			t.Fatal(s, err)
		}
		if n, err := cli.Int64(ctx, Cmd("INCR", "n")); err != nil || n != 42 {
			t.Fatal(n, err)
		}
		if bb, err := cli.BytesSlice(ctx, Cmd("MGET", "a", "b")); err != nil || len(bb) != 2 || string(bb[0]) != "a" || bb[1] != nil {
			t.Fatal(bb, err)
		}
		var re RedisError
		if _, err := cli.Bytes(ctx, Cmd("GET", "k")); !errors.As(err, &re) || re.Error() != "ERR boom" {
			t.Fatalf("expect RedisError, got %v", err)
		}
		if dials != 1 || cli.Stats().Idle != 1 {
			t.Fatalf("dials=%d %+v", dials, cli.Stats())
		}
		if err := cli.Exec(ctx, Cmd("PING")); err != io.EOF || cli.Stats().Idle != 0 || cli.Stats().Open != 0 {
			t.Fatalf("after EOF: err=%v %+v", err, cli.Stats())
		}

		scanResp := tcmd(tstr("5"), tcmd(tstr("k1"))) + ":10\r\n" + tcmd(tstr("0"), tcmd(tstr("k2"))) + ":20\r\n"
		scli := openDialClient(t, func(context.Context) (*Conn, error) { return newTestConn(scanResp, 0), nil }, WithMaxActive(1), WithMaxIdle(1))
		var sum int64
		for k, err := range scli.ScanKeys(ctx, WithMatch("k*"), WithCount(1)) {
			mustNoErr(t, err)
			v, err := scli.Int64(ctx, Cmd("TTL", k))
			mustNoErr(t, err)
			sum += v
		}
		if sum != 30 {
			t.Fatalf("sum=%d", sum)
		}
	})

	t.Run("session commands", func(t *testing.T) {
		var conns []*scriptedConn
		reply := "+OK\r\n"
		cli := openDialClient(t, func(context.Context) (*Conn, error) {
			cw := &scriptedConn{data: []byte(reply), loop: true}
			conns = append(conns, cw)
			return NewConn(cw, WithReadTimeout(0), WithWriteTimeout(0))
		})

		const wc = "Client.WithConn"
		const hUse = "WithPassword or WithUsername or WithClientName or Client.WithConn"
		for _, tc := range []struct {
			cmd  string
			args []any
			use  string
		}{
			{"SELECT", []any{1}, "WithDB or Client.WithConn"},
			{"select", []any{"1"}, "WithDB or Client.WithConn"},
			{"AUTH", []any{"user", "password"}, "WithPassword or WithUsername or Client.WithConn"},
			{"CLIENT", []any{"SETNAME", "worker"}, "WithClientName or Client.WithConn"},
			{"CLIENT", []any{[]string{"setname", "worker"}}, "WithClientName or Client.WithConn"},
			{"CLIENT", []any{"TRACKING", "ON"}, wc}, {"CLIENT", []any{"NO-EVICT", "ON"}, wc},
			{"CLIENT", []any{"NO-TOUCH", "ON"}, wc}, {"CLIENT", []any{"SETINFO", "LIB-NAME", "x"}, wc},
			{"CLIENT", []any{"CACHING", "YES"}, wc}, {"CLIENT", []any{"KILL", "ID", 7}, wc},
			{"HELLO", []any{2, "AUTH", "user", "password"}, hUse}, {"hello", []any{"2", "SETNAME", "worker"}, hUse},
			{"HELLO", []any{2.0, "SETNAME", "worker"}, hUse},
			{"READONLY", nil, wc}, {"READWRITE", nil, wc}, {"ASKING", nil, wc}, {"RESET", nil, wc}, {"QUIT", nil, wc},
			{"SCRIPT", []any{"DEBUG", "YES"}, wc},
		} {
			err := cli.Exec(ctx, Cmd(tc.cmd, tc.args...))
			want := "redisgo: invalid argument: " + strings.ToUpper(tc.cmd) + ", which changes its connection, in a Client method that runs one command: use " + tc.use
			if !errors.Is(err, ErrInvalidArgument) || err.Error() != want {
				t.Errorf("%s %v: got %v, want %q", tc.cmd, tc.args, err, want)
			}
		}

		for _, ver := range []any{3, "3", int64(4), 3.0, true, uint8(1), float64(math.MinInt64), float32(math.MinInt64)} {
			if err := cli.Exec(ctx, Cmd("HELLO", ver, "AUTH", "user", "password")); !errors.Is(err, ErrInvalidArgument) ||
				!strings.HasSuffix(err.Error(), "HELLO with a protocol other than 2, which this RESP2 client does not read: not supported") {
				t.Fatalf("HELLO %v: %v", ver, err)
			}
		}
		if err := cli.Exec(ctx, Cmd("CLIENT", "REPLY", "OFF\x00x")); err != errClientReply {
			t.Fatalf("CLIENT REPLY OFF+NUL: %v", err)
		}
		if err := cli.Exec(ctx, Cmd("HELLO", map[string]string{"3": "SETNAME"}, "name")); !errors.Is(err, ErrInvalidArgument) ||
			!strings.HasSuffix(err.Error(), "a map has no order: put its keys and values in a []any, in the order that the command takes them") {
			t.Fatalf("HELLO map: %v", err)
		}
		if st := cli.Stats(); len(conns) != 0 || st.Idle != 0 || st.Open != 0 {
			t.Fatalf("refused cmds dialed: len=%d %+v", len(conns), st)
		}

		for _, tc := range [][]any{
			{"SET", "k", "v"}, {"SCRIPT", "FLUSH"}, {"SELECTED"}, {"CLIENT"}, {"CLIENT", "HELP"},
			{"HELLO"}, {"HELLO", 2}, {"hello", "2"}, {"HELLO", 2.0}, {"HELLO", "x"}, {"HELLO", 2.5},
			{"HELLO", "-0"}, {"HELLO", "+3"}, {"HELLO", "03"}, {"HELLO", math.Copysign(0, -1)},
			{"CLIENT", "ID"}, {"CLIENT", "INFO"}, {"CLIENT", "LIST"}, {"CLIENT", "GETNAME"}, {"CLIENT", "GETREDIR"},
			{"CLIENT", "TRACKINGINFO"}, {"CLIENT", "PAUSE", 10}, {"CLIENT", "UNPAUSE"}, {"CLIENT", "unblock", 7},
			{"CLIENT", "REPLY"}, {"CLIENT", "REPLY", "ON"}, {"CLIENT", "REPLY", "FOO"},
		} {
			mustExec(t, cli, ctx, Cmd(tc[0].(string), tc[1:]...))
		}
		if st := cli.Stats(); len(conns) != 1 || st.Idle != 1 || st.Open != 1 {
			t.Fatalf("allowed cmds: dials=%d %+v", len(conns), st)
		}
		mustNoErr(t, cli.WithConn(ctx, func(c *Conn) error {
			return c.Exec(ctx, Cmd("CLIENT", "KILL", "ID", 7))
		}))
		if cli.Stats().Open != 0 {
			t.Fatalf("CLIENT KILL left open: %+v", cli.Stats())
		}
		sc := NewScript("return 1")
		reply = tstr(sc.Hash())
		mustNoErr(t, cli.LoadScript(ctx, sc))
		reply = "+OK\r\n"

		for name, fn := range map[string]func() error{
			"WithConn": func() error {
				return cli.WithConn(ctx, func(c *Conn) error {
					_ = c.Exec(ctx, Cmd("SELECT", 1))
					return c.Exec(ctx, Cmd("CLIENT", "SETNAME", "worker"))
				})
			},
			"Pipeline": func() error {
				return cli.Pipeline(ctx, func(p Pipeline) error { p.Send(Cmd("SELECT", 1)); p.Send(Cmd("SET", "k", "v")); return nil })
			},
			"WithConn Pipeline": func() error {
				return cli.WithConn(ctx, func(c *Conn) error {
					return c.Pipeline(ctx, func(p Pipeline) error { p.Send(Cmd("AUTH", "password")); return nil })
				})
			},
		} {
			if err := fn(); err != nil || cli.Stats().Idle != 0 || cli.Stats().Open != 0 {
				t.Fatalf("%s: err=%v %+v", name, err, cli.Stats())
			}
		}

		_ = cli.WithConn(ctx, func(c *Conn) error { return c.Exec(ctx, Cmd("GET", "k")) })
		dials := len(conns)
		for _, cmd := range []Command{Cmd("SELECT", 1), Cmd("RESET")} {
			if err := cli.Exec(ctx, cmd); !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("after WithConn %v: %v", cmd.name, err)
			}
		}
		if st := cli.Stats(); len(conns) != dials || st.Idle != 1 || st.Open != 1 {
			t.Fatalf("after WithConn: dials=%d %+v", len(conns)-dials, st)
		}
		mustExec(t, cli, ctx, Cmd("SET", "k", "v"))

		txc := openDialClient(t, func(context.Context) (*Conn, error) {
			return newTestConn("+OK\r\n+OK\r\n+QUEUED\r\n*1\r\n+OK\r\n+OK\r\n+QUEUED\r\n*1\r\n+OK\r\n", 0), nil
		})
		mustNoErr(t, txc.Watch(ctx, []string{"k"}, func(c *Conn) error {
			return c.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("SET", "k", "v")); return nil })
		}))
		if err := txc.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("SELECT", 1)); return nil }); err != nil || txc.Stats().Open != 0 {
			t.Fatalf("Tx SELECT: err=%v %+v", err, txc.Stats())
		}

		own, err := cli.Dial(ctx)
		mustNoErr(t, err)
		defer own.Close()
		for _, tc := range [][]any{{"SELECT", 1}, {"CLIENT", "SETNAME", "worker"}, {"RESET"}} {
			if err := own.Exec(ctx, Cmd(tc[0].(string), tc[1:]...)); err != nil {
				t.Fatalf("Client.Dial %v: %v", tc, err)
			}
		}

		// WithDialer returning a zero *Conn fails immediately with ErrInvalidArgument.
		zeroCli := openDialClient(t, func(context.Context) (*Conn, error) { return &Conn{}, nil }, WithHealthCheck(time.Millisecond))
		if err := zeroCli.Exec(ctx, Cmd("PING")); !errors.Is(err, ErrInvalidArgument) || err != errZeroConn {
			t.Fatalf("zero Conn Exec: %v", err)
		}
		if _, err := zeroCli.Dial(ctx, WithReadTimeout(time.Second)); !errors.Is(err, ErrInvalidArgument) || err != errZeroConn {
			t.Fatalf("zero Conn Dial: %v", err)
		}

		// WithDialer returning nil/zero *Conn after closing Client still returns ErrInvalidArgument.
		for _, tc := range []struct {
			name string
			ret  *Conn
			want error
		}{
			{"nil after close", nil, errNilConn},
			{"zero after close", &Conn{}, errZeroConn},
		} {
			for _, op := range []string{"Exec", "Dial", "Subscribe"} {
				var closedCli *Client
				closedCli, _ = Open("", WithDialer(func(context.Context) (*Conn, error) {
					closedCli.Close()
					return tc.ret, nil
				}))
				var err error
				switch op {
				case "Exec":
					err = closedCli.Exec(ctx, Cmd("PING"))
				case "Dial":
					_, err = closedCli.Dial(ctx)
				case "Subscribe":
					_, err = closedCli.Subscribe(ctx, "ch")
				}
				if err != tc.want {
					t.Fatalf("%s/%s: got %v, want %v", tc.name, op, err, tc.want)
				}
			}
		}

		// WithDialer that ran CLIENT KILL keeps stateKill (not pooled) while still refusing SELECT on Client.Exec.
		killCli := openDialClient(t, func(context.Context) (*Conn, error) {
			c := newTestConn("+OK\r\n+PONG\r\n", 0)
			if err := c.Exec(ctx, Cmd("CLIENT", "KILL", "ID", 7)); err != nil {
				return nil, err
			}
			return c, nil
		})
		if err := killCli.Exec(ctx, Cmd("SELECT", 1)); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("CLIENT KILL dialer SELECT: %v", err)
		}
		mustExec(t, killCli, ctx, Cmd("PING"))
		if killCli.Stats().Open != 0 {
			t.Fatalf("CLIENT KILL dialer pooled: %+v", killCli.Stats())
		}
	})

	t.Run("kept handle after callback", func(t *testing.T) {
		cli := openFakeClient(t, "+OK\r\n")
		var kept *Conn
		var keptPipe Pipeline
		_ = cli.WithConn(ctx, func(c *Conn) error { kept = c; return c.Exec(ctx, Cmd("PING")) })
		_ = cli.Pipeline(ctx, func(p Pipeline) error { keptPipe = p; p.Send(Cmd("PING")); return nil })
		const want = "redisgo: closed: the callback this Conn was lent to has returned: use Client.Dial for a Conn to keep"
		for name, call := range map[string]func() error{
			"Exec":     func() error { return kept.Exec(ctx, Cmd("SELECT", 1)) },
			"String":   func() error { _, e := kept.String(ctx, Cmd("GET", "k")); return e },
			"Tx":       func() error { return kept.Tx(ctx, func(Tx) error { return nil }) },
			"Watch":    func() error { return kept.Watch(ctx, []string{"k"}, func(*Conn) error { return nil }) },
			"Pipeline": func() error { return kept.Pipeline(ctx, func(Pipeline) error { return nil }) },
			"Err":      kept.Err,
		} {
			if err := call(); !errors.Is(err, ErrClosed) || err.Error() != want {
				t.Errorf("%s: got %v, want %q", name, err, want)
			}
		}
		keptPipe.Send(Cmd("PING"))
		if !errors.Is(keptPipe.Err(), ErrClosed) || kept.Close() != nil {
			t.Fatal("keptPipe/Close")
		}
		mustExec(t, cli, ctx, Cmd("PING"))
		if cli.Stats().Idle != 1 || cli.Stats().Open != 1 {
			t.Fatalf("stats=%+v", cli.Stats())
		}
		cli.Close()
		if err := kept.Exec(ctx, Cmd("PING")); err != ErrClosed {
			t.Fatalf("after cli.Close: %v", err)
		}
	})

	t.Run("WithConn canceled writes nothing", func(t *testing.T) {
		for _, mode := range []string{"Exec", "Pipeline", "WithReply"} {
			wire := &scriptedConn{data: []byte("+PONG\r\n")}
			cli := openDialClient(t, func(context.Context) (*Conn, error) { return NewConn(wire) })
			outer, cancel := context.WithCancel(t.Context())
			defer cancel()
			err := cli.WithConn(outer, func(c *Conn) error {
				switch mode {
				case "Pipeline":
					return c.Pipeline(ctx, func(p Pipeline) error { p.Send(Cmd("SET", "k", "v")); cancel(); return nil })
				case "WithReply":
					cancel()
					return c.WithReply(ctx, Cmd("PING"), func(*Reply) error { return nil })
				default:
					cancel()
					return c.Exec(ctx, Cmd("PING"))
				}
			})
			if err != context.Canceled || wire.written.Len() != 0 || cli.Stats().Idle != 1 {
				t.Fatalf("mode=%s: err=%v sent=%q %+v", mode, err, wire.written.String(), cli.Stats())
			}
		}
	})

	t.Run("callback panic closes conn and releases contexts", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			run  func(*Client, **Conn) error
		}{
			{"WithReply", func(c *Client, _ **Conn) error {
				return c.WithReply(ctx, Cmd("GET", "k"), func(*Reply) error { panic("boom") })
			}},
			{"WithConn", func(c *Client, out **Conn) error {
				return c.WithConn(ctx, func(cn *Conn) error { *out = cn; panic("boom") })
			}},
			{"WithConn+Pipeline", func(c *Client, out **Conn) error {
				return c.WithConn(ctx, func(cn *Conn) error { *out = cn; return cn.Pipeline(ctx, func(Pipeline) error { panic("boom") }) })
			}},
			{"Watch+Pipeline", func(c *Client, out **Conn) error {
				return c.Watch(ctx, []string{"k"}, func(cn *Conn) error { *out = cn; return cn.Pipeline(ctx, func(Pipeline) error { panic("boom") }) })
			}},
		} {
			cli, wire := scriptedClient(t, "+OK\r\n"+tstr("a"))
			var conn *Conn
			if p := catchPanic(func() { _ = tc.run(cli, &conn) }); p != "boom" {
				t.Errorf("%s: recovered %v", tc.name, p)
			}
			if !wire.closed || cli.Stats().Open != 0 || (conn != nil && (conn.cctx != nil || conn.pipe.c != nil)) {
				t.Fatalf("%s: closed=%v %+v", tc.name, wire.closed, cli.Stats())
			}
		}
	})

	t.Run("pooled conn forgets deadline", func(t *testing.T) {
		wire := &scriptedConn{data: []byte("+OK\r\n"), loop: true}
		cli := openDialClient(t, func(context.Context) (*Conn, error) { return NewConn(wire, WithReadTimeout(0), WithWriteTimeout(0)) }, WithMaxIdle(1), WithMaxActive(1))
		deadline := time.Now().Add(time.Hour)
		dctx, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		mustExec(t, cli, dctx, Cmd("SET", "k", "v"))
		if len(wire.rd) == 0 || !wire.rd[len(wire.rd)-1].Equal(deadline) || len(wire.wd) == 0 || !wire.wd[len(wire.wd)-1].Equal(deadline) {
			t.Fatalf("deadlines not set: rd=%v wd=%v", wire.rd, wire.wd)
		}
		mustExec(t, cli, ctx, Cmd("SET", "k", "v"))
		if rd, wd := wire.rd[len(wire.rd)-1], wire.wd[len(wire.wd)-1]; !rd.IsZero() || !wd.IsZero() || cli.Stats().Dials != 1 {
			t.Fatalf("stale deadline: rd=%v wd=%v %+v", rd, wd, cli.Stats())
		}
	})

	t.Run("WithReply passes array with error element", func(t *testing.T) {
		const replies = "*2\r\n:1\r\n-ERR inner\r\n" + "*2\r\n:1\r\n-ERR inner\r\n" + "-ERR whole\r\n"
		errFn := errors.New("of fn")
		cli, _ := scriptedClient(t, replies)
		conn := newTestConn(replies, 0)
		defer conn.Close()
		for on, withReply := range map[string]func(func(*Reply) error) error{
			"Client": func(fn func(*Reply) error) error { return cli.WithReply(ctx, Cmd("EVAL", "s", 0), fn) },
			"Conn":   func(fn func(*Reply) error) error { return conn.WithReply(ctx, Cmd("EVAL", "s", 0), fn) },
		} {
			for _, want := range []error{nil, errFn} {
				var inner error
				err := withReply(func(r *Reply) error {
					if aa, err := r.Array(); err == nil && len(aa) == 2 {
						inner = aa[1].Err()
					}
					return want
				})
				if err != want || inner != RedisError("ERR inner") {
					t.Errorf("%s: got %v inner %v want %v", on, err, inner, want)
				}
			}
			called := false
			if err := withReply(func(*Reply) error { called = true; return nil }); err != RedisError("ERR whole") || called {
				t.Errorf("%s whole error: got %v called %v", on, err, called)
			}
		}
	})
}
