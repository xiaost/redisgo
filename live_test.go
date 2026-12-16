package redisgo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"
)

// liveAddr is the Redis server of the TestRedis tests.
const liveAddr = "127.0.0.1:6379"

var liveKeys atomic.Uint64

// liveRedis returns a Conn to the Redis server at liveAddr, closed when t
// ends, and key, which names a key of t: redisgo:ci:<topic>:<unique>:<name>,
// where the topic is the name of t after TestRedis. The keys of t are deleted
// when it ends.
//
// It skips t when no server is reachable, unless REDISGO_REQUIRE_REDIS is
// set, and when the server is older than version, which t needs.
func liveRedis(t *testing.T, version string) (conn *Conn, key func(name string) string) {
	t.Helper()
	ctx := t.Context()
	conn, err := Dial(ctx, liveAddr, WithDialTimeout(time.Second))
	if err != nil {
		if os.Getenv("REDISGO_REQUIRE_REDIS") != "" {
			t.Fatalf("no Redis at %s, which REDISGO_REQUIRE_REDIS requires: %v", liveAddr, err)
		}
		t.Skipf("no Redis at %s: %v", liveAddr, err)
	}
	t.Cleanup(func() { conn.Close() })
	info, err := conn.String(ctx, Cmd("INFO", "server"))
	mustNoErr(t, err)
	have := ""
	for line := range strings.Lines(info) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "redis_version:"); ok {
			have = v
		}
	}
	if olderVersion(have, version) {
		t.Skipf("%s needs Redis %s, and the server is %s", t.Name(), version, have)
	}
	rawTopic, ok := strings.CutPrefix(strings.SplitN(t.Name(), "/", 2)[0], "TestRedis")
	if !ok || rawTopic == "" {
		t.Fatalf("%s must be named TestRedis<Topic>", t.Name())
	}
	topic := strings.ToLower(rawTopic)
	prefix := "redisgo:ci:" + topic + ":" + strconv.FormatInt(time.Now().UnixNano(), 36) + "-" +
		strconv.FormatUint(liveKeys.Add(1), 10) + ":"
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, err := Dial(ctx, liveAddr)
		if err != nil {
			t.Errorf("deleting the keys of the test: %v", err)
			return
		}
		defer c.Close()
		var keys []string
		for k, err := range c.ScanKeys(ctx, WithMatch(prefix+"*"), WithCount(1000)) {
			if err != nil {
				t.Errorf("deleting the keys of the test: %v", err)
				return
			}
			keys = append(keys, k)
		}
		if len(keys) == 0 {
			return
		}
		if err := c.Exec(ctx, Cmd("DEL", keys)); err != nil {
			t.Errorf("deleting the keys of the test: %v", err)
		}
		if n, err := c.Int64(ctx, Cmd("EXISTS", keys)); err != nil || n != 0 {
			t.Errorf("%d keys of the test left, %v", n, err)
		}
	})
	return conn, func(name string) string { return prefix + name }
}

func olderVersion(have, want string) bool {
	h, w := strings.Split(have, "."), strings.Split(want, ".")
	for i := range w {
		var hv int
		if i < len(h) {
			hv, _ = strconv.Atoi(h[i])
		}
		wv, _ := strconv.Atoi(w[i])
		if hv != wv {
			return hv < wv
		}
	}
	return false
}

func TestOlderVersion(t *testing.T) {
	for _, tc := range []struct {
		have, want string
		older      bool
	}{
		{"8.12.2", "8.12", false}, {"8.12.2", "8.8", false}, {"8.4.0", "8.8", true}, {"7.4.1", "8.0", true},
		{"8.0.0", "8.0", false}, {"10.0.0", "8.12", false}, {"8.10.1", "8.12", true}, {"", "6.2", true},
	} {
		if got := olderVersion(tc.have, tc.want); got != tc.older {
			t.Errorf("olderVersion(%q, %q) = %v", tc.have, tc.want, got)
		}
	}
}

func TestLiveTestNames(t *testing.T) {
	dirs := []string{".", "redistest", "benchmarks"}
	isTestFunc := func(name string) bool {
		rest, ok := strings.CutPrefix(name, "Test")
		if !ok || name == "TestMain" {
			return false
		}
		if rest == "" {
			return true
		}
		r, _ := utf8.DecodeRuneInString(rest)
		return !unicode.IsLower(r)
	}
	checked := 0
	for _, dir := range dirs {
		files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
		mustNoErr(t, err)
		fset := token.NewFileSet()
		calls := map[string][]string{}
		usesAddr := map[string]bool{}
		skips := map[string]bool{}
		if dir == "." {
			usesAddr["liveRedis"] = true
			skips["liveRedis"] = true
		}
		var tests []string
		for _, path := range files {
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			mustNoErr(t, err)
			for _, d := range f.Decls {
				fd, ok := d.(*ast.FuncDecl)
				if !ok || fd.Recv != nil || fd.Body == nil {
					continue
				}
				fn := fd.Name.Name
				if isTestFunc(fn) {
					tests = append(tests, fn)
				}
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					switch x := n.(type) {
					case *ast.Ident:
						if dir == "." && x.Name == "liveAddr" {
							usesAddr[fn] = true
						}
					case *ast.SelectorExpr:
						if id, ok := x.X.(*ast.Ident); ok && id.Name == "livetest" {
							if x.Sel.Name == "Addr" {
								usesAddr[fn] = true
							} else if x.Sel.Name == "Redis" {
								usesAddr[fn] = true
								skips[fn] = true
							}
						}
					case *ast.CallExpr:
						if id, ok := x.Fun.(*ast.Ident); ok {
							calls[fn] = append(calls[fn], id.Name)
						}
					}
					return true
				})
			}
		}
		propagate := func(m map[string]bool) {
			for changed := true; changed; {
				changed = false
				for fn, cal := range calls {
					if m[fn] {
						continue
					}
					for _, target := range cal {
						if m[target] {
							m[fn] = true
							changed = true
							break
						}
					}
				}
			}
		}
		propagate(usesAddr)
		propagate(skips)
		for _, name := range tests {
			checked++
			topic, hasPrefix := strings.CutPrefix(name, "TestRedis")
			if hasPrefix && topic == "" {
				t.Errorf("%s/%s: missing <Topic> after TestRedis", dir, name)
			}
			if hasPrefix != usesAddr[name] {
				t.Errorf("%s/%s: has TestRedis prefix = %v, uses live Redis = %v", dir, name, hasPrefix, usesAddr[name])
			}
			if usesAddr[name] && !skips[name] {
				t.Errorf("%s/%s: uses live Redis without liveRedis or livetest.Redis", dir, name)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no test functions found")
	}
}

func openLive(t *testing.T) *Client {
	t.Helper()
	cli, err := Open(liveAddr)
	mustNoErr(t, err)
	t.Cleanup(func() { cli.Close() })
	return cli
}

func dialLive(t *testing.T, opts ...DialOption) *Conn {
	t.Helper()
	c, err := Dial(t.Context(), liveAddr, opts...)
	mustNoErr(t, err)
	t.Cleanup(func() { c.Close() })
	return c
}

func liveEq[T comparable](t *testing.T, want, got T, err error) {
	t.Helper()
	if err != nil || got != want {
		t.Fatalf("got %v, %v; want %v", got, err, want)
	}
}

func liveIs[T comparable](t *testing.T, want T) func(T, error) {
	t.Helper()
	return func(got T, err error) {
		t.Helper()
		liveEq(t, want, got, err)
	}
}

func liveRange(t *testing.T, c *Conn, cmd Command, lo, hi int64) {
	t.Helper()
	if got, err := c.Int64(t.Context(), cmd); err != nil || got < lo || got > hi {
		t.Fatalf("%s: got %d, %v; want [%d, %d]", cmd.name, got, err, lo, hi)
	}
}

func liveArrLen(t *testing.T, c *Conn, cmd Command, want int) {
	t.Helper()
	mustNoErr(t, c.WithReply(t.Context(), cmd, func(r *Reply) error {
		if a, err := r.Array(); err != nil || len(a) != want {
			t.Errorf("%s: got %d, want %d (%v)", cmd.name, len(a), want, err)
		}
		return nil
	}))
}

func liveErrCode(t *testing.T, err error, code string) {
	t.Helper()
	var re RedisError
	if !errors.As(err, &re) || (code != "" && re.Code() != code) {
		t.Fatalf("got %v, want RedisError %q", err, code)
	}
}

func TestRedisCore(t *testing.T) {
	t.Run("Getters", func(t *testing.T) {
		c, key := liveRedis(t, "6.2")
		ctx, k := t.Context(), key("k")
		mustNoErr(t, c.Exec(ctx, Cmd("SET", k, "myvalue", "PX", 60000)))
		liveRange(t, c, Cmd("PTTL", k), 1, 60000)
		b, err := c.Bytes(ctx, Cmd("GET", k))
		liveEq(t, "myvalue", string(b), err)
		bb, err := c.BytesSlice(ctx, Cmd("MGET", k, key("missing")))
		if err != nil || len(bb) != 2 || string(bb[0]) != "myvalue" || bb[1] != nil {
			t.Fatal(bb, err)
		}
		mustErrIs(t, errOf(c.String(ctx, Cmd("GET", key("missing")))), ErrNil)
		mustErrIs(t, errOf(c.Strings(ctx, Cmd("MGET", k, key("missing")))), ErrTypeMismatch)
		liveErrCode(t, errOf(c.Bytes(ctx, Cmd("XXX", k))), "")
		liveIs(t, true)(c.OK(ctx, Cmd("SET", key("ok"), "1", "NX", "EX", 10)))
		liveIs(t, false)(c.OK(ctx, Cmd("SET", key("ok"), "2", "NX", "EX", 10)))
		liveIs(t, int64(5))(c.Int64(ctx, Cmd("INCRBY", key("num"), 5)))
		liveIs(t, 5.5)(c.Float64(ctx, Cmd("INCRBYFLOAT", key("num"), 0.5)))
		liveIs(t, true)(c.Bool(ctx, Cmd("EXISTS", key("num"))))
		mustNoErr(t, c.Exec(ctx, Cmd("HSET", key("hash"), []any{"a", "1", "b", 2})))
		m, err := c.StringMap(ctx, Cmd("HGETALL", key("hash")))
		if err != nil || m["a"] != "1" || m["b"] != "2" {
			t.Fatal(m, err)
		}
		mustNoErr(t, c.Exec(ctx, Cmd("ZADD", key("zset"), 2.0, "b", 1.0, "a")))
		var zms []ZMember
		mustNoErr(t, c.Scan(ctx, Cmd("ZRANGE", key("zset"), 0, -1, "WITHSCORES"), &zms))
		if !slices.Equal(zms, []ZMember{{"a", 1}, {"b", 2}}) {
			t.Fatal(zms)
		}
		var fvs []FieldValue
		mustNoErr(t, c.Scan(ctx, Cmd("HGETALL", key("hash")), &fvs))
		if len(fvs) != 2 || !slices.Contains(fvs, FieldValue{"a", "1"}) || !slices.Contains(fvs, FieldValue{"b", "2"}) {
			t.Fatal(fvs)
		}
		liveErrCode(t, errOf(c.Int64(ctx, Cmd("GET", key("hash")))), "WRONGTYPE")
		mustErrIs(t, c.Exec(ctx, Cmd("ZADD", key("zset"), map[string]float64{"10": 20})), ErrInvalidArgument)
		mustErrIs(t, c.Exec(ctx, Cmd("SET", key("ok"), "b", "NX")), ErrNil)
		mustNoErr(t, c.Exec(ctx, Cmd("EVAL", "redis.call('SET', KEYS[1], ARGV[1])", 1, key("ok"), "c")))
		liveIs(t, "c")(c.String(ctx, Cmd("GETDEL", key("ok"))))
		mustErrIs(t, c.Exec(ctx, Cmd("HELLO", 3)), ErrInvalidArgument)
		mustNoErr(t, c.Exec(ctx, Cmd("HELLO", 2)))
		mustNoErr(t, c.Exec(ctx, Cmd("SET", k, math.Copysign(0, -1))))
		if zero, err := c.Float64(ctx, Cmd("GET", k)); err != nil || zero != 0 || !math.Signbit(zero) {
			t.Fatalf("GET -0: %v, %v", zero, err)
		}
	})

	t.Run("ScanKeys", func(t *testing.T) {
		c, key := liveRedis(t, "6.2")
		ctx := t.Context()
		mustNoErr(t, c.Exec(ctx, Cmd("MSET", key("scan1"), "1", key("scan2"), "2")))
		var scanned []string
		for k, err := range c.ScanKeys(ctx, WithMatch(key("scan*")), WithCount(10)) {
			mustNoErr(t, err)
			scanned = append(scanned, k)
		}
		if len(scanned) != 2 {
			t.Fatalf("expect 2 scanned keys, got %v", scanned)
		}
	})

	t.Run("Scripts", func(t *testing.T) {
		c, key := liveRedis(t, "6.2")
		ctx := t.Context()
		mustNoErr(t, c.Exec(ctx, Cmd("SET", key("num"), 5.5)))
		var scVal float64
		mustNoErr(t, c.Scan(ctx, NewScript("return redis.call('GET', KEYS[1])").Cmd([]string{key("num")}), &scVal))
		liveEq(t, 5.5, scVal, nil)
		const message = "NOSCRIPT No matching script. Please use EVAL."
		script, k := NewScript("redis.call('INCR', KEYS[1]); return redis.error_reply('"+message+"')"), key("script-once")
		mustNoErr(t, c.LoadScript(ctx, script))
		for _, cmd := range []Command{script.Cmd([]string{k}), script.CmdSHA([]string{k})} {
			mustNoErr(t, c.Exec(ctx, Cmd("SET", k, 0)))
			if err := c.Exec(ctx, cmd); err != RedisError(message) {
				t.Fatalf("script error: %v", err)
			}
			liveIs(t, int64(1))(c.Int64(ctx, Cmd("GET", k)))
		}
	})

	t.Run("Numbers", func(t *testing.T) {
		c, key := liveRedis(t, "6.2")
		ctx := t.Context()
		read := func(cmd Command, want float64) {
			t.Helper()
			liveIs(t, want)(c.Float64(ctx, cmd))
			var sf float64
			mustNoErr(t, c.Scan(ctx, cmd, &sf))
			liveEq(t, want, sf, nil)
		}
		scores := map[string]float64{"inf": math.Inf(1), "-inf": math.Inf(-1), "0.1": 0.1, "3": 3, "1e300": 1e300, "1e-300": 1e-300, "1.5e20": 1.5e20, "2.5e-5": 2.5e-5, "123456789012345678": 123456789012345678, "-0.5": -0.5}
		z := key("z")
		for member, score := range scores {
			mustNoErr(t, c.Exec(ctx, Cmd("ZADD", z, score, member)))
			read(Cmd("ZSCORE", z, member), score)
		}
		for _, by := range []float64{0.1, -5.25, 1e300, 1.5e20, 2.5e-5, 12345678901234567} {
			name := strconv.FormatFloat(by, 'g', -1, 64)
			k := key("float:" + name)
			for _, pair := range [][2]Command{
				{Cmd("INCRBYFLOAT", k, by), Cmd("GET", k)},
				{Cmd("HINCRBYFLOAT", key("hash"), name, by), Cmd("HGET", key("hash"), name)},
			} {
				liveIs(t, by)(c.Float64(ctx, pair[0]))
				read(pair[1], by)
			}
		}
		mustNoErr(t, c.Exec(ctx, Cmd("SET", key("sum"), 10.5)))
		liveIs(t, 10.6)(c.Float64(ctx, Cmd("INCRBYFLOAT", key("sum"), 0.1)))
		read(Cmd("GET", key("sum")), 10.6)
		liveIs(t, int64(len(scores)))(c.Int64(ctx, Cmd("ZCARD", z)))
		read(Cmd("ZCARD", z), float64(len(scores)))
		freq, err := c.Int64(ctx, Cmd("OBJECT", "FREQ", z))
		var re RedisError
		if errors.As(err, &re) && strings.Contains(string(re), "LFU") {
			t.Logf("OBJECT FREQ: %v", err)
		} else if err != nil || freq < 0 {
			t.Errorf("OBJECT FREQ: %v, %v", freq, err)
		}
	})

	t.Run("LongLine", func(t *testing.T) {
		c, _ := liveRedis(t, "6.2")
		ctx, long := t.Context(), strings.Repeat("x", 70000)
		if err := c.Exec(ctx, Cmd("EVAL", "return redis.error_reply(string.rep('x',70000))", 0)); err != RedisError("ERR "+long) {
			t.Errorf("error_reply: %.40v", err)
		}
		liveIs(t, long)(c.String(ctx, Cmd("EVAL", "return redis.status_reply(string.rep('x',70000))", 0)))
		mustNoErr(t, c.Exec(ctx, Cmd("PING")))
	})

	t.Run("SessionCommands", func(t *testing.T) {
		_, key := liveRedis(t, "6.2")
		ctx, cli, k := t.Context(), openLive(t), key("db1")
		for _, cmd := range []Command{Cmd("SELECT", 1), Cmd("CLIENT", "SETNAME", "x")} {
			mustErrIs(t, cli.Exec(ctx, cmd), ErrInvalidArgument)
		}
		mustNoErr(t, cli.WithConn(ctx, func(c *Conn) error {
			mustNoErr(t, c.Exec(ctx, Cmd("SELECT", 1)))
			return c.Exec(ctx, Cmd("SET", k, "v", "EX", Seconds(time.Minute)))
		}))
		liveIs(t, int64(0))(cli.Int64(ctx, Cmd("EXISTS", k)))
		mustNoErr(t, cli.WithConn(ctx, func(c *Conn) error {
			mustNoErr(t, c.Exec(ctx, Cmd("SELECT", 1)))
			liveIs(t, int64(1))(c.Int64(ctx, Cmd("DEL", k)))
			return nil
		}))
		mustNoErr(t, cli.Exec(ctx, Cmd("HELLO")))
		dials := cli.Stats().Dials
		cid, err := cli.Int64(ctx, Cmd("CLIENT", "ID"))
		if err != nil || cid <= 0 || cli.Stats().Dials != dials {
			t.Fatalf("CLIENT ID: %d, %v, %+v", cid, err, cli.Stats())
		}
		mustErrIs(t, cli.Exec(ctx, Cmd("CLIENT", "KILL", "ID", cid, "SKIPME", "no")), ErrInvalidArgument)
		mustNoErr(t, cli.WithConn(ctx, func(c *Conn) error {
			return c.Exec(ctx, Cmd("CLIENT", "KILL", "ID", cid, "SKIPME", "no"))
		}))
		if next, err := cli.Int64(ctx, Cmd("CLIENT", "ID")); err != nil || next == cid {
			t.Fatalf("after CLIENT KILL: %d, %v", next, err)
		}
	})
}

const liveTTL = 90 * time.Second

func checkTTL(t *testing.T, c *Conn, key string, cmd Command) {
	t.Helper()
	lo, hi := liveTTL.Milliseconds()-5000, liveTTL.Milliseconds()
	if cmd.name == "" {
		liveRange(t, c, Cmd("PTTL", key), lo, hi)
		return
	}
	var left []int64
	mustNoErr(t, c.Scan(t.Context(), cmd, &left))
	if len(left) != 1 || left[0] < lo || left[0] > hi {
		t.Fatalf("%s: %vms; want [%d, %d]", cmd.name, left, lo, hi)
	}
}

func TestRedisExpiry(t *testing.T) {
	ex, px := Seconds(liveTTL), Milliseconds(liveTTL)
	t.Run("Units", func(t *testing.T) {
		c, key := liveRedis(t, "6.2")
		ctx, k := t.Context(), key("ttl")
		for _, cmd := range []Command{
			Cmd("SET", k, "v", "EX", ex), Cmd("SET", k, "v", "PX", px), Cmd("SETEX", k, ex, "v"),
			Cmd("PSETEX", k, px, "v"), Cmd("EXPIRE", k, ex), Cmd("PEXPIRE", k, px),
			Cmd("GETEX", k, "EX", ex), Cmd("GETEX", k, []any{"PX", px}),
		} {
			mustNoErr(t, c.Exec(ctx, Cmd("SET", k, "v")))
			mustNoErr(t, c.Exec(ctx, cmd))
			checkTTL(t, c, k, Command{})
		}
		mustNoErr(t, c.Exec(ctx, Cmd("SET", k, "v", "EX", ex)))
		for _, arg := range []any{liveTTL, Seconds(1500 * time.Millisecond), Seconds(60), Milliseconds(60)} {
			mustErrIs(t, c.Exec(ctx, Cmd("EXPIRE", k, arg)), ErrInvalidArgument)
			mustNoErr(t, c.Err())
		}
		liveErrCode(t, c.Exec(ctx, Cmd("EXPIRE", k, 1.5)), "")
		checkTTL(t, c, k, Command{})
		dump, err := c.Bytes(ctx, Cmd("DUMP", k))
		mustNoErr(t, err)
		mustNoErr(t, c.Exec(ctx, Cmd("RESTORE", k, px, dump, "REPLACE", "IDLETIME", ex)))
		liveRange(t, c, Cmd("OBJECT", "IDLETIME", k), 90, 95)
		checkTTL(t, c, k, Command{})
		mustNoErr(t, c.Exec(ctx, Cmd("EXPIRE", k, (30*24*time.Hour).Seconds())))
		liveRange(t, c, Cmd("TTL", k), 2591995, 2592000)
	})

	t.Run("StreamIdle", func(t *testing.T) {
		c, key := liveRedis(t, "6.2")
		ctx, s := t.Context(), key("claim")
		mustNoErr(t, c.Exec(ctx, Cmd("XGROUP", "CREATE", s, "g", "$", "MKSTREAM")))
		id, err := c.String(ctx, Cmd("XADD", s, "*", "f", "v"))
		mustNoErr(t, err)
		mustNoErr(t, c.Exec(ctx, Cmd("XREADGROUP", "GROUP", "g", "c1", "STREAMS", s, ">")))
		liveArrLen(t, c, Cmd("XCLAIM", s, "g", "c2", Milliseconds(time.Hour), id), 0)
		mustNoErr(t, c.WithReply(ctx, Cmd("XAUTOCLAIM", s, "g", "c2", Milliseconds(time.Hour), "0"), func(r *Reply) error {
			if a, err := r.Array(); err != nil || len(a) < 2 {
				return fmt.Errorf("XAUTOCLAIM: %d, %v", len(a), err)
			} else if claimed, err := a[1].Array(); err != nil || len(claimed) != 0 {
				return fmt.Errorf("XAUTOCLAIM claimed: %d, %v", len(claimed), err)
			}
			return nil
		}))
		if ids, err := c.Strings(ctx, Cmd("XCLAIM", s, "g", "c2", Milliseconds(0), id, "IDLE", Milliseconds(time.Hour), "JUSTID")); err != nil || len(ids) != 1 {
			t.Fatalf("XCLAIM IDLE: %v, %v", ids, err)
		}
		for idle, want := range map[time.Duration]int{30 * time.Minute: 1, 2 * time.Hour: 0} {
			liveArrLen(t, c, Cmd("XPENDING", s, "g", "IDLE", Milliseconds(idle), "-", "+", 10), want)
		}
		for _, lastIdle := range []bool{true, false} {
			opts := []any{"TIME", 1, "IDLE", 90000}
			if !lastIdle {
				opts = []any{"IDLE", 90000, "TIME", 1}
			}
			mustNoErr(t, c.Exec(ctx, Cmd("XCLAIM", s, "g", "c", 0, id, "FORCE", opts)))
			if idle, err := c.Int64(ctx, Cmd("EVAL", "return redis.call('XPENDING',KEYS[1],'g','-','+',1)[1][3]", 1, s)); err != nil || idle < 90000 || (idle < time.Hour.Milliseconds()) != lastIdle {
				t.Fatalf("claim %v: idle %dms, %v", opts, idle, err)
			}
		}
	})

	t.Run("HashField", func(t *testing.T) {
		c, key := liveRedis(t, "8.0")
		ctx, hk := t.Context(), key("httl")
		mustNoErr(t, c.Exec(ctx, Cmd("HSET", hk, "f", "v")))
		for _, cmd := range []Command{
			Cmd("HEXPIRE", hk, ex, "FIELDS", 1, "f"), Cmd("HPEXPIRE", hk, px, "FIELDS", 1, "f"),
			Cmd("HSETEX", hk, "EX", ex, "FIELDS", 1, "f", "v"), Cmd("HSETEX", hk, "PX", px, "FIELDS", 1, "f", "v"),
			Cmd("HGETEX", hk, "EX", ex, "FIELDS", 1, "f"), Cmd("HGETEX", hk, "PX", px, "FIELDS", 1, "f"),
			Cmd("HSETEX", hk, "FIELDS", 1, "f", "v", "EX", ex), Cmd("HGETEX", hk, "FIELDS", 1, "f", "PX", px),
		} {
			mustNoErr(t, c.Exec(ctx, Cmd("HPERSIST", hk, "FIELDS", 1, "f")))
			mustNoErr(t, c.Exec(ctx, cmd))
			checkTTL(t, c, hk, Cmd("HPTTL", hk, "FIELDS", 1, "f"))
		}
	})

	t.Run("MSetEx", func(t *testing.T) {
		c, key := liveRedis(t, "8.4")
		ctx, k := t.Context(), key("ttl")
		for _, cmd := range []Command{Cmd("MSETEX", 1, k, "v", "EX", ex), Cmd("MSETEX", 1, []any{k, "v"}, "PX", px)} {
			mustNoErr(t, c.Exec(ctx, Cmd("DEL", k)))
			mustNoErr(t, c.Exec(ctx, cmd))
			checkTTL(t, c, k, Command{})
		}
	})

	t.Run("IncrEx", func(t *testing.T) {
		c, key := liveRedis(t, "8.8")
		ctx, k := t.Context(), key("increx")
		mustNoErr(t, c.Exec(ctx, Cmd("INCREX", k, "BYINT", 3, "LBOUND", 0, "UBOUND", 10, "SATURATE", "EX", ex, "ENX")))
		liveIs(t, int64(3))(c.Int64(ctx, Cmd("GET", k)))
		checkTTL(t, c, k, Command{})
		mustNoErr(t, c.Exec(ctx, Cmd("INCREX", k, "PX", px)))
		checkTTL(t, c, k, Command{})
	})

	t.Run("SetMember", func(t *testing.T) {
		c, key := liveRedis(t, "8.12")
		ctx, k := t.Context(), key("set")
		for _, cmd := range []Command{
			Cmd("SADDEX", k, "EX", ex, "MEMBERS", 1, "EX"), Cmd("SEXPIRE", k, ex, "MEMBERS", 1, "EX"),
			Cmd("SPEXPIRE", k, px, "MEMBERS", 1, "EX"), Cmd("SEXPIREAT", k, time.Now().Add(liveTTL).Unix(), "MEMBERS", 1, "EX"),
			Cmd("SPEXPIREAT", k, time.Now().Add(liveTTL).UnixMilli(), "MEMBERS", 1, "EX"),
		} {
			mustNoErr(t, c.Exec(ctx, cmd))
			checkTTL(t, c, k, Cmd("SPTTL", k, "MEMBERS", 1, "EX"))
			mustNoErr(t, c.Exec(ctx, Cmd("SPERSIST", k, "MEMBERS", 1, "EX")))
		}
	})
}

func TestRedisBlockingAndPubSub(t *testing.T) {
	t.Run("Blocking", func(t *testing.T) {
		c, key := liveRedis(t, "6.2")
		ctx, q, stream := t.Context(), key("queue"), key("stream")
		var hook *hookConn
		short := dialLive(t, WithReadTimeout(50*time.Millisecond), WithNetDialer(func(ctx context.Context, network, addr string) (net.Conn, error) {
			nc, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			hook = &hookConn{Conn: nc}
			return hook, nil
		}))
		dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		mustNoErr(t, c.Exec(ctx, Cmd("RPUSH", q, "item")))
		got, err := short.Strings(dctx, Cmd("BLPOP", q, 0.3).Blocking())
		if err != nil || !slices.Equal(got, []string{q, "item"}) {
			t.Fatalf("BLPOP: %q, %v", got, err)
		}
		// Empty queue with Blocking() waits past the 50ms ReadTimeout until Redis returns nil at 150ms.
		if _, err := short.Strings(dctx, Cmd("BLPOP", q, 0.15).Blocking()); err != ErrNil {
			t.Fatalf("BLPOP empty Blocking: %v", err)
		}
		mustErrIs(t, short.Exec(ctx, Cmd("MULTI")), ErrInvalidArgument)
		popped := []string{"stale"}
		if err := short.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("BLPOP", q, 0)); return tx.ExecScan(&popped) }); err != nil || popped != nil {
			t.Fatalf("BLPOP 0 in Tx: %q, %v", popped, err)
		}
		mustNoErr(t, c.Exec(ctx, Cmd("XADD", stream, "*", "f", "v")))
		mustNoErr(t, short.Exec(dctx, Cmd("XREAD", "BLOCK", Milliseconds(300*time.Millisecond), "STREAMS", stream, "0-0").Blocking()))
		mustNoErr(t, short.Exec(ctx, Cmd("PING")))
		// Without Blocking(), an empty BLPOP hits the 50ms ReadTimeout with the conditional hint.
		nonBlocking := dialLive(t, WithReadTimeout(50*time.Millisecond))
		if _, err := nonBlocking.Strings(dctx, Cmd("BLPOP", q, 1)); !errors.Is(err, os.ErrDeadlineExceeded) || !strings.Contains(err.Error(), "Command.Blocking") {
			t.Fatalf("non-blocking BLPOP timeout: %v", err)
		}
		cctx, ccancel := context.WithCancel(ctx)
		defer ccancel()
		hook.afterWrite = func(b []byte) {
			if bytes.Contains(b, []byte("BLPOP")) {
				ccancel()
			}
		}
		if err := errOf(short.Strings(cctx, Cmd("BLPOP", q, 0).Blocking())); err != context.Canceled || short.Err() == nil {
			t.Fatalf("BLPOP 0 cancel: %v, conn %v", err, short.Err())
		}
	})

	t.Run("BlockingMoves", func(t *testing.T) {
		c, key := liveRedis(t, "8.12")
		ctx := t.Context()
		listSrc, listDst := key("list"), key("listdst")
		zsetSrc, zsetDst := key("zset"), key("zsetdst")
		mustNoErr(t, c.Exec(ctx, Cmd("RPUSH", listSrc, "a", "b")))
		mustNoErr(t, c.Exec(ctx, Cmd("ZADD", zsetSrc, 1, "m1", 2, "m2")))
		for _, cmd := range []Command{
			Cmd("BLMOVEM", listSrc, listDst, "LEFT", "RIGHT", 0.15, "COUNT", 2, "BULK").Blocking(),
			Cmd("BZMOVE", zsetSrc, zsetDst, "MIN", 0.15, "COUNT", 2).Blocking(),
		} {
			conn := dialLive(t, WithReadTimeout(50*time.Millisecond))
			dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			mustNoErr(t, conn.Exec(dctx, cmd))
			cancel()
			mustNoErr(t, conn.Exec(ctx, Cmd("PING")))
		}
	})

	t.Run("PubSub", func(t *testing.T) {
		c, key := liveRedis(t, "6.2")
		ctx, cli := t.Context(), openLive(t)
		ch1, ch2 := key("ch1"), key("ch2")
		sub, err := cli.Subscribe(ctx, ch1, ch2)
		mustNoErr(t, err)
		defer sub.Close()
		liveIs(t, int64(1))(c.Int64(ctx, Cmd("PUBLISH", ch2, "hello")))
		liveIs(t, Message{Channel: ch2, Payload: "hello"})(sub.Receive(ctx))
		psub, err := cli.PSubscribe(ctx, key("ch*"))
		mustNoErr(t, err)
		defer psub.Close()
		liveIs(t, int64(2))(c.Int64(ctx, Cmd("PUBLISH", ch1, "world")))
		liveIs(t, Message{Channel: ch1, Pattern: key("ch*"), Payload: "world"})(psub.Receive(ctx))
		liveIs(t, Message{Channel: ch1, Payload: "world"})(sub.Receive(ctx))
		if st := cli.Stats(); st.Open != 0 || st.Dials != 0 {
			t.Fatalf("Subscription took pooled conn: %+v", st)
		}
	})
}

func TestRedisBatches(t *testing.T) {
	t.Run("Pipeline", func(t *testing.T) {
		_, key := liveRedis(t, "6.2")
		ctx, cli, k := t.Context(), openLive(t), key("k")
		pipe := func(c context.Context, fn func(Pipeline) error) error {
			return cli.WithConn(ctx, func(conn *Conn) error { return conn.Pipeline(c, fn) })
		}
		mustNoErr(t, pipe(ctx, func(p Pipeline) error { p.Send(Cmd("SET", k, "sent", "EX", Seconds(time.Minute))); return nil }))
		child, cancel := context.WithCancel(ctx)
		defer cancel()
		mustErrIs(t, pipe(child, func(p Pipeline) error { p.Send(Cmd("SET", k, "canceled")); cancel(); return nil }), context.Canceled)
		liveIs(t, "sent")(cli.String(ctx, Cmd("GET", k)))
		mustErrIs(t, pipe(ctx, func(p Pipeline) error {
			p.Send(Cmd("SET", k, "subscribed"))
			p.Send(Cmd("SUBSCRIBE", key("ch1")))
			p.Send(Cmd("SET", k, "after"))
			return nil
		}), ErrInvalidArgument)
		liveIs(t, "subscribed")(cli.String(ctx, Cmd("GET", k)))
	})

	t.Run("Tx", func(t *testing.T) {
		c, key := liveRedis(t, "6.2")
		ctx, cli, own, k, num := t.Context(), openLive(t), dialLive(t), key("k"), key("num")
		err := cli.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("SET", k, "text")); tx.Send(Cmd("INCR", k)); return nil })
		var re RedisError
		if !errors.As(err, &re) || !strings.HasPrefix(string(re), "ERR value is not an integer") {
			t.Fatalf("Tx INCR error: %v", err)
		}
		liveIs(t, "text")(cli.String(ctx, Cmd("GET", k)))
		watches := map[string]func([]string, func(*Conn) error) error{
			"Client": func(keys []string, fn func(*Conn) error) error { return cli.Watch(ctx, keys, fn) },
			"Conn":   func(keys []string, fn func(*Conn) error) error { return own.Watch(ctx, keys, fn) },
		}
		for _, change := range []bool{true, false} {
			for name, watch := range watches {
				mustNoErr(t, c.Exec(ctx, Cmd("SET", num, 0)))
				var result int64
				err = watch([]string{num}, func(wc *Conn) error {
					if change {
						mustNoErr(t, c.Exec(ctx, Cmd("SET", num, 1)))
					}
					return wc.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("INCRBY", num, float64(1<<60))); return tx.ExecScan(&result) })
				})
				if change && err != ErrTxAborted || !change && (err != nil || result != 1<<60) {
					t.Fatalf("%s Watch changed=%v: %v, %d", name, change, err, result)
				}
			}
		}
		liveIs(t, int64(1<<60))(cli.Int64(ctx, Cmd("GET", num)))
		mustNoErr(t, own.Watch(ctx, []string{num}, func(*Conn) error { return nil }))
		mustNoErr(t, c.Exec(ctx, Cmd("SET", num, 2)))
		mustNoErr(t, own.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("GET", num)); return nil }))
	})
}
