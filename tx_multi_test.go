package redisgo

import (
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestTxRequiresMultiOK(t *testing.T) {
	const denied = RedisError("NOPERM MULTI denied")
	for _, tc := range []struct {
		name, ack string
		size      int
		want      error
	}{
		{"buffered", "-" + string(denied) + "\r\n", 1, denied},
		{"direct", "-" + string(denied) + "\r\n", 4096, denied},
		{"streamed", "-" + string(denied) + "\r\n", 2 * maxCmdBuf, denied},
		{"wrong status", "+QUEUED\r\n", 1, ErrProtocol},
		{"bulk OK", "$2\r\nOK\r\n", 4096, ErrProtocol},
		{"unknown session", "-ERR MULTI calls can not be nested\r\n", 1, RedisError("ERR MULTI calls can not be nested")},
		{"incomplete", "+O", 4096, io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := &scriptedConn{chunkConn: chunkConn{data: []byte(tc.ack), chunk: 1}}
			cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) { return NewConn(wire) }))
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			ctx := t.Context()
			called := false
			err = cli.Tx(ctx, func(tx *Tx) error {
				tx.Send("SELECT", 1)
				tx.Send("SET", "k", strings.Repeat("v", tc.size))
				if tc.size > 1 {
					if err := tx.Err(); !errors.Is(err, tc.want) {
						t.Fatalf("Send: %v, want %v", err, tc.want)
					}
					return nil
				}
				return tx.ExecReply(func(*Reply) error { called = true; return nil })
			})
			if err != tc.want || called || wire.written.String() != tcmd(tstr("MULTI")) {
				t.Fatalf("Tx: err=%v called=%t writes=%q", err, called, wire.written.String())
			}
			if !wire.closed || cli.Stats().Open != 0 {
				t.Fatalf("untrusted connection: closed=%t pool=%+v", wire.closed, cli.Stats())
			}
		})
	}
}

type multiGateWire struct {
	stepConn
	writes      []string
	atWrite     []int
	ackFinished time.Time
}

func (wire *multiGateWire) Read(dst []byte) (int, error) {
	n, err := wire.stepConn.Read(dst)
	if string(dst[:n]) == "K\r\n" {
		wire.ackFinished = time.Now()
	}
	return n, err
}

func (wire *multiGateWire) Write(data []byte) (int, error) {
	wire.writes = append(wire.writes, string(data))
	wire.atWrite = append(wire.atWrite, len(wire.replies))
	return len(data), nil
}

func TestTxMultiRoundTripDeadlines(t *testing.T) {
	const timeout = time.Minute
	for _, name := range []string{"per I/O", "context limit"} {
		t.Run(name, func(t *testing.T) {
			wire := &multiGateWire{stepConn: stepConn{replies: []string{"+O", "K\r\n", "+QUEUED\r\n", "*1\r\n:42\r\n"}}}
			conn, err := NewConn(wire, WithTimeout(timeout))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			ctx := context.Background()
			if name == "context limit" {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, time.Second*10)
				defer stop()
			}
			var value int64
			err = conn.Tx(ctx, func(tx *Tx) error {
				tx.Send("INCR", "k")
				return tx.ExecScan(&value)
			})
			if err != nil || value != 42 || conn.Pending() != 0 || conn.state != 0 ||
				!slices.Equal(wire.writes, []string{tcmd(tstr("MULTI")), tcmd(tstr("INCR"), tstr("k")) + tcmd(tstr("EXEC"))}) ||
				!slices.Equal(wire.atWrite, []int{4, 2}) {
				t.Fatalf("err=%v value=%d pending=%d state=%d writes=%q remaining replies at writes=%v", err, value, conn.Pending(), conn.state, wire.writes, wire.atWrite)
			}
			if len(wire.wd) != 2 || len(wire.rd) != 3 || wire.ackFinished.IsZero() {
				t.Fatalf("write deadlines=%v read deadlines=%v ACK=%v", wire.wd, wire.rd, wire.ackFinished)
			}
			if limit, ok := ctx.Deadline(); ok {
				for _, deadline := range append(wire.wd, wire.rd...) {
					if !deadline.Equal(limit) {
						t.Fatalf("deadline %v escaped context limit %v", deadline, limit)
					}
				}
			} else if wire.wd[1].Before(wire.ackFinished.Add(timeout)) || wire.rd[1].Before(wire.ackFinished.Add(timeout)) {
				t.Fatalf("stale deadline after ACK: write=%v read=%v ACK=%v", wire.wd, wire.rd, wire.ackFinished)
			}
		})
	}
}

type cancelAfterMulti struct {
	multiGateWire
	cancel context.CancelFunc
}

func (wire *cancelAfterMulti) SetWriteDeadline(deadline time.Time) error {
	err := wire.multiGateWire.SetWriteDeadline(deadline)
	if len(wire.wd) == 2 {
		wire.cancel()
	}
	return err
}

func TestTxCancelAfterMultiOKBeforeBody(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	wire := &cancelAfterMulti{cancel: cancel}
	wire.replies = []string{"+OK\r\n"}
	conn, err := NewConn(wire, WithWriteTimeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	err = conn.Tx(ctx, func(tx *Tx) error { tx.Send("INCR", "k"); return nil })
	if err != context.Canceled || !wire.closed || !slices.Equal(wire.writes, []string{tcmd(tstr("MULTI"))}) {
		t.Fatalf("err=%v closed=%t writes=%q", err, wire.closed, wire.writes)
	}
}

func TestWatchAfterMultiDenied(t *testing.T) {
	wire := &scriptedConn{chunkConn: chunkConn{data: []byte("+OK\r\n-NOPERM MULTI\r\n"), chunk: 1}}
	cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) { return NewConn(wire) }))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	ctx := t.Context()
	err = cli.Watch(ctx, []string{"k"}, func(conn *Conn) error {
		return conn.Tx(ctx, func(tx *Tx) error {
			tx.Send("UNWATCH")
			tx.Send("SELECT", 1)
			return nil
		})
	})
	want := tcmd(tstr("WATCH"), tstr("k")) + tcmd(tstr("MULTI"))
	if err != RedisError("NOPERM MULTI") || wire.written.String() != want || !wire.closed || cli.Stats().Open != 0 {
		t.Fatalf("err=%v writes=%q pool=%+v", err, wire.written.String(), cli.Stats())
	}
}

type shortMultiWrite struct{ scriptedConn }

func (wire *shortMultiWrite) Write(data []byte) (int, error) {
	return wire.scriptedConn.Write(data[:len(data)-1])
}

func TestTxShortMultiWrite(t *testing.T) {
	wire := new(shortMultiWrite)
	conn, err := NewConn(wire)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	err = conn.Tx(t.Context(), func(tx *Tx) error { tx.Send("INCR", "k"); return nil })
	want := tcmd(tstr("MULTI"))
	if err != io.ErrShortWrite || wire.written.String() != want[:len(want)-1] || !wire.closed {
		t.Fatalf("Tx: %v, closed=%t, writes=%q", err, wire.closed, wire.written.String())
	}
}

func TestTxInvalidQueueOrDiscardAck(t *testing.T) {
	for _, tc := range []struct {
		name, replies string
		discard       bool
	}{
		{"queued before EXEC", "+OK\r\n*1\r\n:1\r\n", false},
		{"queued before DISCARD", "+OK\r\n+OK\r\n", true},
		{"DISCARD", "+QUEUED\r\n+QUEUED\r\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := &scriptedConn{chunkConn: chunkConn{data: []byte("+OK\r\n" + tc.replies)}}
			conn, err := NewConn(wire, WithWriteBuffer(8))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			err = conn.Tx(t.Context(), func(tx *Tx) error {
				tx.Send("INCR", "k")
				if tc.discard {
					return tx.Discard()
				}
				return tx.ExecReply(func(*Reply) error { t.Fatal("unexpected EXEC result"); return nil })
			})
			if err != ErrProtocol || !wire.closed {
				t.Fatalf("err=%v closed=%t writes=%q", err, wire.closed, wire.written.String())
			}
		})
	}
}

func TestTxCancelDuringPartialMultiOK(t *testing.T) {
	for _, name := range []string{"inner", "outer"} {
		t.Run(name, func(t *testing.T) {
			local, peer := net.Pipe()
			defer peer.Close()
			if err := peer.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) { return NewConn(local, WithTimeout(0)) }))
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			inner, cancelInner := context.WithCancel(t.Context())
			defer cancelInner()
			outer, cancelOuter := context.WithCancel(t.Context())
			defer cancelOuter()
			result := make(chan error, 1)
			go func() {
				result <- cli.WithConn(outer, func(conn *Conn) error {
					return conn.Tx(inner, func(tx *Tx) error { tx.Send("INCR", "k"); return nil })
				})
			}()
			want := tcmd(tstr("MULTI"))
			buf := make([]byte, len(want))
			if _, err := io.ReadFull(peer, buf); err != nil || string(buf) != want {
				t.Fatalf("MULTI: %q, %v", buf, err)
			}
			if _, err := io.WriteString(peer, "+O"); err != nil {
				t.Fatal(err)
			}
			if name == "inner" {
				cancelInner()
			} else {
				cancelOuter()
			}
			select {
			case err := <-result:
				if err != context.Canceled || cli.Stats().Open != 0 {
					t.Fatalf("Tx: %v, pool=%+v", err, cli.Stats())
				}
			case <-time.After(2 * time.Second):
				t.Fatal("cancellation did not interrupt the MULTI acknowledgement")
			}
			if tail, err := io.ReadAll(peer); err != nil || len(tail) != 0 {
				t.Fatalf("writes after MULTI: %q, %v", tail, err)
			}
		})
	}
}
