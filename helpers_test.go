package redisgo

import (
	"bytes"
	"context"
	"errors"
	"io"
	"iter"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// FakeConn is a fast, zero-allocation in-memory net.Conn that loops over reply.
// Kept minimal for bench_test.go and alloc_test.go.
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

// scriptedConn is a configurable in-memory net.Conn for tests.
// By default it reads data once (or pops replies per Read) and records writes,
// write counts, closed state, and deadlines.
type scriptedConn struct {
	data            []byte
	replies         []string
	off             int
	chunk           int
	loop            bool
	written         bytes.Buffer
	writes          int
	closed          bool
	rd, wd          []time.Time
	enforceDeadline bool
	shortWrite      bool
	writeErr        error
	readErr         error
	onRead          func([]byte)
	onWrite         func([]byte)
	onWD            func(time.Time) error
}

func (c *scriptedConn) Read(b []byte) (int, error) {
	if c.enforceDeadline && len(c.rd) > 0 {
		if d := c.rd[len(c.rd)-1]; !d.IsZero() && !d.After(time.Now()) {
			return 0, os.ErrDeadlineExceeded
		}
	}
	if len(c.replies) > 0 {
		n := copy(b, c.replies[0])
		if n < len(c.replies[0]) {
			c.replies[0] = c.replies[0][n:]
		} else {
			c.replies = c.replies[1:]
		}
		if c.onRead != nil {
			c.onRead(b[:n])
		}
		return n, nil
	}
	if len(c.data) == 0 {
		if c.readErr != nil {
			return 0, c.readErr
		}
		return 0, io.EOF
	}
	if c.off >= len(c.data) {
		if c.loop {
			c.off = 0
		} else if c.readErr != nil {
			return 0, c.readErr
		} else {
			return 0, io.EOF
		}
	}
	if c.chunk > 0 && len(b) > c.chunk {
		b = b[:c.chunk]
	}
	n := copy(b, c.data[c.off:])
	c.off += n
	if c.onRead != nil {
		c.onRead(b[:n])
	}
	return n, nil
}

func (c *scriptedConn) Write(b []byte) (int, error) {
	c.writes++
	if c.enforceDeadline && len(c.wd) > 0 {
		if d := c.wd[len(c.wd)-1]; !d.IsZero() && !d.After(time.Now()) {
			return 0, os.ErrDeadlineExceeded
		}
	}
	if c.writeErr != nil {
		return 0, c.writeErr
	}
	if c.shortWrite && len(b) > 0 {
		b = b[:len(b)-1]
	}
	c.written.Write(b)
	if c.onWrite != nil {
		c.onWrite(b)
	}
	return len(b), nil
}

func (c *scriptedConn) Close() error         { c.closed = true; return nil }
func (c *scriptedConn) LocalAddr() net.Addr  { return noaddr{} }
func (c *scriptedConn) RemoteAddr() net.Addr { return noaddr{} }

func (c *scriptedConn) SetReadDeadline(t time.Time) error {
	c.rd = append(c.rd, t)
	return nil
}

func (c *scriptedConn) SetWriteDeadline(t time.Time) error {
	c.wd = append(c.wd, t)
	if c.onWD != nil {
		return c.onWD(t)
	}
	return nil
}

func (c *scriptedConn) SetDeadline(t time.Time) error {
	_ = c.SetReadDeadline(t)
	return c.SetWriteDeadline(t)
}

// hookConn wraps a net.Conn with read, write, deadline, and close hooks.
type hookConn struct {
	net.Conn
	beforeRead        func()
	afterRead         func()
	afterWrite        func([]byte)
	beforeLift        func()
	onSetReadDeadline func(time.Time) error
	interrupted       chan bool
	noDeadlines       bool
	closed            chan bool

	mu sync.Mutex
	rd []time.Time
}

func (c *hookConn) deadlines() []time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Time(nil), c.rd...)
}

func (c *hookConn) Close() error {
	err := c.Conn.Close()
	if c.closed != nil {
		select {
		case c.closed <- true:
		default:
		}
	}
	return err
}

func (c *hookConn) Read(b []byte) (int, error) {
	if c.beforeRead != nil {
		c.beforeRead()
	}
	n, err := c.Conn.Read(b)
	if f := c.afterRead; f != nil {
		c.afterRead = nil
		f()
	}
	return n, err
}

func (c *hookConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if f := c.afterWrite; f != nil {
		f(b)
	}
	return n, err
}

func (c *hookConn) SetReadDeadline(t time.Time) error {
	if c.onSetReadDeadline != nil {
		return c.onSetReadDeadline(t)
	}
	if c.noDeadlines {
		return errors.New("deadlines not supported")
	}
	if f := c.beforeLift; f != nil && t.IsZero() {
		c.beforeLift = nil
		f()
	}
	c.mu.Lock()
	c.rd = append(c.rd, t)
	c.mu.Unlock()
	err := c.Conn.SetReadDeadline(t)
	if c.interrupted != nil && !t.IsZero() && t.Before(time.Now()) {
		c.interrupted <- true
	}
	return err
}

// fakeCtx is a controllable context.Context. A zero value has Done() == nil
// and Err() == nil. newEndingCtx() produces a context that can invoke a hook
// after a number of Err() polls and be canceled explicitly.
type fakeCtx struct {
	mu       sync.Mutex
	deadline time.Time
	done     chan struct{}
	after    int
	then     func()
	err      error
}

func newEndingCtx() *fakeCtx { return &fakeCtx{done: make(chan struct{})} }

func (c *fakeCtx) Done() <-chan struct{} {
	if c.done == nil {
		return nil
	}
	return c.done
}

func (c *fakeCtx) Deadline() (time.Time, bool) {
	return c.deadline, !c.deadline.IsZero()
}

func (c *fakeCtx) Value(any) any { return nil }

func (c *fakeCtx) arm(after int, then func()) {
	c.mu.Lock()
	c.after, c.then = after, then
	c.mu.Unlock()
}

func (c *fakeCtx) cancel() {
	c.mu.Lock()
	if c.err == nil {
		c.err = context.Canceled
		if c.done != nil {
			close(c.done)
		}
	}
	c.mu.Unlock()
}

func (c *fakeCtx) Err() error {
	c.mu.Lock()
	var then func()
	if c.then != nil {
		if c.after == 0 {
			then, c.then = c.then, nil
		} else {
			c.after--
		}
	}
	c.mu.Unlock()
	if then != nil {
		then()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func tstr(s string) string {
	b := make([]byte, 0, 30+len(s))
	b = append(b, '$')
	b = strconv.AppendInt(b, int64(len(s)), 10)
	b = append(b, crlf...)
	b = append(b, s...)
	return string(append(b, crlf...))
}

func tcmd(aa ...string) string {
	s := strings.Join(aa, "")
	b := make([]byte, 0, 30+len(s))
	b = append(b, '*')
	b = strconv.AppendInt(b, int64(len(aa)), 10)
	b = append(b, crlf...)
	return string(append(b, s...))
}

func tpush(parts ...string) string {
	b := make([]byte, 0, 64)
	b = append(b, '*')
	b = strconv.AppendInt(b, int64(len(parts)), 10)
	b = append(b, crlf...)
	for _, p := range parts {
		b = append(b, tstr(p)...)
	}
	return string(b)
}

func tack(kind, name string, count int) string {
	return "*3\r\n" + tstr(kind) + tstr(name) + ":" + strconv.Itoa(count) + "\r\n"
}

func tconfirm(kind string, names ...string) string {
	var sb strings.Builder
	distinct := make(map[string]bool)
	for _, name := range names {
		distinct[name] = true
		sb.WriteString(tack(kind, name, len(distinct)))
	}
	return sb.String()
}

func newTestConn(resp string, chunk int) *Conn {
	c, err := NewConn(&scriptedConn{data: []byte(resp), chunk: chunk}, WithReadTimeout(0), WithWriteTimeout(0))
	if err != nil {
		panic(err)
	}
	return c
}

func scriptedWire(t *testing.T, replies string, opts ...ConnOption) (*Conn, *scriptedConn) {
	t.Helper()
	wire := &scriptedConn{data: []byte(replies)}
	conn, err := NewConn(wire, append([]ConnOption{WithReadTimeout(0), WithWriteTimeout(0)}, opts...)...)
	mustNoErr(t, err)
	t.Cleanup(func() { conn.Close() })
	return conn, wire
}

func openDialClient(t *testing.T, dial DialFunc, ops ...Option) *Client {
	t.Helper()
	if dial != nil {
		ops = append([]Option{WithDialer(dial)}, ops...)
	}
	cli, err := Open("", ops...)
	mustNoErr(t, err)
	t.Cleanup(func() { cli.Close() })
	return cli
}

func openFakeClient(t *testing.T, reply string, ops ...Option) *Client {
	t.Helper()
	return openDialClient(t, func(context.Context) (*Conn, error) {
		return NewConn(&FakeConn{reply: []byte(reply)}, WithReadTimeout(0), WithWriteTimeout(0))
	}, ops...)
}

func openClockClient(t *testing.T, now *time.Duration, dial DialFunc, ops ...Option) *Client {
	t.Helper()
	cli := openDialClient(t, dial, ops...)
	cli.clock = func() time.Duration { return *now }
	return cli
}

// scriptedClient returns a Client of one connection at most, whose dialer
// returns a Conn of wire: wire serves replies and records what is written.
func scriptedClient(t *testing.T, replies string, ops ...Option) (cli *Client, wire *scriptedConn) {
	t.Helper()
	wire = &scriptedConn{data: []byte(replies)}
	ops = append([]Option{WithMaxIdle(1), WithMaxActive(1)}, ops...)
	cli = openDialClient(t, func(context.Context) (*Conn, error) {
		return NewConn(wire, WithReadTimeout(0), WithWriteTimeout(0))
	}, ops...)
	return cli, wire
}

func netDialConn(nc net.Conn) DialOption {
	return WithNetDialer(func(context.Context, string, string) (net.Conn, error) { return nc, nil })
}

func discardPipe(t *testing.T) net.Conn {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() { _ = server.Close() })
	go io.Copy(io.Discard, server)
	return client
}

func sendRaw(c *Conn, cmd string, args ...any) error {
	return c.enqueue(&Command{name: cmd, args: args}, sendQueued)
}

func recvReply(c *Conn, fn func(r *Reply) error) error {
	r, err := c.recvScratch()
	if err != nil {
		return err
	}
	defer c.releaseReply()
	if r.t == ReplyError {
		return RedisError(r.b)
	}
	c.hold |= holdReply
	return fn(r)
}

// commander has the methods that Client and Conn share to run one command.
type commander interface {
	Exec(context.Context, Command) error
	OK(context.Context, Command) (bool, error)
	String(context.Context, Command) (string, error)
	Bytes(context.Context, Command) ([]byte, error)
	AppendBytes(context.Context, []byte, Command) ([]byte, error)
	Int(context.Context, Command) (int, error)
	Int64(context.Context, Command) (int64, error)
	Float64(context.Context, Command) (float64, error)
	Bool(context.Context, Command) (bool, error)
	Strings(context.Context, Command) ([]string, error)
	BytesSlice(context.Context, Command) ([][]byte, error)
	StringMap(context.Context, Command) (map[string]string, error)
	ScanPage(context.Context, Command) (uint64, []string, error)
	Scan(context.Context, Command, ...any) error
	WithReply(context.Context, Command, func(*Reply) error) error
}

func commanderCalls(ctx context.Context, cmd func() Command, onWithReply func()) map[string]func(commander) error {
	var s string
	return map[string]func(commander) error{
		"Exec":        func(c commander) error { return c.Exec(ctx, cmd()) },
		"OK":          func(c commander) error { _, err := c.OK(ctx, cmd()); return err },
		"String":      func(c commander) error { _, err := c.String(ctx, cmd()); return err },
		"Bytes":       func(c commander) error { _, err := c.Bytes(ctx, cmd()); return err },
		"AppendBytes": func(c commander) error { _, err := c.AppendBytes(ctx, nil, cmd()); return err },
		"Int":         func(c commander) error { _, err := c.Int(ctx, cmd()); return err },
		"Int64":       func(c commander) error { _, err := c.Int64(ctx, cmd()); return err },
		"Float64":     func(c commander) error { _, err := c.Float64(ctx, cmd()); return err },
		"Bool":        func(c commander) error { _, err := c.Bool(ctx, cmd()); return err },
		"Strings":     func(c commander) error { _, err := c.Strings(ctx, cmd()); return err },
		"BytesSlice":  func(c commander) error { _, err := c.BytesSlice(ctx, cmd()); return err },
		"StringMap":   func(c commander) error { _, err := c.StringMap(ctx, cmd()); return err },
		"ScanPage":    func(c commander) error { _, _, err := c.ScanPage(ctx, cmd()); return err },
		"Scan":        func(c commander) error { return c.Scan(ctx, cmd(), &s) },
		"WithReply": func(c commander) error {
			return c.WithReply(ctx, cmd(), func(*Reply) error {
				if onWithReply != nil {
					onWithReply()
				}
				return nil
			})
		},
	}
}

func mustNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func mustErrIs(t *testing.T, err, target error) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Fatalf("got %v, want %v", err, target)
	}
}

func mustExec(t *testing.T, cli *Client, ctx context.Context, cmd Command) {
	t.Helper()
	mustNoErr(t, cli.Exec(ctx, cmd))
}

func mustPing(t *testing.T, c commander) {
	t.Helper()
	if s, err := c.String(context.Background(), Cmd("PING")); err != nil || s != "PONG" {
		t.Fatalf("PING: %q %v", s, err)
	}
}

func firstErr[T any](seq iter.Seq2[T, error]) error {
	for _, err := range seq {
		return err
	}
	return nil
}

func collectSeq[T any](t *testing.T, seq iter.Seq2[T, error]) (out []T) {
	t.Helper()
	for v, err := range seq {
		mustNoErr(t, err)
		out = append(out, v)
	}
	return out
}

func errOf[T any](_ T, err error) error { return err }

func catchPanic(fn func()) (p any) {
	defer func() { p = recover() }()
	fn()
	return nil
}
