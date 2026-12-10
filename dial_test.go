package redisgo

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"math"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"
	"testing/synctest"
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
		{"unix://alice:p&k=v@/tmp/a&b=c.sock?db=2", nil, "/tmp/a&b=c.sock", "unix", "alice", "p&k=v", 2, false},
		{"unix://al%40ice:p%40ss@/run/redis%401.sock?db=2", nil, "/run/redis@1.sock", "unix", "al@ice", "p@ss", 2, false},
		{"unix://:pw@/run/local sockets/%40redis.sock", nil, "/run/local sockets/@redis.sock", "unix", "", "pw", 0, false},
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
	_, err := Dial(context.Background(), "cache:6379",
		WithNetDialer(func(context.Context, string, string) (net.Conn, error) { return client, nil }),
		WithReadTimeout(0),
		WithWriteTimeout(0),
		WithDialTimeout(25*time.Millisecond),
		WithPassword("pw"),
	)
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
	synctest.Test(t, func(t *testing.T) {
		const connect, timeout = 3 * time.Second, 4 * time.Second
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
		if elapsed := time.Since(start); !errors.Is(err, os.ErrDeadlineExceeded) || elapsed != timeout {
			t.Fatalf("expected handshake timeout after %v, got %v after %v", timeout, err, elapsed)
		}
	})
}

func TestTLSConfigNilRefused(t *testing.T) {
	// A nil config is no TLS in go-redis and the defaults in crypto/tls: it
	// is refused, and does not turn off the TLS of a rediss URL.
	ctx := context.Background()
	const want = "redisgo: WithTLSConfig(nil) may mean TLS or none: pass &tls.Config{} for TLS with the defaults, or leave the option out"
	var cfg *tls.Config
	if cli, err := Open("localhost:6379", WithTLSConfig(cfg)); err == nil || err.Error() != want || cli != nil {
		t.Errorf("Open: got %v", err)
	}
	if cli, err := OpenURL("rediss://localhost:6379", WithTLSConfig(cfg)); err == nil || err.Error() != want || cli != nil {
		t.Errorf("OpenURL: got %v", err)
	}
	if c, err := Dial(ctx, "localhost:6379", WithTLSConfig(cfg)); err == nil || err.Error() != want || c != nil {
		t.Errorf("Dial: got %v", err)
	}
	if c, err := DialURL(ctx, "rediss://localhost:6379", WithTLSConfig(cfg)); err == nil || err.Error() != want || c != nil {
		t.Errorf("DialURL: got %v", err)
	}
	if cli, err := Open("localhost:6379", WithTLSConfig(&tls.Config{}), WithTLSConfig(cfg)); err == nil || err.Error() != want || cli != nil {
		t.Errorf("Open: got %v", err)
	}
	// The last one counts.
	cli, err := Open("localhost:6379", WithTLSConfig(cfg), WithTLSConfig(&tls.Config{}))
	if err != nil || cli.dialOpts.tlsConfig == nil {
		t.Fatalf("got %v", err)
	}
	cli.Close()
}

func TestTLSOverNetDialer(t *testing.T) {
	// The TLS of a rediss URL runs on the conn of a net dialer: the first
	// record written is a handshake.
	cw := &captureWriteConn{}
	dialer := WithNetDialer(func(ctx context.Context, network, addr string) (net.Conn, error) { return cw, nil })
	c, err := DialURL(context.Background(), "rediss://localhost:6379", dialer)
	if err == nil || c != nil || cw.buf.Len() == 0 || cw.buf.Bytes()[0] != 0x16 {
		t.Fatalf("got %v, with %d bytes written: %x", err, cw.buf.Len(), cw.buf.Bytes()[:min(cw.buf.Len(), 5)])
	}
}

func TestNilConnRefused(t *testing.T) {
	// A nil pointer in a net.Conn, as that of a dial whose error was not
	// looked at, is nil: its methods panic.
	var tc *net.TCPConn
	if c, err := NewConn(tc); err == nil || err.Error() != "redisgo: nil net.Conn" || c != nil {
		t.Errorf("NewConn: got %v", err)
	}
	// A net.Conn that is no pointer is none.
	if c, err := NewConn(struct{ net.Conn }{&FakeConn{}}); err != nil || c == nil {
		t.Errorf("NewConn: got %v", err)
	}
	dialer := WithNetDialer(func(ctx context.Context, network, addr string) (net.Conn, error) { return tc, nil })
	if c, err := Dial(context.Background(), "localhost:6379", dialer); err == nil || err.Error() != "redisgo: net dialer returned nil conn" || c != nil {
		t.Errorf("Dial: got %v", err)
	}
}

func TestSizeOptionsBounded(t *testing.T) {
	// A size that cannot be allocated is refused: it was a panic, of Open
	// for the pool and of the first dial for a buffer.
	for name, op := range map[string]Option{
		"redisgo: max idle over 65536, the most that a pool keeps: pass at most that":                         WithMaxIdle(math.MaxInt),
		"redisgo: buffer size over 512MB, which no reply or argument of Redis is: pass at most that":          WithReadBuffer(math.MaxInt),
		"redisgo: buffer size over 512MB, which no reply or argument of Redis is: pass at most that\x00write": WithWriteBuffer(maxLen + 1),
	} {
		want, _, _ := strings.Cut(name, "\x00")
		if cli, err := Open("localhost:6379", op); err == nil || err.Error() != want || cli != nil {
			t.Errorf("Open: got %v, want %v", err, want)
		}
	}
	if c, err := NewConn(&FakeConn{}, WithReadBuffer(math.MaxInt)); err == nil || c != nil {
		t.Errorf("NewConn: got %v", err)
	}
	if c, err := Dial(context.Background(), "localhost:6379", WithWriteBuffer(math.MaxInt)); err == nil || c != nil {
		t.Errorf("Dial: got %v", err)
	}
	// No more connections are idle than there are, so the limit on these
	// is the one that counts.
	for _, ops := range [][]Option{{WithMaxIdle(maxIdleConns + 1)}, {WithMaxIdle(math.MaxInt), WithMaxActive(maxIdleConns + 1)}} {
		if cli, err := Open("localhost:6379", ops...); err == nil || !strings.HasPrefix(err.Error(), "redisgo: max idle over 65536") || cli != nil {
			t.Errorf("Open: got %v", err)
		}
	}
	cli, err := Open("localhost:6379")
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	if c, err := cli.Dial(context.Background(), WithReadBuffer(math.MaxInt)); err == nil || !strings.HasPrefix(err.Error(), "redisgo: buffer size over 512MB") || c != nil {
		t.Errorf("Client.Dial: got %v", err)
	}
	for _, ops := range [][]Option{
		{WithMaxIdle(maxIdleConns)},
		{WithReadBuffer(maxLen), WithWriteBuffer(maxLen)},
		{WithMaxIdle(math.MaxInt), WithMaxActive(8)},
		{WithMaxActive(math.MaxInt)},
	} {
		cli, err := Open("localhost:6379", ops...)
		if err != nil {
			t.Fatalf("got %v", err)
		}
		cli.Close()
	}
}

func TestURLErrorHidesPassword(t *testing.T) {
	// A password that is not escaped is the usual reason a URL does not
	// parse, or parses with part of the password as its port, database, or
	// query: the error has none of it, and says what to write.
	ctx := context.Background()
	for raw, want := range map[string]string{
		"redis://user:s3cr%et@localhost:6379":     errURLUser.Error(),
		"redis://user:s3/cret@localhost:6379":     errURLUser.Error(),
		"redis://:s3#cret@localhost:6379":         errURLUser.Error(),
		"redis://user:12?s3cret@localhost:6379":   errURLUser.Error(),
		"redis://user:12/s3cret@localhost:6379":   errURLUser.Error(),
		"rediss://user:a@b/s3cret@localhost:6379": errURLUser.Error(),
		// The path of a socket begins after the host, which there is none
		// of: a password is no part of the path.
		"unix://:/s3cret@/run/redis.sock":       errURLUser.Error(),
		"unix://user:12/s3cret@/run/redis.sock": errURLUser.Error(),
		"unix://:/s3cret?more@/run/redis.sock":  errURLUser.Error(),
		"unix://:12#s3cret@/run/redis.sock":     errURLUser.Error(),
		"unix://run/redis.sock":                 `redisgo: a unix URL has no host: write the path of the socket after "unix://", as in "unix:///run/redis.sock"`,
		"unix://user:s3cret@run/redis.sock":     `redisgo: a unix URL has no host: write the path of the socket after "unix://", as in "unix:///run/redis.sock"`,
		// Nor is it known where the password ends with an "@" in the path
		// of a URL that has a user, or after the path.
		"unix://user:p@/x?s3cret@/run/redis.sock":    errURLUser.Error(),
		"unix://user:p@/x?db=s3cret@/run/redis.sock": errURLUser.Error(),
		"unix://user:p@/s3cret@/run/redis.sock":      errURLUser.Error(),
		"unix://user:p@/run/%40redis@1.sock":         errURLUser.Error(),
		"unix:///run/redis.sock?db=1@":               errURLUser.Error(),
		"unix:///run/redis.sock#a@b":                 errURLUser.Error(),
		// What follows a "#" would be left out, and dial another socket or
		// select another database.
		"unix:///run/redis#1.sock":  `redisgo: "#" in URL, which no part of it follows: write "%23" for one in a path, a user, or a password`,
		"redis://localhost:6379#/3": `redisgo: "#" in URL, which no part of it follows: write "%23" for one in a path, a user, or a password`,
		"unix:///run/redis#":        `redisgo: "#" in URL, which no part of it follows: write "%23" for one in a path, a user, or a password`,
		"redis://localhost:6379/1#": `redisgo: "#" in URL, which no part of it follows: write "%23" for one in a path, a user, or a password`,
		// A URL without a scheme, as an address is.
		"127.0.0.1:6379":               errURLScheme.Error(),
		"localhost":                    errURLScheme.Error(),
		"":                             errURLScheme.Error(),
		":s3cret@localhost:6379":       errURLScheme.Error(),
		"s3 cret@localhost:6379":       errURLScheme.Error(),
		"//user:s3cret@localhost:port": errURLScheme.Error(),
		// Which colon of an IPv6 host without brackets begins the port is
		// not known: it dialed the port 1 of the host ":".
		"redis://::1":             `redisgo: an IPv6 host in a URL goes in brackets, as in "redis://[::1]:6379"`,
		"redis://::1/0":           `redisgo: an IPv6 host in a URL goes in brackets, as in "redis://[::1]:6379"`,
		"redis://::1:6379":        `redisgo: an IPv6 host in a URL goes in brackets, as in "redis://[::1]:6379"`,
		"rediss://2001:db8::1":    `redisgo: an IPv6 host in a URL goes in brackets, as in "redis://[::1]:6379"`,
		"redis://user:s3cret@::1": `redisgo: an IPv6 host in a URL goes in brackets, as in "redis://[::1]:6379"`,
		"redis://local:host:6379": `redisgo: address is not a host and a port, as in "localhost:6379"`,
		// A reason that is not in the user and password, without what
		// url.Parse quotes of the URL.
		"redis://user:s3cret@localhost:port":   "redisgo: invalid URL: invalid port after host",
		"redis://user:s3cret@local host:6379":  "redisgo: invalid URL: invalid character in host name",
		"redis://user:s3cret@[::1:6379":        "redisgo: invalid URL: missing ']' in host",
		"redis://user:s3cret@localhost:6379\n": "redisgo: invalid URL: net/url: invalid control character in URL",
		"redis://user:s3cr%et@localhost:port":  "redisgo: invalid URL: invalid port after host",
		"redis://:s3cret":                      "redisgo: invalid URL: invalid port after host",
		"redis://localhost:6379/%s3cret":       "redisgo: invalid URL: invalid URL escape",
		// What Open refuses of an address, of the one in a URL.
		"redis://localhost:99999":           `redisgo: address is not a host and a port, as in "localhost:6379"`,
		"redis://host1:6379,host2:6380":     `redisgo: address is a list: pass one host and port, and any setting in it as an option, as WithPassword`,
		"localhost:6379":                    `redisgo: unsupported URL scheme: a URL begins with "redis://", "rediss://", or "unix://"`,
		"redis://localhost:6379?password=x": `redisgo: unsupported URL query parameter: a URL takes db alone, and options set the rest`,
	} {
		cli, err := OpenURL(raw)
		if err == nil || err.Error() != want || cli != nil {
			t.Errorf("OpenURL(%q): got %v, want %v", raw, err, want)
		}
		if c, err := DialURL(ctx, raw); err == nil || err.Error() != want || c != nil {
			t.Errorf("DialURL(%q): got %v, want %v", raw, err, want)
		}
		if strings.Contains(want, "cret") {
			t.Errorf("%q: the error has the password: %v", raw, want)
		}
	}
	// The address of a URL is checked after the options, as that of Open
	// is: it is theirs to check with a dialer.
	failed := errors.New("dial failed")
	dialer := WithNetDialer(func(ctx context.Context, network, addr string) (net.Conn, error) { return nil, failed })
	if cli, err := OpenURL("redis://localhost:99999", dialer); err != nil {
		t.Errorf("OpenURL: got %v", err)
	} else {
		cli.Close()
	}
	if _, err := DialURL(ctx, "redis://localhost:99999", dialer); !errors.Is(err, failed) {
		t.Errorf("DialURL: got %v", err)
	}
	if _, err := OpenURL("redis://localhost:99999", WithDialer(func(ctx context.Context) (*Conn, error) { return nil, failed })); err != errDialerConflict {
		t.Errorf("OpenURL: got %v", err)
	}
	if addr, _, err := parseDialURL("redis://[::1]"); err != nil || addr != "[::1]:6379" {
		t.Errorf("got %q, %v", addr, err)
	}
	if addr, _, err := parseDialURL("unix:///run/redis%231.sock"); err != nil || addr != "/run/redis#1.sock" {
		t.Errorf("got %q, %v", addr, err)
	}
	// A socket takes a user and a password as a host does.
	if addr, o, err := parseDialURL("unix://user:s3cret@/run/redis.sock"); err != nil || addr != "/run/redis.sock" || o.username != "user" || o.password != "s3cret" || o.network != "unix" {
		t.Errorf("got %q, %q, %q, %v", addr, o.username, o.password, err)
	}
	if s := errURLUser.Error(); !strings.HasSuffix(s, "escape the user and password as url.UserPassword(user, password).String() does, or pass them with WithUsername and WithPassword") {
		t.Errorf("got %q", s)
	}
	// What it says to write parses, to that password.
	const password = "s3/cr%et?#@"
	raw := "redis://" + url.UserPassword("user", password).String() + "@localhost:6379"
	if _, o, err := parseDialURL(raw); err != nil || o.username != "user" || o.password != password {
		t.Errorf("parseDialURL(%q): got %q, %q, %v", raw, o.username, o.password, err)
	}
	// A URL without them has the reason, without the URL.
	_, err := OpenURL("redis://local host:6379")
	if err == nil || !strings.HasPrefix(err.Error(), "redisgo: invalid URL: invalid character") || strings.Contains(err.Error(), "local host") {
		t.Errorf("got %v", err)
	}
	// An "@" in the path of a socket is no user.
	if addr, _, err := parseDialURL("unix:///run/redis@1.sock"); err != nil || addr != "/run/redis@1.sock" {
		t.Errorf("got %q, %v", addr, err)
	}
}

func TestAddressErrorsDoNotEchoCredentials(t *testing.T) {
	const user, password = "private-user", "private-pass"
	for _, tc := range []struct {
		url bool
		raw string
	}{
		{false, "redis://" + user + ":" + password},
		{false, "localhost:6379#password=" + password},
		{false, "password=" + password + ",localhost:6379"},
		{false, user + "://@localhost:6379"},
		{true, user + ":" + password + "@localhost:6379"},
		{true, "redis://localhost&password=" + password + ":6379"},
		{true, "redis://localhost:6379&password=" + password},
		{true, "redis://localhost/" + password},
		{true, "rediss://localhost?db=" + password},
		{true, "unix:///run/redis.sock?" + password + "=1"},
		{true, "redis://" + user + ":" + password + "@localhost:99999"},
		{true, "redis://" + user + ":" + password + "@localhost:" + password},
		{true, "redis://[::" + password + "]:6379"},
	} {
		var openErr, dialErr error
		if tc.url {
			_, openErr = OpenURL(tc.raw)
			_, dialErr = DialURL(t.Context(), tc.raw)
		} else {
			_, openErr = Open(tc.raw)
			_, dialErr = Dial(t.Context(), tc.raw)
		}
		for _, err := range []error{openErr, dialErr} {
			if err == nil || strings.Contains(err.Error(), user) || strings.Contains(err.Error(), password) {
				t.Errorf("address %q: expected an error without credentials, got %v", tc.raw, err)
			}
		}
	}
}

func TestIPv6ZoneWithSpaces(t *testing.T) {
	const addr = "[fe80::1%Local Area Connection]:6380"
	for _, raw := range []string{addr, "redis://[fe80::1%25Local%20Area%20Connection]:6380"} {
		var cli *Client
		var err error
		if raw == addr {
			cli, err = Open(raw)
		} else {
			cli, err = OpenURL(raw)
		}
		if err != nil {
			t.Errorf("%q: %v", raw, err)
			continue
		}
		if cli.addr != addr {
			t.Errorf("%q: got %q, want %q", raw, cli.addr, addr)
		}
		cli.Close()
	}
	for _, raw := range []string{"host%Local Area:6380", "[fe80:: 1%Local Area]:6380", "[fe80::1%Local\tArea]:6380", "[fe80::1%Local@Area]:6380"} {
		if cli, err := Open(raw); err == nil {
			cli.Close()
			t.Errorf("Open(%q): expected invalid host", raw)
		}
	}
}

func TestAddressChecked(t *testing.T) {
	// Open does not dial, so an address that no dial gets through with
	// would fail on the first command only: Open refuses it, and says what
	// to write. Dial says the same.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for want, addrs := range map[string][]string{
		`redisgo: address is not a host and a port, as in "localhost:6379"`: {
			"localhost", "localhost:", "[::1]", "localhost:6379 ", " localhost:6379", "localhost:6379:1",
			"[local:host]:6379", "[2001:db8:]:6379", "[::g]:6379", "tcp:localhost:6379", "1x://localhost:6379",
			"localhost:a#b", "localhost:a[b]", "localhost:rédis", "local\x00host:6379", "local\x7fhost:6379",
			"localhost:65536", "localhost:cl/1", "local?host:6379", "local#host:6379", "local\thost:6379",
			"localhost:6379-6380", "localhost:99999/0", "localhost:/6379", "localhost:99999", "localhost:-1", "local/host:6379",
			"localhost&password=private-pass:6379", "localhost&private-pass:6379", "localhost=private-pass:6379",
			"127.0.0.1:6379&password=private-pass", "localhost:redis&private-pass", "localhost:redis=private-pass",
		},
		`redisgo: address has an IPv6 host, which goes in brackets, as in "[::1]:6379"`: {
			"::1", "::1:6379", "2001:db8::1:6379", "1:2:3:4:5:6:7:8:6379", "fe80::1%eth0:6379",
		},
		"redisgo: address is a URL: use OpenURL": {
			"redis://localhost:6379/0", "rediss://localhost:6379", "REDIS://localhost:6379", "Rediss://localhost:6379",
			"UNIX:///run/redis.sock", "redis://user:secret@localhost:6379", "redis://user:se?cret@localhost:6379",
			"redis://localhost:6379?password=secret",
		},
		`redisgo: address looks like a malformed Redis URL: use OpenURL with "redis://", or pass the host and port alone`: {
			"redis:/private-user:private-pass", "REDIS:private-user:private-pass@localhost:6379",
		},
		`redisgo: address looks like a malformed Redis URL: use OpenURL with "rediss://", or pass the host and port alone`: {
			"rediss:private-user:private-pass", "Rediss:/private-user:private-pass@localhost:6380",
		},
		"redisgo: address has an unsupported URL scheme: pass its host and port alone": {
			"h2c://localhost:6379", "tcp://localhost:6379",
		},
		`redisgo: address names a socket: pass its path alone, with WithNetwork("unix")`: {"unix:/run/redis.sock"},
		`redisgo: address holds a user or password: use OpenURL with "redis://" before it, or pass them with WithUsername and WithPassword`: {
			"user:secret@localhost:6379", "user@localhost:6379", "user:secret@localhost:6379?db=1", "user:secret@localhost",
			"user:se?cret@localhost:6379", "localhost:6379?password=se@cret", "user:secret@tcp://localhost:6379",
		},
		`redisgo: address is the path of a socket, or holds a user or password: pass the path alone with WithNetwork("unix"), or the user and password with WithUsername and WithPassword`: {
			`user:se\cret@localhost:6379`, `DOM\user:secret@localhost:6379`, `DOM\user:secret@localhost`, "/secret@localhost:6379",
			"/secret@localhost", ".user:secret@localhost:6379", "u:/secret@localhost:6379/0", `us\er:se?cret@localhost:6379`,
			"/run/redis@1.sock", "/var/run/redis@prod:6379.sock", "unix:secret@localhost:6379", "unix:user:secret@localhost:6379",
			"unix:/run/redis@1.sock",
		},
		`redisgo: address has more after its port: use OpenURL with "redis://" before it`: {
			"localhost:6379/0", "localhost:6379?db=1", "localhost:6379?password=secret",
		},
		"redisgo: address is a list: pass one host and port, and any setting in it as an option, as WithPassword": {
			"localhost:6379,password=secret", "localhost:6379,localhost:6380", "localhost:6379;localhost:6380", "host1,host2:6379",
		},
		`redisgo: address is a path: add WithNetwork("unix")`: {
			"/run/redis.sock", "./redis.sock", `C:\redis\redis.sock`, "C:/redis/redis.sock",
		},
	} {
		wantDial := strings.Replace(want, "OpenURL", "DialURL", 1)
		for _, addr := range addrs {
			if cli, err := Open(addr); err == nil || err.Error() != want || cli != nil {
				t.Errorf("Open(%q): got %v, want %q", addr, err, want)
			}
			if c, err := Dial(ctx, addr); err == nil || err.Error() != wantDial || c != nil {
				t.Errorf("Dial(%q): got %v, want %q", addr, err, wantDial)
			}
			if strings.Contains(want, "after its port") {
				if cli, err := OpenURL("redis://" + addr); err == nil {
					if cli.addr != "localhost:6379" {
						t.Errorf("OpenURL(%q): got the address %q", "redis://"+addr, cli.addr)
					}
					cli.Close()
				} else if !strings.Contains(addr, "password") || !strings.HasPrefix(err.Error(), "redisgo: unsupported URL query parameter: ") {
					t.Errorf("OpenURL(%q): %v", "redis://"+addr, err)
				}
			}
		}
	}
	if cli, err := Open("localhost", WithNetwork("tcp4")); err == nil || cli != nil {
		t.Error("tcp4: expect an error for an address without a port")
	}
	for _, addr := range []string{"[::1]:6379", ":6379", "localhost:redis", "redis:6379", "rediss:redis", "redis.example.com:6379", "localhost:0", "[fe80::1%eth0]:65535", "localhost:+6379", "localhost:z39.50", "localhost:3com-tsmux", "localhost:65535", "localhost:whois++", "localhost:a_b", "localhost:sql*net"} {
		cli, err := Open(addr)
		if err != nil {
			t.Fatalf("Open(%q): %v", addr, err)
		}
		cli.Close()
	}
	for _, path := range []string{"redis:/private-user:private-pass", "rediss:private-user:private-pass"} {
		cli, err := Open(path, WithNetwork("unix"))
		if err != nil {
			t.Fatalf("Open(%q, WithNetwork(\"unix\")): %v", path, err)
		}
		if cli.addr != path {
			t.Errorf("Unix socket path: got %q, want %q", cli.addr, path)
		}
		cli.Close()
	}
	// What another network or dialer makes of an address is theirs to say.
	for _, ops := range [][]Option{
		nil,
		{WithNetwork("unix")},
		{WithNetDialer(func(context.Context, string, string) (net.Conn, error) { return nil, io.EOF })},
	} {
		addr := "/run/redis.sock"
		if ops == nil {
			addr = "[::1]:6379"
		}
		cli, err := Open(addr, ops...)
		if err != nil {
			t.Fatalf("Open(%q): %v", addr, err)
		}
		cli.Close()
	}
	if cli, err := OpenURL("redis://localhost"); err != nil {
		t.Fatal(err)
	} else {
		cli.Close()
	}
}
