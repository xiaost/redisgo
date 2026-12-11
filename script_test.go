package redisgo

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"net"
	"testing"
	"time"
)

func TestScriptHashAndCmdSHA(t *testing.T) {
	const src = "return redis.call('INCR', KEYS[1])"
	sum := sha1.Sum([]byte(src))
	wantHash := hex.EncodeToString(sum[:])

	sc := NewScript(src)
	if sc.Hash() != wantHash || sc.Src() != src {
		t.Fatalf("hash=%q src=%q", sc.Hash(), sc.Src())
	}

	conn := &scriptedConn{chunkConn: chunkConn{data: []byte(":7\r\n")}}
	cli, err := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return NewConn(conn, WithReadTimeout(0), WithWriteTimeout(0))
	}), WithMaxIdle(1))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	ctx := context.Background()
	var n int64
	if err := cli.Scan(ctx, sc.CmdSHA([]string{"counter"}, "arg1"), &n); err != nil || n != 7 {
		t.Fatalf("expect 7, got %d %v", n, err)
	}
	wantSent := tcmd(tstr("EVALSHA"), tstr(wantHash), tstr("1"), tstr("counter"), tstr("arg1"))
	if conn.written.String() != wantSent {
		t.Fatalf("unexpected commands sent:\nwant: %q\ngot:  %q", wantSent, conn.written.String())
	}
	if st := cli.Stats(); st.Idle != 1 || st.Open != 1 {
		t.Fatalf("conn not returned to pool: %+v", st)
	}
}

func TestScriptOnConnAndMultipleKeys(t *testing.T) {
	sc := NewScript("return {KEYS[1], KEYS[2], ARGV[1]}")
	conn := &scriptedConn{chunkConn: chunkConn{data: []byte(tcmd(tstr("k1"), tstr("k2"), tstr("a1")))}}
	c, err := NewConn(conn, WithReadTimeout(0), WithWriteTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	var out []string
	if err := c.Scan(ctx, sc.Cmd([]string{"k1", "k2"}, "a1"), &out); err != nil {
		t.Fatal(err)
	}
	if len(out) != 3 || out[0] != "k1" || out[1] != "k2" || out[2] != "a1" {
		t.Fatalf("unexpected result: %v", out)
	}
	wantSent := tcmd(tstr("EVAL"), tstr(sc.Src()), tstr("2"), tstr("k1"), tstr("k2"), tstr("a1"))
	if conn.written.String() != wantSent {
		t.Fatalf("unexpected encoding:\nwant: %q\ngot:  %q", wantSent, conn.written.String())
	}

	var nilConn *Conn
	if err := nilConn.Run(ctx, sc.Cmd([]string{"k1"})); err != ErrClosed {
		t.Fatalf("expect ErrClosed on nil conn, got %v", err)
	}
}

func TestScriptErrorDoesNotRetry(t *testing.T) {
	sc := NewScript("return 1")
	for _, errMsg := range []string{"-ERR user error\r\n", "-NOSCRIPT_CUSTOM nope\r\n", "-NOSCRIPT application error\r\n", "-NOSCRIPT No matching script. Please use EVAL.\r\n"} {
		conn := &scriptedConn{chunkConn: chunkConn{data: []byte(errMsg + ":1\r\n")}}
		cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
			return NewConn(conn, WithReadTimeout(0), WithWriteTimeout(0))
		}))
		ctx := context.Background()
		var s string
		err := cli.Scan(ctx, sc.Cmd([]string{"k"}), &s)
		var re RedisError
		if !errors.As(err, &re) || re.Error() != errMsg[1:len(errMsg)-2] {
			t.Fatalf("expect RedisError %q, got %v", errMsg, err)
		}
		if got := conn.written.String(); got != tcmd(tstr("EVAL"), tstr(sc.Src()), tstr("1"), tstr("k")) {
			t.Fatalf("unexpected retry on %q: %q", errMsg, got)
		}
		// WithReply must also fail fast on top-level -ERR without invoking fn.
		conn2 := &scriptedConn{chunkConn: chunkConn{data: []byte(errMsg)}}
		c2, _ := NewConn(conn2, WithReadTimeout(0), WithWriteTimeout(0))
		called := false
		err2 := c2.WithReply(ctx, sc.Cmd([]string{"k"}), func(r *Reply) error {
			called = true
			return nil
		})
		if called || !errors.As(err2, &re) {
			t.Fatalf("WithReply must not call fn on -ERR: called=%v err=%v", called, err2)
		}
		// Connection remains healthy and error string survives reuse.
		if n, okErr := cli.Int64(ctx, "PING"); okErr != nil || n != 1 {
			t.Fatal(n, okErr)
		}
		if err.Error() != errMsg[1:len(errMsg)-2] {
			t.Fatalf("RedisError corrupted after reuse: %q", err.Error())
		}
		cli.Close()
	}
}

func TestScriptLoadRunWithReplyAndPipeline(t *testing.T) {
	sc := NewScript("return 1")
	resp := tstr(sc.Hash()) + "+OK\r\n$-1\r\n$3\r\nval\r\n"
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return newTestConn(resp, 0), nil
	}))
	defer cli.Close()
	ctx := context.Background()

	if err := cli.LoadScript(ctx, sc); err != nil {
		t.Fatal(err)
	}
	if err := cli.Run(ctx, sc.CmdSHA([]string{"k"})); err != nil {
		t.Fatal(err)
	}
	// Run ignores nil reply ($-1).
	if err := cli.Run(ctx, sc.Cmd(nil)); err != nil {
		t.Fatalf("Run on nil reply should return nil, got %v", err)
	}
	var got string
	if err := cli.WithReply(ctx, sc.Cmd([]string{"k"}), func(r *Reply) error {
		raw, err := r.RawBytes()
		if err != nil {
			return err
		}
		got = string(raw)
		return nil
	}); err != nil || got != "val" {
		t.Fatalf("WithReply got %q err=%v", got, err)
	}
	if err := cli.LoadScript(ctx, nil); !errors.Is(err, ErrInvalidArgType) {
		t.Fatalf("expect ErrInvalidArgType for nil script, got %v", err)
	}

	// Pipeline SendEvalSHA and SendEval.
	scConn := &scriptedConn{chunkConn: chunkConn{data: []byte(":1\r\n:2\r\n")}}
	c, _ := NewConn(scConn, WithReadTimeout(0), WithWriteTimeout(0))
	pipe, err := c.Pipeline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pipe.SendEvalSHA(sc, []string{"k"}, 1)
	pipe.SendEval(sc, []string{"k"}, 2)
	if v, err := pipe.RecvInt64(); err != nil || v != 1 {
		t.Fatal(v, err)
	}
	if v, err := pipe.RecvInt64(); err != nil || v != 2 {
		t.Fatal(v, err)
	}

	cli.Close()
	if err := cli.Run(ctx, sc.Cmd([]string{"k"})); err != ErrClosed {
		t.Fatalf("expect ErrClosed on closed client, got %v", err)
	}
}

func TestLoadScriptRequiresDigest(t *testing.T) {
	script := NewScript("return 1")
	for _, reply := range []string{"+QUEUED\r\n", tstr(NewScript("return 2").Hash())} {
		conn := newTestConn(reply, 0)
		err := conn.LoadScript(t.Context(), script)
		conn.Close()
		if !errors.Is(err, ErrTypeMismatch) {
			t.Fatalf("SCRIPT LOAD reply %q: %v", reply, err)
		}
	}
}

func TestScriptNoAlloc(t *testing.T) {
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return NewConn(&FakeConn{reply: []byte(":42\r\n")}, WithReadTimeout(0), WithWriteTimeout(0))
	}))
	defer cli.Close()
	sc := NewScript("return redis.call('INCR', KEYS[1])")
	ctx := context.Background()
	keys := []string{"counter"}

	allocs := testing.AllocsPerRun(200, func() {
		var n int64
		if err := cli.Scan(ctx, sc.CmdSHA(keys), &n); err != nil || n != 42 {
			t.Fatal(n, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("expect 0 allocs on EVALSHA hit via Scan, got %v", allocs)
	}

	allocs = testing.AllocsPerRun(200, func() {
		var arg [8]byte
		copy(arg[:], "payload")
		var n int64
		if err := cli.Scan(ctx, sc.Cmd([]string{"counter"}, arg[:7]), &n); err != nil || n != 42 {
			t.Fatal(n, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("expect 0 allocs with literal keys + stack []byte arg, got %v", allocs)
	}
}

func TestScriptDeadline(t *testing.T) {
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		client, server := net.Pipe()
		go func() {
			buf := make([]byte, 256)
			for {
				if _, err := server.Read(buf); err != nil {
					return
				}
			}
		}()
		return NewConn(client)
	}))
	defer cli.Close()
	sc := NewScript("return 1")
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	var n int64
	if err := cli.Scan(ctx, sc.Cmd([]string{"k"}), &n); err != context.DeadlineExceeded {
		t.Fatalf("expect DeadlineExceeded, got %v", err)
	}
}

func TestScriptCmdSHADoesNotReplayAfterCancellation(t *testing.T) {
	script := NewScript("return redis.call('INCR', KEYS[1])")
	cmd := script.CmdSHA([]string{"counter"})
	want := tcmd(tstr("EVALSHA"), tstr(script.Hash()), tstr("1"), tstr("counter"))
	for _, name := range []string{"Conn", "Client", "WithConn"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wire := &scriptedConn{chunkConn: chunkConn{data: []byte("-NOSCRIPT missing\r\n+PONG\r\n")}}
			conn, err := NewConn(&hookConn{Conn: wire, afterRead: cancel})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			ping := conn.String
			if name == "Conn" {
				err = conn.Run(ctx, cmd)
			} else {
				client, openErr := Open("", WithDialer(func(context.Context) (*Conn, error) { return conn, nil }))
				if openErr != nil {
					t.Fatal(openErr)
				}
				defer client.Close()
				ping = client.String
				if name == "Client" {
					err = client.Run(ctx, cmd)
				} else {
					err = client.WithConn(ctx, func(borrowed *Conn) error { return borrowed.Run(t.Context(), cmd) })
				}
			}
			if err != RedisError("NOSCRIPT missing") || wire.written.String() != want {
				t.Fatalf("Run returned %v; sent %q, want only EVALSHA", err, wire.written.String())
			}
			if got, err := ping(t.Context(), "PING"); err != nil || got != "PONG" {
				t.Fatalf("PING after cache miss: %q, %v", got, err)
			}
		})
	}
}

func TestScriptNestedArgDepth(t *testing.T) {
	deep := []any{"a1", "v1"}
	for range maxArgDepth - 1 {
		deep = []any{deep}
	}
	sc := NewScript("return 1")
	cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return NewConn(&FakeConn{reply: []byte(":1\r\n")}, WithReadTimeout(0), WithWriteTimeout(0))
	}))
	defer cli.Close()
	var n int64
	if err := cli.Scan(context.Background(), sc.Cmd([]string{"k1"}, deep), &n); err != nil || n != 1 {
		t.Fatalf("Script nested arg depth %d: n=%d err=%v", maxArgDepth-1, n, err)
	}
}
