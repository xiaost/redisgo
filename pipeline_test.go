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

func TestConnPipelineRecvAndSkip(t *testing.T) {
	ctx := context.Background()
	resp := "+OK\r\n" +
		"+OK\r\n" +
		"+OK\r\n" +
		tstr("raw") +
		tstr("app") +
		tstr("str") +
		":11\r\n" +
		tstr("12") +
		tstr("1.5") +
		":1\r\n" +
		tcmd(tstr("b0"), "$-1\r\n") +
		tcmd(tstr("s0"), tstr("s1")) +
		tcmd(tstr("f"), tstr("v")) +
		tcmd(tstr("alice"), ":30\r\n", tstr("raw")) +
		"+PONG\r\n"

	c := newTestConn(resp, 0)
	pipe, err := c.Pipeline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for range 15 {
		pipe.Send("X")
	}
	if pipe.Len() != 15 || c.Pending() != 15 {
		t.Fatalf("unexpected pending: pipe=%d conn=%d", pipe.Len(), c.Pending())
	}
	if err := pipe.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := pipe.Skip(2); err != nil {
		t.Fatal(err)
	}
	if ok, err := pipe.RecvOK(); err != nil || !ok {
		t.Fatal(ok, err)
	}
	raw, err := pipe.RecvBytes()
	if err != nil || string(raw) != "raw" {
		t.Fatal(raw, err)
	}
	// Mutating copied RecvBytes must be safe.
	raw[0] = 'R'

	dst := make([]byte, 0, 8)
	dst, err = pipe.RecvAppendBytes(dst)
	if err != nil || string(dst) != "app" {
		t.Fatal(dst, err)
	}
	if v, err := pipe.RecvString(); err != nil || v != "str" {
		t.Fatal(v, err)
	}
	if v, err := pipe.RecvInt(); err != nil || v != 11 {
		t.Fatal(v, err)
	}
	if v, err := pipe.RecvInt64(); err != nil || v != 12 {
		t.Fatal(v, err)
	}
	if v, err := pipe.RecvFloat64(); err != nil || v != 1.5 {
		t.Fatal(v, err)
	}
	if v, err := pipe.RecvBool(); err != nil || !v {
		t.Fatal(v, err)
	}
	bb, err := pipe.RecvBytesSlice()
	if err != nil || len(bb) != 2 || string(bb[0]) != "b0" || bb[1] != nil {
		t.Fatal(bb, err)
	}
	if v, err := pipe.RecvStrings(); err != nil || len(v) != 2 || v[1] != "s1" {
		t.Fatal(v, err)
	}
	if v, err := pipe.RecvStringMap(); err != nil || v["f"] != "v" {
		t.Fatal(v, err)
	}
	var scanName string
	var scanAge int
	var scanRaw []byte
	if err := pipe.RecvScan(&scanName, &scanAge, &scanRaw); err != nil || scanName != "alice" || scanAge != 30 || string(scanRaw) != "raw" {
		t.Fatal(scanName, scanAge, scanRaw, err)
	}
	var pong string
	if err := pipe.RecvReply(func(r *Reply) error {
		var err error
		pong, err = r.String()
		return err
	}); err != nil || pong != "PONG" {
		t.Fatal(pong, err)
	}
	if _, err := pipe.RecvString(); err != ErrNoPending {
		t.Fatalf("expect ErrNoPending, got %v", err)
	}
	if err := pipe.Skip(1); err != ErrNoPending {
		t.Fatalf("expect ErrNoPending on Skip(1), got %v", err)
	}
	if pipe.Len() != 0 || c.Pending() != 0 || pipe.Err() != nil {
		t.Fatalf("unexpected end state: len=%d pd=%d err=%v", pipe.Len(), c.Pending(), pipe.Err())
	}
}

func TestConnPipelineRejectsPendingReplies(t *testing.T) {
	ctx := context.Background()
	c := newTestConn("+OK\r\n", 0)
	if err := c.Send(ctx, "PING"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Pipeline(ctx); err != ErrPending {
		t.Fatalf("expect ErrPending when c.pd > 0, got %v", err)
	}
}

func TestClientPipelineAutoDrainAndErrors(t *testing.T) {
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		resp := "+OK\r\n" +
			"-ERR boom\r\n" +
			":1\r\n" +
			"$-1\r\n" +
			":2\r\n" +
			":3\r\n" +
			"-ERR first\r\n" +
			"+OK\r\n"
		return newTestConn(resp, 0), nil
	}), WithMaxIdle(1), WithMaxActive(1))
	defer cli.Close()
	ctx := context.Background()

	// Fire-and-forget returns first RedisError and keeps conn pooled.
	err := cli.Pipeline(ctx, func(pipe *Pipeline) error {
		pipe.Send("SET", "a", 1)
		pipe.Send("BAD")
		pipe.Send("INCR", "n")
		return nil
	})
	var re RedisError
	if !errors.As(err, &re) || re.Error() != "ERR boom" {
		t.Fatalf("expect first RedisError, got %v", err)
	}
	if st := cli.Stats(); st.Idle != 1 || st.Open != 1 {
		t.Fatalf("conn not returned to pool: %+v", st)
	}

	// Early return on ErrNil AFTER flush auto-drains remaining <= 64 replies and keeps conn pooled!
	err = cli.Pipeline(ctx, func(pipe *Pipeline) error {
		pipe.Send("GET", "missing")
		pipe.Send("INCR", "x")
		pipe.Send("INCR", "y")
		_, err := pipe.RecvString()
		return err // returns ErrNil with 2 unread replies already flushed
	})
	if err != ErrNil {
		t.Fatalf("expect ErrNil, got %v", err)
	}
	if st := cli.Stats(); st.Idle != 1 || st.Open != 1 {
		t.Fatalf("healthy conn should be salvaged by auto-drain on ErrNil: %+v", st)
	}

	// Stream stays perfectly aligned after auto-drain.
	err = cli.Pipeline(ctx, func(pipe *Pipeline) error {
		pipe.Send("BAD2")
		pipe.Send("PING")
		if _, err := pipe.RecvString(); err == nil || err.Error() != "ERR first" {
			t.Fatalf("expect ERR first, got %v", err)
		}
		if s, err := pipe.RecvString(); err != nil || s != "OK" {
			t.Fatalf("expect OK, got %q %v", s, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if st := cli.Stats(); st.Idle != 1 {
		t.Fatalf("conn not pooled: %+v", st)
	}
}

func TestClientPipelineEarlyAbortBeforeFlushDoesNotSend(t *testing.T) {
	sc := &scriptedConn{}
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return NewConn(sc, WithReadTimeout(0), WithWriteTimeout(0))
	}), WithMaxIdle(1), WithMaxActive(1))
	defer cli.Close()
	ctx := context.Background()

	abortErr := errors.New("abort before flush")
	err := cli.Pipeline(ctx, func(pipe *Pipeline) error {
		pipe.Send("DECRBY", "acct:a", 100)
		return abortErr // never flushed!
	})
	if err != abortErr {
		t.Fatalf("expect abortErr, got %v", err)
	}
	if sc.written.Len() != 0 {
		t.Fatalf("aborted unflushed pipeline MUST NOT flush commands on Close: wrote %q", sc.written.String())
	}
	if !sc.closed {
		t.Fatal("conn with buffered unsent commands should be closed")
	}
	if st := cli.Stats(); st.Open != 0 || st.Idle != 0 {
		t.Fatalf("slot leaked: %+v", st)
	}
}

func TestClientPipelineAutoDrainCap(t *testing.T) {
	// More than maxAutoDrain (64) unread replies on early error must close conn instead of draining all.
	const total = maxAutoDrain + 10
	resp := "$-1\r\n" + strings.Repeat(":1\r\n", total-1)
	cc := &chunkConn{data: []byte(resp)}
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return NewConn(cc, WithReadTimeout(0), WithWriteTimeout(0))
	}), WithMaxIdle(1), WithMaxActive(1))
	defer cli.Close()

	err := cli.Pipeline(context.Background(), func(pipe *Pipeline) error {
		for range total {
			pipe.Send("GET", "k")
		}
		_, err := pipe.RecvString()
		return err
	})
	if err != ErrNil {
		t.Fatalf("expect ErrNil, got %v", err)
	}
	if !cc.closed || cli.Stats().Open != 0 {
		t.Fatalf("expected conn closed when unread > maxAutoDrain, closed=%v stats=%+v", cc.closed, cli.Stats())
	}
}

func TestPipelineErrReflectsConnErr(t *testing.T) {
	c := newTestConn("", 0)
	pipe, err := c.Pipeline(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	pipe.Send("PING")
	if _, err := pipe.RecvString(); err != io.EOF {
		t.Fatalf("expect io.EOF, got %v", err)
	}
	if pipe.Err() != io.EOF {
		t.Fatalf("Pipeline.Err() should reflect conn fatal error, got %v", pipe.Err())
	}
}

func TestClientPipelineNoAllocAndBufferReuse(t *testing.T) {
	var firstConn *Conn
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		c, err := NewConn(&FakeConn{reply: []byte("+OK\r\n:42\r\n")}, WithReadTimeout(0), WithWriteTimeout(0))
		firstConn = c
		return c, err
	}), WithMaxIdle(1))
	defer cli.Close()
	ctx := context.Background()

	// Warm up one conn without consuming from the 2-reply FakeConn cycle.
	if err := cli.WithConn(ctx, func(c *Conn) error { return nil }); err != nil {
		t.Fatal(err)
	}
	buf := &firstConn.br.b[0]

	allocs := testing.AllocsPerRun(200, func() {
		err := cli.Pipeline(ctx, func(pipe *Pipeline) error {
			pipe.Send("SET", "k", "v")
			pipe.Send("INCR", "n")
			if err := pipe.Skip(1); err != nil {
				return err
			}
			if n, err := pipe.RecvInt64(); err != nil || n != 42 {
				return err
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("expect 0 allocs in Client.Pipeline, got %v", allocs)
	}
	if &firstConn.br.b[0] != buf {
		t.Fatal("Client.Pipeline replaced read buffer instead of reusing it")
	}
}

func TestClientPipelinePanicAndTimeout(t *testing.T) {
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		client, server := net.Pipe()
		go io.Copy(io.Discard, server)
		return NewConn(client)
	}), WithMaxActive(1), WithMaxIdle(1))
	defer cli.Close()
	ctx := context.Background()

	func() {
		defer func() { _ = recover() }()
		_ = cli.Pipeline(ctx, func(pipe *Pipeline) error {
			pipe.Send("SET", "k", "v")
			panic("boom")
		})
	}()
	if st := cli.Stats(); st.Open != 0 || st.Idle != 0 {
		t.Fatalf("panic leaked conn: %+v", st)
	}

	tctx, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancel()
	err := cli.Pipeline(tctx, func(pipe *Pipeline) error {
		pipe.Send("BLPOP", "k", 0)
		return nil
	})
	if err != context.DeadlineExceeded {
		t.Fatalf("expect DeadlineExceeded, got %v", err)
	}
	if st := cli.Stats(); st.Open != 0 {
		t.Fatalf("timeout leaked conn: %+v", st)
	}
}

func TestPipelineNilAndZeroValue(t *testing.T) {
	var nilPipe *Pipeline
	var x int
	nilPipe.Send("PING")
	if nilPipe.Err() != ErrClosed || nilPipe.Len() != 0 ||
		nilPipe.Flush() != ErrClosed || nilPipe.Drain() != ErrClosed ||
		nilPipe.Skip(1) != ErrClosed || nilPipe.RecvScan(&x) != ErrClosed {
		t.Fatal("nil *Pipeline did not behave safely")
	}

	var zeroPipe Pipeline
	if zeroPipe.Err() != ErrClosed || zeroPipe.Len() != 0 ||
		zeroPipe.Flush() != ErrClosed || zeroPipe.Drain() != ErrClosed ||
		zeroPipe.Skip(1) != ErrClosed || zeroPipe.RecvScan(&x) != ErrClosed {
		t.Fatal("zero Pipeline before Send did not return ErrClosed")
	}
}

func TestClientPipelineRecvScanNoAlloc(t *testing.T) {
	reply := tcmd(":42\r\n", tstr("1.5"), ":1\r\n", "+OK\r\n", "$1\r\nx\r\n", "$-1\r\n", tstr("token"), "$0\r\n\r\n")
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return NewConn(&FakeConn{reply: []byte(reply)}, WithReadTimeout(0), WithWriteTimeout(0))
	}))
	defer cli.Close()
	ctx := context.Background()
	raw := make([]byte, 0, 16)
	var optEmpty Optional[[]byte]
	optEmpty.Value = make([]byte, 0, 8)

	allocs := testing.AllocsPerRun(200, func() {
		var (
			n    int64
			f    float64
			b    bool
			ok   string
			one  string
			miss Optional[int64]
		)
		err := cli.Pipeline(ctx, func(pipe *Pipeline) error {
			pipe.Send("HMGET", "k", "n", "f", "b", "ok", "one", "miss", "raw", "empty")
			return pipe.RecvScan(&n, &f, &b, &ok, &one, &miss, &raw, &optEmpty)
		})
		if err != nil || n != 42 || f != 1.5 || !b || ok != "OK" || one != "x" || miss.Valid || string(raw) != "token" || !optEmpty.Valid || len(optEmpty.Value) != 0 {
			t.Fatalf("unexpected scan: n=%d f=%v b=%v ok=%q one=%q miss=%+v raw=%q opt=%+v err=%v", n, f, b, ok, one, miss, raw, optEmpty, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("expect 0 allocs in Pipeline.RecvScan with Optional, got %v", allocs)
	}
}

func TestPipelineCanceledCtxPreservesLenAndPanicRestoresScope(t *testing.T) {
	// Canceled ctx before Recv must not decrement pipe.Len().
	c := newTestConn(tstr("a")+tstr("b"), 0)
	ctx, cancel := context.WithCancel(context.Background())
	pipe, err := c.Pipeline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pipe.Send("GET", "a")
	pipe.Send("GET", "b")
	if pipe.Len() != 2 {
		t.Fatalf("expect len 2, got %d", pipe.Len())
	}
	cancel()
	if _, err := pipe.RecvString(); err != context.Canceled {
		t.Fatalf("expect context.Canceled, got %v", err)
	}
	if pipe.Len() != 2 {
		t.Fatalf("expect pipe.Len() preserved as 2 after canceled Recv, got %d", pipe.Len())
	}

	// Panic inside Pipeline.RecvReply restores br.hasLimit and allows reading next reply.
	c2 := newTestConn(tstr("first")+tstr("second"), 0)
	dctx, dcancel := context.WithTimeout(context.Background(), time.Hour)
	defer dcancel()
	pipe2, err := c2.Pipeline(dctx)
	if err != nil {
		t.Fatal(err)
	}
	pipe2.Send("GET", "k1")
	pipe2.Send("GET", "k2")
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_ = pipe2.RecvReply(func(r *Reply) error {
			panic("boom-pipe")
		})
	}()
	if recovered != "boom-pipe" {
		t.Fatalf("expect panic boom-pipe, got %v", recovered)
	}
	if c2.br.hasLimit {
		t.Fatal("Pipeline.RecvReply panic leaked br.hasLimit")
	}
	s, err := pipe2.RecvString()
	if err != nil || s != "second" {
		t.Fatalf("expect second reply after panic recovery, got %q err=%v", s, err)
	}
}

func TestPipelineRejectsPushCommands(t *testing.T) {
	ctx := context.Background()
	// A SUBSCRIBE to two channels gets two replies, which would leave the
	// Pipeline one reply short for every command after it.
	for _, cmd := range []string{"SUBSCRIBE", "psubscribe", "MONITOR"} {
		c, err := NewConn(&FakeConn{reply: []byte("+PONG\r\n")}, WithTimeout(0))
		if err != nil {
			t.Fatal(err)
		}
		p, err := c.Pipeline(ctx)
		if err != nil {
			t.Fatal(err)
		}
		p.Send(cmd, "a", "b")
		p.Send("PING")
		if err := p.Err(); err != ErrPushMode {
			t.Fatalf("%s: expect ErrPushMode, got %v", cmd, err)
		}
		if p.Len() != 0 || c.Pending() != 0 || c.state != 0 {
			t.Fatalf("%s: expect nothing sent, len=%d pending=%d state=%d", cmd, p.Len(), c.Pending(), c.state)
		}
		c.Close()
	}
}
