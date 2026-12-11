package redisgo

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestBadExecArityEndsMulti(t *testing.T) {
	const abort = "-EXECABORT Transaction discarded because of: wrong number of arguments for 'exec' command\r\n"
	ctx := t.Context()
	for _, readAbort := range []bool{true, false} {
		next := "+OK\r\n*0\r\n"
		if !readAbort {
			next = "+OK\r\n+OK\r\n+QUEUED\r\n*1\r\n:1\r\n"
		}
		wire := &scriptedConn{chunkConn: chunkConn{data: []byte("+OK\r\n" + abort + next)}}
		cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) { return NewConn(wire) }))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cli.Close() })
		err = cli.WithConn(ctx, func(conn *Conn) error {
			if err := conn.Exec(ctx, "MULTI"); err != nil {
				return err
			}
			pipe, err := conn.Pipeline(ctx)
			if err != nil {
				return err
			}
			pipe.Send("EXEC", "extra")
			if readAbort {
				if err := pipe.Skip(1); err != RedisError(strings.TrimSuffix(abort[1:], "\r\n")) {
					t.Fatalf("malformed EXEC: %v", err)
				}
				return conn.Tx(ctx, func(*Tx) error { return nil })
			}
			pipe.Send("WATCH", "k")
			pipe.Send("MULTI")
			pipe.Send("INCR", "k")
			pipe.Send("EXEC")
			return nil
		})
		if readAbort {
			if err != nil || cli.Stats().Idle != 1 {
				t.Errorf("after EXECABORT: %v, pool=%+v", err, cli.Stats())
			}
		} else if err != errTxUnread || wire.written.String() != tcmd(tstr("MULTI")) || cli.Stats().Open != 0 {
			t.Errorf("unread watched transaction: %v, sent=%q pool=%+v", err, wire.written.String(), cli.Stats())
		}
	}
}

func TestCallbackClosesOpenMulti(t *testing.T) {
	ctx := t.Context()
	for _, name := range []string{"WithConn", "Watch"} {
		t.Run(name, func(t *testing.T) {
			replies := "+OK\r\n+QUEUED\r\n"
			if name == "Watch" {
				replies = "+OK\r\n" + replies
			}
			cli := benchClient(replies)
			defer cli.Close()
			borrow := func(conn *Conn) error {
				if err := conn.Exec(ctx, "MULTI"); err != nil {
					return err
				}
				if err := conn.Exec(ctx, "INCR", "k"); err != nil {
					return err
				}
				return conn.Close()
			}
			var err error
			if name == "Watch" {
				err = cli.Watch(ctx, []string{"k"}, borrow)
			} else {
				err = cli.WithConn(ctx, borrow)
			}
			if err != errTxOpen || cli.Stats().Open != 0 {
				t.Fatalf("err=%v pool=%+v", err, cli.Stats())
			}
		})
	}
}

func TestTxDoesNotExposeFailedDiscard(t *testing.T) {
	const denied = RedisError("NOPERM DISCARD denied")
	wire := &scriptedConn{chunkConn: chunkConn{data: []byte("+OK\r\n+QUEUED\r\n-" + string(denied) + "\r\n+QUEUED\r\n")}}
	conn, err := NewConn(wire, WithWriteBuffer(16))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	err = conn.Tx(t.Context(), func(tx *Tx) error {
		tx.Send("SET", "k", "v")
		return tx.Discard()
	})
	if err != denied {
		t.Fatalf("Discard: %v", err)
	}
	if err := conn.Exec(t.Context(), "INCR", "k"); !errors.Is(err, ErrClosed) || strings.Contains(wire.written.String(), "INCR") {
		t.Fatalf("command after refused DISCARD: err=%v sent=%q", err, wire.written.String())
	}
}

func TestTxRefusedExecReplyDoesNotCommit(t *testing.T) {
	wire := &scriptedConn{chunkConn: chunkConn{data: []byte("+OK\r\n+QUEUED\r\n*1\r\n:1\r\n")}}
	conn, err := NewConn(wire)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	err = conn.Tx(t.Context(), func(tx *Tx) error {
		tx.Send("INCR", "k")
		if err := tx.ExecReply(nil); err != errNilFunc {
			t.Fatalf("ExecReply: %v", err)
		}
		return nil
	})
	if err != errNilFunc || wire.written.Len() != 0 || conn.Pending() != 0 || conn.Err() != nil {
		t.Fatalf("Tx: err=%v sent=%q pending=%d conn.Err()=%v", err, wire.written.String(), conn.Pending(), conn.Err())
	}
}

func TestTxMalformedExecReply(t *testing.T) {
	for _, method := range []string{"Exec", "ExecScan", "ExecReply"} {
		for name, reply := range map[string]string{
			"short": "*1\r\n:1\r\n", "long": "*3\r\n:1\r\n:2\r\n:3\r\n",
			"integer": ":1\r\n", "status": "+OK\r\n", "null bulk": "$-1\r\n",
			"oversized count without body": "*4096\r\n",
		} {
			t.Run(method+"/"+name, func(t *testing.T) {
				wire := &scriptedConn{chunkConn: chunkConn{data: []byte("+OK\r\n+QUEUED\r\n+QUEUED\r\n" + reply)}}
				cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) { return NewConn(wire) }))
				if err != nil {
					t.Fatal(err)
				}
				defer cli.Close()
				ctx := t.Context()
				first := int64(73)
				called := false
				err = cli.Tx(ctx, func(tx *Tx) error {
					tx.Send("INCR", "a")
					tx.Send("INCR", "b")
					switch method {
					case "Exec":
						return tx.Exec()
					case "ExecScan":
						return tx.ExecScan(&first)
					default:
						return tx.ExecReply(func(*Reply) error { called = true; return nil })
					}
				})
				if err != ErrProtocol || called || first != 73 || !wire.closed || cli.Stats().Open != 0 {
					t.Fatalf("err=%v called=%t first=%d closed=%t pool=%+v", err, called, first, wire.closed, cli.Stats())
				}
			})
		}
	}
}

func TestTxRejectsCommandsRedisDoesNotQueue(t *testing.T) {
	for _, cmd := range []string{"watch", "QUIT"} {
		t.Run(cmd, func(t *testing.T) {
			wire := &scriptedConn{chunkConn: chunkConn{data: []byte("+OK\r\n+QUEUED\r\n+OK\r\n:73\r\n")}}
			conn, err := NewConn(wire, WithWriteBuffer(24))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			err = conn.Tx(t.Context(), func(tx *Tx) error {
				tx.Send("INCR", "before")
				if cmd == "watch" {
					tx.Send(cmd, "k")
				} else {
					tx.Send(cmd)
				}
				tx.Send("INCR", "after")
				return nil
			})
			want := tcmd(tstr("MULTI")) + tcmd(tstr("INCR"), tstr("before")) + tcmd(tstr("DISCARD"))
			if err == nil || wire.written.String() != want {
				t.Fatalf("Tx: err=%v sent=%q", err, wire.written.String())
			}
			if n, err := conn.Int(t.Context(), "DBSIZE"); n != 73 || err != nil {
				t.Fatalf("next reply: %d, %v", n, err)
			}
		})
	}
}

func TestRedisPipelineWatchedConflict(t *testing.T) {
	const addr = "127.0.0.1:6379"
	ctx := t.Context()
	writer, err := Dial(ctx, addr)
	if err != nil {
		t.Skip("redis not available:", err)
	}
	defer writer.Close()
	cli, err := Open(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	key := "redisgo:tx:conflict:" + strconv.FormatInt(time.Now().UnixNano(), 10)
	defer writer.Exec(ctx, "DEL", key)
	err = cli.Watch(ctx, []string{key}, func(conn *Conn) error {
		if err := writer.Exec(ctx, "SET", key, "changed", "EX", 60); err != nil {
			return err
		}
		pipe, err := conn.Pipeline(ctx)
		if err != nil {
			return err
		}
		pipe.Send("MULTI")
		pipe.Send("SET", key, "committed")
		pipe.Send("EXEC")
		return pipe.Drain()
	})
	if err != ErrTxAborted {
		t.Fatalf("Watch: %v", err)
	}
	if got, err := cli.String(ctx, "GET", key); got != "changed" || err != nil || cli.Stats().Dials != 1 {
		t.Fatalf("next borrower: got=%q err=%v pool=%+v", got, err, cli.Stats())
	}
}

func TestPendingTxControls(t *testing.T) {
	const (
		ok     = "+OK\r\n"
		exec   = "*0\r\n"
		queued = "+QUEUED\r\n"
		abort  = "-EXECABORT discarded\r\n"
		denied = "-NOPERM denied\r\n"
		bulk   = "$3\r\nabc\r\n"
	)
	for _, tc := range []struct {
		name, cmds, replies string
		read                int
		want                error
		pooled              bool
	}{
		{"second watched EXEC unread", "WATCH MULTI EXEC WATCH MULTI EXEC UNWATCH", ok + ok + exec + ok + ok + exec + ok, 5, errTxUnread, false},
		{"second watched EXEC read", "WATCH MULTI EXEC WATCH MULTI EXEC UNWATCH", ok + ok + exec + ok + ok + exec + ok, 6, nil, true},
		{"second MULTI not watched", "WATCH MULTI EXEC MULTI EXEC", ok + ok + exec + ok + exec, 3, nil, true},
		{"second MULTI left open", "WATCH MULTI EXEC MULTI PING", ok + ok + exec + ok + queued, 3, errTxOpen, false},
		{"new WATCH left open", "WATCH MULTI EXEC WATCH PING", ok + ok + exec + ok + "+PONG\r\n", 3, nil, false},
		{"WATCH after unwatched EXEC", "MULTI EXEC WATCH UNWATCH", ok + exec + ok + ok, 0, nil, true},
		{"UNWATCH before next MULTI", "WATCH UNWATCH MULTI EXEC", ok + ok + ok + exec, 2, nil, true},
		{"unconfirmed UNWATCH before MULTI", "WATCH UNWATCH MULTI EXEC", ok + ok + ok + exec, 1, errTxUnread, false},
		{"failed UNWATCH before MULTI", "WATCH UNWATCH MULTI EXEC", ok + denied + ok + exec, 2, errTxUnread, false},
		{"queued UNWATCH before EXEC", "WATCH MULTI UNWATCH EXEC", ok + ok + queued + "*1\r\n" + ok, 3, errTxUnread, false},
		{"WATCH rejected inside MULTI", "MULTI WATCH EXEC", ok + "-ERR WATCH inside MULTI\r\n" + exec, 2, nil, true},
		{"failed EXEC before UNWATCH", "WATCH MULTI EXEC UNWATCH", ok + ok + denied + queued, 3, errTxUnread, false},
		{"EXECABORT before UNWATCH", "WATCH MULTI EXEC UNWATCH", ok + ok + abort + ok, 3, nil, true},
		{"error after EXEC", "WATCH MULTI EXEC UNWATCH", ok + ok + exec + denied, 3, RedisError("NOPERM denied"), true},
		{"new WATCH after DISCARD", "WATCH MULTI DISCARD WATCH MULTI EXEC", ok + ok + ok + ok + ok + exec, 3, errTxUnread, false},
		{"RESET stays unpooled", "WATCH MULTI RESET UNWATCH", ok + ok + "+RESET\r\n" + ok, 3, nil, false},
		{"bulk between controls", "WATCH GET MULTI EXEC GET UNWATCH", ok + bulk + ok + exec + bulk + ok, 4, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) {
				return newTestConn(tc.replies+":73\r\n", 2), nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			cmds := strings.Fields(tc.cmds)
			err = cli.Pipeline(ctx, func(p *Pipeline) error {
				for _, cmd := range cmds {
					if cmd == "WATCH" || cmd == "GET" {
						p.Send(cmd, "k")
					} else {
						p.Send(cmd)
					}
				}
				for _, cmd := range cmds[:tc.read] {
					var err error
					if cmd == "GET" {
						_, err = p.RecvString()
					} else {
						err = p.RecvReply(func(*Reply) error { return nil })
					}
					if _, handled := err.(RedisError); err != nil && !handled {
						return err
					}
				}
				return nil
			})
			if err != tc.want || (cli.Stats().Idle == 1) != tc.pooled {
				t.Fatalf("got %v, want %v; pool %+v", err, tc.want, cli.Stats())
			}
			if tc.pooled {
				if n, err := cli.Int64(ctx, "DBSIZE"); err != nil || n != 73 || cli.Stats().Dials != 1 {
					t.Fatalf("next borrower: %d, %v; pool %+v", n, err, cli.Stats())
				}
			}
		})
	}
}

func TestPendingTxWindow(t *testing.T) {
	const transaction = "+OK\r\n+OK\r\n*0\r\n"
	ctx := context.Background()
	conn := newTestConn(transaction+transaction+"+OK\r\n", 1)
	defer conn.Close()
	p, err := conn.Pipeline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p.Send("WATCH", "first")
	p.Send("MULTI")
	p.Send("EXEC")
	if err := p.Skip(2); err != nil {
		t.Fatal(err)
	}
	p.Send("WATCH", "second")
	p.Send("MULTI")
	p.Send("EXEC")
	if err := p.Skip(1); err != nil {
		t.Fatal(err)
	}
	p.Send("UNWATCH")
	for _, want := range []bool{true, true, true, false} {
		if got := conn.txUnread(); got != want {
			t.Fatalf("%d replies left: txUnread = %v, want %v", p.Len(), got, want)
		}
		if err := p.Skip(1); err != nil {
			t.Fatal(err)
		}
	}
	if p.Len() != 0 || conn.state != 0 {
		t.Fatalf("%d replies left, state %b", p.Len(), conn.state)
	}
}

func TestCanceledUnreadWatchedTx(t *testing.T) {
	for _, name := range []string{"WithConn outer", "WithConn inner", "Watch outer", "Watch inner", "Pipeline"} {
		t.Run(name, func(t *testing.T) {
			wire := &scriptedConn{chunkConn: chunkConn{data: []byte("+OK\r\n")}}
			cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) { return NewConn(wire) }))
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			outer, cancelOuter := context.WithCancel(t.Context())
			defer cancelOuter()
			inner, cancelInner := context.WithCancel(t.Context())
			defer cancelInner()
			watch := strings.HasPrefix(name, "Watch")
			queue := func(pipe *Pipeline) error {
				if !watch {
					pipe.Send("WATCH", "k")
				}
				pipe.Send("MULTI")
				pipe.Send("INCR", "k")
				pipe.Send("EXEC")
				if strings.HasSuffix(name, "inner") {
					cancelInner()
				} else {
					cancelOuter()
				}
				return nil
			}
			borrow := func(conn *Conn) error {
				pipe, err := conn.Pipeline(inner)
				if err != nil {
					return err
				}
				return queue(pipe)
			}
			wantWire := ""
			switch {
			case watch:
				wantWire = tcmd(tstr("WATCH"), tstr("k"))
				err = cli.Watch(outer, []string{"k"}, borrow)
			case name == "Pipeline":
				err = cli.Pipeline(outer, queue)
			default:
				err = cli.WithConn(outer, borrow)
			}
			if err != context.Canceled || wire.written.String() != wantWire || cli.Stats().Open != 0 {
				t.Fatalf("err=%v sent=%q pool=%+v", err, wire.written.String(), cli.Stats())
			}
		})
	}
}

func TestPendingTxLocalDiscard(t *testing.T) {
	ctx := context.Background()
	conn := newTestConn("+OK\r\n+OK\r\n*0\r\n+OK\r\n", 1)
	defer conn.Close()
	if err := conn.Exec(ctx, "WATCH", "k"); err != nil {
		t.Fatal(err)
	}
	if err := conn.Tx(ctx, func(tx *Tx) error {
		tx.Send("UNWATCH")
		return tx.Discard()
	}); err != nil {
		t.Fatal(err)
	}
	p, err := conn.Pipeline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p.Send("MULTI")
	p.Send("EXEC")
	p.Send("UNWATCH")
	if !conn.txUnread() {
		t.Fatal("discarding the unsent Tx lost the existing WATCH")
	}
	if err := p.Skip(2); err != nil || conn.txUnread() {
		t.Fatalf("EXEC read: %v, txUnread = %v", err, conn.txUnread())
	}
	if err := p.Drain(); err != nil || conn.state != 0 {
		t.Fatalf("UNWATCH read: %v, state %b", err, conn.state)
	}
}

func TestTxCanceledBeforeExec(t *testing.T) {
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
		t.Run(tc.call+"/"+tc.commit, func(t *testing.T) {
			bg := context.Background()
			outer, cancelOuter := context.WithCancel(bg)
			defer cancelOuter()
			inner, cancelInner := context.WithCancel(bg)
			defer cancelInner()
			wire := &scriptedConn{chunkConn: chunkConn{data: []byte("+OK\r\n+OK\r\n")}}
			conn, err := NewConn(wire, WithWriteBuffer(48))
			if err != nil {
				t.Fatal(err)
			}
			cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) { return conn, nil }))
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			defer conn.Close()
			work := func(tx *Tx) error {
				value := "v"
				if tc.flushed {
					value = strings.Repeat("x", 200)
				}
				tx.Send("SET", "k", value)
				if err := tx.Err(); err != nil {
					t.Fatal(err)
				}
				if strings.Contains(wire.written.String(), "MULTI") != tc.flushed {
					t.Fatal("unexpected MULTI write before cancellation")
				}
				if tc.call == "Watch inner" {
					other, stop := context.WithCancel(bg)
					defer stop()
					if err := conn.Flush(other); err != ErrPending {
						t.Fatalf("Flush inside Tx: %v", err)
					}
				}
				if tc.call == "Client" || tc.call == "Watch outer" {
					cancelOuter()
				} else {
					cancelInner()
				}
				switch tc.commit {
				case "auto":
					return nil
				case "Exec":
					err = tx.Exec()
				case "ExecScan":
					var result string
					err = tx.ExecScan(&result)
				case "ExecReply":
					err = tx.ExecReply(func(*Reply) error { t.Fatal("EXEC callback ran"); return nil })
				}
				if err != context.Canceled {
					t.Errorf("explicit commit: %v", err)
				}
				return nil
			}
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
				strings.Contains(sent, "SET") && !tc.flushed || wire.closed != tc.flushed {
				t.Fatalf("err=%v closed=%v sent=%q", err, wire.closed, sent)
			}
			if !tc.flushed && (conn.Pending() != 0 || conn.state != 0 || conn.bw.Buffered() != 0) {
				t.Fatalf("local rollback: pending=%d state=%b buffered=%d", conn.Pending(), conn.state, conn.bw.Buffered())
			}
		})
	}
}

func TestTxValueCopy(t *testing.T) {
	ctx := context.Background()
	conn := newTestConn("+OK\r\n+QUEUED\r\n+QUEUED\r\n*2\r\n:1\r\n:2\r\n+OK\r\n*0\r\n", 1)
	defer conn.Close()
	var saved Tx
	err := conn.Tx(ctx, func(tx *Tx) error {
		saved = *tx
		saved.Send("INCR", "k")
		tx.Send("INCR", "k")
		if saved.Len() != 2 || tx.Len() != 2 {
			t.Fatalf("copied Tx queued %d commands, original %d", saved.Len(), tx.Len())
		}
		var first, second int64
		err := saved.ExecScan(&first, &second)
		if err != nil || first != 1 || second != 2 {
			t.Fatalf("copied Tx commit: %d, %d, %v", first, second, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	err = conn.Tx(ctx, func(*Tx) error {
		saved.Send("SET", "old", "v")
		if saved.Err() != ErrClosed || saved.Exec() != ErrClosed || saved.Discard() != ErrClosed {
			t.Fatal("copy remained usable in another Tx")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

type cancelOnTxWrite struct {
	scriptedConn
	cancel   context.CancelFunc
	cancelAt int
}

func (wire *cancelOnTxWrite) Write(data []byte) (int, error) {
	n, err := wire.scriptedConn.Write(data)
	if wire.written.Len() == wire.cancelAt {
		wire.cancel()
	}
	return n, err
}

func TestTxCancelWhileMakingRoomForExec(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	want := tcmd(tstr("MULTI")) + tcmd(tstr("SET"), tstr("k"), tstr("v"))
	wire := &cancelOnTxWrite{cancel: cancel, cancelAt: len(want)}
	wire.data = []byte("+OK\r\n")
	conn, err := NewConn(wire, WithWriteBuffer(32))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	err = conn.Tx(ctx, func(tx *Tx) error {
		tx.Send("SET", "k", "v")
		if wire.written.Len() != 0 {
			t.Fatal("expected MULTI and SET still buffered")
		}
		return nil
	})
	if err != context.Canceled || !wire.closed || wire.written.String() != want {
		t.Fatalf("err=%v closed=%v sent=%q", err, wire.closed, wire.written.String())
	}
}

func TestTxCancelAtDirectExecWrite(t *testing.T) {
	const bufSize = 8
	value := strings.Repeat("v", 65514)
	queued := tcmd(tstr("MULTI")) + tcmd(tstr("SET"), tstr("k"), tstr(value))
	exec := tcmd(tstr("EXEC"))
	for _, tc := range []struct {
		name        string
		cancelOuter bool
		execSent    bool
		execReply   string
		want        error
	}{
		{"inner canceled before EXEC", false, false, "*1\r\n+OK\r\n", context.Canceled},
		{"outer canceled before EXEC", true, false, "*1\r\n+OK\r\n", context.Canceled},
		{"EXEC confirmed", false, true, "*1\r\n+OK\r\n", nil},
		{"EXEC result unknown", false, true, "", io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outer, cancelOuter := context.WithCancel(t.Context())
			defer cancelOuter()
			inner, cancelInner := context.WithCancel(t.Context())
			defer cancelInner()
			wantWire := queued
			if tc.execSent {
				wantWire += exec
			}
			wire := &cancelOnTxWrite{cancel: cancelInner, cancelAt: len(wantWire)}
			canceled, live := inner, outer
			if tc.cancelOuter {
				wire.cancel = cancelOuter
				canceled, live = outer, inner
			}
			wire.data = []byte("+OK\r\n+QUEUED\r\n" + tc.execReply)
			wire.chunk = len("+OK\r\n")
			cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) {
				return NewConn(wire, WithWriteBuffer(bufSize))
			}))
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			err = cli.WithConn(outer, func(conn *Conn) error {
				return conn.Tx(inner, func(tx *Tx) error {
					tx.Send("SET", "k", value)
					if got := wire.written.String(); got != queued[:len(queued)-bufSize] {
						t.Fatalf("before commit: wrote %d bytes, want all but the final %d", len(got), bufSize)
					}
					return tx.Err()
				})
			})
			if canceled.Err() != context.Canceled || live.Err() != nil {
				t.Fatalf("cancellation: outer=%v, inner=%v", outer.Err(), inner.Err())
			}
			if wire.written.String() != wantWire || !tc.execSent && wire.off != len("+OK\r\n") {
				t.Fatalf("sent %d bytes, want %d; read %d bytes", wire.written.Len(), len(wantWire), wire.off)
			}
			if err != tc.want || wire.closed != (tc.want != nil) || (cli.Stats().Idle == 1) != (tc.want == nil) {
				t.Fatalf("err=%v want=%v closed=%v pool=%+v", err, tc.want, wire.closed, cli.Stats())
			}
		})
	}
}
