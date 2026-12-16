package redisgo

import (
	"context"
	"errors"
	"iter"
	"math"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

func TestInvalidArgumentEveryRefusal(t *testing.T) {
	ctx := context.Background()
	ok := func(*Conn) error { return nil }
	fake := func(replies string) *Conn {
		c, err := NewConn(&FakeConn{reply: []byte(replies)}, WithReadTimeout(0), WithWriteTimeout(0))
		mustNoErr(t, err)
		t.Cleanup(func() { c.Close() })
		return c
	}
	open := func(ops ...Option) error {
		cli, err := Open("localhost:6379", ops...)
		if cli != nil {
			cli.Close()
		}
		return err
	}
	dial := func(ops ...DialOption) error {
		c, err := Dial(ctx, "localhost:6379", ops...)
		if c != nil {
			c.Close()
		}
		return err
	}

	var txFinished, watchNested, watchReset error
	_ = fake("+OK\r\n+QUEUED\r\n*1\r\n+PONG\r\n").Tx(ctx, func(tx Tx) error {
		tx.Send(Cmd("PING"))
		if err := tx.Exec(); err != nil {
			t.Fatal(err)
		}
		tx.Send(Cmd("PING"))
		txFinished = tx.Err()
		return nil
	})
	_ = fake("+OK\r\n").Watch(ctx, []string{"k"}, func(c *Conn) error {
		watchNested = c.Watch(ctx, []string{"k"}, ok)
		watchReset = c.Exec(ctx, Cmd("RESET"))
		return nil
	})

	cli := openDialClient(t, func(context.Context) (*Conn, error) { return fake("+OK\r\n"), nil })
	_, noChannels := cli.Subscribe(ctx)
	conn := func() *Conn { return fake("") }

	for name, err := range map[string]error{
		"argument type":           conn().Exec(ctx, Cmd("SET", "k", struct{}{})),
		"unit":                    conn().Exec(ctx, Cmd("EXPIRE", "k", time.Second)),
		"non-whole seconds":       conn().Exec(ctx, Cmd("EXPIRE", "k", Seconds(1500*time.Millisecond))),
		"non-whole millis":        conn().Exec(ctx, Cmd("PEXPIRE", "k", Milliseconds(60))),
		"cmd whitespace":          conn().Exec(ctx, Cmd("CONFIG GET", "save")),
		"blocking unbounded ctx":  conn().Exec(ctx, Cmd("BLPOP", "q", 0).Blocking()),
		"blocking in Pipeline":    conn().Pipeline(ctx, func(p Pipeline) error { p.Send(Cmd("BLPOP", "q", 0).Blocking()); return p.Err() }),
		"blocking in Tx":          conn().Tx(ctx, func(tx Tx) error { tx.Send(Cmd("BLPOP", "q", 0).Blocking()); return tx.Err() }),
		"zero Command":            conn().Exec(ctx, Command{}),
		"HELLO 3":                 conn().Exec(ctx, Cmd("HELLO", 3)),
		"Scan destination":        conn().Scan(ctx, Cmd("GET", "k"), 1),
		"nil Scan destination":    conn().Scan(ctx, Cmd("GET", "k"), (*string)(nil)),
		"nil reply callback":      conn().WithReply(ctx, Cmd("GET", "k"), nil),
		"nil Pipeline callback":   conn().Pipeline(ctx, nil),
		"nil Tx callback":         conn().Tx(ctx, nil),
		"nil Watch callback":      conn().Watch(ctx, []string{"k"}, nil),
		"nil WithConn callback":   cli.WithConn(ctx, nil),
		"no keys to watch":        conn().Watch(ctx, nil, ok),
		"Watch inside Watch":      watchNested,
		"RESET in Watch":          watchReset,
		"Send after Exec":         txFinished,
		"nil Script":              conn().LoadScript(ctx, nil),
		"negative Skip":           conn().Pipeline(ctx, func(p Pipeline) error { return p.Skip(-1) }),
		"negative SCAN COUNT":     firstErr(conn().ScanKeys(ctx, WithCount(-1))),
		"no channels":             noChannels,
		"nil option":              open(nil),
		"negative timeout":        open(WithReadTimeout(-1)),
		"negative buffer":         open(WithWriteBuffer(-1)),
		"buffer over 512MB":       open(WithReadBuffer(math.MaxInt)),
		"negative dial timeout":   open(WithDialTimeout(-1)),
		"negative database":       open(WithDB(-1)),
		"nil TLS config":          open(WithTLSConfig(nil)),
		"nil net dialer":          open(WithNetDialer(nil)),
		"nil dialer":              open(WithDialer(nil)),
		"dialer and address":      open(WithDialer(func(context.Context) (*Conn, error) { return nil, errors.New("down") })),
		"negative pool duration":  open(WithMaxIdleTime(-1)),
		"negative max idle":       open(WithMaxIdle(-1)),
		"negative max active":     open(WithMaxActive(-1)),
		"max idle over the most":  open(WithMaxIdle(math.MaxInt)),
		"net dialer returned nil": dial(netDialConn(nil)),
		"empty address":           func() error { _, e := Open(""); return e }(),
		"zero Conn from dialer":   openDialClient(t, func(context.Context) (*Conn, error) { return &Conn{}, nil }).Exec(ctx, Cmd("PING")),
		"over 512M elements":      conn().Exec(ctx, Cmd("MGET", bigArgDAG())),
	} {
		if !errors.Is(err, ErrInvalidArgument) || !strings.HasPrefix(err.Error(), "redisgo: invalid argument: ") {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestUsageErrorWithoutServer(t *testing.T) {
	ctx := context.Background()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	mustNoErr(t, err)
	nowhere := ln.Addr().String()
	ln.Close()

	down := errors.New("down")
	openNoDial := func(addr string, ops ...Option) *Client {
		c, err := Open(addr, ops...)
		mustNoErr(t, err)
		return c
	}
	failDial := WithDialer(func(context.Context) (*Conn, error) { return nil, down })
	closedCli := openNoDial("", failDial)
	closedCli.Close()
	clients := map[string]*Client{
		"no server":      openNoDial(nowhere, WithDialTimeout(time.Second)),
		"failing dialer": openNoDial("", failDial),
		"closed":         closedCli,
		"zero":           &Client{},
		"nil":            nil,
	}
	var ws *scriptedConn
	served := openDialClient(t, func(context.Context) (*Conn, error) {
		ws = &scriptedConn{data: []byte("+OK\r\n"), loop: true}
		return NewConn(ws, WithReadTimeout(0), WithWriteTimeout(0))
	})

	commands := map[string]Command{
		"argument type": Cmd("SET", "k", struct{}{}), "unit": Cmd("EXPIRE", "k", time.Second),
		"fractional seconds": Cmd("SET", "k", "v", "EX", Seconds(1500*time.Millisecond)),
		"blocking unbounded": Cmd("BLPOP", "q", 0).Blocking(),
		"name whitespace":    Cmd("CONFIG GET", "*"), "zero Command": {},
		"refused command": Cmd("SUBSCRIBE", "ch"), "Tx command": Cmd("multi"), "Watch command": Cmd("WATCH", "k"),
		"session command": Cmd("SELECT", 1), "CLIENT KILL": Cmd("CLIENT", "KILL", "ID", 1), "WAIT": Cmd("WAIT", 1, 0),
		"script argument": NewScript("return 1").Cmd([]string{"k"}, struct{}{}),
	}
	var s string
	var curCmd Command
	entries := map[string]func(*Client, Command) error{
		"Scan dest": func(c *Client, cmd Command) error { return c.Scan(ctx, cmd, s) },
		"Reply nil": func(c *Client, cmd Command) error { return c.WithReply(ctx, cmd, nil) },
	}
	for name, run := range commanderCalls(ctx, func() Command { return curCmd }, func() { t.Error("called") }) {
		entries[name] = func(c *Client, cmd Command) error { curCmd = cmd; return run(c) }
	}
	others := map[string]func(*Client) error{
		"nil Script":         func(c *Client) error { return c.LoadScript(ctx, nil) },
		"nil WithConn":       func(c *Client) error { return c.WithConn(ctx, nil) },
		"nil Pipeline":       func(c *Client) error { return c.Pipeline(ctx, nil) },
		"nil Tx":             func(c *Client) error { return c.Tx(ctx, nil) },
		"nil Watch":          func(c *Client) error { return c.Watch(ctx, []string{"k"}, nil) },
		"Watch without keys": func(c *Client) error { return c.Watch(ctx, nil, func(*Conn) error { return nil }) },
		"ScanKeys COUNT":     func(c *Client) error { return firstErr(c.ScanKeys(ctx, WithCount(-1))) },
		"SScan COUNT":        func(c *Client) error { return firstErr(c.SScan(ctx, "k", WithCount(-1))) },
		"HScan COUNT":        func(c *Client) error { return firstErr(c.HScan(ctx, "k", WithCount(-1))) },
		"ZScan COUNT":        func(c *Client) error { return firstErr(c.ZScan(ctx, "k", WithCount(-1))) },
		"Dial bad option":    func(c *Client) error { _, e := c.Dial(ctx, WithReadBuffer(0)); return e },
		"Dial nil option":    func(c *Client) error { _, e := c.Dial(ctx, nil); return e },
		"Subscribe nothing":  func(c *Client) error { _, e := c.Subscribe(ctx); return e },
		"PSubscribe nothing": func(c *Client) error { _, e := c.PSubscribe(ctx); return e },
	}

	for kind, cli := range clients {
		for entry, call := range entries {
			for name, cmd := range commands {
				want, got := call(served, cmd), call(cli, cmd)
				if want == nil || ws != nil && ws.written.Len() != 0 {
					t.Fatalf("%s %s: served=%v wrote=%q", entry, name, want, ws.written.String())
				}
				if got == nil || got.Error() != want.Error() || errors.Unwrap(got) != errors.Unwrap(want) {
					t.Errorf("%s: %s %s: got %v, want %v", kind, entry, name, got, want)
				}
			}
		}
		for name, call := range others {
			want, got := call(served), call(cli)
			if want == nil || got == nil || got.Error() != want.Error() || !errors.Is(got, ErrInvalidArgument) {
				t.Errorf("%s: %s: got %v, want %v", kind, name, got, want)
			}
		}
		if cli != nil {
			if st := cli.Stats(); st.Open != 0 {
				t.Errorf("%s: %+v", kind, st)
			}
			cli.Close()
		}
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	cli := openNoDial("", failDial)
	defer cli.Close()
	if err := cli.Exec(canceled, Cmd("EXPIRE", "k", time.Second)); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("canceled ctx: %v", err)
	}
	if _, err := cli.Dial(canceled, WithReadBuffer(0)); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("Dial canceled ctx: %v", err)
	}
	if err := cli.Scan(ctx, Cmd("GET", "k"), &s); err != down {
		t.Fatalf("correct Scan: %v", err)
	}
	for _, cmd := range []Command{
		Cmd("SET", "k", "v"), Cmd("BLPOP", "q", 0),
		Cmd("XREAD", "BLOCK", Milliseconds(time.Second), "STREAMS", "s", "$"),
		Cmd("CLIENT", "ID"), NewScript("return 1").Cmd([]string{"k"}, 1),
	} {
		if err := cli.Exec(ctx, cmd); err != down {
			t.Fatalf("correct %v: %v", cmd.name, err)
		}
	}
	if err := cli.Exec(canceled, Cmd("SET", "k", "v")); err != context.Canceled {
		t.Fatalf("correct canceled: %v", err)
	}
}

func TestNilContextRefused(t *testing.T) {
	var ctx context.Context // nil
	wire := &scriptedConn{data: []byte("+OK\r\n"), loop: true}
	conn, err := NewConn(wire)
	mustNoErr(t, err)
	defer conn.Close()
	dials := 0
	cli := openDialClient(t, func(context.Context) (*Conn, error) {
		dials++
		return NewConn(&FakeConn{reply: []byte("+OK\r\n")})
	})
	sc := NewScript("return 1")
	type caller interface {
		commander
		LoadScript(context.Context, *Script) error
		ScanKeys(context.Context, ...ScanKeysOption) iter.Seq2[string, error]
		SScan(context.Context, string, ...ScanOption) iter.Seq2[string, error]
		HScan(context.Context, string, ...ScanOption) iter.Seq2[FieldValue, error]
		ZScan(context.Context, string, ...ScanOption) iter.Seq2[ZMember, error]
		Pipeline(context.Context, func(Pipeline) error) error
		Tx(context.Context, func(Tx) error) error
		Watch(context.Context, []string, func(*Conn) error) error
	}
	ping := Cmd("PING")
	nilCalls := map[string]func(caller) error{
		"LoadScript": func(c caller) error { return c.LoadScript(ctx, sc) },
		"ScanKeys":   func(c caller) error { return firstErr(c.ScanKeys(ctx)) },
		"SScan":      func(c caller) error { return firstErr(c.SScan(ctx, "k")) },
		"HScan":      func(c caller) error { return firstErr(c.HScan(ctx, "k")) },
		"ZScan":      func(c caller) error { return firstErr(c.ZScan(ctx, "k")) },
		"Pipeline":   func(c caller) error { return c.Pipeline(ctx, func(Pipeline) error { return nil }) },
		"Tx":         func(c caller) error { return c.Tx(ctx, func(Tx) error { return nil }) },
		"Watch":      func(c caller) error { return c.Watch(ctx, []string{"k"}, func(*Conn) error { return nil }) },
	}
	for name, run := range commanderCalls(ctx, func() Command { return ping }, nil) {
		nilCalls[name] = func(c caller) error { return run(c) }
	}
	for name, call := range nilCalls {
		for _, c := range []caller{conn, cli, (*Conn)(nil), &Conn{}, (*Client)(nil), &Client{}} {
			if err := call(c); err != errNilCtx {
				t.Errorf("%T.%s: %v", c, name, err)
			}
		}
	}
	for _, cl := range []*Client{cli, (*Client)(nil), &Client{}} {
		for name, err := range map[string]error{
			"Client.WithConn":   cl.WithConn(ctx, func(*Conn) error { return nil }),
			"Client.Dial":       func() error { _, e := cl.Dial(ctx); return e }(),
			"Client.Subscribe":  func() error { _, e := cl.Subscribe(ctx, "ch"); return e }(),
			"Client.PSubscribe": func() error { _, e := cl.PSubscribe(ctx, "ch*"); return e }(),
			"Client.Monitor":    firstErr(cl.Monitor(ctx)),
		} {
			if err != errNilCtx {
				t.Errorf("%T.%s: %v", cl, name, err)
			}
		}
	}
	for name, err := range map[string]error{
		"Dial":    func() error { _, e := Dial(ctx, "localhost:6379"); return e }(),
		"DialURL": func() error { _, e := DialURL(ctx, "redis://localhost:6379"); return e }(),
	} {
		if err != errNilCtx {
			t.Errorf("%s: %v", name, err)
		}
	}
	if wire.written.Len() != 0 || dials != 0 || errNilCtx.Error() != "redisgo: invalid argument: nil ctx: pass context.Background()" {
		t.Fatalf("sent=%q dials=%d err=%q", wire.written.String(), dials, errNilCtx)
	}

	subCli, _, pushes := pubsubClient(t, tconfirm("subscribe", "ch"), 0)
	defer close(pushes)
	sub, err := subCli.Subscribe(context.Background(), "ch")
	mustNoErr(t, err)
	defer sub.Close()
	for name, err := range map[string]error{
		"Subscribe":    sub.Subscribe(ctx, "a"),
		"PSubscribe":   sub.PSubscribe(ctx, "a*"),
		"Unsubscribe":  sub.Unsubscribe(ctx, "ch"),
		"PUnsubscribe": sub.PUnsubscribe(ctx, "a*"),
		"Receive":      func() error { _, e := sub.Receive(ctx); return e }(),
		"ReceiveReply": sub.ReceiveReply(ctx, func(*Reply) error { return nil }),
	} {
		if err != errNilCtx {
			t.Errorf("Subscription.%s: %v", name, err)
		}
	}
	pushes <- tpush("message", "ch", "hi")
	if m, err := sub.Receive(context.Background()); err != nil || m.Payload != "hi" {
		t.Fatalf("after refusals: %+v, %v", m, err)
	}
}

func TestGoModHasNoRequire(t *testing.T) {
	mod, err := os.ReadFile("go.mod")
	mustNoErr(t, err)
	for line := range strings.Lines(string(mod)) {
		if f := strings.Fields(line); len(f) > 0 && (f[0] == "require" || f[0] == "tool") {
			t.Errorf("go.mod: %s", strings.TrimSpace(line))
		}
	}
}
