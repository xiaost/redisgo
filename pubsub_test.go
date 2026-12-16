package redisgo

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"
)

// pubsubClient returns a Client whose conns, with the read timeout given, are
// served by a fake server: it answers the first command of a conn with
// confirm, then writes what is sent on pushes, each in one Write, and closes
// the conn when pushes is closed. Sending "" returns once the client read
// all that was sent before. got reports the command of the first conn.
func pubsubClient(t *testing.T, confirm string, timeout time.Duration, wrap ...func(net.Conn) net.Conn) (cli *Client, got <-chan string, pushes chan<- string) {
	t.Helper()
	gotc := make(chan string, 1)
	pushc := make(chan string)
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) {
		client, server := net.Pipe()
		for _, w := range wrap {
			client = w(client)
		}
		go func() {
			defer server.Close()
			buf := make([]byte, 512)
			n, err := server.Read(buf)
			if err != nil {
				return
			}
			select {
			case gotc <- string(buf[:n]):
			default:
			}
			if _, err := server.Write([]byte(confirm)); err != nil {
				return
			}
			for {
				select {
				case push, ok := <-pushc:
					if !ok {
						return
					}
					if push != "" {
						if _, err := server.Write([]byte(push)); err != nil {
							return
						}
					}
				case <-done:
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
	return cli, gotc, pushc
}

// receiving returns once a Receive of sub in another goroutine waits for a
// message, in the synctest bubble of the test.
func receiving(t *testing.T, sub *Subscription) {
	t.Helper()
	synctest.Wait()
	sub.mu.Lock()
	waiting := sub.waiting
	sub.mu.Unlock()
	if !waiting {
		t.Fatal("no Receive is waiting")
	}
}

func recvAsync(sub *Subscription, ctx context.Context) <-chan error {
	errc := make(chan error, 1)
	go func() { _, err := sub.Receive(ctx); errc <- err }()
	return errc
}

func awaitRecvErr(t *testing.T, errc <-chan error, want error) {
	t.Helper()
	select {
	case err := <-errc:
		if !errors.Is(err, want) {
			t.Fatalf("got %v, want %v", err, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("Receive stuck (want %v)", want)
	}
}

func subscribeOne(t *testing.T, confirm string, timeout time.Duration, channels []string, wrap ...func(net.Conn) net.Conn) (*Client, *Subscription, chan<- string) {
	t.Helper()
	cli, _, pushes := pubsubClient(t, confirm, timeout, wrap...)
	sub, err := cli.Subscribe(context.Background(), channels...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sub.Close() })
	return cli, sub, pushes
}

func TestSubscriptionReceive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		news := string([]byte("news"))
		cli, got, pushes := pubsubClient(t, tconfirm("subscribe", "news", "alerts"), 20*time.Millisecond)
		sub, err := cli.Subscribe(ctx, news, "alerts")
		mustNoErr(t, err)
		defer sub.Close()
		if sub.c.blocking {
			t.Fatalf("expect no blocking flag once confirmed")
		}
		if cmd := <-got; cmd != tcmd(tstr("SUBSCRIBE"), tstr("news"), tstr("alerts")) {
			t.Fatalf("unexpected command %q", cmd)
		}

		go func() {
			time.Sleep(60 * time.Millisecond)
			pushes <- tpush("message", "news", "hello")
			pushes <- tack("unsubscribe", "old", 2)
			pushes <- tpush("message", "alerts", "") + tpush("message", "other", "bin\r\n\x00")
		}()
		for _, want := range []Message{
			{Channel: "news", Payload: "hello"},
			{Channel: "alerts"},
			{Channel: "other", Payload: "bin\r\n\x00"},
		} {
			msg, err := sub.Receive(ctx)
			if err != nil || msg != want {
				t.Fatalf("got %+v %v, want %+v", msg, err, want)
			}
			if msg.Channel == "news" && unsafe.StringData(msg.Channel) != unsafe.StringData(news) {
				t.Fatal("expect channel returned as string subscribed with")
			}
		}

		close(pushes)
		if _, err := sub.Receive(ctx); !errors.Is(err, io.EOF) {
			t.Fatalf("expect io.EOF, got %v", err)
		}
		if _, err := sub.Receive(ctx); !errors.Is(err, ErrClosed) || errors.Is(err, io.EOF) || !strings.HasSuffix(err.Error(), ": EOF") {
			t.Fatalf("expect ErrClosed by EOF, got %v", err)
		}
		mustNoErr(t, sub.Close())
		if _, err := sub.Receive(ctx); err != ErrClosed {
			t.Fatalf("expect ErrClosed after Close, got %v", err)
		}
	})
}

func TestSubscriptionPatternsAndErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("patterns and malformed message", func(t *testing.T) {
		cli, got, pushes := pubsubClient(t, tconfirm("psubscribe", "news.*"), 5*time.Second)
		sub, _ := cli.PSubscribe(ctx, "news.*")
		defer sub.Close()
		if cmd := <-got; cmd != tcmd(tstr("PSUBSCRIBE"), tstr("news.*")) {
			t.Fatalf("unexpected command %q", cmd)
		}
		go func() { pushes <- tpush("pmessage", "news.*", "news.go", "1.26") }()
		if msg, err := sub.Receive(ctx); err != nil || msg != (Message{Channel: "news.go", Pattern: "news.*", Payload: "1.26"}) {
			t.Fatalf("got %+v %v", msg, err)
		}
		go func() { pushes <- "*3\r\n" + tstr("message") + tstr("ch") + ":1\r\n" }()
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if msg, err := sub.Receive(rctx); err != ErrProtocol || msg != (Message{}) {
			t.Fatalf("expect ErrProtocol, got %+v %v", msg, err)
		}
		if msg, err := sub.Receive(rctx); !errors.Is(err, ErrClosed) || msg != (Message{}) || sub.c.Err() == nil {
			t.Fatalf("expect ErrClosed and closed conn, got %+v %v (%v)", msg, err, sub.c.Err())
		}
	})

	t.Run("unknown push", func(t *testing.T) {
		for name, push := range map[string]string{
			"pong": tpush("pong", ""), "message of 4": tpush("message", "ch", "a", "b"), "pmessage of 3": tpush("pmessage", "ch", "a"),
			"unknown kind": tpush("smessage", "ch", "a"), "confirmation of nothing": "*3\r\n" + tstr("subscribe") + tstr("ch") + ":-1\r\n",
			"integer": ":1\r\n", "simple string": "+OK\r\n", "bulk string": tstr("message"), "nil": "$-1\r\n", "empty array": "*0\r\n",
		} {
			for _, via := range []string{"Receive", "ReceiveReply"} {
				_, sub, pushes := subscribeOne(t, tconfirm("subscribe", "ch"), time.Second, []string{"ch"})
				go func() { pushes <- push + tpush("message", "ch", "after") }()
				recv := func() error {
					if via == "Receive" {
						_, err := sub.Receive(ctx)
						return err
					}
					return sub.ReceiveReply(ctx, func(*Reply) error { return nil })
				}
				if err := recv(); err != ErrProtocol {
					t.Errorf("%s of %s: got %v", via, name, err)
				}
				if err := recv(); !errors.Is(err, ErrClosed) || !strings.HasSuffix(err.Error(), ": "+ErrProtocol.Error()) {
					t.Errorf("%s after %s: got %v", via, name, err)
				}
				sub.Close()
			}
		}
	})

	t.Run("invalidations, error push, leaves Client", func(t *testing.T) {
		const channel = "__redis__:invalidate"
		_, sub, pushes := subscribeOne(t, tconfirm("subscribe", channel), time.Second, []string{channel})
		go func() {
			pushes <- tcmd(tstr("message"), tstr(channel), tcmd(tstr("key"))) +
				tcmd(tstr("message"), tstr(channel), "$-1\r\n") + tpush("message", channel, "publication")
		}()
		if msg, err := sub.Receive(ctx); err != nil || msg != (Message{Channel: channel, Payload: "publication"}) {
			t.Fatalf("after invalidations: got %+v %v", msg, err)
		}

		_, sub2, pushes2 := subscribeOne(t, tconfirm("subscribe", "ch"), time.Second, []string{"ch"})
		go func() { pushes2 <- "-ERR pushed\r\n" }()
		if _, err := sub2.Receive(ctx); err != RedisError("ERR pushed") {
			t.Fatalf("error reply: %v", err)
		}

		cli3, _ := Open("", WithDialer(func(context.Context) (*Conn, error) {
			return NewConn(&scriptedConn{data: []byte(tack("subscribe", "c", 1) + "+what\r\n")})
		}))
		defer cli3.Close()
		sub3, _ := cli3.Subscribe(ctx, "c")
		subsCount := func() int { cli3.subs.Lock(); defer cli3.subs.Unlock(); return len(cli3.subs.m) }
		if registered := subsCount(); registered != 1 {
			t.Fatalf("registered %d", registered)
		}
		if _, err := sub3.Receive(ctx); err != ErrProtocol || subsCount() != 0 {
			t.Fatalf("Receive/left: %v, %d", err, subsCount())
		}
		sub3.mu.Lock()
		watching := sub3.stop != nil
		sub3.mu.Unlock()
		if watching {
			t.Fatal("ended Subscription still watching")
		}

		// Queued ReceiveReply invalidates both the Reply and its elements on return.
		cli4, _ := Open("", WithDialer(func(context.Context) (*Conn, error) {
			return NewConn(&scriptedConn{data: []byte(tack("subscribe", "a", 1) + tpush("message", "a", "queued") + tack("subscribe", "b", 2))})
		}))
		defer cli4.Close()
		sub4, err := cli4.Subscribe(ctx, "a")
		mustNoErr(t, err)
		defer sub4.Close()
		mustNoErr(t, sub4.Subscribe(ctx, "b"))
		var kept, keptElem *Reply
		mustNoErr(t, sub4.ReceiveReply(ctx, func(r *Reply) error {
			arr, err := r.Array()
			if err != nil || len(arr) != 3 {
				return err
			}
			kept, keptElem = r, &arr[2]
			return nil
		}))
		if _, err := kept.Array(); err == nil {
			t.Fatal("kept queued *Reply still valid after ReceiveReply")
		}
		if _, err := keptElem.String(); err == nil {
			t.Fatal("kept queued element *Reply still valid after ReceiveReply")
		}
		if sub4.held.t != typeUnset {
			t.Fatalf("s.held not cleared: %v", sub4.held.t)
		}

		// Client.Subscribe preserves caller context.Canceled when caller cancels before Client.Close.
		callerCtx, cancelCaller := context.WithCancel(ctx)
		var cli5 *Client
		cli5, _ = Open("", WithDialer(func(dctx context.Context) (*Conn, error) {
			cancelCaller()
			cli5.Close()
			return nil, dctx.Err()
		}))
		if _, err := cli5.Subscribe(callerCtx, "ch"); err != context.Canceled {
			t.Fatalf("Subscribe caller cancel before Close: got %v, want context.Canceled", err)
		}
	})
}

func TestSubscriptionContextsAndStates(t *testing.T) {
	bg := context.Background()
	mustRecv := func(t *testing.T, sub *Subscription, ctx context.Context, want string) {
		t.Helper()
		if msg, err := sub.Receive(ctx); err != nil || msg.Payload != want {
			t.Fatalf("got %+v %v, want payload %q", msg, err, want)
		}
	}

	t.Run("contexts", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cli, _, pushes := pubsubClient(t, tconfirm("subscribe", "ch"), 5*time.Second)
			sctx, scancel := context.WithCancel(bg)
			sub, _ := cli.Subscribe(sctx, "ch")
			defer sub.Close()
			scancel()

			ctx, cancel := context.WithCancel(bg)
			errc := recvAsync(sub, ctx)
			receiving(t, sub)
			cancel()
			awaitRecvErr(t, errc, context.Canceled)
			if _, err := sub.Receive(ctx); err != context.Canceled {
				t.Fatalf("expect context.Canceled again, got %v", err)
			}
			dctx, dcancel := context.WithTimeout(bg, 20*time.Millisecond)
			defer dcancel()
			for range 2 {
				if _, err := sub.Receive(dctx); err != context.DeadlineExceeded {
					t.Fatalf("expect DeadlineExceeded, got %v", err)
				}
			}
			go func() { pushes <- tpush("message", "ch", "one") }()
			mustRecv(t, sub, bg, "one")
		})
	})

	t.Run("buffered messages and Close mid-frame", func(t *testing.T) {
		_, sub, pushes := subscribeOne(t, tconfirm("subscribe", "ch"), 5*time.Second, []string{"ch"})
		pushes <- tpush("message", "ch", "one") + tpush("message", "ch", "two")
		ctx, cancel := context.WithCancel(bg)
		mustRecv(t, sub, ctx, "one")
		cancel()
		if _, err := sub.Receive(ctx); err != context.Canceled {
			t.Fatalf("expect context.Canceled, got %v", err)
		}
		mustRecv(t, sub, bg, "two")
		errc := recvAsync(sub, bg)
		pushes <- tpush("message", "ch", "three")[:10]
		pushes <- ""
		sub.Close()
		awaitRecvErr(t, errc, ErrClosed)
	})

	t.Run("ended after confirmation", func(t *testing.T) {
		for _, end := range []string{"Close", "cancel"} {
			var wire *hookConn
			_, sub, pushes := subscribeOne(t, tconfirm("subscribe", "ch"), 5*time.Second, []string{"ch"}, func(nc net.Conn) net.Conn {
				wire = &hookConn{Conn: nc, interrupted: make(chan bool, 1)}
				return wire
			})
			ctx, cancel := context.WithCancel(bg)
			defer cancel()
			want := context.Canceled
			wire.afterRead = cancel
			if end == "Close" {
				want, wire.afterRead = ErrClosed, func() { sub.Close() }
			}
			pushes <- tconfirm("subscribe", "ch") + tpush("message", "ch", "one")
			if msg, err := sub.Receive(ctx); err != want {
				t.Fatalf("%s: expect %v, got %+v, %v", end, want, msg, err)
			}
			if end == "cancel" {
				mustRecv(t, sub, bg, "one")
			}
		}
	})

	t.Run("interrupt ends with its call", func(t *testing.T) {
		for _, when := range []string{"during", "after"} {
			t.Run(when, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					_, sub, pushes := subscribeOne(t, tconfirm("subscribe", "ch"), 5*time.Second, []string{"ch"})
					ctx, cancel := context.WithCancel(bg)
					defer cancel()
					if when == "during" {
						errc := recvAsync(sub, ctx)
						receiving(t, sub)
						cancel()
						awaitRecvErr(t, errc, context.Canceled)
					} else {
						pushes <- tpush("message", "ch", "one")
						mustRecv(t, sub, ctx, "one")
						cancel()
						synctest.Wait()
					}
					msg, done := tpush("message", "ch", "two"), make(chan error, 1)
					go func() { _, err := sub.Receive(bg); done <- err }()
					pushes <- msg[:10]
					pushes <- ""
					pushes <- msg[10:]
					if err := <-done; err != nil {
						t.Fatalf("next Receive: %v", err)
					}
				})
			})
		}
	})

	t.Run("interrupts keep messages", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const total = 300
			_, sub, pushes := subscribeOne(t, tconfirm("subscribe", "ch"), 5*time.Second, []string{"ch"})
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range total {
					if i%7 == 0 {
						time.Sleep(time.Millisecond)
					}
					pushes <- tpush("message", "ch", strconv.Itoa(i))
				}
			}()
			timeouts := 0
			for next, i := 0, 0; next < total; i++ {
				ctx, cancel := context.WithTimeout(bg, time.Duration(i%5)*200*time.Microsecond)
				msg, err := sub.Receive(ctx)
				cancel()
				if err == context.DeadlineExceeded {
					timeouts++
					continue
				}
				if err != nil || msg.Channel != "ch" || msg.Payload != strconv.Itoa(next) {
					t.Fatalf("message %d: got %+v %v", next, msg, err)
				}
				next++
			}
			wg.Wait()
			if timeouts == 0 {
				t.Fatal("expect some Receive to time out")
			}

			ctx, cancel := context.WithCancel(bg)
			errc := recvAsync(sub, ctx)
			go cancel()
			sub.Close()
			if err := <-errc; err != ErrClosed && err != context.Canceled {
				t.Fatalf("expect ErrClosed or context.Canceled, got %v", err)
			}
			if _, err := sub.Receive(bg); err != ErrClosed {
				t.Fatalf("expect ErrClosed, got %v", err)
			}
		})
	})
}

func TestSubscriptionPartialFrame(t *testing.T) {
	tctx, tcancel := context.WithTimeout(context.Background(), time.Minute)
	defer tcancel()
	for _, ctx := range []context.Context{context.Background(), tctx} {
		local, peer := net.Pipe()
		wire := &hookConn{Conn: local, noDeadlines: true}
		conn, _ := NewConn(wire, WithReadTimeout(0), WithWriteTimeout(0))
		sub := &Subscription{cli: &Client{}, c: conn, nc: wire, channels: map[string]string{"ch": "ch"}}
		frame := tpush("message", "ch", "payload")
		go func() {
			if _, err := io.WriteString(peer, frame[:1]); err == nil {
				_, _ = io.WriteString(peer, frame[1:])
			}
		}()
		if msg, err := sub.Receive(ctx); err != nil || msg != (Message{Channel: "ch", Payload: "payload"}) {
			t.Fatalf("fragmented without deadlines: %+v, %v", msg, err)
		}
		sub.Close()
		peer.Close()
	}

	frame := tpush("message", "ch", "payload")
	partial := frame[:len(frame)-3]
	for _, start := range []string{"from wire", "already buffered"} {
		for _, end := range []string{"cancel", "deadline", "read timeout", "close"} {
			t.Run(start+"/"+end, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					confirm, readTimeout := tconfirm("subscribe", "ch"), time.Duration(0)
					if start == "already buffered" {
						confirm += partial
					}
					if end == "read timeout" {
						readTimeout = time.Second
					}
					var wire *hookConn
					_, sub, pushes := subscribeOne(t, confirm, readTimeout, []string{"ch"}, func(nc net.Conn) net.Conn {
						wire = &hookConn{Conn: nc, interrupted: make(chan bool, 2)}
						return wire
					})
					ctx, cancel := context.WithCancel(t.Context())
					if end == "deadline" || end == "read timeout" {
						ctx, cancel = context.WithTimeout(t.Context(), 2*time.Second)
					}
					defer cancel()
					if start == "from wire" && end == "cancel" {
						wire.afterRead = func() { cancel(); <-wire.interrupted }
					}
					result := recvAsync(sub, ctx)
					if start == "from wire" {
						pushes <- partial
					}
					synctest.Wait()
					var want error
					switch end {
					case "cancel":
						cancel()
						want = context.Canceled
					case "deadline":
						if d, _ := ctx.Deadline(); len(wire.deadlines()) == 0 || !wire.deadlines()[len(wire.deadlines())-1].Equal(d) {
							t.Fatalf("deadlines %v, want %v", wire.deadlines(), d)
						}
						time.Sleep(2 * time.Second)
						want = context.DeadlineExceeded
					case "read timeout":
						time.Sleep(readTimeout)
						want = os.ErrDeadlineExceeded
					case "close":
						sub.Close()
						want = ErrClosed
					}
					synctest.Wait()
					awaitRecvErr(t, result, want)
					if end != "close" && !errors.Is(sub.c.Err(), want) {
						t.Fatalf("conn err=%v, want %v", sub.c.Err(), want)
					}
					if _, err := sub.Receive(ctx); !errors.Is(err, ErrClosed) {
						t.Fatalf("after interrupted frame: %v", err)
					}
				})
			})
		}
	}
}

func TestSubscriptionInterruptRaces(t *testing.T) {
	bg := context.Background()
	synctest.Test(t, func(t *testing.T) {
		var hc *hookConn
		_, sub, pushes := subscribeOne(t, tconfirm("subscribe", "ch"), 0, []string{"ch"}, func(nc net.Conn) net.Conn {
			hc = &hookConn{Conn: nc, interrupted: make(chan bool, 1)}
			return hc
		})
		ctx, cancel := context.WithCancel(bg)
		hc.afterRead = func() { cancel(); <-hc.interrupted }
		errc := recvAsync(sub, ctx)
		pushes <- tpush("message", "ch", "one")
		awaitRecvErr(t, errc, nil)

		ctx, cancel = context.WithCancel(bg)
		hc.beforeLift = func() { cancel(); <-hc.interrupted }
		awaitRecvErr(t, recvAsync(sub, ctx), context.Canceled)
		go func() { pushes <- tpush("message", "ch", "two") }()
		awaitRecvErr(t, recvAsync(sub, bg), nil)

		ctx, cancel = context.WithCancel(bg)
		defer cancel()
		errc = recvAsync(sub, ctx)
		receiving(t, sub)
		sub.Close()
		awaitRecvErr(t, errc, ErrClosed)
		sub.mu.Lock()
		watching := sub.stop != nil
		sub.mu.Unlock()
		if watching {
			t.Fatal("Close left watch active")
		}

		_, sub, _ = subscribeOne(t, tconfirm("subscribe", "ch"), 0, []string{"ch"}, func(nc net.Conn) net.Conn {
			return &hookConn{Conn: nc, noDeadlines: true}
		})
		dctx, dcancel := context.WithTimeout(bg, 20*time.Millisecond)
		defer dcancel()
		awaitRecvErr(t, recvAsync(sub, dctx), context.DeadlineExceeded)
		if err := <-recvAsync(sub, bg); err == nil || err == ErrClosed {
			t.Fatalf("expect closed conn error, got %v", err)
		}
	})
}

func TestSubscriptionIgnoresStaleInterrupt(t *testing.T) {
	entered := make(chan struct{})
	var armed atomic.Bool
	_, sub, pushes := subscribeOne(t, tconfirm("subscribe", "ch"), 0, []string{"ch"}, func(c net.Conn) net.Conn {
		return &hookConn{Conn: c, beforeRead: func() {
			if armed.CompareAndSwap(true, false) {
				close(entered)
			}
		}}
	})
	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	go func() { pushes <- tpush("message", "ch", "one") }()
	if m, err := sub.Receive(ctxA); err != nil || m.Payload != "one" {
		t.Fatalf("Receive under A: %+v, %v", m, err)
	}
	sub.mu.Lock()
	genA := sub.gen
	sub.mu.Unlock()

	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelB()
	got := make(chan string, 1)
	armed.Store(true)
	go func() {
		m, err := sub.Receive(ctxB)
		if err != nil {
			t.Errorf("Receive under B: %v", err)
		}
		got <- m.Payload
	}()
	<-entered
	sub.interrupt(genA)
	go func() { pushes <- tpush("message", "ch", "two") }()
	if p := <-got; p != "two" {
		t.Errorf("Receive under B after stale interrupt: %q", p)
	}

	// Canceling a reused ctx between enterCtx and watchCtx must not miss the
	// interrupt in Subscribe/Unsubscribe (which would stall forever on a quiet peer).
	_, sub2, pushes2 := subscribeOne(t, tconfirm("subscribe", "ch"), 0, []string{"ch"})
	rctx, rcancel := context.WithCancel(context.Background())
	defer rcancel()
	wctx := &tripCtx{Context: rctx, cancel: rcancel}
	go func() { pushes2 <- tpush("message", "ch", "warm") }()
	if m, err := sub2.Receive(wctx); err != nil || m.Payload != "warm" {
		t.Fatalf("warm Receive: %+v, %v", m, err)
	}
	wctx.trip.Store(true)
	if err := sub2.Subscribe(wctx, "ch2"); err != context.Canceled {
		t.Fatalf("Subscribe on canceled reused ctx: got %v, want context.Canceled", err)
	}
	go func() { pushes2 <- tpush("message", "ch", "after") }()
	if m, err := sub2.Receive(context.Background()); err != nil || m.Payload != "after" {
		t.Fatalf("Receive after canceled Subscribe: %+v, %v", m, err)
	}
}

type tripCtx struct {
	context.Context
	cancel context.CancelFunc
	trip   atomic.Bool
}

func (c *tripCtx) Err() error {
	if c.trip.CompareAndSwap(true, false) {
		c.cancel()
		return nil
	}
	return c.Context.Err()
}

func TestSubscriptionCloseAndNilCtx(t *testing.T) {
	ctx := context.Background()

	// Close stops watch of last call's ctx.
	_, subW, pushesW := subscribeOne(t, tconfirm("subscribe", "ch"), 0, []string{"ch"})
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { pushesW <- tpush("message", "ch", "one") }()
	_, err := subW.Receive(cctx)
	mustNoErr(t, err)
	subW.mu.Lock()
	watched := subW.stop != nil
	subW.mu.Unlock()
	subW.Close()
	subW.mu.Lock()
	stopped := subW.stop == nil || !subW.stop()
	subW.mu.Unlock()
	if !watched || !stopped {
		t.Fatalf("watch lifecycle: watched=%v stopped=%v", watched, stopped)
	}

	synctest.Test(t, func(t *testing.T) {
		cli, sub, _ := subscribeOne(t, tconfirm("subscribe", "ch"), 5*time.Second, []string{"ch"})
		errc := recvAsync(sub, ctx)
		receiving(t, sub)
		mustNoErr(t, sub.Close())
		awaitRecvErr(t, errc, ErrClosed)
		if err := sub.Close(); err != nil || len(cli.subs.m) != 0 {
			t.Fatalf("Close idempotent/forget: err=%v left=%d", err, len(cli.subs.m))
		}

		sub, _ = cli.Subscribe(ctx, "ch")
		errc = recvAsync(sub, ctx)
		receiving(t, sub)
		cli.Close()
		awaitRecvErr(t, errc, ErrClosed)
		if _, err := cli.Subscribe(ctx, "ch"); err != ErrClosed {
			t.Fatalf("expect ErrClosed from closed Client, got %v", err)
		}

		var zero Subscription
		for _, s := range []*Subscription{&zero, nil} {
			if _, err := s.Receive(ctx); err != ErrClosed || s.Close() != nil {
				t.Fatalf("unusable Subscription: got %v", err)
			}
		}
		var nilCtx context.Context
		for name, s := range map[string]*Subscription{"nil": nil, "closed": sub} {
			for method, err := range map[string]error{
				"Subscribe":    s.Subscribe(nilCtx, "a"),
				"PSubscribe":   s.PSubscribe(nilCtx, "a*"),
				"Unsubscribe":  s.Unsubscribe(nilCtx, "ch"),
				"PUnsubscribe": s.PUnsubscribe(nilCtx, "a*"),
				"Receive":      func() error { _, err := s.Receive(nilCtx); return err }(),
				"ReceiveReply": s.ReceiveReply(nilCtx, func(*Reply) error { return nil }),
			} {
				if err != errNilCtx {
					t.Errorf("%s Subscription, %s: got %v", name, method, err)
				}
			}
		}
	})
}

func TestSubscribeSetupAndErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("validation, NOPERM, duplicate, timeout", func(t *testing.T) {
		cli, _, _ := pubsubClient(t, "-NOPERM denied\r\n", 5*time.Second)
		if _, err := cli.Subscribe(ctx); err != errNoChannels {
			t.Fatalf("no channels: got %v", err)
		}
		if _, err := cli.PSubscribe(ctx); err != errNoChannels {
			t.Fatalf("no patterns: got %v", err)
		}
		var emptySub Subscription
		if err := emptySub.Unsubscribe(ctx); err != errNoUnsub {
			t.Fatalf("no unsub channels: got %v", err)
		}
		if err := emptySub.PUnsubscribe(ctx); err != errNoPUnsub {
			t.Fatalf("no punsub patterns: got %v", err)
		}
		var re RedisError
		if _, err := cli.Subscribe(ctx, "secret"); !errors.As(err, &re) || re.Code() != "NOPERM" || len(cli.subs.m) != 0 {
			t.Fatalf("NOPERM: got %v, kept %d", err, len(cli.subs.m))
		}

		_, sub, pushes := subscribeOne(t, tconfirm("subscribe", "ch", "ch"), 5*time.Second, []string{"ch", "ch"})
		go func() { pushes <- tpush("message", "ch", "x") }()
		if msg, err := sub.Receive(ctx); err != nil || msg.Payload != "x" {
			t.Fatalf("duplicate subscribe: %+v %v", msg, err)
		}

		cli, _, _ = pubsubClient(t, "", 5*time.Second)
		dctx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
		defer cancel()
		if _, err := cli.Subscribe(dctx, "ch"); err != context.DeadlineExceeded {
			t.Fatalf("deadline: got %v", err)
		}
		cli, _, _ = pubsubClient(t, "", 30*time.Millisecond)
		dctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if _, err := cli.Subscribe(dctx, "ch"); !errors.Is(err, os.ErrDeadlineExceeded) || err == context.DeadlineExceeded {
			t.Fatalf("read timeout: got %v", err)
		}
	})

	t.Run("refused Subscribe and Monitor close conn", func(t *testing.T) {
		cli, wire := scriptedClient(t, "-NOPERM denied\r\n")
		if _, err := cli.Subscribe(ctx, "ch"); err != RedisError("NOPERM denied") || !wire.closed {
			t.Fatalf("refused Subscribe: err=%v closed=%v", err, wire.closed)
		}
		cli, wire = scriptedClient(t, "-NOPERM denied\r\n")
		n := 0
		for _, err := range cli.Monitor(ctx) {
			if n++; err != RedisError("NOPERM denied") {
				t.Fatalf("Monitor: %v", err)
			}
		}
		if n != 1 || !wire.closed {
			t.Fatalf("refused Monitor: n=%d closed=%v", n, wire.closed)
		}
	})

	t.Run("Client.Close races setup", func(t *testing.T) {
		var cli *Client
		cli, _ = Open("", WithDialer(func(context.Context) (*Conn, error) {
			client, server := net.Pipe()
			go func() {
				defer server.Close()
				buf := make([]byte, 128)
				if _, err := server.Read(buf); err == nil {
					_, _ = server.Write([]byte(tconfirm("subscribe", "ch")))
					_, _ = server.Read(buf)
				}
			}()
			cli.Close()
			return NewConn(client)
		}))
		if sub, err := cli.Subscribe(ctx, "ch"); err != ErrClosed || sub != nil || len(cli.subs.m) != 0 {
			t.Fatalf("Subscribe during Client.Close: sub=%v err=%v kept=%d", sub, err, len(cli.subs.m))
		}

		var nc net.Conn
		cli2, _, _ := pubsubClient(t, tconfirm("subscribe", "ch"), 0, func(c net.Conn) net.Conn { nc = c; return c })
		cli2.listened = func() { cli2.Close() }
		if sub, err := cli2.Subscribe(ctx, "ch"); err != ErrClosed || sub != nil {
			t.Fatalf("Subscribe closed before keeping: %v, %v", sub, err)
		}
		if _, err := nc.Write([]byte("x")); err == nil {
			t.Error("Subscription conn still open")
		}
	})

	t.Run("setup cancellation and close", func(t *testing.T) {
		openStage := func(t *testing.T, stage, confirm string) (*Client, <-chan struct{}) {
			sig, release := make(chan struct{}), make(chan struct{})
			t.Cleanup(func() { close(release) })
			if confirm != "" || stage == "unconfirmed" {
				cli, started, _ := pubsubClient(t, confirm, 0)
				go func() { <-started; close(sig) }()
				return cli, sig
			}
			client, server := net.Pipe()
			t.Cleanup(func() { server.Close(); client.Close() })
			cli, _ := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
				if stage != "dial" {
					return NewConn(client, WithReadTimeout(0), WithWriteTimeout(0))
				}
				close(sig)
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-release:
					return nil, io.EOF
				}
			}))
			t.Cleanup(func() { cli.Close() })
			if stage != "dial" {
				go func() {
					n := 1
					if stage == "partial frame" {
						n = len(tcmd(tstr("SUBSCRIBE"), tstr("ch")))
					}
					_, _ = io.ReadFull(server, make([]byte, n))
					if stage == "partial frame" {
						_, _ = io.WriteString(server, "*3\r\n")
					}
					close(sig)
				}()
			}
			return cli, sig
		}

		for _, tc := range []struct {
			stage, confirm string
			names          []string
		}{
			{"unconfirmed", "", []string{"ch"}}, {"partial confirm list", tconfirm("subscribe", "a"), []string{"a", "b"}},
			{"dial", "", []string{"ch"}}, {"write", "", []string{"ch"}}, {"partial frame", "", []string{"ch"}},
		} {
			for _, end := range []string{"cancel", "close"} {
				t.Run(tc.stage+"/"+end, func(t *testing.T) {
					cli, sig := openStage(t, tc.stage, tc.confirm)
					cctx, cancel := context.WithCancel(ctx)
					defer cancel()
					result := make(chan error, 1)
					go func() { _, err := cli.Subscribe(cctx, tc.names...); result <- err }()
					<-sig
					want := context.Canceled
					if end == "close" {
						cli.Close()
						want = ErrClosed
					} else {
						cancel()
					}
					awaitRecvErr(t, result, want)
				})
			}
		}
	})
}

func TestSubscriptionReceiveAllocs(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	c, _ := NewConn(client, WithReadTimeout(0))
	sub := &Subscription{cli: &Client{}, c: c, nc: c.conn, channels: map[string]string{"news": "news"}}
	defer sub.Close()
	frame := []byte(tpush("message", "news", "payload-of-a-message"))
	go func() {
		for {
			if _, err := server.Write(frame); err != nil {
				return
			}
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, cctx := range []context.Context{context.Background(), ctx} {
		if allocs := testing.AllocsPerRun(200, func() {
			if msg, err := sub.Receive(cctx); err != nil || msg.Channel != "news" {
				t.Fatal(msg, err)
			}
		}); allocs != 1 {
			t.Fatalf("expect 1 alloc per message, got %v", allocs)
		}
	}
}
