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
	"testing"
	"testing/synctest"
	"time"
	"unsafe"
)

func tpush(parts ...string) string {
	var sb strings.Builder
	sb.WriteString("*" + string(rune('0'+len(parts))) + "\r\n")
	for _, p := range parts {
		sb.WriteString(tstr(p))
	}
	return sb.String()
}

// pubsubClient returns a Client whose conns, with the read timeout given, are
// served by a fake server: it answers the first command of a conn with
// confirm, then writes what is sent on pushes, each in one Write, and closes
// the conn when pushes is closed. Sending "" returns once the client read
// all that was sent before. got reports the command of the first conn.
func pubsubClient(t *testing.T, confirm string, timeout time.Duration, wrap ...func(net.Conn) net.Conn) (cli *Client, got <-chan string, pushes chan<- string) {
	t.Helper()
	gotc := make(chan string, 1)
	pushc := make(chan string)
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
			default: // only the first command is reported
			}
			if _, err := server.Write([]byte(confirm)); err != nil {
				return
			}
			for push := range pushc {
				if push == "" {
					continue
				}
				if _, err := server.Write([]byte(push)); err != nil {
					return
				}
			}
		}()
		return NewConn(client, WithTimeout(timeout))
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cli.Close() })
	return cli, gotc, pushc
}

// receiving returns once a Receive of sub in another goroutine waits for a
// message.
func receiving(t *testing.T, sub *Subscription) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		sub.mu.Lock()
		waiting := sub.waiting
		sub.mu.Unlock()
		if waiting {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no Receive is waiting")
		}
	}
}

func tconfirm(kind string, names ...string) string {
	var sb strings.Builder
	distinct := make(map[string]bool)
	for _, name := range names {
		distinct[name] = true
		sb.WriteString("*3\r\n" + tstr(kind) + tstr(name) + ":" + strconv.Itoa(len(distinct)) + "\r\n")
	}
	return sb.String()
}

func TestSubscriptionReceive(t *testing.T) {
	ctx := context.Background()
	news := string([]byte("news")) // not a constant, to tell a copy apart
	cli, got, pushes := pubsubClient(t, tconfirm("subscribe", "news", "alerts"), 20*time.Millisecond)
	sub, err := cli.Subscribe(ctx, news, "alerts")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if sub.c.br.block != 0 || sub.c.blockIn != 0 {
		t.Fatalf("expect no reply awaited once confirmed, got block %v for %d replies", sub.c.br.block, sub.c.blockIn)
	}
	if cmd := <-got; cmd != tcmd(tstr("SUBSCRIBE"), tstr("news"), tstr("alerts")) {
		t.Fatalf("unexpected command %q", cmd)
	}

	go func() {
		// The read timeout does not bound the wait for a message.
		time.Sleep(60 * time.Millisecond)
		pushes <- tpush("message", "news", "hello")
		// Pushes that are no messages are skipped.
		pushes <- tpush("pong", "") + "*3\r\n" + tstr("unsubscribe") + tstr("old") + ":2\r\n"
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
			t.Fatal("expect the channel returned as the string subscribed with")
		}
	}

	// The server closing the conn ends the Subscription with its error,
	// which is the reason it is closed for the calls after that one.
	close(pushes)
	if _, err := sub.Receive(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("expect io.EOF, got %v", err)
	}
	if _, err := sub.Receive(ctx); !errors.Is(err, ErrClosed) || errors.Is(err, io.EOF) || !strings.HasSuffix(err.Error(), ": EOF") {
		t.Fatalf("expect ErrClosed by EOF, got %v", err)
	}
	if err := sub.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := sub.Receive(ctx); err != ErrClosed {
		t.Fatalf("expect ErrClosed after Close, got %v", err)
	}
}

func TestSubscriptionPatterns(t *testing.T) {
	ctx := context.Background()
	cli, got, pushes := pubsubClient(t, tconfirm("psubscribe", "news.*"), 5*time.Second)
	sub, err := cli.PSubscribe(ctx, "news.*")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if cmd := <-got; cmd != tcmd(tstr("PSUBSCRIBE"), tstr("news.*")) {
		t.Fatalf("unexpected command %q", cmd)
	}
	go func() { pushes <- tpush("pmessage", "news.*", "news.go", "1.26") }()
	msg, err := sub.Receive(ctx)
	if want := (Message{Channel: "news.go", Pattern: "news.*", Payload: "1.26"}); err != nil || msg != want {
		t.Fatalf("got %+v %v, want %+v", msg, err, want)
	}
	// What is no message ends the Subscription, like a broken connection.
	go func() { pushes <- "*3\r\n" + tstr("message") + tstr("ch") + ":1\r\n" }()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if msg, err := sub.Receive(ctx); !errors.Is(err, ErrTypeMismatch) || msg != (Message{}) {
		t.Fatalf("expect ErrTypeMismatch and no message, got %+v %v", msg, err)
	}
	if msg, err := sub.Receive(ctx); !errors.Is(err, ErrClosed) || msg != (Message{}) {
		t.Fatalf("expect ErrClosed and no message, got %+v %v", msg, err)
	}
	if sub.c.Err() == nil {
		t.Fatal("expect the connection closed")
	}
}

func TestSubscriptionTrackingInvalidations(t *testing.T) {
	const channel = "__redis__:invalidate"
	cli, _, pushes := pubsubClient(t, tconfirm("subscribe", channel), time.Second)
	defer close(pushes)
	sub, err := cli.Subscribe(t.Context(), channel)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	go func() {
		pushes <- tcmd(tstr("message"), tstr(channel), tcmd(tstr("key"))) +
			tcmd(tstr("message"), tstr(channel), "$-1\r\n") + tpush("message", channel, "publication")
	}()
	msg, err := sub.Receive(t.Context())
	if err != nil || msg != (Message{Channel: channel, Payload: "publication"}) {
		t.Fatalf("Receive after tracking invalidations: got %+v, %v", msg, err)
	}
}

// The Subscription outlives Subscribe's context and a canceled idle Receive.
func TestSubscriptionContexts(t *testing.T) {
	cli, _, pushes := pubsubClient(t, tconfirm("subscribe", "ch"), 5*time.Second)
	sctx, scancel := context.WithCancel(context.Background())
	sub, err := cli.Subscribe(sctx, "ch")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	scancel()

	receive := func(ctx context.Context) <-chan error {
		errc := make(chan error, 1)
		go func() {
			_, err := sub.Receive(ctx)
			errc <- err
		}()
		return errc
	}

	// Canceled while waiting.
	ctx, cancel := context.WithCancel(context.Background())
	errc := receive(ctx)
	receiving(t, sub)
	cancel()
	if err := <-errc; err != context.Canceled {
		t.Fatalf("expect context.Canceled, got %v", err)
	}
	if _, err := sub.Receive(ctx); err != context.Canceled {
		t.Fatalf("expect context.Canceled again, got %v", err)
	}

	// Past its deadline while waiting, and before.
	dctx, dcancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer dcancel()
	for range 2 {
		if _, err := sub.Receive(dctx); err != context.DeadlineExceeded {
			t.Fatalf("expect context.DeadlineExceeded, got %v", err)
		}
	}

	// The Subscription is as good as new.
	go func() { pushes <- tpush("message", "ch", "one") }()
	if msg, err := sub.Receive(context.Background()); err != nil || msg.Payload != "one" {
		t.Fatalf("got %+v %v", msg, err)
	}
}

func TestSubscriptionFragmentedMessageWithoutDeadlines(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	for _, ctx := range []context.Context{context.Background(), ctx} {
		testSubscriptionFragmentWithoutDeadlines(t, ctx)
	}
}

func testSubscriptionFragmentWithoutDeadlines(t *testing.T, ctx context.Context) {
	t.Helper()
	local, peer := net.Pipe()
	defer peer.Close()
	wire := &hookConn{Conn: local, noDeadlines: true}
	conn, err := NewConn(wire, WithTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	sub := &Subscription{cli: &Client{}, c: conn, nc: wire, names: map[string]string{"ch": "ch"}}
	defer sub.Close()
	frame := tpush("message", "ch", "payload")
	go func() {
		if _, err := io.WriteString(peer, frame[:1]); err == nil {
			_, _ = io.WriteString(peer, frame[1:])
		}
	}()
	if msg, err := sub.Receive(ctx); err != nil || msg != (Message{Channel: "ch", Payload: "payload"}) {
		t.Fatalf("fragmented message: %+v, %v", msg, err)
	}
}

func TestSubscriptionPartialFrame(t *testing.T) {
	for _, start := range []string{"from wire", "already buffered"} {
		for _, end := range []string{"cancel", "deadline", "read timeout", "close"} {
			t.Run(start+"/"+end, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					frame := tpush("message", "ch", "payload")
					partial := frame[:len(frame)-3]
					confirm := tconfirm("subscribe", "ch")
					if start == "already buffered" {
						confirm += partial
					}
					var readTimeout time.Duration
					if end == "read timeout" {
						readTimeout = time.Second
					}
					var wire *hookConn
					cli, _, pushes := pubsubClient(t, confirm, readTimeout, func(nc net.Conn) net.Conn {
						wire = &hookConn{Conn: nc, interrupted: make(chan bool, 2)}
						return wire
					})
					defer close(pushes)
					sub, err := cli.Subscribe(t.Context(), "ch")
					if err != nil {
						t.Fatal(err)
					}
					defer sub.Close()
					var ctx context.Context
					var cancel context.CancelFunc
					if end == "deadline" || end == "read timeout" {
						ctx, cancel = context.WithTimeout(t.Context(), 2*time.Second)
					} else {
						ctx, cancel = context.WithCancel(t.Context())
					}
					defer cancel()
					if start == "from wire" && end == "cancel" {
						wire.afterRead = func() {
							cancel()
							<-wire.interrupted
						}
					}
					result := make(chan error, 1)
					go func() {
						_, err := sub.Receive(ctx)
						result <- err
					}()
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
						deadline, _ := ctx.Deadline()
						if set := wire.deadlines(); len(set) == 0 || !set[len(set)-1].Equal(deadline) {
							t.Fatalf("partial frame: read deadlines %v, want %v", set, deadline)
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
					select {
					case err := <-result:
						if !errors.Is(err, want) {
							t.Fatalf("Receive: got %v, want %v", err, want)
						}
					default:
						t.Fatal("Receive still waiting for the rest of the frame")
					}
					if end != "close" && !errors.Is(sub.c.Err(), want) {
						t.Fatalf("connection closed by %v, want %v", sub.c.Err(), want)
					}
					if _, err := sub.Receive(ctx); !errors.Is(err, ErrClosed) {
						t.Fatalf("Receive after interrupted frame: got %v, want ErrClosed", err)
					}
				})
			})
		}
	}
}

func TestSubscriptionClose(t *testing.T) {
	ctx := context.Background()
	cli, _, _ := pubsubClient(t, tconfirm("subscribe", "ch"), 5*time.Second)
	receive := func(sub *Subscription) <-chan error {
		errc := make(chan error, 1)
		go func() {
			_, err := sub.Receive(ctx)
			errc <- err
		}()
		receiving(t, sub)
		return errc
	}

	// Close from another goroutine.
	sub, err := cli.Subscribe(ctx, "ch")
	if err != nil {
		t.Fatal(err)
	}
	errc := receive(sub)
	if err := sub.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-errc; err != ErrClosed {
		t.Fatalf("expect ErrClosed, got %v", err)
	}
	if err := sub.Close(); err != nil {
		t.Fatalf("expect Close to be idempotent, got %v", err)
	}
	if n := len(cli.subs.m); n != 0 {
		t.Fatalf("expect the Client to forget a closed Subscription, got %d", n)
	}

	// Client.Close closes the Subscriptions still open.
	sub, err = cli.Subscribe(ctx, "ch")
	if err != nil {
		t.Fatal(err)
	}
	errc = receive(sub)
	cli.Close()
	if err := <-errc; err != ErrClosed {
		t.Fatalf("expect ErrClosed from Client.Close, got %v", err)
	}
	if _, err := cli.Subscribe(ctx, "ch"); err != ErrClosed {
		t.Fatalf("expect ErrClosed from a closed Client, got %v", err)
	}

	var zero Subscription
	var nilSub *Subscription
	for _, sub := range []*Subscription{&zero, nilSub} {
		if _, err := sub.Receive(ctx); err != ErrClosed || sub.Close() != nil {
			t.Fatalf("unusable Subscription: got %v", err)
		}
	}
}

func TestSubscribeErrors(t *testing.T) {
	ctx := context.Background()

	cli, _, _ := pubsubClient(t, "-NOPERM this user has no permissions to access one of the channels\r\n", 5*time.Second)
	if _, err := cli.Subscribe(ctx); !errors.Is(err, ErrInvalidArgType) {
		t.Fatalf("no channels: expect ErrInvalidArgType, got %v", err)
	}
	var re RedisError
	if _, err := cli.Subscribe(ctx, "secret"); !errors.As(err, &re) || re.Code() != "NOPERM" {
		t.Fatalf("expect the NOPERM RedisError, got %v", err)
	}
	if n := len(cli.subs.m); n != 0 {
		t.Fatalf("expect no Subscription kept, got %d", n)
	}

	// Redis confirms a name as often as it is given.
	cli, _, pushes := pubsubClient(t, tconfirm("subscribe", "ch", "ch"), 5*time.Second)
	sub, err := cli.Subscribe(ctx, "ch", "ch")
	if err != nil {
		t.Fatal(err)
	}
	go func() { pushes <- tpush("message", "ch", "x") }()
	if msg, err := sub.Receive(ctx); err != nil || msg.Payload != "x" {
		t.Fatalf("got %+v %v", msg, err)
	}

	// A server that does not confirm: the context deadline applies, or the
	// read timeout if that is earlier.
	cli, _, _ = pubsubClient(t, "", 5*time.Second)
	dctx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	if _, err := cli.Subscribe(dctx, "ch"); err != context.DeadlineExceeded {
		t.Fatalf("expect context.DeadlineExceeded, got %v", err)
	}
	cli, _, _ = pubsubClient(t, "", 30*time.Millisecond)
	dctx, cancel = context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	start := time.Now()
	if _, err := cli.Subscribe(dctx, "ch"); !errors.Is(err, os.ErrDeadlineExceeded) || err == context.DeadlineExceeded {
		t.Fatalf("expect the read timeout, got %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("expect the read timeout to bound subscribing, took %v", d)
	}
}

// Idle cancellations interleaved with complete frames do not lose messages.
func TestSubscriptionInterruptsKeepMessages(t *testing.T) {
	const total = 300
	cli, _, pushes := pubsubClient(t, tconfirm("subscribe", "ch"), 5*time.Second)
	sub, err := cli.Subscribe(context.Background(), "ch")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range total {
			msg := tpush("message", "ch", strconv.Itoa(i))
			if i%7 == 0 {
				time.Sleep(time.Millisecond)
			}
			pushes <- msg
		}
	}()
	timeouts := 0
	for next, i := 0, 0; next < total; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(i%5)*200*time.Microsecond)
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

	// Close races a Receive that waits, with its context ending as well.
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := sub.Receive(ctx)
		errc <- err
	}()
	go cancel()
	sub.Close()
	if err := <-errc; err != ErrClosed && err != context.Canceled {
		t.Fatalf("expect ErrClosed or context.Canceled, got %v", err)
	}
	if _, err := sub.Receive(context.Background()); err != ErrClosed {
		t.Fatalf("expect ErrClosed, got %v", err)
	}
}

func TestSubscriptionReceiveAllocs(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	c, err := NewConn(client, WithReadTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	sub := &Subscription{cli: &Client{}, c: c, nc: c.conn, names: map[string]string{"news": "news"}}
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
	for _, ctx := range []context.Context{context.Background(), ctx} {
		allocs := testing.AllocsPerRun(200, func() {
			if msg, err := sub.Receive(ctx); err != nil || msg.Channel != "news" {
				t.Fatal(msg, err)
			}
		})
		if allocs != 1 {
			t.Fatalf("expect 1 alloc per message, for the payload, got %v", allocs)
		}
	}
}

// hookConn runs hooks around the calls a Subscription makes on its net.Conn.
type hookConn struct {
	net.Conn
	afterRead   func()    // once, after the next Read
	beforeLift  func()    // once, before the next read deadline is lifted
	interrupted chan bool // gets a value after a read deadline in the past is set
	noDeadlines bool      // SetReadDeadline fails
	closed      chan bool // gets a value after Close, if not nil

	mu sync.Mutex
	rd []time.Time // the read deadlines set
}

func (c *hookConn) deadlines() []time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Time(nil), c.rd...)
}

func (c *hookConn) Close() error {
	err := c.Conn.Close()
	if c.closed != nil {
		select {
		case c.closed <- true:
		default:
		}
	}
	return err
}

func (c *hookConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if f := c.afterRead; f != nil {
		c.afterRead = nil
		f()
	}
	return n, err
}

func (c *hookConn) SetReadDeadline(t time.Time) error {
	if c.noDeadlines {
		return errors.New("deadlines not supported")
	}
	if f := c.beforeLift; f != nil && t.IsZero() {
		c.beforeLift = nil
		f()
	}
	c.mu.Lock()
	c.rd = append(c.rd, t)
	c.mu.Unlock()
	err := c.Conn.SetReadDeadline(t)
	if !t.IsZero() && t.Before(time.Now()) {
		c.interrupted <- true
	}
	return err
}

// The end of a context interrupts a wait through the read deadline, which
// must neither outlive the wait nor be undone by the start of it.
func TestSubscriptionInterruptRaces(t *testing.T) {
	var hc *hookConn
	wrap := func(nc net.Conn) net.Conn {
		hc = &hookConn{Conn: nc, interrupted: make(chan bool, 1)}
		return hc
	}
	// No read timeout, so that nothing but the Subscription resets a read
	// deadline in the past.
	cli, _, pushes := pubsubClient(t, tconfirm("subscribe", "ch"), 0, wrap)
	sub, err := cli.Subscribe(context.Background(), "ch")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	receive := func(ctx context.Context) <-chan error {
		errc := make(chan error, 1)
		go func() {
			_, err := sub.Receive(ctx)
			errc <- err
		}()
		return errc
	}
	wait := func(errc <-chan error) error {
		t.Helper()
		select {
		case err := <-errc:
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("Receive is stuck")
			return nil
		}
	}

	// A complete frame arrived before the interrupt: no more reads are needed.
	whole := tpush("message", "ch", "one")
	ctx, cancel := context.WithCancel(context.Background())
	hc.afterRead = func() {
		cancel()
		<-hc.interrupted
	}
	errc := receive(ctx)
	pushes <- whole
	if err := wait(errc); err != nil {
		t.Fatalf("expect the complete message to be received, got %v", err)
	}

	// The context ends, and the interrupt comes, right before the wait
	// lifts the read deadline: the wait must still end.
	ctx, cancel = context.WithCancel(context.Background())
	hc.beforeLift = func() {
		cancel()
		<-hc.interrupted
	}
	if err := wait(receive(ctx)); err != context.Canceled {
		t.Fatalf("expect context.Canceled, got %v", err)
	}
	go func() { pushes <- tpush("message", "ch", "two") }()
	if err := wait(receive(context.Background())); err != nil {
		t.Fatalf("expect the Subscription to be good, got %v", err)
	}

	// Close stops watching the context, which could outlive it by far.
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	errc = receive(ctx)
	receiving(t, sub)
	sub.Close()
	if err := wait(errc); err != ErrClosed {
		t.Fatalf("expect ErrClosed, got %v", err)
	}
	sub.mu.Lock()
	watching := sub.stop != nil
	sub.mu.Unlock()
	if watching {
		t.Fatal("expect Close to stop watching the context of Receive")
	}

	// A connection without read deadlines: the end of the context closes it
	// instead, for want of another way to end the wait.
	cli, _, _ = pubsubClient(t, tconfirm("subscribe", "ch"), 0, func(nc net.Conn) net.Conn {
		return &hookConn{Conn: nc, noDeadlines: true}
	})
	sub, err = cli.Subscribe(context.Background(), "ch")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	dctx, dcancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer dcancel()
	if err := wait(receive(dctx)); err != context.DeadlineExceeded {
		t.Fatalf("expect context.DeadlineExceeded, got %v", err)
	}
	if err := wait(receive(context.Background())); err == nil || err == ErrClosed {
		t.Fatalf("expect the error of the closed connection, got %v", err)
	}
}

// A Client closed while it subscribes does not hand out a Subscription.
func TestSubscribeRacesClientClose(t *testing.T) {
	var cli *Client
	cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			buf := make([]byte, 128)
			if _, err := server.Read(buf); err == nil {
				_, _ = server.Write([]byte(tconfirm("subscribe", "ch")))
				_, _ = server.Read(buf) // until the client closes
			}
		}()
		cli.Close()
		return NewConn(client)
	}))
	if err != nil {
		t.Fatal(err)
	}
	sub, err := cli.Subscribe(context.Background(), "ch")
	if err != ErrClosed || sub != nil {
		t.Fatalf("expect ErrClosed, got %v %v", sub, err)
	}
	if n := len(cli.subs.m); n != 0 {
		t.Fatalf("expect no Subscription kept, got %d", n)
	}
}

// The wait for Redis to confirm a subscription ends with the context or the
// Client, also without a read timeout.
func TestSubscribeUnconfirmed(t *testing.T) {
	for _, tc := range []struct {
		confirm string
		names   []string
	}{
		{"", []string{"ch"}},
		{tconfirm("subscribe", "a"), []string{"a", "b"}}, // the last one is late
	} {
		for _, end := range []string{"cancel", "close"} {
			cli, got, _ := pubsubClient(t, tc.confirm, 0)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			errc := make(chan error, 1)
			go func() {
				_, err := cli.Subscribe(ctx, tc.names...)
				errc <- err
			}()
			<-got
			want := context.Canceled
			if end == "close" {
				want = ErrClosed
				cli.Close()
			} else {
				cancel()
			}
			select {
			case err := <-errc:
				if err != want {
					t.Fatalf("%s %v: expect %v, got %v", end, tc.names, want, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s %v: Subscribe still waits for the confirmation", end, tc.names)
			}
		}
	}
}

func TestSubscribeCancellationDuringSetup(t *testing.T) {
	for _, stage := range []string{"dial", "write", "partial confirmation"} {
		for _, end := range []string{"cancel", "close"} {
			t.Run(stage+"/"+end, func(t *testing.T) {
				client, server := net.Pipe()
				defer server.Close()
				defer client.Close()
				started := make(chan struct{})
				release := make(chan struct{})
				defer close(release)
				cli, err := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
					if stage == "dial" {
						close(started)
						select {
						case <-ctx.Done():
							return nil, ctx.Err()
						case <-release:
							return nil, io.EOF
						}
					}
					return NewConn(client, WithTimeout(0))
				}))
				if err != nil {
					t.Fatal(err)
				}
				defer cli.Close()
				if stage != "dial" {
					go func() {
						if stage == "write" {
							_, _ = io.ReadFull(server, make([]byte, 1))
						} else {
							_, _ = io.ReadFull(server, make([]byte, len(tcmd(tstr("SUBSCRIBE"), tstr("ch")))))
							_, _ = io.WriteString(server, "*3\r\n")
						}
						close(started)
					}()
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				result := make(chan error, 1)
				go func() {
					_, err := cli.Subscribe(ctx, "ch")
					result <- err
				}()
				<-started
				want := context.Canceled
				if end == "close" {
					cli.Close()
					want = ErrClosed
				} else {
					cancel()
				}
				select {
				case err := <-result:
					if err != want {
						t.Fatalf("Subscribe: got %v, want %v", err, want)
					}
				case <-time.After(time.Second):
					t.Fatalf("Subscribe still blocked in %s", stage)
				}
			})
		}
	}
}

// What a Receive finds when it is called, and Close while it reads.
func TestSubscriptionReceiveStates(t *testing.T) {
	cli, _, pushes := pubsubClient(t, tconfirm("subscribe", "ch"), 5*time.Second)
	sub, err := cli.Subscribe(context.Background(), "ch")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	// A context that ended leaves the messages that came for the next call.
	pushes <- tpush("message", "ch", "one") + tpush("message", "ch", "two")
	ctx, cancel := context.WithCancel(context.Background())
	if msg, err := sub.Receive(ctx); err != nil || msg.Payload != "one" {
		t.Fatalf("got %+v %v", msg, err)
	}
	cancel()
	if _, err := sub.Receive(ctx); err != context.Canceled {
		t.Fatalf("expect context.Canceled, got %v", err)
	}
	if msg, err := sub.Receive(context.Background()); err != nil || msg.Payload != "two" {
		t.Fatalf("got %+v %v", msg, err)
	}

	// Close while the rest of a message is read is ErrClosed as well.
	errc := make(chan error, 1)
	go func() {
		_, err := sub.Receive(context.Background())
		errc <- err
	}()
	pushes <- tpush("message", "ch", "three")[:10]
	pushes <- "" // the half was read
	sub.Close()
	select {
	case err := <-errc:
		if err != ErrClosed {
			t.Fatalf("expect ErrClosed, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not end Receive")
	}
}
