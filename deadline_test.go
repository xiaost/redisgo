package redisgo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// lagCtx is a context whose deadline the network sees before the context
// reports it: Err is nil and Done is open until report is called.
type lagCtx struct {
	deadline          time.Time
	armed, reported   atomic.Bool
	askOnce, doneOnce sync.Once
	asked, done       chan struct{}
}

func newLagCtx() *lagCtx {
	return &lagCtx{deadline: time.Now().Add(-time.Millisecond), asked: make(chan struct{}), done: make(chan struct{})}
}

func (c *lagCtx) Deadline() (time.Time, bool) { return c.deadline, true }
func (c *lagCtx) Value(any) any               { return nil }

func (c *lagCtx) Done() <-chan struct{} {
	if c.armed.Load() && calledFromPackage() {
		c.askOnce.Do(func() { close(c.asked) })
	}
	return c.done
}

func calledFromPackage() bool {
	pc, _, _, ok := runtime.Caller(2)
	return ok && strings.HasPrefix(runtime.FuncForPC(pc).Name(), "github.com/xiaost/redisgo.")
}

func (c *lagCtx) report() {
	c.reported.Store(true)
	c.doneOnce.Do(func() { close(c.done) })
}

func awaitReport(ctx *lagCtx, call func(ctx *lagCtx) error) error {
	result := make(chan error, 1)
	go func() { result <- call(ctx) }()
	select {
	case <-ctx.asked:
	case err := <-result:
		return fmt.Errorf("returned %v before waiting on ctx", err)
	}
	select {
	case err := <-result:
		return fmt.Errorf("returned %v before ctx reported its deadline", err)
	default:
	}
	ctx.report()
	return <-result
}

var errLagReported = fmt.Errorf("%w, as the lagCtx reports it", context.DeadlineExceeded)

func (c *lagCtx) Err() error {
	if c.reported.Load() {
		return errLagReported
	}
	return nil
}

// timeoutConn is a connection whose reads time out at ctx's deadline after
// data is drained, or whose writes do when writeTimeout is true.
type timeoutConn struct {
	scriptedConn
	ctx          *lagCtx
	writeTimeout bool
}

func (c *timeoutConn) Read(b []byte) (int, error) {
	if n, err := c.scriptedConn.Read(b); err != io.EOF {
		return n, err
	}
	c.ctx.armed.Store(true)
	return 0, &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}
}

func (c *timeoutConn) Write(b []byte) (int, error) {
	if c.writeTimeout {
		c.ctx.armed.Store(true)
		return 0, &net.OpError{Op: "write", Net: "tcp", Err: os.ErrDeadlineExceeded}
	}
	return len(b), nil
}

func TestDeadlineReturnedOnceCtxReportsIt(t *testing.T) {
	withTOConn := func(ctx *lagCtx, writes bool, fn func(*Conn) error) error {
		c, err := NewConn(&timeoutConn{ctx: ctx, writeTimeout: writes}, WithReadTimeout(0), WithWriteTimeout(0))
		if err != nil {
			return err
		}
		defer c.Close()
		return fn(c)
	}
	withClient := func(ctx *lagCtx, reply string, ops []Option, fn func(*Client) error) error {
		cli, err := Open("", append([]Option{WithDialer(func(context.Context) (*Conn, error) {
			return NewConn(&timeoutConn{scriptedConn: scriptedConn{data: []byte(reply)}, ctx: ctx}, WithReadTimeout(0), WithWriteTimeout(0))
		})}, ops...)...)
		if err != nil {
			return err
		}
		defer cli.Close()
		return fn(cli)
	}
	calls := map[string]func(ctx *lagCtx) error{
		"Dial": func(ctx *lagCtx) error {
			_, err := Dial(ctx, "127.0.0.1:6379", WithNetDialer(func(context.Context, string, string) (net.Conn, error) {
				ctx.armed.Store(true)
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}
			}))
			return err
		},
		"Dial handshake": func(ctx *lagCtx) error {
			_, err := Dial(ctx, "127.0.0.1:6379", WithPassword("p"), netDialConn(&timeoutConn{ctx: ctx}))
			return err
		},
		"Client health check": func(ctx *lagCtx) error {
			return withClient(ctx, "+OK\r\n", []Option{WithHealthCheck(time.Nanosecond)}, func(cli *Client) error {
				if err := cli.Exec(context.Background(), Cmd("SET", "k", "v")); err != nil {
					return err
				}
				return cli.Exec(ctx, Cmd("GET", "k"))
			})
		},
		"Conn.Exec": func(ctx *lagCtx) error {
			return withTOConn(ctx, false, func(c *Conn) error { return c.Exec(ctx, Cmd("GET", "k")) })
		},
		"Conn.Exec write": func(ctx *lagCtx) error {
			return withTOConn(ctx, true, func(c *Conn) error { return c.Exec(ctx, Cmd("GET", "k")) })
		},
		"Conn.Exec blocking": func(ctx *lagCtx) error {
			return withTOConn(ctx, false, func(c *Conn) error { return c.Exec(ctx, Cmd("BLPOP", "k", Seconds(time.Second))) })
		},
		"Client.Monitor": func(ctx *lagCtx) error {
			return withClient(ctx, "+OK\r\n", nil, func(cli *Client) error { return firstErr(cli.Monitor(ctx)) })
		},
		"Client.Exec": func(ctx *lagCtx) error {
			return withClient(ctx, "", nil, func(cli *Client) error { return cli.Exec(ctx, Cmd("GET", "k")) })
		},
		"Subscription.Receive": func(ctx *lagCtx) error {
			return withClient(ctx, tack("subscribe", "c", 1), nil, func(cli *Client) error {
				sub, err := cli.Subscribe(context.Background(), "c")
				if err != nil {
					return err
				}
				defer sub.Close()
				_, err = sub.Receive(ctx)
				return err
			})
		},
		"deadlineErr": func(ctx *lagCtx) error {
			ctx.armed.Store(true)
			return deadlineErr(ctx)
		},
		"Pool wait": func(ctx *lagCtx) error {
			cli := openDialClient(t, func(context.Context) (*Conn, error) { return NewConn(&FakeConn{}) }, WithMaxActive(1))
			return cli.WithConn(context.Background(), func(*Conn) error {
				ctx.armed.Store(true)
				return cli.Exec(ctx, Cmd("GET", "k"))
			})
		},
	}
	defer func(lag time.Duration) { ctxLag = lag }(ctxLag)
	ctxLag = time.Hour
	for name, call := range calls {
		if err := awaitReport(newLagCtx(), call); err != errLagReported {
			t.Errorf("%s: %v, want what ctx.Err reports", name, err)
		}
	}

	ctxLag = time.Millisecond
	never := newLagCtx()
	never.armed.Store(true)
	if err := deadlineErr(never); err != context.DeadlineExceeded {
		t.Errorf("deadlineErr never reports: %v", err)
	}
	c, err := NewConn(&timeoutConn{ctx: newLagCtx()}, WithReadTimeout(0), WithWriteTimeout(0))
	mustNoErr(t, err)
	defer c.Close()
	if err := c.Exec(newLagCtx(), Cmd("GET", "k")); err != context.DeadlineExceeded {
		t.Errorf("Exec never reports: %v", err)
	}
	if err := deadlineErr(new(fakeCtx)); err != context.DeadlineExceeded {
		t.Errorf("noDoneCtx: %v", err)
	}
}

func TestTimeoutErrors(t *testing.T) {
	for _, source := range []string{"option", "ctx"} {
		for _, op := range []string{"read", "write", "dial"} {
			for _, of := range []string{"Conn", "Client", "Client.Dial"} {
				if of == "Client.Dial" && op != "dial" {
					continue
				}
				t.Run(source+"/"+op+"/"+of, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						timeout, deadline := time.Second, time.Minute
						want, other := os.ErrDeadlineExceeded, context.DeadlineExceeded
						if source == "ctx" {
							timeout, deadline = deadline, timeout
							want, other = other, want
						}
						ctx, cancel := context.WithTimeout(t.Context(), deadline)
						defer cancel()
						client, server := net.Pipe()
						defer server.Close()
						if op == "read" || op == "dial" {
							go io.Copy(io.Discard, server)
						}
						var err error
						switch {
						case op == "dial" && of == "Conn":
							_, err = Dial(ctx, "cache:6379", WithPassword("pw"), WithDialTimeout(timeout), WithReadTimeout(0), WithWriteTimeout(0), netDialConn(client))
						case op == "dial":
							cli, oerr := Open("cache:6379", WithPassword("pw"), WithDialTimeout(timeout), WithReadTimeout(0), WithWriteTimeout(0), netDialConn(client))
							mustNoErr(t, oerr)
							defer cli.Close()
							if of == "Client" {
								err = cli.Exec(ctx, Cmd("GET", "k"))
							} else {
								_, err = cli.Dial(ctx)
							}
						case of == "Conn":
							conn, nerr := NewConn(client, WithReadTimeout(timeout), WithWriteTimeout(timeout))
							mustNoErr(t, nerr)
							defer conn.Close()
							err = conn.Exec(ctx, Cmd("GET", "k"))
						default:
							cli := openDialClient(t, func(context.Context) (*Conn, error) {
								return NewConn(client, WithReadTimeout(timeout), WithWriteTimeout(timeout))
							})
							err = cli.Exec(ctx, Cmd("GET", "k"))
						}
						if !errors.Is(err, want) || errors.Is(err, other) {
							t.Fatalf("got %v, want only %v", err, want)
						}
					})
				})
			}
		}
	}
}

func TestWithConnDeadlineAttribution(t *testing.T) {
	t.Run("unrelated after healthy call", func(t *testing.T) {
		cli := openFakeClient(t, "+OK\r\n", WithMaxIdle(1))
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		err := cli.WithConn(ctx, func(c *Conn) error {
			if err := c.Exec(ctx, Cmd("PING")); err != nil {
				return err
			}
			return os.ErrDeadlineExceeded
		})
		if err != os.ErrDeadlineExceeded || errors.Is(err, context.DeadlineExceeded) || cli.Stats().Idle != 1 {
			t.Fatalf("err=%v %+v", err, cli.Stats())
		}
	})

	t.Run("unrelated after EOF", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		external := fmt.Errorf("callback: %w", os.ErrDeadlineExceeded)
		cli := openDialClient(t, func(context.Context) (*Conn, error) { return newTestConn("", 0), nil })
		err := cli.WithConn(ctx, func(conn *Conn) error {
			if err := conn.Exec(ctx, Cmd("PING")); err != io.EOF {
				t.Fatalf("PING: %v", err)
			}
			return external
		})
		if err != external {
			t.Fatalf("callback error rewritten after EOF: %v", err)
		}
	})

	t.Run("borrowed outer deadline at source", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			local := discardPipe(t)
			cli := openDialClient(t, func(context.Context) (*Conn, error) {
				return NewConn(local, WithReadTimeout(time.Second), WithWriteTimeout(time.Second))
			})
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
			defer cancel()
			var wrapped error
			err := cli.WithConn(ctx, func(conn *Conn) error {
				err := conn.Exec(context.Background(), Cmd("PING"))
				if err != context.DeadlineExceeded || conn.Err() != err {
					t.Fatalf("err=%v conn.Err()=%v", err, conn.Err())
				}
				wrapped = fmt.Errorf("waiting for PONG: %w", err)
				return wrapped
			})
			if err != wrapped || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("WithConn did not preserve callback error: %v", err)
			}
		})
	})
}
