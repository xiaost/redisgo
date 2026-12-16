package redistest_test

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiaost/redisgo"
	"github.com/xiaost/redisgo/redistest"
)

func ExampleNewServer() {
	srv := redistest.NewServer(func(cmd []string) redistest.Reply {
		switch cmd[0] {
		case "SET":
			return redistest.OK
		case "GET":
			return redistest.Bulk("hello")
		default:
			return redistest.Reply{}
		}
	})
	defer srv.Close()

	client := srv.Client()
	defer client.Close()

	ctx := context.Background()
	_ = client.Exec(ctx, redisgo.Cmd("SET", "k", "hello", "EX", redisgo.Seconds(time.Minute)))
	v, _ := client.String(ctx, redisgo.Cmd("GET", "k"))
	fmt.Println(v)
	fmt.Println(srv.Commands())
	// Output:
	// hello
	// [[SET k hello EX 60] [GET k]]
}

func TestNilHandlerDefaults(t *testing.T) {
	srv := redistest.NewServer(nil)
	defer srv.Close()

	c := srv.Client(redisgo.WithPassword("secret"), redisgo.WithDB(2), redisgo.WithClientName("app"))
	defer c.Close()
	ctx := t.Context()

	if err := c.Exec(ctx, redisgo.Cmd("SET", "k", "v", "EX", redisgo.Seconds(30*time.Second))); err != nil {
		t.Fatal(err)
	}
	if s, err := c.String(ctx, redisgo.Cmd("PING")); err != nil || s != "PONG" {
		t.Fatalf("PING: s=%q err=%v", s, err)
	}
	if s, err := c.String(ctx, redisgo.Cmd("PING", "hi")); err != nil || s != "hi" {
		t.Fatalf("PING hi: s=%q err=%v", s, err)
	}

	want := [][]string{
		{"AUTH", "secret"},
		{"SELECT", "2"},
		{"CLIENT", "SETNAME", "app"},
		{"SET", "k", "v", "EX", "30"},
		{"PING"},
		{"PING", "hi"},
	}
	if got := srv.Commands(); !equalCmds(got, want) {
		t.Fatalf("Commands = %v, want %v", got, want)
	}
	srv.Reset()
	if got := srv.Commands(); len(got) != 0 {
		t.Fatalf("after Reset, Commands = %v", got)
	}
}

func TestHandlerRepliesAndUnhandled(t *testing.T) {
	srv := redistest.NewServer(func(cmd []string) redistest.Reply {
		switch cmd[0] {
		case "GET":
			if cmd[1] == "missing" {
				return redistest.Nil
			}
			return redistest.BulkBytes([]byte{0x00, 0x01, '\r', '\n', 0x02})
		case "INCR":
			return redistest.Int(42)
		case "MGET":
			return redistest.Array(redistest.Bulk("a"), redistest.Nil, redistest.Bulk("c"))
		case "NILARR":
			return redistest.NilArray
		case "EMPTY":
			return redistest.Array()
		case "BAD":
			return redistest.Err("WRONGTYPE wrong kind")
		case "STATUS":
			return redistest.Status("CUSTOM")
		default:
			return redistest.Reply{}
		}
	})
	defer srv.Close()

	c := srv.Client()
	defer c.Close()
	ctx := t.Context()

	if _, err := c.String(ctx, redisgo.Cmd("GET", "missing")); !errors.Is(err, redisgo.ErrNil) {
		t.Fatalf("GET missing: %v", err)
	}
	if b, err := c.Bytes(ctx, redisgo.Cmd("GET", "bin")); err != nil || !slices.Equal(b, []byte{0x00, 0x01, '\r', '\n', 0x02}) {
		t.Fatalf("GET bin: b=%x err=%v", b, err)
	}
	if n, err := c.Int64(ctx, redisgo.Cmd("INCR", "n")); err != nil || n != 42 {
		t.Fatalf("INCR: n=%d err=%v", n, err)
	}
	var vals []redisgo.Optional[string]
	if err := c.Scan(ctx, redisgo.Cmd("MGET", "1", "2", "3"), &vals); err != nil {
		t.Fatalf("MGET: %v", err)
	}
	if len(vals) != 3 || !vals[0].Valid || vals[0].Value != "a" || vals[1].Valid || !vals[2].Valid || vals[2].Value != "c" {
		t.Fatalf("MGET vals: %+v", vals)
	}
	if _, err := c.Strings(ctx, redisgo.Cmd("NILARR")); !errors.Is(err, redisgo.ErrNil) {
		t.Fatalf("NILARR: %v", err)
	}
	if ss, err := c.Strings(ctx, redisgo.Cmd("EMPTY")); err != nil || len(ss) != 0 {
		t.Fatalf("EMPTY: ss=%v err=%v", ss, err)
	}
	var re redisgo.RedisError
	if err := c.Exec(ctx, redisgo.Cmd("BAD")); !errors.As(err, &re) || re.Code() != "WRONGTYPE" {
		t.Fatalf("BAD: %v", err)
	}
	if s, err := c.String(ctx, redisgo.Cmd("STATUS")); err != nil || s != "CUSTOM" {
		t.Fatalf("STATUS: %q %v", s, err)
	}
	// Unstubbed command with non-nil handler returns unhandled error.
	if err := c.Exec(ctx, redisgo.Cmd("UNSTUBBED", "x")); !errors.As(err, &re) || !strings.Contains(re.Error(), "unhandled command") {
		t.Fatalf("UNSTUBBED: %v", err)
	}
}

func TestPipelineTxAndWatch(t *testing.T) {
	var abortExec bool
	var mu sync.Mutex
	var queuedHits int

	srv := redistest.NewServer(func(cmd []string) redistest.Reply {
		mu.Lock()
		defer mu.Unlock()
		switch cmd[0] {
		case "EXEC":
			if abortExec {
				return redistest.NilArray
			}
			return redistest.Reply{}
		case "INCR":
			queuedHits++
			return redistest.Int(int64(queuedHits))
		case "SET":
			return redistest.OK
		default:
			return redistest.Reply{}
		}
	})
	defer srv.Close()

	c := srv.Client()
	defer c.Close()
	ctx := t.Context()

	// Large pipeline must never deadlock on buffered in-memory transport.
	const pipeN = 200
	err := c.Pipeline(ctx, func(p redisgo.Pipeline) error {
		for i := range pipeN {
			p.Send(redisgo.Cmd("SET", "k", i))
		}
		for range pipeN {
			ok, err := p.RecvOK()
			if err != nil || !ok {
				return fmt.Errorf("recv: ok=%v err=%v", ok, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Pipeline: %v", err)
	}

	// Normal Tx: queued commands run handler only on EXEC.
	var a, b int64
	err = c.Tx(ctx, func(tx redisgo.Tx) error {
		tx.Send(redisgo.Cmd("INCR", "a"))
		tx.Send(redisgo.Cmd("INCR", "b"))
		return tx.ExecScan(&a, &b)
	})
	if err != nil || a != 1 || b != 2 {
		t.Fatalf("Tx: a=%d b=%d err=%v", a, b, err)
	}

	// Watch + EXEC override returning Nil -> ErrTxAborted.
	mu.Lock()
	abortExec = true
	mu.Unlock()
	err = c.Watch(ctx, []string{"balance"}, func(conn *redisgo.Conn) error {
		return conn.Tx(ctx, func(tx redisgo.Tx) error {
			tx.Send(redisgo.Cmd("INCR", "balance"))
			return tx.Exec()
		})
	})
	if !errors.Is(err, redisgo.ErrTxAborted) {
		t.Fatalf("Watch abort: got %v, want ErrTxAborted", err)
	}
}

func TestPubSubAndMonitor(t *testing.T) {
	srv := redistest.NewServer(nil)
	defer srv.Close()

	c := srv.Client()
	defer c.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	sub, err := c.Subscribe(ctx, "news")
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub.Close()
	if err := sub.PSubscribe(ctx, "log.*"); err != nil {
		t.Fatalf("PSubscribe: %v", err)
	}

	srv.Message("news", "breaking")
	srv.PMessage("log.*", "log.err", "boom")

	msg, err := sub.Receive(ctx)
	if err != nil || msg.Channel != "news" || msg.Payload != "breaking" || msg.Pattern != "" {
		t.Fatalf("Message: %+v err=%v", msg, err)
	}
	pmsg, err := sub.Receive(ctx)
	if err != nil || pmsg.Pattern != "log.*" || pmsg.Channel != "log.err" || pmsg.Payload != "boom" {
		t.Fatalf("PMessage: %+v err=%v", pmsg, err)
	}

	if err := sub.Unsubscribe(ctx, "news"); err != nil {
		t.Fatalf("Unsubscribe: %v", err)
	}

	// Monitor stream.
	monCtx, monCancel := context.WithCancel(ctx)
	defer monCancel()
	ready := make(chan struct{})
	go func() {
		for {
			for _, cmd := range srv.Commands() {
				if len(cmd) > 0 && cmd[0] == "MONITOR" {
					close(ready)
					srv.MonitorLine(`1700000000.0 [0 127.0.0.1:1] "GET" "k"`)
					return
				}
			}
			time.Sleep(time.Millisecond)
		}
	}()

	var gotLine string
	for line, err := range c.Monitor(monCtx) {
		if err != nil {
			t.Fatalf("Monitor: %v", err)
		}
		gotLine = line
		break
	}
	<-ready
	if !strings.Contains(gotLine, `"GET" "k"`) {
		t.Fatalf("Monitor line: %q", gotLine)
	}
}

func TestBlockingCancelReadTimeoutAndCloseConn(t *testing.T) {
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	srv := redistest.NewServer(func(cmd []string) redistest.Reply {
		switch cmd[0] {
		case "BLPOP":
			entered <- struct{}{}
			<-release
			return redistest.Nil
		case "DROP":
			return redistest.CloseConn
		default:
			return redistest.OK
		}
	})
	defer func() {
		close(release)
		srv.Close()
	}()

	c := srv.Client(redisgo.WithReadTimeout(30 * time.Millisecond))
	defer c.Close()

	// 1. Non-blocking BLPOP hits WithReadTimeout with conditional hint.
	_, err := c.Strings(t.Context(), redisgo.Cmd("BLPOP", "q", 0))
	if !errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, redisgo.ErrInvalidArgument) || !strings.Contains(err.Error(), "Command.Blocking") {
		t.Fatalf("non-blocking timeout: %v", err)
	}

	// 2. Blocking BLPOP skips 30ms ReadTimeout and wakes immediately on cancel().
	bctx, bcancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := c.Strings(bctx, redisgo.Cmd("BLPOP", "q", 0).Blocking())
		done <- err
	}()
	<-entered
	<-entered
	time.Sleep(60 * time.Millisecond) // past 30ms ReadTimeout
	bcancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("blocking cancel: %v", err)
	}

	// 3. CloseConn disconnects without replying.
	if err := c.Exec(t.Context(), redisgo.Cmd("DROP")); err == nil {
		t.Fatal("CloseConn: expected error")
	}

	// 4. Dialer works directly with redisgo.Open and redisgo.Dial.
	conn, err := redisgo.Dial(t.Context(), "127.0.0.1:6379", redisgo.WithNetDialer(srv.Dialer()))
	if err != nil {
		t.Fatalf("Dial with Server.Dialer: %v", err)
	}
	defer conn.Close()
	if err := conn.Exec(t.Context(), redisgo.Cmd("SET", "x", "1")); err != nil {
		t.Fatalf("Dial conn Exec: %v", err)
	}
}

func TestServerConcurrency(t *testing.T) {
	srv := redistest.NewServer(func(cmd []string) redistest.Reply {
		if cmd[0] == "GET" {
			return redistest.Bulk(cmd[1])
		}
		return redistest.Reply{}
	})
	defer srv.Close()

	c := srv.Client(redisgo.WithMaxIdle(16))
	defer c.Close()
	ctx := t.Context()

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 25 {
				key := fmt.Sprintf("k:%d:%d", id, i)
				v, err := c.String(ctx, redisgo.Cmd("GET", key))
				if err != nil || v != key {
					t.Errorf("GET %s: got %q, %v", key, v, err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	if got := len(srv.Commands()); got != 8*25 {
		t.Fatalf("Commands len = %d, want %d", got, 8*25)
	}
}

func TestClientOptionPanics(t *testing.T) {
	srv := redistest.NewServer(nil)
	defer srv.Close()

	for name, opts := range map[string][]redisgo.Option{
		"WithTLSConfig":  {redisgo.WithTLSConfig(&tls.Config{})},
		"invalid option": {redisgo.WithReadBuffer(0)},
		"WithDialer":     {redisgo.WithDialer(func(context.Context) (*redisgo.Conn, error) { return nil, nil })},
		"nil option":     {nil},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("expected panic for %s", name)
				}
			}()
			_ = srv.Client(opts...)
		})
	}

	for name, bad := range map[string]redistest.Reply{
		"zero":      {},
		"CloseConn": redistest.CloseConn,
	} {
		t.Run("Array/"+name, func(t *testing.T) {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("Array(%s) did not panic eagerly", name)
				}
			}()
			_ = redistest.Array(redistest.OK, bad)
		})
	}
}

func equalCmds(a, b [][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !slices.Equal(a[i], b[i]) {
			return false
		}
	}
	return true
}
