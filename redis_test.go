package redisgo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRedis(t *testing.T) {
	ctx := context.Background()
	conn, err := Dial(ctx, "127.0.0.1:6379")
	if err != nil {
		t.Skip("redis not available:", err)
	}
	defer conn.Close()

	if err := conn.Exec(ctx, "SET", "mykey", "myvalue", "PX", 50); err != nil {
		t.Fatal(err)
	}
	b, err := conn.Bytes(ctx, "GET", "mykey")
	if err != nil || string(b) != "myvalue" {
		t.Fatal(string(b), err)
	}
	bb, err := conn.BytesSlice(ctx, "MGET", "mykey", "notexistskey")
	if err != nil || len(bb) != 2 || string(bb[0]) != "myvalue" || bb[1] != nil {
		t.Fatal(bb, err)
	}
	time.Sleep(55 * time.Millisecond)
	if _, err := conn.String(ctx, "GET", "mykey"); err != ErrNil {
		t.Fatalf("expect ErrNil, got %v", err)
	}
	_, err = conn.Bytes(ctx, "XXX", "mykey")
	var re RedisError
	if !errors.As(err, &re) {
		t.Fatalf("expect RedisError, got %v", err)
	}
	const prefix = "redisgo:ci:"
	_ = conn.Exec(ctx, "DEL", prefix+"ok", prefix+"num", prefix+"hash", prefix+"scan1", prefix+"scan2")
	if ok, err := conn.OK(ctx, "SET", prefix+"ok", "1", "NX", "EX", 10); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err := conn.OK(ctx, "SET", prefix+"ok", "2", "NX", "EX", 10); err != nil || ok {
		t.Fatal(ok, err)
	}
	if n, err := conn.Int64(ctx, "INCRBY", prefix+"num", 5); err != nil || n != 5 {
		t.Fatal(n, err)
	}
	if f, err := conn.Float64(ctx, "INCRBYFLOAT", prefix+"num", 0.5); err != nil || f != 5.5 {
		t.Fatal(f, err)
	}
	if exists, err := conn.Bool(ctx, "EXISTS", prefix+"num"); err != nil || !exists {
		t.Fatal(exists, err)
	}
	if err := conn.Exec(ctx, "HSET", prefix+"hash", map[string]any{"a": "1", "b": 2}); err != nil {
		t.Fatal(err)
	}
	if m, err := conn.StringMap(ctx, "HGETALL", prefix+"hash"); err != nil || m["a"] != "1" || m["b"] != "2" {
		t.Fatal(m, err)
	}
	if err := conn.Exec(ctx, "MSET", map[string]string{prefix + "scan1": "1", prefix + "scan2": "2"}); err != nil {
		t.Fatal(err)
	}
	var scanned []string
	for k, err := range conn.ScanKeys(ctx, WithMatch(prefix+"scan*"), WithCount(10)) {
		if err != nil {
			t.Fatal(err)
		}
		scanned = append(scanned, k)
	}
	if len(scanned) != 2 {
		t.Fatalf("expect 2 scanned keys, got %v", scanned)
	}
	sc := NewScript("return redis.call('GET', KEYS[1])")
	var scVal float64
	if err := conn.Scan(ctx, sc.Cmd([]string{prefix + "num"}), &scVal); err != nil || scVal != 5.5 {
		t.Fatal(scVal, err)
	}
	t.Run("script error after a write", func(t *testing.T) {
		const message = "NOSCRIPT No matching script. Please use EVAL."
		script := NewScript("redis.call('INCR', KEYS[1]); return redis.error_reply('" + message + "')")
		key := prefix + "script-once"
		defer conn.Exec(ctx, "DEL", key)
		if err := conn.LoadScript(ctx, script); err != nil {
			t.Fatal(err)
		}
		for _, cmd := range []Command{script.Cmd([]string{key}), script.CmdSHA([]string{key})} {
			if err := conn.Exec(ctx, "SET", key, 0); err != nil {
				t.Fatal(err)
			}
			if err := conn.Run(ctx, cmd); err != RedisError(message) {
				t.Fatalf("script error: %v", err)
			}
			if count, err := conn.Int64(ctx, "GET", key); err != nil || count != 1 {
				t.Fatalf("script ran %d times, GET error: %v", count, err)
			}
		}
	})

	// A duration is sent in the unit it is given in, which Redis keeps.
	ttl := 90 * time.Second
	_ = conn.Exec(ctx, "DEL", prefix+"zset", prefix+"queue", prefix+"ttl")
	for _, tc := range [][]any{
		{"SET", prefix + "ttl", "v", "EX", Seconds(ttl)},
		{"SET", prefix + "ttl", "v", "PX", Milliseconds(ttl)},
		{"SETEX", prefix + "ttl", Seconds(ttl), "v"},
		{"PSETEX", prefix + "ttl", Milliseconds(ttl), "v"},
		{"EXPIRE", prefix + "ttl", Seconds(ttl)},
		{"PEXPIRE", prefix + "ttl", Milliseconds(ttl)},
		{"GETEX", prefix + "ttl", "EX", Seconds(ttl)},
		{"GETEX", prefix + "ttl", []any{"PX", Milliseconds(ttl)}},
	} {
		if err := conn.Exec(ctx, "SET", prefix+"ttl", "v"); err != nil {
			t.Fatal(err)
		}
		if err := conn.Exec(ctx, tc[0].(string), tc[1:]...); err != nil {
			t.Fatalf("%v: %v", tc, err)
		}
		if ms, err := conn.Int64(ctx, "PTTL", prefix+"ttl"); err != nil || ms > ttl.Milliseconds() || ms < ttl.Milliseconds()-5000 {
			t.Fatalf("%v: expect %v to live, got %dms, %v", tc, ttl, ms, err)
		}
	}
	// MSETEX, of Redis 8.4, takes its options after the keys and values
	// it counts, which may come in a map.
	for _, tc := range [][]any{
		{"MSETEX", 1, prefix + "ttl", "v", "EX", Seconds(ttl)},
		{"MSETEX", 1, map[string]string{prefix + "ttl": "v"}, "PX", Milliseconds(ttl)},
	} {
		if err := conn.Exec(ctx, "DEL", prefix+"ttl"); err != nil {
			t.Fatal(err)
		}
		if err := conn.Exec(ctx, tc[0].(string), tc[1:]...); errors.As(err, &re) && strings.Contains(string(re), "unknown command") {
			break
		} else if err != nil {
			t.Fatalf("%v: %v", tc, err)
		}
		if ms, err := conn.Int64(ctx, "PTTL", prefix+"ttl"); err != nil || ms > ttl.Milliseconds() || ms < ttl.Milliseconds()-5000 {
			t.Fatalf("%v: expect %v to live, got %dms, %v", tc, ttl, ms, err)
		}
	}
	if err := conn.Exec(ctx, "SET", prefix+"ttl", "v", "EX", Seconds(ttl)); err != nil {
		t.Fatal(err)
	}
	// What Redis would take for another time is not sent: a time.Duration
	// without its unit, the other unit, and a fraction of a second for an
	// expiry, which Redis rejects, as it does when it comes as a number.
	for _, arg := range []any{ttl, Milliseconds(ttl), Seconds(1500 * time.Millisecond), Duration{}} {
		if err := conn.Exec(ctx, "EXPIRE", prefix+"ttl", arg); !errors.Is(err, ErrInvalidArgType) || conn.Err() != nil {
			t.Fatalf("EXPIRE %v: expect ErrInvalidArgType, got %v, conn error %v", arg, err, conn.Err())
		}
	}
	if err := conn.Exec(ctx, "EXPIRE", prefix+"ttl", 1.5); !errors.As(err, &re) {
		t.Fatalf("expect a RedisError for 1.5 seconds, got %v", err)
	}
	// Nor is a duration sent for the time of day that Redis would take it
	// for, which is long past, or in a map, where its option is anywhere.
	for _, tc := range [][]any{
		{"EXPIREAT", prefix + "ttl", Seconds(ttl)},
		{"SET", prefix + "ttl", "v", "EXAT", Seconds(ttl)},
		{"GETEX", prefix + "ttl", "PXAT", Milliseconds(ttl)},
		{"MSETEX", 1, prefix + "ttl", "v", "PX", Seconds(ttl)},
		{"SET", prefix + "ttl", "v", map[string]any{"EX": Milliseconds(ttl)}},
		{"SET", prefix + "ttl", "v", map[string]string{"IFEQ": "v"}, "PX", Seconds(ttl)},
		{"INCREX", prefix + "ttl", "PX", Seconds(ttl)},
		{"RESTORE", prefix + "ttl", Milliseconds(ttl), "dump", "REPLACE", "ABSTTL"},
		{"RESTORE", prefix + "ttl", Milliseconds(ttl), "dump", "REPLACE", "IDLETIME", Milliseconds(ttl)},
	} {
		if err := conn.Exec(ctx, tc[0].(string), tc[1:]...); !errors.Is(err, ErrInvalidArgType) {
			t.Fatalf("%v: expect ErrInvalidArgType, got %v", tc, err)
		}
	}
	if ms, err := conn.Int64(ctx, "PTTL", prefix+"ttl"); err != nil || ms < ttl.Milliseconds()-5000 {
		t.Fatalf("expect the expiry to be as it was, got %dms, %v", ms, err)
	}
	// RESTORE takes its ttl in milliseconds, and IDLETIME in seconds.
	dump, err := conn.Bytes(ctx, "DUMP", prefix+"ttl")
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Exec(ctx, "RESTORE", prefix+"ttl", Milliseconds(ttl), dump, "REPLACE", "IDLETIME", Seconds(90*time.Second)); err != nil {
		t.Fatal(err)
	}
	if idle, err := conn.Int64(ctx, "OBJECT", "IDLETIME", prefix+"ttl"); err != nil || idle < 90 || idle > 95 {
		t.Fatalf("expect 90s idle, got %ds, %v", idle, err)
	}
	if ms, err := conn.Int64(ctx, "PTTL", prefix+"ttl"); err != nil || ms > ttl.Milliseconds() || ms < ttl.Milliseconds()-5000 {
		t.Fatalf("expect %v to live, got %dms, %v", ttl, ms, err)
	}
	// A float that is a whole number is sent as one, however large.
	month := 30 * 24 * time.Hour
	if err := conn.Exec(ctx, "EXPIRE", prefix+"ttl", month.Seconds()); err != nil {
		t.Fatal(err)
	}
	if sec, err := conn.Int64(ctx, "TTL", prefix+"ttl"); err != nil || sec > 2592000 || sec < 2592000-5 {
		t.Fatalf("expect a month to live, got %ds, %v", sec, err)
	}
	// The other time arguments this package checks are where it takes them
	// to be, and in the unit it takes them to be in.
	_ = conn.Exec(ctx, "DEL", prefix+"httl", prefix+"claim")
	if err := conn.Exec(ctx, "HSET", prefix+"httl", "f", "v"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range [][]any{
		{"HEXPIRE", prefix + "httl", Seconds(ttl), "FIELDS", 1, "f"},
		{"HPEXPIRE", prefix + "httl", Milliseconds(ttl), "FIELDS", 1, "f"},
		{"HSETEX", prefix + "httl", "EX", Seconds(ttl), "FIELDS", 1, "f", "v"},
		{"HSETEX", prefix + "httl", "PX", Milliseconds(ttl), "FIELDS", 1, "f", "v"},
		{"HGETEX", prefix + "httl", "EX", Seconds(ttl), "FIELDS", 1, "f"},
		{"HGETEX", prefix + "httl", "PX", Milliseconds(ttl), "FIELDS", 1, "f"},
		// Which may come after the fields.
		{"HSETEX", prefix + "httl", "FIELDS", 1, "f", "v", "EX", Seconds(ttl)},
		{"HGETEX", prefix + "httl", "FIELDS", 1, "f", "PX", Milliseconds(ttl)},
	} {
		if err := conn.Exec(ctx, "HPERSIST", prefix+"httl", "FIELDS", 1, "f"); err != nil {
			t.Fatal(err)
		}
		if err := conn.Exec(ctx, tc[0].(string), tc[1:]...); err != nil {
			t.Fatalf("%v: %v", tc, err)
		}
		var left []int64
		if err := conn.Scan(ctx, Cmd("HPTTL", prefix+"httl", "FIELDS", 1, "f"), &left); err != nil || len(left) != 1 ||
			left[0] > ttl.Milliseconds() || left[0] < ttl.Milliseconds()-5000 {
			t.Fatalf("%v: expect %v to live, got %vms, %v", tc, ttl, left, err)
		}
	}
	if err := conn.Exec(ctx, "XGROUP", "CREATE", prefix+"claim", "g", "$", "MKSTREAM"); err != nil {
		t.Fatal(err)
	}
	id, err := conn.String(ctx, "XADD", prefix+"claim", "*", "f", "v")
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Exec(ctx, "XREADGROUP", "GROUP", "g", "c1", "STREAMS", prefix+"claim", ">"); err != nil {
		t.Fatal(err)
	}
	// Idle for less than an hour, the entry is not claimed.
	if err := conn.WithReply(ctx, Cmd("XCLAIM", prefix+"claim", "g", "c2", Milliseconds(time.Hour), id), func(r *Reply) error {
		if a, err := r.Array(); err != nil || len(a) != 0 {
			t.Errorf("XCLAIM: expect nothing idle for an hour, got %d, %v", len(a), err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := conn.WithReply(ctx, Cmd("XAUTOCLAIM", prefix+"claim", "g", "c2", Milliseconds(time.Hour), "0"), func(r *Reply) error {
		a, err := r.Array() // the cursor, the entries claimed, and those deleted
		if err != nil || len(a) < 2 {
			return fmt.Errorf("XAUTOCLAIM: got %d, %v", len(a), err)
		}
		if claimed, err := a[1].Array(); err != nil || len(claimed) != 0 {
			t.Errorf("XAUTOCLAIM: expect nothing idle for an hour, got %d, %v", len(claimed), err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// IDLE is in milliseconds too: claimed as idle for an hour, the entry
	// has been pending for more than half of one.
	if err := conn.Exec(ctx, "XCLAIM", prefix+"claim", "g", "c2", Milliseconds(time.Hour), id, "IDLE", Seconds(time.Hour)); !errors.Is(err, ErrInvalidArgType) {
		t.Fatalf("XCLAIM IDLE in seconds: got %v", err)
	}
	if ids, err := conn.Strings(ctx, "XCLAIM", prefix+"claim", "g", "c2", Milliseconds(0), id, "IDLE", Milliseconds(time.Hour), "JUSTID"); err != nil || len(ids) != 1 {
		t.Fatalf("XCLAIM IDLE: got %v, %v", ids, err)
	}
	for idle, want := range map[time.Duration]int{30 * time.Minute: 1, 2 * time.Hour: 0} {
		if err := conn.WithReply(ctx, Cmd("XPENDING", prefix+"claim", "g", "IDLE", Milliseconds(idle), "-", "+", 10), func(r *Reply) error {
			if a, err := r.Array(); err != nil || len(a) != want {
				t.Errorf("XPENDING IDLE %v: expect %d pending, got %d, %v", idle, want, len(a), err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	_ = conn.Exec(ctx, "DEL", prefix+"httl", prefix+"claim")

	// A SET that did not set replies nil, which is an error for Exec and
	// false for OK. A script that returns nothing did what it does.
	_ = conn.Exec(ctx, "DEL", prefix+"lock")
	if err := conn.Exec(ctx, "SET", prefix+"lock", "a", "NX"); err != nil {
		t.Fatal(err)
	}
	if err := conn.Exec(ctx, "SET", prefix+"lock", "b", "NX"); err != ErrNil {
		t.Fatalf("SET NX of a key that is set: got %v", err)
	}
	if ok, err := conn.OK(ctx, "SET", prefix+"lock", "b", "NX"); ok || err != nil {
		t.Fatalf("SET NX of a key that is set: got %v, %v", ok, err)
	}
	if err := conn.Exec(ctx, "EVAL", "redis.call('SET', KEYS[1], ARGV[1])", 1, prefix+"lock", "c"); err != nil {
		t.Fatal(err)
	}
	if v, err := conn.String(ctx, "GETDEL", prefix+"lock"); err != nil || v != "c" {
		t.Fatalf("got %q, %v", v, err)
	}
	// ZADD takes a score before its member, which is not how a map goes.
	if err := conn.Exec(ctx, "ZADD", prefix+"zset", map[string]float64{"10": 20}); !errors.Is(err, ErrInvalidArgType) {
		t.Fatalf("ZADD of a map: got %v", err)
	}
	// This package reads RESP2 alone, which HELLO may ask about.
	if err := conn.Exec(ctx, "HELLO", 3); !errors.Is(err, ErrInvalidArgType) {
		t.Fatalf("HELLO 3: got %v", err)
	}
	if err := conn.Exec(ctx, "HELLO", 2); err != nil {
		t.Fatal(err)
	}

	// Pairs in the order of the reply.
	if err := conn.Exec(ctx, "ZADD", prefix+"zset", 2.0, "b", 1.0, "a"); err != nil {
		t.Fatal(err)
	}
	var zms []ZMember
	if err := conn.Scan(ctx, Cmd("ZRANGE", prefix+"zset", 0, -1, "WITHSCORES"), &zms); err != nil ||
		len(zms) != 2 || zms[0] != (ZMember{"a", 1}) || zms[1] != (ZMember{"b", 2}) {
		t.Fatal(zms, err)
	}
	var fvs []FieldValue
	if err := conn.Scan(ctx, Cmd("HGETALL", prefix+"hash"), &fvs); err != nil || len(fvs) != 2 {
		t.Fatal(fvs, err)
	}
	for _, fv := range fvs {
		if fv != (FieldValue{"a", "1"}) && fv != (FieldValue{"b", "2"}) {
			t.Fatalf("unexpected pair %+v", fv)
		}
	}
	if _, err := conn.Int64(ctx, "GET", prefix+"hash"); !errors.As(err, &re) || re.Code() != "WRONGTYPE" {
		t.Fatalf("expect WRONGTYPE, got %v", err)
	}

	// A blocking command outlasts the read timeout by its own timeout.
	short, err := Dial(ctx, "127.0.0.1:6379", WithReadTimeout(50*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	defer short.Close()
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	start := time.Now()
	if _, err := short.Strings(dctx, "BLPOP", prefix+"queue", Seconds(300*time.Millisecond)); err != ErrNil || time.Since(start) < 200*time.Millisecond {
		t.Fatalf("BLPOP: got %v after %v", err, time.Since(start))
	}
	// Redis answers up to a tick late, 100ms by default: in step with the
	// ticks after the first reply, that is how late the next ones are.
	for range 3 {
		if _, err := short.Strings(dctx, "BLPOP", prefix+"queue", "0.01"); err != ErrNil {
			t.Fatalf("BLPOP: got %v", err)
		}
	}
	// A MULTI that Redis rejected begins no transaction: what follows it
	// blocks.
	if err := short.Exec(ctx, "MULTI", "now"); !errors.As(err, &re) {
		t.Fatalf("expect MULTI with an argument to fail, got %v", err)
	}
	if _, err := short.Strings(dctx, "BLPOP", prefix+"queue", "0.01"); err != ErrNil {
		t.Fatalf("BLPOP after a rejected MULTI: got %v", err)
	}
	// RESET ends a transaction, for the Conn too: a Tx may follow.
	for _, cmd := range []string{"MULTI", "RESET"} {
		if err := short.Exec(ctx, cmd); err != nil {
			t.Fatal(err)
		}
	}
	if err := short.Tx(ctx, func(tx *Tx) error { tx.Send("PING"); return nil }); err != nil {
		t.Fatalf("Tx after RESET: got %v", err)
	}
	start = time.Now()
	if err := short.Exec(ctx, "XREAD", "BLOCK", Milliseconds(300*time.Millisecond), "STREAMS", prefix+"stream", "$"); err != ErrNil || time.Since(start) < 200*time.Millisecond {
		t.Fatalf("XREAD: got %v after %v", err, time.Since(start))
	}
	if err := short.Exec(ctx, "PING"); err != nil {
		t.Fatal(err)
	}
	// Canceling the context ends one that blocks forever.
	cctx, ccancel := context.WithCancel(ctx)
	time.AfterFunc(100*time.Millisecond, ccancel)
	if _, err := short.Strings(cctx, "BLPOP", prefix+"queue", 0); err != context.Canceled || short.Err() == nil {
		t.Fatalf("BLPOP 0: got %v, conn error %v", err, short.Err())
	}

	// Pub/Sub: a message published once Subscribe returned is received.
	cli, err := Open("127.0.0.1:6379")
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	sub, err := cli.Subscribe(dctx, prefix+"ch1", prefix+"ch2")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if n, err := conn.Int64(ctx, "PUBLISH", prefix+"ch2", "hello"); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if msg, err := sub.Receive(ctx); err != nil || msg != (Message{Channel: prefix + "ch2", Payload: "hello"}) {
		t.Fatalf("got %+v %v", msg, err)
	}
	// A Receive that times out leaves the Subscription good.
	rctx, rcancel := context.WithTimeout(ctx, 50*time.Millisecond)
	if _, err := sub.Receive(rctx); err != context.DeadlineExceeded {
		t.Fatalf("expect context.DeadlineExceeded, got %v", err)
	}
	rcancel()
	psub, err := cli.PSubscribe(dctx, prefix+"ch*")
	if err != nil {
		t.Fatal(err)
	}
	defer psub.Close()
	if n, err := conn.Int64(ctx, "PUBLISH", prefix+"ch1", "world"); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	if msg, err := psub.Receive(ctx); err != nil || msg != (Message{Channel: prefix + "ch1", Pattern: prefix + "ch*", Payload: "world"}) {
		t.Fatalf("got %+v %v", msg, err)
	}
	if msg, err := sub.Receive(ctx); err != nil || msg != (Message{Channel: prefix + "ch1", Payload: "world"}) {
		t.Fatalf("got %+v %v", msg, err)
	}
	if st := cli.Stats(); st.Open != 0 || st.Dials != 0 {
		t.Fatalf("a Subscription takes no pooled conn, got %+v", st)
	}

	// A command that changes its connection is refused by a call that runs
	// one command, and works on a connection held for more: db 1 is that of
	// the callback alone.
	if err := cli.Exec(ctx, "SELECT", 1); !errors.Is(err, ErrSessionCommand) {
		t.Fatalf("SELECT on a Client: expect ErrSessionCommand, got %v", err)
	}
	inDB1 := func(fn func(conn *Conn) error) error {
		return cli.WithConn(ctx, func(conn *Conn) error {
			if err := conn.Exec(ctx, "SELECT", 1); err != nil {
				return err
			}
			return fn(conn)
		})
	}
	if err := inDB1(func(conn *Conn) error { return conn.Exec(ctx, "SET", prefix+"db1", "v", "EX", Seconds(time.Minute)) }); err != nil {
		t.Fatal(err)
	}
	if n, err := cli.Int64(ctx, "EXISTS", prefix+"db1"); err != nil || n != 0 {
		t.Fatalf("expect the key of db 1 not to be in db 0, got %d, %v", n, err)
	}
	if err := inDB1(func(conn *Conn) error {
		if n, err := conn.Int64(ctx, "DEL", prefix+"db1"); err != nil || n != 1 {
			return fmt.Errorf("expect the key in db 1, got %d, %v", n, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := cli.Exec(ctx, "CLIENT", "SETNAME", "x"); !errors.Is(err, ErrSessionCommand) {
		t.Fatalf("CLIENT SETNAME on a Client: expect ErrSessionCommand, got %v", err)
	}
	if id, err := cli.Int64(ctx, "CLIENT", "ID"); err != nil || id <= 0 {
		t.Fatalf("CLIENT ID: got %d, %v", id, err)
	}
	// A refused command leaves its connection in the pool, where CLIENT
	// KILL does not leave the one it runs on, which it may have killed.
	if err := cli.Exec(ctx, "HELLO"); err != nil {
		t.Fatal(err)
	}
	dials := cli.Stats().Dials
	cid, err := cli.Int64(ctx, "CLIENT", "ID")
	if err != nil || cid <= 0 || cli.Stats().Dials != dials {
		t.Fatalf("CLIENT ID: got %d, %v, %+v", cid, err, cli.Stats())
	}
	if err := cli.Exec(ctx, "CLIENT", "KILL", "ID", cid, "SKIPME", "no"); err != nil {
		t.Fatal(err)
	}
	if next, err := cli.Int64(ctx, "CLIENT", "ID"); err != nil || next == cid {
		t.Fatalf("after CLIENT KILL: got %d, %v", next, err)
	}
	// What the callback of WithConn only sent is sent, and answered.
	if err := cli.WithConn(ctx, func(conn *Conn) error { return conn.Send(ctx, "SET", prefix+"ttl", "sent", "EX", Seconds(time.Minute)) }); err != nil {
		t.Fatal(err)
	}
	err = cli.WithConn(ctx, func(conn *Conn) error {
		child, cancel := context.WithCancel(ctx)
		defer cancel()
		pipe, err := conn.Pipeline(child)
		if err != nil {
			return err
		}
		pipe.Send("SET", prefix+"ttl", "canceled")
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled pipeline: %v", err)
	}
	if v, err := cli.String(ctx, "GET", prefix+"ttl"); err != nil || v != "sent" {
		t.Fatalf("after canceled pipeline: got %q, %v", v, err)
	}
	for _, read := range []bool{false, true} {
		err := cli.WithConn(ctx, func(conn *Conn) error {
			if err := conn.Send(ctx, "SET", prefix+"ttl", "subscribed"); err != nil {
				return err
			}
			if err := conn.Send(ctx, "SUBSCRIBE", prefix+"ch1"); err != nil {
				return err
			}
			if read {
				for range 2 {
					if err := conn.RecvReply(ctx, func(*Reply) error { return nil }); err != nil {
						return err
					}
				}
			}
			return nil
		})
		want := "sent"
		if read {
			want = "subscribed"
		}
		if read && err != nil || !read && !errors.Is(err, ErrPending) {
			t.Fatalf("SET and SUBSCRIBE, read=%v: %v", read, err)
		}
		if got, err := cli.String(ctx, "GET", prefix+"ttl"); err != nil || got != want {
			t.Fatalf("SET and SUBSCRIBE, read=%v: GET = %q, %v; want %q", read, got, err, want)
		}
	}
	// A transaction sent by hand: a command that fails in it is the error
	// of whatever discards the reply of its EXEC.
	wrongType := func(err error) bool {
		var re RedisError
		return errors.As(err, &re) && strings.HasPrefix(string(re), "ERR value is not an integer")
	}
	tx := [][]any{{"MULTI"}, {"SET", prefix + "ttl", "text"}, {"INCR", prefix + "ttl"}, {"EXEC"}}
	if err := cli.WithConn(ctx, func(conn *Conn) error {
		for _, cmd := range tx {
			if err := conn.Send(ctx, cmd[0].(string), cmd[1:]...); err != nil {
				return err
			}
		}
		return nil
	}); !wrongType(err) {
		t.Fatalf("WithConn: expect the error of INCR, got %v", err)
	}
	if err := cli.Pipeline(ctx, func(p *Pipeline) error {
		for _, cmd := range tx {
			p.Send(cmd[0].(string), cmd[1:]...)
		}
		return nil
	}); !wrongType(err) {
		t.Fatalf("Pipeline: expect the error of INCR, got %v", err)
	}
	if err := cli.WithConn(ctx, func(conn *Conn) error {
		for _, cmd := range tx[:3] {
			if err := conn.Exec(ctx, cmd[0].(string), cmd[1:]...); err != nil {
				return err
			}
		}
		return conn.Exec(ctx, "EXEC")
	}); !wrongType(err) {
		t.Fatalf("Exec: expect the error of INCR, got %v", err)
	}
	// One that no EXEC follows did not run, in a Pipeline too.
	_ = conn.Exec(ctx, "DEL", prefix+"ttl")
	if err := cli.Pipeline(ctx, func(p *Pipeline) error {
		p.Send("MULTI")
		p.Send("SET", prefix+"ttl", "open")
		return nil
	}); err != errTxOpen {
		t.Fatalf("MULTI without EXEC: got %v", err)
	}
	// After WATCH, only the reply of EXEC says whether it ran, and here it
	// would not have: left unread, it is not sent, whatever follows it.
	err = cli.Watch(ctx, []string{prefix + "ttl"}, func(wc *Conn) error {
		if err := conn.Exec(ctx, "SET", prefix+"ttl", "changed"); err != nil {
			return err
		}
		for _, cmd := range [][]any{{"MULTI"}, {"SET", prefix + "ttl", "watched"}, {"EXEC"}, {"UNWATCH"}} {
			if err := wc.Send(ctx, cmd[0].(string), cmd[1:]...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != errTxUnread {
		t.Fatalf("a watched transaction left unread: got %v", err)
	}
	if v, err := cli.String(ctx, "GET", prefix+"ttl"); err != nil || v != "changed" {
		t.Fatalf("got %q, %v", v, err)
	}

	if err := conn.Exec(ctx, "SET", prefix+"num", 0); err != nil {
		t.Fatal(err)
	}
	err = cli.Watch(ctx, []string{prefix + "num"}, func(watched *Conn) error {
		pipe, err := watched.Pipeline(ctx)
		if err != nil {
			return err
		}
		pipe.Send("MULTI")
		pipe.Send("INCRBY", prefix+"num", float64(1<<60))
		pipe.Send("EXEC")
		pipe.Send("UNWATCH")
		if err := pipe.Skip(2); err != nil {
			return err
		}
		var result []int64
		if err := pipe.RecvScan(&result); err != nil {
			return err
		}
		if len(result) != 1 || result[0] != 1<<60 {
			return fmt.Errorf("EXEC returned %v", result)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("EXEC read, UNWATCH pending: %v", err)
	}
	if n, err := cli.Int64(ctx, "GET", prefix+"num"); err != nil || n != 1<<60 {
		t.Fatalf("after INCRBY: got %d, %v; want %d", n, err, int64(1<<60))
	}
	if err := cli.Exec(ctx, "SET", prefix+"ttl", math.Copysign(0, -1)); err != nil {
		t.Fatal(err)
	}
	if zero, err := conn.Float64(ctx, "GET", prefix+"ttl"); err != nil || zero != 0 || !math.Signbit(zero) {
		t.Fatalf("GET negative zero: %v, %v", zero, err)
	}
	if err := cli.Exec(ctx, "INCREX", prefix+"num", "PX", Milliseconds(ttl)); err == nil {
		if ms, err := conn.Int64(ctx, "PTTL", prefix+"num"); err != nil || ms > ttl.Milliseconds() || ms < ttl.Milliseconds()-5000 {
			t.Fatalf("INCREX: got TTL %dms, %v; want %v", ms, err, ttl)
		}
	} else if !errors.As(err, &re) || !strings.Contains(string(re), "unknown command") {
		t.Fatal(err)
	}

	_ = conn.Exec(ctx, "DEL", prefix+"ok", prefix+"num", prefix+"hash", prefix+"scan1", prefix+"scan2", prefix+"zset", prefix+"ttl")
}

type FakeConn struct {
	reply  []byte
	r      int
	closed bool
}

func (c *FakeConn) Read(b []byte) (int, error) {
	if c.closed {
		return 0, ErrClosed
	}
	if len(c.reply) == 0 {
		return 0, io.EOF
	}
	if c.r >= len(c.reply) {
		c.r = 0
	}
	n := copy(b, c.reply[c.r:])
	c.r += n
	return n, nil
}

type noaddr struct{}

func (noaddr) Network() string { return "noaddr" }
func (noaddr) String() string  { return "noaddr" }

func (c *FakeConn) Write(b []byte) (int, error)      { return len(b), nil }
func (c *FakeConn) Close() error                     { c.closed = true; return nil }
func (c *FakeConn) LocalAddr() net.Addr              { return noaddr{} }
func (c *FakeConn) RemoteAddr() net.Addr             { return noaddr{} }
func (c *FakeConn) SetDeadline(time.Time) error      { return nil }
func (c *FakeConn) SetReadDeadline(time.Time) error  { return nil }
func (c *FakeConn) SetWriteDeadline(time.Time) error { return nil }

type failConn struct{ FakeConn }

func (c *failConn) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func TestFlushErrorIsFatalAndCloseIdempotent(t *testing.T) {
	ctx := context.Background()
	c, _ := NewConn(&failConn{}, WithReadTimeout(0), WithWriteTimeout(0))
	if err := c.Send(ctx, "PING"); err != nil {
		t.Fatal(err)
	}
	err := c.Flush(ctx)
	if err == nil || err.Error() != "write failed" {
		t.Fatal(err)
	}
	if c.Err() != err || !c.closed {
		t.Fatalf("Flush error not recorded: err=%v closed=%v", c.Err(), c.closed)
	}
	// The calls after it did not fail to write: they get ErrClosed, and the
	// error that closed c as the reason.
	const want = "redisgo: closed by an earlier error: write failed"
	for name, call := range map[string]func() error{
		"Send":   func() error { return c.Send(ctx, "PING") },
		"Flush":  func() error { return c.Flush(ctx) },
		"Exec":   func() error { return c.Exec(ctx, "PING") },
		"String": func() error { _, err := c.String(ctx, "GET", "k"); return err },
		"Tx":     func() error { return c.Tx(ctx, func(*Tx) error { return nil }) },
		"Pipeline": func() error {
			_, err := c.Pipeline(ctx)
			return err
		},
		"RecvReply": func() error { return c.RecvReply(ctx, func(*Reply) error { return nil }) },
	} {
		if err := call(); !errors.Is(err, ErrClosed) || err == c.Err() || err.Error() != want {
			t.Fatalf("%s: got %v, want %q", name, err, want)
		}
	}
	// Idempotent Close returns nil even after fatal error.
	if err := c.Close(); err != nil {
		t.Fatalf("expect nil from Close on already-closed conn, got %v", err)
	}
}

func TestCloseDoesNotFlush(t *testing.T) {
	ctx := context.Background()
	sink := new(bytes.Buffer)
	fc := &FakeConn{}
	c, _ := NewConn(fc, WithReadTimeout(0), WithWriteTimeout(0))
	c.bw.Reset(sink)
	if err := c.Send(ctx, "DEL", "important"); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if sink.Len() != 0 {
		t.Fatalf("Close MUST NOT flush buffered commands: wrote %q", sink.String())
	}
	if !fc.closed {
		t.Fatal("Close did not close underlying net.Conn")
	}
	// Second Close is a no-op returning nil.
	if err := c.Close(); err != nil {
		t.Fatalf("second Close expect nil, got %v", err)
	}
	if err := c.Send(ctx, "PING"); err != ErrClosed {
		t.Fatalf("Send after Close expect ErrClosed, got %v", err)
	}
	if c.NetConn() != fc {
		t.Fatal("NetConn mismatch")
	}
	var nilConn *Conn
	if nilConn.NetConn() != nil || nilConn.Close() != nil || nilConn.Err() != ErrClosed {
		t.Fatal("nil Conn behavior mismatch")
	}
}

func TestConnPendingRejectsSyncCommands(t *testing.T) {
	ctx := context.Background()
	c := newTestConn("+OK\r\n+PONG\r\n", 0)
	if err := c.Send(ctx, "PING"); err != nil {
		t.Fatal(err)
	}
	if err := c.Exec(ctx, "PING"); err != ErrPending {
		t.Fatalf("Exec with c.pd>0 expect ErrPending, got %v", err)
	}
	if _, err := c.String(ctx, "PING"); err != ErrPending {
		t.Fatalf("String with c.pd>0 expect ErrPending, got %v", err)
	}
	if err := c.Tx(ctx, func(tx *Tx) error { return nil }); err != ErrPending {
		t.Fatalf("Tx with c.pd>0 expect ErrPending, got %v", err)
	}
	// Reading the pending reply via RecvReply restores sync usage.
	if err := c.RecvReply(ctx, func(r *Reply) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if s, err := c.String(ctx, "PING"); err != nil || s != "PONG" {
		t.Fatalf("after draining pending: %q %v", s, err)
	}
}

func TestConnRecvReplyContextCancel(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	c, err := NewConn(client, WithReadTimeout(0), WithWriteTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	err = c.RecvReply(ctx, func(r *Reply) error {
		t.Fatal("should not invoke callback on canceled read")
		return nil
	})
	if err != context.Canceled {
		t.Fatalf("expect context.Canceled, got %v", err)
	}
}

func TestConnExecNilAndAppendBytesNoAlloc(t *testing.T) {
	ctx := context.Background()
	// A nil reply ($-1 / *-1) is how Redis says that a command did nothing,
	// such as a SET with NX: Exec and Run return ErrNil for it, as every
	// getter does, so that no error means it did.
	cNil := newTestConn("$-1\r\n*-1\r\n$-1\r\n*-1\r\n", 0)
	if err := cNil.Exec(ctx, "SET", "k", "v", "NX"); err != ErrNil {
		t.Fatalf("Exec on $-1: got %v", err)
	}
	if err := cNil.Exec(ctx, "BLPOP", "q", 1); err != ErrNil {
		t.Fatalf("Exec on *-1: got %v", err)
	}
	if err := cNil.Run(ctx, Cmd("SET", "k", "v", "XX")); err != ErrNil {
		t.Fatalf("Run on $-1: got %v", err)
	}
	if err := cNil.Run(ctx, Cmd("BRPOP", "q", 1)); err != ErrNil || cNil.Err() != nil {
		t.Fatalf("Run on *-1: got %v, conn error %v", err, cNil.Err())
	}
	// But not for a script, which replies nil when it returns nothing.
	cNil = newTestConn(strings.Repeat("$-1\r\n", 8), 0)
	for _, name := range []string{"EVAL", "evalsha", "EVAL_RO", "EVALSHA_RO", "FCALL", "FCALL_RO"} {
		if err := cNil.Exec(ctx, name, "f", 0); err != nil {
			t.Fatalf("Exec %s on $-1: got %v", name, err)
		}
	}
	if err := cNil.Run(ctx, Cmd("EVAL", "redis.call('PING')", 0)); err != nil {
		t.Fatalf("Run EVAL on $-1: got %v", err)
	}
	if err := cNil.Run(ctx, NewScript("redis.call('PING')").Cmd(nil)); err != nil {
		t.Fatalf("Run Script on $-1: got %v", err)
	}

	// AppendBytes achieves 0 allocs with reused dst.
	c, _ := NewConn(&FakeConn{reply: []byte(tstr("hello-world"))}, WithReadTimeout(0), WithWriteTimeout(0))
	dst := make([]byte, 0, 32)
	allocs := testing.AllocsPerRun(200, func() {
		var err error
		dst, err = c.AppendBytes(ctx, dst[:0], "GET", "k")
		if err != nil || string(dst) != "hello-world" {
			t.Fatal(string(dst), err)
		}
	})
	if allocs != 0 {
		t.Fatalf("AppendBytes reused dst expect 0 allocs, got %v", allocs)
	}

	// Bytes returns safe independent copy (mutating does not corrupt subsequent reads).
	b1, err := c.Bytes(ctx, "GET", "k")
	if err != nil || string(b1) != "hello-world" {
		t.Fatal(string(b1), err)
	}
	b1[0] = 'X'
	b2, err := c.Bytes(ctx, "GET", "k")
	if err != nil || string(b2) != "hello-world" {
		t.Fatalf("Bytes aliased buffer: b2=%q", b2)
	}
}

func TestConnScanIteratorsAndOptions(t *testing.T) {
	ctx := context.Background()
	// ScanKeys with Match, Count, Type.
	sc := &scriptedConn{chunkConn: chunkConn{data: []byte(
		tcmd(tstr("10"), tcmd(tstr("k1"), tstr("k2"))) +
			tcmd(tstr("0"), tcmd(tstr("k3"))),
	)}}
	c, _ := NewConn(sc, WithReadTimeout(0), WithWriteTimeout(0))
	var keys []string
	for k, err := range c.ScanKeys(ctx, WithMatch("k*"), WithCount(50), WithType("string")) {
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	if len(keys) != 3 || keys[0] != "k1" || keys[2] != "k3" {
		t.Fatalf("ScanKeys got %v", keys)
	}
	if !strings.Contains(sc.written.String(), tstr("TYPE")+tstr("string")) {
		t.Fatalf("ScanKeys did not send TYPE: %q", sc.written.String())
	}

	// SScan, HScan, ZScan.
	cS := newTestConn(tcmd(tstr("0"), tcmd(tstr("m1"), tstr("m2"))), 0)
	var members []string
	for m, err := range cS.SScan(ctx, "myset", WithMatch("m*")) {
		if err != nil {
			t.Fatal(err)
		}
		members = append(members, m)
	}
	if len(members) != 2 || members[1] != "m2" {
		t.Fatalf("SScan got %v", members)
	}
	// WithType rejected on SScan/HScan/ZScan, and a negative count anywhere.
	for _, err := range cS.SScan(ctx, "myset", WithType("set")) {
		if !errors.Is(err, ErrInvalidArgType) {
			t.Fatalf("expect ErrInvalidArgType when WithType is passed to SScan, got %v", err)
		}
	}
	for _, err := range cS.ScanKeys(ctx, WithCount(-1)) {
		if !errors.Is(err, ErrInvalidArgType) {
			t.Fatalf("expect ErrInvalidArgType for a negative count, got %v", err)
		}
	}

	cH := newTestConn(tcmd(tstr("0"), tcmd(tstr("f1"), tstr("v1"), tstr("f2"), tstr("v2"))), 0)
	var fvs []FieldValue
	for fv, err := range cH.HScan(ctx, "myhash", WithCount(10)) {
		if err != nil {
			t.Fatal(err)
		}
		fvs = append(fvs, fv)
	}
	if len(fvs) != 2 || fvs[0] != (FieldValue{"f1", "v1"}) || fvs[1] != (FieldValue{"f2", "v2"}) {
		t.Fatalf("HScan got %+v", fvs)
	}

	cZ := newTestConn(tcmd(tstr("0"), tcmd(tstr("u1"), tstr("1.5"), tstr("u2"), tstr("-2.25"))), 0)
	var zms []ZMember
	for zm, err := range cZ.ZScan(ctx, "myzset") {
		if err != nil {
			t.Fatal(err)
		}
		zms = append(zms, zm)
	}
	if len(zms) != 2 || zms[0] != (ZMember{"u1", 1.5}) || zms[1] != (ZMember{"u2", -2.25}) {
		t.Fatalf("ZScan got %+v", zms)
	}
}

type deadlineConn struct {
	chunkConn
	rd, wd int
}

func (c *deadlineConn) SetReadDeadline(time.Time) error  { c.rd++; return nil }
func (c *deadlineConn) SetWriteDeadline(time.Time) error { c.wd++; return nil }

func TestDeadlinesOnlyWhenTouchingNetwork(t *testing.T) {
	ctx := context.Background()
	dc := &deadlineConn{chunkConn: chunkConn{data: []byte(strings.Repeat("+OK\r\n", 10))}}
	c, _ := NewConn(dc, WithReadTimeout(time.Second), WithWriteTimeout(time.Second))
	for range 10 {
		if err := c.Send(ctx, "SET", "k", "v"); err != nil {
			t.Fatal(err)
		}
	}
	if dc.wd != 0 {
		t.Fatalf("expect no write deadline while buffering, got %d", dc.wd)
	}
	for range 10 {
		if err := c.RecvReply(ctx, func(r *Reply) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if dc.wd != 1 || dc.rd != 1 {
		t.Fatalf("expect 1 write and 1 read deadline, got %d and %d", dc.wd, dc.rd)
	}

	dc2 := &deadlineConn{chunkConn: chunkConn{data: []byte(strings.Repeat("+OK\r\n", 10)), chunk: 5}}
	c2, _ := NewConn(dc2, WithReadTimeout(time.Second), WithWriteTimeout(time.Second))
	for range 10 {
		if err := c2.Exec(ctx, "SET", "k", "v"); err != nil {
			t.Fatal(err)
		}
	}
	if dc2.rd != 10 {
		t.Fatalf("expect 10 read deadlines, got %d", dc2.rd)
	}
}

func TestSessionStateTrackingAndNthArgSync(t *testing.T) {
	ctx := context.Background()
	// Push mode rejects sync commands with ErrPushMode.
	c := newTestConn("+OK\r\n", 0)
	if err := c.Exec(ctx, "SUBSCRIBE", "ch"); err != ErrPushMode {
		t.Fatalf("expect ErrPushMode, got %v", err)
	}
	// CLIENT REPLY OFF rejected with ErrClientReply.
	if err := c.Exec(ctx, "CLIENT", "REPLY", "OFF"); err != ErrClientReply {
		t.Fatalf("expect ErrClientReply, got %v", err)
	}
	// CLIENT REPLY ON allowed and does not mark stateChanged.
	if err := c.Exec(ctx, "CLIENT", "REPLY", "ON"); err != nil || c.state != 0 {
		t.Fatalf("CLIENT REPLY ON: err=%v state=%d", err, c.state)
	}
	// nthArgAt correctly counts new slice/map arg types.
	if sub, ok := nthArg([]any{[]bool{true}, "REPLY", "OFF"}, 1); !ok || sub != "REPLY" {
		t.Fatalf("nthArg after []bool: %q %v", sub, ok)
	}
	if sub, ok := nthArg([]any{map[string]int64{"a": 1}, "DEBUG"}, 2); !ok || sub != "DEBUG" {
		t.Fatalf("nthArg after map[string]int64: %q %v", sub, ok)
	}
}

type cancelBeforeArmConn struct {
	net.Conn
	once      sync.Once
	cancel    context.CancelFunc
	cancelSet chan struct{}
}

func (c *cancelBeforeArmConn) SetReadDeadline(t time.Time) error {
	if t.Equal(time.Unix(1, 0)) {
		err := c.Conn.SetReadDeadline(t)
		select {
		case <-c.cancelSet:
		default:
			close(c.cancelSet)
		}
		return err
	}
	c.once.Do(func() {
		// Force context.AfterFunc to run SetReadDeadline(time.Unix(1, 0))
		// BEFORE arm() applies the normal future read timeout.
		c.cancel()
		<-c.cancelSet
	})
	return c.Conn.SetReadDeadline(t)
}

func TestRecvReplyCancelBeforeArm(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	go io.Copy(io.Discard, server)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hc := &cancelBeforeArmConn{
		Conn:      client,
		cancel:    cancel,
		cancelSet: make(chan struct{}),
	}
	c, err := NewConn(hc, WithReadTimeout(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	start := time.Now()
	err = c.RecvReply(ctx, func(r *Reply) error {
		t.Fatal("fn should not be called")
		return nil
	})
	if err != context.Canceled {
		t.Fatalf("expect context.Canceled, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("RecvReply hung for %v instead of canceling immediately", elapsed)
	}
}

func TestConnCallbackPanicRestoresState(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()

	// Conn.WithReply panic recovery restores br.hasLimit and keeps conn usable.
	c := newTestConn(tstr("first")+tstr("second")+tstr("third"), 0)
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_ = c.WithReply(ctx, Cmd("GET", "k1"), func(r *Reply) error {
			panic("boom-withreply")
		})
	}()
	if recovered != "boom-withreply" {
		t.Fatalf("expect panic boom-withreply, got %v", recovered)
	}
	if c.br.hasLimit {
		t.Fatal("WithReply panic leaked br.hasLimit")
	}
	s, err := c.String(context.Background(), "GET", "k2")
	if err != nil || s != "second" {
		t.Fatalf("conn unusable after WithReply panic: s=%q err=%v", s, err)
	}
	// Error returned by fn (not from I/O) is preserved even under a deadline ctx.
	if err := c.WithReply(ctx, Cmd("GET", "k3"), func(r *Reply) error {
		return os.ErrDeadlineExceeded
	}); err != os.ErrDeadlineExceeded {
		t.Fatalf("expect fn error preserved, got %v", err)
	}

	// Conn.RecvReply panic recovery restores br.hasLimit and keeps conn usable.
	c2 := newTestConn(tstr("m1")+tstr("m2"), 0)
	recovered = nil
	func() {
		defer func() { recovered = recover() }()
		_ = c2.RecvReply(ctx, func(r *Reply) error {
			panic("boom-recvreply")
		})
	}()
	if recovered != "boom-recvreply" {
		t.Fatalf("expect panic boom-recvreply, got %v", recovered)
	}
	if c2.br.hasLimit {
		t.Fatal("RecvReply panic leaked br.hasLimit")
	}
	var got string
	if err := c2.RecvReply(context.Background(), func(r *Reply) error {
		var err error
		got, err = r.String()
		return err
	}); err != nil || got != "m2" {
		t.Fatalf("conn unusable after RecvReply panic: got=%q err=%v", got, err)
	}
}

func TestLargeBulkDirectRead(t *testing.T) {
	ctx := context.Background()
	payload := strings.Repeat("0123456789abcdef", 8<<10) // 128 KB (> maxReuseBuf)
	bulk := tstr(payload)

	// 1. Conn.Bytes / Conn.String / Conn.AppendBytes read directly without growing c.br.b.
	c := newTestConn(bulk+bulk+bulk+"+PONG\r\n", 137) // odd chunk size exercises buffered prefix + readFull + split CRLF
	b, err := c.Bytes(ctx, "GET", "big1")
	if err != nil || string(b) != payload {
		t.Fatalf("Bytes large: len=%d err=%v", len(b), err)
	}
	if len(c.br.b) != c.br.sz {
		t.Fatalf("read buffer grew to %d on direct Bytes read", len(c.br.b))
	}
	s, err := c.String(ctx, "GET", "big2")
	if err != nil || s != payload {
		t.Fatalf("String large: len=%d err=%v", len(s), err)
	}
	if len(c.br.b) != c.br.sz {
		t.Fatalf("read buffer grew to %d on direct String read", len(c.br.b))
	}
	dst := append(make([]byte, 0, 4+len(payload)), "pre:"...)
	dst, err = c.AppendBytes(ctx, dst, "GET", "big3")
	if err != nil || string(dst) != "pre:"+payload {
		t.Fatalf("AppendBytes large: len=%d err=%v", len(dst), err)
	}
	if pong, err := c.String(ctx, "PING"); err != nil || pong != "PONG" {
		t.Fatalf("trailing PING after large reads: %q %v", pong, err)
	}

	// 2. AppendBytes large achieves 0 allocs with pre-allocated destination.
	cAlloc, err := NewConn(&FakeConn{reply: []byte(bulk)}, WithReadTimeout(0), WithWriteTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	defer cAlloc.Close()
	buf := make([]byte, 0, len(payload))
	allocs := testing.AllocsPerRun(50, func() {
		var err error
		buf, err = cAlloc.AppendBytes(ctx, buf[:0], "GET", "big")
		if err != nil || len(buf) != len(payload) {
			t.Fatal(len(buf), err)
		}
	})
	if allocs != 0 {
		t.Fatalf("AppendBytes 128KB expect 0 allocs, got %v", allocs)
	}

	// 3. Pipeline RecvBytes / RecvString / RecvAppendBytes work with large payloads.
	cPipe := newTestConn(bulk+bulk+bulk+"+OK\r\n", 509)
	pipe, err := cPipe.Pipeline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pipe.Send("GET", "a")
	pipe.Send("GET", "b")
	pipe.Send("GET", "c")
	pipe.Send("SET", "d", "1")
	if pb, err := pipe.RecvBytes(); err != nil || string(pb) != payload {
		t.Fatalf("pipe RecvBytes: len=%d err=%v", len(pb), err)
	}
	if ps, err := pipe.RecvString(); err != nil || ps != payload {
		t.Fatalf("pipe RecvString: len=%d err=%v", len(ps), err)
	}
	if pa, err := pipe.RecvAppendBytes(buf[:0]); err != nil || string(pa) != payload {
		t.Fatalf("pipe RecvAppendBytes: len=%d err=%v", len(pa), err)
	}
	if ok, err := pipe.RecvOK(); err != nil || !ok {
		t.Fatalf("pipe trailing RecvOK: %v %v", ok, err)
	}

	// 4. Truncated EOF mid-body preserves dst prefix and marks conn failed.
	cEOF := newTestConn(bulk[:len(bulk)-100], 0)
	prefix := []byte("keep")
	gotEOF, err := cEOF.AppendBytes(ctx, prefix, "GET", "trunc")
	if err != io.EOF || string(gotEOF) != "keep" || cEOF.Err() != io.EOF {
		t.Fatalf("truncated large bulk: got=%q err=%v cerr=%v", gotEOF, err, cEOF.Err())
	}

	// 5. Malformed trailing CRLF returns ErrProtocol and preserves dst prefix.
	badCRLF := bulk[:len(bulk)-2] + "XX"
	cBad := newTestConn(badCRLF, 0)
	gotBad, err := cBad.AppendBytes(ctx, prefix, "GET", "badcrlf")
	if err != ErrProtocol || string(gotBad) != "keep" || cBad.Err() != ErrProtocol {
		t.Fatalf("bad CRLF large bulk: got=%q err=%v cerr=%v", gotBad, err, cBad.Err())
	}
}

func TestReplyCallbackRejectsReentrantReads(t *testing.T) {
	ctx := context.Background()
	c, err := NewConn(&FakeConn{reply: []byte("$1\r\na\r\n")}, WithTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Reading another reply inside the callback would reset r and reuse the
	// buffer raw aliases, so every such call is rejected before sending.
	err = c.WithReply(ctx, Cmd("GET", "k"), func(r *Reply) error {
		raw, err := r.RawBytes()
		if err != nil {
			return err
		}
		calls := map[string]func() error{
			"String":    func() error { _, err := c.String(ctx, "GET", "k"); return err },
			"Exec":      func() error { return c.Exec(ctx, "PING") },
			"WithReply": func() error { return c.WithReply(ctx, Cmd("GET", "k"), func(*Reply) error { return nil }) },
			"RecvReply": func() error { return c.RecvReply(ctx, func(*Reply) error { return nil }) },
			"Pipeline":  func() error { _, err := c.Pipeline(ctx); return err },
			"Tx":        func() error { return c.Tx(ctx, func(*Tx) error { return nil }) },
		}
		for name, call := range calls {
			if err := call(); err != ErrPending {
				t.Errorf("%s inside callback: expect ErrPending, got %v", name, err)
			}
		}
		if s, err := r.String(); err != nil || s != "a" || string(raw) != "a" || c.Pending() != 0 {
			t.Errorf("reply changed inside callback: %q %q err=%v pending=%d", s, raw, err, c.Pending())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if s, err := c.String(ctx, "GET", "k"); err != nil || s != "a" {
		t.Fatalf("after callback: %q, %v", s, err)
	}

	// The other entry points with a callback hold the reply the same way.
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	inside := func(name string) func(r *Reply) error {
		return func(r *Reply) error {
			if err := c.Exec(ctx, "PING"); err != ErrPending {
				t.Errorf("Exec inside %s: expect ErrPending, got %v", name, err)
			}
			if err := c.RecvReply(ctx, func(*Reply) error { return nil }); err != ErrPending {
				t.Errorf("RecvReply inside %s: expect ErrPending, got %v", name, err)
			}
			if raw, err := r.RawBytes(); err != nil || string(raw) != "a" {
				t.Errorf("reply changed inside %s: %q, %v", name, raw, err)
			}
			return nil
		}
	}
	if err := c.WithReply(cctx, Cmd("GET", "k"), inside("WithReply with a cancelable ctx")); err != nil {
		t.Fatal(err)
	}
	if err := c.Send(ctx, "GET", "k"); err != nil {
		t.Fatal(err)
	}
	if err := c.RecvReply(ctx, inside("RecvReply")); err != nil {
		t.Fatal(err)
	}
	if err := c.Send(ctx, "GET", "k"); err != nil {
		t.Fatal(err)
	}
	if err := c.RecvReply(cctx, inside("RecvReply with a cancelable ctx")); err != nil {
		t.Fatal(err)
	}

	// A panic in the callback ends it too.
	func() {
		defer func() { _ = recover() }()
		_ = c.WithReply(ctx, Cmd("GET", "k"), func(*Reply) error { panic("boom") })
	}()
	if s, err := c.String(ctx, "GET", "k"); err != nil || s != "a" {
		t.Fatalf("after panic: %q, %v", s, err)
	}

	// Pipeline and Tx callbacks are covered alike.
	p, err := c.Pipeline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p.Send("GET", "k")
	p.Send("GET", "k")
	err = p.RecvReply(func(r *Reply) error {
		if _, err := p.RecvString(); err != ErrPending {
			t.Errorf("RecvString inside callback: expect ErrPending, got %v", err)
		}
		if err := p.Skip(1); err != ErrPending {
			t.Errorf("Skip inside callback: expect ErrPending, got %v", err)
		}
		if err := p.Drain(); err != ErrPending {
			t.Errorf("Drain inside callback: expect ErrPending, got %v", err)
		}
		if s, err := r.String(); err != nil || s != "a" || p.Len() != 1 {
			t.Errorf("reply changed inside callback: %q err=%v len=%d", s, err, p.Len())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// With no reply left, the callback still gets ErrPending, not ErrNoPending.
	err = p.RecvReply(func(*Reply) error {
		if _, err := p.RecvString(); err != ErrPending {
			t.Errorf("RecvString inside last callback: expect ErrPending, got %v", err)
		}
		if err := p.Skip(1); err != ErrPending {
			t.Errorf("Skip inside last callback: expect ErrPending, got %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	tc, err := NewConn(&FakeConn{reply: []byte("+OK\r\n+QUEUED\r\n*1\r\n:1\r\n")}, WithTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	defer tc.Close()
	tp, err := tc.Pipeline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = tc.Tx(ctx, func(tx *Tx) error {
		tx.Send("INCR", "k")
		// Only the Tx may use the Conn: it counts the replies it reads.
		if err := tc.Send(ctx, "INCR", "k"); err != ErrPending {
			t.Errorf("Send inside Tx: expect ErrPending, got %v", err)
		}
		if err := tc.RecvReply(ctx, func(*Reply) error { return tx.Exec() }); err != ErrPending {
			t.Errorf("RecvReply inside Tx: expect ErrPending, got %v", err)
		}
		if tp.Send("INCR", "k"); tp.Err() != ErrPending {
			t.Errorf("Pipeline.Send inside Tx: expect ErrPending, got %v", tp.Err())
		}
		if err := tc.Flush(ctx); err != ErrPending {
			t.Errorf("Flush inside Tx: expect ErrPending, got %v", err)
		}
		if tx.Len() != 1 || tc.Pending() != 2 || tc.writes != 0 {
			t.Errorf("expect MULTI and one command unsent, len=%d pending=%d writes=%d", tx.Len(), tc.Pending(), tc.writes)
		}
		err := tx.ExecReply(func(r *Reply) error {
			if err := tc.Exec(ctx, "PING"); err != ErrPending {
				t.Errorf("Exec inside ExecReply: expect ErrPending, got %v", err)
			}
			if err := tc.Send(ctx, "PING"); err != ErrPending {
				t.Errorf("Send inside ExecReply: expect ErrPending, got %v", err)
			}
			if aa, err := r.Array(); err != nil || len(aa) != 1 {
				t.Errorf("reply changed inside callback: %v, %v", aa, err)
			}
			return nil
		})
		// The Tx keeps the Conn after EXEC, until its callback returns: a
		// nested Tx would replace the state the outer one still reads.
		calls := map[string]func() error{
			"Tx":   func() error { return tc.Tx(ctx, func(*Tx) error { return nil }) },
			"Exec": func() error { return tc.Exec(ctx, "PING") },
			"Send": func() error { return tc.Send(ctx, "PING") },
		}
		for name, call := range calls {
			if err := call(); err != ErrPending {
				t.Errorf("%s after EXEC inside Tx: expect ErrPending, got %v", name, err)
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if tp, err = tc.Pipeline(ctx); err != nil {
		t.Fatal(err)
	}
	err = tc.Tx(ctx, func(tx *Tx) error {
		tx.Send("INCR", "k")
		writes := tc.writes
		if err := tp.Flush(); err != ErrPending || tp.Err() != ErrPending || tc.writes != writes {
			t.Errorf("Pipeline.Flush inside Tx: expect a sticky ErrPending and no write, got %v, %v", err, tp.Err())
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Tx after Tx: %v", err)
	}

	// A closed Conn reports that, not replies it can no longer read.
	if err := tc.Send(ctx, "PING"); err != nil {
		t.Fatal(err)
	}
	tc.Close()
	if err := tc.Exec(ctx, "PING"); err != ErrClosed {
		t.Fatalf("Exec on a closed Conn with pending replies: expect ErrClosed, got %v", err)
	}
	if _, err := tc.String(ctx, "GET", "k"); err != ErrClosed {
		t.Fatalf("String on a closed Conn with pending replies: expect ErrClosed, got %v", err)
	}
}

func TestBulkJustOverReuseLimitReadsDirectly(t *testing.T) {
	ctx := context.Background()
	// With its CRLF and the room left for a header, a value this long needs
	// a read buffer larger than a Conn keeps, so it must be read directly
	// instead of through a buffer allocated for every reply.
	for _, n := range []int{64<<10 + 1, 64<<10 + minReadBufferSize, maxReuseBuf} {
		val := strings.Repeat("x", n)
		c, err := NewConn(&FakeConn{reply: []byte("$" + strconv.Itoa(n) + "\r\n" + val + "\r\n")}, WithTimeout(0))
		if err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 0, n)
		allocs := testing.AllocsPerRun(20, func() {
			if buf, err = c.AppendBytes(ctx, buf[:0], "GET", "k"); err != nil || string(buf) != val {
				t.Fatalf("n=%d: AppendBytes len=%d err=%v", n, len(buf), err)
			}
		})
		if allocs != 0 {
			t.Fatalf("n=%d: AppendBytes expect 0 allocs, got %v", n, allocs)
		}
		allocs = testing.AllocsPerRun(20, func() {
			if s, err := c.String(ctx, "GET", "k"); err != nil || s != val {
				t.Fatalf("n=%d: String len=%d err=%v", n, len(s), err)
			}
		})
		if allocs != 1 {
			t.Fatalf("n=%d: String expect 1 alloc, got %v", n, allocs)
		}
		c.Close()
	}

	// The body and CR fill a 128KB buffer exactly, leaving LF on the network:
	// the byte left over must move down rather than grow the buffer.
	const n = 128<<10 - len("$131062\r\n") - 1
	val := strings.Repeat("x", n)
	c, err := NewConn(&FakeConn{reply: []byte("$" + strconv.Itoa(n) + "\r\n" + val + "\r\n")},
		WithReadBuffer(128<<10), WithTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	buf := make([]byte, 0, n)
	allocs := testing.AllocsPerRun(20, func() {
		if buf, err = c.AppendBytes(ctx, buf[:0], "GET", "k"); err != nil || string(buf) != val {
			t.Fatalf("n=%d: AppendBytes len=%d err=%v", n, len(buf), err)
		}
	})
	if allocs != 0 || len(c.br.b) != 128<<10 {
		t.Fatalf("n=%d: AppendBytes expect 0 allocs and the same buffer, got %v allocs, %d bytes", n, allocs, len(c.br.b))
	}
}

func TestSessionSubcommandMustBeKnown(t *testing.T) {
	ctx := context.Background()
	c, err := NewConn(&FakeConn{reply: []byte("+OK\r\n")}, WithTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// A map hides its keys from session tracking, so CLIENT REPLY OFF would
	// stop the replies and SCRIPT DEBUG would follow the conn into the pool.
	for _, cmd := range []string{"CLIENT", "SCRIPT"} {
		for _, arg := range []any{map[string]string{"REPLY": "OFF"}, map[string]any{"DEBUG": "YES"}, 1} {
			if err := c.Exec(ctx, cmd, arg); !errors.Is(err, ErrInvalidArgType) {
				t.Fatalf("%s %v: expect ErrInvalidArgType, got %v", cmd, arg, err)
			}
		}
	}
	if c.Pending() != 0 || c.state != 0 || c.bw.Buffered() != 0 {
		t.Fatalf("expect nothing sent, pending=%d state=%d buffered=%d", c.Pending(), c.state, c.bw.Buffered())
	}
	// Subcommands given as strings, in slices too, are tracked as before.
	if err := c.Exec(ctx, "SCRIPT", []any{"DEBUG", "YES"}); err != nil || c.state&stateChanged == 0 {
		t.Fatalf("SCRIPT DEBUG: err=%v state=%d", err, c.state)
	}
	if err := c.Exec(ctx, "CLIENT", []string{"REPLY", "OFF"}); err != ErrClientReply {
		t.Fatalf("CLIENT REPLY OFF: expect ErrClientReply, got %v", err)
	}
	if err := c.Exec(ctx, "CLIENT"); err != nil {
		t.Fatalf("CLIENT without args goes to the server, got %v", err)
	}
}

// recordDeadlineConn replies +OK to each command, in a read of its own, and
// records the deadlines set.
type recordDeadlineConn struct {
	FakeConn
	rd, wd []time.Time
}

func (c *recordDeadlineConn) SetReadDeadline(t time.Time) error  { c.rd = append(c.rd, t); return nil }
func (c *recordDeadlineConn) SetWriteDeadline(t time.Time) error { c.wd = append(c.wd, t); return nil }

// stepConn is a recordDeadlineConn that replies with the next of replies to
// each read.
type stepConn struct {
	recordDeadlineConn
	replies []string
}

func (c *stepConn) Read(b []byte) (int, error) {
	if len(c.replies) == 0 {
		return 0, io.EOF
	}
	n := copy(b, c.replies[0])
	c.replies = c.replies[1:]
	return n, nil
}

func TestManualMultiBlockingDeadline(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, multiReply, control, controlReply string
		readMulti, readControl, mayBlock        bool
	}{
		{"unconfirmed", "+OK", "", "", false, false, true},
		{"denied", "-NOPERM denied", "", "", true, false, true},
		{"confirmed", "+OK", "", "", true, false, false},
		{"queued UNWATCH", "+OK", "UNWATCH", "+QUEUED", true, false, false},
		{"outstanding EXEC", "+OK", "EXEC", "*0", true, false, true},
		{"outstanding DISCARD", "+OK", "DISCARD", "+OK", true, false, true},
		{"outstanding RESET", "+OK", "RESET", "+RESET", true, false, true},
		{"refused EXEC", "+OK", "EXEC", "-NOPERM denied", true, true, false},
		{"completed EXEC", "+OK", "EXEC", "*0", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := &stepConn{replies: []string{tc.multiReply + "\r\n"}}
			if tc.control != "" {
				wire.replies = append(wire.replies, tc.controlReply+"\r\n")
			}
			wire.replies = append(wire.replies, "+QUEUED\r\n")
			conn, err := NewConn(wire, WithReadTimeout(time.Second))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			pipe, err := conn.Pipeline(ctx)
			if err != nil {
				t.Fatal(err)
			}
			read := func(frame string) {
				t.Helper()
				err := pipe.RecvReply(func(*Reply) error { return nil })
				if frame[0] == '-' {
					if err != RedisError(frame[1:]) {
						t.Fatalf("read %q: %v", frame, err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
			}
			pipe.Send("MULTI")
			if tc.readMulti {
				read(tc.multiReply)
			}
			if tc.control != "" {
				pipe.Send(tc.control)
				if tc.readControl {
					read(tc.controlReply)
				}
			}
			pipe.Send("XREAD", "BLOCK", 0, "STREAMS", "stream", "$")
			read(wire.replies[0])
			if deadline := wire.rd[len(wire.rd)-1]; deadline.IsZero() != tc.mayBlock {
				t.Fatalf("read deadline=%v, may block=%t", deadline, tc.mayBlock)
			}
		})
	}
}

func TestPipelinedMultiBlockingDeadline(t *testing.T) {
	for _, tc := range []struct {
		name, multi, block string
		execFirst, mayWait bool
	}{
		{"queued before EXEC", "+OK\r\n", "+QUEUED\r\n", false, false},
		{"after EXEC", "+OK\r\n", "*-1\r\n", true, true},
		{"MULTI refused", "-ERR refused\r\n", "*-1\r\n", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := &stepConn{replies: []string{tc.multi}}
			conn, err := NewConn(wire, WithReadTimeout(time.Second))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			pipe, err := conn.Pipeline(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			pipe.Send("MULTI")
			if tc.execFirst {
				pipe.Send("EXEC")
				wire.replies = append(wire.replies, "*0\r\n")
			}
			pipe.Send("BLPOP", "q", 0)
			wire.replies = append(wire.replies, tc.block)
			if !tc.execFirst {
				pipe.Send("EXEC")
			}
			if err := pipe.Skip(1); tc.multi[0] == '-' && err != RedisError("ERR refused") || tc.multi[0] != '-' && err != nil {
				t.Fatal(err)
			}
			if tc.execFirst {
				if err := pipe.Skip(1); err != nil {
					t.Fatal(err)
				}
			}
			if err := pipe.Skip(1); err != nil {
				t.Fatal(err)
			}
			if got := wire.rd[len(wire.rd)-1]; got.IsZero() != tc.mayWait {
				t.Fatalf("blocking command read deadline=%v, may wait=%t", got, tc.mayWait)
			}
		})
	}
}

func TestBlockingCommandReadDeadline(t *testing.T) {
	const rt, wt = time.Second, 2 * time.Second
	const brt = rt + time.Second      // of a blocking command, before its own timeout
	const forever = time.Duration(-1) // no read deadline
	dc := &recordDeadlineConn{FakeConn: FakeConn{reply: []byte("+OK\r\n")}}
	c, err := NewConn(dc, WithReadTimeout(rt), WithWriteTimeout(wt))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// check expects the last read deadline set since start to be want ahead.
	check := func(t *testing.T, start time.Time, want time.Duration) {
		t.Helper()
		got := dc.rd[len(dc.rd)-1]
		if want == forever {
			if !got.IsZero() {
				t.Fatalf("expect no read deadline, got one %v ahead", got.Sub(start))
			}
		} else if d := got.Sub(start); d < want || d > want+500*time.Millisecond {
			t.Fatalf("expect a read deadline %v ahead, got %v", want, d)
		}
		if d := dc.wd[len(dc.wd)-1].Sub(start); d < wt || d > wt+500*time.Millisecond {
			t.Fatalf("expect a write deadline %v ahead, got %v", wt, d)
		}
	}
	for _, tc := range []struct {
		cmd  string
		args []any
		want time.Duration
	}{
		{"GET", []any{"k"}, rt},
		// The timeout, in seconds, is the last argument, however it is passed.
		{"BLPOP", []any{"q", 5}, brt + 5*time.Second},
		{"GET", []any{"k"}, rt}, // and it is for that command alone
		{"brpop", []any{"q1", "q2", "0.5"}, brt + 500*time.Millisecond},
		{"BLMOVE", []any{"a", "b", "LEFT", "RIGHT", 2.5}, brt + 2500*time.Millisecond},
		{"BRPOPLPUSH", []any{"a", "b", uint8(3)}, brt + 3*time.Second},
		{"BZPOPMIN", []any{[]string{"z1", "z2"}, float32(1.5)}, brt + 1500*time.Millisecond},
		{"BZPOPMAX", []any{[]any{"z", []byte("4")}}, brt + 4*time.Second},
		{"BLPOP", []any{"q", []int64{7}}, brt + 7*time.Second},
		{"BLPOP", []any{"q", 0}, forever},
		{"BLPOP", []any{"q", "0"}, forever},
		{"BLPOP", []any{"q", 1e30}, forever},
		{"GET", []any{"k"}, rt},
		// Or the first.
		{"BLMPOP", []any{2, 1, "q", "LEFT"}, brt + 2*time.Second},
		{"BZMPOP", []any{0, 1, "z", "MIN"}, forever},
		// In milliseconds.
		{"WAIT", []any{1, 500}, brt + 500*time.Millisecond},
		{"WAIT", []any{1, 0}, forever},
		{"WAITAOF", []any{1, 0, 250}, brt + 250*time.Millisecond},
		{"XREAD", []any{"COUNT", 10, "block", 3000, "STREAMS", "s", "$"}, brt + 3*time.Second},
		{"XREAD", []any{"BLOCK", 0, "STREAMS", "s", "$"}, forever},
		{"XREADGROUP", []any{"GROUP", "g", "c", "BLOCK", "1500", "NOACK", "STREAMS", "s", ">"}, brt + 1500*time.Millisecond},
		// Among the options before STREAMS, in any order and however passed.
		{"XREADGROUP", []any{"BLOCK", 0, "GROUP", "g", "c", "STREAMS", "s", ">"}, forever},
		{"XREADGROUP", []any{"COUNT", 1, "BLOCK", 250, "GROUP", "g", "c", "STREAMS", "s", ">"}, brt + 250*time.Millisecond},
		{"XREADGROUP", []any{"GROUP", "g", "c", "COUNT", 10, "CLAIM", 5000, "NOACK", "BLOCK", 60000, "STREAMS", "s", ">"}, brt + time.Minute},
		{"XREAD", []any{[]string{"COUNT", "5", "BLOCK", "250", "STREAMS", "s", "$"}}, brt + 250*time.Millisecond},
		{"XREAD", []any{[]any{[]byte("block"), int16(250)}, "STREAMS", "s", "$"}, brt + 250*time.Millisecond},
		// The last BLOCK counts, as for Redis.
		{"XREAD", []any{"BLOCK", 10, "BLOCK", 0, "STREAMS", "s", "$"}, forever},
		{"XREAD", []any{"BLOCK", 0, "BLOCK", 10, "STREAMS", "s", "$"}, brt + 10*time.Millisecond},
		// Seconds round up to the millisecond, as for Redis: to none, too.
		{"BLPOP", []any{"q", "-0.0005"}, forever},
		{"BLPOP", []any{"q", 0.0001}, brt + time.Millisecond},
		{"BLPOP", []any{"q", true}, brt + time.Second},
		{"BLPOP", []any{"q", []int{1, 5}}, brt + 5*time.Second},
		// Too long to add up is forever.
		{"BLPOP", []any{"q", maxBlock / int64(time.Second)}, brt + maxBlock/time.Second*time.Second},
		{"BLPOP", []any{"q", maxBlock/int64(time.Second) + 1}, forever},
		// A duration counts as the number that is sent for it.
		{"BLPOP", []any{"q", Seconds(5 * time.Second)}, brt + 5*time.Second},
		{"BLPOP", []any{"q", Seconds(1500 * time.Millisecond)}, brt + 1500*time.Millisecond},
		{"BLMPOP", []any{[]any{Seconds(3 * time.Second), 1}, "q", "LEFT"}, brt + 3*time.Second},
		{"XREAD", []any{"BLOCK", Milliseconds(250 * time.Millisecond), "STREAMS", "s", "$"}, brt + 250*time.Millisecond},
		{"WAIT", []any{1, Milliseconds(2 * time.Second)}, brt + 2*time.Second},
		// What is no timeout does not block.
		{"XREAD", []any{"STREAMS", "a", "BLOCK", 0, 1}, rt},
		{"XREAD", []any{"STREAMS", "BLOCK", "0"}, rt},
		{"XREADGROUP", []any{"GROUP", "BLOCK", "0", "STREAMS", "s", ">"}, rt},
		{"XREADGROUP", []any{"COUNT", 1, "GROUP", "BLOCK", "0", "STREAMS", "s", ">"}, rt},
		{"XREAD", []any{"COUNT", "BLOCK", "STREAMS", "s", "0"}, rt},
		{"XREAD", []any{"COUNT", 10, "STREAMS", "s", "0"}, rt},
		{"XREAD", []any{1, "BLOCK", 0}, rt},
		{"XREAD", []any{"BLOCK"}, rt},
		{"XREAD", nil, rt},
		{"BLPOP", []any{"q", "soon"}, rt},
		{"BLPOP", []any{"q", -1}, rt},
		{"BLPOP", []any{"q", math.NaN()}, rt},
		{"BLPOP", nil, rt},
		{"BLPOP", []any{[]string{}}, rt},
		{"BRPOP", []any{[]any{[]int{}, [][]byte{}}}, rt},
		{"BZPOPMIN", []any{[]float64(nil)}, rt},
		{"WAIT", []any{1}, rt},
		{"BITCOUNT", []any{"k", 0}, rt},
	} {
		start := time.Now()
		if err := c.Exec(ctx, tc.cmd, tc.args...); err != nil {
			t.Fatal(tc.cmd, tc.args, err)
		}
		t.Run(tc.cmd, func(t *testing.T) { check(t, start, tc.want) })
	}

	// A context deadline bounds a blocking command if it is earlier, also
	// one that blocks forever.
	for _, timeout := range []int{60, 0} {
		deadline := time.Now().Add(10 * time.Second)
		dctx, cancel := context.WithDeadline(ctx, deadline)
		err := c.Exec(dctx, "BLPOP", "q", timeout)
		cancel()
		if got := dc.rd[len(dc.rd)-1]; err != nil || !got.Equal(deadline) {
			t.Fatalf("BLPOP %d: expect the context deadline %v, got %v %v", timeout, deadline, got, err)
		}
	}
	// A later one does not replace the timeouts.
	dctx, cancel := context.WithTimeout(ctx, time.Hour)
	defer cancel()
	start := time.Now()
	if err := c.Exec(dctx, "BLPOP", "q", 5); err != nil {
		t.Fatal(err)
	}
	check(t, start, brt+5*time.Second)
	start = time.Now()
	if err := c.Exec(dctx, "GET", "k"); err != nil {
		t.Fatal(err)
	}
	check(t, start, rt)

	// Pipelined, the replies up to the one to the last blocking command
	// get the longest timeout, and those after it none.
	p, err := c.Pipeline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		timeouts []int // of BLPOP, or -1 for a GET
		want     []time.Duration
	}{
		{[]int{3, 9, -1}, []time.Duration{brt + 9*time.Second, brt + 9*time.Second, rt}},
		{[]int{9, 3, -1, -1}, []time.Duration{brt + 9*time.Second, brt + 9*time.Second, rt, rt}},
		{[]int{-1, 0, 9, -1}, []time.Duration{forever, forever, forever, rt}},
		{[]int{4, -1, 0, -1}, []time.Duration{forever, forever, forever, rt}},
	} {
		for _, timeout := range tc.timeouts {
			if timeout < 0 {
				p.Send("GET", "k")
			} else {
				p.Send("BLPOP", "q", timeout)
			}
		}
		start = time.Now()
		for i, want := range tc.want {
			if _, err := p.RecvOK(); err != nil {
				t.Fatal(err)
			}
			t.Run(fmt.Sprint(tc.timeouts, i), func(t *testing.T) { check(t, start, want) })
		}
	}
	start = time.Now()
	if err := c.Exec(ctx, "GET", "k"); err != nil {
		t.Fatal(err)
	}
	check(t, start, rt)

	recv := func() {
		t.Helper()
		if err := c.RecvReply(ctx, func(*Reply) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	// Queued in a Tx, a command does not block, whatever was queued before.
	sc := &stepConn{replies: []string{"+OK\r\n", "+QUEUED\r\n", "+QUEUED\r\n", "+QUEUED\r\n", "*3\r\n+OK\r\n$-1\r\n$-1\r\n"}}
	tc, err := NewConn(sc, WithReadTimeout(rt), WithWriteTimeout(wt))
	if err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	if err := tc.Tx(ctx, func(tx *Tx) error {
		tx.Send("UNWATCH")
		tx.Send("BLPOP", "q", 0)
		tx.Send("XREAD", "BLOCK", 0, "STREAMS", "s", "$")
		return nil
	}); err != nil || len(sc.rd) == 0 || len(sc.replies) != 0 {
		t.Fatalf("got %v, %d read deadlines, %d replies left", err, len(sc.rd), len(sc.replies))
	}
	for _, d := range sc.rd {
		if d := d.Sub(start); d < rt || d > rt+500*time.Millisecond {
			t.Fatalf("expect the read deadlines of a Tx %v ahead, got %v", rt, d)
		}
	}
	for _, cmd := range [][]any{{"MULTI"}, {"BLPOP", "q", 2}, {"EXEC"}} {
		start = time.Now()
		if err := c.Send(ctx, cmd[0].(string), cmd[1:]...); err != nil {
			t.Fatal(err)
		}
		recv()
		check(t, start, rt)
	}
	if c.state != 0 {
		t.Fatalf("expect the transaction ended, got state %b", c.state)
	}

	// A transaction dropped before it was sent leaves nothing of its commands.
	dropped := errors.New("dropped")
	if err := c.Tx(ctx, func(tx *Tx) error {
		tx.Send("UNWATCH")
		tx.Send("BLPOP", "q", 0)
		return dropped
	}); err != dropped {
		t.Fatal(err)
	}
	if c.br.block != 0 || c.blockIn != 0 {
		t.Fatalf("expect no reply awaited, got block %v for %d replies", c.br.block, c.blockIn)
	}

	// With a reply always pending, as when pipelining through a window, the
	// timeout of a blocking command ends with its reply all the same.
	for _, cmd := range [][]any{{"BLPOP", "q", 0}, {"GET", "a"}} {
		if err := c.Send(ctx, cmd[0].(string), cmd[1:]...); err != nil {
			t.Fatal(err)
		}
	}
	recv()
	check(t, start, forever)
	for range 3 {
		if err := c.Send(ctx, "GET", "b"); err != nil {
			t.Fatal(err)
		}
		start = time.Now()
		recv()
		check(t, start, rt)
	}
	recv()

	// RecvReply under a context that can be canceled waits as long.
	cctx, ccancel := context.WithCancel(ctx)
	defer ccancel()
	if err := c.Send(cctx, "BLPOP", "q", 5); err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	if err := c.RecvReply(cctx, func(*Reply) error { return nil }); err != nil {
		t.Fatal(err)
	}
	check(t, start, brt+5*time.Second)
	// It watches the context once, as a call that sends the command does.
	watch := func(recvReply bool) float64 {
		return testing.AllocsPerRun(100, func() {
			var err error
			if !recvReply {
				err = c.Exec(cctx, "BLPOP", "q", 5)
			} else if err = c.Send(cctx, "BLPOP", "q", 5); err == nil {
				err = c.RecvReply(cctx, func(*Reply) error { return nil })
			}
			if err != nil {
				t.Fatal(err)
			}
		})
	}
	if exec, recv := watch(false), watch(true); exec == 0 || recv > exec {
		t.Fatalf("expect RecvReply to allocate as Exec does for a context to watch, got %v and %v", recv, exec)
	}

	// A read timeout too long to add to is none.
	long, err := NewConn(dc, WithReadTimeout(math.MaxInt64), WithWriteTimeout(wt))
	if err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	if err := long.Exec(ctx, "BLPOP", "q", 5); err != nil {
		t.Fatal(err)
	}
	check(t, start, forever)

	// Looking for the timeout costs no allocation.
	count := time.Now().Second() + 1000
	timeout, block := Seconds(time.Duration(count)*time.Second), Milliseconds(time.Duration(count)*time.Millisecond)
	allocs := testing.AllocsPerRun(100, func() {
		if err := c.Exec(ctx, "BLPOP", "q1", "q2", count); err != nil {
			t.Fatal(err)
		}
		if err := c.Exec(ctx, "BLPOP", "q1", "q2", timeout); err != nil {
			t.Fatal(err)
		}
		if err := c.Exec(ctx, "XREADGROUP", "GROUP", "g", "c", "COUNT", count, "BLOCK", block, "STREAMS", "s", ">"); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("blocking commands: expect 0 allocs, got %v", allocs)
	}

	// Without a read timeout there is none to extend.
	dc = &recordDeadlineConn{FakeConn: FakeConn{reply: []byte("+OK\r\n")}}
	c, _ = NewConn(dc, WithReadTimeout(0), WithWriteTimeout(0))
	if err := c.Exec(ctx, "BLPOP", "q", 5); err != nil || len(dc.rd) != 0 {
		t.Fatalf("expect no read deadline set, got %v %v", dc.rd, err)
	}
}

// The wait for the reply to a blocking command on a Conn, and what ends it.
func TestBlockingCommandAwait(t *testing.T) {
	bg := context.Background()
	// serve returns a Conn of a server that sends on got for each write of
	// the Conn, and replies to the first with replies, one write each.
	serve := func(wrap func(net.Conn) net.Conn, timeout time.Duration, replies ...string) (*Conn, <-chan struct{}) {
		t.Helper()
		client, server := net.Pipe()
		t.Cleanup(func() { server.Close() })
		got := make(chan struct{}, 16)
		go func() {
			buf := make([]byte, 256)
			for i := 0; ; i++ {
				if _, err := server.Read(buf); err != nil {
					return
				}
				got <- struct{}{}
				for _, reply := range replies {
					if _, err := server.Write([]byte(reply)); err != nil {
						return
					}
				}
				replies = nil
			}
		}()
		var nc net.Conn = client
		if wrap != nil {
			nc = wrap(client)
		}
		c, err := NewConn(nc, WithTimeout(timeout))
		if err != nil {
			t.Fatal(err)
		}
		return c, got
	}
	// canceled expects call, under a context canceled once the server got
	// its command, to fail with context.Canceled.
	canceled := func(c *Conn, got <-chan struct{}, call func(ctx context.Context) error) {
		t.Helper()
		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		errc := make(chan error, 1)
		go func() { errc <- call(ctx) }()
		<-got
		cancel()
		select {
		case err := <-errc:
			if err != context.Canceled || c.Err() == nil {
				t.Fatalf("expect context.Canceled and the conn closed, got %v, %v", err, c.Err())
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the end of the context did not end the wait")
		}
	}
	blpop := func(c *Conn) func(ctx context.Context) error {
		return func(ctx context.Context) error { return c.Exec(ctx, "BLPOP", "q", 0) }
	}

	// A cancel that comes once the reply began to arrive does not cut it.
	var hc *hookConn
	c, _ := serve(func(nc net.Conn) net.Conn {
		hc = &hookConn{Conn: nc, interrupted: make(chan bool, 1)}
		return hc
	}, 5*time.Second, "*2\r\n$1\r\nq", "\r\n$1\r\nv\r\n")
	ctx, cancel := context.WithCancel(bg)
	hc.afterRead = func() {
		cancel()
		<-hc.interrupted
	}
	if kv, err := c.Strings(ctx, "BLPOP", "q", 5); err != nil || len(kv) != 2 || kv[1] != "v" || c.Err() != nil {
		t.Fatalf("expect the reply under way to be read, got %q %v", kv, err)
	}

	// The rest of a reply comes under the read timeout alone, also with
	// another blocking command pending.
	c, _ = serve(func(nc net.Conn) net.Conn {
		hc = &hookConn{Conn: nc}
		return hc
	}, time.Second, "*2\r\n$1\r\nq", "\r\n$1\r\nv\r\n", "*-1\r\n")
	start := time.Now()
	bp, err := c.Pipeline(bg)
	if err != nil {
		t.Fatal(err)
	}
	bp.Send("BLPOP", "q", 30)
	bp.Send("BLPOP", "q", 30)
	if kv, err := bp.RecvStrings(); err != nil || len(kv) != 2 {
		t.Fatalf("got %q %v", kv, err)
	}
	if _, err := bp.RecvStrings(); err != ErrNil {
		t.Fatalf("expect ErrNil, got %v", err)
	}
	rd := hc.deadlines()
	if len(rd) != 3 || rd[0].Sub(start) < 31*time.Second || rd[1].Sub(start) > 2*time.Second || rd[2].Sub(start) < 31*time.Second {
		t.Fatalf("expect read deadlines 31s, 1s and 31s ahead, got %v", rd)
	}

	// A net.Conn without read deadlines is closed to end the wait.
	c, got := serve(func(nc net.Conn) net.Conn { return &hookConn{Conn: nc, noDeadlines: true} }, 0)
	canceled(c, got, blpop(c))
	// Also when the reply came just before: the Conn is of no use then.
	c, _ = serve(func(nc net.Conn) net.Conn {
		hc = &hookConn{Conn: nc, noDeadlines: true, closed: make(chan bool, 1)}
		return hc
	}, 0, "*-1\r\n")
	ctx, cancel = context.WithCancel(bg)
	hc.afterRead = func() {
		cancel()
		<-hc.closed
	}
	if err := c.Exec(ctx, "BLPOP", "q", 0); err != context.Canceled || c.Err() == nil {
		t.Fatalf("expect context.Canceled and the conn closed, got %v, %v", err, c.Err())
	}
	c, _ = serve(func(nc net.Conn) net.Conn {
		hc = &hookConn{Conn: nc, noDeadlines: true, closed: make(chan bool, 1)}
		return hc
	}, 0, "+OK\r\n")
	ctx, cancel = context.WithCancel(bg)
	hc.afterRead = func() {
		cancel()
		<-hc.closed
	}
	if err := c.Send(ctx, "GET", "k"); err != nil {
		t.Fatal(err)
	}
	if err := c.RecvReply(ctx, func(*Reply) error { return nil }); err != context.Canceled || c.Err() == nil {
		t.Fatalf("RecvReply: expect context.Canceled and the conn closed, got %v, %v", err, c.Err())
	}
	c, got = serve(func(nc net.Conn) net.Conn { return &hookConn{Conn: nc, noDeadlines: true} }, 0)
	canceled(c, got, func(ctx context.Context) error {
		if err := c.Send(ctx, "MONITOR"); err != nil {
			return err
		}
		return c.RecvReply(ctx, func(*Reply) error { return nil })
	})

	// RecvReply under a context of its own leaves the next call its.
	c, got = serve(nil, 5*time.Second, "+OK\r\n")
	ctx, cancel = context.WithCancel(bg)
	defer cancel()
	if err := c.Send(ctx, "GET", "k"); err != nil {
		t.Fatal(err)
	}
	if err := c.RecvReply(ctx, func(*Reply) error { return nil }); err != nil {
		t.Fatal(err)
	}
	<-got
	canceled(c, got, blpop(c))

	// Replies that came together are read without waiting for more.
	c, _ = serve(nil, 5*time.Second, "+OK\r\n*-1\r\n")
	ctx, cancel = context.WithTimeout(bg, 2*time.Second)
	defer cancel()
	p, err := c.Pipeline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p.Send("GET", "k")
	p.Send("BLPOP", "q", 0)
	if ok, err := p.RecvOK(); err != nil || !ok {
		t.Fatalf("GET: got %v %v", ok, err)
	}
	if _, err := p.RecvStrings(); err != ErrNil {
		t.Fatalf("BLPOP: expect ErrNil, got %v", err)
	}
}

func TestConnClosedByEarlierError(t *testing.T) {
	// The call that a context ends returns the error of the context, and
	// closes the Conn. The calls after it did not time out: they return
	// ErrClosed, with that error as the reason and not as their own.
	cli, srv := net.Pipe()
	defer srv.Close()
	go io.Copy(io.Discard, srv)
	c, err := NewConn(cli)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := c.Exec(ctx, "PING"); err != context.DeadlineExceeded {
		t.Fatalf("got %v", err)
	}
	if c.Err() != context.DeadlineExceeded {
		t.Fatalf("expect the Conn closed by what the call returned, got %v", c.Err())
	}
	for range 2 {
		err := c.Exec(context.Background(), "PING")
		if !errors.Is(err, ErrClosed) || errors.Is(err, context.DeadlineExceeded) ||
			err.Error() != "redisgo: closed by an earlier error: context deadline exceeded" {
			t.Fatalf("got %v", err)
		}
	}
	// Close is the reason by itself.
	c2, _ := NewConn(&FakeConn{reply: []byte("+OK\r\n")})
	c2.Close()
	if err := c2.Exec(context.Background(), "PING"); err != ErrClosed {
		t.Fatalf("after Close: got %v", err)
	}

	// A Pipeline and a Tx of the Conn say the same.
	bg := context.Background()
	c3, _ := NewConn(&failConn{}, WithReadTimeout(0), WithWriteTimeout(0))
	p, err := c3.Pipeline(bg)
	if err != nil {
		t.Fatal(err)
	}
	if err := c3.Exec(bg, "PING"); err == nil || err.Error() != "write failed" {
		t.Fatalf("got %v", err)
	}
	const closed = "redisgo: closed by an earlier error: write failed"
	if err := p.Skip(0); !errors.Is(err, ErrClosed) || err.Error() != closed {
		t.Fatalf("Skip: got %v", err)
	}
	if err := p.Drain(); !errors.Is(err, ErrClosed) || err.Error() != closed {
		t.Fatalf("Drain: got %v", err)
	}
	c4, _ := NewConn(&failConn{}, WithReadTimeout(0), WithWriteTimeout(0), WithWriteBuffer(16))
	var discard error
	_ = c4.Tx(bg, func(tx *Tx) error {
		tx.Send("SET", "k", strings.Repeat("v", 64)) // more than the buffer holds: written, which fails
		discard = tx.Discard()
		return nil
	})
	if !errors.Is(discard, ErrClosed) || discard.Error() != closed {
		t.Fatalf("Discard: got %v", discard)
	}
}

func TestRecvReplyTimesOutInPushMode(t *testing.T) {
	// On a Conn that subscribed, the reply to a command it sent is still
	// read under the read timeout: only the wait for a message has none.
	cli, srv := net.Pipe()
	defer srv.Close()
	const rt = 40 * time.Millisecond
	go func() {
		buf := make([]byte, 256)
		if _, err := srv.Read(buf); err != nil {
			return
		}
		srv.Write([]byte(tcmd(tstr("subscribe"), tstr("ch"), ":1\r\n")))
		io.Copy(io.Discard, srv) // a PING, which gets no reply
	}()
	c, err := NewConn(cli, WithReadTimeout(rt))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()
	recv := func() error { return c.RecvReply(ctx, func(*Reply) error { return nil }) }
	if err := c.Send(ctx, "SUBSCRIBE", "ch"); err != nil {
		t.Fatal(err)
	}
	if err := recv(); err != nil {
		t.Fatal(err)
	}
	if err := c.Send(ctx, "PING"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- recv() }()
	select {
	case err := <-done:
		var ne net.Error
		if !errors.As(err, &ne) || !ne.Timeout() {
			t.Fatalf("expect a timeout, got %v", err)
		}
	case <-time.After(50 * rt):
		t.Fatal("the reply to PING is waited for without the read timeout")
	}
}

func TestRecvReplyWaitsForPush(t *testing.T) {
	// On a Conn that subscribed, a message comes when it comes: the read
	// timeout is for a reply, and does not end the wait for a message.
	cli, srv := net.Pipe()
	defer srv.Close()
	const rt = 40 * time.Millisecond
	go func() {
		buf := make([]byte, 256)
		if _, err := srv.Read(buf); err != nil {
			return
		}
		srv.Write([]byte(tcmd(tstr("ssubscribe"), tstr("ch"), ":1\r\n")))
		time.Sleep(5 * rt)
		srv.Write([]byte(tcmd(tstr("smessage"), tstr("ch"), tstr("hello"))))
	}()
	c, err := NewConn(cli, WithReadTimeout(rt))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()
	if err := c.Send(ctx, "SSUBSCRIBE", "ch"); err != nil {
		t.Fatal(err)
	}
	var got []string
	recv := func(ctx context.Context) error {
		return c.RecvReply(ctx, func(r *Reply) (err error) {
			a, err := r.Array()
			if err != nil {
				return err
			}
			got = got[:0]
			for i := range a {
				s, _ := a[i].String()
				got = append(got, s)
			}
			return nil
		})
	}
	if err := recv(ctx); err != nil || got[0] != "ssubscribe" {
		t.Fatalf("got %v, %v", got, err)
	}
	start := time.Now()
	if err := recv(ctx); err != nil || len(got) != 3 || got[2] != "hello" || time.Since(start) < 2*rt {
		t.Fatalf("got %v, %v after %v", got, err, time.Since(start))
	}
	// The context of the call still ends the wait, and closes the Conn.
	pctx, cancel := context.WithTimeout(ctx, rt)
	defer cancel()
	if err := recv(pctx); err != context.DeadlineExceeded || c.Err() == nil {
		t.Fatalf("got %v, conn error %v", err, c.Err())
	}
	if err := recv(ctx); !errors.Is(err, ErrClosed) || err.Error() != "redisgo: closed by an earlier error: context deadline exceeded" {
		t.Fatalf("got %v", err)
	}
}
