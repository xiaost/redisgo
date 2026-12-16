package redisgo

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"testing"
	"time"
)

func TestScriptExecAndPipeline(t *testing.T) {
	const src = "return redis.call('INCR', KEYS[1])"
	sum := sha1.Sum([]byte(src))
	wantHash := hex.EncodeToString(sum[:])
	sc := NewScript(src)
	if sc.Hash() != wantHash || sc.Src() != src {
		t.Fatalf("hash=%q src=%q", sc.Hash(), sc.Src())
	}

	ctx := context.Background()
	cli, wire := scriptedClient(t, ":7\r\n"+tstr(sc.Hash())+"+OK\r\n$-1\r\n$3\r\nval\r\n")
	var n int64
	if err := cli.Scan(ctx, sc.CmdSHA([]string{"counter"}, "arg1"), &n); err != nil || n != 7 ||
		wire.written.String() != tcmd(tstr("EVALSHA"), tstr(wantHash), tstr("1"), tstr("counter"), tstr("arg1")) {
		t.Fatalf("got %d %v sent=%q", n, err, wire.written.String())
	}
	if st := cli.Stats(); st.Idle != 1 || st.Open != 1 {
		t.Fatalf("conn not pooled: %+v", st)
	}

	mustNoErr(t, cli.LoadScript(ctx, sc))
	mustNoErr(t, cli.Exec(ctx, sc.CmdSHA([]string{"k"})))
	mustNoErr(t, cli.Exec(ctx, sc.Cmd(nil)))
	var got string
	if err := cli.WithReply(ctx, sc.Cmd([]string{"k"}), func(r *Reply) error { raw, err := r.RawBytes(); got = string(raw); return err }); err != nil || got != "val" {
		t.Fatalf("WithReply: %q %v", got, err)
	}
	mustErrIs(t, cli.LoadScript(ctx, nil), ErrInvalidArgument)
	mustErrIs(t, cli.LoadScript(ctx, &Script{}), ErrInvalidArgument)
	cli.Close()
	mustErrIs(t, cli.Exec(ctx, sc.Cmd([]string{"k"})), ErrClosed)

	// Zero Script is refused without sending or closing; NewScript("") stays valid.
	empty := NewScript("")
	cZero := newTestConn(tstr(empty.Hash())+"$-1\r\n", 0)
	defer cZero.Close()
	for _, err := range []error{
		cZero.LoadScript(ctx, &Script{}),
		cZero.Exec(ctx, (&Script{}).Cmd(nil)),
		cZero.Exec(ctx, (&Script{}).CmdSHA(nil)),
		cZero.Exec(ctx, (*Script)(nil).Cmd(nil)),
		cZero.Exec(ctx, (*Script)(nil).CmdSHA(nil)),
	} {
		if err != errNilScript || cZero.Err() != nil {
			t.Fatalf("nil/zero Script: err=%v conn=%v", err, cZero.Err())
		}
	}
	mustNoErr(t, cZero.LoadScript(ctx, empty))
	mustNoErr(t, cZero.Exec(ctx, empty.Cmd(nil)))

	sc2 := NewScript("return {KEYS[1], KEYS[2], ARGV[1]}")
	w2 := &scriptedConn{data: []byte(tcmd(tstr("k1"), tstr("k2"), tstr("a1")) + ":1\r\n:2\r\n:3\r\n")}
	c, _ := NewConn(w2, WithReadTimeout(0), WithWriteTimeout(0))
	defer c.Close()
	var out []string
	mustNoErr(t, c.Scan(ctx, sc2.Cmd([]string{"k1", "k2"}, "a1"), &out))
	if len(out) != 3 || out[0] != "k1" || out[1] != "k2" || out[2] != "a1" {
		t.Fatalf("Scan: %v", out)
	}
	mustNoErr(t, c.Pipeline(ctx, func(pipe Pipeline) error {
		pipe.Send(sc.CmdSHA([]string{"k"}, 1))
		pipe.Send(sc.Cmd([]string{"k"}, 2))
		pipe.Send(Cmd("INCR", "k"))
		for want := range int64(3) {
			if v, err := pipe.RecvInt64(); err != nil || v != want+1 {
				t.Fatal(v, err)
			}
		}
		return nil
	}))
	want := tcmd(tstr("EVAL"), tstr(sc2.Src()), tstr("2"), tstr("k1"), tstr("k2"), tstr("a1")) +
		tcmd(tstr("EVALSHA"), tstr(sc.Hash()), tstr("1"), tstr("k"), tstr("1")) +
		tcmd(tstr("EVAL"), tstr(sc.src), tstr("1"), tstr("k"), tstr("2")) + tcmd(tstr("INCR"), tstr("k"))
	if w2.written.String() != want {
		t.Fatalf("wrote %q, want %q", w2.written.String(), want)
	}
	mustErrIs(t, (*Conn)(nil).Exec(ctx, sc2.Cmd([]string{"k1"})), ErrClosed)
}

func TestScriptErrorAndLoadDigest(t *testing.T) {
	sc := NewScript("return 1")
	ctx := context.Background()
	for _, errMsg := range []string{
		"-ERR user error\r\n", "-NOSCRIPT_CUSTOM nope\r\n", "-NOSCRIPT application error\r\n", "-NOSCRIPT No matching script. Please use EVAL.\r\n",
	} {
		cli, wire := scriptedClient(t, errMsg+":1\r\n")
		var s string
		err := cli.Scan(ctx, sc.Cmd([]string{"k"}), &s)
		wantErr := errMsg[1 : len(errMsg)-2]
		c2 := newTestConn(errMsg, 0)
		called := false
		err2 := c2.WithReply(ctx, sc.Cmd([]string{"k"}), func(*Reply) error { called = true; return nil })
		c2.Close()
		if err != RedisError(wantErr) || wire.written.String() != tcmd(tstr("EVAL"), tstr(sc.Src()), tstr("1"), tstr("k")) || called || err2 != RedisError(wantErr) {
			t.Fatalf("%q: err=%v err2=%v called=%t sent=%q", errMsg, err, err2, called, wire.written.String())
		}
		if n, okErr := cli.Int64(ctx, Cmd("PING")); okErr != nil || n != 1 {
			t.Fatalf("reuse: n=%d okErr=%v", n, okErr)
		}
	}

	for _, reply := range []string{"+QUEUED\r\n", tstr(NewScript("return 2").Hash()), "$-1\r\n", ":1\r\n", "*0\r\n"} {
		conn := newTestConn(reply, 0)
		if err := conn.LoadScript(ctx, sc); err != ErrProtocol || conn.Err() == nil {
			t.Errorf("SCRIPT LOAD %q: %v closed=%v", reply, err, conn.Err() != nil)
		}
		conn.Close()
	}
	conn := newTestConn("-NOSCRIPT no\r\n", 0)
	defer conn.Close()
	if err := conn.LoadScript(ctx, sc); err != RedisError("NOSCRIPT no") || conn.Err() != nil {
		t.Errorf("error reply: %v closed=%v", err, conn.Err() != nil)
	}
}

func TestScriptNoAllocAndCancellation(t *testing.T) {
	cli := openFakeClient(t, ":42\r\n")
	sc := NewScript("return redis.call('INCR', KEYS[1])")
	ctx, keys := context.Background(), []string{"counter"}

	if allocs := testing.AllocsPerRun(200, func() {
		var n int64
		if err := cli.Scan(ctx, sc.CmdSHA(keys), &n); err != nil || n != 42 {
			t.Fatal(n, err)
		}
	}); allocs != 0 {
		t.Fatalf("EVALSHA allocs=%v", allocs)
	}
	if allocs := testing.AllocsPerRun(200, func() {
		var arg [8]byte
		copy(arg[:], "payload")
		var n int64
		if err := cli.Scan(ctx, sc.Cmd(keys, arg[:7]), &n); err != nil || n != 42 {
			t.Fatal(n, err)
		}
	}); allocs != 0 {
		t.Fatalf("EVAL allocs=%v", allocs)
	}

	deep := []any{"a1", "v1"}
	for range maxArgDepth - 1 {
		deep = []any{deep}
	}
	var n int64
	mustNoErr(t, cli.Scan(ctx, sc.Cmd(keys, deep), &n))
	if n != 42 {
		t.Fatalf("depth %d: n=%d", maxArgDepth-1, n)
	}

	pipeCli := openDialClient(t, func(context.Context) (*Conn, error) {
		return NewConn(discardPipe(t))
	})
	dctx, dcancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer dcancel()
	mustErrIs(t, pipeCli.Scan(dctx, sc.Cmd([]string{"k"}), &n), context.DeadlineExceeded)

	cmd := sc.CmdSHA([]string{"counter"})
	want := tcmd(tstr("EVALSHA"), tstr(sc.Hash()), tstr("1"), tstr("counter"))
	for _, name := range []string{"Conn", "Client", "WithConn"} {
		t.Run(name, func(t *testing.T) {
			cctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wire := &scriptedConn{data: []byte("-NOSCRIPT missing\r\n+PONG\r\n")}
			conn, _ := NewConn(&hookConn{Conn: wire, afterRead: cancel})
			defer conn.Close()
			ping := conn.String
			var err error
			if name == "Conn" {
				err = conn.Exec(cctx, cmd)
			} else {
				client, _ := Open("", WithDialer(func(context.Context) (*Conn, error) { return conn, nil }))
				defer client.Close()
				ping = client.String
				if name == "Client" {
					err = client.Exec(cctx, cmd)
				} else {
					err = client.WithConn(cctx, func(borrowed *Conn) error { return borrowed.Exec(t.Context(), cmd) })
				}
			}
			if err != RedisError("NOSCRIPT missing") || wire.written.String() != want {
				t.Fatalf("Exec=%v sent=%q", err, wire.written.String())
			}
			if got, err := ping(t.Context(), Cmd("PING")); err != nil || got != "PONG" {
				t.Fatalf("PING: %q %v", got, err)
			}
		})
	}
}
