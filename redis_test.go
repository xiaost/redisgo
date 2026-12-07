package redisgo

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRedis(t *testing.T) {
	ctx := context.Background()
	conn, err := Dial(ctx, "127.0.0.1:6379")
	if err != nil {
		t.Skip("redis not available:", err)
	}
	defer conn.Close()

	if err := conn.Exec(ctx, "SET", "mykey", "myvalue", "PX", 50); err != nil {
		t.Fatal(err)
	}
	b, err := conn.Bytes(ctx, "GET", "mykey")
	if err != nil || string(b) != "myvalue" {
		t.Fatal(string(b), err)
	}
	bb, err := conn.BytesSlice(ctx, "MGET", "mykey", "notexistskey")
	if err != nil || len(bb) != 2 || string(bb[0]) != "myvalue" || bb[1] != nil {
		t.Fatal(bb, err)
	}
	time.Sleep(55 * time.Millisecond)
	if _, err := conn.String(ctx, "GET", "mykey"); err != ErrNil {
		t.Fatalf("expect ErrNil, got %v", err)
	}
	_, err = conn.Bytes(ctx, "XXX", "mykey")
	var re RedisError
	if !errors.As(err, &re) {
		t.Fatalf("expect RedisError, got %v", err)
	}
	const prefix = "redisgo:ci:"
	_ = conn.Exec(ctx, "DEL", prefix+"ok", prefix+"num", prefix+"hash", prefix+"scan1", prefix+"scan2")
	if ok, err := conn.OK(ctx, "SET", prefix+"ok", "1", "NX", "EX", 10); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err := conn.OK(ctx, "SET", prefix+"ok", "2", "NX", "EX", 10); err != nil || ok {
		t.Fatal(ok, err)
	}
	if n, err := conn.Int64(ctx, "INCRBY", prefix+"num", 5); err != nil || n != 5 {
		t.Fatal(n, err)
	}
	if f, err := conn.Float64(ctx, "INCRBYFLOAT", prefix+"num", 0.5); err != nil || f != 5.5 {
		t.Fatal(f, err)
	}
	if exists, err := conn.Bool(ctx, "EXISTS", prefix+"num"); err != nil || !exists {
		t.Fatal(exists, err)
	}
	if err := conn.Exec(ctx, "HSET", prefix+"hash", map[string]any{"a": "1", "b": 2}); err != nil {
		t.Fatal(err)
	}
	if m, err := conn.StringMap(ctx, "HGETALL", prefix+"hash"); err != nil || m["a"] != "1" || m["b"] != "2" {
		t.Fatal(m, err)
	}
	if err := conn.Exec(ctx, "MSET", map[string]string{prefix + "scan1": "1", prefix + "scan2": "2"}); err != nil {
		t.Fatal(err)
	}
	var scanned []string
	for k, err := range conn.ScanKeys(ctx, WithMatch(prefix+"scan*"), WithCount(10)) {
		if err != nil {
			t.Fatal(err)
		}
		scanned = append(scanned, k)
	}
	if len(scanned) != 2 {
		t.Fatalf("expect 2 scanned keys, got %v", scanned)
	}
	sc := NewScript("return redis.call('GET', KEYS[1])")
	var scVal float64
	if err := conn.Scan(ctx, sc.Cmd([]string{prefix + "num"}), &scVal); err != nil || scVal != 5.5 {
		t.Fatal(scVal, err)
	}
	_ = conn.Exec(ctx, "DEL", prefix+"ok", prefix+"num", prefix+"hash", prefix+"scan1", prefix+"scan2")
}

type FakeConn struct {
	reply  []byte
	r      int
	closed bool
}

func (c *FakeConn) Read(b []byte) (int, error) {
	if c.closed {
		return 0, ErrClosed
	}
	if len(c.reply) == 0 {
		return 0, io.EOF
	}
	if c.r >= len(c.reply) {
		c.r = 0
	}
	n := copy(b, c.reply[c.r:])
	c.r += n
	return n, nil
}

type noaddr struct{}

func (noaddr) Network() string { return "noaddr" }
func (noaddr) String() string  { return "noaddr" }

func (c *FakeConn) Write(b []byte) (int, error)      { return len(b), nil }
func (c *FakeConn) Close() error                     { c.closed = true; return nil }
func (c *FakeConn) LocalAddr() net.Addr              { return noaddr{} }
func (c *FakeConn) RemoteAddr() net.Addr             { return noaddr{} }
func (c *FakeConn) SetDeadline(time.Time) error      { return nil }
func (c *FakeConn) SetReadDeadline(time.Time) error  { return nil }
func (c *FakeConn) SetWriteDeadline(time.Time) error { return nil }

type failConn struct{ FakeConn }

func (c *failConn) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func TestFlushErrorIsFatalAndCloseIdempotent(t *testing.T) {
	ctx := context.Background()
	c, _ := NewConn(&failConn{}, WithReadTimeout(0), WithWriteTimeout(0))
	if err := c.Send(ctx, "PING"); err != nil {
		t.Fatal(err)
	}
	err := c.Flush(ctx)
	if err == nil || err.Error() != "write failed" {
		t.Fatal(err)
	}
	if c.Err() != err || !c.closed {
		t.Fatalf("Flush error not recorded: err=%v closed=%v", c.Err(), c.closed)
	}
	if err := c.Send(ctx, "PING"); err != c.Err() {
		t.Fatal(err)
	}
	if err := c.Flush(ctx); err != c.Err() {
		t.Fatal(err)
	}
	// Idempotent Close returns nil even after fatal error.
	if err := c.Close(); err != nil {
		t.Fatalf("expect nil from Close on already-closed conn, got %v", err)
	}
}

func TestCloseDoesNotFlush(t *testing.T) {
	ctx := context.Background()
	sink := new(bytes.Buffer)
	fc := &FakeConn{}
	c, _ := NewConn(fc, WithReadTimeout(0), WithWriteTimeout(0))
	c.bw.Reset(sink)
	if err := c.Send(ctx, "DEL", "important"); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if sink.Len() != 0 {
		t.Fatalf("Close MUST NOT flush buffered commands: wrote %q", sink.String())
	}
	if !fc.closed {
		t.Fatal("Close did not close underlying net.Conn")
	}
	// Second Close is a no-op returning nil.
	if err := c.Close(); err != nil {
		t.Fatalf("second Close expect nil, got %v", err)
	}
	if err := c.Send(ctx, "PING"); err != ErrClosed {
		t.Fatalf("Send after Close expect ErrClosed, got %v", err)
	}
	if c.NetConn() != fc {
		t.Fatal("NetConn mismatch")
	}
	var nilConn *Conn
	if nilConn.NetConn() != nil || nilConn.Close() != nil || nilConn.Err() != ErrClosed {
		t.Fatal("nil Conn behavior mismatch")
	}
}

func TestConnPendingRejectsSyncCommands(t *testing.T) {
	ctx := context.Background()
	c := newTestConn("+OK\r\n+PONG\r\n", 0)
	if err := c.Send(ctx, "PING"); err != nil {
		t.Fatal(err)
	}
	if err := c.Exec(ctx, "PING"); err != ErrPending {
		t.Fatalf("Exec with c.pd>0 expect ErrPending, got %v", err)
	}
	if _, err := c.String(ctx, "PING"); err != ErrPending {
		t.Fatalf("String with c.pd>0 expect ErrPending, got %v", err)
	}
	if err := c.Tx(ctx, func(tx *Tx) error { return nil }); err != ErrPending {
		t.Fatalf("Tx with c.pd>0 expect ErrPending, got %v", err)
	}
	// Reading the pending reply via RecvReply restores sync usage.
	if err := c.RecvReply(ctx, func(r *Reply) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if s, err := c.String(ctx, "PING"); err != nil || s != "PONG" {
		t.Fatalf("after draining pending: %q %v", s, err)
	}
}

func TestConnRecvReplyContextCancel(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	c, err := NewConn(client, WithReadTimeout(0), WithWriteTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	err = c.RecvReply(ctx, func(r *Reply) error {
		t.Fatal("should not invoke callback on canceled read")
		return nil
	})
	if err != context.Canceled {
		t.Fatalf("expect context.Canceled, got %v", err)
	}
}

func TestConnExecNilAndAppendBytesNoAlloc(t *testing.T) {
	ctx := context.Background()
	// Exec ignores nil reply ($-1 / *-1).
	cNil := newTestConn("$-1\r\n*-1\r\n", 0)
	if err := cNil.Exec(ctx, "GET", "missing"); err != nil {
		t.Fatalf("Exec on $-1 expect nil, got %v", err)
	}
	if err := cNil.Exec(ctx, "EXEC"); err != nil {
		t.Fatalf("Exec on *-1 expect nil, got %v", err)
	}

	// AppendBytes achieves 0 allocs with reused dst.
	c, _ := NewConn(&FakeConn{reply: []byte(tstr("hello-world"))}, WithReadTimeout(0), WithWriteTimeout(0))
	dst := make([]byte, 0, 32)
	allocs := testing.AllocsPerRun(200, func() {
		var err error
		dst, err = c.AppendBytes(ctx, dst[:0], "GET", "k")
		if err != nil || string(dst) != "hello-world" {
			t.Fatal(string(dst), err)
		}
	})
	if allocs != 0 {
		t.Fatalf("AppendBytes reused dst expect 0 allocs, got %v", allocs)
	}

	// Bytes returns safe independent copy (mutating does not corrupt subsequent reads).
	b1, err := c.Bytes(ctx, "GET", "k")
	if err != nil || string(b1) != "hello-world" {
		t.Fatal(string(b1), err)
	}
	b1[0] = 'X'
	b2, err := c.Bytes(ctx, "GET", "k")
	if err != nil || string(b2) != "hello-world" {
		t.Fatalf("Bytes aliased buffer: b2=%q", b2)
	}
}

func TestConnScanIteratorsAndOptions(t *testing.T) {
	ctx := context.Background()
	// ScanKeys with Match, Count, Type.
	sc := &scriptedConn{chunkConn: chunkConn{data: []byte(
		tcmd(tstr("10"), tcmd(tstr("k1"), tstr("k2"))) +
			tcmd(tstr("0"), tcmd(tstr("k3"))),
	)}}
	c, _ := NewConn(sc, WithReadTimeout(0), WithWriteTimeout(0))
	var keys []string
	for k, err := range c.ScanKeys(ctx, WithMatch("k*"), WithCount(50), WithType("string")) {
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	if len(keys) != 3 || keys[0] != "k1" || keys[2] != "k3" {
		t.Fatalf("ScanKeys got %v", keys)
	}
	if !strings.Contains(sc.written.String(), tstr("TYPE")+tstr("string")) {
		t.Fatalf("ScanKeys did not send TYPE: %q", sc.written.String())
	}

	// SScan, HScan, ZScan.
	cS := newTestConn(tcmd(tstr("0"), tcmd(tstr("m1"), tstr("m2"))), 0)
	var members []string
	for m, err := range cS.SScan(ctx, "myset", WithMatch("m*")) {
		if err != nil {
			t.Fatal(err)
		}
		members = append(members, m)
	}
	if len(members) != 2 || members[1] != "m2" {
		t.Fatalf("SScan got %v", members)
	}
	// WithType rejected on SScan/HScan/ZScan.
	for _, err := range cS.SScan(ctx, "myset", WithType("set")) {
		if err == nil {
			t.Fatal("expect error when WithType passed to SScan")
		}
	}

	cH := newTestConn(tcmd(tstr("0"), tcmd(tstr("f1"), tstr("v1"), tstr("f2"), tstr("v2"))), 0)
	var fvs []FieldValue
	for fv, err := range cH.HScan(ctx, "myhash", WithCount(10)) {
		if err != nil {
			t.Fatal(err)
		}
		fvs = append(fvs, fv)
	}
	if len(fvs) != 2 || fvs[0] != (FieldValue{"f1", "v1"}) || fvs[1] != (FieldValue{"f2", "v2"}) {
		t.Fatalf("HScan got %+v", fvs)
	}

	cZ := newTestConn(tcmd(tstr("0"), tcmd(tstr("u1"), tstr("1.5"), tstr("u2"), tstr("-2.25"))), 0)
	var zms []ZMember
	for zm, err := range cZ.ZScan(ctx, "myzset") {
		if err != nil {
			t.Fatal(err)
		}
		zms = append(zms, zm)
	}
	if len(zms) != 2 || zms[0] != (ZMember{"u1", 1.5}) || zms[1] != (ZMember{"u2", -2.25}) {
		t.Fatalf("ZScan got %+v", zms)
	}
}

type deadlineConn struct {
	chunkConn
	rd, wd int
}

func (c *deadlineConn) SetReadDeadline(time.Time) error  { c.rd++; return nil }
func (c *deadlineConn) SetWriteDeadline(time.Time) error { c.wd++; return nil }

func TestDeadlinesOnlyWhenTouchingNetwork(t *testing.T) {
	ctx := context.Background()
	dc := &deadlineConn{chunkConn: chunkConn{data: []byte(strings.Repeat("+OK\r\n", 10))}}
	c, _ := NewConn(dc, WithReadTimeout(time.Second), WithWriteTimeout(time.Second))
	for range 10 {
		if err := c.Send(ctx, "SET", "k", "v"); err != nil {
			t.Fatal(err)
		}
	}
	if dc.wd != 0 {
		t.Fatalf("expect no write deadline while buffering, got %d", dc.wd)
	}
	for range 10 {
		if err := c.RecvReply(ctx, func(r *Reply) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if dc.wd != 1 || dc.rd != 1 {
		t.Fatalf("expect 1 write and 1 read deadline, got %d and %d", dc.wd, dc.rd)
	}

	dc2 := &deadlineConn{chunkConn: chunkConn{data: []byte(strings.Repeat("+OK\r\n", 10)), chunk: 5}}
	c2, _ := NewConn(dc2, WithReadTimeout(time.Second), WithWriteTimeout(time.Second))
	for range 10 {
		if err := c2.Exec(ctx, "SET", "k", "v"); err != nil {
			t.Fatal(err)
		}
	}
	if dc2.rd != 10 {
		t.Fatalf("expect 10 read deadlines, got %d", dc2.rd)
	}
}

func TestSessionStateTrackingAndNthArgSync(t *testing.T) {
	ctx := context.Background()
	// Push mode rejects sync commands with ErrPushMode.
	c := newTestConn("+OK\r\n", 0)
	if err := c.Exec(ctx, "SUBSCRIBE", "ch"); err != ErrPushMode {
		t.Fatalf("expect ErrPushMode, got %v", err)
	}
	// CLIENT REPLY OFF rejected with ErrClientReply.
	if err := c.Exec(ctx, "CLIENT", "REPLY", "OFF"); err != ErrClientReply {
		t.Fatalf("expect ErrClientReply, got %v", err)
	}
	// CLIENT REPLY ON allowed and does not mark stateChanged.
	if err := c.Exec(ctx, "CLIENT", "REPLY", "ON"); err != nil || c.state != 0 {
		t.Fatalf("CLIENT REPLY ON: err=%v state=%d", err, c.state)
	}
	// nthArgAt correctly counts new slice/map arg types.
	if sub, ok := nthArg([]any{[]bool{true}, "REPLY", "OFF"}, 1); !ok || sub != "REPLY" {
		t.Fatalf("nthArg after []bool: %q %v", sub, ok)
	}
	if sub, ok := nthArg([]any{map[string]int64{"a": 1}, "DEBUG"}, 2); !ok || sub != "DEBUG" {
		t.Fatalf("nthArg after map[string]int64: %q %v", sub, ok)
	}
}

type cancelBeforeArmConn struct {
	net.Conn
	once      sync.Once
	cancel    context.CancelFunc
	cancelSet chan struct{}
}

func (c *cancelBeforeArmConn) SetReadDeadline(t time.Time) error {
	if t.Equal(time.Unix(1, 0)) {
		err := c.Conn.SetReadDeadline(t)
		select {
		case <-c.cancelSet:
		default:
			close(c.cancelSet)
		}
		return err
	}
	c.once.Do(func() {
		// Force context.AfterFunc to run SetReadDeadline(time.Unix(1, 0))
		// BEFORE arm() applies the normal future read timeout.
		c.cancel()
		<-c.cancelSet
	})
	return c.Conn.SetReadDeadline(t)
}

func TestRecvReplyCancelBeforeArm(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	go io.Copy(io.Discard, server)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hc := &cancelBeforeArmConn{
		Conn:      client,
		cancel:    cancel,
		cancelSet: make(chan struct{}),
	}
	c, err := NewConn(hc, WithReadTimeout(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	start := time.Now()
	err = c.RecvReply(ctx, func(r *Reply) error {
		t.Fatal("fn should not be called")
		return nil
	})
	if err != context.Canceled {
		t.Fatalf("expect context.Canceled, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("RecvReply hung for %v instead of canceling immediately", elapsed)
	}
}

func TestConnCallbackPanicRestoresState(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()

	// Conn.WithReply panic recovery restores br.hasLimit and keeps conn usable.
	c := newTestConn(tstr("first")+tstr("second")+tstr("third"), 0)
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_ = c.WithReply(ctx, Cmd("GET", "k1"), func(r *Reply) error {
			panic("boom-withreply")
		})
	}()
	if recovered != "boom-withreply" {
		t.Fatalf("expect panic boom-withreply, got %v", recovered)
	}
	if c.br.hasLimit {
		t.Fatal("WithReply panic leaked br.hasLimit")
	}
	s, err := c.String(context.Background(), "GET", "k2")
	if err != nil || s != "second" {
		t.Fatalf("conn unusable after WithReply panic: s=%q err=%v", s, err)
	}
	// Error returned by fn (not from I/O) is preserved even under a deadline ctx.
	if err := c.WithReply(ctx, Cmd("GET", "k3"), func(r *Reply) error {
		return os.ErrDeadlineExceeded
	}); err != os.ErrDeadlineExceeded {
		t.Fatalf("expect fn error preserved, got %v", err)
	}

	// Conn.RecvReply panic recovery restores br.hasLimit and keeps conn usable.
	c2 := newTestConn(tstr("m1")+tstr("m2"), 0)
	recovered = nil
	func() {
		defer func() { recovered = recover() }()
		_ = c2.RecvReply(ctx, func(r *Reply) error {
			panic("boom-recvreply")
		})
	}()
	if recovered != "boom-recvreply" {
		t.Fatalf("expect panic boom-recvreply, got %v", recovered)
	}
	if c2.br.hasLimit {
		t.Fatal("RecvReply panic leaked br.hasLimit")
	}
	var got string
	if err := c2.RecvReply(context.Background(), func(r *Reply) error {
		var err error
		got, err = r.String()
		return err
	}); err != nil || got != "m2" {
		t.Fatalf("conn unusable after RecvReply panic: got=%q err=%v", got, err)
	}
}

func TestLargeBulkDirectRead(t *testing.T) {
	ctx := context.Background()
	payload := strings.Repeat("0123456789abcdef", 8<<10) // 128 KB (> maxReuseBuf)
	bulk := tstr(payload)

	// 1. Conn.Bytes / Conn.String / Conn.AppendBytes read directly without growing c.br.b.
	c := newTestConn(bulk+bulk+bulk+"+PONG\r\n", 137) // odd chunk size exercises buffered prefix + readFull + split CRLF
	b, err := c.Bytes(ctx, "GET", "big1")
	if err != nil || string(b) != payload {
		t.Fatalf("Bytes large: len=%d err=%v", len(b), err)
	}
	if len(c.br.b) != c.br.sz {
		t.Fatalf("read buffer grew to %d on direct Bytes read", len(c.br.b))
	}
	s, err := c.String(ctx, "GET", "big2")
	if err != nil || s != payload {
		t.Fatalf("String large: len=%d err=%v", len(s), err)
	}
	if len(c.br.b) != c.br.sz {
		t.Fatalf("read buffer grew to %d on direct String read", len(c.br.b))
	}
	dst := append(make([]byte, 0, 4+len(payload)), "pre:"...)
	dst, err = c.AppendBytes(ctx, dst, "GET", "big3")
	if err != nil || string(dst) != "pre:"+payload {
		t.Fatalf("AppendBytes large: len=%d err=%v", len(dst), err)
	}
	if pong, err := c.String(ctx, "PING"); err != nil || pong != "PONG" {
		t.Fatalf("trailing PING after large reads: %q %v", pong, err)
	}

	// 2. AppendBytes large achieves 0 allocs with pre-allocated destination.
	cAlloc, err := NewConn(&FakeConn{reply: []byte(bulk)}, WithReadTimeout(0), WithWriteTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	defer cAlloc.Close()
	buf := make([]byte, 0, len(payload))
	allocs := testing.AllocsPerRun(50, func() {
		var err error
		buf, err = cAlloc.AppendBytes(ctx, buf[:0], "GET", "big")
		if err != nil || len(buf) != len(payload) {
			t.Fatal(len(buf), err)
		}
	})
	if allocs != 0 {
		t.Fatalf("AppendBytes 128KB expect 0 allocs, got %v", allocs)
	}

	// 3. Pipeline RecvBytes / RecvString / RecvAppendBytes work with large payloads.
	cPipe := newTestConn(bulk+bulk+bulk+"+OK\r\n", 509)
	pipe, err := cPipe.Pipeline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pipe.Send("GET", "a")
	pipe.Send("GET", "b")
	pipe.Send("GET", "c")
	pipe.Send("SET", "d", "1")
	if pb, err := pipe.RecvBytes(); err != nil || string(pb) != payload {
		t.Fatalf("pipe RecvBytes: len=%d err=%v", len(pb), err)
	}
	if ps, err := pipe.RecvString(); err != nil || ps != payload {
		t.Fatalf("pipe RecvString: len=%d err=%v", len(ps), err)
	}
	if pa, err := pipe.RecvAppendBytes(buf[:0]); err != nil || string(pa) != payload {
		t.Fatalf("pipe RecvAppendBytes: len=%d err=%v", len(pa), err)
	}
	if ok, err := pipe.RecvOK(); err != nil || !ok {
		t.Fatalf("pipe trailing RecvOK: %v %v", ok, err)
	}

	// 4. Truncated EOF mid-body preserves dst prefix and marks conn failed.
	cEOF := newTestConn(bulk[:len(bulk)-100], 0)
	prefix := []byte("keep")
	gotEOF, err := cEOF.AppendBytes(ctx, prefix, "GET", "trunc")
	if err != io.EOF || string(gotEOF) != "keep" || cEOF.Err() != io.EOF {
		t.Fatalf("truncated large bulk: got=%q err=%v cerr=%v", gotEOF, err, cEOF.Err())
	}

	// 5. Malformed trailing CRLF returns ErrProtocol and preserves dst prefix.
	badCRLF := bulk[:len(bulk)-2] + "XX"
	cBad := newTestConn(badCRLF, 0)
	gotBad, err := cBad.AppendBytes(ctx, prefix, "GET", "badcrlf")
	if err != ErrProtocol || string(gotBad) != "keep" || cBad.Err() != ErrProtocol {
		t.Fatalf("bad CRLF large bulk: got=%q err=%v cerr=%v", gotBad, err, cBad.Err())
	}
}

func TestReplyCallbackRejectsReentrantReads(t *testing.T) {
	ctx := context.Background()
	c, err := NewConn(&FakeConn{reply: []byte("$1\r\na\r\n")}, WithTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Reading another reply inside the callback would reset r and reuse the
	// buffer raw aliases, so every such call is rejected before sending.
	err = c.WithReply(ctx, Cmd("GET", "k"), func(r *Reply) error {
		raw, err := r.RawBytes()
		if err != nil {
			return err
		}
		calls := map[string]func() error{
			"String":    func() error { _, err := c.String(ctx, "GET", "k"); return err },
			"Exec":      func() error { return c.Exec(ctx, "PING") },
			"WithReply": func() error { return c.WithReply(ctx, Cmd("GET", "k"), func(*Reply) error { return nil }) },
			"RecvReply": func() error { return c.RecvReply(ctx, func(*Reply) error { return nil }) },
			"Pipeline":  func() error { _, err := c.Pipeline(ctx); return err },
			"Tx":        func() error { return c.Tx(ctx, func(*Tx) error { return nil }) },
		}
		for name, call := range calls {
			if err := call(); err != ErrPending {
				t.Errorf("%s inside callback: expect ErrPending, got %v", name, err)
			}
		}
		if s, err := r.String(); err != nil || s != "a" || string(raw) != "a" || c.Pending() != 0 {
			t.Errorf("reply changed inside callback: %q %q err=%v pending=%d", s, raw, err, c.Pending())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if s, err := c.String(ctx, "GET", "k"); err != nil || s != "a" {
		t.Fatalf("after callback: %q, %v", s, err)
	}

	// The other entry points with a callback hold the reply the same way.
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	inside := func(name string) func(r *Reply) error {
		return func(r *Reply) error {
			if err := c.Exec(ctx, "PING"); err != ErrPending {
				t.Errorf("Exec inside %s: expect ErrPending, got %v", name, err)
			}
			if err := c.RecvReply(ctx, func(*Reply) error { return nil }); err != ErrPending {
				t.Errorf("RecvReply inside %s: expect ErrPending, got %v", name, err)
			}
			if raw, err := r.RawBytes(); err != nil || string(raw) != "a" {
				t.Errorf("reply changed inside %s: %q, %v", name, raw, err)
			}
			return nil
		}
	}
	if err := c.WithReply(cctx, Cmd("GET", "k"), inside("WithReply with a cancelable ctx")); err != nil {
		t.Fatal(err)
	}
	if err := c.Send(ctx, "GET", "k"); err != nil {
		t.Fatal(err)
	}
	if err := c.RecvReply(ctx, inside("RecvReply")); err != nil {
		t.Fatal(err)
	}
	if err := c.Send(ctx, "GET", "k"); err != nil {
		t.Fatal(err)
	}
	if err := c.RecvReply(cctx, inside("RecvReply with a cancelable ctx")); err != nil {
		t.Fatal(err)
	}

	// A panic in the callback ends it too.
	func() {
		defer func() { _ = recover() }()
		_ = c.WithReply(ctx, Cmd("GET", "k"), func(*Reply) error { panic("boom") })
	}()
	if s, err := c.String(ctx, "GET", "k"); err != nil || s != "a" {
		t.Fatalf("after panic: %q, %v", s, err)
	}

	// Pipeline and Tx callbacks are covered alike.
	p, err := c.Pipeline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p.Send("GET", "k")
	p.Send("GET", "k")
	err = p.RecvReply(func(r *Reply) error {
		if _, err := p.RecvString(); err != ErrPending {
			t.Errorf("RecvString inside callback: expect ErrPending, got %v", err)
		}
		if err := p.Skip(1); err != ErrPending {
			t.Errorf("Skip inside callback: expect ErrPending, got %v", err)
		}
		if err := p.Drain(); err != ErrPending {
			t.Errorf("Drain inside callback: expect ErrPending, got %v", err)
		}
		if s, err := r.String(); err != nil || s != "a" || p.Len() != 1 {
			t.Errorf("reply changed inside callback: %q err=%v len=%d", s, err, p.Len())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// With no reply left, the callback still gets ErrPending, not ErrNoPending.
	err = p.RecvReply(func(*Reply) error {
		if _, err := p.RecvString(); err != ErrPending {
			t.Errorf("RecvString inside last callback: expect ErrPending, got %v", err)
		}
		if err := p.Skip(1); err != ErrPending {
			t.Errorf("Skip inside last callback: expect ErrPending, got %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	tc, err := NewConn(&FakeConn{reply: []byte("+OK\r\n+QUEUED\r\n*1\r\n:1\r\n")}, WithTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	defer tc.Close()
	tp, err := tc.Pipeline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = tc.Tx(ctx, func(tx *Tx) error {
		tx.Send("INCR", "k")
		// Only the Tx may use the Conn: it counts the replies it reads.
		if err := tc.Send(ctx, "INCR", "k"); err != ErrPending {
			t.Errorf("Send inside Tx: expect ErrPending, got %v", err)
		}
		if err := tc.RecvReply(ctx, func(*Reply) error { return tx.Exec() }); err != ErrPending {
			t.Errorf("RecvReply inside Tx: expect ErrPending, got %v", err)
		}
		if tp.Send("INCR", "k"); tp.Err() != ErrPending {
			t.Errorf("Pipeline.Send inside Tx: expect ErrPending, got %v", tp.Err())
		}
		if err := tc.Flush(ctx); err != ErrPending {
			t.Errorf("Flush inside Tx: expect ErrPending, got %v", err)
		}
		if tx.Len() != 1 || tc.Pending() != 2 || tc.writes != 0 {
			t.Errorf("expect MULTI and one command unsent, len=%d pending=%d writes=%d", tx.Len(), tc.Pending(), tc.writes)
		}
		err := tx.ExecReply(func(r *Reply) error {
			if err := tc.Exec(ctx, "PING"); err != ErrPending {
				t.Errorf("Exec inside ExecReply: expect ErrPending, got %v", err)
			}
			if err := tc.Send(ctx, "PING"); err != ErrPending {
				t.Errorf("Send inside ExecReply: expect ErrPending, got %v", err)
			}
			if aa, err := r.Array(); err != nil || len(aa) != 1 {
				t.Errorf("reply changed inside callback: %v, %v", aa, err)
			}
			return nil
		})
		// The Tx keeps the Conn after EXEC, until its callback returns: a
		// nested Tx would replace the state the outer one still reads.
		calls := map[string]func() error{
			"Tx":   func() error { return tc.Tx(ctx, func(*Tx) error { return nil }) },
			"Exec": func() error { return tc.Exec(ctx, "PING") },
			"Send": func() error { return tc.Send(ctx, "PING") },
		}
		for name, call := range calls {
			if err := call(); err != ErrPending {
				t.Errorf("%s after EXEC inside Tx: expect ErrPending, got %v", name, err)
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if tp, err = tc.Pipeline(ctx); err != nil {
		t.Fatal(err)
	}
	err = tc.Tx(ctx, func(tx *Tx) error {
		tx.Send("INCR", "k")
		writes := tc.writes
		if err := tp.Flush(); err != ErrPending || tp.Err() != ErrPending || tc.writes != writes {
			t.Errorf("Pipeline.Flush inside Tx: expect a sticky ErrPending and no write, got %v, %v", err, tp.Err())
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Tx after Tx: %v", err)
	}

	// A closed Conn reports that, not replies it can no longer read.
	if err := tc.Send(ctx, "PING"); err != nil {
		t.Fatal(err)
	}
	tc.Close()
	if err := tc.Exec(ctx, "PING"); err != ErrClosed {
		t.Fatalf("Exec on a closed Conn with pending replies: expect ErrClosed, got %v", err)
	}
	if _, err := tc.String(ctx, "GET", "k"); err != ErrClosed {
		t.Fatalf("String on a closed Conn with pending replies: expect ErrClosed, got %v", err)
	}
}

func TestBulkJustOverReuseLimitReadsDirectly(t *testing.T) {
	ctx := context.Background()
	// With its CRLF and the room left for a header, a value this long needs
	// a read buffer larger than a Conn keeps, so it must be read directly
	// instead of through a buffer allocated for every reply.
	for _, n := range []int{64<<10 + 1, 64<<10 + minReadBufferSize, maxReuseBuf} {
		val := strings.Repeat("x", n)
		c, err := NewConn(&FakeConn{reply: []byte("$" + strconv.Itoa(n) + "\r\n" + val + "\r\n")}, WithTimeout(0))
		if err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 0, n)
		allocs := testing.AllocsPerRun(20, func() {
			if buf, err = c.AppendBytes(ctx, buf[:0], "GET", "k"); err != nil || string(buf) != val {
				t.Fatalf("n=%d: AppendBytes len=%d err=%v", n, len(buf), err)
			}
		})
		if allocs != 0 {
			t.Fatalf("n=%d: AppendBytes expect 0 allocs, got %v", n, allocs)
		}
		allocs = testing.AllocsPerRun(20, func() {
			if s, err := c.String(ctx, "GET", "k"); err != nil || s != val {
				t.Fatalf("n=%d: String len=%d err=%v", n, len(s), err)
			}
		})
		if allocs != 1 {
			t.Fatalf("n=%d: String expect 1 alloc, got %v", n, allocs)
		}
		c.Close()
	}

	// The body and CR fill a 128KB buffer exactly, leaving LF on the network:
	// the byte left over must move down rather than grow the buffer.
	const n = 128<<10 - len("$131062\r\n") - 1
	val := strings.Repeat("x", n)
	c, err := NewConn(&FakeConn{reply: []byte("$" + strconv.Itoa(n) + "\r\n" + val + "\r\n")},
		WithReadBuffer(128<<10), WithTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	buf := make([]byte, 0, n)
	allocs := testing.AllocsPerRun(20, func() {
		if buf, err = c.AppendBytes(ctx, buf[:0], "GET", "k"); err != nil || string(buf) != val {
			t.Fatalf("n=%d: AppendBytes len=%d err=%v", n, len(buf), err)
		}
	})
	if allocs != 0 || len(c.br.b) != 128<<10 {
		t.Fatalf("n=%d: AppendBytes expect 0 allocs and the same buffer, got %v allocs, %d bytes", n, allocs, len(c.br.b))
	}
}

func TestSessionSubcommandMustBeKnown(t *testing.T) {
	ctx := context.Background()
	c, err := NewConn(&FakeConn{reply: []byte("+OK\r\n")}, WithTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// A map hides its keys from session tracking, so CLIENT REPLY OFF would
	// stop the replies and SCRIPT DEBUG would follow the conn into the pool.
	for _, cmd := range []string{"CLIENT", "SCRIPT"} {
		for _, arg := range []any{map[string]string{"REPLY": "OFF"}, map[string]any{"DEBUG": "YES"}, 1} {
			if err := c.Exec(ctx, cmd, arg); err != ErrInvalidArgType {
				t.Fatalf("%s %v: expect ErrInvalidArgType, got %v", cmd, arg, err)
			}
		}
	}
	if c.Pending() != 0 || c.state != 0 || c.bw.Buffered() != 0 {
		t.Fatalf("expect nothing sent, pending=%d state=%d buffered=%d", c.Pending(), c.state, c.bw.Buffered())
	}
	// Subcommands given as strings, in slices too, are tracked as before.
	if err := c.Exec(ctx, "SCRIPT", []any{"DEBUG", "YES"}); err != nil || c.state&stateChanged == 0 {
		t.Fatalf("SCRIPT DEBUG: err=%v state=%d", err, c.state)
	}
	if err := c.Exec(ctx, "CLIENT", []string{"REPLY", "OFF"}); err != ErrClientReply {
		t.Fatalf("CLIENT REPLY OFF: expect ErrClientReply, got %v", err)
	}
	if err := c.Exec(ctx, "CLIENT"); err != nil {
		t.Fatalf("CLIENT without args goes to the server, got %v", err)
	}
}
