package redisgo

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// subServer returns a Client whose connections, with the read timeout given,
// are served by a fake server: it writes handle(args) for each command it
// reads, reports the command on cmds, and writes what is sent on pushes.
func subServer(t *testing.T, timeout time.Duration, handle func(args []string) string) (cli *Client, cmds <-chan []string, pushes chan<- string) {
	t.Helper()
	cmdc := make(chan []string, 64)
	pushc := make(chan string)
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) {
		client, server := net.Pipe()
		var mu sync.Mutex
		write := func(s string) error {
			mu.Lock()
			defer mu.Unlock()
			_, err := io.WriteString(server, s)
			return err
		}
		go func() {
			for {
				select {
				case push := <-pushc:
					if write(push) != nil {
						return
					}
				case <-done:
					server.Close()
					return
				}
			}
		}()
		go func() {
			defer server.Close()
			br := bufio.NewReader(server)
			for {
				args, err := readCommand(br)
				if err != nil {
					return
				}
				cmdc <- args
				if reply := handle(args); reply != "" && write(reply) != nil {
					return
				}
			}
		}()
		return NewConn(client, WithReadTimeout(timeout), WithWriteTimeout(timeout))
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cli.Close() })
	return cli, cmdc, pushc
}

func readCommand(br *bufio.Reader) ([]string, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return nil, err
	}
	n, err := strconv.Atoi(strings.TrimSuffix(line[1:], "\r\n"))
	if err != nil {
		return nil, err
	}
	args := make([]string, n)
	for i := range args {
		if line, err = br.ReadString('\n'); err != nil {
			return nil, err
		}
		size, err := strconv.Atoi(strings.TrimSuffix(line[1:], "\r\n"))
		if err != nil {
			return nil, err
		}
		b := make([]byte, size+2)
		if _, err := io.ReadFull(br, b); err != nil {
			return nil, err
		}
		args[i] = string(b[:size])
	}
	return args, nil
}

func TestSubscriptionChanges(t *testing.T) {
	ctx := context.Background()
	cli, cmds, pushes := subServer(t, time.Second, func(args []string) string {
		switch strings.Join(args, " ") {
		case "SUBSCRIBE a":
			return tack("subscribe", "a", 1)
		case "SUBSCRIBE b c":
			return tpush("message", "a", "early") + tack("subscribe", "b", 2) +
				tpush("pmessage", "x*", "xy", "other") + tack("subscribe", "c", 3)
		case "PSUBSCRIBE p*":
			return tack("psubscribe", "p*", 4)
		case "UNSUBSCRIBE a":
			return tpush("message", "a", "last") + tack("unsubscribe", "a", 3)
		case "PUNSUBSCRIBE p*":
			return tack("punsubscribe", "p*", 2)
		}
		return "-ERR unexpected\r\n"
	})
	sub, err := cli.Subscribe(ctx, "a")
	mustNoErr(t, err)
	defer sub.Close()
	mustNoErr(t, sub.Subscribe(ctx, "b", "c"))
	mustNoErr(t, sub.PSubscribe(ctx, "p*"))
	mustNoErr(t, sub.Unsubscribe(ctx, "a"))
	mustNoErr(t, sub.PUnsubscribe(ctx, "p*"))
	var sent []string
	for range 5 {
		sent = append(sent, strings.Join(<-cmds, " "))
	}
	if !slices.Equal(sent, []string{"SUBSCRIBE a", "SUBSCRIBE b c", "PSUBSCRIBE p*", "UNSUBSCRIBE a", "PUNSUBSCRIBE p*"}) ||
		len(sub.channels) != 2 || sub.channels["b"] != "b" || sub.channels["c"] != "c" || len(sub.patterns) != 0 {
		t.Fatalf("sent=%q channels=%v patterns=%v", sent, sub.channels, sub.patterns)
	}
	if msg, err := sub.Receive(ctx); err != nil || msg != (Message{Channel: "a", Payload: "early"}) {
		t.Fatalf("early: %+v, %v", msg, err)
	}
	mustNoErr(t, sub.ReceiveReply(ctx, func(r *Reply) error {
		aa, err := r.Array()
		if err != nil || len(aa) != 4 {
			t.Fatalf("got %v, %v", aa, err)
		}
		for i, want := range []string{"pmessage", "x*", "xy", "other"} {
			if b, err := aa[i].RawBytes(); err != nil || string(b) != want {
				t.Fatalf("element %d: %q, %v", i, b, err)
			}
		}
		return nil
	}))
	if msg, err := sub.Receive(ctx); err != nil || msg != (Message{Channel: "a", Payload: "last"}) {
		t.Fatalf("last: %+v, %v", msg, err)
	}
	go func() { pushes <- tpush("message", "c", "now") }()
	if msg, err := sub.Receive(ctx); err != nil || msg != (Message{Channel: "c", Payload: "now"}) || sub.queue != nil {
		t.Fatalf("now: %+v, %v, queue=%d", msg, err, len(sub.queue))
	}
}

func TestSubscriptionChangeErrors(t *testing.T) {
	ctx := context.Background()
	var deny sync.Map
	cli, cmds, pushes := subServer(t, time.Second, func(args []string) string {
		if _, ok := deny.Load(args[1]); ok {
			return "-NOPERM denied\r\n"
		}
		if args[1] == "slow" {
			return ""
		}
		return tack(strings.ToLower(args[0]), args[1], 1)
	})
	subscribe := func(c *Client, ch <-chan []string) *Subscription {
		t.Helper()
		sub, err := c.Subscribe(ctx, "a")
		if err != nil {
			t.Fatal(err)
		}
		<-ch
		return sub
	}

	sub := subscribe(cli, cmds)
	defer sub.Close()
	for name, err := range map[string]error{
		"Subscribe":    sub.Subscribe(ctx),
		"PSubscribe":   sub.PSubscribe(ctx),
		"Unsubscribe":  sub.Unsubscribe(ctx),
		"PUnsubscribe": sub.PUnsubscribe(ctx),
	} {
		if !errors.Is(err, ErrInvalidArgument) || strings.Contains(name, "Un") != strings.Contains(err.Error(), "Close") {
			t.Errorf("%s empty: %v", name, err)
		}
	}

	deny.Store("secret", true)
	var re RedisError
	if err := sub.Subscribe(ctx, "secret"); !errors.As(err, &re) || re.Code() != "NOPERM" {
		t.Fatalf("expect NOPERM, got %v", err)
	}
	<-cmds
	if _, ok := sub.channels["secret"]; ok {
		t.Fatal("channel added on NOPERM")
	}
	go func() { pushes <- tpush("message", "a", "still") }()
	if msg, err := sub.Receive(ctx); err != nil || msg.Payload != "still" {
		t.Fatalf("after NOPERM: %+v, %v", msg, err)
	}

	for _, end := range []string{"cancel", "deadline", "read timeout", "close"} {
		timeout := time.Second
		if end == "read timeout" {
			timeout = 30 * time.Millisecond
		}
		sc, scmds, _ := subServer(t, timeout, func(args []string) string {
			if args[1] == "slow" {
				return ""
			}
			return tack("subscribe", args[1], 1)
		})
		sub := subscribe(sc, scmds)
		cctx, cancel := context.WithCancel(ctx)
		if end == "deadline" {
			cctx, cancel = context.WithTimeout(ctx, 30*time.Millisecond)
		}
		errc := make(chan error, 1)
		go func() { errc <- sub.PSubscribe(cctx, "slow") }()
		<-scmds
		want := error(context.Canceled)
		switch end {
		case "cancel":
			cancel()
		case "deadline":
			want = context.DeadlineExceeded
		case "read timeout":
			want = os.ErrDeadlineExceeded
		case "close":
			want = ErrClosed
			sub.Close()
		}
		awaitRecvErr(t, errc, want)
		cancel()
		if _, err := sub.Receive(ctx); !errors.Is(err, ErrClosed) {
			t.Fatalf("%s: expect closed, got %v", end, err)
		}
		sub.Close()
	}

	for _, tc := range []struct {
		name, wire string
		want       error
	}{
		{"status", "+OK\r\n", ErrProtocol}, {"nil", "$-1\r\n", ErrProtocol},
		{"error after a confirmation", tack("subscribe", "b", 2) + "-ERR late\r\n", RedisError("ERR late")},
		{"missing count", tpush("subscribe", "b"), ErrProtocol}, {"pong", tpush("pong", ""), ErrProtocol},
		{"wrong kind", tack("psubscribe", "b", 2), ErrProtocol}, {"uppercase kind", tack("SUBSCRIBE", "b", 2), ErrProtocol},
		{"wrong name", tack("subscribe", "other", 2), ErrProtocol}, {"null name", "*3\r\n" + tstr("subscribe") + "$-1\r\n:2\r\n", ErrProtocol},
		{"count did not change", tack("subscribe", "b", 1), ErrProtocol}, {"count skipped", tack("subscribe", "b", 3), ErrProtocol},
	} {
		sc, _, _ := subServer(t, time.Second, func(args []string) string {
			if args[1] == "a" {
				return tack("subscribe", "a", 1)
			}
			return tc.wire
		})
		sub, _ := sc.Subscribe(ctx, "a")
		if err := sub.Subscribe(ctx, "b", "c"); err != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, err, tc.want)
		}
		if _, err := sub.Receive(ctx); !errors.Is(err, ErrClosed) {
			t.Errorf("%s after error: got %v", tc.name, err)
		}
		sub.Close()
	}
}

func TestSubscriptionReceiveReply(t *testing.T) {
	ctx := context.Background()
	const channel = "__redis__:invalidate"
	cli, _, pushes := subServer(t, time.Second, func(args []string) string { return tack("subscribe", args[1], 1) })
	sub, _ := cli.Subscribe(ctx, channel)
	defer sub.Close()
	go func() {
		pushes <- tcmd(tstr("message"), tstr(channel), tcmd(tstr("k1"), tstr("k2"))) +
			tack("unsubscribe", "old", 1) + tpush("message", channel, "text")
	}()
	elem2 := func(r *Reply, check func(*Reply) error) error {
		aa, err := r.Array()
		if err != nil || len(aa) != 3 {
			return err
		}
		return check(&aa[2])
	}
	var keys []string
	if err := sub.ReceiveReply(ctx, func(r *Reply) error {
		if err := sub.ReceiveReply(ctx, func(*Reply) error { return nil }); err != ErrPending {
			t.Errorf("reentrant ReceiveReply: %v", err)
		}
		if _, err := sub.Receive(ctx); err != ErrPending {
			t.Errorf("reentrant Receive: %v", err)
		}
		return elem2(r, func(e *Reply) error { return e.Scan(&keys) })
	}); err != nil || !slices.Equal(keys, []string{"k1", "k2"}) {
		t.Fatalf("got %q, %v", keys, err)
	}
	var payload string
	if err := sub.ReceiveReply(ctx, func(r *Reply) error {
		return elem2(r, func(e *Reply) error { b, err := e.RawBytes(); payload = string(b); return err })
	}); err != nil || payload != "text" {
		t.Fatalf("got %q, %v", payload, err)
	}
	boom := errors.New("boom")
	go func() { pushes <- tpush("message", channel, "again") }()
	if err := sub.ReceiveReply(ctx, func(*Reply) error { return boom }); err != boom {
		t.Fatalf("fn error: %v", err)
	}
	if err := sub.ReceiveReply(ctx, nil); err != errNilFunc {
		t.Fatalf("nil fn: %v", err)
	}
	dctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if err := sub.ReceiveReply(dctx, func(*Reply) error { t.Error("called"); return nil }); err != context.DeadlineExceeded {
		t.Fatalf("timeout: %v", err)
	}
	go func() { pushes <- tpush("message", channel, "after") }()
	if msg, err := sub.Receive(ctx); err != nil || msg.Payload != "after" {
		t.Fatalf("after timeout: %+v, %v", msg, err)
	}
}

func TestClientMonitor(t *testing.T) {
	ctx := context.Background()
	newMonitor := func(t *testing.T, lines string) (*Client, <-chan []string) {
		cli, cmds, _ := subServer(t, time.Second, func(args []string) string {
			if args[0] == "MONITOR" {
				return "+OK\r\n" + lines
			}
			return "-ERR unexpected\r\n"
		})
		return cli, cmds
	}
	collect := func(cli *Client, mctx context.Context) (lines []string, errs []error) {
		for line, err := range cli.Monitor(mctx) {
			if err != nil {
				errs = append(errs, err)
			} else {
				lines = append(lines, line)
			}
		}
		return lines, errs
	}

	cli, cmds := newMonitor(t, "+1.1 [0 127.0.0.1:1] \"PING\"\r\n+1.2 [0 127.0.0.1:1] \"GET\" \"k\"\r\n")
	var lines []string
	for line, err := range cli.Monitor(ctx) {
		mustNoErr(t, err)
		if lines = append(lines, line); len(lines) == 2 {
			break
		}
	}
	if len(lines) != 2 || !strings.HasSuffix(lines[0], `"PING"`) || !strings.HasSuffix(lines[1], `"GET" "k"`) || !slices.Equal(<-cmds, []string{"MONITOR"}) {
		t.Fatalf("lines=%q", lines)
	}
	cli.subs.Lock()
	n := len(cli.subs.m)
	cli.subs.Unlock()
	if n != 0 || cli.Stats().Open != 0 {
		t.Fatalf("expect closed on break: %d kept, %+v", n, cli.Stats())
	}

	for _, end := range []string{"cancel", "close"} {
		synctest.Test(t, func(t *testing.T) {
			cli, cmds := newMonitor(t, "")
			mctx, cancel := context.WithCancel(ctx)
			defer cancel()
			go func() {
				<-cmds
				synctest.Wait()
				if end == "close" {
					cli.Close()
				} else {
					cancel()
				}
			}()
			gotLines, errs := collect(cli, mctx)
			want := error(context.Canceled)
			if end == "close" {
				want = ErrClosed
			}
			if len(gotLines) != 0 || len(errs) != 1 || !errors.Is(errs[0], want) {
				t.Fatalf("%s: lines=%q errs=%v want=%v", end, gotLines, errs, want)
			}
		})
	}

	for name, tc := range map[string]struct {
		wire      string
		wantLines int
	}{
		"integer":     {"+1.1 [0 127.0.0.1:1] \"PING\"\r\n:1\r\n+1.2 [0 127.0.0.1:1] \"PING\"\r\n", 1},
		"bulk string": {tstr("line"), 0},
	} {
		cli, _ = newMonitor(t, tc.wire)
		if gotLines, errs := collect(cli, ctx); len(gotLines) != tc.wantLines || len(errs) != 1 || errs[0] != ErrProtocol {
			t.Errorf("%s: lines=%q errs=%v", name, gotLines, errs)
		}
	}

	cli, _, _ = subServer(t, time.Second, func([]string) string { return "-NOPERM denied\r\n" })
	if _, errs := collect(cli, ctx); len(errs) != 1 || errs[0] != RedisError("NOPERM denied") {
		t.Fatalf("refused: %v", errs)
	}
	cli.Close()
	if _, errs := collect(cli, ctx); len(errs) != 1 || errs[0] != ErrClosed {
		t.Fatalf("closed Client: %v", errs)
	}
}

func TestRedisSubscriptionChanges(t *testing.T) {
	pub, key := liveRedis(t, "6.2")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	prefix := key("")
	name := strings.ReplaceAll(prefix, ":", "-")
	cli, err := Open(liveAddr, WithClientName(name))
	mustNoErr(t, err)
	defer cli.Close()
	sub, err := cli.Subscribe(ctx, prefix+"a")
	mustNoErr(t, err)
	defer sub.Close()
	publish := func(ch, payload string, want int64) {
		t.Helper()
		if n, err := pub.Int64(ctx, Cmd("PUBLISH", ch, payload)); err != nil || n != want {
			t.Fatalf("PUBLISH %s: got %d, %v; want %d", ch, n, err, want)
		}
	}
	receive := func(want Message) {
		t.Helper()
		if msg, err := sub.Receive(ctx); err != nil || msg != want {
			t.Fatalf("got %+v, %v; want %+v", msg, err, want)
		}
	}
	mustNoErr(t, sub.Subscribe(ctx, prefix+"b", prefix+"c"))
	mustNoErr(t, sub.PSubscribe(ctx, prefix+"p*"))
	publish(prefix+"b", "1", 1)
	publish(prefix+"pq", "2", 1)
	receive(Message{Channel: prefix + "b", Payload: "1"})
	receive(Message{Channel: prefix + "pq", Pattern: prefix + "p*", Payload: "2"})
	mustNoErr(t, sub.Unsubscribe(ctx, prefix+"a", prefix+"b"))
	mustNoErr(t, sub.PUnsubscribe(ctx, prefix+"p*"))
	publish(prefix+"a", "gone", 0)
	publish(prefix+"pq", "gone", 0)
	publish(prefix+"c", "3", 1)
	receive(Message{Channel: prefix + "c", Payload: "3"})

	mustNoErr(t, sub.Subscribe(ctx, "__redis__:invalidate"))
	list, err := pub.String(ctx, Cmd("CLIENT", "LIST"))
	mustNoErr(t, err)
	var id string
	for line := range strings.SplitSeq(list, "\n") {
		if strings.Contains(line, " name="+name+" ") {
			id, _, _ = strings.Cut(strings.TrimPrefix(line, "id="), " ")
		}
	}
	if id == "" {
		t.Fatalf("no connection named %s in %q", name, list)
	}
	tracker, err := Dial(ctx, liveAddr)
	mustNoErr(t, err)
	defer tracker.Close()
	tracked := key("tracked")
	mustNoErr(t, tracker.Exec(ctx, Cmd("CLIENT", "TRACKING", "ON", "REDIRECT", id)))
	if err := tracker.Exec(ctx, Cmd("GET", tracked)); err != ErrNil {
		t.Fatalf("GET: %v", err)
	}
	mustNoErr(t, pub.Exec(ctx, Cmd("SET", tracked, "v", "EX", Seconds(time.Minute))))
	var keys []string
	if err := sub.ReceiveReply(ctx, func(r *Reply) error {
		aa, err := r.Array()
		if err != nil {
			return err
		}
		if len(aa) != 3 || aa[0].t != ReplyBulkString || string(aa[1].b) != "__redis__:invalidate" {
			t.Fatalf("got %v", aa)
		}
		return aa[2].Scan(&keys)
	}); err != nil || !slices.Equal(keys, []string{tracked}) {
		t.Fatalf("invalidation: %q, %v", keys, err)
	}
	mustNoErr(t, tracker.Exec(ctx, Cmd("GET", tracked)))
	mustNoErr(t, pub.Exec(ctx, Cmd("DEL", tracked)))
	publish(prefix+"c", "4", 1)
	receive(Message{Channel: prefix + "c", Payload: "4"})
}

func TestRedisMonitor(t *testing.T) {
	peer, key := liveRedis(t, "6.2")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cli, err := Open(liveAddr)
	mustNoErr(t, err)
	defer cli.Close()
	marker := key("echo")
	seen, echoed := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			if err := peer.Exec(ctx, Cmd("ECHO", marker)); err != nil {
				echoed <- err
				return
			}
			select {
			case <-seen:
				echoed <- nil
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}()
	for line, err := range cli.Monitor(ctx) {
		mustNoErr(t, err)
		if strings.Contains(line, `"ECHO" "`+marker+`"`) {
			break
		}
	}
	close(seen)
	mustNoErr(t, <-echoed)
	cli.subs.Lock()
	n := len(cli.subs.m)
	cli.subs.Unlock()
	if n != 0 {
		t.Fatalf("expect Monitor closed, %d kept", n)
	}
}
