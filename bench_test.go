package redisgo

import (
	"bufio"
	"context"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

func benchConn(reply string) *Conn {
	c, err := NewConn(&FakeConn{reply: []byte(reply)}, WithReadTimeout(0), WithWriteTimeout(0))
	if err != nil {
		panic(err)
	}
	return c
}

func benchClient(reply string) *Client {
	cli, err := Open("", WithDialer(func(ctx context.Context) (*Conn, error) {
		return benchConn(reply), nil
	}))
	if err != nil {
		panic(err)
	}
	return cli
}

func BenchmarkDoNoReply(b *testing.B) {
	b.ReportAllocs()
	c := benchConn("+OK\r\n")
	ctx := context.Background()
	for b.Loop() {
		if err := c.Exec(ctx, "SET", "key", "value"); err != nil {
			b.Fatal(err)
		}
	}
}

var value100 = strings.Repeat("v", 100)

func BenchmarkDoBytes(b *testing.B) {
	b.ReportAllocs()
	c := benchConn(tstr(value100))
	ctx := context.Background()
	for b.Loop() {
		if _, err := c.Bytes(ctx, "GET", "key"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAppendBytes(b *testing.B) {
	b.ReportAllocs()
	c := benchConn(tstr(value100))
	ctx := context.Background()
	dst := make([]byte, 0, 128)
	for b.Loop() {
		var err error
		if dst, err = c.AppendBytes(ctx, dst[:0], "GET", "key"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWithReplyRawBytes(b *testing.B) {
	b.ReportAllocs()
	c := benchConn(tstr(value100))
	ctx := context.Background()
	for b.Loop() {
		var n int
		if err := c.WithReply(ctx, Cmd("GET", "key"), func(r *Reply) error {
			raw, err := r.RawBytes()
			n = len(raw)
			return err
		}); err != nil || n != 100 {
			b.Fatal(n, err)
		}
	}
}

func BenchmarkDoString(b *testing.B) {
	b.ReportAllocs()
	c := benchConn(tstr(value100))
	ctx := context.Background()
	for b.Loop() {
		if _, err := c.String(ctx, "GET", "key"); err != nil {
			b.Fatal(err)
		}
	}
}

func mgetReply(n int) string {
	aa := make([]string, n)
	for i := range aa {
		aa[i] = tstr("value")
	}
	return tcmd(aa...)
}

func BenchmarkDoBytesSlice(b *testing.B) {
	b.ReportAllocs()
	c := benchConn(mgetReply(10))
	ctx := context.Background()
	for b.Loop() {
		if _, err := c.BytesSlice(ctx, "MGET", "k0", "k1", "k2", "k3", "k4", "k5", "k6", "k7", "k8", "k9"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRecvArray100(b *testing.B) {
	b.ReportAllocs()
	c := benchConn(mgetReply(100))
	ctx := context.Background()
	for b.Loop() {
		if err := c.Send(ctx, "MGET", "k"); err != nil {
			b.Fatal(err)
		}
		if err := c.RecvReply(ctx, func(r *Reply) error {
			_, err := r.Array()
			return err
		}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPoolDoNoReply(b *testing.B) {
	b.ReportAllocs()
	cli := benchClient("+OK\r\n")
	ctx := context.Background()
	for b.Loop() {
		if err := cli.Exec(ctx, "SET", "key", "value"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDoOK(b *testing.B) {
	b.ReportAllocs()
	c := benchConn("+OK\r\n")
	ctx := context.Background()
	for b.Loop() {
		if _, err := c.OK(ctx, "SET", "key", "value", "NX"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDoInt64(b *testing.B) {
	b.ReportAllocs()
	c := benchConn("$5\r\n12345\r\n")
	ctx := context.Background()
	for b.Loop() {
		if _, err := c.Int64(ctx, "GET", "counter"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDoFloat64(b *testing.B) {
	b.ReportAllocs()
	c := benchConn("$6\r\n123.45\r\n")
	ctx := context.Background()
	for b.Loop() {
		if _, err := c.Float64(ctx, "ZSCORE", "z", "m"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDoBool(b *testing.B) {
	b.ReportAllocs()
	c := benchConn(":1\r\n")
	ctx := context.Background()
	for b.Loop() {
		if _, err := c.Bool(ctx, "EXISTS", "key"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDoStrings(b *testing.B) {
	b.ReportAllocs()
	c := benchConn(mgetReply(10))
	ctx := context.Background()
	for b.Loop() {
		if _, err := c.Strings(ctx, "MGET", "k0", "k1", "k2", "k3", "k4", "k5", "k6", "k7", "k8", "k9"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDoStringMap(b *testing.B) {
	b.ReportAllocs()
	c := benchConn(mgetReply(20))
	ctx := context.Background()
	for b.Loop() {
		if _, err := c.StringMap(ctx, "HGETALL", "hash"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPoolWithConn(b *testing.B) {
	b.ReportAllocs()
	cli := benchClient("+OK\r\n")
	ctx := context.Background()
	for b.Loop() {
		err := cli.WithConn(ctx, func(c *Conn) error {
			return c.Exec(ctx, "SET", "key", "value")
		})
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPoolPipeline(b *testing.B) {
	b.ReportAllocs()
	cli := benchClient("+OK\r\n:1\r\n$3\r\n100\r\n")
	ctx := context.Background()
	for b.Loop() {
		err := cli.Pipeline(ctx, func(pipe *Pipeline) error {
			pipe.Send("SET", "k", "v")
			pipe.Send("INCR", "n")
			pipe.Send("GET", "n")
			if err := pipe.Skip(1); err != nil {
				return err
			}
			if _, err := pipe.RecvInt64(); err != nil {
				return err
			}
			if _, err := pipe.RecvInt64(); err != nil {
				return err
			}
			return nil
		})
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkClientTx(b *testing.B) {
	b.ReportAllocs()
	cli := benchClient("+OK\r\n+QUEUED\r\n+QUEUED\r\n" + tcmd(":950\r\n", ":1050\r\n"))
	ctx := context.Background()
	for b.Loop() {
		var balA, balB int64
		err := cli.Tx(ctx, func(tx *Tx) error {
			tx.Send("DECRBY", "a", 50)
			tx.Send("INCRBY", "b", 50)
			return tx.ExecScan(&balA, &balB)
		})
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkScriptDoInt64(b *testing.B) {
	b.ReportAllocs()
	cli := benchClient(":42\r\n")
	sc := NewScript("return redis.call('INCR', KEYS[1])")
	keys := []string{"counter"}
	ctx := context.Background()
	for b.Loop() {
		var n int64
		if err := cli.Scan(ctx, sc.CmdSHA(keys), &n); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDoStringsLarge(b *testing.B) {
	b.ReportAllocs()
	keys := make([]string, 200)
	for i := range keys {
		keys[i] = tstr("session:01234567-89ab-cdef-0123-456789ab" + strconv.Itoa(1000+i))
	}
	c := benchConn(tcmd(keys...))
	ctx := context.Background()
	for b.Loop() {
		if _, err := c.Strings(ctx, "SMEMBERS", "sessions"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDoStringMapLarge(b *testing.B) {
	b.ReportAllocs()
	pairs := make([]string, 200)
	for i := range 100 {
		pairs[2*i] = tstr("field_name_long_" + strconv.Itoa(1000+i))
		pairs[2*i+1] = tstr("field_value_payload_data_long_" + strconv.Itoa(1000+i))
	}
	c := benchConn(tcmd(pairs...))
	ctx := context.Background()
	for b.Loop() {
		if _, err := c.StringMap(ctx, "HGETALL", "hash"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSendLarge128KB(b *testing.B) {
	b.ReportAllocs()
	val := strings.Repeat("b", 128<<10)
	c := benchConn("+OK\r\n")
	ctx := context.Background()
	for b.Loop() {
		if err := c.Exec(ctx, "SET", "bigkey", val); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDoBytesLarge128KB(b *testing.B) {
	b.ReportAllocs()
	c := benchConn(tstr(strings.Repeat("b", 128<<10)))
	ctx := context.Background()
	for b.Loop() {
		out, err := c.Bytes(ctx, "GET", "bigkey")
		if err != nil || len(out) != 128<<10 {
			b.Fatal(len(out), err)
		}
	}
}

func BenchmarkDoStringLarge128KB(b *testing.B) {
	b.ReportAllocs()
	c := benchConn(tstr(strings.Repeat("b", 128<<10)))
	ctx := context.Background()
	for b.Loop() {
		out, err := c.String(ctx, "GET", "bigkey")
		if err != nil || len(out) != 128<<10 {
			b.Fatal(len(out), err)
		}
	}
}

func BenchmarkAppendBytesLarge128KB(b *testing.B) {
	b.ReportAllocs()
	c := benchConn(tstr(strings.Repeat("b", 128<<10)))
	ctx := context.Background()
	dst := make([]byte, 0, 128<<10)
	for b.Loop() {
		var err error
		dst, err = c.AppendBytes(ctx, dst[:0], "GET", "bigkey")
		if err != nil || len(dst) != 128<<10 {
			b.Fatal(len(dst), err)
		}
	}
}

func BenchmarkPoolScan(b *testing.B) {
	b.ReportAllocs()
	keys := make([]string, 30)
	for i := range keys {
		keys[i] = tstr("session:key:" + strconv.Itoa(1000+i))
	}
	scanResp := tcmd(tstr("1001"), tcmd(keys[:10]...)) +
		tcmd(tstr("2002"), "*0\r\n") +
		tcmd(tstr("3003"), tcmd(keys[10:20]...)) +
		tcmd(tstr("4004"), "*0\r\n") +
		tcmd(tstr("0"), tcmd(keys[20:30]...))
	cli := benchClient(scanResp)
	ctx := context.Background()
	for b.Loop() {
		for _, err := range cli.ScanKeys(ctx, WithMatch("session:*"), WithCount(10)) {
			if err != nil {
				b.Fatal(err)
			}
		}
	}
}

func BenchmarkClientScan(b *testing.B) {
	b.ReportAllocs()
	cli := benchClient(tcmd(":42\r\n", tstr("12.5"), ":1\r\n", tstr("token")))
	ctx := context.Background()
	raw := make([]byte, 0, 16)
	for b.Loop() {
		var n int64
		var f float64
		var ok bool
		if err := cli.Scan(ctx, Cmd("HMGET", "k", "n", "f", "ok", "tok"), &n, &f, &ok, &raw); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRecvScan(b *testing.B) {
	b.ReportAllocs()
	c := benchConn(tcmd(":42\r\n", tstr("12.5"), ":1\r\n", tstr("token")))
	ctx := context.Background()
	raw := make([]byte, 0, 16)
	for b.Loop() {
		var n int64
		var f float64
		var ok bool
		if err := c.Scan(ctx, Cmd("HMGET", "k", "n", "f", "ok", "tok"), &n, &f, &ok, &raw); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRecvScanStrings(b *testing.B) {
	b.ReportAllocs()
	c := benchConn(tcmd(tstr("alice"), tstr("alice@example.com"), tstr("admin"), tstr("us-west"), tstr("active")))
	ctx := context.Background()
	for b.Loop() {
		var s1, s2, s3, s4, s5 string
		if err := c.Scan(ctx, Cmd("HMGET", "user:1", "name", "email", "role", "region", "status"), &s1, &s2, &s3, &s4, &s5); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPoolPipelineRecvScan(b *testing.B) {
	b.ReportAllocs()
	cli := benchClient("+OK\r\n" + tcmd(":42\r\n", tstr("12.5"), ":1\r\n"))
	ctx := context.Background()
	for b.Loop() {
		var n int64
		var f float64
		var ok bool
		err := cli.Pipeline(ctx, func(pipe *Pipeline) error {
			pipe.Send("SET", "k", "v")
			pipe.Send("HMGET", "h", "n", "f", "ok")
			if err := pipe.Skip(1); err != nil {
				return err
			}
			return pipe.RecvScan(&n, &f, &ok)
		})
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSubscriptionReceive(b *testing.B) {
	b.ReportAllocs()
	c := benchConn(tpush("message", "news", value100))
	sub := &Subscription{cli: &Client{}, c: c, nc: c.conn, names: map[string]string{"news": "news"}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for b.Loop() {
		if _, err := sub.Receive(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkNewConn(b *testing.B) {
	b.ReportAllocs()
	fc := &FakeConn{}
	for b.Loop() {
		_, _ = NewConn(fc)
	}
}

func BenchmarkCmdSetRedisgo(b *testing.B) {
	b.ReportAllocs()
	c := benchConn("+OK\r\n")
	ctx := context.Background()
	for i := 0; b.Loop(); i++ {
		if err := c.Send(ctx, "SET", "key", "value", "EX", i); err != nil {
			b.Fatal(err)
		}
		if err := c.Flush(ctx); err != nil {
			b.Fatal(err)
		}
		if err := c.RecvReply(ctx, func(r *Reply) error {
			_, err := r.RawBytes()
			return err
		}); err != nil {
			b.Fatal(err)
		}
	}
}

func serveOK(b *testing.B) net.Conn {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Skip(err)
	}
	b.Cleanup(func() { ln.Close() })
	go func() {
		s, err := ln.Accept()
		if err != nil {
			return
		}
		defer s.Close()
		r := bufio.NewReader(s)
		w := bufio.NewWriter(s)
		for {
			line, err := r.ReadSlice('\n')
			if err != nil {
				return
			}
			if line[0] == '*' {
				w.WriteString("+OK\r\n")
			}
			if r.Buffered() == 0 {
				if w.Flush() != nil {
					return
				}
			}
		}
	}()
	nc, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		b.Skip(err)
	}
	b.Cleanup(func() { nc.Close() })
	return nc
}

func BenchmarkPipelineTCP(b *testing.B) {
	b.ReportAllocs()
	c, err := NewConn(serveOK(b), WithReadTimeout(time.Second), WithWriteTimeout(time.Second))
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	const depth = 64
	for b.Loop() {
		pipe, err := c.Pipeline(ctx)
		if err != nil {
			b.Fatal(err)
		}
		for range depth {
			pipe.Send("SET", "key", "value")
		}
		if err := pipe.Skip(depth); err != nil {
			b.Fatal(err)
		}
	}
}
