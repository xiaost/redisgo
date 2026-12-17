package redisgo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type onceConn struct {
	FakeConn
	writes   *atomic.Int32
	writeErr error
	readEOF  bool
	out      []byte
}

func (c *onceConn) Write(p []byte) (int, error) {
	c.writes.Add(1)
	if c.writeErr != nil {
		return 0, c.writeErr
	}
	c.out = append(c.out, "+OK\r\n"...)
	return len(p), nil
}

func (c *onceConn) Read(p []byte) (int, error) {
	if c.readEOF || len(c.out) == 0 {
		return 0, io.EOF
	}
	n := copy(p, c.out)
	c.out = c.out[n:]
	return n, nil
}

func rangeBodies[T any](seq iter.Seq2[T, error]) (n int, first error) {
	for _, err := range seq {
		if n++; n > 1 {
			break
		}
		first = err
	}
	return n, first
}

func connScanIters(ctx context.Context) map[string]func(*Conn) error {
	return map[string]func(*Conn) error{
		"ScanKeys": func(c *Conn) error { return firstErr(c.ScanKeys(ctx)) },
		"SScan":    func(c *Conn) error { return firstErr(c.SScan(ctx, "k")) },
		"HScan":    func(c *Conn) error { return firstErr(c.HScan(ctx, "k")) },
		"ZScan":    func(c *Conn) error { return firstErr(c.ZScan(ctx, "k")) },
	}
}

func TestConnCloseAndFatalError(t *testing.T) {
	ctx := context.Background()
	const wantWriteClosed = "redisgo: closed by an earlier error: write failed"
	writeFail := func() *scriptedConn { return &scriptedConn{writeErr: errors.New("write failed")} }

	wire := writeFail()
	c, _ := NewConn(wire, WithReadTimeout(0), WithWriteTimeout(0))
	if err := c.Pipeline(ctx, func(p Pipeline) error { p.Send(Cmd("PING")); return nil }); err == nil ||
		err.Error() != "write failed" || c.Err() != err || !wire.closed {
		t.Fatalf("Pipeline write error: err=%v cerr=%v closed=%v", err, c.Err(), wire.closed)
	}
	for name, err := range map[string]error{
		"Exec":     c.Exec(ctx, Cmd("PING")),
		"String":   func() error { _, e := c.String(ctx, Cmd("GET", "k")); return e }(),
		"Tx":       c.Tx(ctx, func(Tx) error { return nil }),
		"Pipeline": c.Pipeline(ctx, func(Pipeline) error { return nil }),
		"Watch":    c.Watch(ctx, []string{"k"}, func(*Conn) error { return nil }),
	} {
		if !errors.Is(err, ErrClosed) || err == c.Err() || err.Error() != wantWriteClosed {
			t.Fatalf("%s: got %v", name, err)
		}
	}
	mustNoErr(t, c.Close())

	cPipe, _ := NewConn(writeFail(), WithReadTimeout(0), WithWriteTimeout(0))
	err := cPipe.Pipeline(ctx, func(p Pipeline) error {
		p.Send(Cmd("PING"))
		p.Send(Cmd("PING"))
		if _, err := p.RecvString(); err == nil || err.Error() != "write failed" {
			t.Fatalf("RecvString: %v", err)
		}
		for name, got := range map[string]error{"Skip": p.Skip(0), "Drain": p.Drain()} {
			if !errors.Is(got, ErrClosed) || got.Error() != wantWriteClosed {
				t.Fatalf("%s: %v", name, got)
			}
		}
		return nil
	})
	if !errors.Is(err, ErrClosed) || err.Error() != wantWriteClosed {
		t.Fatalf("Pipeline: %v", err)
	}

	cTx, _ := NewConn(writeFail(), WithReadTimeout(0), WithWriteTimeout(0), WithWriteBuffer(16))
	var discard error
	_ = cTx.Tx(ctx, func(tx Tx) error {
		tx.Send(Cmd("SET", "k", strings.Repeat("v", 64)))
		discard = tx.Discard()
		return nil
	})
	if !errors.Is(discard, ErrClosed) || discard.Error() != wantWriteClosed {
		t.Fatalf("Discard: %v", discard)
	}

	cp, _ := NewConn(discardPipe(t))
	defer cp.Close()
	dctx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	if err := cp.Exec(dctx, Cmd("PING")); err != context.DeadlineExceeded || cp.Err() != context.DeadlineExceeded {
		t.Fatalf("timeout: err=%v cerr=%v", err, cp.Err())
	}
	for range 2 {
		if err := cp.Exec(ctx, Cmd("PING")); !errors.Is(err, ErrClosed) || errors.Is(err, context.DeadlineExceeded) ||
			err.Error() != "redisgo: closed by an earlier error: context deadline exceeded" {
			t.Fatalf("after timeout: %v", err)
		}
	}

	sink, fc := new(bytes.Buffer), &FakeConn{reply: []byte("+OK\r\n")}
	c2, _ := NewConn(fc, WithReadTimeout(0), WithWriteTimeout(0))
	c2.bw.Reset(sink)
	mustNoErr(t, sendRaw(c2, "DEL", "important"))
	if err := c2.Close(); err != nil || sink.Len() != 0 || !fc.closed {
		t.Fatalf("Close: err=%v sink=%q closed=%v", err, sink.String(), fc.closed)
	}
	if c2.Close() != nil || c2.Exec(ctx, Cmd("PING")) != ErrClosed || c2.NetConn() != fc {
		t.Fatal("after Close mismatch")
	}
	var nilConn *Conn
	if nilConn.NetConn() != nil || nilConn.Close() != nil || nilConn.Err() != ErrClosed {
		t.Fatal("nil Conn mismatch")
	}

	broken := newTestConn("", 0)
	_ = broken.Exec(ctx, Cmd("PING"))
	var kept *Conn
	pool := openFakeClient(t, "+OK\r\n")
	_ = pool.WithConn(ctx, func(conn *Conn) error { kept = conn; return nil })
	cctx, ccancel := context.WithCancel(ctx)
	ccancel()
	for name, conn := range map[string]*Conn{"closed": c2, "broken": broken, "returned": kept} {
		if err := conn.Exec(cctx, Cmd("PING")); !errors.Is(err, ErrClosed) {
			t.Errorf("%s canceled ctx: %v", name, err)
		}
	}
}

func TestCommandSentOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(*onceConn)
	}{
		{"write", func(c *onceConn) { c.writeErr = errors.New("broken pipe") }},
		{"read", func(c *onceConn) { c.readEOF = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dials, writes atomic.Int32
			var conns []*onceConn
			cli, _ := Open("", WithDialer(func(context.Context) (*Conn, error) {
				dials.Add(1)
				c := &onceConn{writes: &writes}
				conns = append(conns, c)
				return NewConn(c, WithReadTimeout(0), WithWriteTimeout(0))
			}))
			defer cli.Close()
			ctx := context.Background()
			mustNoErr(t, cli.Exec(ctx, Cmd("SET", "k", "v")))
			tc.fail(conns[0])
			if cli.Exec(ctx, Cmd("SET", "k", "v")) == nil || dials.Load() != 1 || writes.Load() != 2 {
				t.Fatalf("dials=%d writes=%d, want 1 and 2", dials.Load(), writes.Load())
			}
		})
	}
}

func TestConnPendingAndCallbacks(t *testing.T) {
	ctx := context.Background()
	checkConnPending := func(where string, conn *Conn, names ...string) {
		t.Helper()
		calls := map[string]func() error{
			"Exec":      func() error { return conn.Exec(ctx, Cmd("PING")) },
			"String":    func() error { _, err := conn.String(ctx, Cmd("GET", "k")); return err },
			"WithReply": func() error { return conn.WithReply(ctx, Cmd("GET", "k"), func(*Reply) error { return nil }) },
			"Pipeline":  func() error { return conn.Pipeline(ctx, func(Pipeline) error { return nil }) },
			"Tx":        func() error { return conn.Tx(ctx, func(Tx) error { return nil }) },
			"Watch":     func() error { return conn.Watch(ctx, []string{"k"}, func(*Conn) error { return nil }) },
		}
		for _, n := range names {
			if err := calls[n](); err != ErrPending {
				t.Errorf("%s inside %s: got %v, want ErrPending", n, where, err)
			}
		}
	}

	c := newTestConn("+OK\r\n+PONG\r\n", 0)
	defer c.Close()
	mustNoErr(t, c.Pipeline(ctx, func(p Pipeline) error {
		p.Send(Cmd("PING"))
		checkConnPending("Pipeline", c, "Exec", "String", "Tx", "Watch")
		return p.RecvReply(func(*Reply) error { return nil })
	}))
	if s, err := c.String(ctx, Cmd("PING")); err != nil || s != "PONG" {
		t.Fatalf("after pipeline: %q %v", s, err)
	}

	c2, _ := NewConn(&FakeConn{reply: []byte("$1\r\na\r\n")}, WithReadTimeout(0), WithWriteTimeout(0))
	defer c2.Close()
	cctx, ccancel := context.WithCancel(ctx)
	defer ccancel()
	inside := func(name string) func(*Reply) error {
		return func(r *Reply) error {
			checkConnPending(name, c2, "String", "Exec", "WithReply", "Pipeline", "Tx", "Watch")
			if raw, err := r.RawBytes(); err != nil || string(raw) != "a" {
				return fmt.Errorf("%s raw=%q err=%v", name, raw, err)
			}
			return nil
		}
	}
	for _, rctx := range []context.Context{ctx, cctx} {
		mustNoErr(t, c2.WithReply(rctx, Cmd("GET", "k"), inside("WithReply")))
		mustNoErr(t, c2.Pipeline(rctx, func(p Pipeline) error { p.Send(Cmd("GET", "k")); return p.RecvReply(inside("RecvReply")) }))
	}
	if s, err := c2.String(ctx, Cmd("GET", "k")); err != nil || s != "a" {
		t.Fatalf("after callback: %q %v", s, err)
	}

	mustNoErr(t, c2.Pipeline(ctx, func(p Pipeline) error {
		p.Send(Cmd("GET", "k"))
		p.Send(Cmd("GET", "k"))
		for _, wantLen := range []int{1, 0} {
			mustNoErr(t, p.RecvReply(func(r *Reply) error {
				_, rsErr := p.RecvString()
				mustErrIs(t, rsErr, ErrPending)
				mustErrIs(t, p.Skip(1), ErrPending)
				if wantLen == 1 {
					mustErrIs(t, p.Drain(), ErrPending)
					if s, err := r.String(); err != nil || s != "a" || p.Len() != wantLen {
						t.Errorf("reply: %q err=%v len=%d", s, err, p.Len())
					}
				}
				return nil
			}))
		}
		return nil
	}))

	dctx, dcancel := context.WithTimeout(ctx, time.Hour)
	defer dcancel()
	cp := newTestConn(tstr("first")+tstr("second")+tstr("third"), 0)
	defer cp.Close()
	recovered := catchPanic(func() { _ = cp.WithReply(dctx, Cmd("GET", "k1"), func(*Reply) error { panic("boom-withreply") }) })
	if recovered != "boom-withreply" || cp.br.hasLimit {
		t.Fatalf("panic=%v hasLimit=%v", recovered, cp.br.hasLimit)
	}
	if s, err := cp.String(ctx, Cmd("GET", "k2")); err != nil || s != "second" {
		t.Fatalf("after panic: %q %v", s, err)
	}
	mustErrIs(t, cp.WithReply(dctx, Cmd("GET", "k3"), func(*Reply) error { return os.ErrDeadlineExceeded }), os.ErrDeadlineExceeded)

	tc := newTestConn("+OK\r\n+QUEUED\r\n*1\r\n:1\r\n", 0)
	defer tc.Close()
	mustNoErr(t, tc.Tx(ctx, func(tx Tx) error {
		tx.Send(Cmd("INCR", "k"))
		checkConnPending("Tx", tc, "Exec", "WithReply", "Pipeline")
		if tx.Len() != 1 || tc.pd != 2 || tc.writes != 0 {
			t.Errorf("len=%d pd=%d writes=%d", tx.Len(), tc.pd, tc.writes)
		}
		err := tx.ExecReply(func(r *Reply) error {
			checkConnPending("ExecReply", tc, "Exec", "Pipeline")
			if aa, aerr := r.Array(); aerr != nil || len(aa) != 1 {
				return fmt.Errorf("ExecReply: %v %v", aa, aerr)
			}
			return nil
		})
		checkConnPending("post-ExecReply", tc, "Tx", "Exec", "Pipeline")
		return err
	}))

	mustErrIs(t, tc.Pipeline(ctx, func(tp Pipeline) error {
		tp.Send(Cmd("PING"))
		tc.Close()
		mustErrIs(t, tc.Exec(ctx, Cmd("PING")), ErrClosed)
		_, sErr := tc.String(ctx, Cmd("GET", "k"))
		mustErrIs(t, sErr, ErrClosed)
		return nil
	}), ErrClosed)

	for _, fn := range []func(Pipeline) error{
		func(p Pipeline) error { _, err := p.RecvString(); return err },
		func(p Pipeline) error { _, err := p.RecvBytes(); return err },
		func(p Pipeline) error { _, err := p.RecvAppendBytes(nil); return err },
		func(p Pipeline) error { return p.RecvReply(func(*Reply) error { return nil }) },
	} {
		conn := newTestConn("$3\r\nab", 1)
		pending := 0
		err := conn.Pipeline(ctx, func(pipe Pipeline) error { pipe.Send(Cmd("GET", "k")); e := fn(pipe); pending = conn.pd; return e })
		conn.Close()
		if !errors.Is(err, io.EOF) || pending != 1 {
			t.Fatalf("truncated: err=%v pd=%d", err, pending)
		}
	}
}

func TestConnExecNilAndBytes(t *testing.T) {
	ctx := context.Background()

	cNil := newTestConn("$-1\r\n*-1\r\n$-1\r\n*-1\r\n"+strings.Repeat("$-1\r\n", 8), 0)
	defer cNil.Close()
	for _, cmd := range []Command{Cmd("SET", "k", "v", "NX"), Cmd("BLPOP", "q", 1), Cmd("SET", "k", "v", "XX"), Cmd("BRPOP", "q", 1)} {
		mustErrIs(t, cNil.Exec(ctx, cmd), ErrNil)
	}
	for _, name := range []string{"EVAL", "evalsha", "EVAL_RO", "EVALSHA_RO", "FCALL", "FCALL_RO"} {
		mustNoErr(t, cNil.Exec(ctx, Cmd(name, "f", 0)))
	}
	mustNoErr(t, cNil.Exec(ctx, Cmd("EVAL", "redis.call('PING')", 0)))
	mustNoErr(t, cNil.Exec(ctx, NewScript("redis.call('PING')").Cmd(nil)))

	const nestedErr = "*2\r\n:1\r\n*1\r\n-ERR nested\r\n"
	cErr := newTestConn(nestedErr, 0)
	defer cErr.Close()
	mustErrIs(t, cErr.Exec(ctx, Cmd("EVAL", "return 1", 0)), RedisError("ERR nested"))
	cli, _ := scriptedClient(t, nestedErr)
	mustErrIs(t, cli.Exec(ctx, Cmd("EVAL", "return 1", 0)), RedisError("ERR nested"))

	c, _ := NewConn(&FakeConn{reply: []byte(tstr("hello-world"))}, WithReadTimeout(0), WithWriteTimeout(0))
	defer c.Close()
	dst := make([]byte, 0, 32)
	if allocs := testing.AllocsPerRun(200, func() {
		var err error
		if dst, err = c.AppendBytes(ctx, dst[:0], Cmd("GET", "k")); err != nil || string(dst) != "hello-world" {
			t.Fatal(string(dst), err)
		}
	}); allocs != 0 {
		t.Fatalf("AppendBytes allocs=%v", allocs)
	}
	b1, err := c.Bytes(ctx, Cmd("GET", "k"))
	mustNoErr(t, err)
	b1[0] = 'X'
	if b2, err := c.Bytes(ctx, Cmd("GET", "k")); err != nil || string(b2) != "hello-world" {
		t.Fatalf("Bytes aliased: %q %v", b2, err)
	}

	cNilBytes := newTestConn(strings.Repeat("$-1\r\n", 4), 0)
	defer cNilBytes.Close()
	for name, err := range map[string]error{
		"Bytes":       func() error { _, e := cNilBytes.Bytes(ctx, Cmd("GET", "k")); return e }(),
		"AppendBytes": func() error { _, e := cNilBytes.AppendBytes(ctx, nil, Cmd("GET", "k")); return e }(),
		"RecvBytes": func() error {
			return cNilBytes.Pipeline(ctx, func(p Pipeline) error { p.Send(Cmd("GET", "k")); _, e := p.RecvBytes(); return e })
		}(),
		"RecvAppendBytes": func() error {
			return cNilBytes.Pipeline(ctx, func(p Pipeline) error { p.Send(Cmd("GET", "k")); _, e := p.RecvAppendBytes(nil); return e })
		}(),
	} {
		if err != ErrNil {
			t.Errorf("%s nil: %v", name, err)
		}
	}
}

func TestLargeReplies(t *testing.T) {
	ctx := context.Background()
	payload := strings.Repeat("0123456789abcdef", 8<<10)
	bulk := tstr(payload)

	c := newTestConn(bulk+bulk+bulk+"+PONG\r\n", 137)
	defer c.Close()
	if b, err := c.Bytes(ctx, Cmd("GET", "b1")); err != nil || string(b) != payload || len(c.br.b) != c.br.sz {
		t.Fatalf("Bytes large: %d %v %d", len(b), err, len(c.br.b))
	}
	if s, err := c.String(ctx, Cmd("GET", "b2")); err != nil || s != payload || len(c.br.b) != c.br.sz {
		t.Fatalf("String large: %d %v %d", len(s), err, len(c.br.b))
	}
	dst := append(make([]byte, 0, 4+len(payload)), "pre:"...)
	if dst, err := c.AppendBytes(ctx, dst, Cmd("GET", "b3")); err != nil || string(dst) != "pre:"+payload {
		t.Fatalf("AppendBytes large: %d %v", len(dst), err)
	}
	if pong, err := c.String(ctx, Cmd("PING")); err != nil || pong != "PONG" {
		t.Fatalf("trailing PING: %q %v", pong, err)
	}

	cPipe := newTestConn(bulk+bulk+bulk+"+OK\r\n", 509)
	defer cPipe.Close()
	buf := make([]byte, 0, len(payload))
	mustNoErr(t, cPipe.Pipeline(ctx, func(pipe Pipeline) error {
		for range 4 {
			pipe.Send(Cmd("GET", "a"))
		}
		pb, err1 := pipe.RecvBytes()
		ps, err2 := pipe.RecvString()
		pa, err3 := pipe.RecvAppendBytes(buf[:0])
		ok, err4 := pipe.RecvOK()
		if err1 != nil || string(pb) != payload || err2 != nil || ps != payload || err3 != nil || string(pa) != payload || err4 != nil || !ok {
			t.Fatalf("pipe large: %v %v %v %v %t", err1, err2, err3, err4, ok)
		}
		return nil
	}))

	prefix := []byte("keep")
	for _, tc := range []struct {
		wire string
		want error
	}{{bulk[:len(bulk)-100], io.EOF}, {bulk[:len(bulk)-2] + "XX", ErrProtocol}} {
		cBad := newTestConn(tc.wire, 0)
		if got, err := cBad.AppendBytes(ctx, prefix, Cmd("GET", "t")); err != tc.want || string(got) != "keep" || cBad.Err() != tc.want {
			t.Fatalf("want %v: %q %v %v", tc.want, got, err, cBad.Err())
		}
		cBad.Close()
	}

	const edge = 128<<10 - len("$131062\r\n") - 1
	for _, tc := range []struct{ n, rbuf int }{{64<<10 + 1, 0}, {64<<10 + minReadBufferSize, 0}, {maxReuseBuf, 0}, {edge, 128 << 10}} {
		val := strings.Repeat("x", tc.n)
		opts := []ConnOption{WithReadTimeout(0), WithWriteTimeout(0)}
		if tc.rbuf > 0 {
			opts = append(opts, WithReadBuffer(tc.rbuf))
		}
		cb, _ := NewConn(&FakeConn{reply: []byte("$" + strconv.Itoa(tc.n) + "\r\n" + val + "\r\n")}, opts...)
		b := make([]byte, 0, tc.n)
		if allocs := testing.AllocsPerRun(20, func() {
			var err error
			if b, err = cb.AppendBytes(ctx, b[:0], Cmd("GET", "k")); err != nil || string(b) != val {
				t.Fatalf("n=%d AppendBytes: %d %v", tc.n, len(b), err)
			}
		}); allocs != 0 || (tc.rbuf > 0 && len(cb.br.b) != tc.rbuf) {
			t.Fatalf("n=%d AppendBytes allocs=%v buflen=%d", tc.n, allocs, len(cb.br.b))
		}
		if tc.rbuf == 0 {
			if allocs := testing.AllocsPerRun(20, func() {
				if s, err := cb.String(ctx, Cmd("GET", "k")); err != nil || s != val {
					t.Fatalf("n=%d String: %d %v", tc.n, len(s), err)
				}
			}); allocs != 1 {
				t.Fatalf("n=%d String allocs=%v", tc.n, allocs)
			}
		}
		cb.Close()
	}

	bigArr := strings.Repeat("x", 256<<10)
	cDrop := newTestConn("*1\r\n"+tstr(bigArr), 0)
	defer cDrop.Close()
	if v, err := cDrop.Strings(ctx, Cmd("LRANGE", "k", 0, -1)); err != nil || len(v) != 1 || v[0] != bigArr || len(cDrop.br.b) > maxReuseBuf {
		t.Fatalf("drop buf: %d %v %d", len(v), err, len(cDrop.br.b))
	}

	if addSize(math.MaxInt-10, 20) != math.MaxInt || addSize(10, -5) != math.MaxInt ||
		mulSize(maxIntBulk, math.MaxInt/maxIntBulk+1) != math.MaxInt ||
		bulkSize(math.MaxInt-1) != math.MaxInt || cmdSize("SET", math.MaxInt-1) != math.MaxInt {
		t.Fatal("size saturation failed")
	}
	chunk := strings.Repeat("x", 1<<20)
	hugeArgs := make([]any, 4200)
	for i := range hugeArgs {
		hugeArgs[i] = chunk
	}
	if _, sz, err := argsInfo(hugeArgs); err != nil || sz < maxCmdBuf || cmdSize("MSET", sz) < maxCmdBuf {
		t.Fatalf("argsInfo overflow: sz=%d cmdSize=%d err=%v", sz, cmdSize("MSET", sz), err)
	}
}

func TestConnScanIterators(t *testing.T) {
	ctx := context.Background()

	sc := &scriptedConn{data: []byte(tcmd(tstr("10"), tcmd(tstr("k1"), tstr("k2"))) + tcmd(tstr("0"), tcmd(tstr("k3"))))}
	c, _ := NewConn(sc, WithReadTimeout(0), WithWriteTimeout(0))
	defer c.Close()
	if keys := collectSeq(t, c.ScanKeys(ctx, WithMatch("k*"), WithCount(50), WithType("string"))); len(keys) != 3 || keys[0] != "k1" || keys[2] != "k3" ||
		!strings.Contains(sc.written.String(), tstr("TYPE")+tstr("string")) {
		t.Fatalf("ScanKeys: %v sent=%q", keys, sc.written.String())
	}

	cS := newTestConn(tcmd(tstr("0"), tcmd(tstr("m1"), tstr("m2"))), 0)
	cH := newTestConn(tcmd(tstr("0"), tcmd(tstr("f1"), tstr("v1"), tstr("f2"), tstr("v2"))), 0)
	cZ := newTestConn(tcmd(tstr("0"), tcmd(tstr("u1"), tstr("1.5"), tstr("u2"), tstr("-2.25"))), 0)
	defer cS.Close()
	defer cH.Close()
	defer cZ.Close()
	if members := collectSeq(t, cS.SScan(ctx, "myset", WithMatch("m*"))); len(members) != 2 || members[1] != "m2" {
		t.Fatalf("SScan: %v", members)
	}
	if err := firstErr(cS.ScanKeys(ctx, WithCount(-1))); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("negative WithCount: %v", err)
	}
	if fvs := collectSeq(t, cH.HScan(ctx, "myhash", WithCount(10))); len(fvs) != 2 || fvs[0] != (FieldValue{"f1", "v1"}) || fvs[1] != (FieldValue{"f2", "v2"}) {
		t.Fatalf("HScan: %+v", fvs)
	}
	if zms := collectSeq(t, cZ.ZScan(ctx, "myzset")); len(zms) != 2 || zms[0] != (ZMember{"u1", 1.5}) || zms[1] != (ZMember{"u2", -2.25}) {
		t.Fatalf("ZScan: %+v", zms)
	}

	const page = "*2\r\n$1\r\n1\r\n*2\r\n$1\r\na\r\n$1\r\n1\r\n"
	for name, tc := range map[string]struct {
		reply string
		want  error
	}{"error reply": {"-ERR boom\r\n", RedisError("ERR boom")}, "invalid page": {"+OK\r\n", ErrProtocol}} {
		replies := tc.reply + strings.Repeat(page, 4)
		for it, run := range map[string]func(*Client, *Conn) (int, error){
			"Client.ScanKeys": func(cl *Client, _ *Conn) (int, error) { return rangeBodies(cl.ScanKeys(ctx)) },
			"Client.SScan":    func(cl *Client, _ *Conn) (int, error) { return rangeBodies(cl.SScan(ctx, "k")) },
			"Client.HScan":    func(cl *Client, _ *Conn) (int, error) { return rangeBodies(cl.HScan(ctx, "k")) },
			"Client.ZScan":    func(cl *Client, _ *Conn) (int, error) { return rangeBodies(cl.ZScan(ctx, "k")) },
			"Conn.ScanKeys":   func(_ *Client, cn *Conn) (int, error) { return rangeBodies(cn.ScanKeys(ctx)) },
			"Conn.SScan":      func(_ *Client, cn *Conn) (int, error) { return rangeBodies(cn.SScan(ctx, "k")) },
			"Conn.HScan":      func(_ *Client, cn *Conn) (int, error) { return rangeBodies(cn.HScan(ctx, "k")) },
			"Conn.ZScan":      func(_ *Client, cn *Conn) (int, error) { return rangeBodies(cn.ZScan(ctx, "k")) },
		} {
			cl, _ := scriptedClient(t, replies)
			cn := newTestConn(replies, 0)
			if n, err := run(cl, cn); n != 1 || err != tc.want {
				t.Errorf("%s %s: bodies=%d err=%v", it, name, n, err)
			}
			cn.Close()
		}
	}

	for name, reply := range map[string]string{
		"nil": "*-1\r\n", "status": "+OK\r\n", "no pair": "*1\r\n" + tstr("0"),
		"three elements": "*3\r\n$1\r\n0\r\n*0\r\n$5\r\nextra\r\n",
		"cursor no num":  "*2\r\n" + tstr("x") + "*0\r\n", "items no array": "*2\r\n" + tstr("0") + tstr("a"),
		"nil item":  "*2\r\n" + tstr("0") + "*2\r\n$-1\r\n" + tstr("a"),
		"odd pairs": "*2\r\n" + tstr("0") + "*1\r\n" + tstr("a"),
	} {
		for iterName, scan := range connScanIters(ctx) {
			if name == "odd pairs" && iterName != "HScan" && iterName != "ZScan" {
				continue
			}
			conn := newTestConn(reply, 0)
			if err := scan(conn); err != ErrProtocol || conn.Err() == nil {
				t.Errorf("%s %s: err=%v closed=%t", iterName, name, err, conn.Err() != nil)
			}
			conn.Close()
		}
		if name == "odd pairs" {
			continue
		}
		conn := newTestConn(reply, 0)
		if _, _, err := conn.ScanPage(ctx, Cmd("SCAN", 0)); !errors.Is(err, ErrTypeMismatch) && err != ErrNil || conn.Err() != nil {
			t.Errorf("ScanPage %s: err=%v closed=%t", name, err, conn.Err() != nil)
		}
		conn.Close()
	}

	conn := newTestConn("-WRONGTYPE no set\r\n", 0)
	defer conn.Close()
	if err := firstErr(conn.SScan(ctx, "k")); err != RedisError("WRONGTYPE no set") || conn.Err() != nil {
		t.Errorf("error reply: %v", err)
	}

	for name, reply := range map[string]string{
		"one element":  "*1\r\n-ERR nested\r\n",
		"three elems":  "*3\r\n$1\r\n0\r\n*0\r\n-ERR nested\r\n",
		"bad cursor":   "*2\r\n$1\r\nx\r\n-ERR nested\r\n",
		"nil then err": "*2\r\n$1\r\n0\r\n*2\r\n$-1\r\n-ERR nested\r\n",
		"odd then err": "*2\r\n$1\r\n0\r\n*3\r\n$1\r\na\r\n$1\r\nx\r\n-ERR nested\r\n",
	} {
		for iterName, scan := range connScanIters(ctx) {
			c := newTestConn(reply, 0)
			if err := scan(c); err != RedisError("ERR nested") || c.Err() != nil {
				t.Errorf("%s nested %s: err=%v cerr=%v", iterName, name, err, c.Err())
			}
			c.Close()
		}
		cp := newTestConn(reply, 0)
		if _, _, err := cp.ScanPage(ctx, Cmd("SCAN", 0)); err != RedisError("ERR nested") || cp.Err() != nil {
			t.Errorf("ScanPage nested %s: err=%v cerr=%v", name, err, cp.Err())
		}
		cp.Close()
	}
}

func TestDeadlinesOnlyWhenTouchingNetwork(t *testing.T) {
	ctx := context.Background()
	dc := &scriptedConn{data: []byte(strings.Repeat("+OK\r\n", 10))}
	c, _ := NewConn(dc, WithReadTimeout(time.Second), WithWriteTimeout(time.Second))
	defer c.Close()
	if err := c.Pipeline(ctx, func(p Pipeline) error {
		for range 10 {
			p.Send(Cmd("SET", "k", "v"))
		}
		if err := p.Err(); err != nil || len(dc.wd) != 0 {
			return fmt.Errorf("buffered wd=%d err=%v", len(dc.wd), err)
		}
		for range 10 {
			mustNoErr(t, p.RecvReply(func(*Reply) error { return nil }))
		}
		return nil
	}); err != nil || len(dc.wd) != 1 || len(dc.rd) != 1 {
		t.Fatalf("pipeline deadlines: err=%v wd=%d rd=%d", err, len(dc.wd), len(dc.rd))
	}

	dc2 := &scriptedConn{data: []byte(strings.Repeat("+OK\r\n", 10)), chunk: 5}
	c2, _ := NewConn(dc2, WithReadTimeout(time.Second), WithWriteTimeout(time.Second))
	defer c2.Close()
	for range 10 {
		mustNoErr(t, c2.Exec(ctx, Cmd("SET", "k", "v")))
	}
	if len(dc2.rd) != 10 {
		t.Fatalf("rd=%d, want 10", len(dc2.rd))
	}
}

func TestSessionSubcommandAndState(t *testing.T) {
	ctx := context.Background()
	c, _ := NewConn(&FakeConn{reply: []byte("+OK\r\n")}, WithReadTimeout(0), WithWriteTimeout(0))
	defer c.Close()

	for _, args := range [][]any{
		{"SUBSCRIBE", "ch"}, {"CLIENT", "REPLY", "OFF"}, {"CLIENT", []string{"REPLY", "OFF"}},
		{"CLIENT", map[string]string{"REPLY": "OFF"}}, {"SCRIPT", map[string]any{"DEBUG": "YES"}},
	} {
		if err := c.Exec(ctx, Cmd(args[0].(string), args[1:]...)); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if err := c.Exec(ctx, Cmd("CLIENT", "REPLY", "ON")); err != nil || c.state != 0 || c.pd != 0 || c.bw.Buffered() != 0 {
		t.Fatalf("CLIENT REPLY ON: err=%v state=%d pd=%d", err, c.state, c.pd)
	}
	var tmp [maxNumLen]byte
	if sub, ok := nthWireArg([]any{[]bool{true}, "REPLY", "OFF"}, 1, tmp[:0]); !ok || sub != "REPLY" {
		t.Fatalf("nthWireArg after []bool: %q %v", sub, ok)
	}
	if err := c.Exec(ctx, Cmd("SCRIPT", []any{"DEBUG", "YES"})); err != nil || c.state&stateChanged == 0 {
		t.Fatalf("SCRIPT DEBUG: err=%v state=%d", err, c.state)
	}
	mustNoErr(t, c.Exec(ctx, Cmd("CLIENT")))
}

func TestBlockingRecvCancelBeforeArm(t *testing.T) {
	client := discardPipe(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var once sync.Once
	cancelSet := make(chan struct{})
	c, _ := NewConn(&hookConn{
		Conn: client,
		onSetReadDeadline: func(dl time.Time) error {
			if dl.Equal(time.Unix(1, 0)) {
				err := client.SetReadDeadline(dl)
				select {
				case <-cancelSet:
				default:
					close(cancelSet)
				}
				return err
			}
			once.Do(func() { cancel(); <-cancelSet })
			return client.SetReadDeadline(dl)
		},
	}, WithReadTimeout(5*time.Second))
	defer c.Close()

	start := time.Now()
	err := c.Exec(ctx, Cmd("BLPOP", "q", 0).Blocking())
	if err != context.Canceled || time.Since(start) > time.Second {
		t.Fatalf("err=%v elapsed=%v", err, time.Since(start))
	}
}

func TestBlockingCommandReadDeadline(t *testing.T) {
	const rt, wt = time.Second, 2 * time.Second
	const forever = time.Duration(-1)

	dc := &scriptedConn{data: []byte("+OK\r\n"), loop: true}
	c, _ := NewConn(dc, WithReadTimeout(rt), WithWriteTimeout(wt))
	defer c.Close()
	bg := context.Background()
	cctx, ccancel := context.WithCancel(bg)
	defer ccancel()
	checkDeadline := func(what string, start time.Time, want time.Duration) {
		t.Helper()
		got := dc.rd[len(dc.rd)-1]
		if (want == forever && !got.IsZero()) || (want != forever && (got.Sub(start) < want || got.Sub(start) > want+500*time.Millisecond)) {
			t.Fatalf("%s: read=%v (zero=%t), want %v", what, got.Sub(start), got.IsZero(), want)
		}
		if d := dc.wd[len(dc.wd)-1].Sub(start); d < wt || d > wt+500*time.Millisecond {
			t.Fatalf("%s: write=%v, want %v", what, d, wt)
		}
	}

	// Non-blocking commands always use WithReadTimeout, even BLPOP/XREAD/WAIT.
	for _, cmd := range []Command{
		Cmd("GET", "k"),
		Cmd("BLPOP", "q", 5),
		Cmd("XREAD", "BLOCK", 0, "STREAMS", "s", "$"),
		Cmd("WAIT", 1, 500),
	} {
		start := time.Now()
		mustNoErr(t, c.Exec(bg, cmd))
		checkDeadline("non-blocking "+cmd.name, start, rt)
	}

	// Blocking() skips WithReadTimeout until first byte under a cancelable ctx.
	for _, cmd := range []Command{
		Cmd("BLPOP", "q", 5).Blocking(),
		Cmd("XREAD", "BLOCK", 0, "STREAMS", "s", "$").Blocking(),
		Cmd("WAIT", 1, 0).Blocking(),
	} {
		start := time.Now()
		mustNoErr(t, c.Exec(cctx, cmd))
		checkDeadline("blocking "+cmd.name, start, forever)
		start = time.Now()
		mustNoErr(t, c.Exec(bg, Cmd("GET", "k")))
		checkDeadline("after blocking GET", start, rt)
	}

	// Blocking() respects ctx.Deadline().
	deadline := time.Now().Add(10 * time.Second)
	dctx, dcancel := context.WithDeadline(bg, deadline)
	err := c.Exec(dctx, Cmd("BLPOP", "q", 60).Blocking())
	dcancel()
	if got := dc.rd[len(dc.rd)-1]; err != nil || !got.Equal(deadline) {
		t.Fatalf("BLPOP deadline: got %v (%v), want %v", got, err, deadline)
	}

	// Tx uses normal ReadTimeout for non-blocking commands.
	sc := &scriptedConn{replies: []string{"+OK\r\n", "+QUEUED\r\n", "+QUEUED\r\n", "+QUEUED\r\n", "*3\r\n$-1\r\n*-1\r\n*-1\r\n"}}
	tc, _ := NewConn(sc, WithReadTimeout(rt), WithWriteTimeout(wt))
	defer tc.Close()
	start := time.Now()
	if err := tc.Tx(bg, func(tx Tx) error {
		tx.Send(Cmd("GET", "k"))
		tx.Send(Cmd("BLPOP", "q", 0))
		tx.Send(Cmd("XREAD", "BLOCK", 0, "STREAMS", "s", "$"))
		return nil
	}); err != nil || len(sc.rd) == 0 || len(sc.replies) != 0 || tc.blocked {
		t.Fatalf("Tx: err=%v rd=%d rem=%d blocked=%t", err, len(sc.rd), len(sc.replies), tc.blocked)
	}
	for _, d := range sc.rd {
		if diff := d.Sub(start); diff < rt || diff > rt+500*time.Millisecond {
			t.Fatalf("Tx deadline %v", diff)
		}
	}

	// Non-blocking Exec with Seconds/Milliseconds allocates 0.
	count := time.Now().Second() + 1000
	timeout, block := Seconds(time.Duration(count)*time.Second), Milliseconds(time.Duration(count)*time.Millisecond)
	if allocs := testing.AllocsPerRun(100, func() {
		if c.Exec(bg, Cmd("BLPOP", "q1", "q2", count)) != nil ||
			c.Exec(bg, Cmd("BLPOP", "q1", "q2", timeout)) != nil ||
			c.Exec(bg, Cmd("XREADGROUP", "GROUP", "g", "c", "COUNT", count, "BLOCK", block, "STREAMS", "s", ">")) != nil {
			t.Fatal("unexpected Exec err")
		}
	}); allocs != 0 {
		t.Fatalf("non-blocking allocs=%v", allocs)
	}

	dc0 := &scriptedConn{data: []byte("+OK\r\n"), loop: true}
	c0, _ := NewConn(dc0, WithReadTimeout(0), WithWriteTimeout(0))
	defer c0.Close()
	if err := c0.Exec(bg, Cmd("BLPOP", "q", 5)); err != nil || len(dc0.rd) != 0 {
		t.Fatalf("readTimeout=0 rd=%v err=%v", dc0.rd, err)
	}
}

func TestBlockingCommandAwait(t *testing.T) {
	bg := context.Background()
	serve := func(wrap func(net.Conn) net.Conn, timeout time.Duration, replies ...string) (*Conn, <-chan struct{}) {
		t.Helper()
		client, server := net.Pipe()
		got := make(chan struct{}, 16)
		go func() {
			for buf := make([]byte, 256); ; {
				if _, err := server.Read(buf); err != nil {
					return
				}
				got <- struct{}{}
				for _, r := range replies {
					if _, err := server.Write([]byte(r)); err != nil {
						return
					}
				}
				replies = nil
			}
		}()
		nc := net.Conn(client)
		if wrap != nil {
			nc = wrap(client)
		}
		c, _ := NewConn(nc, WithReadTimeout(timeout), WithWriteTimeout(timeout))
		t.Cleanup(func() { c.Close(); server.Close() })
		return c, got
	}
	canceled := func(c *Conn, got <-chan struct{}, call func(context.Context) error) {
		t.Helper()
		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		errc := make(chan error, 1)
		go func() { errc <- call(ctx) }()
		<-got
		cancel()
		select {
		case err := <-errc:
			if err != context.Canceled || c.Err() == nil {
				t.Fatalf("err=%v cerr=%v", err, c.Err())
			}
		case <-time.After(5 * time.Second):
			t.Fatal("cancel did not end wait")
		}
	}
	blpop := func(c *Conn) func(context.Context) error {
		return func(ctx context.Context) error { return c.Exec(ctx, Cmd("BLPOP", "q", 0).Blocking()) }
	}

	var hc *hookConn
	c, _ := serve(func(nc net.Conn) net.Conn { hc = &hookConn{Conn: nc, interrupted: make(chan bool, 1)}; return hc },
		5*time.Second, "*2\r\n$1\r\nq", "\r\n$1\r\nv\r\n")
	ctx, cancel := context.WithCancel(bg)
	hc.afterRead = func() { cancel(); <-hc.interrupted }
	if kv, err := c.Strings(ctx, Cmd("BLPOP", "q", 5).Blocking()); err != nil || len(kv) != 2 || kv[1] != "v" || c.Err() != nil {
		t.Fatalf("mid-reply cancel: %q %v cerr=%v", kv, err, c.Err())
	}

	// First byte waits with zero deadline; rest of frame re-arms WithReadTimeout.
	c, _ = serve(func(nc net.Conn) net.Conn { hc = &hookConn{Conn: nc}; return hc },
		time.Second, "*2\r\n$1\r\nq", "\r\n$1\r\nv\r\n")
	start := time.Now()
	cctx, ccancel := context.WithCancel(bg)
	defer ccancel()
	if kv, err := c.Strings(cctx, Cmd("BLPOP", "q", 30).Blocking()); err != nil || len(kv) != 2 || kv[1] != "v" {
		t.Fatalf("Blocking re-arm: %q %v", kv, err)
	}
	if rd := hc.deadlines(); len(rd) != 2 || !rd[0].IsZero() || rd[1].Sub(start) < time.Second || rd[1].Sub(start) > 2*time.Second {
		t.Fatalf("read deadlines=%v", rd)
	}

	cWait, got := serve(func(nc net.Conn) net.Conn { return &hookConn{Conn: nc, noDeadlines: true} }, 0)
	canceled(cWait, got, blpop(cWait))

	cAfter, _ := serve(func(nc net.Conn) net.Conn {
		hc = &hookConn{Conn: nc, noDeadlines: true, closed: make(chan bool, 1)}
		return hc
	}, 0, "*-1\r\n")
	ctx, cancel = context.WithCancel(bg)
	hc.afterRead = func() { cancel(); <-hc.closed }
	if err := blpop(cAfter)(ctx); err != context.Canceled || cAfter.Err() == nil {
		t.Fatalf("after-read noDeadlines: %v cerr=%v", err, cAfter.Err())
	}

	c, _ = serve(nil, 5*time.Second, "+OK\r\n*-1\r\n")
	dctx, dcancel := context.WithTimeout(bg, 2*time.Second)
	defer dcancel()
	mustNoErr(t, c.Pipeline(dctx, func(p Pipeline) error {
		p.Send(Cmd("GET", "k"))
		p.Send(Cmd("BLPOP", "q", 0))
		ok, err1 := p.RecvOK()
		_, err2 := p.RecvStrings()
		if err1 != nil || !ok || err2 != ErrNil {
			return fmt.Errorf("GET=%v/%v BLPOP=%v", ok, err1, err2)
		}
		return nil
	}))
}

func TestOwnCommandsRequireTheirReply(t *testing.T) {
	ctx := context.Background()
	unawaited := []string{"+QUEUED\r\n", ":1\r\n", "$-1\r\n", tstr("OK"), "*1\r\n+OK\r\n"}

	for _, reply := range unawaited {
		cw := newTestConn(reply, 0)
		called := false
		if err := cw.Watch(ctx, []string{"k"}, func(*Conn) error { called = true; return nil }); err != ErrProtocol || called || cw.Err() == nil {
			t.Errorf("WATCH %q: err=%v called=%t closed=%t", reply, err, called, cw.Err() != nil)
		}
		cw.Close()

		cu := newTestConn("+OK\r\n"+reply, 0)
		if err := cu.Watch(ctx, []string{"k"}, func(*Conn) error { return nil }); err != nil || cu.Err() != ErrProtocol {
			t.Errorf("UNWATCH %q: err=%v cerr=%v", reply, err, cu.Err())
		}
		cu.Close()

		cli, _, _ := subServer(t, time.Second, func([]string) string { return reply })
		var errs []error
		for _, err := range cli.Monitor(ctx) {
			errs = append(errs, err)
		}
		if len(errs) != 1 || errs[0] != ErrProtocol || cli.Stats().Open != 0 {
			t.Errorf("MONITOR %q: errs=%v stats=%+v", reply, errs, cli.Stats())
		}
	}

	cwErr := newTestConn("-ERR denied\r\n", 0)
	defer cwErr.Close()
	if err := cwErr.Watch(ctx, []string{"k"}, func(*Conn) error { return nil }); err != RedisError("ERR denied") || cwErr.Err() != nil {
		t.Errorf("WATCH err reply: %v closed=%t", err, cwErr.Err() != nil)
	}

	for _, reply := range append(unawaited, "+OK\r\n") {
		var now time.Duration
		dials := 0
		cli, _ := Open("", WithHealthCheck(time.Second), WithDialer(func(context.Context) (*Conn, error) {
			if dials++; dials == 1 {
				return newTestConn("+OK\r\n"+reply, 0), nil
			}
			return newTestConn("+OK\r\n", 0), nil
		}))
		cli.clock = func() time.Duration { return now }
		mustNoErr(t, cli.Exec(ctx, Cmd("SET", "k", "v")))
		now += 2 * time.Second
		if err := cli.Exec(ctx, Cmd("SET", "k", "v")); err != nil || dials != 2 {
			t.Errorf("health %q: err=%v dials=%d", reply, err, dials)
		}
		cli.Close()
	}
}
