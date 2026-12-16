package redisgo

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestTxCommitAndExecScan(t *testing.T) {
	ctx := context.Background()

	t.Run("ExecScan and auto-commit", func(t *testing.T) {
		resp := "+OK\r\n+QUEUED\r\n+QUEUED\r\n" + tcmd(":950\r\n", ":1050\r\n") +
			"+OK\r\n+QUEUED\r\n" + tcmd(tcmd(tstr("a"), tstr("b"))) +
			"+OK\r\n+QUEUED\r\n" + tcmd("+OK\r\n")
		cli, _ := scriptedClient(t, resp)

		var balA, balB int64
		if err := cli.Tx(ctx, func(tx Tx) error {
			tx.Send(Cmd("DECRBY", "a", 50))
			tx.Send(Cmd("INCRBY", "b", 50))
			return tx.ExecScan(&balA, &balB)
		}); err != nil || balA != 950 || balB != 1050 || cli.Stats().Idle != 1 {
			t.Fatalf("Tx 1: %d %d %v %+v", balA, balB, err, cli.Stats())
		}
		var members []string
		if err := cli.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("SMEMBERS", "s")); return tx.ExecScan(&members) }); err != nil || !slices.Equal(members, []string{"a", "b"}) {
			t.Fatalf("Tx 2: %v %v", members, err)
		}
		if err := cli.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("SET", "k", "v")); return nil }); err != nil || cli.Stats().Idle != 1 {
			t.Fatalf("Tx 3: %v %+v", err, cli.Stats())
		}
	})

	t.Run("script commands and empty command", func(t *testing.T) {
		sc := NewScript("return 1")
		conn, wire := scriptedWire(t, "+OK\r\n+QUEUED\r\n+QUEUED\r\n+QUEUED\r\n*3\r\n:1\r\n:2\r\n:3\r\n")
		var a, b, c int64
		err := conn.Tx(ctx, func(tx Tx) error {
			tx.Send(sc.CmdSHA([]string{"k"}, "x"))
			tx.Send(sc.Cmd(nil))
			tx.Send(Cmd("INCR", "k"))
			return tx.ExecScan(&a, &b, &c)
		})
		want := tcmd(tstr("MULTI")) + tcmd(tstr("EVALSHA"), tstr(sc.Hash()), tstr("1"), tstr("k"), tstr("x")) +
			tcmd(tstr("EVAL"), tstr(sc.Src()), tstr("0")) + tcmd(tstr("INCR"), tstr("k")) + tcmd(tstr("EXEC"))
		if err != nil || a != 1 || b != 2 || c != 3 || wire.written.String() != want {
			t.Fatalf("%d %d %d err=%v sent=%q", a, b, c, err, wire.written.String())
		}
		for _, cmd := range []Command{{}, (*Script)(nil).Cmd(nil), Cmd("")} {
			wire.written.Reset()
			if err := conn.Tx(ctx, func(tx Tx) error {
				tx.Send(Cmd("INCR", "k"))
				tx.Send(cmd)
				if tx.Len() != 1 {
					t.Errorf("%+v: counted", cmd)
				}
				return nil
			}); !errors.Is(err, ErrInvalidArgument) || wire.written.Len() != 0 {
				t.Fatalf("%+v: %v sent=%q", cmd, err, wire.written.String())
			}
		}
	})

	t.Run("ExecScan destinations and nil elements", func(t *testing.T) {
		cli, wire := scriptedClient(t, "+OK\r\n")
		var a, b int64
		var small int32
		for want, dest := range map[string][]any{
			"redisgo: invalid argument: ExecScan of 2 destinations for 1 queued commands: give one destination per queued command, nil to skip one": {&a, &b},
			"redisgo: invalid argument: ExecScan of 0 destinations for 1 queued commands: give one destination per queued command, nil to skip one": nil,
			"redisgo: invalid argument: dest[0] (*int32): unsupported type: scan into int64 and convert":                                            {&small},
			"redisgo: invalid argument: dest[0] (*string): nil pointer: point it at a variable":                                                     {(*string)(nil)},
			"redisgo: invalid argument: dest[0] (*[]int64): nil pointer: point it at a variable":                                                    {(*[]int64)(nil)},
		} {
			for _, ignored := range []bool{false, true} {
				err := cli.Tx(ctx, func(tx Tx) error {
					tx.Send(Cmd("INCR", "k"))
					err := tx.ExecScan(dest...)
					if !errors.Is(err, ErrInvalidArgument) || err.Error() != want {
						t.Errorf("ExecScan: got %v, want %q", err, want)
					}
					if ignored {
						return nil
					}
					return err
				})
				if !errors.Is(err, ErrInvalidArgument) || err.Error() != want {
					t.Errorf("Tx: got %v, want %q", err, want)
				}
			}
		}
		if st := cli.Stats(); wire.written.Len() != 0 || st.Dials != 1 || st.Idle != 1 {
			t.Fatalf("wrote=%q %+v", wire.written.String(), st)
		}

		// ExecScan preserves an earlier Send refusal instead of reporting a destination-count mismatch,
		// while still refusing an invalid destination type immediately.
		err := cli.Tx(ctx, func(tx Tx) error {
			tx.Send(Cmd("EXPIRE", "k", time.Second))
			return tx.ExecScan(&a)
		})
		if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "time.Duration") {
			t.Fatalf("ExecScan after refused Send: got %v", err)
		}
		err = cli.Tx(ctx, func(tx Tx) error {
			tx.Send(Cmd("EXPIRE", "k", time.Second))
			return tx.ExecScan(123)
		})
		if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "dest[0] (int)") {
			t.Fatalf("ExecScan bad dest after refused Send: got %v", err)
		}

		// Discard under an ended ctx does not clobber a prior Send refusal in tx.err.
		dctx, dcancel := context.WithCancel(ctx)
		var txErrAfterDiscard error
		err = cli.Tx(dctx, func(tx Tx) error {
			tx.Send(Cmd("EXPIRE", "k", time.Second))
			dcancel()
			_ = tx.Discard()
			txErrAfterDiscard = tx.Err()
			return nil
		})
		if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "time.Duration") || txErrAfterDiscard != err {
			t.Fatalf("Discard after refused Send + cancel: err=%v tx.Err=%v", err, txErrAfterDiscard)
		}

		runTx := func(reply string, fn func(Tx) error) error { return newTestConn(reply, 0).Tx(ctx, fn) }
		if err := runTx("+OK\r\n+QUEUED\r\n+QUEUED\r\n+QUEUED\r\n*3\r\n:7\r\n+OK\r\n-ERR boom\r\n", func(tx Tx) error {
			tx.Send(Cmd("INCR", "k"))
			tx.Send(Cmd("SET", "k2", "v"))
			tx.Send(Cmd("LPUSH", "k2", "v"))
			return tx.ExecScan(&a, nil, nil)
		}); err != RedisError("ERR boom") || a != 7 {
			t.Fatalf("skipped error: %v %d", err, a)
		}
		var set bool
		if err := runTx("+OK\r\n+QUEUED\r\n+QUEUED\r\n*2\r\n:1\r\n-ERR boom\r\n", func(tx Tx) error {
			tx.Send(Cmd("SISMEMBER", "s", "m"))
			tx.Send(Cmd("LPUSH", "s", "v"))
			return tx.ExecScan(&set, nil)
		}); err != RedisError("ERR boom") || !set {
			t.Fatalf("second error: %v %v", err, set)
		}
		const execNested = "*2\r\n:1\r\n*2\r\n+OK\r\n-ERR nested\r\n"
		for name, tc := range map[string]struct {
			hdr string
			fn  func(Tx) error
		}{
			"Exec": {"+OK\r\n+QUEUED\r\n*1\r\n", func(tx Tx) error { tx.Send(Cmd("EVAL", "return 1", 0)); return tx.Exec() }},
			"ExecScan nil": {"+OK\r\n+QUEUED\r\n+QUEUED\r\n", func(tx Tx) error {
				tx.Send(Cmd("INCR", "k"))
				tx.Send(Cmd("EVAL", "return 1", 0))
				return tx.ExecScan(nil, nil)
			}},
			"ExecScan first": {"+OK\r\n+QUEUED\r\n+QUEUED\r\n", func(tx Tx) error {
				tx.Send(Cmd("INCR", "k"))
				tx.Send(Cmd("EVAL", "return 1", 0))
				return tx.ExecScan(new(int64), nil)
			}},
		} {
			if err := runTx(tc.hdr+execNested, tc.fn); err != RedisError("ERR nested") {
				t.Fatalf("%s: %v", name, err)
			}
		}

		raw, opt := []byte("stale"), Optional[string]{Value: "stale", Valid: true}
		strs, m, zms := []string{"stale"}, map[string]string{"stale": "stale"}, []ZMember{{"stale", 1}}
		var s string
		var n int64
		for _, tc := range []struct {
			dest any
			ok   func() bool
		}{
			{&raw, func() bool { return raw == nil }},
			{&opt, func() bool { return !opt.Valid }},
			{&strs, func() bool { return strs == nil }},
			{&m, func() bool { return m == nil }},
			{&zms, func() bool { return zms == nil }},
			{&s, nil},
			{&n, nil},
		} {
			err := runTx("+OK\r\n+QUEUED\r\n*1\r\n$-1\r\n", func(tx Tx) error { tx.Send(Cmd("GET", "missing")); return tx.ExecScan(tc.dest) })
			if tc.ok != nil && (err != nil || !tc.ok()) || tc.ok == nil && (!errors.Is(err, ErrTypeMismatch) || !strings.HasSuffix(err.Error(), "got nil, which only Optional, a slice, and a map take")) {
				t.Errorf("%T: %v", tc.dest, err)
			}
		}
		if err := runTx("+OK\r\n+QUEUED\r\n+QUEUED\r\n*2\r\n$-1\r\n-ERR late\r\n", func(tx Tx) error {
			tx.Send(Cmd("GET", "missing"))
			tx.Send(Cmd("INCR", "text"))
			return tx.ExecScan(&s, nil)
		}); err != RedisError("ERR late") {
			t.Errorf("error before nil mismatch: %v", err)
		}
	})

	t.Run("second Exec refused", func(t *testing.T) {
		conn, wire := scriptedWire(t, "+OK\r\n+QUEUED\r\n*1\r\n:1\r\n-ERR EXEC without MULTI\r\n")
		var second error
		err := conn.Tx(ctx, func(tx Tx) error {
			tx.Send(Cmd("INCR", "a"))
			if err := tx.Exec(); err != nil {
				return err
			}
			second = tx.Exec()
			return nil
		})
		if n := strings.Count(wire.written.String(), "EXEC"); err != nil || n != 1 || !errors.Is(second, ErrInvalidArgument) {
			t.Fatalf("second Exec=%v count=%d Tx=%v", second, n, err)
		}
	})
}

func TestTxExecErrorsAndExecReply(t *testing.T) {
	ctx := context.Background()
	resp := "+OK\r\n+QUEUED\r\n+QUEUED\r\n" + tcmd("+OK\r\n", "-WRONGTYPE bad\r\n") +
		"+OK\r\n-ERR first queue\r\n-ERR second queue\r\n-EXECABORT Transaction discarded\r\n" +
		"+OK\r\n+QUEUED\r\n" + tcmd(tstr("hello"))
	cli, _ := scriptedClient(t, resp)

	if err := cli.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("SET", "k", "v")); tx.Send(Cmd("INCR", "k")); return tx.Exec() }); err != RedisError("WRONGTYPE bad") {
		t.Fatalf("WRONGTYPE: %v", err)
	}
	if err := cli.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("BAD1")); tx.Send(Cmd("BAD2")); return tx.Exec() }); err != RedisError("ERR first queue") {
		t.Fatalf("first queue error: %v", err)
	}
	var got string
	if err := cli.Tx(ctx, func(tx Tx) error {
		tx.Send(Cmd("GET", "k"))
		return tx.ExecReply(func(r *Reply) error {
			aa, err := r.Array()
			if err == nil {
				got, err = aa[0].String()
			}
			return err
		})
	}); err != nil || got != "hello" {
		t.Fatalf("ExecReply: %q %v", got, err)
	}
	cliEOF, _ := scriptedClient(t, "+OK\r\n")
	if err := cliEOF.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("PING")); return tx.Exec() }); err != io.EOF {
		t.Fatalf("EOF: %v", err)
	}

	const committed = "+OK\r\n+QUEUED\r\n+QUEUED\r\n*2\r\n:1\r\n-ERR inner\r\n"
	conn := newTestConn(committed+committed+committed, 0)
	defer conn.Close()
	send2 := func(tx Tx) { tx.Send(Cmd("INCR", "a")); tx.Send(Cmd("LPUSH", "a", "x")) }
	if err := conn.Tx(ctx, func(tx Tx) error { send2(tx); return tx.Exec() }); err != RedisError("ERR inner") {
		t.Fatalf("Exec error element: %v", err)
	}
	for _, want := range []error{nil, errors.New("of fn")} {
		var inner, execReply error
		err := conn.Tx(ctx, func(tx Tx) error {
			send2(tx)
			execReply = tx.ExecReply(func(r *Reply) error {
				if aa, err := r.Array(); err == nil && len(aa) == 2 {
					inner = aa[1].Err()
				}
				return want
			})
			return execReply
		})
		if execReply != want || err != want || inner != RedisError("ERR inner") {
			t.Errorf("ExecReply(%v): got %v Tx=%v inner=%v", want, execReply, err, inner)
		}
	}
	const aborted = "EXECABORT Transaction discarded because of previous errors."
	called := false
	if err := newTestConn("+OK\r\n+QUEUED\r\n-"+aborted+"\r\n", 0).Tx(ctx, func(tx Tx) error {
		tx.Send(Cmd("INCR", "a"))
		return tx.ExecReply(func(*Reply) error { called = true; return nil })
	}); err != RedisError(aborted) || called {
		t.Errorf("ExecReply on error: %v called=%v", err, called)
	}

	if err := (Tx{}).ExecReply(nil); err != errNilFunc {
		t.Fatalf("zero Tx.ExecReply(nil): %v", err)
	}
	conn, wire := scriptedWire(t, "+OK\r\n+QUEUED\r\n*1\r\n:1\r\n")
	if err := conn.Tx(ctx, func(tx Tx) error {
		tx.Send(Cmd("INCR", "k"))
		if err := tx.ExecReply(nil); err != errNilFunc {
			t.Fatalf("ExecReply(nil): %v", err)
		}
		return nil
	}); err != errNilFunc || wire.written.Len() != 0 || conn.pd != 0 || conn.Err() != nil {
		t.Fatalf("nil ExecReply: err=%v sent=%q pd=%d conn=%v", err, wire.written.String(), conn.pd, conn.Err())
	}

	for _, tc := range []struct {
		code   string
		closed bool
	}{
		{aborted, false},
		{"EXECABORT", false},
		{"EXECABORTED Transaction discarded", true},
		{"ERR EXEC without MULTI", true},
		{"NOPERM this user has no permissions to run the 'exec' command", true},
	} {
		replies := "+OK\r\n+QUEUED\r\n-" + tc.code + "\r\n"
		c := newTestConn(replies, 0)
		if err := c.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("INCR", "k")); return nil }); err != RedisError(tc.code) || (c.Err() != nil) != tc.closed {
			t.Errorf("Conn %s: err=%v closed=%v want=%v", tc.code, err, c.Err() != nil, tc.closed)
		}
		c.Close()
		cli2, wire2 := scriptedClient(t, replies)
		err := cli2.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("INCR", "k")); return nil })
		if st := cli2.Stats(); err != RedisError(tc.code) || wire2.closed != tc.closed || (st.Open == 0) != tc.closed {
			t.Errorf("Client %s: err=%v closed=%v pool=%+v", tc.code, err, wire2.closed, st)
		}
	}
}

func TestTxMultiAndProtocol(t *testing.T) {
	ctx := context.Background()

	t.Run("requires MULTI OK", func(t *testing.T) {
		const denied = RedisError("NOPERM MULTI denied")
		for _, tc := range []struct {
			name, ack string
			size      int
			want      error
		}{
			{"buffered", "-" + string(denied) + "\r\n", 1, denied},
			{"direct", "-" + string(denied) + "\r\n", 4096, denied},
			{"streamed", "-" + string(denied) + "\r\n", 2 * maxCmdBuf, denied},
			{"wrong status", "+QUEUED\r\n", 1, ErrProtocol},
			{"bulk OK", "$2\r\nOK\r\n", 4096, ErrProtocol},
			{"unknown session", "-ERR MULTI calls can not be nested\r\n", 1, RedisError("ERR MULTI calls can not be nested")},
			{"incomplete", "+O", 4096, io.EOF},
		} {
			wire := &scriptedConn{data: []byte(tc.ack), chunk: 1}
			cli, _ := Open("", WithDialer(func(context.Context) (*Conn, error) { return NewConn(wire) }))
			called := false
			err := cli.Tx(ctx, func(tx Tx) error {
				tx.Send(Cmd("SELECT", 1))
				tx.Send(Cmd("SET", "k", strings.Repeat("v", tc.size)))
				if tc.size > 1 {
					if err := tx.Err(); !errors.Is(err, tc.want) {
						t.Errorf("%s Send: %v, want %v", tc.name, err, tc.want)
					}
					return nil
				}
				return tx.ExecReply(func(*Reply) error { called = true; return nil })
			})
			if err != tc.want || called || wire.written.String() != tcmd(tstr("MULTI")) || !wire.closed || cli.Stats().Open != 0 {
				t.Errorf("%s: err=%v called=%t writes=%q closed=%t pool=%+v", tc.name, err, called, wire.written.String(), wire.closed, cli.Stats())
			}
			cli.Close()
		}
	})

	t.Run("MULTI round trip deadlines and short write", func(t *testing.T) {
		const timeout = time.Minute
		for _, name := range []string{"per I/O", "context limit"} {
			var writes []string
			var atWrite []int
			var ackFinished time.Time
			var wire *scriptedConn
			wire = &scriptedConn{
				replies: []string{"+O", "K\r\n", "+QUEUED\r\n", "*1\r\n:42\r\n"},
				onRead: func(b []byte) {
					if string(b) == "K\r\n" {
						ackFinished = time.Now()
					}
				},
				onWrite: func(b []byte) {
					writes = append(writes, string(b))
					atWrite = append(atWrite, len(wire.replies))
				},
			}
			conn, _ := NewConn(wire, WithReadTimeout(timeout), WithWriteTimeout(timeout))
			cctx := ctx
			if name == "context limit" {
				var stop context.CancelFunc
				cctx, stop = context.WithTimeout(ctx, 10*time.Second)
				defer stop()
			}
			var value int64
			err := conn.Tx(cctx, func(tx Tx) error { tx.Send(Cmd("INCR", "k")); return tx.ExecScan(&value) })
			if err != nil || value != 42 || conn.pd != 0 || conn.state != 0 ||
				!slices.Equal(writes, []string{tcmd(tstr("MULTI")), tcmd(tstr("INCR"), tstr("k")) + tcmd(tstr("EXEC"))}) ||
				!slices.Equal(atWrite, []int{4, 2}) || len(wire.wd) != 2 || len(wire.rd) != 3 || ackFinished.IsZero() {
				t.Fatalf("%s: err=%v val=%d writes=%q at=%v wd=%v rd=%v", name, err, value, writes, atWrite, wire.wd, wire.rd)
			}
			if limit, ok := cctx.Deadline(); ok {
				for _, d := range append(wire.wd, wire.rd...) {
					if !d.Equal(limit) {
						t.Fatalf("deadline %v escaped %v", d, limit)
					}
				}
			} else if wire.wd[1].Before(ackFinished.Add(timeout)) || wire.rd[1].Before(ackFinished.Add(timeout)) {
				t.Fatalf("stale deadline: write=%v read=%v ACK=%v", wire.wd, wire.rd, ackFinished)
			}
			conn.Close()
		}

		w := &scriptedConn{shortWrite: true}
		conn, _ := NewConn(w)
		defer conn.Close()
		err := conn.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("INCR", "k")); return nil })
		want := tcmd(tstr("MULTI"))
		if err != io.ErrShortWrite || w.written.String() != want[:len(want)-1] || !w.closed {
			t.Fatalf("short MULTI: %v closed=%t writes=%q", err, w.closed, w.written.String())
		}
	})

	t.Run("invalid queue, discard, or exec ack", func(t *testing.T) {
		for _, tc := range []struct {
			name, replies string
			discard       bool
		}{
			{"queued before EXEC", "+OK\r\n*1\r\n:1\r\n", false},
			{"queued before DISCARD", "+OK\r\n+OK\r\n", true},
			{"DISCARD QUEUED", "+QUEUED\r\n+QUEUED\r\n", true},
			{"DISCARD nil", "+QUEUED\r\n$-1\r\n", true},
		} {
			conn, wire := scriptedWire(t, "+OK\r\n"+tc.replies, WithWriteBuffer(8))
			err := conn.Tx(ctx, func(tx Tx) error {
				tx.Send(Cmd("INCR", "k"))
				if tc.discard {
					return tx.Discard()
				}
				return tx.ExecReply(func(*Reply) error { t.Fatal("unexpected EXEC result"); return nil })
			})
			if err != ErrProtocol || !wire.closed {
				t.Errorf("%s: err=%v closed=%t", tc.name, err, wire.closed)
			}
		}
		for name, commit := range map[string]func(Tx, *int64, *bool) error{
			"Exec":     func(tx Tx, _ *int64, _ *bool) error { return tx.Exec() },
			"ExecScan": func(tx Tx, first *int64, _ *bool) error { return tx.ExecScan(first, nil) },
			"ExecReply": func(tx Tx, _ *int64, called *bool) error {
				return tx.ExecReply(func(*Reply) error { *called = true; return nil })
			},
		} {
			for rname, reply := range map[string]string{
				"short": "*1\r\n:1\r\n", "long": "*3\r\n:1\r\n:2\r\n:3\r\n",
				"integer": ":1\r\n", "status": "+OK\r\n", "null bulk": "$-1\r\n", "oversized": "*4096\r\n",
			} {
				cli, wire := scriptedClient(t, "+OK\r\n+QUEUED\r\n+QUEUED\r\n"+reply)
				first, called := int64(73), false
				err := cli.Tx(ctx, func(tx Tx) error {
					tx.Send(Cmd("INCR", "a"))
					tx.Send(Cmd("INCR", "b"))
					return commit(tx, &first, &called)
				})
				if err != ErrProtocol || called || first != 73 || !wire.closed || cli.Stats().Open != 0 {
					t.Errorf("%s/%s: err=%v called=%t first=%d closed=%t pool=%+v", name, rname, err, called, first, wire.closed, cli.Stats())
				}
			}
		}

		const denied = RedisError("NOPERM DISCARD denied")
		conn, wire := scriptedWire(t, "+OK\r\n+QUEUED\r\n-"+string(denied)+"\r\n+QUEUED\r\n", WithWriteBuffer(16))
		if err := conn.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("SET", "k", "v")); return tx.Discard() }); err != denied {
			t.Fatalf("failed Discard: %v", err)
		}
		if err := conn.Exec(ctx, Cmd("INCR", "k")); !errors.Is(err, ErrClosed) || strings.Contains(wire.written.String(), "INCR") {
			t.Fatalf("after failed DISCARD: %v sent=%q", err, wire.written.String())
		}
	})
}

func TestTxAbortRefusalPanicAndCopies(t *testing.T) {
	ctx := context.Background()

	t.Run("unflushed and flushed abort", func(t *testing.T) {
		cli, sc := scriptedClient(t, "+PONG\r\n")
		abortErr := errors.New("abort")
		if err := cli.Tx(ctx, func(tx Tx) error {
			tx.Send(Cmd("SELECT", 1))
			tx.Send(Cmd("DECRBY", "a", 100))
			return abortErr
		}); err != abortErr || sc.written.Len() != 0 || cli.Stats().Idle != 1 {
			t.Fatalf("unflushed abort: wrote=%q pool=%+v", sc.written.String(), cli.Stats())
		}
		mustPing(t, cli)
		if st := cli.Stats(); st.Dials != 1 {
			t.Fatalf("redialed: %+v", st)
		}

		c2 := newTestConn("+PONG\r\n", 0)
		defer c2.Close()
		if err := c2.Tx(ctx, func(tx Tx) error {
			tx.Send(Cmd("DECRBY", "a", 100))
			tx.Send(Cmd("INCRBY", "b", struct{}{}))
			return nil
		}); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("sticky send error: %v", err)
		}
		mustPing(t, c2)

		c3, sc3 := scriptedWire(t, "+OK\r\n+QUEUED\r\n+OK\r\n+PONG\r\n", WithWriteBuffer(64))
		if err := c3.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("SET", "big", strings.Repeat("x", 200))); return abortErr }); err != abortErr || !strings.Contains(sc3.written.String(), tcmd(tstr("DISCARD"))) {
			t.Fatalf("flushed abort: %v wrote=%q", err, sc3.written.String())
		}
		mustPing(t, c3)
	})

	t.Run("rejects session and unqueued commands", func(t *testing.T) {
		cli, sc := scriptedClient(t, "+OK\r\n+QUEUED\r\n"+tcmd("+OK\r\n"))
		for _, ctrl := range []string{"MULTI", "EXEC", "DISCARD", "RESET", "reset", "QUIT", "WATCH", "SUBSCRIBE", "MONITOR", "SYNC"} {
			err := cli.Tx(ctx, func(tx Tx) error {
				tx.Send(Cmd("SET", "k", "v"))
				tx.Send(Cmd(ctrl))
				tx.Send(Cmd("SET", "k", "after"))
				if err := tx.Err(); !errors.Is(err, ErrInvalidArgument) || tx.Len() != 1 {
					t.Fatalf("%s: sticky err=%v len=%d", ctrl, err, tx.Len())
				}
				return nil
			})
			named := ErrInvalidArgument.Error() + ": " + strings.ToUpper(ctrl)
			if !errors.Is(err, ErrInvalidArgument) || !strings.HasPrefix(err.Error(), named+",") && !strings.HasPrefix(err.Error(), named+" in a Tx") || sc.written.Len() != 0 {
				t.Fatalf("%s: err=%v wrote=%q", ctrl, err, sc.written.String())
			}
		}
		if err := cli.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("SET", "k", "ok")); return tx.Exec() }); err != nil {
			t.Fatalf("valid Tx after refusals: %v", err)
		}

		for _, cmd := range []string{"watch", "QUIT"} {
			conn, wire := scriptedWire(t, "+OK\r\n+QUEUED\r\n+OK\r\n:73\r\n", WithWriteBuffer(24))
			err := conn.Tx(ctx, func(tx Tx) error {
				tx.Send(Cmd("INCR", "before"))
				if cmd == "watch" {
					tx.Send(Cmd(cmd, "k"))
				} else {
					tx.Send(Cmd(cmd))
				}
				tx.Send(Cmd("INCR", "after"))
				return nil
			})
			want := tcmd(tstr("MULTI")) + tcmd(tstr("INCR"), tstr("before")) + tcmd(tstr("DISCARD"))
			if err == nil || wire.written.String() != want {
				t.Fatalf("%s flushed: err=%v sent=%q", cmd, err, wire.written.String())
			}
			if n, err := conn.Int(ctx, Cmd("DBSIZE")); n != 73 || err != nil {
				t.Fatalf("%s next: %d, %v", cmd, n, err)
			}
		}
	})

	t.Run("panic and kept handle", func(t *testing.T) {
		cli, sc := scriptedClient(t, "")
		if p := catchPanic(func() { _ = cli.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("DECRBY", "a", 100)); panic("boom") }) }); p != "boom" ||
			sc.written.Len() != 0 || !sc.closed || cli.Stats().Open != 0 || cli.Stats().InUse != 0 || cli.Stats().Idle != 0 {
			t.Fatalf("Client.Tx panic: p=%v wrote=%q closed=%v pool=%+v", p, sc.written.String(), sc.closed, cli.Stats())
		}
		conn := newTestConn("+OK\r\n+QUEUED\r\n", 0)
		if p := catchPanic(func() { _ = conn.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("INCR", "a")); panic("boom") }) }); p != "boom" || conn.Err() == nil {
			t.Fatalf("Conn.Tx panic: p=%v err=%v", p, conn.Err())
		}

		conn2, wire := scriptedWire(t, "+OK\r\n+QUEUED\r\n+QUEUED\r\n*2\r\n:1\r\n:2\r\n+OK\r\n+QUEUED\r\n*1\r\n:3\r\n", WithWriteBuffer(8))
		var saved Tx
		mustNoErr(t, conn2.Tx(ctx, func(tx Tx) error {
			saved = tx
			saved.Send(Cmd("INCR", "k"))
			tx.Send(Cmd("INCR", "k"))
			var first, second int64
			if err := saved.ExecScan(&first, &second); saved.Len() != 2 || tx.Len() != 2 || err != nil || first != 1 || second != 2 {
				t.Fatalf("ExecScan: len=%d/%d got %d,%d err=%v", saved.Len(), tx.Len(), first, second, err)
			}
			return nil
		}))
		err := conn2.Tx(ctx, func(tx Tx) error {
			saved.Send(Cmd("INCR", "kept"))
			if saved.Err() != ErrClosed || saved.Exec() != ErrClosed || saved.Discard() != ErrClosed {
				t.Fatal("copy usable in another Tx")
			}
			tx.Send(Cmd("INCR", "b"))
			return nil
		})
		if err != nil || saved.Exec() != ErrClosed || saved.Discard() != ErrClosed ||
			!errors.Is(saved.ExecScan(123), ErrInvalidArgument) || saved.ExecReply(nil) != errNilFunc ||
			strings.Contains(wire.written.String(), "kept") {
			t.Fatalf("later Tx / kept: err=%v wrote=%q", err, wire.written.String())
		}
	})
}

var errBroken = errors.New("broken pipe")

func TestTxCancellationAndDeadlines(t *testing.T) {
	bg := context.Background()

	t.Run("unwritten cancellation and broken conn", func(t *testing.T) {
		conn, wire := scriptedWire(t, "+PONG\r\n", WithWriteBuffer(64))
		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		if err := conn.Tx(ctx, func(tx Tx) error {
			cancel()
			tx.Send(Cmd("SET", "k", strings.Repeat("x", 100)))
			if tx.Len() != 0 {
				t.Errorf("expect 0 queued, got %d", tx.Len())
			}
			if err := tx.ExecScan(123); !errors.Is(err, ErrInvalidArgument) {
				t.Errorf("canceled ExecScan(123): %v", err)
			}
			if err := tx.ExecReply(nil); err != errNilFunc {
				t.Errorf("canceled ExecReply(nil): %v", err)
			}
			return tx.Err()
		}); err != context.Canceled || wire.written.Len() != 0 || conn.Err() != nil {
			t.Fatalf("Send after cancel: err=%v sent=%q conn=%v", err, wire.written.String(), conn.Err())
		}
		for _, call := range []func(Tx) error{
			func(tx Tx) error { return tx.ExecScan(123) },
			func(tx Tx) error { return tx.ExecReply(nil) },
		} {
			cctx, ccancel := context.WithCancel(bg)
			if err := conn.Tx(cctx, func(tx Tx) error {
				tx.Send(Cmd("INCR", "k"))
				ccancel()
				return call(tx)
			}); !errors.Is(err, ErrInvalidArgument) || wire.written.Len() != 0 || conn.Err() != nil {
				t.Fatalf("canceled before commit refusal: err=%v sent=%q conn=%v", err, wire.written.String(), conn.Err())
			}
		}
		mustPing(t, conn)

		// Closing Conn and canceling ctx inside Tx still reports ErrClosed, not context.Canceled.
		for _, op := range []string{"Send", "Discard"} {
			cc := newTestConn("+OK\r\n", 0)
			cctx, ccancel := context.WithCancel(bg)
			var txErr error
			err := cc.Tx(cctx, func(tx Tx) error {
				cc.Close()
				ccancel()
				if op == "Send" {
					tx.Send(Cmd("PING"))
				} else {
					_ = tx.Discard()
				}
				txErr = tx.Err()
				return nil
			})
			if !errors.Is(err, ErrClosed) || !errors.Is(txErr, ErrClosed) {
				t.Errorf("closed+canceled Tx %s: err=%v tx.Err=%v", op, err, txErr)
			}
		}

		conn2, wire2 := scriptedWire(t, "+PONG\r\n")
		ectx := newEndingCtx()
		if err := conn2.Tx(ectx, func(tx Tx) error {
			tx.Send(Cmd("INCR", "k"))
			ectx.arm(1, ectx.cancel)
			return tx.Exec()
		}); err != context.Canceled || wire2.written.Len() != 0 || conn2.Err() != nil {
			t.Fatalf("endingCtx: err=%v sent=%q conn=%v", err, wire2.written.String(), conn2.Err())
		}
		mustPing(t, conn2)

		// Discard after a post-cancel Send returns ctx.Err() once and nil thereafter.
		for _, flushed := range []bool{false, true} {
			var opts []ConnOption
			reply := "+PONG\r\n"
			if flushed {
				opts = []ConnOption{WithWriteBuffer(8)}
				reply = "+OK\r\n"
			}
			connD, wireD := scriptedWire(t, reply, opts...)
			cctx, ccancel := context.WithCancel(bg)
			var first, second error
			err := connD.Tx(cctx, func(tx Tx) error {
				if flushed {
					tx.Send(Cmd("SET", "k", strings.Repeat("x", 32)))
				}
				ccancel()
				tx.Send(Cmd("INCR", "k"))
				first = tx.Discard()
				second = tx.Discard()
				return first
			})
			if err != context.Canceled || first != context.Canceled || second != nil || (connD.Err() != nil) != flushed || wireD.closed != flushed {
				t.Errorf("Discard after canceled Send (flushed=%t): err=%v first=%v second=%v conn=%v closed=%t",
					flushed, err, first, second, connD.Err(), wireD.closed)
			}
			if !flushed {
				mustPing(t, connD)
			}
		}

		// Discard after Send hits unwritten ctx cancel during flush returns ctx.Err() and keeps Conn open.
		connU, wireU := scriptedWire(t, "+PONG\r\n", WithWriteBuffer(8))
		ectxU := newEndingCtx()
		var firstU, secondU error
		if err := connU.Tx(ectxU, func(tx Tx) error {
			ectxU.arm(1, ectxU.cancel)
			tx.Send(Cmd("SET", "k", strings.Repeat("x", 32)))
			firstU = tx.Discard()
			secondU = tx.Discard()
			return firstU
		}); err != context.Canceled || firstU != context.Canceled || secondU != nil || wireU.written.Len() != 0 || connU.Err() != nil {
			t.Fatalf("Discard after unwritten Send flush: err=%v first=%v second=%v sent=%q conn=%v",
				err, firstU, secondU, wireU.written.String(), connU.Err())
		}
		mustPing(t, connU)

		for _, on := range []string{"Conn", "Client"} {
			dctx, dcancel := context.WithDeadline(bg, time.Now().Add(time.Hour))
			var w *scriptedConn
			w = &scriptedConn{
				data: []byte("+PONG\r\n"),
				onWD: func(time.Time) error { w.onWD = nil; dcancel(); return nil },
			}
			c, _ := NewConn(w)
			cli, _ := Open("", WithMaxIdle(1), WithDialer(func(context.Context) (*Conn, error) { return c, nil }))
			commit := func(tx Tx) error { tx.Send(Cmd("INCR", "k")); return tx.Exec() }
			var err error
			var tgt commander = c
			if on == "Conn" {
				err = c.Tx(dctx, commit)
			} else {
				err, tgt = cli.Tx(dctx, commit), cli
				if cli.Stats().Idle != 1 {
					t.Errorf("Client: %+v", cli.Stats())
				}
			}
			if err != context.Canceled || w.written.Len() != 0 {
				t.Errorf("%s.Tx: err=%v wrote=%q", on, err, w.written.String())
			}
			mustPing(t, tgt)
			cli.Close()
			dcancel()
		}

		hctx, hcancel := context.WithTimeout(bg, time.Hour)
		defer hcancel()
		for _, deadlines := range []bool{false, true} {
			bw := &scriptedConn{writeErr: errBroken}
			if deadlines {
				bw = &scriptedConn{onWD: func(time.Time) error { bw.onWD = nil; return errBroken }}
			}
			bc, _ := NewConn(bw)
			if err := bc.Tx(hctx, func(tx Tx) error { tx.Send(Cmd("INCR", "k")); return tx.Exec() }); err != errBroken || bc.Err() != errBroken || !bw.closed {
				t.Errorf("broken deadlines=%v: err=%v conn=%v closed=%v", deadlines, err, bc.Err(), bw.closed)
			}
		}
	})

	t.Run("MULTI round-trip cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		var writes []string
		var wire *scriptedConn
		wire = &scriptedConn{
			replies: []string{"+OK\r\n"},
			onWrite: func(b []byte) { writes = append(writes, string(b)) },
			onWD: func(time.Time) error {
				if len(wire.wd) == 2 {
					cancel()
				}
				return nil
			},
		}
		conn, _ := NewConn(wire, WithWriteTimeout(time.Second))
		defer conn.Close()
		if err := conn.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("INCR", "k")); return nil }); err != context.Canceled || !wire.closed || !slices.Equal(writes, []string{tcmd(tstr("MULTI"))}) {
			t.Fatalf("cancel after MULTI: err=%v closed=%t writes=%q", err, wire.closed, writes)
		}

		for _, withConn := range []bool{false, true} {
			synctest.Test(t, func(t *testing.T) {
				wire := newChanConn()
				cli := openDialClient(t, func(context.Context) (*Conn, error) { return NewConn(wire, WithReadTimeout(0), WithWriteTimeout(0)) })
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				txFn := func(tx Tx) error { tx.Send(Cmd("INCR", "k")); return nil }
				result := make(chan error, 1)
				go func() {
					if !withConn {
						result <- cli.Tx(ctx, txFn)
						return
					}
					result <- cli.WithConn(ctx, func(c *Conn) error { return c.Tx(ctx, txFn) })
				}()
				wire.in <- []byte("+O")
				synctest.Wait()
				cancel()
				synctest.Wait()
				select {
				case err := <-result:
					t.Fatalf("withConn=%v: canceling ended MULTI wait: %v", withConn, err)
				default:
				}
				wire.in <- []byte("K\r\n")
				if err := <-result; err != context.Canceled || wire.written() != tcmd(tstr("MULTI")) || !wire.isClosed() || cli.Stats().Open != 0 {
					t.Fatalf("withConn=%v: err=%v written=%q closed=%t %+v", withConn, err, wire.written(), wire.isClosed(), cli.Stats())
				}
			})
		}
	})

	t.Run("canceled before and during EXEC", func(t *testing.T) {
		commits := map[string]func(Tx) error{
			"Exec":     Tx.Exec,
			"ExecScan": func(tx Tx) error { var s string; return tx.ExecScan(&s) },
			"ExecReply": func(tx Tx) error {
				return tx.ExecReply(func(*Reply) error { t.Fatal("EXEC callback ran"); return nil })
			},
		}
		for _, tc := range []struct {
			call, commit string
			flushed      bool
		}{
			{"Conn", "auto", false},
			{"Client", "auto", true},
			{"Client", "Exec", false},
			{"Watch outer", "ExecScan", true},
			{"Watch inner", "ExecReply", false},
		} {
			outer, cancelOuter := context.WithCancel(bg)
			inner, cancelInner := context.WithCancel(bg)
			defer cancelOuter()
			defer cancelInner()
			conn, wire := scriptedWire(t, "+OK\r\n+OK\r\n", WithWriteBuffer(48))
			cli, _ := Open("", WithDialer(func(context.Context) (*Conn, error) { return conn, nil }))
			work := func(tx Tx) error {
				val := "v"
				if tc.flushed {
					val = strings.Repeat("x", 200)
				}
				tx.Send(Cmd("SET", "k", val))
				if err := tx.Err(); err != nil || strings.Contains(wire.written.String(), "MULTI") != tc.flushed {
					t.Fatalf("MULTI flushed=%v err=%v", tc.flushed, err)
				}
				if tc.call == "Watch inner" {
					if err := conn.Pipeline(bg, func(Pipeline) error { return nil }); err != ErrPending {
						t.Fatalf("Pipeline inside Tx: %v", err)
					}
				}
				if tc.call == "Client" || tc.call == "Watch outer" {
					cancelOuter()
				} else {
					cancelInner()
				}
				if fn := commits[tc.commit]; fn != nil {
					if err := fn(tx); err != context.Canceled {
						t.Errorf("%s/%s explicit commit: %v", tc.call, tc.commit, err)
					}
				}
				return nil
			}
			var err error
			switch tc.call {
			case "Conn":
				err = conn.Tx(inner, work)
			case "Client":
				err = cli.Tx(outer, work)
			default:
				err = cli.Watch(outer, []string{"k"}, func(conn *Conn) error { return conn.Tx(inner, work) })
			}
			sent := wire.written.String()
			if err != context.Canceled || strings.Contains(sent, "EXEC") || strings.Contains(sent, "DISCARD") ||
				strings.Contains(sent, "SET") && !tc.flushed || wire.closed != tc.flushed ||
				!tc.flushed && (conn.pd != 0 || conn.state != 0 || conn.bw.Buffered() != 0) {
				t.Fatalf("%s/%s: err=%v closed=%v pd=%d state=%b buf=%d sent=%q", tc.call, tc.commit, err, wire.closed, conn.pd, conn.state, conn.bw.Buffered(), sent)
			}
			cli.Close()
		}

		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		want := tcmd(tstr("MULTI")) + tcmd(tstr("SET"), tstr("k"), tstr("v"))
		var w *scriptedConn
		w = &scriptedConn{
			data: []byte("+OK\r\n"),
			onWrite: func([]byte) {
				if w.written.Len() == len(want) {
					cancel()
				}
			},
		}
		conn, _ := NewConn(w, WithWriteBuffer(32))
		defer conn.Close()
		if err := conn.Tx(ctx, func(tx Tx) error {
			tx.Send(Cmd("SET", "k", "v"))
			if w.written.Len() != 0 {
				t.Fatal("expected MULTI and SET buffered")
			}
			return nil
		}); err != context.Canceled || !w.closed || w.written.String() != want {
			t.Fatalf("room for EXEC: err=%v closed=%v sent=%q", err, w.closed, w.written.String())
		}

		const bufSize = 8
		value := strings.Repeat("v", 65514)
		queued, exec := tcmd(tstr("MULTI"))+tcmd(tstr("SET"), tstr("k"), tstr(value)), tcmd(tstr("EXEC"))
		for _, tc := range []struct {
			name, execReply       string
			cancelOuter, execSent bool
			want                  error
		}{
			{"inner canceled before EXEC", "*1\r\n+OK\r\n", false, false, context.Canceled},
			{"outer canceled before EXEC", "*1\r\n+OK\r\n", true, false, context.Canceled},
			{"EXEC confirmed", "*1\r\n+OK\r\n", false, true, nil},
			{"EXEC result unknown", "", false, true, io.EOF},
		} {
			outer, cancelOuter := context.WithCancel(bg)
			inner, cancelInner := context.WithCancel(bg)
			defer cancelOuter()
			defer cancelInner()
			wantWire := queued
			if tc.execSent {
				wantWire += exec
			}
			cancelWho, canceled, live := cancelInner, inner, outer
			if tc.cancelOuter {
				cancelWho, canceled, live = cancelOuter, outer, inner
			}
			var w *scriptedConn
			w = &scriptedConn{
				data:  []byte("+OK\r\n+QUEUED\r\n" + tc.execReply),
				chunk: len("+OK\r\n"),
				onWrite: func([]byte) {
					if w.written.Len() == len(wantWire) {
						cancelWho()
					}
				},
			}
			cli, _ := Open("", WithDialer(func(context.Context) (*Conn, error) { return NewConn(w, WithWriteBuffer(bufSize)) }))
			err := cli.WithConn(outer, func(conn *Conn) error {
				return conn.Tx(inner, func(tx Tx) error {
					tx.Send(Cmd("SET", "k", value))
					if got := w.written.String(); got != queued[:len(queued)-bufSize] {
						t.Fatalf("%s before commit: wrote %d/%d", tc.name, len(got), len(queued)-bufSize)
					}
					return tx.Err()
				})
			})
			if canceled.Err() != context.Canceled || live.Err() != nil ||
				w.written.String() != wantWire || !tc.execSent && w.off != len("+OK\r\n") ||
				err != tc.want || w.closed != (tc.want != nil) || (cli.Stats().Idle == 1) != (tc.want == nil) {
				t.Fatalf("%s: err=%v want=%v sent=%d/%d read=%d closed=%v pool=%+v",
					tc.name, err, tc.want, w.written.Len(), len(wantWire), w.off, w.closed, cli.Stats())
			}
			cli.Close()
		}
	})

	t.Run("nested call retains context", func(t *testing.T) {
		conn, _ := NewConn(discardPipe(t), WithReadTimeout(time.Second), WithWriteTimeout(time.Second))
		defer conn.Close()
		ctx, cancel := context.WithTimeout(bg, 30*time.Millisecond)
		defer cancel()
		err := conn.Tx(ctx, func(tx Tx) error {
			if err := conn.Exec(bg, Cmd("PING")); err != ErrPending {
				t.Errorf("nested call: %v", err)
			}
			tx.Send(Cmd("PING"))
			return nil
		})
		if err != context.DeadlineExceeded || conn.Err() != err {
			t.Fatalf("deadline lost: err=%v conn=%v", err, conn.Err())
		}
	})
}

func TestTxNoAlloc(t *testing.T) {
	cli := benchClient("+OK\r\n+QUEUED\r\n+QUEUED\r\n" + tcmd(":1\r\n", ":2\r\n"))
	defer cli.Close()
	ctx := context.Background()
	if allocs := testing.AllocsPerRun(200, func() {
		var a, b int64
		if err := cli.Tx(ctx, func(tx Tx) error {
			tx.Send(Cmd("INCR", "a"))
			tx.Send(Cmd("INCR", "b"))
			return tx.ExecScan(&a, &b)
		}); err != nil || a != 1 || b != 2 {
			t.Fatal(a, b, err)
		}
	}); allocs != 0 {
		t.Fatalf("expect 0 allocs in Client.Tx, got %v", allocs)
	}
}

func TestWatch(t *testing.T) {
	ctx := context.Background()
	watch := tcmd(tstr("WATCH"), tstr("a"), tstr("b"))
	unwatch := tcmd(tstr("UNWATCH"))
	boom := errors.New("boom")
	txIncr := func(tx Tx) error { tx.Send(Cmd("INCR", "a")); return nil }

	t.Run("Conn.Watch cases", func(t *testing.T) {
		for _, tc := range []struct {
			name, replies string
			fn            func(*testing.T, *Conn) error
			want          error
			sent          string
			closed        bool
		}{
			{"nil, no Tx", "+OK\r\n+OK\r\n", func(*testing.T, *Conn) error { return nil }, nil, unwatch, false},
			{"error, no Tx", "+OK\r\n+OK\r\n", func(*testing.T, *Conn) error { return boom }, boom, unwatch, false},
			{"Tx committed", "+OK\r\n+OK\r\n+QUEUED\r\n*1\r\n:1\r\n", func(_ *testing.T, c *Conn) error { return c.Tx(ctx, txIncr) }, nil, tcmd(tstr("MULTI")) + tcmd(tstr("INCR"), tstr("a")) + tcmd(tstr("EXEC")), false},
			{"Tx aborted", "+OK\r\n+OK\r\n+QUEUED\r\n*-1\r\n", func(_ *testing.T, c *Conn) error { return c.Tx(ctx, txIncr) }, ErrTxAborted, tcmd(tstr("MULTI")) + tcmd(tstr("INCR"), tstr("a")) + tcmd(tstr("EXEC")), false},
			{"Tx discarded", "+OK\r\n+OK\r\n", func(_ *testing.T, c *Conn) error {
				return c.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("INCR", "a")); return boom })
			}, boom, unwatch, false},
			{"Pipeline replies read", "+OK\r\n:1\r\n-ERR first\r\n:3\r\n+OK\r\n", func(_ *testing.T, c *Conn) error {
				return c.Pipeline(ctx, func(p Pipeline) error {
					for range 3 {
						p.Send(Cmd("INCR", "a"))
					}
					_, err := p.RecvInt64()
					return err
				})
			}, RedisError("ERR first"), strings.Repeat(tcmd(tstr("INCR"), tstr("a")), 3) + unwatch, false},
			{"Pipeline Send error", "+OK\r\n:1\r\n+OK\r\n", func(t *testing.T, c *Conn) error {
				return c.Pipeline(ctx, func(p Pipeline) error {
					p.Send(Cmd("INCR", "a"))
					p.Send(Cmd("EXPIRE", "a", time.Second))
					if p.Err() == nil {
						t.Fatal("expect Send refused")
					}
					return nil
				})
			}, ErrInvalidArgument, tcmd(tstr("INCR"), tstr("a")) + unwatch, false},
			{"Pipeline unsent on error", "+OK\r\n+OK\r\n", func(_ *testing.T, c *Conn) error {
				return c.Pipeline(ctx, func(p Pipeline) error { p.Send(Cmd("INCR", "a")); return boom })
			}, boom, unwatch, false},
			{"nested", "+OK\r\n+OK\r\n", func(t *testing.T, c *Conn) error {
				return c.Watch(ctx, []string{"c"}, func(*Conn) error { t.Fatal("nested ran"); return nil })
			}, errWatchNested, unwatch, false},
			{"WATCH refused", "-NOPERM denied\r\n", func(t *testing.T, _ *Conn) error { t.Fatal("callback ran"); return nil }, RedisError("NOPERM denied"), "", false},
			{"UNWATCH lost", "+OK\r\n", func(*testing.T, *Conn) error { return nil }, nil, unwatch, true},
		} {
			conn, wire := scriptedWire(t, tc.replies)
			err := conn.Watch(ctx, []string{"a", "b"}, func(c *Conn) error {
				if c != conn {
					t.Fatal("expect callback given its Conn")
				}
				return tc.fn(t, c)
			})
			if !errors.Is(err, tc.want) || wire.written.String() != watch+tc.sent || (conn.Err() != nil) != tc.closed ||
				conn.state&stateWatch != 0 && !tc.closed || tc.closed && tc.want != nil && !strings.Contains(conn.Err().Error(), errWatchOpen.Error()) {
				t.Errorf("%s: err=%v want=%v sent=%q conn=%v state=%b closed=%t", tc.name, err, tc.want, wire.written.String(), conn.Err(), conn.state, tc.closed)
			}
		}
		conn := newTestConn("+OK\r\n", 0)
		defer conn.Close()
		if e1, e2 := conn.Watch(ctx, nil, func(*Conn) error { return nil }), conn.Watch(ctx, []string{"a"}, nil); e1 != errNoKeys || e2 != errNilFunc {
			t.Fatalf("validation: %v / %v", e1, e2)
		}
		func() {
			defer func() { _ = recover() }()
			_ = conn.Watch(ctx, []string{"a"}, func(*Conn) error { panic("boom") })
		}()
		if !errors.Is(conn.Err(), ErrClosed) {
			t.Fatalf("after panic: %v", conn.Err())
		}
	})

	t.Run("Client.Watch conflict and auto-UNWATCH", func(t *testing.T) {
		cli, sc := scriptedClient(t, "+OK\r\n$3\r\n100\r\n+OK\r\n+QUEUED\r\n*-1\r\n+OK\r\n$2\r\n10\r\n+OK\r\n+PONG\r\n")
		if err := cli.Watch(ctx, []string{"bal"}, func(c *Conn) error {
			bal, err := c.Int64(ctx, Cmd("GET", "bal"))
			if err != nil || bal != 100 {
				return err
			}
			return c.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("DECRBY", "bal", 50)); return tx.Exec() })
		}); err != ErrTxAborted || cli.Stats().Idle != 1 {
			t.Fatalf("conflict: %v %+v", err, cli.Stats())
		}
		lowBal := errors.New("insufficient balance")
		if err := cli.Watch(ctx, []string{"bal"}, func(c *Conn) error {
			bal, err := c.Int64(ctx, Cmd("GET", "bal"))
			if err == nil && bal < 50 {
				return lowBal
			}
			return err
		}); err != lowBal || cli.Stats().Idle != 1 || !strings.Contains(sc.written.String(), unwatch) {
			t.Fatalf("early exit: %v %+v sent=%q", err, cli.Stats(), sc.written.String())
		}
		mustPing(t, cli)
	})

	t.Run("guards one Tx", func(t *testing.T) {
		for _, tc := range []struct {
			name, replies string
			first         func(Tx) error
			want          error
		}{
			{"aborted", "+OK\r\n+QUEUED\r\n*-1\r\n", txIncr, ErrTxAborted},
			{"committed", "+OK\r\n+QUEUED\r\n*1\r\n:1\r\n", txIncr, nil},
			{"discarded", "+OK\r\n+QUEUED\r\n+OK\r\n", func(tx Tx) error { tx.Send(Cmd("INCR", "a")); return tx.Discard() }, nil},
		} {
			conn, wire := scriptedWire(t, "+OK\r\n"+tc.replies, WithWriteBuffer(8))
			var errs []error
			err := conn.Watch(ctx, []string{"k"}, func(c *Conn) error {
				for range 2 {
					errs = append(errs, c.Tx(ctx, tc.first))
				}
				return nil
			})
			if err != nil || len(errs) != 2 || errs[0] != tc.want ||
				!errors.Is(errs[1], ErrInvalidArgument) || errs[1].Error() != "redisgo: invalid argument: Tx in the callback of Watch after a Tx ended its watch, which would commit unwatched: call Watch again for each Tx" ||
				strings.Count(wire.written.String(), "MULTI") != 1 || strings.Contains(wire.written.String(), "UNWATCH") || conn.Err() != nil {
				t.Errorf("%s: Watch=%v Tx=%v conn=%v sent=%q", tc.name, err, errs, conn.Err(), wire.written.String())
			}
		}

		// Small-payload (unwritten) Discard and callback error also end the single Tx of Watch,
		// refusing a second Tx in the same Watch callback identically to a flushed Tx.
		for _, tc := range []struct {
			name  string
			first func(Tx) error
			want  string
		}{
			{"small discard", func(tx Tx) error { tx.Send(Cmd("INCR", "a")); return tx.Discard() }, ""},
			{"callback error", func(Tx) error { return errors.New("nothing") }, "nothing"},
		} {
			conn, wire := scriptedWire(t, "+OK\r\n+OK\r\n+OK\r\n+OK\r\n+QUEUED\r\n*1\r\n:1\r\n")
			if err := conn.Watch(ctx, []string{"k"}, func(c *Conn) error {
				err1 := c.Tx(ctx, tc.first)
				if (tc.want == "" && err1 != nil) || (tc.want != "" && (err1 == nil || err1.Error() != tc.want)) {
					t.Errorf("%s first Tx: %v", tc.name, err1)
				}
				if err2 := c.Tx(ctx, txIncr); !errors.Is(err2, ErrInvalidArgument) || err2 != errWatchEnded {
					t.Errorf("%s second Tx: got %v, want %v", tc.name, err2, errWatchEnded)
				}
				// Calling Watch again inside the callback un-watches the old keys first, then watches anew.
				return c.Watch(ctx, []string{"k"}, func(c *Conn) error { return c.Tx(ctx, txIncr) })
			}); err != nil || strings.Count(wire.written.String(), "UNWATCH") != 1 || strings.Count(wire.written.String(), "WATCH") != 3 || conn.Err() != nil {
				t.Fatalf("%s Watch retry: err=%v cerr=%v wrote=%q", tc.name, err, conn.Err(), wire.written.String())
			}
		}

		// Second Tx after committed Tx is refused even if its ctx is already canceled,
		// nested Watch before any Tx is refused even if its ctx is already canceled or conn is closed,
		// and RESET inside Watch is refused (even with canceled ctx) so it cannot silently unwatch.
		canceled, stopCanceled := context.WithCancel(ctx)
		stopCanceled()
		connC, wireC := scriptedWire(t, "+OK\r\n+OK\r\n+QUEUED\r\n*1\r\n:1\r\n")
		mustNoErr(t, connC.Watch(ctx, []string{"k"}, func(c *Conn) error {
			if err := c.Exec(ctx, Cmd("RESET")); err != errResetInWatch {
				t.Errorf("RESET in Watch: %v", err)
			}
			if err := c.Exec(canceled, Cmd("RESET")); err != errResetInWatch {
				t.Errorf("RESET in Watch canceled ctx: %v", err)
			}
			if err := c.Watch(canceled, []string{"k2"}, func(*Conn) error { return nil }); err != errWatchNested {
				t.Errorf("nested Watch canceled ctx: %v", err)
			}
			mustNoErr(t, c.Tx(ctx, txIncr))
			if err := c.Tx(canceled, txIncr); err != errWatchEnded {
				t.Errorf("second Tx canceled ctx: %v", err)
			}
			return nil
		}))
		if strings.Contains(wireC.written.String(), "RESET") {
			t.Fatalf("RESET was written: %q", wireC.written.String())
		}

		// Refusal precedence over ErrClosed: second Tx after failed Tx and nested Watch after Close.
		connD, _ := scriptedWire(t, "+OK\r\n-NOPERM MULTI\r\n")
		_ = connD.Watch(ctx, []string{"k"}, func(c *Conn) error {
			_ = c.Tx(ctx, txIncr) // fails with -NOPERM MULTI, closing c
			if err := c.Tx(ctx, txIncr); err != errWatchEnded {
				t.Errorf("second Tx after failed Tx: got %v, want %v", err, errWatchEnded)
			}
			return nil
		})
		connE, _ := scriptedWire(t, "+OK\r\n")
		_ = connE.Watch(ctx, []string{"k"}, func(c *Conn) error {
			c.Close()
			if err := c.Watch(ctx, []string{"k2"}, func(*Conn) error { return nil }); err != errWatchNested {
				t.Errorf("nested Watch after Close: got %v, want %v", err, errWatchNested)
			}
			return nil
		})
		// Panic inside Watch restores inWatch so a recovered caller sees ErrClosed, not errWatchNested.
		connP, _ := scriptedWire(t, "+OK\r\n")
		if p := catchPanic(func() {
			_ = connP.Watch(ctx, []string{"k"}, func(*Conn) error { panic("watch-boom") })
		}); p != "watch-boom" {
			t.Fatalf("Watch panic: %v", p)
		}
		if err := connP.Watch(ctx, []string{"k"}, func(*Conn) error { return nil }); !errors.Is(err, ErrClosed) {
			t.Fatalf("Watch after panic: got %v, want ErrClosed", err)
		}
	})

	t.Run("outer Conn.Watch context cancels inner ops and owns deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cc := newChanConn()
			conn, err := NewConn(cc, WithReadTimeout(0), WithWriteTimeout(0))
			mustNoErr(t, err)
			defer conn.Close()

			outer, cancelOuter := context.WithCancel(ctx)
			inner, cancelInner := context.WithCancel(ctx)
			defer cancelInner()

			done := make(chan error, 1)
			go func() {
				done <- conn.Watch(outer, []string{"k"}, func(c *Conn) error {
					_, err := c.Strings(inner, Cmd("BLPOP", "q", 0).Blocking())
					return err
				})
			}()
			cc.in <- []byte("+OK\r\n")
			synctest.Wait()
			cancelOuter()
			if err := <-done; err != context.Canceled {
				t.Fatalf("Watch outer cancel BLPOP: %v", err)
			}
		})

		// Outer Conn.Watch cancellation stops inner Pipeline and Tx with distinct inner ctx.
		for _, mode := range []string{"Pipeline", "Tx"} {
			conn, wire := scriptedWire(t, "+OK\r\n")
			outer, cancelOuter := context.WithCancel(ctx)
			inner, cancelInner := context.WithCancel(ctx)
			defer cancelInner()
			err := conn.Watch(outer, []string{"k"}, func(c *Conn) error {
				if mode == "Pipeline" {
					return c.Pipeline(inner, func(p Pipeline) error {
						p.Send(Cmd("SET", "k", "v"))
						cancelOuter()
						return nil
					})
				}
				return c.Tx(inner, func(tx Tx) error {
					tx.Send(Cmd("SET", "k", "v"))
					cancelOuter()
					return nil
				})
			})
			if err != context.Canceled || wire.written.String() != tcmd(tstr("WATCH"), tstr("k")) {
				t.Fatalf("Watch outer cancel %s: err=%v wrote=%q", mode, err, wire.written.String())
			}
		}

		// Outer Conn.Watch deadline expiring during an inner call with a cancel-only ctx
		// returns context.DeadlineExceeded immediately without waiting ctxLag (1s).
		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()
		go func() {
			buf := make([]byte, 256)
			_, _ = b.Read(buf) // WATCH
			_, _ = b.Write([]byte("+OK\r\n"))
			_, _ = b.Read(buf) // GET (stall reply)
		}()
		conn, err := NewConn(a, WithReadTimeout(0), WithWriteTimeout(0))
		mustNoErr(t, err)
		defer conn.Close()
		outer, cancelOuter := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancelOuter()
		inner, cancelInner := context.WithCancel(ctx)
		defer cancelInner()
		start := time.Now()
		err = conn.Watch(outer, []string{"k"}, func(c *Conn) error {
			_, err := c.String(inner, Cmd("GET", "k"))
			return err
		})
		if err != context.DeadlineExceeded || time.Since(start) >= 500*time.Millisecond {
			t.Fatalf("Watch outer deadline: err=%v elapsed=%v", err, time.Since(start))
		}

		// Nested Conn.Watch retry with a distinct cancelable attemptCtx still propagates outerCtx cancellation.
		synctest.Test(t, func(t *testing.T) {
			cc := newChanConn()
			conn, err := NewConn(cc, WithReadTimeout(0), WithWriteTimeout(0))
			mustNoErr(t, err)
			defer conn.Close()

			outer, cancelOuter := context.WithCancel(ctx)
			attempt, cancelAttempt := context.WithCancel(ctx)
			defer cancelAttempt()
			inner, cancelInner := context.WithCancel(ctx)
			defer cancelInner()

			done := make(chan error, 1)
			go func() {
				done <- conn.Watch(outer, []string{"k"}, func(c *Conn) error {
					_ = c.Tx(attempt, func(tx Tx) error { return tx.Discard() })
					return c.Watch(attempt, []string{"k"}, func(c *Conn) error {
						_, err := c.Strings(inner, Cmd("BLPOP", "q", 0).Blocking())
						return err
					})
				})
			}()
			cc.in <- []byte("+OK\r\n") // outer WATCH
			cc.in <- []byte("+OK\r\n") // UNWATCH before retry WATCH
			cc.in <- []byte("+OK\r\n") // retry WATCH
			synctest.Wait()
			cancelOuter()
			if err := <-done; err != context.Canceled {
				t.Fatalf("nested Watch retry outer cancel BLPOP: %v", err)
			}
		})
		for _, mode := range []string{"Pipeline", "Tx"} {
			conn, wire := scriptedWire(t, "+OK\r\n+OK\r\n+OK\r\n")
			outer, cancelOuter := context.WithCancel(ctx)
			attempt, cancelAttempt := context.WithCancel(ctx)
			defer cancelAttempt()
			inner, cancelInner := context.WithCancel(ctx)
			defer cancelInner()
			err := conn.Watch(outer, []string{"k"}, func(c *Conn) error {
				_ = c.Tx(attempt, func(tx Tx) error { return tx.Discard() })
				return c.Watch(attempt, []string{"k"}, func(c *Conn) error {
					if mode == "Pipeline" {
						return c.Pipeline(inner, func(p Pipeline) error {
							p.Send(Cmd("SET", "k", "v"))
							cancelOuter()
							return nil
						})
					}
					return c.Tx(inner, func(tx Tx) error {
						tx.Send(Cmd("SET", "k", "v"))
						cancelOuter()
						return nil
					})
				})
			})
			wantWire := tcmd(tstr("WATCH"), tstr("k")) + tcmd(tstr("UNWATCH")) + tcmd(tstr("WATCH"), tstr("k"))
			if err != context.Canceled || wire.written.String() != wantWire {
				t.Fatalf("nested Watch retry outer cancel %s: err=%v wrote=%q", mode, err, wire.written.String())
			}
		}
	})

	t.Run("MULTI denied, DISCARD ends watch, canceled before UNWATCH", func(t *testing.T) {
		cli, wire := scriptedClient(t, "+OK\r\n-NOPERM MULTI\r\n")
		err := cli.Watch(ctx, []string{"k"}, func(conn *Conn) error {
			return conn.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("SELECT", 1)); return nil })
		})
		if want := tcmd(tstr("WATCH"), tstr("k")) + tcmd(tstr("MULTI")); err != RedisError("NOPERM MULTI") || wire.written.String() != want || !wire.closed || cli.Stats().Open != 0 {
			t.Fatalf("MULTI denied: err=%v writes=%q pool=%+v", err, wire.written.String(), cli.Stats())
		}

		conn, wire2 := scriptedWire(t, "+OK\r\n+OK\r\n+QUEUED\r\n+OK\r\n+PONG\r\n", WithWriteBuffer(64))
		if err := conn.Watch(ctx, []string{"k"}, func(conn *Conn) error {
			return conn.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("SET", "k", strings.Repeat("x", 100))); return tx.Discard() })
		}); err != nil || conn.Err() != nil || !strings.HasSuffix(wire2.written.String(), tcmd(tstr("DISCARD"))) {
			t.Fatalf("DISCARD ends watch: err=%v conn=%v sent=%q", err, conn.Err(), wire2.written.String())
		}
		mustPing(t, conn)

		cctx, cancel := context.WithCancel(ctx)
		conn3, wire3 := scriptedWire(t, "+OK\r\n+OK\r\n")
		if err := conn3.Watch(cctx, []string{"a"}, func(*Conn) error { cancel(); return nil }); conn3.Err() == nil || strings.Contains(wire3.written.String(), "UNWATCH") {
			t.Errorf("Conn.Watch canceled: err=%v conn=%v sent=%q", err, conn3.Err(), wire3.written.String())
		}

		cli2, wire4 := scriptedClient(t, "+OK\r\n")
		cctx2, cancel2 := context.WithCancel(ctx)
		defer cancel2()
		failed := errors.New("callback failed")
		if err := cli2.Watch(cctx2, []string{"watched"}, func(*Conn) error { cancel2(); return failed }); err != failed ||
			strings.Contains(wire4.written.String(), "UNWATCH") || cli2.Stats().Open != 0 {
			t.Fatalf("Client.Watch canceled: err=%v sent=%q pool=%+v", err, wire4.written.String(), cli2.Stats())
		}
	})
}

// chanConn is a net.Conn whose reads come from in, for synctest: a read
// waits on a channel. A read deadline that has passed ends a read.
type chanConn struct {
	FakeConn
	in        chan []byte
	interrupt chan struct{}
	done      chan struct{}
	pending   []byte
	mu        sync.Mutex
	out       bytes.Buffer
	closed    bool
}

func newChanConn() *chanConn {
	return &chanConn{in: make(chan []byte), interrupt: make(chan struct{}, 1), done: make(chan struct{})}
}

func (c *chanConn) Read(b []byte) (int, error) {
	if len(c.pending) == 0 {
		select {
		case c.pending = <-c.in:
		case <-c.interrupt:
			return 0, os.ErrDeadlineExceeded
		case <-c.done:
			return 0, net.ErrClosed
		}
	}
	n := copy(b, c.pending)
	c.pending = c.pending[n:]
	return n, nil
}

func (c *chanConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, net.ErrClosed
	}
	return c.out.Write(b)
}

func (c *chanConn) written() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.String()
}

func (c *chanConn) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *chanConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		close(c.done)
	}
	return nil
}

func (c *chanConn) SetReadDeadline(t time.Time) error {
	if !t.IsZero() && !t.After(time.Now()) {
		select {
		case c.interrupt <- struct{}{}:
		default:
		}
	}
	return nil
}

func (c *chanConn) SetDeadline(t time.Time) error { return c.SetReadDeadline(t) }
