package redisgo

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestPipelineRecvAndSkip(t *testing.T) {
	ctx := context.Background()

	t.Run("all types", func(t *testing.T) {
		resp := "+OK\r\n+OK\r\n+OK\r\n" + tstr("raw") + tstr("app") + tstr("str") +
			":11\r\n" + tstr("12") + tstr("1.5") + ":1\r\n" +
			tcmd(tstr("b0"), "$-1\r\n") + tcmd(tstr("s0"), tstr("s1")) + tcmd(tstr("f"), tstr("v")) +
			tcmd(tstr("alice"), ":30\r\n", tstr("raw")) + "+PONG\r\n"
		c := newTestConn(resp, 0)
		check := func(name string, ok bool, err error) {
			t.Helper()
			if err != nil || !ok {
				t.Fatalf("%s: ok=%v err=%v", name, ok, err)
			}
		}
		if err := c.Pipeline(ctx, func(pipe Pipeline) error {
			for range 15 {
				pipe.Send(Cmd("X"))
			}
			check("pending", pipe.Len() == 15 && c.pd == 15, nil)
			check("Skip(2)", true, pipe.Skip(2))
			ok, err := pipe.RecvOK()
			check("RecvOK", ok, err)
			raw, err := pipe.RecvBytes()
			check("RecvBytes", len(raw) == 3, err)
			raw[0] = 'R'
			dst, err := pipe.RecvAppendBytes(make([]byte, 0, 8))
			check("RecvAppendBytes", string(raw) == "Raw" && string(dst) == "app", err)
			s, err := pipe.RecvString()
			check("RecvString", s == "str", err)
			i, err := pipe.RecvInt()
			check("RecvInt", i == 11, err)
			i64, err := pipe.RecvInt64()
			check("RecvInt64", i64 == 12, err)
			f, err := pipe.RecvFloat64()
			check("RecvFloat64", f == 1.5, err)
			b, err := pipe.RecvBool()
			check("RecvBool", b, err)
			bb, err := pipe.RecvBytesSlice()
			check("RecvBytesSlice", len(bb) == 2 && string(bb[0]) == "b0" && bb[1] == nil, err)
			ss, err := pipe.RecvStrings()
			check("RecvStrings", len(ss) == 2 && ss[1] == "s1", err)
			sm, err := pipe.RecvStringMap()
			check("RecvStringMap", sm["f"] == "v", err)
			var scanName, pong string
			var scanAge int
			var scanRaw []byte
			check("RecvScan", pipe.RecvScan(&scanName, &scanAge, &scanRaw) == nil && scanName == "alice" && scanAge == 30 && string(scanRaw) == "raw", nil)
			check("RecvReply", pipe.RecvReply(func(r *Reply) error { pong, err = r.String(); return err }) == nil && pong == "PONG", nil)
			if _, err := pipe.RecvString(); err != ErrNoPending {
				t.Fatalf("RecvString: %v", err)
			}
			if err := pipe.Skip(1); err != ErrNoPending || pipe.Len() != 0 || c.pd != 0 || pipe.Err() != nil {
				t.Fatalf("end state: skip=%v len=%d pd=%d err=%v", err, pipe.Len(), c.pd, pipe.Err())
			}
			return nil
		}); err != nil || c.pd != 0 {
			t.Fatalf("Pipeline: %v pd=%d", err, c.pd)
		}
	})

	t.Run("no reply left", func(t *testing.T) {
		conn := newTestConn("+OK\r\n+OK\r\n", 0)
		defer conn.Close()
		recvs := map[string]func(Pipeline) error{
			"Drain":           Pipeline.Drain,
			"Skip(0)":         func(p Pipeline) error { return p.Skip(0) },
			"Skip(1)":         func(p Pipeline) error { return p.Skip(1) },
			"RecvReply":       func(p Pipeline) error { return p.RecvReply(func(*Reply) error { return nil }) },
			"RecvOK":          func(p Pipeline) error { _, err := p.RecvOK(); return err },
			"RecvString":      func(p Pipeline) error { _, err := p.RecvString(); return err },
			"RecvBytes":       func(p Pipeline) error { _, err := p.RecvBytes(); return err },
			"RecvAppendBytes": func(p Pipeline) error { _, err := p.RecvAppendBytes(nil); return err },
			"RecvInt":         func(p Pipeline) error { _, err := p.RecvInt(); return err },
			"RecvInt64":       func(p Pipeline) error { _, err := p.RecvInt64(); return err },
			"RecvFloat64":     func(p Pipeline) error { _, err := p.RecvFloat64(); return err },
			"RecvBool":        func(p Pipeline) error { _, err := p.RecvBool(); return err },
			"RecvStrings":     func(p Pipeline) error { _, err := p.RecvStrings(); return err },
			"RecvBytesSlice":  func(p Pipeline) error { _, err := p.RecvBytesSlice(); return err },
			"RecvStringMap":   func(p Pipeline) error { _, err := p.RecvStringMap(); return err },
			"RecvScan":        func(p Pipeline) error { var s string; return p.RecvScan(&s) },
		}
		for _, mode := range []string{"nothing sent", "all received", "drained"} {
			if err := conn.Pipeline(ctx, func(p Pipeline) error {
				switch mode {
				case "all received":
					p.Send(Cmd("SET", "k", "v"))
					if err := p.Skip(2); err != ErrNoPending {
						t.Errorf("Skip(2): %v", err)
					}
					if ok, err := p.RecvOK(); !ok || err != nil {
						t.Fatalf("RecvOK: %v, %v", ok, err)
					}
				case "drained":
					p.Send(Cmd("SET", "k", "v"))
					if err := p.Drain(); err != nil {
						t.Fatalf("Drain: %v", err)
					}
				}
				for name, recv := range recvs {
					want := error(ErrNoPending)
					if name == "Drain" || name == "Skip(0)" {
						want = nil
					}
					if err := recv(p); err != want {
						t.Errorf("%s/%s: %v", mode, name, err)
					}
				}
				return nil
			}); err != nil {
				t.Fatalf("%s: %v", mode, err)
			}
		}
	})

	t.Run("RecvReply errors and panic recovery", func(t *testing.T) {
		conn := newTestConn("+PONG\r\n", 0)
		defer func() {
			if p := recover(); p != nil {
				t.Fatalf("RecvReply(nil) panics: %v", p)
			}
		}()
		if err := conn.Pipeline(ctx, func(p Pipeline) error { p.Send(Cmd("PING")); return p.RecvReply(nil) }); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("RecvReply(nil): %v", err)
		}

		conn = newTestConn("*2\r\n:1\r\n-ERR inner\r\n*2\r\n:1\r\n-ERR inner\r\n-ERR whole\r\n", 0)
		if err := conn.Pipeline(ctx, func(p Pipeline) error {
			for range 3 {
				p.Send(Cmd("EVAL", "s", 0))
			}
			for _, want := range []error{nil, errors.New("of fn")} {
				var inner error
				err := p.RecvReply(func(r *Reply) error {
					if aa, err := r.Array(); err == nil && len(aa) == 2 {
						inner = aa[1].Err()
					}
					return want
				})
				if err != want || inner != RedisError("ERR inner") {
					t.Errorf("element error: got %v (inner %v), want %v", err, inner, want)
				}
			}
			called := false
			if err := p.RecvReply(func(*Reply) error { called = true; return nil }); err != RedisError("ERR whole") || called {
				t.Errorf("whole error: got %v, called %v", err, called)
			}
			return nil
		}); err != nil {
			t.Errorf("Pipeline: %v", err)
		}

		c2 := newTestConn(tstr("first")+tstr("second"), 0)
		dctx, dcancel := context.WithTimeout(ctx, time.Hour)
		defer dcancel()
		err := c2.Pipeline(dctx, func(pipe2 Pipeline) error {
			pipe2.Send(Cmd("GET", "k1"))
			pipe2.Send(Cmd("GET", "k2"))
			var recovered any
			func() {
				defer func() { recovered = recover() }()
				_ = pipe2.RecvReply(func(*Reply) error { panic("boom-pipe") })
			}()
			if s, err := pipe2.RecvString(); recovered != "boom-pipe" || err != nil || s != "second" {
				t.Fatalf("after recovery: panic=%v s=%q err=%v", recovered, s, err)
			}
			return nil
		})
		if err != nil || c2.br.hasLimit || c2.ctx != nil {
			t.Fatalf("Pipeline: %v; limit %v, ctx %v", err, c2.br.hasLimit, c2.ctx)
		}
	})
}

func TestPipelineHoldsConn(t *testing.T) {
	ctx := context.Background()
	sc := NewScript("return 1")
	calls := map[string]func(*Conn) error{
		"ScanPage":   func(c *Conn) error { _, _, err := c.ScanPage(ctx, Cmd("SCAN", 0)); return err },
		"LoadScript": func(c *Conn) error { return c.LoadScript(ctx, sc) },
		"ScanKeys":   func(c *Conn) error { return firstErr(c.ScanKeys(ctx)) },
		"Pipeline": func(c *Conn) error {
			return c.Pipeline(ctx, func(Pipeline) error { t.Error("nested Pipeline"); return nil })
		},
		"Tx": func(c *Conn) error { return c.Tx(ctx, func(Tx) error { t.Error("nested Tx"); return nil }) },
		"Watch": func(c *Conn) error {
			return c.Watch(ctx, []string{"k"}, func(*Conn) error { t.Error("nested Watch"); return nil })
		},
	}
	for name, run := range commanderCalls(ctx, func() Command { return Cmd("PING") }, nil) {
		calls[name] = func(c *Conn) error { return run(c) }
	}
	for name, call := range calls {
		for _, sent := range []int{0, 1} {
			c, wire := scriptedWire(t, strings.Repeat(":1\r\n", sent)+"+PONG\r\n")
			if err := c.Pipeline(ctx, func(p Pipeline) error {
				for range sent {
					p.Send(Cmd("INCR", "n"))
				}
				if err := call(c); err != ErrPending || c.pd != sent || wire.written.Len() != 0 {
					t.Errorf("%s, %d sent: err=%v pd=%d wrote=%q", name, sent, err, c.pd, wire.written.String())
				}
				return nil
			}); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if mustPing(t, c); false {
			}
		}
	}

	c := newTestConn("+PONG\r\n", 0)
	defer c.Close()
	if e1, e2, e3 := c.WithReply(ctx, Cmd("PING"), func(*Reply) error { return c.Pipeline(ctx, func(Pipeline) error { return nil }) }), c.Pipeline(ctx, nil), (*Conn)(nil).Pipeline(ctx, func(Pipeline) error { return nil }); e1 != ErrPending || e2 != errNilFunc || e3 != ErrClosed {
		t.Fatalf("guard checks: %v / %v / %v", e1, e2, e3)
	}

	for _, watch := range []bool{false, true} {
		replies, useName := tstr("owned")+tstr("next"), "WithConn"
		if watch {
			replies, useName = "+OK\r\n"+tstr("owned")+"+OK\r\n"+tstr("next"), "Watch"
		}
		cli, wire := scriptedClient(t, replies)
		run := func(fn func(*Conn) error) error {
			if watch {
				return cli.Watch(ctx, []string{"key"}, fn)
			}
			return cli.WithConn(ctx, fn)
		}
		if err := run(func(conn *Conn) error {
			return conn.Pipeline(ctx, func(pipe Pipeline) error {
				written := wire.written.Len()
				pipe.Send(Cmd("ECHO", "owned"))
				if e1, e2, e3 := conn.Exec(ctx, Cmd("ECHO", "foreign")), conn.Tx(ctx, func(Tx) error { t.Fatal("Tx"); return nil }), conn.Pipeline(ctx, func(Pipeline) error { t.Fatal("Pipe"); return nil }); e1 != ErrPending || e2 != ErrPending || e3 != ErrPending || conn.pd != 1 || wire.written.Len() != written {
					t.Fatalf("nested %s: %v %v %v pd=%d", useName, e1, e2, e3, conn.pd)
				}
				return nil
			})
		}); err != nil {
			t.Fatalf("%s: %v", useName, err)
		}
		if v, err := cli.String(ctx, Cmd("ECHO", "next")); err != nil || v != "next" || cli.Stats().Dials != 1 || strings.Contains(wire.written.String(), "foreign") {
			t.Fatalf("%s next: %q %v %+v %q", useName, v, err, cli.Stats(), wire.written.String())
		}
	}
}

func TestPipelineCopiesAndZero(t *testing.T) {
	ctx := context.Background()
	var zeroPipe Pipeline
	var x int
	zeroPipe.Send(Cmd("PING"))
	if zeroPipe.Err() != ErrClosed || zeroPipe.Len() != 0 || zeroPipe.Drain() != ErrClosed ||
		zeroPipe.Skip(1) != ErrClosed || zeroPipe.Skip(-1) != errSkipCount || zeroPipe.RecvScan(&x) != ErrClosed {
		t.Fatal("zero Pipeline did not return expected error")
	}

	cli, wire := scriptedClient(t, ":1\r\n:2\r\n:3\r\n$1\r\nx\r\n$1\r\ny\r\n")
	var kept Pipeline
	err := cli.Pipeline(ctx, func(pipe Pipeline) error {
		kept = pipe
		alias := pipe
		alias.Send(Cmd("INCR", "k"))
		pipe.Send(Cmd("INCR", "k"))
		if pipe.Len() != 2 || alias.Len() != 2 {
			t.Fatalf("len=%d/%d", pipe.Len(), alias.Len())
		}
		if v, err := alias.RecvInt(); err != nil || v != 1 || pipe.Len() != 1 {
			t.Fatalf("RecvInt: %d %v len=%d", v, err, pipe.Len())
		}
		if err := pipe.Skip(1); err != nil || alias.Len() != 0 {
			t.Fatalf("Skip: %v len=%d", err, alias.Len())
		}
		alias.Send(Cmd("INCR", "k"))
		return nil
	})
	want := strings.Repeat(tcmd(tstr("INCR"), tstr("k")), 3)
	if err != nil || wire.written.String() != want || cli.Stats().Idle != 1 {
		t.Fatalf("err=%v written=%q pool=%+v", err, wire.written.String(), cli.Stats())
	}
	for _, failOnCopy := range []bool{true, false} {
		err = cli.Pipeline(ctx, func(pipe Pipeline) error {
			first, second := pipe, pipe
			if failOnCopy {
				first, second = second, first
			}
			first.Send((*Script)(nil).CmdSHA(nil))
			second.Send(Cmd("INCR", "k"))
			if second.Err() != errNilScript || first.Err() != errNilScript || second.Len() != 0 || second.Skip(-1) != errSkipCount {
				t.Fatalf("invalid Send: %v/%v len=%d skip=%v", first.Err(), second.Err(), second.Len(), second.Skip(-1))
			}
			return nil
		})
		if err != errNilScript || wire.written.String() != want || cli.Stats().Dials != 1 {
			t.Fatalf("failOnCopy=%v: err=%v written=%q pool=%+v", failOnCopy, err, wire.written.String(), cli.Stats())
		}
	}

	kept.Send(Cmd("GET", "kept"))
	if kept.Err() != ErrClosed || kept.Drain() != ErrClosed || kept.Skip(-1) != errSkipCount {
		t.Fatalf("kept outside: %v/%v/%v", kept.Err(), kept.Drain(), kept.Skip(-1))
	}
	err = cli.Pipeline(ctx, func(p Pipeline) error {
		kept.Send(Cmd("GET", "kept"))
		if _, rerr := kept.RecvString(); kept.Err() != ErrClosed || rerr != ErrClosed {
			t.Errorf("kept in later Pipeline: err=%v recv=%v", kept.Err(), rerr)
		}
		p.Send(Cmd("GET", "x"))
		p.Send(Cmd("GET", "y"))
		return nil
	})
	if err != nil || kept.Drain() != ErrClosed || strings.Contains(wire.written.String(), "kept") {
		t.Fatalf("later Pipeline: err=%v written=%q", err, wire.written.String())
	}
}

func TestPipelineLenAndConnErrors(t *testing.T) {
	for name, read := range map[string]func(Pipeline) error{
		"RecvString":      func(p Pipeline) error { _, err := p.RecvString(); return err },
		"RecvBytes":       func(p Pipeline) error { _, err := p.RecvBytes(); return err },
		"RecvAppendBytes": func(p Pipeline) error { _, err := p.RecvAppendBytes(nil); return err },
		"RecvReply":       func(p Pipeline) error { return p.RecvReply(func(*Reply) error { return nil }) },
		"Skip":            func(p Pipeline) error { return p.Skip(p.Len()) },
		"Drain":           Pipeline.Drain,
	} {
		conn := newTestConn("-ERR handled\r\n$3\r\nab", 1)
		err := conn.Pipeline(t.Context(), func(pipe Pipeline) error {
			alias := pipe
			for range 3 {
				alias.Send(Cmd("GET", "k"))
			}
			if name != "Skip" && name != "Drain" {
				if err := read(alias); err != RedisError("ERR handled") || pipe.Len() != 2 {
					t.Fatalf("%s complete: err=%v len=%d", name, err, pipe.Len())
				}
			}
			if err := read(alias); err != io.EOF || pipe.Err() != io.EOF || pipe.Len() != 2 || alias.Len() != 2 {
				t.Fatalf("%s incomplete: err=%v pipe.Err=%v len=%d/%d", name, err, pipe.Err(), pipe.Len(), alias.Len())
			}
			if err := read(pipe); !errors.Is(err, ErrClosed) || alias.Len() != 2 {
				t.Fatalf("%s closed: err=%v len=%d", name, err, alias.Len())
			}
			return nil
		})
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("%s Pipeline: %v", name, err)
		}
		conn.Close()
	}

	// Skip(0) inside RecvReply returns ErrPending; calls on an already-closed Conn return ErrClosed.
	c := newTestConn("+PONG\r\n", 0)
	defer c.Close()
	if err := c.Pipeline(t.Context(), func(p Pipeline) error {
		p.Send(Cmd("PING"))
		return p.RecvReply(func(*Reply) error { return p.Skip(0) })
	}); err != ErrPending {
		t.Fatalf("Skip(0) inside RecvReply: got %v, want ErrPending", err)
	}
	for _, cancelCtx := range []bool{false, true} {
		cc := newTestConn("+PONG\r\n", 0)
		pctx, pcancel := context.WithCancel(t.Context())
		err := cc.Pipeline(pctx, func(p Pipeline) error {
			cc.Close()
			if cancelCtx {
				pcancel()
			}
			if _, rerr := p.RecvString(); !errors.Is(rerr, ErrClosed) {
				t.Errorf("cancel=%v RecvString on closed Conn: %v", cancelCtx, rerr)
			}
			if serr := p.Skip(1); !errors.Is(serr, ErrClosed) {
				t.Errorf("cancel=%v Skip(1) on closed Conn: %v", cancelCtx, serr)
			}
			p.Send(Cmd("PING"))
			if perr := p.Err(); !errors.Is(perr, ErrClosed) {
				t.Errorf("cancel=%v Send on closed Conn: %v", cancelCtx, perr)
			}
			return nil
		})
		pcancel()
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("cancel=%v Pipeline on closed Conn: %v", cancelCtx, err)
		}
	}
}

func TestPipelineEndRules(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("boom")

	t.Run("entries", func(t *testing.T) {
		type use func(Pipeline) error
		failedSend := func(seen bool) use {
			return func(p Pipeline) error {
				p.Send(Cmd("INCR", "a"))
				p.Send(Cmd("EXPIRE", "a", time.Second))
				p.Send(Cmd("INCR", "b"))
				if seen && !errors.Is(p.Err(), ErrInvalidArgument) {
					t.Errorf("Err: %v", p.Err())
				}
				return nil
			}
		}
		entries := map[string]func(*Client, *Conn, use) error{
			"Client.Pipeline": func(cli *Client, _ *Conn, fn use) error { return cli.Pipeline(ctx, fn) },
			"Conn.Pipeline":   func(_ *Client, conn *Conn, fn use) error { return conn.Pipeline(ctx, fn) },
			"WithConn": func(cli *Client, _ *Conn, fn use) error {
				return cli.WithConn(ctx, func(c *Conn) error { return c.Pipeline(ctx, fn) })
			},
			"Client.Watch": func(cli *Client, _ *Conn, fn use) error {
				return cli.Watch(ctx, []string{"w"}, func(c *Conn) error { return c.Pipeline(ctx, fn) })
			},
			"Conn.Watch": func(_ *Client, conn *Conn, fn use) error {
				return conn.Watch(ctx, []string{"w"}, func(c *Conn) error { return c.Pipeline(ctx, fn) })
			},
		}
		for _, tc := range []struct {
			name, replies string
			fn            use
			want          error
			pooled        bool
		}{
			{"unread replies", ":1\r\n-ERR b\r\n-ERR c\r\n", func(p Pipeline) error {
				p.Send(Cmd("INCR", "a"))
				p.Send(Cmd("INCR", "b"))
				p.Send(Cmd("INCR", "c"))
				return nil
			}, RedisError("ERR b"), true},
			{"failed Send, unseen", ":1\r\n", failedSend(false), ErrInvalidArgument, true},
			{"failed Send, seen", ":1\r\n", failedSend(true), ErrInvalidArgument, true},
			{"error", "", func(p Pipeline) error { p.Send(Cmd("INCR", "a")); return boom }, boom, true},
			{"error after read", ":1\r\n:2\r\n", func(p Pipeline) error {
				p.Send(Cmd("INCR", "a"))
				p.Send(Cmd("INCR", "b"))
				_, _ = p.RecvInt64()
				return boom
			}, boom, true},
			{"error buffered after read", ":1\r\n", func(p Pipeline) error {
				p.Send(Cmd("INCR", "a"))
				_, _ = p.RecvInt64()
				p.Send(Cmd("INCR", "b"))
				return boom
			}, boom, false},
		} {
			for entry, call := range entries {
				replies := tc.replies
				if strings.HasSuffix(entry, "Watch") {
					replies = "+OK\r\n" + replies + "+OK\r\n"
				}
				dial := func() *Conn { return newTestConn(replies+"+PONG\r\n", 0) }
				cli, _ := Open("", WithDialer(func(context.Context) (*Conn, error) { return dial(), nil }))
				var conn *Conn
				if strings.HasPrefix(entry, "Conn.") {
					conn = dial()
				}
				if err := call(cli, conn, tc.fn); !errors.Is(err, tc.want) {
					t.Errorf("%s/%s: got %v, want %v", entry, tc.name, err, tc.want)
				}
				var tgt commander = cli
				okPool := cli.Stats().Idle == 1
				if conn != nil {
					tgt, okPool = conn, conn.Err() == nil
				}
				if okPool != tc.pooled {
					t.Errorf("%s/%s: pooled=%v want=%v (%+v)", entry, tc.name, okPool, tc.pooled, cli.Stats())
				}
				if tc.pooled {
					mustPing(t, tgt)
					if cli.Stats().Dials > 1 {
						t.Errorf("%s/%s redialed: %+v", entry, tc.name, cli.Stats())
					}
				}
				if conn != nil {
					conn.Close()
				}
				cli.Close()
			}
		}
	})

	t.Run("refused send and leftovers", func(t *testing.T) {
		runWith := func(nc net.Conn, fn func(Pipeline) error) (*Client, error) {
			cli, _ := Open("", WithDialer(func(context.Context) (*Conn, error) {
				return NewConn(nc, WithReadTimeout(0), WithWriteTimeout(0), WithWriteBuffer(16))
			}))
			t.Cleanup(func() { cli.Close() })
			return cli, cli.WithConn(ctx, func(c *Conn) error { return c.Pipeline(ctx, fn) })
		}

		conn, wire := scriptedWire(t, "-ERR first\r\n:2\r\n+PONG\r\n")
		err := conn.Pipeline(ctx, func(p Pipeline) error {
			p.Send(Cmd("SET", "k", "v"))
			p.Send(Cmd("INCR", "k"))
			p.Send(Cmd("SET", "k", struct{}{}))
			p.Send(Cmd("DEL", "k"))
			if _, err := p.RecvInt64(); !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("Recv after refused Send: %v", err)
			}
			return nil
		})
		want := tcmd(tstr("SET"), tstr("k"), tstr("v")) + tcmd(tstr("INCR"), tstr("k"))
		if !errors.Is(err, ErrInvalidArgument) || wire.written.String() != want || conn.Err() != nil {
			t.Fatalf("got %v, written %q, %v", err, wire.written.String(), conn.Err())
		}
		if err := conn.Exec(ctx, Cmd("PING")); err != nil {
			t.Fatalf("replies not read: %v", err)
		}

		for how, seen := range map[string]func(Pipeline) error{
			"unseen": nil,
			"Err":    Pipeline.Err,
			"Drain":  Pipeline.Drain,
			"Skip":   func(p Pipeline) error { return p.Skip(0) },
			"Recv":   func(p Pipeline) error { _, err := p.RecvString(); return err },
		} {
			cli, err := runWith(&FakeConn{reply: []byte("+OK\r\n")}, func(p Pipeline) error {
				p.Send(Cmd("SET", "b", time.Second))
				p.Send(Cmd("SET", "c", "3"))
				if seen != nil && !errors.Is(seen(p), ErrInvalidArgument) {
					t.Errorf("%s failed check", how)
				}
				return nil
			})
			if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "args[1] (time.Duration)") || cli.Stats().Idle != 1 {
				t.Errorf("%s: err=%v pool=%+v", how, err, cli.Stats())
			}
			if how == "unseen" {
				if err := cli.Pipeline(ctx, func(p Pipeline) error { p.Send(Cmd("SET", "a", "1")); return nil }); err != nil || cli.Stats().Idle != 1 {
					t.Errorf("next Pipeline: %v %+v", err, cli.Stats())
				}
			}
		}

		for _, tc := range []struct {
			name string
			nc   func() net.Conn
			fn   func(Pipeline) error
			want string
		}{
			{"Send err beats error reply", func() net.Conn { return &scriptedConn{data: []byte("-ERR boom\r\n")} }, func(p Pipeline) error { p.Send(Cmd("SET", "a", "1")); p.Send(Cmd("SET", "b", time.Second)); return nil }, ErrInvalidArgument.Error()},
			{"short reply EOF", func() net.Conn { return &scriptedConn{data: []byte("+OK\r\n")} }, func(p Pipeline) error { p.Send(Cmd("SET", "a", "1")); p.Send(Cmd("SET", "a", "1")); return nil }, io.EOF.Error()},
			{"nested error", func() net.Conn { return &scriptedConn{data: []byte("*2\r\n:1\r\n*1\r\n*2\r\n+OK\r\n-ERR deep\r\n")} }, func(p Pipeline) error { p.Send(Cmd("EVAL", "return 1", 0)); return nil }, "ERR deep"},
			{"write error unseen", func() net.Conn { return &scriptedConn{writeErr: errors.New("write failed")} }, func(p Pipeline) error { p.Send(Cmd("SET", "k", strings.Repeat("v", 64))); return nil }, "write failed"},
			{"write error seen", func() net.Conn { return &scriptedConn{writeErr: errors.New("write failed")} }, func(p Pipeline) error {
				p.Send(Cmd("SET", "k", strings.Repeat("v", 64)))
				if p.Err() == nil {
					t.Error("expect write to fail")
				}
				return nil
			}, "write failed"},
		} {
			if _, err := runWith(tc.nc(), tc.fn); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s: got %v, want %q", tc.name, err, tc.want)
			}
		}
	})

	t.Run("unsend and autodrain limits", func(t *testing.T) {
		cw := &scriptedConn{data: []byte("+PONG\r\n"), loop: true}
		cli := openDialClient(t, func(context.Context) (*Conn, error) { return NewConn(cw, WithReadTimeout(0), WithWriteTimeout(0)) }, WithMaxIdle(1), WithMaxActive(1))
		var inner *Conn
		err := cli.WithConn(ctx, func(c *Conn) error {
			inner = c
			return c.Pipeline(ctx, func(p Pipeline) error {
				p.Send(Cmd("SELECT", 1))
				if c.state == 0 {
					t.Errorf("state=%b", c.state)
				}
				return boom
			})
		})
		if err != boom || cw.written.Len() != 0 || inner.pd != 0 || inner.state != 0 || inner.blocking || cli.Stats().Idle != 1 {
			t.Fatalf("unsend: err=%v wrote=%q pd=%d state=%b blocking=%v pool=%+v", err, cw.written.String(), inner.pd, inner.state, inner.blocking, cli.Stats())
		}
		if s, err := cli.String(ctx, Cmd("PING")); err != nil || s != "PONG" || cw.written.String() != tcmd(tstr("PING")) {
			t.Fatalf("next call: %q %v %q", s, err, cw.written.String())
		}

		// Early ErrNil after flush auto-drains <= maxAutoDrain and keeps stream aligned.
		cli2, _ := scriptedClient(t, "$-1\r\n:2\r\n:3\r\n-ERR first\r\n+OK\r\n")
		if err := cli2.Pipeline(ctx, func(p Pipeline) error {
			p.Send(Cmd("GET", "missing"))
			p.Send(Cmd("INCR", "x"))
			p.Send(Cmd("INCR", "y"))
			_, err := p.RecvString()
			return err
		}); err != ErrNil || cli2.Stats().Idle != 1 {
			t.Fatalf("ErrNil auto-drain: %v, %+v", err, cli2.Stats())
		}
		if err := cli2.Pipeline(ctx, func(p Pipeline) error {
			p.Send(Cmd("BAD2"))
			p.Send(Cmd("PING"))
			_, err1 := p.RecvString()
			s, err2 := p.RecvString()
			if err1 == nil || err1.Error() != "ERR first" || err2 != nil || s != "OK" {
				t.Fatalf("after ErrNil: %v; %q %v", err1, s, err2)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		overCli, overWire := scriptedClient(t, "$-1\r\n"+strings.Repeat(":1\r\n", maxAutoDrain+10))
		if err := overCli.Pipeline(ctx, func(p Pipeline) error {
			for range maxAutoDrain + 11 {
				p.Send(Cmd("GET", "k"))
			}
			_, err := p.RecvString()
			return err
		}); err != ErrNil || !overWire.closed || overCli.Stats().Open != 0 {
			t.Fatalf("Client maxAutoDrain: err=%v closed=%v pool=%+v", err, overWire.closed, overCli.Stats())
		}
		for name, tc := range map[string]struct {
			replies string
			fn      func(Pipeline) error
		}{
			"exceeds maxAutoDrain": {strings.Repeat(":1\r\n", maxAutoDrain+2), func(p Pipeline) error {
				for range maxAutoDrain + 2 {
					p.Send(Cmd("INCR", "k"))
				}
				_, _ = p.RecvInt64()
				return boom
			}},
		} {
			c := newTestConn(tc.replies, 0)
			if err := c.Pipeline(ctx, tc.fn); err != boom || c.Err() != errPipelineOpen {
				t.Errorf("%s: got %v, conn %v", name, err, c.Err())
			}
			if err := c.Exec(ctx, Cmd("PING")); !errors.Is(err, ErrClosed) {
				t.Errorf("%s next: %v", name, err)
			}
		}
		for _, during := range []bool{false, true} {
			cctx, cancel := context.WithCancel(ctx)
			defer cancel()
			const reply = "+OK\r\n"
			wire, wantOff := &scriptedConn{data: []byte(reply + reply), chunk: len(reply)}, 0
			ccli, _ := Open("", WithDialer(func(context.Context) (*Conn, error) {
				nc := net.Conn(wire)
				if during {
					nc = &hookConn{Conn: wire, afterRead: cancel}
					wantOff = len(reply)
				}
				return NewConn(nc, WithReadTimeout(0), WithWriteTimeout(0))
			}))
			defer ccli.Close()
			err := ccli.Pipeline(cctx, func(p Pipeline) error {
				p.Send(Cmd("PING"))
				p.Send(Cmd("PING"))
				if err := p.c.flushOut(); err != nil {
					return err
				}
				if !during {
					cancel()
				}
				return boom
			})
			if err != boom || wire.off != wantOff || ccli.Stats().Open != 0 {
				t.Fatalf("during=%v: err=%v read=%d pool=%+v", during, err, wire.off, ccli.Stats())
			}
		}
		for _, sendOne := range []bool{false, true} {
			c := newTestConn("+PONG\r\n", 0)
			if err := c.Pipeline(ctx, func(p Pipeline) error {
				if sendOne {
					p.Send(Cmd("PING"))
					_, _ = p.RecvString()
				}
				return c.Close()
			}); err != ErrClosed {
				t.Errorf("close in callback (%v): %v", sendOne, err)
			}
		}
		ccli, cw2 := scriptedClient(t, "+OK\r\n")
		if err := ccli.WithConn(ctx, func(c *Conn) error {
			return c.Pipeline(ctx, func(p Pipeline) error { p.Send(Cmd("SET", "k", "v")); return c.Close() })
		}); !errors.Is(err, ErrClosed) || cw2.written.Len() != 0 {
			t.Fatalf("WithConn close: err=%v wrote=%q", err, cw2.written.String())
		}
	})

	t.Run("panic closes conn", func(t *testing.T) {
		cw := &scriptedConn{data: []byte("+PONG\r\n"), loop: true}
		c, _ := NewConn(cw, WithReadTimeout(0), WithWriteTimeout(0))
		if p := catchPanic(func() { _ = c.Pipeline(ctx, func(p Pipeline) error { p.Send(Cmd("INCR", "k")); panic("boom") }) }); p != "boom" ||
			c.Err() != ErrClosed || cw.written.Len() != 0 || c.hold != 0 {
			t.Fatalf("Conn.Pipeline panic: p=%v err=%v wrote=%q hold=%b", p, c.Err(), cw.written.String(), c.hold)
		}
		cli, _ := Open("", WithDialer(func(context.Context) (*Conn, error) {
			client, _ := net.Pipe()
			return NewConn(client)
		}), WithMaxActive(1), WithMaxIdle(1))
		defer cli.Close()
		if p := catchPanic(func() { _ = cli.Pipeline(ctx, func(p Pipeline) error { p.Send(Cmd("SET", "k", "v")); panic("boom") }) }); p != "boom" || cli.Stats().Open != 0 || cli.Stats().Idle != 0 {
			t.Fatalf("Client.Pipeline panic: p=%v pool=%+v", p, cli.Stats())
		}
	})
}

func TestPipelineCancellationAndTimeouts(t *testing.T) {
	ctx := context.Background()

	ended, cancelEnded := context.WithCancel(ctx)
	cancelEnded()
	c := newTestConn("+PONG\r\n", 0)
	if err := c.Pipeline(ended, func(Pipeline) error { t.Error("callback ran"); return nil }); err != context.Canceled || c.Err() != nil {
		t.Fatalf("ended ctx: %v, conn %v", err, c.Err())
	}

	runNested := func(cli *Client, kind string, outer, inner context.Context, fn func(Pipeline) error) error {
		switch kind {
		case "Watch":
			return cli.Watch(outer, []string{"k"}, func(c *Conn) error { return c.Pipeline(inner, fn) })
		case "WithConn":
			return cli.WithConn(outer, func(c *Conn) error { return c.Pipeline(inner, fn) })
		default:
			return cli.Pipeline(outer, fn)
		}
	}

	cancelPair := func(replies string, kind string, innerCancel bool, fn func(Pipeline, context.CancelFunc) error) (*Client, *scriptedConn, error) {
		cli, wire := scriptedClient(t, replies)
		outer, cancelOuter := context.WithCancel(ctx)
		inner, cancelInner := context.WithCancel(ctx)
		defer cancelOuter()
		defer cancelInner()
		cancel := cancelOuter
		if innerCancel {
			cancel = cancelInner
		}
		return cli, wire, runNested(cli, kind, outer, inner, func(p Pipeline) error { return fn(p, cancel) })
	}

	ops := map[string]func(Pipeline) error{
		"Send":       func(p Pipeline) error { p.Send(Cmd("SET", "k", strings.Repeat("v", 4096))); return p.Err() },
		"Drain":      Pipeline.Drain,
		"Skip":       func(p Pipeline) error { return p.Skip(1) },
		"RecvString": func(p Pipeline) error { _, err := p.RecvString(); return err },
		"RecvInt":    func(p Pipeline) error { _, err := p.RecvInt(); return err },
	}
	for _, owner := range []string{"Client", "inner", "outer"} {
		kind := "WithConn"
		if owner == "Client" {
			kind = "Client"
		}
		for name, op := range ops {
			cli, wire, err := cancelPair(":1\r\n", kind, owner == "inner", func(pipe Pipeline, cancel context.CancelFunc) error {
				pipe.Send(Cmd("INCR", "k"))
				alias := pipe
				cancel()
				if err := op(alias); err != context.Canceled || pipe.Len() != 1 || alias.Len() != 1 {
					t.Fatalf("%s/%s: err=%v len=%d/%d", owner, name, err, pipe.Len(), alias.Len())
				}
				return context.Canceled
			})
			if err != context.Canceled || wire.written.Len() != 0 || wire.off != 0 || cli.Stats().Idle != 1 {
				t.Fatalf("%s/%s: err=%v written=%q read=%d pool=%+v", owner, name, err, wire.written.String(), wire.off, cli.Stats())
			}
		}
	}

	for _, tc := range []struct {
		name, replies, wantWire string
		wantIdle                int
	}{
		{"WithConn outer", "+OK\r\n", "", 1},
		{"WithConn inner", "+OK\r\n", "", 1},
		{"Watch outer", "+OK\r\n", tcmd(tstr("WATCH"), tstr("k")), 0},
		{"Watch inner", "+OK\r\n+OK\r\n", tcmd(tstr("WATCH"), tstr("k")) + tcmd(tstr("UNWATCH")), 1},
		{"Pipeline", "+OK\r\n", "", 1},
	} {
		kind, side, _ := strings.Cut(tc.name, " ")
		cli, wire, err := cancelPair(tc.replies, kind, side == "inner", func(pipe Pipeline, cancel context.CancelFunc) error {
			pipe.Send(Cmd("INCR", "k"))
			pipe.Send(Cmd("INCR", "k"))
			cancel()
			return nil
		})
		if err != context.Canceled || wire.written.String() != tc.wantWire || cli.Stats().Idle != tc.wantIdle {
			t.Fatalf("nil return/%s: err=%v sent=%q pool=%+v", tc.name, err, wire.written.String(), cli.Stats())
		}
	}

	c2 := newTestConn("+PONG\r\n", 0)
	cctx, cancel := context.WithCancel(ctx)
	if err := c2.Pipeline(cctx, func(pipe Pipeline) error {
		pipe.Send(Cmd("GET", "a"))
		pipe.Send(Cmd("GET", "b"))
		cancel()
		if _, err := pipe.RecvString(); err != context.Canceled || pipe.Len() != 2 {
			t.Fatalf("canceled Recv: %v len=%d", err, pipe.Len())
		}
		return nil
	}); err != context.Canceled || c2.Err() != nil {
		t.Fatalf("unwritten canceled Recv end: %v, conn %v", err, c2.Err())
	}
	mustPing(t, c2)

	// Once bytes were flushed to the wire, canceling before reading closes Conn with errPipelineOpen.
	c3, _ := scriptedWire(t, tstr("a")+tstr("b"), WithWriteBuffer(8))
	cctx3, cancel3 := context.WithCancel(ctx)
	if err := c3.Pipeline(cctx3, func(pipe Pipeline) error {
		pipe.Send(Cmd("GET", "a"))
		pipe.Send(Cmd("GET", "b"))
		cancel3()
		return nil
	}); err != context.Canceled || !errors.Is(c3.Err(), errPipelineOpen) {
		t.Fatalf("flushed canceled end: %v, conn %v", err, c3.Err())
	}

	cli := benchClient("+OK\r\n")
	defer cli.Close()
	for _, want := range []error{nil, errNoCommand} {
		rctx, rcancel := context.WithCancel(ctx)
		err := cli.Pipeline(rctx, func(pipe Pipeline) error {
			pipe.Send(Cmd("SET", "k", "v"))
			if want == nil {
				if err := pipe.Drain(); err != nil {
					return err
				}
			} else {
				alias := pipe
				alias.Send(Command{})
			}
			rcancel()
			if want == nil {
				if derr := pipe.Drain(); derr != nil {
					return derr
				}
			}
			return nil
		})
		rcancel()
		if err != want || cli.Stats().Idle != 1 {
			t.Fatalf("after result want %v: %v %+v", want, err, cli.Stats())
		}
	}
	if err := cli.Pipeline(ctx, func(p Pipeline) error {
		p.Send(Cmd("SET", "k", "v"))
		return p.RecvReply(func(*Reply) error {
			p.Send(Command{})
			if derr := p.Drain(); derr != errNoCommand {
				t.Fatalf("Drain inside RecvReply after refusal: %v", derr)
			}
			return nil
		})
	}); err != errNoCommand {
		t.Fatalf("Pipeline after RecvReply refusal: %v", err)
	}

	bcli, _, _ := blockingClient(t)
	tctx, tcancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer tcancel()
	if err := bcli.Pipeline(tctx, func(p Pipeline) error { p.Send(Cmd("BLPOP", "k", 0)); return nil }); err != context.DeadlineExceeded || bcli.Stats().Open != 0 {
		t.Fatalf("pipeline timeout: err=%v pool=%+v", err, bcli.Stats())
	}

	// Outer WithConn and Watch ctx cancellation interrupts inner Blocking() commands.
	for _, kind := range []string{"WithConn", "Watch"} {
		bcli, blocked, _ := blockingClient(t)
		outer, cancel := context.WithCancel(ctx)
		inner, stop := context.WithCancel(ctx)
		defer stop()
		result := make(chan error, 1)
		go func() {
			if kind == "WithConn" {
				result <- bcli.WithConn(outer, func(c *Conn) error {
					return c.Exec(inner, Cmd("BLPOP", "q", 0).Blocking())
				})
				return
			}
			result <- bcli.Watch(outer, []string{"k"}, func(c *Conn) error {
				return c.Exec(inner, Cmd("BLPOP", "q", 0).Blocking())
			})
		}()
		select {
		case <-blocked:
		case err := <-result:
			t.Fatalf("%s returned early: %v", kind, err)
		case <-time.After(2 * time.Second):
			t.Fatalf("%s BLPOP not sent", kind)
		}
		cancel()
		select {
		case err := <-result:
			if err != context.Canceled || inner.Err() != nil || bcli.Stats().Open != 0 {
				t.Fatalf("%s outer cancel: err=%v inner=%v pool=%+v", kind, err, inner.Err(), bcli.Stats())
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s stuck", kind)
		}
	}
}

func TestPipelineNoAlloc(t *testing.T) {
	ctx := context.Background()

	var firstConn *Conn
	cli := openDialClient(t, func(context.Context) (*Conn, error) {
		c, err := NewConn(&FakeConn{reply: []byte("+OK\r\n:42\r\n")}, WithReadTimeout(0), WithWriteTimeout(0))
		firstConn = c
		return c, err
	}, WithMaxIdle(1))
	mustNoErr(t, cli.WithConn(ctx, func(*Conn) error { return nil }))
	buf := &firstConn.br.b[0]
	if allocs := testing.AllocsPerRun(200, func() {
		mustNoErr(t, cli.Pipeline(ctx, func(pipe Pipeline) error {
			pipe.Send(Cmd("SET", "k", "v"))
			pipe.Send(Cmd("INCR", "n"))
			if err := pipe.Skip(1); err != nil {
				return err
			}
			n, err := pipe.RecvInt64()
			if err == nil && n != 42 {
				t.Fatalf("got %d", n)
			}
			return err
		}))
	}); allocs != 0 || &firstConn.br.b[0] != buf {
		t.Fatalf("Client.Pipeline allocs=%v sameBuf=%v", allocs, &firstConn.br.b[0] == buf)
	}

	cli2 := benchClient(tcmd(":42\r\n", tstr("1.5"), ":1\r\n", "+OK\r\n", "$1\r\nx\r\n", "$-1\r\n", tstr("token"), "$0\r\n\r\n"))
	defer cli2.Close()
	raw, optEmpty := make([]byte, 0, 16), Optional[[]byte]{Value: make([]byte, 0, 8)}
	if allocs := testing.AllocsPerRun(200, func() {
		var (
			n    int64
			f    float64
			b    bool
			ok   string
			one  string
			miss Optional[int64]
		)
		err := cli2.Pipeline(ctx, func(pipe Pipeline) error {
			pipe.Send(Cmd("HMGET", "k", "n", "f", "b", "ok", "one", "miss", "raw", "empty"))
			return pipe.RecvScan(&n, &f, &b, &ok, &one, &miss, &raw, &optEmpty)
		})
		if err != nil || n != 42 || f != 1.5 || !b || ok != "OK" || one != "x" || miss.Valid || string(raw) != "token" || !optEmpty.Valid || len(optEmpty.Value) != 0 {
			t.Fatalf("scan: n=%d f=%v b=%v ok=%q one=%q miss=%+v raw=%q opt=%+v err=%v", n, f, b, ok, one, miss, raw, optEmpty, err)
		}
	}); allocs != 0 {
		t.Fatalf("expect 0 allocs in Pipeline.RecvScan, got %v", allocs)
	}
}
