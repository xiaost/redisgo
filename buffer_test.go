package redisgo

import (
	"bytes"
	"context"
	"io"
	"math/rand"
	"strings"
	"testing"
)

func newReader(r io.Reader, sz int) *reader {
	var br reader
	br.init(r, sz)
	return &br
}

func TestReader(t *testing.T) {
	buf := make([]byte, 0, 1<<20)
	for i := range 10000 {
		b := make([]byte, 1+rand.Intn(100))
		for j := range b {
			b[j] = byte(rand.Intn(256))
		}
		buf = append(buf, b...)
		if i%100 == 0 {
			buf = append(buf, cr, lf)
		}
	}
	buf = append(buf, cr, lf)

	r0, r1 := newReader(bytes.NewReader(buf), 10), newReader(bytes.NewReader(buf), 10)
	var buf0, buf1 []byte
	for b, err := r0.Readline(); err == nil; b, err = r0.Readline() {
		buf0 = append(buf0, b...)
	}
	for {
		b, err := r1.Read(1 + rand.Intn(50))
		if err != nil {
			buf1 = append(buf1, r1.bytes()...)
			break
		}
		buf1 = append(buf1, b...)
	}
	if !bytes.Equal(buf, buf0) || !bytes.Equal(buf, buf1) {
		t.Fatalf("mismatch len=%d r0=%d r1=%d", len(buf), len(buf0), len(buf1))
	}
}

func TestReaderEdgesAndInFlight(t *testing.T) {
	line := append(bytes.Repeat([]byte{'a'}, 20000), cr, lf)
	if allocs := testing.AllocsPerRun(1, func() {
		r := newReader(&scriptedConn{data: line, chunk: 100}, 2048)
		if b, err := r.Readline(); err != nil || len(b) != len(line) {
			t.Fatal(len(b), err)
		}
	}); allocs > 8 {
		t.Fatalf("long line allocs=%v", allocs)
	}

	r := newReader(&scriptedConn{data: bytes.Repeat([]byte("+hello\r\n"), 500), chunk: 7}, minReadBufferSize)
	var lines [][]byte
	for b, err := r.Readline(); err == nil; b, err = r.Readline() {
		lines = append(lines, b)
		if _, err := r.Read(0); err != nil {
			t.Fatal(err)
		}
	}
	if len(lines) != 500 {
		t.Fatal(len(lines))
	}
	for i, b := range lines {
		if string(b) != "+hello\r\n" {
			t.Fatalf("line %d corrupted: %q", i, b)
		}
	}

	_, e1 := newReader(emptyReader{}, 0).Readline()
	_, e2 := newReader(emptyReader{}, 0).Read(5)
	_, e3 := newReader(bytes.NewReader([]byte("abc")), 0).Read(5)
	_, e4 := newReader(bytes.NewReader([]byte("abc")), 0).Readline()
	mustErrIs(t, e1, io.ErrNoProgress)
	mustErrIs(t, e2, io.ErrNoProgress)
	mustErrIs(t, e3, io.EOF)
	mustErrIs(t, e4, io.EOF)
	if b, err := newReader(bytes.NewReader([]byte("abc")), 0).Read(3); err != nil || string(b) != "abc" {
		t.Fatal(b, err)
	}
}

type emptyReader struct{}

func (emptyReader) Read([]byte) (int, error) { return 0, nil }

type endlessLine struct {
	FakeConn
	head string
	sent int
}

func (c *endlessLine) Read(b []byte) (int, error) {
	n := copy(b, c.head)
	c.head = c.head[n:]
	for i := n; i < len(b); i++ {
		b[i] = '7'
	}
	c.sent += len(b)
	return len(b), nil
}

func TestLineIsBounded(t *testing.T) {
	if maxLine != maxLen {
		t.Fatalf("maxLine=%d, want %d", maxLine, maxLen)
	}
	ctx := context.Background()
	func() {
		defer func(n int) { maxLine = n }(maxLine)
		maxLine = 64 << 10
		for _, head := range []string{"+", "-", ":", "$", "*"} {
			for name, call := range map[string]func(*Conn) error{
				"Exec": func(c *Conn) error { return c.Exec(ctx, Cmd("GET", "k")) },
				"Pipeline": func(c *Conn) error {
					return c.Pipeline(ctx, func(p Pipeline) error { p.Send(Cmd("GET", "k")); return p.Drain() })
				},
				"Tx": func(c *Conn) error { return c.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("INCR", "k")); return nil }) },
			} {
				peer := &endlessLine{head: head}
				c, _ := NewConn(peer)
				if err := call(c); err != ErrProtocol || c.Err() != ErrProtocol || peer.sent > 4*maxLine {
					t.Errorf("%s %q: err=%v cerr=%v sent=%d", name, head, err, c.Err(), peer.sent)
				}
			}
		}
		for n, want := range map[int]error{maxLine: nil, maxLine + 1: ErrProtocol} {
			c := newTestConn("+"+strings.Repeat("a", n-1)+"\r\n", 0)
			if _, err := c.String(ctx, Cmd("PING")); err != want {
				t.Errorf("len %d: %v, want %v", n, err, want)
			}
			c.Close()
		}
	}()

	long := strings.Repeat("x", 70000)
	c := newTestConn("+"+long+"\r\n-ERR "+long+"\r\n", 0)
	defer c.Close()
	if v, err := c.String(ctx, Cmd("EVAL", "return redis.status_reply(...)", 0)); err != nil || v != long {
		t.Errorf("long status: %d %v", len(v), err)
	}
	mustErrIs(t, c.Exec(ctx, Cmd("EVAL", "return redis.error_reply(...)", 0)), RedisError("ERR "+long))
	line := strings.Repeat("ab\rc\n", 1000)
	for chunk := 1; chunk <= 7; chunk++ {
		cc, _ := NewConn(&scriptedConn{data: []byte("+" + line + "\r\n:1\r\n"), chunk: chunk})
		v, err1 := cc.String(ctx, Cmd("PING"))
		n, err2 := cc.Int64(ctx, Cmd("PING"))
		cc.Close()
		if err1 != nil || v != line || err2 != nil || n != 1 {
			t.Errorf("chunk %d: %d/%v, %d/%v", chunk, len(v), err1, n, err2)
		}
	}
}
