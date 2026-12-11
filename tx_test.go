package redisgo

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestTxExecScanAndAutoCommit(t *testing.T) {
	// Tx 1: ExecScan with 2 scalars.
	// Tx 2: ExecScan with single collection (*[]string) — strictly positional (nested [[a,b]]).
	// Tx 3: Auto-commit when fn returns nil without calling Exec.
	resp := "+OK\r\n+QUEUED\r\n+QUEUED\r\n" + tcmd(":950\r\n", ":1050\r\n") +
		"+OK\r\n+QUEUED\r\n" + tcmd(tcmd(tstr("a"), tstr("b"))) +
		"+OK\r\n+QUEUED\r\n" + tcmd("+OK\r\n")

	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return newTestConn(resp, 0), nil
	}), WithMaxIdle(1), WithMaxActive(1))
	defer cli.Close()
	ctx := context.Background()

	var balA, balB int64
	err := cli.Tx(ctx, func(tx *Tx) error {
		tx.Send("DECRBY", "a", 50)
		tx.Send("INCRBY", "b", 50)
		return tx.ExecScan(&balA, &balB)
	})
	if err != nil || balA != 950 || balB != 1050 {
		t.Fatalf("Tx 1: balA=%d balB=%d err=%v", balA, balB, err)
	}
	if st := cli.Stats(); st.Idle != 1 || st.Open != 1 {
		t.Fatalf("conn not pooled after Tx 1: %+v", st)
	}

	var members []string
	err = cli.Tx(ctx, func(tx *Tx) error {
		tx.Send("SMEMBERS", "myset")
		return tx.ExecScan(&members)
	})
	if err != nil || len(members) != 2 || members[0] != "a" || members[1] != "b" {
		t.Fatalf("Tx 2 single-collection ExecScan: %v %v", members, err)
	}

	err = cli.Tx(ctx, func(tx *Tx) error {
		tx.Send("SET", "k", "v")
		return nil // auto Exec()
	})
	if err != nil {
		t.Fatalf("Tx 3 auto-commit: %v", err)
	}
	if st := cli.Stats(); st.Idle != 1 || st.Open != 1 {
		t.Fatalf("conn not pooled after Tx 3: %+v", st)
	}
}

func TestTxAbortUnflushedAndFlushedDiscard(t *testing.T) {
	// Case 1: Error before flush drops local buffer with 0 wire writes and keeps conn healthy.
	sc := &scriptedConn{chunkConn: chunkConn{data: []byte("+PONG\r\n")}}
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return NewConn(sc, WithReadTimeout(0), WithWriteTimeout(0))
	}), WithMaxIdle(1), WithMaxActive(1))
	defer cli.Close()
	ctx := context.Background()

	abortErr := errors.New("abort")
	err := cli.Tx(ctx, func(tx *Tx) error {
		tx.Send("DECRBY", "a", 100)
		return abortErr
	})
	if err != abortErr {
		t.Fatalf("expect abortErr, got %v", err)
	}
	if sc.written.Len() != 0 {
		t.Fatalf("unflushed aborted Tx wrote to wire: %q", sc.written.String())
	}
	if st := cli.Stats(); st.Idle != 1 || st.Open != 1 {
		t.Fatalf("conn should stay pooled on unflushed abort: %+v", st)
	}
	if s, err := cli.String(ctx, "PING"); err != nil || s != "PONG" {
		t.Fatalf("conn unhealthy after unflushed abort: %q %v", s, err)
	}

	// Case 2: Sticky Send invalid arg prevents partial EXEC and keeps conn clean.
	sc2 := &scriptedConn{chunkConn: chunkConn{data: []byte("+PONG\r\n")}}
	c2, _ := NewConn(sc2, WithReadTimeout(0), WithWriteTimeout(0))
	err = c2.Tx(ctx, func(tx *Tx) error {
		tx.Send("DECRBY", "a", 100)
		tx.Send("INCRBY", "b", struct{}{}) // ErrInvalidArgType
		return nil
	})
	if !errors.Is(err, ErrInvalidArgType) {
		t.Fatalf("expect ErrInvalidArgType, got %v", err)
	}
	if sc2.written.Len() != 0 {
		t.Fatalf("sticky send error must not flush partial tx: %q", sc2.written.String())
	}
	if s, err := c2.String(ctx, "PING"); err != nil || s != "PONG" {
		t.Fatalf("conn unusable after sticky abort: %q %v", s, err)
	}

	// Case 3: Command overflows write buffer (flushed to wire), then callback returns error -> DISCARD sent.
	sc3 := &scriptedConn{chunkConn: chunkConn{data: []byte("+OK\r\n+QUEUED\r\n+OK\r\n+PONG\r\n")}}
	c3, _ := NewConn(sc3, WithWriteBuffer(64), WithReadTimeout(0), WithWriteTimeout(0))
	err = c3.Tx(ctx, func(tx *Tx) error {
		tx.Send("SET", "big", strings.Repeat("x", 200))
		return abortErr
	})
	if err != abortErr {
		t.Fatalf("expect abortErr, got %v", err)
	}
	if !strings.Contains(sc3.written.String(), tcmd(tstr("DISCARD"))) {
		t.Fatalf("expected DISCARD after flushed abort: %q", sc3.written.String())
	}
	if s, err := c3.String(ctx, "PING"); err != nil || s != "PONG" {
		t.Fatalf("conn unusable after flushed DISCARD: %q %v", s, err)
	}
}

func TestTxPanicDropsWithoutFlush(t *testing.T) {
	sc := &scriptedConn{}
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return NewConn(sc, WithReadTimeout(0), WithWriteTimeout(0))
	}), WithMaxIdle(1), WithMaxActive(1))
	defer cli.Close()

	func() {
		defer func() { _ = recover() }()
		_ = cli.Tx(context.Background(), func(tx *Tx) error {
			tx.Send("DECRBY", "a", 100)
			panic("boom")
		})
	}()
	if sc.written.Len() != 0 {
		t.Fatalf("panicked Tx flushed partial command: %q", sc.written.String())
	}
	if !sc.closed {
		t.Fatal("panicked Tx must close conn")
	}
	if st := cli.Stats(); st.Open != 0 || st.InUse != 0 || st.Idle != 0 {
		t.Fatalf("panic leaked slot: %+v", st)
	}
}

func TestWatchAndTxAborted(t *testing.T) {
	// 1. WATCH conflict: EXEC returns *-1 -> ErrTxAborted, conn stays pooled.
	// 2. Watch early exit without Tx -> auto UNWATCH, conn stays pooled.
	resp := "+OK\r\n$3\r\n100\r\n+OK\r\n+QUEUED\r\n*-1\r\n" +
		"+OK\r\n$2\r\n10\r\n+OK\r\n+PONG\r\n"
	sc := &scriptedConn{chunkConn: chunkConn{data: []byte(resp)}}
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return NewConn(sc, WithReadTimeout(0), WithWriteTimeout(0))
	}), WithMaxIdle(1), WithMaxActive(1))
	defer cli.Close()
	ctx := context.Background()

	err := cli.Watch(ctx, []string{"bal"}, func(c *Conn) error {
		bal, err := c.Int64(ctx, "GET", "bal")
		if err != nil || bal != 100 {
			return err
		}
		return c.Tx(ctx, func(tx *Tx) error {
			tx.Send("DECRBY", "bal", 50)
			return tx.Exec()
		})
	})
	if err != ErrTxAborted {
		t.Fatalf("expect ErrTxAborted, got %v", err)
	}
	if st := cli.Stats(); st.Idle != 1 || st.Open != 1 {
		t.Fatalf("conn not pooled after ErrTxAborted: %+v", st)
	}

	lowBal := errors.New("insufficient balance")
	err = cli.Watch(ctx, []string{"bal"}, func(c *Conn) error {
		bal, err := c.Int64(ctx, "GET", "bal")
		if err != nil {
			return err
		}
		if bal < 50 {
			return lowBal
		}
		return nil
	})
	if err != lowBal {
		t.Fatalf("expect lowBal, got %v", err)
	}
	if st := cli.Stats(); st.Idle != 1 || st.Open != 1 {
		t.Fatalf("conn not pooled after Watch auto-UNWATCH: %+v", st)
	}
	if !strings.Contains(sc.written.String(), tcmd(tstr("UNWATCH"))) {
		t.Fatalf("expected auto UNWATCH: %q", sc.written.String())
	}
	if s, err := cli.String(ctx, "PING"); err != nil || s != "PONG" {
		t.Fatalf("conn misaligned after Watch: %q %v", s, err)
	}
}

func TestTxErrorsAndExecReply(t *testing.T) {
	// Element-level RedisError inside EXEC surfaced by Exec().
	resp := "+OK\r\n+QUEUED\r\n+QUEUED\r\n" + tcmd("+OK\r\n", "-WRONGTYPE bad\r\n") +
		// Queue-time error + EXECABORT surfaces queue-time error.
		"+OK\r\n-ERR syntax error\r\n-EXECABORT Transaction discarded\r\n" +
		// ExecReply callback access.
		"+OK\r\n+QUEUED\r\n" + tcmd(tstr("hello"))
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return newTestConn(resp, 0), nil
	}), WithMaxIdle(1))
	defer cli.Close()
	ctx := context.Background()

	err := cli.Tx(ctx, func(tx *Tx) error {
		tx.Send("SET", "k", "v")
		tx.Send("INCR", "k")
		return tx.Exec()
	})
	var re RedisError
	if !errors.As(err, &re) || re.Code() != "WRONGTYPE" {
		t.Fatalf("expect WRONGTYPE, got %v", err)
	}

	err = cli.Tx(ctx, func(tx *Tx) error {
		tx.Send("BAD")
		return tx.Exec()
	})
	if !errors.As(err, &re) || re.Error() != "ERR syntax error" {
		t.Fatalf("expect queue syntax error, got %v", err)
	}

	var got string
	err = cli.Tx(ctx, func(tx *Tx) error {
		tx.Send("GET", "k")
		return tx.ExecReply(func(r *Reply) error {
			aa, err := r.Array()
			if err != nil {
				return err
			}
			got, err = aa[0].String()
			return err
		})
	})
	if err != nil || got != "hello" {
		t.Fatalf("ExecReply: got=%q err=%v", got, err)
	}

	// EOF inside Tx closes conn.
	cliEOF, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return newTestConn("+OK\r\n", 0), nil
	}))
	defer cliEOF.Close()
	if err := cliEOF.Tx(ctx, func(tx *Tx) error {
		tx.Send("PING")
		return tx.Exec()
	}); err != io.EOF {
		t.Fatalf("expect io.EOF, got %v", err)
	}
}

func TestTxNoAlloc(t *testing.T) {
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return NewConn(&FakeConn{reply: []byte("+OK\r\n+QUEUED\r\n+QUEUED\r\n" + tcmd(":1\r\n", ":2\r\n"))},
			WithReadTimeout(0), WithWriteTimeout(0))
	}))
	defer cli.Close()
	ctx := context.Background()

	allocs := testing.AllocsPerRun(200, func() {
		var a, b int64
		err := cli.Tx(ctx, func(tx *Tx) error {
			tx.Send("INCR", "a")
			tx.Send("INCR", "b")
			return tx.ExecScan(&a, &b)
		})
		if err != nil || a != 1 || b != 2 {
			t.Fatal(a, b, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("expect 0 allocs in Client.Tx, got %v", allocs)
	}
}

func TestTxRejectsControlCommands(t *testing.T) {
	sc := &scriptedConn{chunkConn: chunkConn{data: []byte("+OK\r\n+QUEUED\r\n" + tcmd("+OK\r\n"))}}
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return NewConn(sc, WithReadTimeout(0), WithWriteTimeout(0))
	}), WithMaxIdle(1), WithMaxActive(1))
	defer cli.Close()
	ctx := context.Background()

	for _, ctrl := range []string{"MULTI", "multi", "EXEC", "exec", "DISCARD", "discard", "RESET", "reset"} {
		err := cli.Tx(ctx, func(tx *Tx) error {
			tx.Send("SET", "k", "v")
			tx.Send(ctrl)
			if tx.Err() != errTxControlCmd {
				t.Fatalf("%s: expect sticky errTxControlCmd, got %v", ctrl, tx.Err())
			}
			return nil
		})
		if err != errTxControlCmd {
			t.Fatalf("%s: expect errTxControlCmd, got %v", ctrl, err)
		}
		if sc.written.Len() != 0 {
			t.Fatalf("%s: expected zero bytes written on local abort, got %q", ctrl, sc.written.String())
		}
	}

	// Conn remains clean and reusable for a valid transaction.
	if err := cli.Tx(ctx, func(tx *Tx) error {
		tx.Send("SET", "k", "ok")
		return tx.Exec()
	}); err != nil {
		t.Fatalf("subsequent valid Tx failed: %v", err)
	}
}

// TestConnStateAfterPipelinedEnd checks the state left by commands sent
// before the reply to the one that ends a state was read: what is begun again
// after it stays, and what it ends goes.
func TestConnStateAfterPipelinedEnd(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		cmds string
		want uint8
	}{
		{"MULTI EXEC", 0},
		{"MULTI DISCARD", 0},
		{"WATCH UNWATCH", 0},
		{"WATCH MULTI EXEC", 0},
		{"MULTI RESET", stateChanged},
		{"WATCH RESET", stateChanged},
		{"MULTI EXEC MULTI", stateMulti},
		{"MULTI DISCARD MULTI", stateMulti},
		{"UNWATCH MULTI", stateMulti},
		{"MULTI RESET MULTI", stateMulti | stateChanged},
		{"WATCH UNWATCH WATCH", stateWatch},
		{"WATCH MULTI EXEC WATCH", stateWatch},
		{"WATCH RESET WATCH", stateWatch | stateChanged},
		{"MULTI EXEC WATCH MULTI", stateMulti | stateWatch},
	} {
		cmds := strings.Fields(tc.cmds)
		c := newTestConn(strings.Repeat("+OK\r\n", len(cmds)), 0)
		for _, cmd := range cmds {
			var err error
			if cmd == "WATCH" {
				err = c.Send(ctx, cmd, "k")
			} else {
				err = c.Send(ctx, cmd)
			}
			if err != nil {
				t.Fatalf("%s: %v", tc.cmds, err)
			}
		}
		for range cmds {
			if err := c.RecvReply(ctx, func(*Reply) error { return nil }); err != nil {
				t.Fatalf("%s: %v", tc.cmds, err)
			}
		}
		if c.state != tc.want {
			t.Errorf("%s: got state %04b, want %04b", tc.cmds, c.state, tc.want)
		}
	}
}

func TestTxExecScanDestinations(t *testing.T) {
	// What ExecScan cannot unpack into is refused before EXEC is sent, so
	// that nothing is committed: more destinations than commands, a
	// destination of a type Scan does not take, and a nil pointer.
	var conns []*captureWriteConn
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		cw := &captureWriteConn{FakeConn: FakeConn{reply: []byte("+OK\r\n")}}
		conns = append(conns, cw)
		return NewConn(cw, WithReadTimeout(0), WithWriteTimeout(0))
	}))
	defer cli.Close()
	ctx := context.Background()
	var a, b int64
	var small int32
	for want, dest := range map[string][]any{
		"redisgo: invalid argument: 2 destinations for 1 queued commands":                            {&a, &b},
		"redisgo: invalid argument: dest[0] (*int32): unsupported type: scan into int64 and convert": {&small},
		"redisgo: invalid argument: dest[0] (*string): nil pointer":                                  {(*string)(nil)},
		"redisgo: invalid argument: dest[0] (*[]int64): nil pointer":                                 {(*[]int64)(nil)},
	} {
		for _, ignored := range []bool{false, true} {
			err := cli.Tx(ctx, func(tx *Tx) error {
				tx.Send("INCR", "k")
				err := tx.ExecScan(dest...)
				if !errors.Is(err, ErrInvalidArgType) || err.Error() != want {
					t.Errorf("ExecScan: got %v, want %q", err, want)
				}
				if ignored {
					return nil // it still does not commit
				}
				return err
			})
			if !errors.Is(err, ErrInvalidArgType) || err.Error() != want {
				t.Errorf("Tx: got %v, want %q", err, want)
			}
		}
	}
	if st := cli.Stats(); len(conns) != 1 || conns[0].buf.Len() != 0 || st.Idle != 1 {
		t.Fatalf("expect nothing sent and the conn pooled, got %q, %+v", conns[0].buf.String(), st)
	}

	// An error reply in a slot that no destination covers is returned too.
	c := newTestConn("+OK\r\n+QUEUED\r\n+QUEUED\r\n+QUEUED\r\n*3\r\n:7\r\n+OK\r\n-ERR boom\r\n", 0)
	var re RedisError
	err := c.Tx(ctx, func(tx *Tx) error {
		tx.Send("INCR", "k")
		tx.Send("SET", "k2", "v")
		tx.Send("LPUSH", "k2", "v")
		return tx.ExecScan(&a)
	})
	if !errors.As(err, &re) || re != "ERR boom" || a != 7 {
		t.Fatalf("expect the error of the third command and 7, got %v and %d", err, a)
	}
	// Also in the first of them, and every scalar destination is taken.
	c = newTestConn("+OK\r\n+QUEUED\r\n+QUEUED\r\n*2\r\n:1\r\n-ERR boom\r\n", 0)
	var set bool
	err = c.Tx(ctx, func(tx *Tx) error {
		tx.Send("SISMEMBER", "s", "m")
		tx.Send("LPUSH", "s", "v")
		return tx.ExecScan(&set)
	})
	if !errors.As(err, &re) || re != "ERR boom" || !set {
		t.Fatalf("expect the error of the second command and true, got %v and %v", err, set)
	}

	// Whatever discards the reply of an EXEC sent by hand returns the error
	// of a command that failed in it, at any depth, as Tx.Exec does.
	const exec = "*2\r\n:1\r\n*2\r\n+OK\r\n-ERR nested\r\n"
	c = newTestConn(strings.Repeat(exec, 4)+"+OK\r\n+QUEUED\r\n*1\r\n"+exec, 0)
	if err := c.Exec(ctx, "EXEC"); err != RedisError("ERR nested") {
		t.Fatalf("Exec: got %v", err)
	}
	if err := c.Run(ctx, Cmd("EXEC")); err != RedisError("ERR nested") {
		t.Fatalf("Run: got %v", err)
	}
	p, err := c.Pipeline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p.Send("EXEC")
	p.Send("EXEC")
	if err := p.Skip(1); err != RedisError("ERR nested") {
		t.Fatalf("Skip: got %v", err)
	}
	if err := p.Drain(); err != RedisError("ERR nested") {
		t.Fatalf("Drain: got %v", err)
	}
	if err := c.Tx(ctx, func(tx *Tx) error { tx.Send("EVAL", "return {1, {redis.pcall('INCR', 'k')}}", 0); return tx.Exec() }); err != RedisError("ERR nested") {
		t.Fatalf("Tx.Exec: got %v", err)
	}
	// So does ExecScan, for a reply that it skips or has no destination for.
	for name, dest := range map[string][]any{"none": nil, "nil": {nil, nil}, "first": {new(int64)}} {
		c = newTestConn("+OK\r\n+QUEUED\r\n+QUEUED\r\n"+exec, 0)
		err := c.Tx(ctx, func(tx *Tx) error {
			tx.Send("INCR", "k")
			tx.Send("EVAL", "return {'OK', redis.pcall('INCR', 's')}", 0)
			return tx.ExecScan(dest...)
		})
		if err != RedisError("ERR nested") {
			t.Fatalf("ExecScan, %s: got %v", name, err)
		}
	}
}
