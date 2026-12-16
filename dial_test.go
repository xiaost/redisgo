package redisgo

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestParseDialURL(t *testing.T) {
	customTLS := &tls.Config{ServerName: "redis.example.com"}
	escapedPw := "s3/cr%et?#@"
	for _, tc := range []struct {
		url                                 string
		ops                                 []DialOption
		wantAddr, wantNet, wantUser, wantPw string
		wantDB                              int
		wantTLS                             bool
	}{
		{"redis://127.0.0.1", nil, "127.0.0.1:6379", "tcp", "", "", 0, false},
		{"redis://[::1]", nil, "[::1]:6379", "tcp", "", "", 0, false},
		{"redis://:secret@10.0.0.1:6380/3", nil, "10.0.0.1:6380", "tcp", "", "secret", 3, false},
		{"redis://alice:secret@[::1]:6381/1", nil, "[::1]:6381", "tcp", "alice", "secret", 1, false},
		{"redis://[::1]/2", nil, "[::1]:6379", "tcp", "", "", 2, false},
		{"redis://" + url.UserPassword("user", escapedPw).String() + "@localhost:6379", nil, "localhost:6379", "tcp", "user", escapedPw, 0, false},
		{"rediss://cache.internal", nil, "cache.internal:6379", "tcp", "", "", 0, true},
		{"rediss://cache.internal:6380?db=4", []DialOption{WithTLSConfig(customTLS), WithDB(5)}, "cache.internal:6380", "tcp", "", "", 5, true},
		{"unix:///tmp/redis.sock", nil, "/tmp/redis.sock", "unix", "", "", 0, false},
		{"unix:///run/redis%231.sock", nil, "/run/redis#1.sock", "unix", "", "", 0, false},
		{"unix:///run/redis@1.sock", nil, "/run/redis@1.sock", "unix", "", "", 0, false},
		{"unix://user:s3cret@/run/redis.sock", nil, "/run/redis.sock", "unix", "user", "s3cret", 0, false},
		{"unix://alice:pw@/var/run/redis.sock?db=2", nil, "/var/run/redis.sock", "unix", "alice", "pw", 2, false},
		{"unix://alice:p&k=v@/tmp/a&b=c.sock?db=2", nil, "/tmp/a&b=c.sock", "unix", "alice", "p&k=v", 2, false},
		{"unix://al%40ice:p%40ss@/run/redis%401.sock?db=2", nil, "/run/redis@1.sock", "unix", "al@ice", "p@ss", 2, false},
		{"unix://:pw@/run/local sockets/%40redis.sock", nil, "/run/local sockets/@redis.sock", "unix", "", "pw", 0, false},
	} {
		addr, base, err := parseDialURL(tc.url)
		if err != nil {
			t.Fatalf("%q: %v", tc.url, err)
		}
		o, err := applyDialOptions(base, tc.ops)
		if err != nil {
			t.Fatalf("%q: %v", tc.url, err)
		}
		if addr != tc.wantAddr || o.network != tc.wantNet || o.username != tc.wantUser ||
			o.password != tc.wantPw || o.db != tc.wantDB || (o.tlsConfig != nil) != tc.wantTLS {
			t.Fatalf("%q: got addr=%q net=%q user=%q pass=%q db=%d tls=%v",
				tc.url, addr, o.network, o.username, o.password, o.db, o.tlsConfig != nil)
		}
	}

	for _, u := range []string{
		"://bad", "http://127.0.0.1:6379", "redis://:6379",
		"redis://127.0.0.1/abc", "redis://127.0.0.1/-1", "redis://127.0.0.1/1/2",
		"redis://127.0.0.1/1?db=2", "redis://127.0.0.1?db=", "redis://127.0.0.1?db=1&db=2",
		"redis://127.0.0.1?database=2", "redis://127.0.0.1?tls=true", "redis://127.0.0.1?timeout=5s",
		"unix://", "unix:///tmp/redis.sock?db=bad", "unix:///tmp/redis.sock?db=%ZZ",
		"unix:///tmp/redis.sock?db=", "unix:///tmp/redis.sock?unknown=1",
	} {
		if _, _, err := parseDialURL(u); err == nil {
			t.Errorf("%q: expected parse error", u)
		}
		if _, err := OpenURL(u); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("OpenURL(%q): got %v", u, err)
		}
		if _, err := DialURL(context.Background(), u); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("DialURL(%q): got %v", u, err)
		}
	}
}

func TestURLErrorHidesPassword(t *testing.T) {
	ctx := context.Background()
	for want, urls := range map[string][]string{
		errURLUser.Error(): {
			"redis://user:s3cr%et@localhost:6379", "redis://user:s3/cret@localhost:6379",
			"redis://:s3#cret@localhost:6379", "redis://user:12?s3cret@localhost:6379",
			"redis://user:12/s3cret@localhost:6379", "rediss://user:a@b/s3cret@localhost:6379",
			"unix://:/s3cret@/run/redis.sock", "unix://user:12/s3cret@/run/redis.sock",
			"unix://:/s3cret?more@/run/redis.sock", "unix://:12#s3cret@/run/redis.sock",
			"unix://user:p@/x?s3cret@/run/redis.sock", "unix://user:p@/x?db=s3cret@/run/redis.sock",
			"unix://user:p@/s3cret@/run/redis.sock", "unix://user:p@/run/%40redis@1.sock",
			"unix:///run/redis.sock?db=1@", "unix:///run/redis.sock#a@b",
		},
		`redisgo: invalid argument: unix URL with a host: write the path of the socket after "unix://", as "unix:///run/redis.sock"`: {
			"unix://run/redis.sock", "unix://user:s3cret@run/redis.sock",
		},
		`redisgo: invalid argument: URL with "#", which ends it: write "%23" for a "#" in a path, a user, or a password`: {
			"unix:///run/redis#1.sock", "redis://localhost:6379#/3", "unix:///run/redis#", "redis://localhost:6379/1#",
		},
		errURLScheme.Error(): {
			"127.0.0.1:6379", "localhost", "", ":s3cret@localhost:6379",
			"s3 cret@localhost:6379", "//user:s3cret@localhost:port", "localhost:6379",
		},
		`redisgo: invalid argument: URL with an IPv6 host out of brackets: put the host in brackets, as "redis://[::1]:6379"`: {
			"redis://::1", "redis://::1/0", "redis://::1:6379", "rediss://2001:db8::1", "redis://user:s3cret@::1",
		},
		`redisgo: invalid argument: address that is no host and port: give a host and a port, as "localhost:6379"`: {
			"redis://local:host:6379", "redis://localhost:99999", "redis://redis:99999", "rediss://rediss:99999", "redis://unix:99999",
		},
		"redisgo: invalid argument: URL with an invalid port: write it as url.Parse takes it": {
			"redis://user:s3cret@localhost:port", "redis://user:s3cr%et@localhost:port", "redis://:s3cret",
		},
		"redisgo: invalid argument: URL with an invalid character in its host: write it as url.Parse takes it":                                       {"redis://user:s3cret@local host:6379"},
		"redisgo: invalid argument: URL with a missing ']' in its host: write it as url.Parse takes it":                                              {"redis://user:s3cret@[::1:6379"},
		"redisgo: invalid argument: URL with a control character: write it as url.Parse takes it":                                                    {"redis://user:s3cret@localhost:6379\n"},
		"redisgo: invalid argument: URL with an invalid percent escape: write it as url.Parse takes it":                                              {"redis://localhost:6379/%s3cret"},
		`redisgo: invalid argument: address that is a list, or holds settings: give one host and port, and the settings as options, as WithPassword`: {"redis://host1:6379,host2:6380"},
		"redisgo: invalid argument: URL with a query parameter other than db: set the others with options":                                           {"redis://localhost:6379?password=x"},
	} {
		for _, raw := range urls {
			cli, oerr := OpenURL(raw)
			c, derr := DialURL(ctx, raw)
			if !errors.Is(oerr, ErrInvalidArgument) || oerr.Error() != want || cli != nil ||
				!errors.Is(derr, ErrInvalidArgument) || derr.Error() != want || c != nil {
				t.Errorf("%q: open=%v dial=%v want=%q", raw, oerr, derr, want)
			}
		}
		if strings.Contains(want, "cret") {
			t.Errorf("error contains password: %q", want)
		}
	}

	const user, password = "private-user", "private-pass"
	for _, raw := range []string{
		user + ":" + password + "@localhost:6379", "redis://localhost&password=" + password + ":6379",
		"redis://localhost:6379&password=" + password, "redis://localhost/" + password,
		"rediss://localhost?db=" + password, "unix:///run/redis.sock?" + password + "=1",
		"redis://" + user + ":" + password + "@localhost:99999",
		"redis://" + user + ":" + password + "@localhost:" + password, "redis://[::" + password + "]:6379",
	} {
		for _, err := range []error{func() error { _, e := OpenURL(raw); return e }(), func() error { _, e := DialURL(ctx, raw); return e }()} {
			if !errors.Is(err, ErrInvalidArgument) || strings.Contains(err.Error(), user) || strings.Contains(err.Error(), password) {
				t.Errorf("%q leaked or wrong err: %v", raw, err)
			}
		}
	}

	failed := errors.New("dial failed")
	dialer := WithNetDialer(func(context.Context, string, string) (net.Conn, error) { return nil, failed })
	if cli, err := OpenURL("redis://localhost:99999", dialer); err != nil {
		t.Errorf("OpenURL: %v", err)
	} else {
		cli.Close()
	}
	if _, err := DialURL(ctx, "redis://localhost:99999", dialer); !errors.Is(err, failed) {
		t.Errorf("DialURL: %v", err)
	}
	if _, err := OpenURL("redis://localhost:99999", WithDialer(func(context.Context) (*Conn, error) { return nil, failed })); err != errDialerURL {
		t.Errorf("OpenURL dialer: %v", err)
	}
	if _, err := OpenURL("redis://local host:6379"); err == nil || !strings.HasPrefix(err.Error(), "redisgo: invalid argument: URL with an invalid character") || strings.Contains(err.Error(), "local host") {
		t.Errorf("local host echoed: %v", err)
	}
	if s := errURLUser.Error(); s != "redisgo: invalid argument: URL whose user or password does not parse, which is not shown: use WithUsername or WithPassword" {
		t.Errorf("errURLUser=%q", s)
	}
}

func TestAddressChecked(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for want, addrs := range map[string][]string{
		`redisgo: invalid argument: address that is no host and port: give a host and a port, as "localhost:6379"`: {
			"localhost", "localhost:", "[::1]", "localhost:6379 ", " localhost:6379", "localhost:6379:1",
			"[local:host]:6379", "[2001:db8:]:6379", "[::g]:6379", "tcp:localhost:6379", "1x://localhost:6379",
			"localhost:a#b", "localhost:a[b]", "localhost:rédis", "local\x00host:6379", "local\x7fhost:6379",
			"localhost:65536", "localhost:cl/1", "local?host:6379", "local#host:6379", "local\thost:6379",
			"localhost:6379-6380", "localhost:99999/0", "localhost:/6379", "localhost:99999", "localhost:-1", "local/host:6379",
			"redis:99999", "rediss:99999", "unix:99999", "redis:-1",
			"localhost&password=private-pass:6379", "localhost&private-pass:6379", "localhost=private-pass:6379",
			"127.0.0.1:6379&password=private-pass", "localhost:redis&private-pass", "localhost:redis=private-pass",
			"host%Local Area:6380", "[fe80:: 1%Local Area]:6380", "[fe80::1%Local\tArea]:6380",
		},
		`redisgo: invalid argument: address with an IPv6 host out of brackets: put the host in brackets, as "[::1]:6379"`: {
			"::1", "::1:6379", "2001:db8::1:6379", "1:2:3:4:5:6:7:8:6379", "fe80::1%eth0:6379",
		},
		"redisgo: invalid argument: address that is a URL: use OpenURL": {
			"redis://localhost:6379/0", "rediss://localhost:6379", "REDIS://localhost:6379", "Rediss://localhost:6379",
			"UNIX:///run/redis.sock", "redis://user:secret@localhost:6379",
		},
		`redisgo: invalid argument: address that looks like a URL, which begins with "redis://" or "rediss://": use OpenURL`: {
			"redis:localhost:6379", "rediss:/localhost:6379", "REDIS:private-user:private-pass@localhost:6379", "Rediss:/private-user:private-pass@localhost:6380",
		},
		"redisgo: invalid argument: URL whose user or password does not parse, which is not shown: use WithUsername or WithPassword": {
			"redis://user:se?cret@localhost:6379", "Rediss:/user:se?cret@localhost:6380",
		},
		"redisgo: invalid argument: URL with a query parameter other than db: set the others with options": {
			"redis://localhost:6379?password=secret", "localhost:6379?password=secret",
		},
		"redisgo: invalid argument: URL with a database that is no number of 0 or more: use WithDB": {
			"localhost:6379/private-pass",
		},
		"redisgo: invalid argument: URL with an invalid port: write it as url.Parse takes it": {
			"redis:/private-user:private-pass", "rediss:private-user:private-pass",
		},
		`redisgo: invalid argument: URL without a host: give a host, as "redis://localhost:6379"`: {
			"redis:", "rediss:/",
		},
		`redisgo: invalid argument: unix URL without a path: write the path of the socket after "unix://", as "unix:///run/redis.sock"`: {
			"unix:secret@localhost:6379", "unix:user:secret@localhost:6379",
		},
		`redisgo: invalid argument: address with more after its port, which needs WithDB, or "redis://" for OpenURL: use WithDB or OpenURL`: {
			"localhost:6379/0", "localhost:6379?db=1",
		},
		`redisgo: invalid argument: address that is a URL of an unsupported scheme: give its host and port alone, as "localhost:6379"`: {
			"h2c://localhost:6379", "tcp://localhost:6379", "private-user://@localhost:6379",
		},
		`redisgo: invalid argument: address that names a socket with "unix:", as a URL does: use OpenURL`: {"unix:/run/redis.sock", "UNIX:/run/redis.sock", "unix:/run/redis@1.sock"},
		"redisgo: invalid argument: address that holds a user or password: use WithUsername or WithPassword": {
			"user:secret@localhost:6379", "user@localhost:6379", "user:secret@localhost:6379?db=1", "user:secret@localhost",
			"user:se?cret@localhost:6379", "localhost:6379?password=se@cret", "user:secret@tcp://localhost:6379", "[fe80::1%Local@Area]:6380",
		},
		`redisgo: invalid argument: address that is the path of a socket, which needs WithNetwork("unix"), or holds a user or password: use WithNetwork or WithUsername or WithPassword`: {
			`user:se\cret@localhost:6379`, `DOM\user:secret@localhost:6379`, `DOM\user:secret@localhost`, "/secret@localhost:6379",
			"/secret@localhost", ".user:secret@localhost:6379", "u:/secret@localhost:6379/0", `us\er:se?cret@localhost:6379`,
			"/run/redis@1.sock", "/var/run/redis@prod:6379.sock",
		},
		"redisgo: invalid argument: address that is a list, or holds settings: give one host and port, and the settings as options, as WithPassword": {
			"localhost:6379,password=secret", "localhost:6379,localhost:6380", "localhost:6379;localhost:6380", "host1,host2:6379", "password=private-pass,localhost:6379",
		},
		`redisgo: invalid argument: address that is a path, which needs WithNetwork("unix"): use WithNetwork`: {
			"/run/redis.sock", "./redis.sock", `C:\redis\redis.sock`, "C:/redis/redis.sock",
		},
	} {
		wantDial := strings.ReplaceAll(want, "OpenURL", "DialURL")
		for _, addr := range addrs {
			if cli, err := Open(addr); err == nil || err.Error() != want || cli != nil {
				t.Errorf("Open(%q): got %v, want %q", addr, err, want)
			}
			if c, err := Dial(ctx, addr); err == nil || err.Error() != wantDial || c != nil {
				t.Errorf("Dial(%q): got %v, want %q", addr, err, wantDial)
			}
			if strings.Contains(want, "more after its port") {
				if cli, err := OpenURL("redis://" + addr); err != nil || cli.addr != "localhost:6379" {
					t.Errorf("OpenURL(%q): addr=%v err=%v", "redis://"+addr, cli, err)
				} else {
					cli.Close()
				}
			}
		}
	}
	for _, raw := range []string{"", "redis://private-user:private-pass", "localhost:6379#password=private-pass"} {
		for _, err := range []error{func() error { _, e := Open(raw); return e }(), func() error { _, e := Dial(ctx, raw); return e }()} {
			if !errors.Is(err, ErrInvalidArgument) || strings.Contains(err.Error(), "private-user") || strings.Contains(err.Error(), "private-pass") {
				t.Errorf("%q: %v", raw, err)
			}
		}
	}
	if cli, err := Open("localhost", WithNetwork("tcp4")); err == nil || cli != nil {
		t.Error("tcp4 without port accepted")
	}
	const zoneAddr = "[fe80::1%Local Area Connection]:6380"
	for _, addr := range []string{"[::1]:6379", ":6379", "localhost:redis", "redis:6379", "rediss:redis", "redis.example.com:6379", "localhost:0", "[fe80::1%eth0]:65535", "localhost:+6379", "localhost:z39.50", "localhost:3com-tsmux", "localhost:65535", "localhost:whois++", "localhost:a_b", "localhost:sql*net", zoneAddr} {
		cli, err := Open(addr)
		if err != nil {
			t.Fatalf("Open(%q): %v", addr, err)
		}
		cli.Close()
	}
	for _, tc := range []struct {
		addr string
		ops  []Option
	}{
		{"redis:/private-user:private-pass", []Option{WithNetwork("unix")}},
		{"rediss:private-user:private-pass", []Option{WithNetwork("unix")}},
		{"/run/redis.sock", []Option{WithNetwork("unix")}},
		{"/run/redis.sock", []Option{WithNetDialer(func(context.Context, string, string) (net.Conn, error) { return nil, io.EOF })}},
	} {
		cli, err := Open(tc.addr, tc.ops...)
		if err != nil || cli.addr != tc.addr {
			t.Fatalf("Open(%q): err=%v", tc.addr, err)
		}
		cli.Close()
	}
	for _, raw := range []string{"redis://localhost", "redis://[fe80::1%25Local%20Area%20Connection]:6380"} {
		cli, err := OpenURL(raw)
		if err != nil {
			t.Fatalf("OpenURL(%q): %v", raw, err)
		}
		cli.Close()
	}
}

func TestDialHandshake(t *testing.T) {
	ctx := context.Background()

	t.Run("framing and pool reuse", func(t *testing.T) {
		sc := &scriptedConn{data: []byte("+OK\r\n+OK\r\n+OK\r\n+PONG\r\n")}
		o, err := applyDialOptions(defaultDialOptions, []DialOption{
			WithReadTimeout(0), WithWriteTimeout(0),
			WithUsername("alice"), WithPassword("secret"), WithDB(3), WithClientName("app1"),
		})
		mustNoErr(t, err)
		c, err := initConn(ctx, sc, o)
		mustNoErr(t, err)
		want := tcmd(tstr("AUTH"), tstr("alice"), tstr("secret")) + tcmd(tstr("SELECT"), tstr("3")) + tcmd(tstr("CLIENT"), tstr("SETNAME"), tstr("app1"))
		if sc.written.String() != want {
			t.Fatalf("want %q, got %q", want, sc.written.String())
		}
		cli := openDialClient(t, func(context.Context) (*Conn, error) { return c, nil }, WithMaxIdle(1))
		mustExec(t, cli, ctx, Cmd("PING"))
		if st := cli.Stats(); st.Idle != 1 || st.Open != 1 || st.InUse != 0 {
			t.Fatalf("pooled conn from handshake: %+v", st)
		}
	})

	t.Run("AUTH variants and WithNetDialer", func(t *testing.T) {
		authUser := tcmd(tstr("AUTH"), tstr("user"), tstr(""))
		for _, tc := range []struct {
			name string
			dial func(DialOption) (*Conn, error)
			want string
		}{
			{"WithPassword", func(nd DialOption) (*Conn, error) { return Dial(ctx, "redis.local:6379", nd, WithPassword("s3cr3t")) }, tcmd(tstr("AUTH"), tstr("s3cr3t"))},
			{"WithUsername", func(nd DialOption) (*Conn, error) { return Dial(ctx, "cache:6379", nd, WithUsername("user")) }, authUser},
			{"URL user", func(nd DialOption) (*Conn, error) { return DialURL(ctx, "redis://user@cache:6379", nd) }, authUser},
			{"neither", func(nd DialOption) (*Conn, error) { return Dial(ctx, "cache:6379", nd) }, ""},
			{"URL no user", func(nd DialOption) (*Conn, error) { return DialURL(ctx, "redis://cache:6379", nd) }, ""},
		} {
			var gotNet, gotAddr string
			wire := &scriptedConn{data: []byte("+OK\r\n+PONG\r\n")}
			conn, err := tc.dial(WithNetDialer(func(_ context.Context, network, addr string) (net.Conn, error) {
				gotNet, gotAddr = network, addr
				return wire, nil
			}))
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if wire.written.String() != tc.want {
				t.Errorf("%s: wrote %q, want %q", tc.name, wire.written.String(), tc.want)
			}
			if tc.name == "WithPassword" {
				if s, err := conn.String(ctx, Cmd("PING")); err != nil || s != "PONG" || gotNet != "tcp" || gotAddr != "redis.local:6379" {
					t.Errorf("PING/args: %q %v %q %q", s, err, gotNet, gotAddr)
				}
			}
			conn.Close()
		}
	})

	t.Run("requires OK and hides AUTH args", func(t *testing.T) {
		for _, tc := range []struct {
			name, replies string
			want          error
		}{
			{"AUTH", "+QUEUED\r\n+OK\r\n+OK\r\n", ErrProtocol},
			{"SELECT", "+OK\r\n$-1\r\n+OK\r\n", ErrProtocol},
			{"CLIENT SETNAME", "+OK\r\n+OK\r\n:1\r\n", ErrProtocol},
			{"array", "*1\r\n+OK\r\n+OK\r\n+OK\r\n", ErrProtocol},
			{"DB error", "+OK\r\n-ERR DB index is out of range\r\n+OK\r\n", RedisError("ERR DB index is out of range")},
			{"WRONGPASS", "-WRONGPASS invalid\r\n+OK\r\n", RedisError("WRONGPASS invalid")},
		} {
			wire := &scriptedConn{data: []byte(tc.replies)}
			if conn, err := DialURL(ctx, "redis://user:password@cache/1", WithClientName("worker"), netDialConn(wire)); conn != nil || err != tc.want || !wire.closed {
				t.Errorf("%s: conn=%t err=%v want=%v closed=%t", tc.name, conn != nil, err, tc.want, wire.closed)
			}
		}
		wire := &scriptedConn{data: []byte("-ERR unknown command 'AUTH', with args beginning with: 'worker' 'secret' \r\n")}
		conn, err := DialURL(ctx, "redis://worker:secret@cache", netDialConn(wire))
		var serverErr RedisError
		if conn != nil || !wire.closed || !errors.As(err, &serverErr) || serverErr.Code() != "ERR" ||
			!strings.Contains(err.Error(), "AUTH") || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "worker") {
			t.Fatalf("AUTH args cut: conn=%t err=%v closed=%t", conn != nil, err, wire.closed)
		}
	})

	t.Run("TLS rejected closes immediately", func(t *testing.T) {
		fixture := httptest.NewTLSServer(nil)
		certificates := fixture.TLS.Certificates
		fixture.Close()
		synctest.Test(t, func(t *testing.T) {
			local, peer := net.Pipe()
			defer peer.Close()
			go func() {
				server := tls.Server(peer, &tls.Config{Certificates: certificates})
				frame := tcmd(tstr("AUTH"), tstr("pw"))
				buf := make([]byte, len(frame))
				if _, err := io.ReadFull(server, buf); err != nil || string(buf) != frame {
					t.Errorf("AUTH: %q, %v", buf, err)
					peer.Close()
					return
				}
				_, _ = io.WriteString(server, "-WRONGPASS denied\r\n")
			}()
			started := time.Now()
			conn, err := Dial(t.Context(), "cache:6379", WithTLSConfig(&tls.Config{InsecureSkipVerify: true}),
				WithPassword("pw"), WithDialTimeout(200*time.Millisecond), netDialConn(local))
			if conn != nil || err != RedisError("WRONGPASS denied") || time.Since(started) != 0 {
				t.Fatalf("conn=%p err=%v elapsed=%s", conn, err, time.Since(started))
			}
			if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
				t.Fatalf("expected closed transport, got %v", err)
			}
		})
	})
}

func TestDialTLS(t *testing.T) {
	cw := &scriptedConn{}
	if c, err := DialURL(context.Background(), "rediss://localhost:6379", netDialConn(cw)); err == nil || c != nil || cw.written.Len() == 0 || cw.written.Bytes()[0] != 0x16 {
		t.Fatalf("rediss: err=%v bytes=%d", err, cw.written.Len())
	}

	client, server := net.Pipe()
	defer server.Close()
	name := make(chan string, 1)
	go func() {
		defer server.Close()
		var observed string
		_ = tls.Server(server, &tls.Config{GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			observed = hello.ServerName
			return nil, errors.New("stop")
		}}).HandshakeContext(t.Context())
		name <- observed
	}()
	const host = "cache.example"
	cfg := &tls.Config{InsecureSkipVerify: true, VerifyConnection: func(tls.ConnectionState) error { return errors.New("untrusted") }}
	if _, err := DialURL(t.Context(), "rediss://"+host, WithTLSConfig(cfg), netDialConn(client)); err == nil {
		t.Fatal("expected TLS handshake failure")
	}
	client.Close()
	if got := <-name; got != host || cfg.ServerName != "" {
		t.Fatalf("ServerName=%q orig=%q", got, cfg.ServerName)
	}

	cloneCfg := &tls.Config{ServerName: "orig"}
	cli, err := Open("127.0.0.1:6379", WithTLSConfig(cloneCfg))
	mustNoErr(t, err)
	defer cli.Close()
	cloneCfg.ServerName = "mutated"
	if cli.dialOpts.tlsConfig.ServerName != "orig" {
		t.Fatalf("tlsConfig not cloned: %q", cli.dialOpts.tlsConfig.ServerName)
	}

	// Portless logical address with WithNetDialer infers ServerName from addr.
	c2, s2 := net.Pipe()
	defer s2.Close()
	name2 := make(chan string, 1)
	go func() {
		defer s2.Close()
		var observed string
		_ = tls.Server(s2, &tls.Config{GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			observed = hello.ServerName
			return nil, errors.New("stop")
		}}).HandshakeContext(t.Context())
		name2 <- observed
	}()
	if _, err := Dial(t.Context(), host, WithTLSConfig(cfg), netDialConn(c2)); err == nil {
		t.Fatal("expected TLS handshake failure on portless addr")
	}
	c2.Close()
	if got := <-name2; got != host {
		t.Fatalf("portless ServerName=%q, want %q", got, host)
	}

	// Failed/closed TLS calls tear down the raw NetConn at once without waiting 5s for close_notify.
	fixture := httptest.NewTLSServer(nil)
	certs := fixture.TLS.Certificates
	fixture.Close()
	tlsCfg := &tls.Config{InsecureSkipVerify: true}
	for _, scenario := range []string{"subscribe reject", "subscription close", "conn protocol error", "conn close", "callback panic"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				local, peer := net.Pipe()
				defer peer.Close()
				srv := tls.Server(peer, &tls.Config{Certificates: certs})
				go func() {
					if scenario == "callback panic" {
						_ = srv.Handshake()
						return
					}
					buf := make([]byte, 128)
					if _, err := srv.Read(buf); err != nil {
						return
					}
					switch scenario {
					case "subscribe reject":
						_, _ = io.WriteString(srv, "-ERR NOPERM\r\n")
					case "subscription close":
						_, _ = io.WriteString(srv, tconfirm("subscribe", "ch"))
					case "conn protocol error":
						_, _ = io.WriteString(srv, "!bad\r\n")
					case "conn close":
						_, _ = io.WriteString(srv, "+PONG\r\n")
					}
					// Stop reading so (*tls.Conn).Close() would stall 5s in closeNotify().
				}()
				started := time.Now()
				switch scenario {
				case "subscribe reject":
					cli, err := Open("cache:6379", WithTLSConfig(tlsCfg), netDialConn(local))
					mustNoErr(t, err)
					defer cli.Close()
					if sub, err := cli.Subscribe(t.Context(), "ch"); sub != nil || err != RedisError("ERR NOPERM") {
						t.Fatalf("Subscribe reject: sub=%v err=%v", sub, err)
					}
				case "subscription close":
					cli, err := Open("cache:6379", WithTLSConfig(tlsCfg), netDialConn(local))
					mustNoErr(t, err)
					defer cli.Close()
					sub, err := cli.Subscribe(t.Context(), "ch")
					mustNoErr(t, err)
					done := make(chan error, 1)
					go func() {
						_, rerr := sub.Receive(t.Context())
						done <- rerr
					}()
					synctest.Wait()
					started = time.Now()
					sub.Close()
					if rerr := <-done; rerr != ErrClosed {
						t.Fatalf("Receive after Close: %v", rerr)
					}
				case "conn protocol error":
					conn, err := Dial(t.Context(), "cache:6379", WithTLSConfig(tlsCfg), netDialConn(local))
					mustNoErr(t, err)
					defer conn.Close()
					if err := conn.Exec(t.Context(), Cmd("PING")); err != ErrProtocol {
						t.Fatalf("Exec protocol err: %v", err)
					}
				case "conn close":
					conn, err := Dial(t.Context(), "cache:6379", WithTLSConfig(tlsCfg), netDialConn(local))
					mustNoErr(t, err)
					mustNoErr(t, conn.Exec(t.Context(), Cmd("PING")))
					started = time.Now()
					if err := conn.Close(); err != nil {
						t.Fatalf("conn.Close: %v", err)
					}
				case "callback panic":
					conn, err := Dial(t.Context(), "cache:6379", WithTLSConfig(tlsCfg), netDialConn(local))
					mustNoErr(t, err)
					started = time.Now()
					func() {
						defer func() {
							if r := recover(); r != "boom" {
								t.Fatalf("panic=%v, want boom", r)
							}
						}()
						_ = conn.Pipeline(t.Context(), func(Pipeline) error { panic("boom") })
					}()
					if conn.Err() != ErrClosed {
						t.Fatalf("conn.Err after panic: %v", conn.Err())
					}
				}
				if elapsed := time.Since(started); elapsed != 0 {
					t.Fatalf("%s stalled for %v", scenario, elapsed)
				}
			})
		})
	}
	t.Run("health check failure", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			local, peer := net.Pipe()
			defer peer.Close()
			srv := tls.Server(peer, &tls.Config{Certificates: certs})
			go func() {
				buf := make([]byte, 128)
				if _, err := srv.Read(buf); err != nil {
					return
				}
				_, _ = io.WriteString(srv, "+PONG\r\n")
				if _, err := srv.Read(buf); err != nil {
					return
				}
				_, _ = io.WriteString(srv, "-LOADING busy\r\n")
				// Stop reading so (*tls.Conn).Close() would stall 5s in closeNotify().
			}()
			dials := 0
			cli, err := Open("cache:6379", WithTLSConfig(tlsCfg), WithHealthCheck(time.Millisecond),
				WithNetDialer(func(context.Context, string, string) (net.Conn, error) {
					dials++
					if dials == 1 {
						return local, nil
					}
					return nil, io.EOF
				}))
			mustNoErr(t, err)
			defer cli.Close()
			mustNoErr(t, cli.Exec(t.Context(), Cmd("PING")))
			time.Sleep(2 * time.Millisecond)
			started := time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			if err := cli.Exec(ctx, Cmd("PING")); err != io.EOF {
				t.Fatalf("Exec after health check failure: %v", err)
			}
			if elapsed := time.Since(started); elapsed != 0 {
				t.Fatalf("health check failure stalled for %v", elapsed)
			}
		})
	})
}

func TestDialTimeoutsAndCancellation(t *testing.T) {
	t.Run("already canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := Dial(ctx, "cache:6379", WithNetDialer(func(context.Context, string, string) (net.Conn, error) {
			t.Error("called netDialer with canceled ctx")
			return nil, io.EOF
		})); !errors.Is(err, context.Canceled) {
			t.Fatalf("Dial canceled: %v", err)
		}
		o, _ := applyDialOptions(defaultDialOptions, []DialOption{WithPassword("pw")})
		for _, opts := range []dialOptions{o, defaultDialOptions} {
			sc := &scriptedConn{}
			if _, err := initConn(ctx, sc, opts); err != context.Canceled || !sc.closed || sc.written.Len() != 0 {
				t.Fatalf("initConn canceled: err=%v closed=%v wrote=%d", err, sc.closed, sc.written.Len())
			}
		}
	})

	t.Run("cancel during handshake", func(t *testing.T) {
		for _, stage := range []string{"write", "read"} {
			t.Run(stage, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					client, server := net.Pipe()
					defer server.Close()
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					result := make(chan error, 1)
					go func() {
						conn, err := Dial(ctx, "cache:6379", WithPassword("pw"), WithDialTimeout(0), WithReadTimeout(0), WithWriteTimeout(0), netDialConn(client))
						if conn != nil {
							conn.Close()
						}
						result <- err
					}()
					if stage == "read" {
						if _, err := io.CopyN(io.Discard, server, int64(len(tcmd(tstr("AUTH"), tstr("pw"))))); err != nil {
							t.Fatal(err)
						}
					}
					synctest.Wait()
					cancel()
					synctest.Wait()
					select {
					case err := <-result:
						if !errors.Is(err, context.Canceled) {
							t.Fatalf("got %v, want context.Canceled", err)
						}
					default:
						t.Fatal("Dial still blocked")
					}
					if _, err := server.Read(make([]byte, 1)); err != io.EOF {
						t.Fatalf("expected closed conn, got %v", err)
					}
				})
			})
		}
	})

	t.Run("deadline reset and detached after return", func(t *testing.T) {
		for _, withCtxDeadline := range []bool{true, false} {
			wire := &scriptedConn{data: []byte("+OK\r\n"), loop: true}
			ctx := context.Background()
			if withCtxDeadline {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, time.Now().Add(time.Hour))
				defer cancel()
			}
			conn, err := Dial(ctx, "redis.test:6379", WithDB(1), WithReadTimeout(0), WithWriteTimeout(0), netDialConn(wire))
			mustNoErr(t, err)
			if len(wire.rd) == 0 || wire.rd[len(wire.rd)-1].IsZero() {
				t.Fatalf("ctxDeadline=%v: expected handshake deadline, got %v", withCtxDeadline, wire.rd)
			}
			wire.rd, wire.wd = nil, nil
			mustNoErr(t, conn.Exec(context.Background(), Cmd("PING")))
			for _, d := range append(wire.rd, wire.wd...) {
				if !d.IsZero() {
					t.Fatalf("ctxDeadline=%v: non-zero deadline: %v %v", withCtxDeadline, wire.rd, wire.wd)
				}
			}
			conn.Close()
		}

		synctest.Test(t, func(t *testing.T) {
			wire := &scriptedConn{data: []byte("+OK\r\n+PONG\r\n")}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			conn, err := Dial(ctx, "cache:6379", WithPassword("pw"), WithDialTimeout(time.Second), netDialConn(wire))
			mustNoErr(t, err)
			defer conn.Close()
			cancel()
			time.Sleep(2 * time.Second)
			if got, err := conn.String(t.Context(), Cmd("PING")); err != nil || got != "PONG" || wire.closed {
				t.Fatalf("PING after cancel: %q %v closed=%t", got, err, wire.closed)
			}
		})
	})

	t.Run("timeout sources and stages", func(t *testing.T) {
		var sawDeadline time.Time
		var hadDeadline bool
		_, _ = Dial(context.Background(), "redis.local:6379", WithDialTimeout(200*time.Millisecond),
			WithNetDialer(func(ctx context.Context, _, _ string) (net.Conn, error) {
				sawDeadline, hadDeadline = ctx.Deadline()
				return nil, errors.New("stop")
			}))
		if !hadDeadline || time.Until(sawDeadline) > 300*time.Millisecond {
			t.Fatalf("netDialer deadline: had=%v rem=%v", hadDeadline, time.Until(sawDeadline))
		}

		for _, source := range []string{"WithDialTimeout", "parent"} {
			for _, stage := range []string{"connect", "late connection", "TLS", "Redis write", "Redis read", "Client connect"} {
				t.Run(source+"/"+stage, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						dialTimeout, parentTimeout := time.Second, time.Minute
						want, other := os.ErrDeadlineExceeded, context.DeadlineExceeded
						if source == "parent" {
							dialTimeout, parentTimeout = parentTimeout, dialTimeout
							want, other = other, want
						}
						parent, cancel := context.WithTimeout(t.Context(), parentTimeout)
						defer cancel()
						client, server := net.Pipe()
						defer client.Close()
						defer server.Close()
						var late scriptedConn
						dialer := WithNetDialer(func(ctx context.Context, network, addr string) (net.Conn, error) {
							switch stage {
							case "connect":
								<-ctx.Done()
								return (&net.Dialer{}).DialContext(ctx, network, addr)
							case "Client connect":
								<-ctx.Done()
								return nil, ctx.Err()
							case "late connection":
								<-ctx.Done()
								return &late, nil
							}
							return client, nil
						})
						if stage == "Client connect" {
							cli, err := Open("cache:6379", WithDialTimeout(dialTimeout), dialer)
							mustNoErr(t, err)
							defer cli.Close()
							if err := cli.Exec(parent, Cmd("PING")); !errors.Is(err, want) || errors.Is(err, other) {
								t.Fatalf("got %v, want only %v", err, want)
							}
							return
						}
						opts := []DialOption{WithDialTimeout(dialTimeout), WithReadTimeout(0), WithWriteTimeout(0), dialer}
						switch stage {
						case "TLS":
							opts = append(opts, WithTLSConfig(&tls.Config{}))
							go io.Copy(io.Discard, server)
						case "Redis read":
							go io.Copy(io.Discard, server)
							fallthrough
						case "Redis write":
							opts = append(opts, WithPassword("pw"))
						}
						if conn, err := Dial(parent, "127.0.0.1:6379", opts...); conn != nil || !errors.Is(err, want) || errors.Is(err, other) {
							t.Fatalf("conn=%t err=%v want only %v", conn != nil, err, want)
						}
						if stage == "late connection" && !late.closed {
							t.Fatal("late connection not closed")
						}
					})
				})
			}
		}

		synctest.Test(t, func(t *testing.T) {
			client, server := net.Pipe()
			defer server.Close()
			go io.Copy(io.Discard, server)
			start := time.Now()
			_, err := Dial(context.Background(), "127.0.0.1:6379",
				WithNetDialer(func(context.Context, string, string) (net.Conn, error) {
					time.Sleep(3 * time.Second)
					return client, nil
				}),
				WithDialTimeout(4*time.Second), WithPassword("pw"), WithReadTimeout(0), WithWriteTimeout(0))
			if elapsed := time.Since(start); !errors.Is(err, os.ErrDeadlineExceeded) || elapsed != 4*time.Second {
				t.Fatalf("got %v after %v, want 4s", err, elapsed)
			}
		})

		wantErr := &net.OpError{Op: "dial", Net: "tcp", Err: context.DeadlineExceeded}
		if _, err := Dial(t.Context(), "cache:6379", WithDialTimeout(time.Minute),
			WithNetDialer(func(context.Context, string, string) (net.Conn, error) { return nil, wantErr })); err != wantErr {
			t.Fatalf("got %v, want %v", err, wantErr)
		}

		lag := newLagCtx()
		o, _ := applyDialOptions(defaultDialOptions, []DialOption{WithPassword("pw")})
		if _, err := initConn(lag, &timeoutConn{ctx: lag}, o); err != context.DeadlineExceeded {
			t.Fatalf("initConn lagCtx: %v", err)
		}
	})
}

func TestNilConnRefused(t *testing.T) {
	var tc *net.TCPConn
	for _, nc := range []net.Conn{nil, tc} {
		if c, err := NewConn(nc); err == nil || err.Error() != "redisgo: invalid argument: nil net.Conn: use Dial" || c != nil {
			t.Errorf("NewConn(%T): %v", nc, err)
		}
		if c, err := Dial(context.Background(), "localhost:6379", netDialConn(nc)); err == nil || err.Error() != "redisgo: invalid argument: WithNetDialer function that returned a nil net.Conn and no error: return a net.Conn or an error" || c != nil {
			t.Errorf("Dial(%T): %v", nc, err)
		}
	}
	if c, err := NewConn(struct{ net.Conn }{&FakeConn{}}); err != nil || c == nil {
		t.Errorf("NewConn non-pointer: %v", err)
	}
}
