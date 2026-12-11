package redisgo

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func pushAck(kind, name string, count int) string {
	return tcmd(tstr(kind), name, ":"+strconv.Itoa(count)+"\r\n")
}

type pushTestConn struct {
	*Conn
	t    *testing.T
	wire *scriptedConn
}

func newPushTestConn(t *testing.T) *pushTestConn {
	t.Helper()
	wire := new(scriptedConn)
	conn, err := NewConn(wire)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return &pushTestConn{conn, t, wire}
}

func (c *pushTestConn) send(cmd string, args ...any) {
	c.t.Helper()
	if err := c.Send(c.t.Context(), cmd, args...); err != nil {
		c.t.Fatal(err)
	}
}

func (c *pushTestConn) reject(want error, hint, cmd string, args ...any) {
	c.t.Helper()
	pending, buffered, written := c.Pending(), c.bw.Buffered(), c.wire.written.Len()
	if err := c.Send(c.t.Context(), cmd, args...); !errors.Is(err, want) || !strings.Contains(err.Error(), hint) {
		c.t.Fatalf("%s: got %v, want %v mentioning %s", cmd, err, want, hint)
	}
	if c.Pending() != pending || c.bw.Buffered() != buffered || c.wire.written.Len() != written {
		c.t.Fatalf("rejected %s changed pending commands, buffered bytes, or wire bytes", cmd)
	}
}

func (c *pushTestConn) recv(frame string, pending int) {
	c.t.Helper()
	c.wire.data = append(c.wire.data, frame...)
	called := false
	err := c.RecvReply(c.t.Context(), func(*Reply) error {
		called = true
		if c.Pending() != pending {
			c.t.Errorf("Pending() inside callback = %d, want %d", c.Pending(), pending)
		}
		return nil
	})
	var want error
	if frame[0] == '-' {
		want = RedisError(frame[1 : len(frame)-2])
	}
	if err != want || called != (want == nil) || c.Pending() != pending {
		c.t.Fatalf("RecvReply: %v, called %t, pending %d; want %v, pending %d", err, called, c.Pending(), want, pending)
	}
}

func TestPushPending(t *testing.T) {
	conn := newPushTestConn(t)
	ack := pushAck("subscribe", tstr("ch"), 1)
	msg := tpush("message", "ch", "payload")
	conn.send("EVAL", "return {'subscribe','ch',1}", 0)
	conn.send("sUbScRiBe", []string{"ch", "other"})
	conn.reject(ErrPending, "RecvReply", "PING")
	conn.recv(ack, 1) // EVAL data, not a confirmation
	conn.recv(ack, 1)
	conn.recv(msg, 1)
	conn.reject(ErrPending, "RecvReply", "MONITOR")
	conn.recv(pushAck("subscribe", tstr("other"), 2), 0)
	conn.send("PSUBSCRIBE", "p*")
	conn.recv(pushAck("psubscribe", tstr("p*"), 3), 0)
	conn.send("PING")
	conn.reject(ErrPending, "RecvReply", "RESET")
	conn.recv(msg, 1)
	conn.recv(tpush("pmessage", "p*", "pub", "payload"), 1)
	conn.recv(tpush("pong", ""), 0)
	conn.send("UNSUBSCRIBE")
	conn.recv(pushAck("unsubscribe", tstr("ch"), 2), 1)
	conn.recv(pushAck("unsubscribe", tstr("other"), 1), 0)
	conn.send("UNSUBSCRIBE")
	conn.recv(pushAck("unsubscribe", "$-1\r\n", 1), 0)
	conn.send("PUNSUBSCRIBE")
	conn.recv(pushAck("punsubscribe", tstr("p*"), 0), 0)
	conn.send("MGET", "a", "b", "c")
	conn.reject(ErrPending, "RecvReply", "PING")
	conn.recv(msg, 0)
}

func TestPushAmbiguousShardUnsubscribe(t *testing.T) {
	conn := newPushTestConn(t)
	ack := pushAck("sunsubscribe", tstr("sh"), 0)
	conn.send("sSuBsCrIbE", "sh")
	conn.reject(ErrPending, "RecvReply", "SUNSUBSCRIBE", "sh")
	conn.recv(tconfirm("ssubscribe", "sh"), 0)
	conn.reject(ErrPushMode, "new connection", "sUnSuBsCrIbe", "sh")
	conn.reject(ErrPushMode, "new connection", "SUNSUBSCRIBE")
	conn.send("EVAL", "return {'sunsubscribe','sh',0}", 0)
	conn.recv(ack, 1) // slot move, then identical EVAL data
	conn.recv(ack, 0)
	conn.send("SUNSUBSCRIBE", "sh")
	conn.recv(ack, 0)
	conn.send("SSUBSCRIBE", "sh")
	conn.recv(tconfirm("ssubscribe", "sh"), 0)
	conn.send("RESET")
	conn.recv("-NOPERM denied\r\n", 0)
	conn.reject(ErrPushMode, "new connection", "SUNSUBSCRIBE")
	conn.send("RESET")
	conn.recv("+RESET\r\n", 0)
	conn.send("SUNSUBSCRIBE")
	conn.recv(pushAck("sunsubscribe", "$-1\r\n", 0), 0)
}

func TestPushMonitorStream(t *testing.T) {
	conn := newPushTestConn(t)
	conn.send("MONITOR")
	conn.reject(ErrPending, "RecvReply", "MONITOR")
	conn.recv("-NOPERM denied\r\n", 0)
	conn.send("monitor")
	conn.recv("+OK\r\n", 0)
	for _, cmd := range []string{"PING", "MONITOR", "RESET", "SUBSCRIBE"} {
		conn.reject(ErrPushMode, "Close", cmd)
	}
	conn.recv("+opaque stream data\r\n", 0)
}

func checkPushInMulti(t *testing.T, ctx context.Context, conn *Conn, end, channel string) {
	t.Helper()
	reject := func() {
		t.Helper()
		pending, buffered, writes := conn.Pending(), conn.bw.Buffered(), conn.writes
		for _, cmd := range []string{"SUBSCRIBE", "pSuBsCrIbE", "SSUBSCRIBE", "UNSUBSCRIBE", "PUNSUBSCRIBE", "SUNSUBSCRIBE", "MONITOR"} {
			var args []any
			if cmd != "MONITOR" {
				args = []any{channel, channel + ":other"}
			}
			err := conn.Send(ctx, cmd, args...)
			if !errors.Is(err, ErrPending) || !strings.Contains(err.Error(), "EXEC or DISCARD") {
				t.Fatalf("%s after MULTI: got %v", cmd, err)
			}
			if conn.Pending() != pending || conn.bw.Buffered() != buffered || conn.writes != writes || conn.state&statePush != 0 {
				t.Fatalf("%s after MULTI changed the connection: pending %d, buffered %d, writes %d, state %b",
					cmd, conn.Pending(), conn.bw.Buffered(), conn.writes, conn.state)
			}
		}
	}
	read := func(want string, pending int) {
		t.Helper()
		err := conn.RecvReply(ctx, func(r *Reply) error {
			if want == "empty EXEC" {
				if r.t != ReplyArray || len(r.array) != 0 {
					t.Fatalf("EXEC: got %v, want an empty array", r)
				}
			} else if r.t != ReplySimpleString || string(r.b) != want {
				t.Fatalf("got %v, want +%s", r, want)
			}
			return nil
		})
		if err != nil || conn.Pending() != pending {
			t.Fatalf("%s: got %v, pending %d, want %d", want, err, conn.Pending(), pending)
		}
	}
	if err := conn.Send(ctx, "WATCH", channel); err != nil {
		t.Fatal(err)
	}
	if err := conn.Send(ctx, "MULTI"); err != nil {
		t.Fatal(err)
	}
	reject()
	read("OK", 1)
	read("OK", 0)
	reject()
	if err := conn.Send(ctx, end); err != nil {
		t.Fatal(err)
	}
	if err := conn.Send(ctx, "PING"); err != nil {
		t.Fatal(err)
	}
	reject()
	if end == "EXEC" {
		read("empty EXEC", 1)
	} else {
		read("OK", 1)
	}
	read("PONG", 0)
}

func TestPushInManualMulti(t *testing.T) {
	for _, end := range []string{"EXEC", "DISCARD"} {
		t.Run(end, func(t *testing.T) {
			reply := "+OK\r\n"
			if end == "EXEC" {
				reply = "*0\r\n"
			}
			conn := newTestConn("+OK\r\n+OK\r\n"+reply+"+PONG\r\n"+tconfirm("subscribe", "a"), 2)
			defer conn.Close()
			checkPushInMulti(t, t.Context(), conn, end, "a")
			if err := conn.Send(t.Context(), "SUBSCRIBE", "a"); err != nil {
				t.Fatal(err)
			}
			if err := conn.RecvReply(t.Context(), func(r *Reply) error { return confirmSubscription(r, "subscribe", "a", 1) }); err != nil || conn.Pending() != 0 {
				t.Fatalf("SUBSCRIBE after %s: got %v, pending %d", end, err, conn.Pending())
			}
		})
	}
}

func TestPushSubscribeRequiresAck(t *testing.T) {
	for _, tc := range []struct {
		name, wire string
		want       error
	}{
		{"status", "+OK\r\n", ErrTypeMismatch},
		{"error", "-NOPERM denied\r\n", RedisError("NOPERM denied")},
		{"missing count", tpush("subscribe", "ch"), ErrProtocol},
		{"message", tpush("message", "ch", "payload"), ErrProtocol},
		{"pong", tpush("pong", ""), ErrProtocol},
		{"wrong tag", tconfirm("psubscribe", "ch"), ErrProtocol},
		{"uppercase tag", tconfirm("SUBSCRIBE", "ch"), ErrProtocol},
		{"status tag", tcmd("+subscribe\r\n", tstr("ch"), ":1\r\n"), ErrProtocol},
		{"wrong channel", tconfirm("subscribe", "other"), ErrProtocol},
		{"null channel", pushAck("subscribe", "$-1\r\n", 1), ErrProtocol},
		{"bulk count", tpush("subscribe", "ch", "1"), ErrProtocol},
		{"zero count", pushAck("subscribe", tstr("ch"), 0), ErrProtocol},
		{"count did not increase", pushAck("subscribe", tstr("ch"), 1), ErrProtocol},
		{"count skipped a channel", pushAck("subscribe", tstr("ch"), 3), ErrProtocol},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli, _, pushes := pubsubClient(t, tconfirm("subscribe", "first")+tc.wire, time.Second)
			defer close(pushes)
			if sub, err := cli.Subscribe(t.Context(), "first", "ch"); sub != nil || !errors.Is(err, tc.want) {
				t.Fatalf("Subscribe: got %v, %v; want nil, %v", sub, err, tc.want)
			}
		})
	}
}

func TestPushMalformedConfirmationDoesNotCompleteCommand(t *testing.T) {
	for _, tc := range []struct {
		cmd, reply string
		args       []any
		want       error
	}{
		{"SUBSCRIBE", "+OK\r\n", []any{"ch"}, ErrTypeMismatch},
		{"PSUBSCRIBE", tconfirm("subscribe", "ch"), []any{"ch"}, ErrProtocol},
		{"SSUBSCRIBE", pushAck("ssubscribe", "$-1\r\n", 1), []any{"ch"}, ErrProtocol},
		{"UNSUBSCRIBE", pushAck("unsubscribe", "$-1\r\n", 0), []any{"ch"}, ErrProtocol},
		{"SUBSCRIBE", pushAck("subscribe", tstr("ch"), 0), []any{"ch"}, ErrProtocol},
		{"MONITOR", "+PONG\r\n", nil, ErrProtocol},
	} {
		t.Run(tc.cmd, func(t *testing.T) {
			conn := newTestConn(tc.reply, 0)
			defer conn.Close()
			if err := conn.Send(t.Context(), tc.cmd, tc.args...); err != nil {
				t.Fatal(err)
			}
			called := false
			err := conn.RecvReply(t.Context(), func(*Reply) error { called = true; return nil })
			if !errors.Is(err, tc.want) || called || conn.Pending() != 1 || !errors.Is(conn.Err(), tc.want) {
				t.Fatalf("RecvReply: %v, callback %t, pending %d, conn error %v", err, called, conn.Pending(), conn.Err())
			}
		})
	}
}

func TestRedisPushTrackingInvalidation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	sub, err := Dial(ctx, "127.0.0.1:6379")
	if err != nil {
		t.Skip("redis not available:", err)
	}
	defer sub.Close()
	tracker, err := Dial(ctx, "127.0.0.1:6379")
	if err != nil {
		t.Fatal(err)
	}
	defer tracker.Close()
	key := "redisgo:push-tracking:" + strconv.FormatInt(time.Now().UnixNano(), 10)
	id, err := sub.Int64(ctx, "CLIENT", "ID")
	if err != nil {
		t.Fatal(err)
	}
	if err := sub.Send(ctx, "PSUBSCRIBE", key+":*"); err != nil {
		t.Fatal(err)
	}
	if err := sub.RecvReply(ctx, func(r *Reply) error { return confirmSubscription(r, "psubscribe", key+":*", 1) }); err != nil {
		t.Fatal(err)
	}
	if err := tracker.Exec(ctx, "CLIENT", "TRACKING", "ON", "REDIRECT", id); err != nil {
		t.Fatal(err)
	}
	if err := tracker.Exec(ctx, "GET", key); err != ErrNil {
		t.Fatalf("GET: got %v, want ErrNil", err)
	}
	if err := tracker.Exec(ctx, "SET", key, "value", "EX", 5); err != nil {
		t.Fatal(err)
	}
	if err := sub.Send(ctx, "PING"); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"message", "pong"} {
		err := sub.RecvReply(ctx, func(r *Reply) error {
			parts, err := r.Array()
			if err != nil {
				return err
			}
			if len(parts) == 0 || string(parts[0].b) != kind {
				t.Fatalf("expected %s, got %v", kind, parts)
			}
			if kind == "message" && (len(parts) != 3 || string(parts[1].b) != "__redis__:invalidate" ||
				len(parts[2].array) != 1 || string(parts[2].array[0].b) != key) {
				t.Fatalf("unexpected tracking invalidation: %v", parts)
			}
			pending := 0
			if kind == "message" {
				pending = 1
			}
			if sub.Pending() != pending {
				t.Fatalf("Pending() after %s: got %d, want %d", kind, sub.Pending(), pending)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestRedisPushMonitor(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := Dial(ctx, "127.0.0.1:6379")
	if err != nil {
		t.Skip("redis not available:", err)
	}
	defer conn.Close()
	marker := "redisgo:push-monitor:" + strconv.FormatInt(time.Now().UnixNano(), 10)
	if err := conn.Send(ctx, "MONITOR"); err != nil {
		t.Fatal(err)
	}
	if err := conn.RecvReply(ctx, func(r *Reply) error {
		if !r.IsOK() || conn.Pending() != 0 {
			t.Fatalf("MONITOR: got %v, pending %d", r, conn.Pending())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	peer, err := Dial(ctx, "127.0.0.1:6379")
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if err := peer.Exec(ctx, "PING", marker); err != nil {
		t.Fatal(err)
	}
	for seen := false; !seen; {
		err := conn.RecvReply(ctx, func(r *Reply) error {
			if r.t != ReplySimpleString || conn.Pending() != 0 {
				t.Fatalf("MONITOR event: type %s, pending %d", r.t, conn.Pending())
			}
			seen = strings.Contains(ss(r.b), marker)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestRedisPushPending(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := Dial(ctx, "127.0.0.1:6379")
	if err != nil {
		t.Skip("redis not available:", err)
	}
	defer conn.Close()
	pub, err := Dial(ctx, "127.0.0.1:6379")
	if err != nil {
		t.Fatal(err)
	}
	defer pub.Close()
	channel := "redisgo:push-pending:" + strconv.FormatInt(time.Now().UnixNano(), 10)
	checkPushInMulti(t, ctx, conn, "EXEC", channel)
	recv := func(kind string, pending int) {
		t.Helper()
		err := conn.RecvReply(ctx, func(r *Reply) error {
			parts, err := r.Array()
			if err != nil {
				return err
			}
			if len(parts) == 0 || string(parts[0].b) != kind || conn.Pending() != pending {
				t.Fatalf("want %s with %d pending, got %v with %d", kind, pending, parts, conn.Pending())
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := conn.Send(ctx, "SUBSCRIBE", channel, channel+":other"); err != nil {
		t.Fatal(err)
	}
	recv("subscribe", 1)
	recv("subscribe", 0)
	if n, err := pub.Int(ctx, "PUBLISH", channel, "payload"); err != nil || n < 1 {
		t.Fatalf("PUBLISH: got %d, %v", n, err)
	}
	if err := conn.Send(ctx, "PING"); err != nil {
		t.Fatal(err)
	}
	recv("message", 1)
	recv("pong", 0)
	if err := conn.Send(ctx, "UNSUBSCRIBE"); err != nil {
		t.Fatal(err)
	}
	recv("unsubscribe", 1)
	recv("unsubscribe", 0)
	if err := conn.Send(ctx, "EVAL", "return {'message', ARGV[1], 'payload'}", 0, channel); err != nil {
		t.Fatal(err)
	}
	recv("message", 0)
}

func TestPushMissingReplyTimesOut(t *testing.T) {
	for _, last := range []string{"subscribe", "pong"} {
		t.Run(last, func(t *testing.T) {
			client, server := net.Pipe()
			defer server.Close()
			conn, err := NewConn(client, WithReadTimeout(30*time.Millisecond))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			names := []string{"a"}
			if last == "subscribe" {
				names = append(names, "b")
			}
			go func() {
				if _, err := server.Read(make([]byte, 256)); err == nil {
					_, _ = io.WriteString(server, tconfirm("subscribe", "a")+tpush("message", "a", "payload"))
					_, _ = io.Copy(io.Discard, server)
				}
			}()
			if err := conn.Send(ctx, "SUBSCRIBE", names); err != nil {
				t.Fatal(err)
			}
			recv := func() error { return conn.RecvReply(ctx, func(*Reply) error { return nil }) }
			if err := recv(); err != nil {
				t.Fatal(err)
			}
			if last == "pong" {
				if err := conn.Send(ctx, "PING"); err != nil {
					t.Fatal(err)
				}
			}
			if err := recv(); err != nil {
				t.Fatal(err)
			}
			if err := recv(); !errors.Is(err, os.ErrDeadlineExceeded) || ctx.Err() != nil || conn.Err() == nil {
				t.Fatalf("missing %s: want read timeout before context deadline, got %v (ctx %v, conn %v)", last, err, ctx.Err(), conn.Err())
			}
		})
	}
}
