package redisgo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestDeadlineErrorAttribution(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	external := fmt.Errorf("callback: %w", os.ErrDeadlineExceeded)
	cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) {
		return newTestConn("", 0), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	err = cli.WithConn(ctx, func(conn *Conn) error {
		if err := conn.Exec(ctx, "PING"); err != io.EOF {
			t.Fatalf("PING: %v", err)
		}
		return external
	})
	if err != external {
		t.Fatalf("callback error rewritten after EOF: %v", err)
	}
}

func TestBorrowedDeadlineAtSource(t *testing.T) {
	local, remote := net.Pipe()
	defer remote.Close()
	go io.Copy(io.Discard, remote)
	cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) {
		return NewConn(local, WithTimeout(time.Second))
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	var wrapped error
	err = cli.WithConn(ctx, func(conn *Conn) error {
		err := conn.Exec(context.Background(), "PING")
		if err != context.DeadlineExceeded || conn.Err() != err {
			t.Fatalf("PING under outer deadline: err=%v, conn.Err()=%v", err, conn.Err())
		}
		wrapped = fmt.Errorf("waiting for PONG: %w", err)
		return wrapped
	})
	if err != wrapped || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WithConn did not preserve the callback error: %v", err)
	}
}

func TestTxNestedCallRetainsContext(t *testing.T) {
	local, remote := net.Pipe()
	defer remote.Close()
	go io.Copy(io.Discard, remote)
	conn, err := NewConn(local, WithTimeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	err = conn.Tx(ctx, func(tx *Tx) error {
		if err := conn.Exec(t.Context(), "PING"); err != ErrPending {
			return fmt.Errorf("nested call: %w", err)
		}
		tx.Send("PING")
		return nil
	})
	if err != context.DeadlineExceeded || conn.Err() != err {
		t.Fatalf("transaction deadline lost: err=%v, conn.Err()=%v", err, conn.Err())
	}
}

func TestClientHealthCheckDoesNotSendAfterCancellation(t *testing.T) {
	wire := &scriptedConn{chunkConn: chunkConn{data: []byte("+PONG\r\n+PONG\r\n+OK\r\n"), chunk: len("+PONG\r\n")}}
	hook := &hookConn{Conn: wire}
	cli, err := Open("", WithHealthCheck(time.Second), WithDialer(func(context.Context) (*Conn, error) {
		return NewConn(hook)
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	var now time.Duration
	cli.clock = func() time.Duration { return now }
	if err := cli.Ping(t.Context()); err != nil {
		t.Fatal(err)
	}
	now += 2 * time.Second
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	hook.afterRead = cancel
	err = cli.Exec(ctx, "SET", "k", "v")
	if err != context.Canceled || strings.Contains(wire.written.String(), "SET") {
		t.Fatalf("canceled during health check: err=%v, sent=%q", err, wire.written.String())
	}
}

func TestClientHealthCheckInterrupted(t *testing.T) {
	const ping = "*1\r\n$4\r\nPING\r\n"
	for _, stage := range []string{"writing PING", "waiting for PONG", "partial PONG"} {
		for _, end := range []string{"cancel", "close"} {
			t.Run(stage+"/"+end, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					local, peer := net.Pipe()
					defer peer.Close()
					dials := 0
					cli, err := Open("", WithMaxActive(1), WithHealthCheck(time.Second), WithDialer(func(context.Context) (*Conn, error) {
						dials++
						if dials == 1 {
							return NewConn(local, WithTimeout(0))
						}
						return newTestConn("+PONG\r\n", 0), nil
					}))
					if err != nil {
						t.Fatal(err)
					}
					defer cli.Close()
					if err := cli.WithConn(t.Context(), func(*Conn) error { return nil }); err != nil {
						t.Fatal(err)
					}
					time.Sleep(2 * time.Second)
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					if end == "close" {
						ctx = context.Background()
					}
					result := make(chan error, 1)
					go func() { result <- cli.Exec(ctx, "SET", "k", "v") }()
					frame := make([]byte, len(ping))
					if stage == "writing PING" {
						frame = frame[:1]
					}
					if _, err := io.ReadFull(peer, frame); err != nil || string(frame) != ping[:len(frame)] {
						t.Fatalf("probe: read %q, err=%v", frame, err)
					}
					if stage == "partial PONG" {
						if _, err := io.WriteString(peer, "+PO"); err != nil {
							t.Fatal(err)
						}
					}
					synctest.Wait()
					want := context.Canceled
					if end == "close" {
						cli.Close()
						want = ErrClosed
					} else {
						cancel()
					}
					synctest.Wait()
					select {
					case err := <-result:
						if err != want {
							t.Fatalf("got %v, want %v", err, want)
						}
					default:
						t.Fatal("borrow still blocked in health check")
					}
					if stats := cli.Stats(); stats.Open != 0 || stats.Idle != 0 || stats.Dials != 1 || len(cli.slots) != 0 {
						t.Fatalf("after interrupted probe: %+v, slots=%d", stats, len(cli.slots))
					}
					if rest, err := io.ReadAll(peer); len(rest) != 0 || err != nil {
						t.Fatalf("expected EOF without another write: %q, %v", rest, err)
					}
					if end == "cancel" {
						if err := cli.Ping(t.Context()); err != nil || dials != 2 {
							t.Fatalf("next borrow: err=%v, dials=%d", err, dials)
						}
					}
				})
			})
		}
	}
}

func TestClientDialCancellation(t *testing.T) {
	for _, before := range []bool{true, false} {
		t.Run(fmt.Sprintf("before=%v", before), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wire := new(scriptedConn)
			calls := 0
			cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) {
				calls++
				cancel()
				return NewConn(wire)
			}))
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			if before {
				cancel()
			}
			conn, err := cli.Dial(ctx)
			if conn != nil {
				defer conn.Close()
			}
			if err != context.Canceled || conn != nil || before && calls != 0 || !before && (calls != 1 || !wire.closed) {
				t.Fatalf("conn=%p, err=%v, dials=%d, closed=%v", conn, err, calls, wire.closed)
			}
		})
	}
}

func TestClientCloseDuringDial(t *testing.T) {
	wire := new(scriptedConn)
	var cli *Client
	var err error
	cli, err = Open("", WithDialer(func(context.Context) (*Conn, error) {
		cli.Close()
		return NewConn(wire)
	}))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := cli.Dial(t.Context())
	if err != ErrClosed || conn != nil || !wire.closed {
		t.Fatalf("conn=%p, err=%v, closed=%v", conn, err, wire.closed)
	}
}

func TestPendingUntilCompleteBulk(t *testing.T) {
	for _, read := range []string{"RecvString", "RecvBytes", "RecvAppendBytes", "RecvReply"} {
		t.Run(read, func(t *testing.T) {
			conn := newTestConn("$3\r\nab", 1)
			defer conn.Close()
			pipe, err := conn.Pipeline(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			pipe.Send("GET", "k")
			switch read {
			case "RecvString":
				_, err = pipe.RecvString()
			case "RecvBytes":
				_, err = pipe.RecvBytes()
			case "RecvAppendBytes":
				_, err = pipe.RecvAppendBytes(nil)
			case "RecvReply":
				err = pipe.RecvReply(func(*Reply) error { return nil })
			}
			if !errors.Is(err, io.EOF) || conn.Pending() != 1 {
				t.Fatalf("err=%v, pending=%d", err, conn.Pending())
			}
		})
	}
}
