package redisgo

import (
	"bytes"
	"context"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"
)

func memPerRun(runs int, f func()) (allocs, bytes uint64) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	runtime.Gosched()
	for range 5 {
		f()
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range runs {
		f()
	}
	runtime.ReadMemStats(&after)
	return after.Mallocs - before.Mallocs, after.TotalAlloc - before.TotalAlloc
}

const contractRuns = 20

func checkContract(t *testing.T, what string, f, copy func()) {
	t.Helper()
	allocs, bytes := memPerRun(contractRuns, f)
	var wantAllocs, wantBytes uint64
	if copy != nil {
		wantAllocs, wantBytes = memPerRun(contractRuns, copy)
	}
	if allocs != wantAllocs || bytes != wantBytes {
		t.Errorf("%s: %d allocs and %d B in %d calls, want %d and %d", what, allocs, bytes, contractRuns, wantAllocs, wantBytes)
	}
}

var (
	stringSink string
	bytesSink  []byte
)

func TestAllocContract(t *testing.T) {
	runtime.GC()
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	n := time.Now().UnixNano() | 1<<40
	key, val := strconv.FormatInt(n, 36), strconv.FormatInt(n, 10)
	var (
		dst  []byte
		raw  = []byte{}
		i64  int64
		u64  uint64
		f    float64
		b    bool
		i    int
		oi   Optional[int64]
		of   Optional[float64]
		ob   Optional[bool]
		oint Optional[int]
		ou   Optional[uint64]
	)
	const scanReply = "*11\r\n:1\r\n:1\r\n$3\r\n1.5\r\n:1\r\n:1\r\n$3\r\n1.5\r\n:0\r\n$1\r\nx\r\n:1\r\n:1\r\n:1\r\n"
	value := strings.Repeat("v", 100)
	valueReply, valueBytes := tstr(value), []byte(value)
	copyString, copyBytes := func() { stringSink = strings.Clone(value) }, func() { bytesSink = bytes.Clone(valueBytes) }
	value64 := strings.Repeat("v", 64<<10)
	value64Reply, value64Bytes := tstr(value64), []byte(value64)
	dst64 := make([]byte, 0, 64<<10)
	copyString64, copyBytes64 := func() { stringSink = strings.Clone(value64) }, func() { bytesSink = bytes.Clone(value64Bytes) }
	arr1024 := "*1024\r\n" + strings.Repeat(":1\r\n", 1024)
	nested4096 := "*4\r\n" + strings.Repeat(arr1024, 4)
	// Each call is written out for Client and Conn so Cmd arguments do not escape.
	for _, tc := range []struct {
		name, reply string
		copy        func()
		cli         func(*Client) error
		conn        func(*Conn) error
	}{
		{"Exec", "+OK\r\n", nil, func(c *Client) error { return c.Exec(ctx, Cmd("SET", key, val, "EX", n)) }, func(c *Conn) error { return c.Exec(ctx, Cmd("SET", key, val, "EX", n)) }},
		{"OK", "+OK\r\n", nil, func(c *Client) error { _, err := c.OK(ctx, Cmd("SET", key, val)); return err }, func(c *Conn) error { _, err := c.OK(ctx, Cmd("SET", key, val)); return err }},
		{"Int", ":1\r\n", nil, func(c *Client) error { _, err := c.Int(ctx, Cmd("INCRBY", key, n)); return err }, func(c *Conn) error { _, err := c.Int(ctx, Cmd("INCRBY", key, n)); return err }},
		{"Int64", ":1\r\n", nil, func(c *Client) error { _, err := c.Int64(ctx, Cmd("INCRBY", key, n)); return err }, func(c *Conn) error { _, err := c.Int64(ctx, Cmd("INCRBY", key, n)); return err }},
		{"Float64", "$3\r\n1.5\r\n", nil, func(c *Client) error { _, err := c.Float64(ctx, Cmd("GET", key)); return err }, func(c *Conn) error { _, err := c.Float64(ctx, Cmd("GET", key)); return err }},
		{"Bool", ":1\r\n", nil, func(c *Client) error { _, err := c.Bool(ctx, Cmd("EXISTS", key)); return err }, func(c *Conn) error { _, err := c.Bool(ctx, Cmd("EXISTS", key)); return err }},
		{"AppendBytes", "$3\r\n1.5\r\n", nil, func(c *Client) (err error) { dst, err = c.AppendBytes(ctx, dst[:0], Cmd("GET", key)); return err }, func(c *Conn) (err error) { dst, err = c.AppendBytes(ctx, dst[:0], Cmd("GET", key)); return err }},
		{"WithReply RawBytes", "$3\r\n1.5\r\n", nil, func(c *Client) error {
			return c.WithReply(ctx, Cmd("GET", key), func(r *Reply) error { _, err := r.RawBytes(); return err })
		}, func(c *Conn) error {
			return c.WithReply(ctx, Cmd("GET", key), func(r *Reply) error { _, err := r.RawBytes(); return err })
		}},
		{"Scan", scanReply, nil, func(c *Client) error {
			return c.Scan(ctx, Cmd("MGET", key, key, key, key, key, key, key, key, key, key, key), &i64, &u64, &f, &b, &oi, &of, &ob, &raw, &i, &oint, &ou)
		}, func(c *Conn) error {
			return c.Scan(ctx, Cmd("MGET", key, key, key, key, key, key, key, key, key, key, key), &i64, &u64, &f, &b, &oi, &of, &ob, &raw, &i, &oint, &ou)
		}},
		{"Pipeline RecvScan", scanReply, nil, func(c *Client) error {
			return c.Pipeline(ctx, func(p Pipeline) error {
				p.Send(Cmd("MGET", key, key, key, key, key, key, key, key, key, key, key))
				return p.RecvScan(&i64, &u64, &f, &b, &oi, &of, &ob, &raw, &i, &oint, &ou)
			})
		}, func(c *Conn) error {
			return c.Pipeline(ctx, func(p Pipeline) error {
				p.Send(Cmd("MGET", key, key, key, key, key, key, key, key, key, key, key))
				return p.RecvScan(&i64, &u64, &f, &b, &oi, &of, &ob, &raw, &i, &oint, &ou)
			})
		}},
		{"Pipeline", "+OK\r\n", nil, func(c *Client) error {
			return c.Pipeline(ctx, func(p Pipeline) error {
				p.Send(Cmd("SET", key, val))
				p.Send(Cmd("SET", key, val, "EX", n))
				return nil
			})
		}, func(c *Conn) error {
			return c.Pipeline(ctx, func(p Pipeline) error {
				p.Send(Cmd("SET", key, val))
				p.Send(Cmd("SET", key, val, "EX", n))
				return nil
			})
		}},
		{"Tx", "+OK\r\n+QUEUED\r\n*1\r\n:1\r\n", nil, func(c *Client) error {
			return c.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("INCRBY", key, n)); return nil })
		}, func(c *Conn) error {
			return c.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("INCRBY", key, n)); return nil })
		}},
		{"WithConn", "+OK\r\n", nil, func(c *Client) error {
			return c.WithConn(ctx, func(conn *Conn) error { return conn.Exec(ctx, Cmd("SET", key, val)) })
		}, nil},
		{"String", valueReply, copyString, func(c *Client) error { _, err := c.String(ctx, Cmd("GET", key)); return err }, func(c *Conn) error { _, err := c.String(ctx, Cmd("GET", key)); return err }},
		{"Bytes", valueReply, copyBytes, func(c *Client) error { _, err := c.Bytes(ctx, Cmd("GET", key)); return err }, func(c *Conn) error { _, err := c.Bytes(ctx, Cmd("GET", key)); return err }},
		{"Exec 64KB", value64Reply, nil, func(c *Client) error { return c.Exec(ctx, Cmd("GET", key)) }, func(c *Conn) error { return c.Exec(ctx, Cmd("GET", key)) }},
		{"AppendBytes 64KB", value64Reply, nil, func(c *Client) (err error) { dst64, err = c.AppendBytes(ctx, dst64[:0], Cmd("GET", key)); return err }, func(c *Conn) (err error) { dst64, err = c.AppendBytes(ctx, dst64[:0], Cmd("GET", key)); return err }},
		{"WithReply RawBytes 64KB", value64Reply, nil, func(c *Client) error {
			return c.WithReply(ctx, Cmd("GET", key), func(r *Reply) error { _, err := r.RawBytes(); return err })
		}, func(c *Conn) error {
			return c.WithReply(ctx, Cmd("GET", key), func(r *Reply) error { _, err := r.RawBytes(); return err })
		}},
		{"String 64KB", value64Reply, copyString64, func(c *Client) error { _, err := c.String(ctx, Cmd("GET", key)); return err }, func(c *Conn) error { _, err := c.String(ctx, Cmd("GET", key)); return err }},
		{"Bytes 64KB", value64Reply, copyBytes64, func(c *Client) error { _, err := c.Bytes(ctx, Cmd("GET", key)); return err }, func(c *Conn) error { _, err := c.Bytes(ctx, Cmd("GET", key)); return err }},
		{"Exec array 1024", arr1024, nil, func(c *Client) error { return c.Exec(ctx, Cmd("LRANGE", key, 0, -1)) }, func(c *Conn) error { return c.Exec(ctx, Cmd("LRANGE", key, 0, -1)) }},
		{"WithReply Array 1024", arr1024, nil, func(c *Client) error {
			return c.WithReply(ctx, Cmd("LRANGE", key, 0, -1), func(r *Reply) error { _, err := r.Array(); return err })
		}, func(c *Conn) error {
			return c.WithReply(ctx, Cmd("LRANGE", key, 0, -1), func(r *Reply) error { _, err := r.Array(); return err })
		}},
		{"Exec nested 4096", nested4096, nil, func(c *Client) error { return c.Exec(ctx, Cmd("LRANGE", key, 0, -1)) }, func(c *Conn) error { return c.Exec(ctx, Cmd("LRANGE", key, 0, -1)) }},
		{"WithReply Array nested 4096", nested4096, nil, func(c *Client) error {
			return c.WithReply(ctx, Cmd("LRANGE", key, 0, -1), func(r *Reply) error { _, err := r.Array(); return err })
		}, func(c *Conn) error {
			return c.WithReply(ctx, Cmd("LRANGE", key, 0, -1), func(r *Reply) error { _, err := r.Array(); return err })
		}},
	} {
		cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) { return NewConn(&FakeConn{reply: []byte(tc.reply)}) }))
		mustNoErr(t, err)
		conn, err := NewConn(&FakeConn{reply: []byte(tc.reply)})
		mustNoErr(t, err)
		check := func(on string, run func() error) {
			t.Helper()
			if err := run(); err != nil {
				t.Fatalf("%s on %s: %v", tc.name, on, err)
			}
			checkContract(t, tc.name+" on "+on, func() { _ = run() }, tc.copy)
		}
		check("Client", func() error { return tc.cli(cli) })
		if tc.conn != nil {
			check("Conn", func() error { return tc.conn(conn) })
		}
		cli.Close()
		conn.Close()
	}

	confirm, message := tconfirm("subscribe", "ch"), tpush("message", "ch", value)
	cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) { return NewConn(&FakeConn{reply: []byte(confirm + message)}) }))
	mustNoErr(t, err)
	defer cli.Close()
	sub, err := cli.Subscribe(ctx, "ch")
	mustNoErr(t, err)
	defer sub.Close()
	read := func(c context.Context) error {
		return sub.ReceiveReply(c, func(r *Reply) error { _, err := r.Array(); return err })
	}
	checkSub := func(name string, copyFn func(), fn func() error) {
		t.Helper()
		if err := fn(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		checkContract(t, name, func() { _ = fn() }, copyFn)
	}
	checkSub("Subscription.ReceiveReply", nil, func() error { return read(ctx) })
	checkSub("Subscription.Receive", copyString, func() error { _, err := sub.Receive(ctx); return err })

	cli64, err := Open("", WithDialer(func(context.Context) (*Conn, error) {
		return NewConn(&FakeConn{reply: []byte(confirm + tpush("message", "ch", value64))})
	}))
	mustNoErr(t, err)
	defer cli64.Close()
	sub64, err := cli64.Subscribe(ctx, "ch")
	mustNoErr(t, err)
	defer sub64.Close()
	checkSub("Subscription.ReceiveReply 64KB", nil, func() error {
		return sub64.ReceiveReply(ctx, func(r *Reply) error { _, err := r.Array(); return err })
	})
	checkSub("Subscription.Receive 64KB", copyString64, func() error { _, err := sub64.Receive(ctx); return err })
	other, cancelOther := context.WithTimeout(context.Background(), time.Hour)
	defer cancelOther()
	checkContract(t, "Subscription.ReceiveReply same ctx", func() { _ = read(ctx) }, nil)
	turn := 0
	if got, _ := memPerRun(20, func() {
		turn++
		if turn%2 == 0 {
			_ = read(ctx)
		} else {
			_ = read(other)
		}
	}); got == 0 {
		t.Error("Subscription.ReceiveReply under another ctx: 0 allocs, want watch")
	}
}
