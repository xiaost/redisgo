package redisgo

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestClientCloseDuringCreationHandshake(t *testing.T) {
	for _, method := range []string{"Ping", "Dial", "Subscribe", "PSubscribe"} {
		t.Run(method, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				local, peer := net.Pipe()
				defer peer.Close()
				client, err := Open("cache:6379", WithPassword("pw"), WithMaxActive(1), WithTimeout(0), WithDialTimeout(0),
					WithNetDialer(func(context.Context, string, string) (net.Conn, error) { return local, nil }))
				if err != nil {
					t.Fatal(err)
				}
				defer client.Close()
				result := make(chan error, 1)
				go func() {
					var err error
					switch method {
					case "Ping":
						err = client.Ping(t.Context())
					case "Dial":
						_, err = client.Dial(t.Context())
					case "Subscribe":
						_, err = client.Subscribe(t.Context(), "ch")
					case "PSubscribe":
						_, err = client.PSubscribe(t.Context(), "ch*")
					}
					result <- err
				}()
				frame := tcmd(tstr("AUTH"), tstr("pw"))
				buf := make([]byte, len(frame))
				if _, err := io.ReadFull(peer, buf); err != nil || string(buf) != frame {
					t.Fatalf("AUTH: %q, %v", buf, err)
				}
				client.Close()
				synctest.Wait()
				select {
				case err := <-result:
					if err != ErrClosed || client.Stats().Open != 0 || len(client.slots) != 0 {
						t.Fatalf("err=%v, stats=%+v, slots=%d", err, client.Stats(), len(client.slots))
					}
				default:
					t.Fatal("still waiting for AUTH after Client.Close")
				}
				if _, err := peer.Read(buf); err != io.EOF {
					t.Fatalf("expected closed transport, got %v", err)
				}
			})
		})
	}
}

func TestPoolSlotHeldUntilDialReturns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resume := make(chan struct{})
		canceled := make(chan struct{})
		client, err := Open("", WithMaxActive(1), WithDialer(func(ctx context.Context) (*Conn, error) {
			<-ctx.Done()
			close(canceled)
			<-resume
			return nil, ctx.Err()
		}))
		if err != nil {
			t.Fatal(err)
		}
		result := make(chan error, 1)
		go func() { result <- client.Ping(t.Context()) }()
		synctest.Wait()
		client.Close()
		synctest.Wait()
		select {
		case <-canceled:
		default:
			t.Fatal("dialer did not see Client.Close")
		}
		if client.Stats().Open != 1 || len(client.slots) != 1 {
			t.Fatalf("slot released before dial returned: %+v", client.Stats())
		}
		close(resume)
		if err := <-result; err != ErrClosed || client.Stats().Open != 0 || len(client.slots) != 0 {
			t.Fatalf("after dial returned: err=%v, stats=%+v, slots=%d", err, client.Stats(), len(client.slots))
		}
	})
}

func TestPoolDialTimeoutSource(t *testing.T) {
	for _, parentFirst := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			parentTimeout, dialTimeout := time.Minute, time.Second
			want, other := os.ErrDeadlineExceeded, context.DeadlineExceeded
			if parentFirst {
				parentTimeout, dialTimeout = dialTimeout, parentTimeout
				want, other = other, want
			}
			client, err := Open("cache:6379", WithDialTimeout(dialTimeout), WithNetDialer(func(ctx context.Context, _, _ string) (net.Conn, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}))
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			ctx, cancel := context.WithTimeout(t.Context(), parentTimeout)
			defer cancel()
			if err := client.Ping(ctx); !errors.Is(err, want) || errors.Is(err, other) {
				t.Fatalf("parentFirst=%t: got %v, want only %v", parentFirst, err, want)
			}
		})
	}
}

func TestClientConnectionsAfterCreation(t *testing.T) {
	client, err := Open("", WithMaxActive(1), WithDialer(func(context.Context) (*Conn, error) {
		return newTestConn("+PONG\r\n+PONG\r\n", 0), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	independent, err := client.Dial(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer independent.Close()
	if err := client.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := client.Ping(t.Context()); err != nil || client.Stats().Dials != 1 {
		t.Fatalf("pooled reuse: err=%v, stats=%+v", err, client.Stats())
	}
	client.Close()
	if pong, err := independent.String(t.Context(), "PING"); err != nil || pong != "PONG" {
		t.Fatalf("independent connection: PING returned %q, %v", pong, err)
	}
}

func TestDialTLSRejectedHandshakeClosesImmediately(t *testing.T) {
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
			if _, err := io.WriteString(server, "-WRONGPASS denied\r\n"); err != nil {
				t.Error(err)
			}
		}()
		started := time.Now()
		conn, err := Dial(t.Context(), "cache:6379", WithTLSConfig(&tls.Config{InsecureSkipVerify: true}),
			WithPassword("pw"), WithDialTimeout(200*time.Millisecond),
			WithNetDialer(func(context.Context, string, string) (net.Conn, error) { return local, nil }))
		if conn != nil || err != RedisError("WRONGPASS denied") || time.Since(started) != 0 {
			t.Fatalf("conn=%p, err=%v, elapsed=%s", conn, err, time.Since(started))
		}
		if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
			t.Fatalf("expected closed transport, got %v", err)
		}
	})
}

func TestDialHandshakeRequiresOK(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replies string
		want    error
	}{
		{"AUTH", "+QUEUED\r\n+OK\r\n+OK\r\n", ErrTypeMismatch},
		{"SELECT", "+OK\r\n$-1\r\n+OK\r\n", ErrNil},
		{"CLIENT SETNAME", "+OK\r\n+OK\r\n:1\r\n", ErrTypeMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := &scriptedConn{chunkConn: chunkConn{data: []byte(tc.replies)}}
			conn, err := DialURL(t.Context(), "redis://user:password@cache/1", WithClientName("worker"),
				WithNetDialer(func(context.Context, string, string) (net.Conn, error) { return wire, nil }))
			if conn != nil || !errors.Is(err, tc.want) || !wire.closed {
				t.Fatalf("DialURL returned conn=%t, err=%v, closed=%t", conn != nil, err, wire.closed)
			}
		})
	}
}

func TestDialHandshakeAuthErrorHidesArguments(t *testing.T) {
	wire := &scriptedConn{chunkConn: chunkConn{data: []byte("-ERR unknown command 'AUTH', with args beginning with: 'worker' 'secret' \r\n")}}
	conn, err := DialURL(t.Context(), "redis://worker:secret@cache",
		WithNetDialer(func(context.Context, string, string) (net.Conn, error) { return wire, nil }))
	var serverErr RedisError
	if conn != nil || !wire.closed || !errors.As(err, &serverErr) || serverErr.Code() != "ERR" ||
		!strings.Contains(err.Error(), "AUTH") || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "worker") {
		t.Fatalf("DialURL returned conn=%t, err=%v, closed=%t", conn != nil, err, wire.closed)
	}
}

func TestDialHandshakeDetachedOnReturn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wire := &scriptedConn{chunkConn: chunkConn{data: []byte("+OK\r\n+PONG\r\n")}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		conn, err := Dial(ctx, "cache:6379", WithPassword("pw"), WithDialTimeout(time.Second),
			WithNetDialer(func(context.Context, string, string) (net.Conn, error) { return wire, nil }))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		cancel()
		time.Sleep(2 * time.Second)
		if got, err := conn.String(t.Context(), "PING"); err != nil || got != "PONG" || wire.closed {
			t.Fatalf("PING after cancel returned %q, %v, closed=%t", got, err, wire.closed)
		}
	})
}

func TestDialCancelDuringHandshake(t *testing.T) {
	for _, stage := range []string{"write", "read"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, server := net.Pipe()
				defer server.Close()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				result := make(chan error, 1)
				go func() {
					conn, err := Dial(ctx, "cache:6379", WithPassword("pw"), WithDialTimeout(0), WithTimeout(0),
						WithNetDialer(func(context.Context, string, string) (net.Conn, error) { return client, nil }))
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
						t.Fatalf("expected context.Canceled, got %v", err)
					}
				default:
					t.Fatal("Dial is still blocked after cancellation")
				}
				if _, err := server.Read(make([]byte, 1)); err != io.EOF {
					t.Fatalf("expected the connection to close, got %v", err)
				}
			})
		})
	}
}

func TestDialSkipsCanceledNetDialer(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := Dial(ctx, "cache:6379", WithNetDialer(func(context.Context, string, string) (net.Conn, error) {
		t.Error("called the network dialer with an already canceled context")
		return nil, io.EOF
	}))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestDialTimeoutSource(t *testing.T) {
	for _, source := range []string{"WithDialTimeout", "parent"} {
		for _, stage := range []string{"connect", "late connection", "TLS", "Redis write", "Redis read"} {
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
							var tcp net.Dialer
							return tcp.DialContext(ctx, network, addr)
						case "late connection":
							<-ctx.Done()
							return &late, nil
						}
						return client, nil
					})
					opts := []DialOption{WithDialTimeout(dialTimeout), WithTimeout(0), dialer}
					switch stage {
					case "TLS":
						opts = append(opts, WithTLSConfig(&tls.Config{}))
						go io.Copy(io.Discard, server)
					case "Redis write", "Redis read":
						opts = append(opts, WithPassword("pw"))
						if stage == "Redis read" {
							go io.Copy(io.Discard, server)
						}
					}
					conn, err := Dial(parent, "127.0.0.1:6379", opts...)
					if conn != nil || !errors.Is(err, want) || errors.Is(err, other) {
						t.Fatalf("expected only %v, got conn=%t, err=%v", want, conn != nil, err)
					}
					if stage == "late connection" && !late.closed {
						t.Fatal("late connection not closed")
					}
				})
			})
		}
	}
}

func TestDialPreservesEarlierNetDialerError(t *testing.T) {
	want := &net.OpError{Op: "dial", Net: "tcp", Err: context.DeadlineExceeded}
	_, err := Dial(t.Context(), "cache:6379", WithDialTimeout(time.Minute),
		WithNetDialer(func(context.Context, string, string) (net.Conn, error) { return nil, want }))
	if err != want {
		t.Fatalf("expected the network dialer's own error, got %v", err)
	}
}

func TestDialURLNetDialerTLSName(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	name := make(chan string, 1)
	go func() {
		defer server.Close()
		var observed string
		_ = tls.Server(server, &tls.Config{GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			observed = hello.ServerName
			return nil, errors.New("stop after ClientHello")
		}}).HandshakeContext(t.Context())
		name <- observed
	}()
	const host = "cache.example"
	cfg := &tls.Config{InsecureSkipVerify: true, VerifyConnection: func(tls.ConnectionState) error {
		return errors.New("untrusted peer")
	}}
	_, err := DialURL(t.Context(), "rediss://"+host, WithTLSConfig(cfg),
		WithNetDialer(func(context.Context, string, string) (net.Conn, error) { return client, nil }))
	client.Close()
	if err == nil {
		t.Fatal("expected TLS handshake failure")
	}
	if got := <-name; got != host || cfg.ServerName != "" {
		t.Fatalf("ClientHello.ServerName=%q, original config.ServerName=%q", got, cfg.ServerName)
	}
}

func TestDialNilNetDialerDoesNotFallBack(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cli, err := OpenURL("redis://cache", WithNetDialer(nil))
	if cli != nil {
		cli.Close()
	}
	if cli != nil || err == nil || !strings.Contains(err.Error(), "WithNetDialer") {
		t.Errorf("OpenURL returned client=%t, err=%v", cli != nil, err)
	}
	conn, err := Dial(ctx, "cache:6379", WithNetDialer(nil))
	if conn != nil || err == nil || !strings.Contains(err.Error(), "WithNetDialer") {
		t.Errorf("Dial returned conn=%t, err=%v", conn != nil, err)
	}
	wire := &scriptedConn{}
	conn, err = Dial(t.Context(), "cache:6379", WithNetDialer(nil),
		WithNetDialer(func(context.Context, string, string) (net.Conn, error) { return wire, nil }))
	if err != nil {
		t.Fatalf("valid final dialer rejected: %v", err)
	}
	conn.Close()
}

func TestOpenNilDialer(t *testing.T) {
	called := errors.New("custom dialer called")
	valid := WithDialer(func(context.Context) (*Conn, error) { return nil, called })
	invalid := WithDialer(nil)
	for _, tc := range []struct {
		name string
		open func(string, ...Option) (*Client, error)
		addr string
	}{
		{"Open", Open, "cache:6379"},
		{"OpenURL", OpenURL, "redis://cache"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, ops := range [][]Option{{invalid}, {valid, invalid}} {
				cli, err := tc.open(tc.addr, ops...)
				if cli != nil {
					cli.Close()
				}
				if cli != nil || err == nil || !strings.Contains(err.Error(), "WithDialer(nil)") {
					t.Errorf("expected a WithDialer(nil) error, got client=%t, err=%v", cli != nil, err)
				}
			}
			if _, err := tc.open(tc.addr, invalid, valid); err != errDialerConflict {
				t.Errorf("expected address conflict with the final dialer, got %v", err)
			}
		})
	}
	cli, err := Open("", invalid, valid)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	if _, err := cli.Dial(t.Context()); err != called {
		t.Fatalf("expected the final dialer to be called, got %v", err)
	}
}
