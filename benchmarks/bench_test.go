package benchmarks

import (
	"context"
	"errors"
	"flag"
	"net"
	"os"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	redigo "github.com/gomodule/redigo/redis"
	goredis "github.com/redis/go-redis/v9"
	"github.com/redis/rueidis"
	"github.com/xiaost/redisgo"
)

const defaultBallastMB = 100

// gcBallast holds a pointer-free allocation during benchmark runs so every
// client faces the same Go GC target (~200 MiB under default GOGC=100),
// matching a realistic service heap and preventing clients with large
// pre-allocated buffers from gaining an incidental GC-frequency advantage over
// lightweight clients. Set BENCH_BALLAST_MB=0 to disable.
var gcBallast []byte

func TestMain(m *testing.M) {
	flag.Parse()
	if f := flag.Lookup("test.bench"); f != nil && f.Value.String() != "" {
		mb := defaultBallastMB
		if v := os.Getenv("BENCH_BALLAST_MB"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				mb = n
			}
		}
		if mb > 0 {
			gcBallast = make([]byte, mb<<20)
			runtime.GC()
		}
	}
	code := m.Run()
	runtime.KeepAlive(gcBallast)
	os.Exit(code)
}

type hmgetUser struct {
	Name   string  `redis:"name"`
	Age    int64   `redis:"age"`
	Score  float64 `redis:"score"`
	Active bool    `redis:"active"`
}

func warmParallel(fn func()) {
	n := runtime.GOMAXPROCS(0)
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(n)
	for range n {
		go func() {
			defer wg.Done()
			<-start
			for range 4 {
				fn()
			}
		}()
	}
	close(start)
	wg.Wait()
}

func TestMockConnZeroAlloc(t *testing.T) {
	readAll := func(c *mockConn, buf []byte, want int) {
		t.Helper()
		got := 0
		for got < want {
			n, err := c.Read(buf[got:])
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			got += n
		}
		if got != want {
			t.Fatalf("read %d bytes, want %d", got, want)
		}
	}

	cases := []struct {
		name  string
		resp3 bool
		req   []byte
		want  int
	}{
		{"SET", false, []byte("*5\r\n$3\r\nSET\r\n$9\r\nbench:set\r\n$5\r\nvalue\r\n$2\r\nEX\r\n$2\r\n60\r\n"), len(replyOK)},
		{"GET100", false, []byte("*2\r\n$3\r\nGET\r\n$12\r\nbench:str100\r\n"), len(replyBulk100)},
		{"GET16K", false, []byte("*2\r\n$3\r\nGET\r\n$14\r\nbench:large16k\r\n"), len(replyBulk16K)},
		{"INCR", false, []byte("*2\r\n$4\r\nINCR\r\n$13\r\nbench:counter\r\n"), len(replyInt42)},
		{"MGET_RESP2", false, []byte("*2\r\n$4\r\nMGET\r\n$8\r\nbench:m1\r\n"), len(replyMGet5RESP2)},
		{"MGET_RESP3", true, []byte("*2\r\n$4\r\nMGET\r\n$8\r\nbench:m1\r\n"), len(replyMGet5RESP3)},
		{"HGETALL_RESP2", false, []byte("*2\r\n$7\r\nHGETALL\r\n$12\r\nbench:hash10\r\n"), len(replyHGetAll10RESP2)},
		{"HGETALL_RESP3", true, []byte("*2\r\n$7\r\nHGETALL\r\n$12\r\nbench:hash10\r\n"), len(replyHGetAll10RESP3)},
		{"HMGET", false, []byte("*2\r\n$5\r\nHMGET\r\n$10\r\nbench:user\r\n"), len(replyHMGet4)},
		{
			"TX",
			false,
			[]byte("*1\r\n$5\r\nMULTI\r\n*2\r\n$4\r\nINCR\r\n$10\r\nbench:tx:a\r\n*2\r\n$4\r\nINCR\r\n$10\r\nbench:tx:b\r\n*1\r\n$4\r\nEXEC\r\n"),
			len(replyOK) + 2*len(replyQueued) + len(replyExec2),
		},
	}

	hello3 := []byte("*2\r\n$5\r\nHELLO\r\n$1\r\n3\r\n")
	buf := make([]byte, 32<<10)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newMockConn(&connCounters{})
			defer c.Close()
			if tc.resp3 {
				if _, err := c.Write(hello3); err != nil {
					t.Fatal(err)
				}
				readAll(c, buf, len(replyHello3))
			}

			allocs := testing.AllocsPerRun(100, func() {
				if _, err := c.Write(tc.req); err != nil {
					t.Fatal(err)
				}
				readAll(c, buf, tc.want)
			})
			if allocs != 0 {
				t.Fatalf("mockConn %s allocated %.2f allocs/op, want 0", tc.name, allocs)
			}
		})
	}

	c := newMockConn(&connCounters{})
	defer c.Close()
	future := time.Now().Add(time.Hour)
	allocs := testing.AllocsPerRun(100, func() {
		_ = c.LocalAddr()
		_ = c.RemoteAddr()
		_ = c.SetReadDeadline(time.Time{})
		_ = c.SetReadDeadline(future)
		_ = c.SetWriteDeadline(future)
	})
	if allocs != 0 {
		t.Fatalf("mockConn metadata/deadlines allocated %.2f allocs/op, want 0", allocs)
	}

	// Past deadline fails reads until cleared by a zero/future deadline.
	if err := c.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Read(buf[:16]); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("Read with past deadline: got %v, want %v", err, os.ErrDeadlineExceeded)
	}
	if err := c.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte("*1\r\n$4\r\nPING\r\n")); err != nil {
		t.Fatal(err)
	}
	readAll(c, buf, len(replyPong))
}

func TestAllClientsCompatibility(t *testing.T) {
	ctx := context.Background()

	// redisgo
	rg, rgIO := openRedisgo(t)
	if err := rg.Exec(ctx, redisgo.Cmd("SET", keySet, "value", "EX", redisgo.Seconds(time.Minute))); err != nil {
		t.Fatal(err)
	}
	if s, err := rg.String(ctx, redisgo.Cmd("GET", keySmall)); err != nil || len(s) != len(valSmall) {
		t.Fatalf("redisgo GET small: len=%d err=%v", len(s), err)
	}
	if b, err := rg.Bytes(ctx, redisgo.Cmd("GET", keyLarge)); err != nil || len(b) != len(valLarge) {
		t.Fatalf("redisgo GET large: len=%d err=%v", len(b), err)
	}
	if n, err := rg.Int64(ctx, redisgo.Cmd("INCR", keyCounter)); err != nil || n <= 0 {
		t.Fatalf("redisgo INCR: n=%d err=%v", n, err)
	}
	var mvals []redisgo.Optional[string]
	if err := rg.Scan(ctx, redisgo.Cmd("MGET", keysMGet5), &mvals); err != nil || len(mvals) != 5 || mvals[2].Valid {
		t.Fatalf("redisgo MGET: %+v err=%v", mvals, err)
	}
	if hm, err := rg.StringMap(ctx, redisgo.Cmd("HGETALL", keyHash)); err != nil || len(hm) != 10 {
		t.Fatalf("redisgo HGETALL: len=%d err=%v", len(hm), err)
	}
	var name string
	var age int64
	var score float64
	var active bool
	if err := rg.Scan(ctx, redisgo.Cmd("HMGET", keyHMGet, "name", "age", "score", "active"), &name, &age, &score, &active); err != nil || name != "alice" || age != 30 || score != 98.5 || !active {
		t.Fatalf("redisgo HMGET: %q %d %v %v err=%v", name, age, score, active, err)
	}
	if err := rg.Pipeline(ctx, func(p redisgo.Pipeline) error {
		for range 10 {
			p.Send(redisgo.Cmd("SET", keySet, "value"))
		}
		return nil
	}); err != nil {
		t.Fatalf("redisgo Pipeline: %v", err)
	}
	var a, b int64
	if err := rg.Tx(ctx, func(tx redisgo.Tx) error {
		tx.Send(redisgo.Cmd("INCR", keyTxA))
		tx.Send(redisgo.Cmd("INCR", keyTxB))
		return tx.ExecScan(&a, &b)
	}); err != nil || a <= 0 || b <= 0 {
		t.Fatalf("redisgo Tx: a=%d b=%d err=%v", a, b, err)
	}

	// redigo
	rp, rpIO := openRedigo(t)
	rc := rp.Get()
	if _, err := rc.Do("SET", keySet, "value", "EX", 60); err != nil {
		t.Fatalf("redigo SET: %v", err)
	}
	if s, err := redigo.String(rc.Do("GET", keySmall)); err != nil || len(s) != len(valSmall) {
		t.Fatalf("redigo GET small: len=%d err=%v", len(s), err)
	}
	if raw, err := redigo.Bytes(rc.Do("GET", keyLarge)); err != nil || len(raw) != len(valLarge) {
		t.Fatalf("redigo GET large: len=%d err=%v", len(raw), err)
	}
	if n, err := redigo.Int64(rc.Do("INCR", keyCounter)); err != nil || n <= 0 {
		t.Fatalf("redigo INCR: n=%d err=%v", n, err)
	}
	if vals, err := redigo.Values(rc.Do("MGET", redigo.Args{}.AddFlat(keysMGet5)...)); err != nil || len(vals) != 5 || vals[2] != nil {
		t.Fatalf("redigo MGET: %+v err=%v", vals, err)
	}
	if hm, err := redigo.StringMap(rc.Do("HGETALL", keyHash)); err != nil || len(hm) != 10 {
		t.Fatalf("redigo HGETALL: len=%d err=%v", len(hm), err)
	}
	vals, err := redigo.Values(rc.Do("HMGET", keyHMGet, "name", "age", "score", "active"))
	if err != nil {
		t.Fatalf("redigo HMGET: %v", err)
	}
	name, age, score, active = "", 0, 0, false
	if _, err := redigo.Scan(vals, &name, &age, &score, &active); err != nil || name != "alice" || age != 30 || score != 98.5 || !active {
		t.Fatalf("redigo HMGET Scan: %q %d %v %v err=%v", name, age, score, active, err)
	}
	for range 10 {
		if err := rc.Send("SET", keySet, "value"); err != nil {
			t.Fatalf("redigo Pipeline Send: %v", err)
		}
	}
	if err := rc.Flush(); err != nil {
		t.Fatalf("redigo Pipeline Flush: %v", err)
	}
	for range 10 {
		if _, err := rc.Receive(); err != nil {
			t.Fatalf("redigo Pipeline Receive: %v", err)
		}
	}
	_ = rc.Send("MULTI")
	_ = rc.Send("INCR", keyTxA)
	_ = rc.Send("INCR", keyTxB)
	if ints, err := redigo.Int64s(rc.Do("EXEC")); err != nil || len(ints) != 2 || ints[0] <= 0 || ints[1] <= 0 {
		t.Fatalf("redigo Tx: %v err=%v", ints, err)
	}
	rc.Close()

	// go-redis
	gr, grIO := openGoRedis(t)
	if err := gr.Set(ctx, keySet, "value", 60*time.Second).Err(); err != nil {
		t.Fatalf("go-redis SET: %v", err)
	}
	if s, err := gr.Get(ctx, keySmall).Result(); err != nil || len(s) != len(valSmall) {
		t.Fatalf("go-redis GET small: len=%d err=%v", len(s), err)
	}
	if raw, err := gr.Get(ctx, keyLarge).Bytes(); err != nil || len(raw) != len(valLarge) {
		t.Fatalf("go-redis GET large: len=%d err=%v", len(raw), err)
	}
	if n, err := gr.Incr(ctx, keyCounter).Result(); err != nil || n <= 0 {
		t.Fatalf("go-redis INCR: n=%d err=%v", n, err)
	}
	if vals, err := gr.MGet(ctx, keysMGet5...).Result(); err != nil || len(vals) != 5 || vals[2] != nil {
		t.Fatalf("go-redis MGET: %+v err=%v", vals, err)
	}
	if hm, err := gr.HGetAll(ctx, keyHash).Result(); err != nil || len(hm) != 10 {
		t.Fatalf("go-redis HGETALL: len=%d err=%v", len(hm), err)
	}
	var u hmgetUser
	if err := gr.HMGet(ctx, keyHMGet, "name", "age", "score", "active").Scan(&u); err != nil || u.Name != "alice" || u.Age != 30 || u.Score != 98.5 || !u.Active {
		t.Fatalf("go-redis HMGET Scan: %+v err=%v", u, err)
	}
	if _, err := gr.Pipelined(ctx, func(pipe goredis.Pipeliner) error {
		for range 10 {
			pipe.Set(ctx, keySet, "value", 0)
		}
		return nil
	}); err != nil {
		t.Fatalf("go-redis Pipeline: %v", err)
	}
	var c1, c2 *goredis.IntCmd
	if _, err := gr.TxPipelined(ctx, func(pipe goredis.Pipeliner) error {
		c1 = pipe.Incr(ctx, keyTxA)
		c2 = pipe.Incr(ctx, keyTxB)
		return nil
	}); err != nil || c1.Val() <= 0 || c2.Val() <= 0 {
		t.Fatalf("go-redis Tx: err=%v", err)
	}

	// rueidis
	ru, ruIO := openRueidis(t)
	if err := ru.Do(ctx, ru.B().Set().Key(keySet).Value("value").ExSeconds(60).Build()).Error(); err != nil {
		t.Fatalf("rueidis SET: %v", err)
	}
	if s, err := ru.Do(ctx, ru.B().Get().Key(keySmall).Build()).ToString(); err != nil || len(s) != len(valSmall) {
		t.Fatalf("rueidis GET small: len=%d err=%v", len(s), err)
	}
	if raw, err := ru.Do(ctx, ru.B().Get().Key(keyLarge).Build()).AsBytes(); err != nil || len(raw) != len(valLarge) {
		t.Fatalf("rueidis GET large: len=%d err=%v", len(raw), err)
	}
	if n, err := ru.Do(ctx, ru.B().Incr().Key(keyCounter).Build()).AsInt64(); err != nil || n <= 0 {
		t.Fatalf("rueidis INCR: n=%d err=%v", n, err)
	}
	if arr, err := ru.Do(ctx, ru.B().Mget().Key(keysMGet5...).Build()).ToArray(); err != nil || len(arr) != 5 || !arr[2].IsNil() {
		t.Fatalf("rueidis MGET: len=%d err=%v", len(arr), err)
	}
	if hm, err := ru.Do(ctx, ru.B().Hgetall().Key(keyHash).Build()).AsStrMap(); err != nil || len(hm) != 10 {
		t.Fatalf("rueidis HGETALL: len=%d err=%v", len(hm), err)
	}
	arr, err := ru.Do(ctx, ru.B().Hmget().Key(keyHMGet).Field("name", "age", "score", "active").Build()).ToArray()
	if err != nil || len(arr) != 4 {
		t.Fatalf("rueidis HMGET: len=%d err=%v", len(arr), err)
	}
	ruName, err := arr[0].ToString()
	if err != nil {
		t.Fatal(err)
	}
	ruAge, err := arr[1].AsInt64()
	if err != nil {
		t.Fatal(err)
	}
	ruScore, err := arr[2].AsFloat64()
	if err != nil {
		t.Fatal(err)
	}
	ruActiveStr, err := arr[3].ToString()
	if err != nil {
		t.Fatal(err)
	}
	ruActive, err := strconv.ParseBool(ruActiveStr)
	if err != nil || ruName != "alice" || ruAge != 30 || ruScore != 98.5 || !ruActive {
		t.Fatalf("rueidis HMGET parse: %q %d %v %v err=%v", ruName, ruAge, ruScore, ruActive, err)
	}
	cmds := make(rueidis.Commands, 0, 10)
	for range 10 {
		cmds = append(cmds, ru.B().Set().Key(keySet).Value("value").Build())
	}
	for _, resp := range ru.DoMulti(ctx, cmds...) {
		if err := resp.Error(); err != nil {
			t.Fatalf("rueidis Pipeline: %v", err)
		}
	}
	resps := ru.DoMulti(ctx,
		ru.B().Multi().Build(),
		ru.B().Incr().Key(keyTxA).Build(),
		ru.B().Incr().Key(keyTxB).Build(),
		ru.B().Exec().Build(),
	)
	if ints, err := resps[3].AsIntSlice(); err != nil || len(ints) != 2 || ints[0] <= 0 || ints[1] <= 0 {
		t.Fatalf("rueidis Tx: %v err=%v", ints, err)
	}
	for name, tr := range map[string]*ioTracker{"redisgo": rgIO, "redigo": rpIO, "go-redis": grIO, "rueidis": ruIO} {
		r, w := tr.totals()
		if r == 0 || w == 0 {
			t.Fatalf("%s ioTracker recorded reads=%d writes=%d, want >0", name, r, w)
		}
	}
}

func TestMockTCPServerCompatibility(t *testing.T) {
	srv, err := startMockTCPServer()
	if err != nil {
		t.Skip("loopback TCP listen unavailable:", err)
	}
	nc, err := net.Dial("tcp", srv.addr())
	if err != nil {
		srv.close()
		t.Skip("loopback TCP connect unavailable:", err)
	}
	nc.Close()
	srv.close()
	t.Setenv("MOCK_TCP", "1")
	TestAllClientsCompatibility(t)
}

// 1. Pooled SET key value EX 60
func BenchmarkSet(b *testing.B) {
	ctx := context.Background()

	b.Run("redisgo", func(b *testing.B) {
		cli, tr := openRedisgo(b)
		if err := cli.Exec(ctx, redisgo.Cmd("SET", keySet, "value", "EX", redisgo.Seconds(time.Minute))); err != nil {
			b.Fatal(err)
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			if err := cli.Exec(ctx, redisgo.Cmd("SET", keySet, "value", "EX", redisgo.Seconds(time.Minute))); err != nil {
				b.Fatal(err)
			}
		}
		tr.report(b)
	})

	b.Run("redigo", func(b *testing.B) {
		pool, tr := openRedigo(b)
		{
			c := pool.Get()
			_, err := c.Do("SET", keySet, "value", "EX", 60)
			c.Close()
			if err != nil {
				b.Fatal(err)
			}
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			c := pool.Get()
			_, err := c.Do("SET", keySet, "value", "EX", 60)
			c.Close()
			if err != nil {
				b.Fatal(err)
			}
		}
		tr.report(b)
	})

	b.Run("go-redis", func(b *testing.B) {
		cli, tr := openGoRedis(b)
		if err := cli.Set(ctx, keySet, "value", 60*time.Second).Err(); err != nil {
			b.Fatal(err)
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			if err := cli.Set(ctx, keySet, "value", 60*time.Second).Err(); err != nil {
				b.Fatal(err)
			}
		}
		tr.report(b)
	})

	b.Run("rueidis", func(b *testing.B) {
		cli, tr := openRueidis(b)
		if err := cli.Do(ctx, cli.B().Set().Key(keySet).Value("value").ExSeconds(60).Build()).Error(); err != nil {
			b.Fatal(err)
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			if err := cli.Do(ctx, cli.B().Set().Key(keySet).Value("value").ExSeconds(60).Build()).Error(); err != nil {
				b.Fatal(err)
			}
		}
		tr.report(b)
	})
}

// 2. Pooled GET (100B string)
func BenchmarkGetString(b *testing.B) {
	ctx := context.Background()

	b.Run("redisgo", func(b *testing.B) {
		cli, tr := openRedisgo(b)
		if s, err := cli.String(ctx, redisgo.Cmd("GET", keySmall)); err != nil || len(s) != len(valSmall) {
			b.Fatal(len(s), err)
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			s, err := cli.String(ctx, redisgo.Cmd("GET", keySmall))
			if err != nil || len(s) != len(valSmall) {
				b.Fatal(len(s), err)
			}
		}
		tr.report(b)
	})

	b.Run("redisgo-append", func(b *testing.B) {
		cli, tr := openRedisgo(b)
		buf := make([]byte, 0, len(valSmall))
		var err error
		buf, err = cli.AppendBytes(ctx, buf[:0], redisgo.Cmd("GET", keySmall))
		if err != nil || len(buf) != len(valSmall) {
			b.Fatal(len(buf), err)
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			buf, err = cli.AppendBytes(ctx, buf[:0], redisgo.Cmd("GET", keySmall))
			if err != nil || len(buf) != len(valSmall) {
				b.Fatal(len(buf), err)
			}
		}
		tr.report(b)
	})

	b.Run("redisgo-zerocopy", func(b *testing.B) {
		cli, tr := openRedisgo(b)
		if err := cli.WithReply(ctx, redisgo.Cmd("GET", keySmall), func(r *redisgo.Reply) error {
			raw, err := r.RawBytes()
			if err != nil || len(raw) != len(valSmall) {
				b.Fatal(len(raw), err)
			}
			return nil
		}); err != nil {
			b.Fatal(err)
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			var n int
			err := cli.WithReply(ctx, redisgo.Cmd("GET", keySmall), func(r *redisgo.Reply) error {
				raw, err := r.RawBytes()
				if err != nil {
					return err
				}
				n = len(raw)
				return nil
			})
			if err != nil || n != len(valSmall) {
				b.Fatal(n, err)
			}
		}
		tr.report(b)
	})

	b.Run("redigo", func(b *testing.B) {
		pool, tr := openRedigo(b)
		{
			c := pool.Get()
			s, err := redigo.String(c.Do("GET", keySmall))
			c.Close()
			if err != nil || len(s) != len(valSmall) {
				b.Fatal(len(s), err)
			}
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			c := pool.Get()
			s, err := redigo.String(c.Do("GET", keySmall))
			c.Close()
			if err != nil || len(s) != len(valSmall) {
				b.Fatal(len(s), err)
			}
		}
		tr.report(b)
	})

	b.Run("go-redis", func(b *testing.B) {
		cli, tr := openGoRedis(b)
		if s, err := cli.Get(ctx, keySmall).Result(); err != nil || len(s) != len(valSmall) {
			b.Fatal(len(s), err)
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			s, err := cli.Get(ctx, keySmall).Result()
			if err != nil || len(s) != len(valSmall) {
				b.Fatal(len(s), err)
			}
		}
		tr.report(b)
	})

	b.Run("rueidis", func(b *testing.B) {
		cli, tr := openRueidis(b)
		if s, err := cli.Do(ctx, cli.B().Get().Key(keySmall).Build()).ToString(); err != nil || len(s) != len(valSmall) {
			b.Fatal(len(s), err)
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			s, err := cli.Do(ctx, cli.B().Get().Key(keySmall).Build()).ToString()
			if err != nil || len(s) != len(valSmall) {
				b.Fatal(len(s), err)
			}
		}
		tr.report(b)
	})
}

// 3. Pooled GET (16KB payload)
func BenchmarkGetLarge16KB(b *testing.B) {
	ctx := context.Background()

	b.Run("redisgo-bytes", func(b *testing.B) {
		cli, tr := openRedisgo(b)
		if raw, err := cli.Bytes(ctx, redisgo.Cmd("GET", keyLarge)); err != nil || len(raw) != len(valLarge) {
			b.Fatal(len(raw), err)
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			raw, err := cli.Bytes(ctx, redisgo.Cmd("GET", keyLarge))
			if err != nil || len(raw) != len(valLarge) {
				b.Fatal(len(raw), err)
			}
		}
		tr.report(b)
	})

	b.Run("redisgo-append", func(b *testing.B) {
		cli, tr := openRedisgo(b)
		buf := make([]byte, 0, len(valLarge))
		var err error
		buf, err = cli.AppendBytes(ctx, buf[:0], redisgo.Cmd("GET", keyLarge))
		if err != nil || len(buf) != len(valLarge) {
			b.Fatal(len(buf), err)
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			buf, err = cli.AppendBytes(ctx, buf[:0], redisgo.Cmd("GET", keyLarge))
			if err != nil || len(buf) != len(valLarge) {
				b.Fatal(len(buf), err)
			}
		}
		tr.report(b)
	})

	b.Run("redisgo-zerocopy", func(b *testing.B) {
		cli, tr := openRedisgo(b)
		if err := cli.WithReply(ctx, redisgo.Cmd("GET", keyLarge), func(r *redisgo.Reply) error {
			raw, err := r.RawBytes()
			if err != nil || len(raw) != len(valLarge) {
				b.Fatal(len(raw), err)
			}
			return nil
		}); err != nil {
			b.Fatal(err)
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			var n int
			err := cli.WithReply(ctx, redisgo.Cmd("GET", keyLarge), func(r *redisgo.Reply) error {
				raw, err := r.RawBytes()
				if err != nil {
					return err
				}
				n = len(raw)
				return nil
			})
			if err != nil || n != len(valLarge) {
				b.Fatal(n, err)
			}
		}
		tr.report(b)
	})

	b.Run("redigo", func(b *testing.B) {
		pool, tr := openRedigo(b)
		{
			c := pool.Get()
			raw, err := redigo.Bytes(c.Do("GET", keyLarge))
			c.Close()
			if err != nil || len(raw) != len(valLarge) {
				b.Fatal(len(raw), err)
			}
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			c := pool.Get()
			raw, err := redigo.Bytes(c.Do("GET", keyLarge))
			c.Close()
			if err != nil || len(raw) != len(valLarge) {
				b.Fatal(len(raw), err)
			}
		}
		tr.report(b)
	})

	b.Run("go-redis", func(b *testing.B) {
		cli, tr := openGoRedis(b)
		if raw, err := cli.Get(ctx, keyLarge).Bytes(); err != nil || len(raw) != len(valLarge) {
			b.Fatal(len(raw), err)
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			raw, err := cli.Get(ctx, keyLarge).Bytes()
			if err != nil || len(raw) != len(valLarge) {
				b.Fatal(len(raw), err)
			}
		}
		tr.report(b)
	})

	b.Run("rueidis", func(b *testing.B) {
		cli, tr := openRueidis(b)
		if raw, err := cli.Do(ctx, cli.B().Get().Key(keyLarge).Build()).AsBytes(); err != nil || len(raw) != len(valLarge) {
			b.Fatal(len(raw), err)
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			raw, err := cli.Do(ctx, cli.B().Get().Key(keyLarge).Build()).AsBytes()
			if err != nil || len(raw) != len(valLarge) {
				b.Fatal(len(raw), err)
			}
		}
		tr.report(b)
	})
}

// 4. Pooled INCR (integer counter)
func BenchmarkIncr(b *testing.B) {
	ctx := context.Background()

	b.Run("redisgo", func(b *testing.B) {
		cli, tr := openRedisgo(b)
		if n, err := cli.Int64(ctx, redisgo.Cmd("INCR", keyCounter)); err != nil || n <= 0 {
			b.Fatal(n, err)
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			n, err := cli.Int64(ctx, redisgo.Cmd("INCR", keyCounter))
			if err != nil || n <= 0 {
				b.Fatal(n, err)
			}
		}
		tr.report(b)
	})

	b.Run("redigo", func(b *testing.B) {
		pool, tr := openRedigo(b)
		{
			c := pool.Get()
			n, err := redigo.Int64(c.Do("INCR", keyCounter))
			c.Close()
			if err != nil || n <= 0 {
				b.Fatal(n, err)
			}
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			c := pool.Get()
			n, err := redigo.Int64(c.Do("INCR", keyCounter))
			c.Close()
			if err != nil || n <= 0 {
				b.Fatal(n, err)
			}
		}
		tr.report(b)
	})

	b.Run("go-redis", func(b *testing.B) {
		cli, tr := openGoRedis(b)
		if n, err := cli.Incr(ctx, keyCounter).Result(); err != nil || n <= 0 {
			b.Fatal(n, err)
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			n, err := cli.Incr(ctx, keyCounter).Result()
			if err != nil || n <= 0 {
				b.Fatal(n, err)
			}
		}
		tr.report(b)
	})

	b.Run("rueidis", func(b *testing.B) {
		cli, tr := openRueidis(b)
		if n, err := cli.Do(ctx, cli.B().Incr().Key(keyCounter).Build()).AsInt64(); err != nil || n <= 0 {
			b.Fatal(n, err)
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			n, err := cli.Do(ctx, cli.B().Incr().Key(keyCounter).Build()).AsInt64()
			if err != nil || n <= 0 {
				b.Fatal(n, err)
			}
		}
		tr.report(b)
	})
}

// 5. Pooled MGET (5 keys, including 1 nil miss)
func BenchmarkMGet5(b *testing.B) {
	ctx := context.Background()

	b.Run("redisgo", func(b *testing.B) {
		cli, tr := openRedisgo(b)
		{
			var vals []redisgo.Optional[string]
			if err := cli.Scan(ctx, redisgo.Cmd("MGET", keysMGet5), &vals); err != nil || len(vals) != 5 || vals[2].Valid {
				b.Fatal(len(vals), err)
			}
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			var vals []redisgo.Optional[string]
			if err := cli.Scan(ctx, redisgo.Cmd("MGET", keysMGet5), &vals); err != nil || len(vals) != 5 || vals[2].Valid {
				b.Fatal(len(vals), err)
			}
		}
		tr.report(b)
	})

	b.Run("redigo", func(b *testing.B) {
		pool, tr := openRedigo(b)
		args := redigo.Args{}.AddFlat(keysMGet5)
		{
			c := pool.Get()
			vals, err := redigo.Values(c.Do("MGET", args...))
			c.Close()
			if err != nil || len(vals) != 5 || vals[2] != nil {
				b.Fatal(len(vals), err)
			}
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			c := pool.Get()
			vals, err := redigo.Values(c.Do("MGET", args...))
			c.Close()
			if err != nil || len(vals) != 5 || vals[2] != nil {
				b.Fatal(len(vals), err)
			}
		}
		tr.report(b)
	})

	b.Run("go-redis", func(b *testing.B) {
		cli, tr := openGoRedis(b)
		if vals, err := cli.MGet(ctx, keysMGet5...).Result(); err != nil || len(vals) != 5 || vals[2] != nil {
			b.Fatal(len(vals), err)
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			vals, err := cli.MGet(ctx, keysMGet5...).Result()
			if err != nil || len(vals) != 5 || vals[2] != nil {
				b.Fatal(len(vals), err)
			}
		}
		tr.report(b)
	})

	b.Run("rueidis", func(b *testing.B) {
		cli, tr := openRueidis(b)
		if arr, err := cli.Do(ctx, cli.B().Mget().Key(keysMGet5...).Build()).ToArray(); err != nil || len(arr) != 5 || !arr[2].IsNil() {
			b.Fatal(len(arr), err)
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			arr, err := cli.Do(ctx, cli.B().Mget().Key(keysMGet5...).Build()).ToArray()
			if err != nil || len(arr) != 5 || !arr[2].IsNil() {
				b.Fatal(len(arr), err)
			}
		}
		tr.report(b)
	})
}

// 6. Pooled HGETALL (10 fields -> map[string]string)
func BenchmarkHGetAll10(b *testing.B) {
	ctx := context.Background()

	b.Run("redisgo", func(b *testing.B) {
		cli, tr := openRedisgo(b)
		if m, err := cli.StringMap(ctx, redisgo.Cmd("HGETALL", keyHash)); err != nil || len(m) != 10 {
			b.Fatal(len(m), err)
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			m, err := cli.StringMap(ctx, redisgo.Cmd("HGETALL", keyHash))
			if err != nil || len(m) != 10 {
				b.Fatal(len(m), err)
			}
		}
		tr.report(b)
	})

	b.Run("redigo", func(b *testing.B) {
		pool, tr := openRedigo(b)
		{
			c := pool.Get()
			m, err := redigo.StringMap(c.Do("HGETALL", keyHash))
			c.Close()
			if err != nil || len(m) != 10 {
				b.Fatal(len(m), err)
			}
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			c := pool.Get()
			m, err := redigo.StringMap(c.Do("HGETALL", keyHash))
			c.Close()
			if err != nil || len(m) != 10 {
				b.Fatal(len(m), err)
			}
		}
		tr.report(b)
	})

	b.Run("go-redis", func(b *testing.B) {
		cli, tr := openGoRedis(b)
		if m, err := cli.HGetAll(ctx, keyHash).Result(); err != nil || len(m) != 10 {
			b.Fatal(len(m), err)
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			m, err := cli.HGetAll(ctx, keyHash).Result()
			if err != nil || len(m) != 10 {
				b.Fatal(len(m), err)
			}
		}
		tr.report(b)
	})

	b.Run("rueidis", func(b *testing.B) {
		cli, tr := openRueidis(b)
		if m, err := cli.Do(ctx, cli.B().Hgetall().Key(keyHash).Build()).AsStrMap(); err != nil || len(m) != 10 {
			b.Fatal(len(m), err)
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			m, err := cli.Do(ctx, cli.B().Hgetall().Key(keyHash).Build()).AsStrMap()
			if err != nil || len(m) != 10 {
				b.Fatal(len(m), err)
			}
		}
		tr.report(b)
	})
}

// 7. Pooled HMGET heterogeneous scan (string, int64, float64, bool)
func BenchmarkHMGetScan(b *testing.B) {
	ctx := context.Background()

	b.Run("redisgo", func(b *testing.B) {
		cli, tr := openRedisgo(b)
		{
			var (
				name   string
				age    int64
				score  float64
				active bool
			)
			if err := cli.Scan(ctx, redisgo.Cmd("HMGET", keyHMGet, "name", "age", "score", "active"), &name, &age, &score, &active); err != nil || name != "alice" || age != 30 || score != 98.5 || !active {
				b.Fatal(name, age, score, active, err)
			}
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			var (
				name   string
				age    int64
				score  float64
				active bool
			)
			if err := cli.Scan(ctx, redisgo.Cmd("HMGET", keyHMGet, "name", "age", "score", "active"), &name, &age, &score, &active); err != nil || name != "alice" || age != 30 || score != 98.5 || !active {
				b.Fatal(name, age, score, active, err)
			}
		}
		tr.report(b)
	})

	b.Run("redigo", func(b *testing.B) {
		pool, tr := openRedigo(b)
		{
			c := pool.Get()
			vals, err := redigo.Values(c.Do("HMGET", keyHMGet, "name", "age", "score", "active"))
			c.Close()
			if err != nil {
				b.Fatal(err)
			}
			var (
				name   string
				age    int64
				score  float64
				active bool
			)
			if _, err := redigo.Scan(vals, &name, &age, &score, &active); err != nil || name != "alice" || age != 30 || score != 98.5 || !active {
				b.Fatal(name, age, score, active, err)
			}
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			c := pool.Get()
			vals, err := redigo.Values(c.Do("HMGET", keyHMGet, "name", "age", "score", "active"))
			c.Close()
			if err != nil {
				b.Fatal(err)
			}
			var (
				name   string
				age    int64
				score  float64
				active bool
			)
			if _, err := redigo.Scan(vals, &name, &age, &score, &active); err != nil || name != "alice" || age != 30 || score != 98.5 || !active {
				b.Fatal(name, age, score, active, err)
			}
		}
		tr.report(b)
	})

	b.Run("go-redis", func(b *testing.B) {
		cli, tr := openGoRedis(b)
		{
			var u hmgetUser
			if err := cli.HMGet(ctx, keyHMGet, "name", "age", "score", "active").Scan(&u); err != nil || u.Name != "alice" || u.Age != 30 || u.Score != 98.5 || !u.Active {
				b.Fatalf("%+v %v", u, err)
			}
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			var u hmgetUser
			if err := cli.HMGet(ctx, keyHMGet, "name", "age", "score", "active").Scan(&u); err != nil || u.Name != "alice" || u.Age != 30 || u.Score != 98.5 || !u.Active {
				b.Fatalf("%+v %v", u, err)
			}
		}
		tr.report(b)
	})

	b.Run("rueidis", func(b *testing.B) {
		cli, tr := openRueidis(b)
		{
			arr, err := cli.Do(ctx, cli.B().Hmget().Key(keyHMGet).Field("name", "age", "score", "active").Build()).ToArray()
			if err != nil || len(arr) != 4 {
				b.Fatal(len(arr), err)
			}
			name, err := arr[0].ToString()
			if err != nil {
				b.Fatal(err)
			}
			age, err := arr[1].AsInt64()
			if err != nil {
				b.Fatal(err)
			}
			score, err := arr[2].AsFloat64()
			if err != nil {
				b.Fatal(err)
			}
			activeStr, err := arr[3].ToString()
			if err != nil {
				b.Fatal(err)
			}
			active, err := strconv.ParseBool(activeStr)
			if err != nil || name != "alice" || age != 30 || score != 98.5 || !active {
				b.Fatal(name, age, score, active, err)
			}
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			arr, err := cli.Do(ctx, cli.B().Hmget().Key(keyHMGet).Field("name", "age", "score", "active").Build()).ToArray()
			if err != nil || len(arr) != 4 {
				b.Fatal(len(arr), err)
			}
			name, err := arr[0].ToString()
			if err != nil {
				b.Fatal(err)
			}
			age, err := arr[1].AsInt64()
			if err != nil {
				b.Fatal(err)
			}
			score, err := arr[2].AsFloat64()
			if err != nil {
				b.Fatal(err)
			}
			activeStr, err := arr[3].ToString()
			if err != nil {
				b.Fatal(err)
			}
			active, err := strconv.ParseBool(activeStr)
			if err != nil || name != "alice" || age != 30 || score != 98.5 || !active {
				b.Fatal(name, age, score, active, err)
			}
		}
		tr.report(b)
	})
}

// 8. Pooled Pipeline (10x SET)
func BenchmarkPipeline10(b *testing.B) {
	ctx := context.Background()

	b.Run("redisgo", func(b *testing.B) {
		cli, tr := openRedisgo(b)
		if err := cli.Pipeline(ctx, func(p redisgo.Pipeline) error {
			for range 10 {
				p.Send(redisgo.Cmd("SET", keySet, "value"))
			}
			return nil
		}); err != nil {
			b.Fatal(err)
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			err := cli.Pipeline(ctx, func(p redisgo.Pipeline) error {
				for range 10 {
					p.Send(redisgo.Cmd("SET", keySet, "value"))
				}
				return nil
			})
			if err != nil {
				b.Fatal(err)
			}
		}
		tr.report(b)
	})

	b.Run("redigo", func(b *testing.B) {
		pool, tr := openRedigo(b)
		{
			c := pool.Get()
			for range 10 {
				if err := c.Send("SET", keySet, "value"); err != nil {
					b.Fatal(err)
				}
			}
			if err := c.Flush(); err != nil {
				b.Fatal(err)
			}
			for range 10 {
				if _, err := c.Receive(); err != nil {
					b.Fatal(err)
				}
			}
			c.Close()
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			c := pool.Get()
			for range 10 {
				if err := c.Send("SET", keySet, "value"); err != nil {
					b.Fatal(err)
				}
			}
			if err := c.Flush(); err != nil {
				b.Fatal(err)
			}
			for range 10 {
				if _, err := c.Receive(); err != nil {
					b.Fatal(err)
				}
			}
			c.Close()
		}
		tr.report(b)
	})

	b.Run("go-redis", func(b *testing.B) {
		cli, tr := openGoRedis(b)
		if _, err := cli.Pipelined(ctx, func(pipe goredis.Pipeliner) error {
			for range 10 {
				pipe.Set(ctx, keySet, "value", 0)
			}
			return nil
		}); err != nil {
			b.Fatal(err)
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			_, err := cli.Pipelined(ctx, func(pipe goredis.Pipeliner) error {
				for range 10 {
					pipe.Set(ctx, keySet, "value", 0)
				}
				return nil
			})
			if err != nil {
				b.Fatal(err)
			}
		}
		tr.report(b)
	})

	b.Run("rueidis", func(b *testing.B) {
		cli, tr := openRueidis(b)
		cmds := make(rueidis.Commands, 0, 10)
		for range 10 {
			cmds = append(cmds, cli.B().Set().Key(keySet).Value("value").Build())
		}
		for _, resp := range cli.DoMulti(ctx, cmds...) {
			if err := resp.Error(); err != nil {
				b.Fatal(err)
			}
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			cmds = cmds[:0]
			for range 10 {
				cmds = append(cmds, cli.B().Set().Key(keySet).Value("value").Build())
			}
			for _, resp := range cli.DoMulti(ctx, cmds...) {
				if err := resp.Error(); err != nil {
					b.Fatal(err)
				}
			}
		}
		tr.report(b)
	})
}

// 9. Pooled Transaction (MULTI / 2x INCR / EXEC)
func BenchmarkTx(b *testing.B) {
	ctx := context.Background()

	b.Run("redisgo", func(b *testing.B) {
		cli, tr := openRedisgo(b)
		{
			var a, c int64
			err := cli.Tx(ctx, func(tx redisgo.Tx) error {
				tx.Send(redisgo.Cmd("INCR", keyTxA))
				tx.Send(redisgo.Cmd("INCR", keyTxB))
				return tx.ExecScan(&a, &c)
			})
			if err != nil || a <= 0 || c <= 0 {
				b.Fatal(a, c, err)
			}
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			var a, c int64
			err := cli.Tx(ctx, func(tx redisgo.Tx) error {
				tx.Send(redisgo.Cmd("INCR", keyTxA))
				tx.Send(redisgo.Cmd("INCR", keyTxB))
				return tx.ExecScan(&a, &c)
			})
			if err != nil || a <= 0 || c <= 0 {
				b.Fatal(a, c, err)
			}
		}
		tr.report(b)
	})

	b.Run("redigo", func(b *testing.B) {
		pool, tr := openRedigo(b)
		{
			c := pool.Get()
			_ = c.Send("MULTI")
			_ = c.Send("INCR", keyTxA)
			_ = c.Send("INCR", keyTxB)
			vals, err := redigo.Int64s(c.Do("EXEC"))
			c.Close()
			if err != nil || len(vals) != 2 || vals[0] <= 0 || vals[1] <= 0 {
				b.Fatal(vals, err)
			}
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			c := pool.Get()
			_ = c.Send("MULTI")
			_ = c.Send("INCR", keyTxA)
			_ = c.Send("INCR", keyTxB)
			vals, err := redigo.Int64s(c.Do("EXEC"))
			c.Close()
			if err != nil || len(vals) != 2 || vals[0] <= 0 || vals[1] <= 0 {
				b.Fatal(vals, err)
			}
		}
		tr.report(b)
	})

	b.Run("go-redis", func(b *testing.B) {
		cli, tr := openGoRedis(b)
		{
			var c1, c2 *goredis.IntCmd
			_, err := cli.TxPipelined(ctx, func(pipe goredis.Pipeliner) error {
				c1 = pipe.Incr(ctx, keyTxA)
				c2 = pipe.Incr(ctx, keyTxB)
				return nil
			})
			if err != nil || c1.Val() <= 0 || c2.Val() <= 0 {
				b.Fatal(err)
			}
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			var c1, c2 *goredis.IntCmd
			_, err := cli.TxPipelined(ctx, func(pipe goredis.Pipeliner) error {
				c1 = pipe.Incr(ctx, keyTxA)
				c2 = pipe.Incr(ctx, keyTxB)
				return nil
			})
			if err != nil || c1.Val() <= 0 || c2.Val() <= 0 {
				b.Fatal(err)
			}
		}
		tr.report(b)
	})

	b.Run("rueidis", func(b *testing.B) {
		cli, tr := openRueidis(b)
		{
			resps := cli.DoMulti(ctx,
				cli.B().Multi().Build(),
				cli.B().Incr().Key(keyTxA).Build(),
				cli.B().Incr().Key(keyTxB).Build(),
				cli.B().Exec().Build(),
			)
			vals, err := resps[3].AsIntSlice()
			if err != nil || len(vals) != 2 || vals[0] <= 0 || vals[1] <= 0 {
				b.Fatal(vals, err)
			}
		}
		tr.reset()
		b.ReportAllocs()
		for b.Loop() {
			resps := cli.DoMulti(ctx,
				cli.B().Multi().Build(),
				cli.B().Incr().Key(keyTxA).Build(),
				cli.B().Incr().Key(keyTxB).Build(),
				cli.B().Exec().Build(),
			)
			vals, err := resps[3].AsIntSlice()
			if err != nil || len(vals) != 2 || vals[0] <= 0 || vals[1] <= 0 {
				b.Fatal(vals, err)
			}
		}
		tr.report(b)
	})
}

// 10. Concurrent GET (100B, RunParallel across GOMAXPROCS)
func BenchmarkParallelGet(b *testing.B) {
	ctx := context.Background()

	b.Run("redisgo", func(b *testing.B) {
		cli, tr := openRedisgo(b)
		warmParallel(func() {
			s, err := cli.String(ctx, redisgo.Cmd("GET", keySmall))
			if err != nil || len(s) != len(valSmall) {
				b.Error(len(s), err)
			}
		})
		tr.reset()
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				s, err := cli.String(ctx, redisgo.Cmd("GET", keySmall))
				if err != nil || len(s) != len(valSmall) {
					b.Error(len(s), err)
					return
				}
			}
		})
		tr.report(b)
	})

	b.Run("redisgo-zerocopy", func(b *testing.B) {
		cli, tr := openRedisgo(b)
		warmParallel(func() {
			var n int
			err := cli.WithReply(ctx, redisgo.Cmd("GET", keySmall), func(r *redisgo.Reply) error {
				raw, err := r.RawBytes()
				if err != nil {
					return err
				}
				n = len(raw)
				return nil
			})
			if err != nil || n != len(valSmall) {
				b.Error(n, err)
			}
		})
		tr.reset()
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				var n int
				err := cli.WithReply(ctx, redisgo.Cmd("GET", keySmall), func(r *redisgo.Reply) error {
					raw, err := r.RawBytes()
					if err != nil {
						return err
					}
					n = len(raw)
					return nil
				})
				if err != nil || n != len(valSmall) {
					b.Error(n, err)
					return
				}
			}
		})
		tr.report(b)
	})

	b.Run("redigo", func(b *testing.B) {
		pool, tr := openRedigo(b)
		warmParallel(func() {
			c := pool.Get()
			s, err := redigo.String(c.Do("GET", keySmall))
			c.Close()
			if err != nil || len(s) != len(valSmall) {
				b.Error(len(s), err)
			}
		})
		tr.reset()
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				c := pool.Get()
				s, err := redigo.String(c.Do("GET", keySmall))
				c.Close()
				if err != nil || len(s) != len(valSmall) {
					b.Error(len(s), err)
					return
				}
			}
		})
		tr.report(b)
	})

	b.Run("go-redis", func(b *testing.B) {
		cli, tr := openGoRedis(b)
		warmParallel(func() {
			s, err := cli.Get(ctx, keySmall).Result()
			if err != nil || len(s) != len(valSmall) {
				b.Error(len(s), err)
			}
		})
		tr.reset()
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				s, err := cli.Get(ctx, keySmall).Result()
				if err != nil || len(s) != len(valSmall) {
					b.Error(len(s), err)
					return
				}
			}
		})
		tr.report(b)
	})

	b.Run("rueidis", func(b *testing.B) {
		cli, tr := openRueidis(b)
		warmParallel(func() {
			s, err := cli.Do(ctx, cli.B().Get().Key(keySmall).Build()).ToString()
			if err != nil || len(s) != len(valSmall) {
				b.Error(len(s), err)
			}
		})
		tr.reset()
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				s, err := cli.Do(ctx, cli.B().Get().Key(keySmall).Build()).ToString()
				if err != nil || len(s) != len(valSmall) {
					b.Error(len(s), err)
					return
				}
			}
		})
		tr.report(b)
	})
}
