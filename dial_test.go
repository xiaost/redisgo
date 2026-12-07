package redisgo

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

type scriptedConn struct {
	chunkConn
	written bytes.Buffer
}

func (c *scriptedConn) Write(b []byte) (int, error) {
	c.written.Write(b)
	return len(b), nil
}

func TestParseDialURL(t *testing.T) {
	customTLS := &tls.Config{ServerName: "redis.example.com"}

	cases := []struct {
		url      string
		ops      []DialOption
		wantAddr string
		wantNet  string
		wantUser string
		wantPass string
		wantDB   int
		wantTLS  bool
	}{
		{"redis://127.0.0.1", nil, "127.0.0.1:6379", "tcp", "", "", 0, false},
		{"redis://:secret@10.0.0.1:6380/3", nil, "10.0.0.1:6380", "tcp", "", "secret", 3, false},
		{"redis://alice:secret@[::1]:6381/1", nil, "[::1]:6381", "tcp", "alice", "secret", 1, false},
		{"redis://[::1]/2", nil, "[::1]:6379", "tcp", "", "", 2, false},
		{"rediss://cache.internal", nil, "cache.internal:6379", "tcp", "", "", 0, true},
		{"rediss://cache.internal:6380?db=4", []DialOption{WithTLSConfig(customTLS), WithDB(5)}, "cache.internal:6380", "tcp", "", "", 5, true},
		{"unix:///tmp/redis.sock", nil, "/tmp/redis.sock", "unix", "", "", 0, false},
		{"unix://alice:pw@/var/run/redis.sock?db=2", nil, "/var/run/redis.sock", "unix", "alice", "pw", 2, false},
	}

	for _, tc := range cases {
		addr, base, err := parseDialURL(tc.url)
		if err != nil {
			t.Fatalf("%q: unexpected error %v", tc.url, err)
		}
		o, err := applyDialOptions(base, tc.ops)
		if err != nil {
			t.Fatalf("%q: applyDialOptions: %v", tc.url, err)
		}
		if addr != tc.wantAddr || o.network != tc.wantNet || o.username != tc.wantUser ||
			o.password != tc.wantPass || o.db != tc.wantDB || (o.tlsConfig != nil) != tc.wantTLS {
			t.Fatalf("%q: got addr=%q net=%q user=%q pass=%q db=%d tls=%v",
				tc.url, addr, o.network, o.username, o.password, o.db, o.tlsConfig != nil)
		}
	}

	bad := []string{
		"://bad",
		"http://127.0.0.1:6379",
		"redis://:6379",
		"redis://127.0.0.1/abc",
		"redis://127.0.0.1/-1",
		"redis://127.0.0.1/1/2",
		"redis://127.0.0.1/1?db=2",
		"redis://127.0.0.1?db=",
		"redis://127.0.0.1?db=1&db=2",
		"redis://127.0.0.1?database=2",
		"redis://127.0.0.1?tls=true",
		"redis://127.0.0.1?timeout=5s",
		"unix://",
		"unix:///tmp/redis.sock?db=bad",
		"unix:///tmp/redis.sock?db=%ZZ",
		"unix:///tmp/redis.sock?db=",
		"unix:///tmp/redis.sock?unknown=1",
	}
	for _, u := range bad {
		if _, _, err := parseDialURL(u); err == nil {
			t.Errorf("%q: expected parse error", u)
		}
		if _, err := OpenURL(u); err == nil {
			t.Errorf("OpenURL(%q): expected error", u)
		}
	}
}

func TestInitConnHandshake(t *testing.T) {
	sc := &scriptedConn{chunkConn: chunkConn{data: []byte("+OK\r\n+OK\r\n+OK\r\n+PONG\r\n")}}
	o, err := applyDialOptions(defaultDialOptions, []DialOption{
		WithReadTimeout(0),
		WithWriteTimeout(0),
		WithUsername("alice"),
		WithPassword("secret"),
		WithDB(3),
		WithClientName("app1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := initConn(context.Background(), sc, o)
	if err != nil {
		t.Fatal(err)
	}
	want := tcmd(tstr("AUTH"), tstr("alice"), tstr("secret")) +
		tcmd(tstr("SELECT"), tstr("3")) +
		tcmd(tstr("CLIENT"), tstr("SETNAME"), tstr("app1"))
	if sc.written.String() != want {
		t.Fatalf("unexpected handshake commands:\nwant: %q\ngot:  %q", want, sc.written.String())
	}
	// Ensure handshake state is cleared by Client as base state.
	cli, err := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return c, nil
	}), WithMaxIdle(1))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	if err := cli.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := cli.Stats(); st.Idle != 1 || st.Open != 1 || st.InUse != 0 {
		t.Fatalf("pooled conn from handshake should be reused: %+v", st)
	}

	// Password-only AUTH omits username.
	sc2 := &scriptedConn{chunkConn: chunkConn{data: []byte("+OK\r\n")}}
	o2, _ := applyDialOptions(defaultDialOptions, []DialOption{
		WithReadTimeout(0), WithWriteTimeout(0), WithPassword("pw"),
	})
	c2, err := initConn(context.Background(), sc2, o2)
	if err != nil {
		t.Fatal(err)
	}
	c2.Close()
	if got := sc2.written.String(); got != tcmd(tstr("AUTH"), tstr("pw")) {
		t.Fatalf("expect password-only AUTH, got %q", got)
	}
}

func TestInitConnHandshakeErrorClosesConn(t *testing.T) {
	sc := &scriptedConn{chunkConn: chunkConn{data: []byte("-WRONGPASS invalid\r\n+OK\r\n")}}
	o, _ := applyDialOptions(defaultDialOptions, []DialOption{
		WithReadTimeout(0),
		WithWriteTimeout(0),
		WithPassword("bad"),
		WithDB(1),
	})
	_, err := initConn(context.Background(), sc, o)
	var re RedisError
	if !errors.As(err, &re) || re.Code() != "WRONGPASS" {
		t.Fatalf("expect WRONGPASS RedisError, got %v", err)
	}
	if !sc.closed {
		t.Fatal("failed handshake must close underlying net.Conn")
	}

	// Canceled ctx closes conn even when no handshake commands are needed.
	sc2 := &scriptedConn{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := initConn(ctx, sc2, defaultDialOptions); err != context.Canceled {
		t.Fatalf("expect Canceled, got %v", err)
	}
	if !sc2.closed {
		t.Fatal("canceled ctx must close underlying net.Conn")
	}
}

func TestInitConnCtxDeadline(t *testing.T) {
	client, server := net.Pipe()
	go io.Copy(io.Discard, server)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	o, _ := applyDialOptions(defaultDialOptions, []DialOption{WithPassword("pw")})
	_, err := initConn(ctx, client, o)
	if err != context.DeadlineExceeded {
		t.Fatalf("expect DeadlineExceeded, got %v", err)
	}
}

func TestInitConnDialTimeoutAndCanceledWithAuth(t *testing.T) {
	sc := &scriptedConn{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	o, _ := applyDialOptions(defaultDialOptions, []DialOption{WithPassword("pw")})
	if _, err := initConn(ctx, sc, o); err != context.Canceled {
		t.Fatalf("expect Canceled, got %v", err)
	}
	if !sc.closed || sc.written.Len() != 0 {
		t.Fatalf("canceled ctx wrote=%d closed=%v", sc.written.Len(), sc.closed)
	}

	client, server := net.Pipe()
	go io.Copy(io.Discard, server)
	o2, _ := applyDialOptions(defaultDialOptions, []DialOption{
		WithReadTimeout(0),
		WithWriteTimeout(0),
		WithDialTimeout(25 * time.Millisecond),
		WithPassword("pw"),
	})
	_, err := initConn(context.Background(), client, o2)
	if !errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expect os.ErrDeadlineExceeded from dialTimeout, got %v", err)
	}
}

func TestOptionsValidationAndNetDialer(t *testing.T) {
	// Nil net.Conn rejected.
	if _, err := NewConn(nil); err == nil {
		t.Fatal("expect error on nil net.Conn")
	}
	// Empty addr without WithDialer rejected.
	if _, err := Open(""); err == nil {
		t.Fatal("expect error on empty addr")
	}
	// Negative options rejected.
	if _, err := Open("127.0.0.1:6379", WithDB(-1)); err == nil {
		t.Fatal("expect error on negative db")
	}
	if _, err := Open("127.0.0.1:6379", WithTimeout(-time.Second)); err == nil {
		t.Fatal("expect error on negative timeout")
	}
	if _, err := Open("127.0.0.1:6379", WithHealthCheck(-time.Second)); err == nil {
		t.Fatal("expect error on negative healthCheck")
	}
	if _, err := NewConn(&FakeConn{}, WithReadBuffer(-1)); err == nil {
		t.Fatal("expect error on negative read buffer")
	}
	// WithDialer rejects the settings its DialFunc would ignore.
	dialer := WithDialer(func(ctx context.Context) (*Conn, error) { return NewConn(&FakeConn{}) })
	if _, err := Open("", dialer, WithMaxIdle(1)); err != nil {
		t.Fatal(err)
	}
	for name, open := range map[string]func() (*Client, error){
		"address":     func() (*Client, error) { return Open("127.0.0.1:6379", dialer) },
		"dial option": func() (*Client, error) { return Open("", dialer, WithPassword("pw")) },
		"conn option": func() (*Client, error) { return Open("", WithTimeout(time.Second), dialer) },
		"URL":         func() (*Client, error) { return OpenURL("redis://127.0.0.1:6379/1", dialer) },
	} {
		if _, err := open(); err != errDialerConflict {
			t.Fatalf("WithDialer with %s: expect errDialerConflict, got %v", name, err)
		}
	}
	// Zero buffer sizes select the defaults, for reads as for writes.
	zc, err := NewConn(&FakeConn{}, WithReadBuffer(0), WithWriteBuffer(0))
	if err != nil {
		t.Fatal(err)
	}
	if zc.br.sz != defaultConnOptions.rbuf || zc.bw.Size() != defaultConnOptions.wbuf {
		t.Fatalf("expect default buffers, got rbuf=%d wbuf=%d", zc.br.sz, zc.bw.Size())
	}
	zc.Close()
	// Nil options safely skipped.
	c, err := NewConn(&FakeConn{}, nil, WithTimeout(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	c.Close()

	// Stratified options compile-time check: ConnOption fits Dial & Open; DialOption fits Open.
	var co ConnOption = WithTimeout(12 * time.Second)
	var do DialOption = WithPassword("pw")
	cfg := &tls.Config{ServerName: "orig"}
	cli, err := Open("127.0.0.1:6379", nil, co, do, WithTLSConfig(cfg), WithMaxIdle(50), WithMaxActive(10))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	// MaxIdle clamped to MaxActive.
	if cli.maxIdle != 10 {
		t.Fatalf("expect maxIdle clamped to 10, got %d", cli.maxIdle)
	}
	// Open clones tlsConfig so later caller mutations do not affect cli.
	cfg.ServerName = "mutated"
	if cli.dialOpts.tlsConfig.ServerName != "orig" {
		t.Fatalf("tlsConfig was not cloned: %q", cli.dialOpts.tlsConfig.ServerName)
	}

	// WithNetDialer runs custom transport + Redis handshake.
	var gotNet, gotAddr string
	sc := &scriptedConn{chunkConn: chunkConn{data: []byte("+OK\r\n+PONG\r\n")}}
	conn, err := Dial(context.Background(), "redis.local:6379",
		WithPassword("s3cr3t"),
		WithReadTimeout(0),
		WithWriteTimeout(0),
		WithNetDialer(func(ctx context.Context, network, addr string) (net.Conn, error) {
			gotNet, gotAddr = network, addr
			return sc, nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if gotNet != "tcp" || gotAddr != "redis.local:6379" {
		t.Fatalf("unexpected dial args: %q %q", gotNet, gotAddr)
	}
	if s, err := conn.String(context.Background(), "PING"); err != nil || s != "PONG" {
		t.Fatalf("PING failed: %q %v", s, err)
	}
	if !strings.HasPrefix(sc.written.String(), tcmd(tstr("AUTH"), tstr("s3cr3t"))) {
		t.Fatalf("expected AUTH handshake: %q", sc.written.String())
	}

	// WithNetDialer returning (nil, nil) returns error cleanly.
	if _, err := Dial(context.Background(), "redis.local:6379",
		WithNetDialer(func(ctx context.Context, network, addr string) (net.Conn, error) {
			return nil, nil
		}),
	); err == nil {
		t.Fatal("expect error when net dialer returns (nil, nil)")
	}

	// WithDialTimeout applies a deadline to the ctx passed into WithNetDialer.
	var sawDeadline time.Time
	var hadDeadline bool
	_, _ = Dial(context.Background(), "redis.local:6379",
		WithDialTimeout(200*time.Millisecond),
		WithNetDialer(func(ctx context.Context, network, addr string) (net.Conn, error) {
			sawDeadline, hadDeadline = ctx.Deadline()
			return nil, errors.New("stop")
		}),
	)
	if !hadDeadline || time.Until(sawDeadline) > 300*time.Millisecond {
		t.Fatalf("expected ~200ms deadline on netDialer ctx, had=%v rem=%v", hadDeadline, time.Until(sawDeadline))
	}
}

func TestDialTimeoutCoversConnectAndHandshake(t *testing.T) {
	const connect, timeout = 300 * time.Millisecond, 400 * time.Millisecond
	client, server := net.Pipe()
	defer server.Close()
	go io.Copy(io.Discard, server) // AUTH is never answered

	start := time.Now()
	_, err := Dial(context.Background(), "127.0.0.1:6379",
		WithNetDialer(func(ctx context.Context, network, addr string) (net.Conn, error) {
			time.Sleep(connect)
			return client, nil
		}),
		WithDialTimeout(timeout), WithPassword("pw"), WithTimeout(0))
	if err == nil {
		t.Fatal("expect a handshake timeout")
	}
	// The handshake gets the 100ms connecting left, not another 400ms.
	if d := time.Since(start); d < timeout || d > connect+timeout-50*time.Millisecond {
		t.Fatalf("expect Dial to fail after about %v, took %v (%v)", timeout, d, err)
	}
}
