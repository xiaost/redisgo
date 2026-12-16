package redisgo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestErrorReplyComparableAndCode(t *testing.T) {
	var e1, e2, e3, e4 error = RedisError("WRONGTYPE Operation against a key holding the wrong kind of value"),
		RedisError("WRONGTYPE Operation against a key holding the wrong kind of value"),
		RedisError("NOSCRIPT_CUSTOM foo"), RedisError("NOSCRIPT")

	if e1 != e2 || e1 == e3 || map[error]int{e1: 1, e3: 2}[e2] != 1 {
		t.Fatalf("equality/map mismatch: e1==e2:%v e1==e3:%v", e1 == e2, e1 == e3)
	}
	for _, tc := range []struct{ err, want string }{
		{string(e1.(RedisError)), "WRONGTYPE"}, {string(e3.(RedisError)), "NOSCRIPT_CUSTOM"}, {string(e4.(RedisError)), "NOSCRIPT"},
	} {
		if got := RedisError(tc.err).Code(); got != tc.want {
			t.Fatalf("Code()=%q, want %q", got, tc.want)
		}
	}
	if allocs := testing.AllocsPerRun(200, func() {
		if RedisError("WRONGTYPE wrong type").Code() != "WRONGTYPE" {
			t.Fatal("bad code")
		}
	}); allocs != 0 {
		t.Fatalf("Code() allocs=%v", allocs)
	}
}

func TestReplyParseAndTypes(t *testing.T) {
	const resp = "+OK\r\n-ERR boom\r\n:-42\r\n$5\r\nhello\r\n$0\r\n\r\n$-1\r\n*-1\r\n*0\r\n*3\r\n$1\r\na\r\n:1\r\n*2\r\n+x\r\n$-1\r\n"
	for _, chunk := range []int{0, 1, 3, 7} {
		c := newTestConn(resp, chunk)
		var copied []byte
		mustNoErr(t, recvReply(c, func(r *Reply) error {
			if r.Type() != ReplySimpleString || !r.IsOK() || r.Err() != nil {
				return fmt.Errorf("expect +OK, got %v", r.Type())
			}
			return nil
		}))
		called := false
		if err := recvReply(c, func(*Reply) error { called = true; return nil }); called ||
			err != RedisError("ERR boom") || err.(RedisError).Code() != "ERR" {
			t.Fatalf("chunk=%d: -ERR called=%v err=%v", chunk, called, err)
		}
		for i, step := range []func(*Reply) error{
			func(r *Reply) error {
				if v, err := r.Int64(); r.Type() != ReplyInteger || err != nil || v != -42 {
					return fmt.Errorf("int=%d err=%v type=%v", v, err, r.Type())
				}
				return nil
			},
			func(r *Reply) error {
				raw, err := r.RawBytes()
				if r.Type() != ReplyBulkString || err != nil || string(raw) != "hello" {
					return fmt.Errorf("raw=%q err=%v type=%v", raw, err, r.Type())
				}
				copied, err = r.Bytes()
				return err
			},
			func(r *Reply) error {
				if b, err := r.Bytes(); err != nil || b == nil || len(b) != 0 {
					return fmt.Errorf("empty bulk: %#v %v", b, err)
				}
				return nil
			},
			func(r *Reply) error {
				_, err := r.String()
				ok, okErr := r.OK()
				if r.Type() != ReplyNil || !r.IsNil() || r.Err() != nil || err != ErrNil || okErr != nil || ok {
					return fmt.Errorf("nil bulk: type=%v err=%v ok=%t okErr=%v", r.Type(), err, ok, okErr)
				}
				return nil
			},
			func(r *Reply) error {
				if aa, err := r.Array(); !r.IsNil() || r.Err() != nil || aa != nil || err != ErrNil {
					return fmt.Errorf("nil array: %v %v", aa, err)
				}
				return nil
			},
			func(r *Reply) error {
				if aa, err := r.Array(); r.Type() != ReplyArray || err != nil || aa == nil || len(aa) != 0 {
					return fmt.Errorf("empty array: %v %v", aa, err)
				}
				return nil
			},
			func(r *Reply) error {
				aa, err := r.Array()
				s, _ := aa[0].String()
				v, _ := aa[1].Int64()
				if inner, ierr := aa[2].Array(); err != nil || len(aa) != 3 || s != "a" || v != 1 || ierr != nil || len(inner) != 2 || !inner[1].IsNil() {
					return fmt.Errorf("nested: len=%d err=%v s=%q i=%d inner=%v ierr=%v", len(aa), err, s, v, inner, ierr)
				}
				return nil
			},
		} {
			if err := recvReply(c, step); err != nil {
				t.Fatalf("chunk=%d step=%d: %v", chunk, i, err)
			}
		}
		if string(copied) != "hello" {
			t.Fatalf("chunk=%d: copied corrupted: %q", chunk, copied)
		}
		mustErrIs(t, recvReply(c, func(*Reply) error { return nil }), io.EOF)
		c.Close()
	}
}

func TestReplyMalformed(t *testing.T) {
	for _, in := range []string{
		"$-2\r\n", "*-2\r\n", "$9223372036854775807\r\n", "*9223372036854775807\r\n",
		"$536870913\r\n", "$abc\r\n", "$1x\r\n", ":1.5\r\n", "?\r\n", "\r\n",
		"$3\r\nabcde\r\n", "$+1\r\nx\r\n", "*+0\r\n", "*-0\r\n", "$-01\r\n",
	} {
		c := newTestConn(in+"+OK\r\n", 0)
		mustErrIs(t, recvReply(c, func(*Reply) error { return nil }), ErrProtocol)
		mustErrIs(t, c.Err(), ErrProtocol)
		c.Close()
	}
}

func TestParseIntAndMaxDepth(t *testing.T) {
	for _, s := range []string{
		"0", "-0", "+0", "7", "-1", "+1", "007", "123456789012345678", "-12345678901234567",
		"+12345678901234567", "1234567890123456789", "9223372036854775807", "-9223372036854775808", "+9223372036854775807",
	} {
		want, _ := strconv.ParseInt(s, 10, 64)
		if n, err := parseInt([]byte(s)); err != nil || n != want {
			t.Errorf("%q: %d %v, want %d", s, n, err, want)
		}
	}
	for _, s := range []string{
		"", "-", "+", "+-1", "-+1", "1-", "--1", "++1", " 1", "1 ", "0x1", "1.0",
		"9223372036854775808", "-9223372036854775809", "+9223372036854775808",
	} {
		_, err := parseInt([]byte(s))
		mustErrIs(t, err, ErrProtocol)
	}

	nested := func(depth int) string { return strings.Repeat("*1\r\n", depth) + ":1\r\n" }
	c := newTestConn(nested(maxDepth)+"+OK\r\n", 0)
	defer c.Close()
	mustNoErr(t, recvReply(c, func(*Reply) error { return nil }))
	mustNoErr(t, recvReply(c, func(r *Reply) error {
		if !r.IsOK() {
			t.Fatal("expect OK")
		}
		return nil
	}))
	for _, depth := range []int{maxDepth + 1, 1 << 20} {
		c2 := newTestConn(nested(depth), 0)
		mustErrIs(t, recvReply(c2, func(*Reply) error { return nil }), ErrProtocol)
		c2.Close()
	}
}

func TestReplyReuseNoAllocAndBoundedMemory(t *testing.T) {
	const one = "*2\r\n*2\r\n+a\r\n$1\r\nb\r\n*1\r\n:1\r\n"
	c := newTestConn(strings.Repeat(one, 64), 0)
	defer c.Close()
	mustNoErr(t, recvReply(c, func(*Reply) error { return nil }))
	buf := &c.br.b[0]
	if allocs := testing.AllocsPerRun(32, func() {
		mustNoErr(t, recvReply(c, func(r *Reply) error {
			if aa, err := r.Array(); err != nil || len(aa) != 2 {
				t.Fatal(len(aa), err)
			}
			return nil
		}))
	}); allocs != 0 || &c.br.b[0] != buf {
		t.Fatalf("allocs=%v sameBuf=%v", allocs, &c.br.b[0] == buf)
	}

	inner := strings.Repeat(":1\r\n", 2*maxArrayPrealloc)
	c2 := newTestConn(tcmd(fmt.Sprintf("*%d\r\n%s", 2*maxArrayPrealloc, inner))+"+OK\r\n", 0)
	defer c2.Close()
	mustNoErr(t, c2.Exec(context.Background(), Cmd("EVAL", "return {{1}}", 0)))
	if aa := c2.reply.array[:cap(c2.reply.array)]; len(aa) == 0 || cap(aa[0].array) > maxArrayPrealloc {
		t.Fatalf("nested cap=%d", cap(aa[0].array))
	}

	// Individual arrays <= maxArrayPrealloc (1024) but total nested > maxNested (4096) are trimmed.
	one1024 := fmt.Sprintf("*%d\r\n%s", maxArrayPrealloc, strings.Repeat(":1\r\n", maxArrayPrealloc))
	c3 := newTestConn("*5\r\n"+strings.Repeat(one1024, 5), 0)
	defer c3.Close()
	mustNoErr(t, c3.Exec(context.Background(), Cmd("EVAL", "return {}", 0)))
	if cap(c3.reply.array) != 0 {
		t.Fatalf("nested > maxNested not trimmed: cap=%d", cap(c3.reply.array))
	}
}

func TestReplyScanTopLevelCollectionsAndScanElements(t *testing.T) {
	ctx := context.Background()
	resp := tcmd(tstr("a"), tstr("b")) + "*0\r\n" +
		tcmd(tstr("f1"), tstr("v1"), tstr("f2"), tstr("v2")) +
		tcmd(":1\r\n", ":0\r\n", ":1\r\n") +
		tcmd(tstr("10"), "$-1\r\n", tstr("30")) +
		tcmd(tstr("k1"), "$-1\r\n", tstr("k3")) +
		tcmd(tstr("1.5"), "$-1\r\n") +
		tcmd(tstr("alice"), ":30\r\n", "$-1\r\n") +
		"$-1\r\n$-1\r\n" + tcmd(tcmd(tstr("x"), tstr("y")))
	c := newTestConn(resp, 0)
	defer c.Close()

	var members, empty, nested []string
	var hm map[string]string
	var hits []bool
	var optInts []Optional[int64]
	var optStrs []Optional[string]
	var optFloats []Optional[float64]
	var name, plain string
	var age int
	optNick := Optional[string]{Valid: true}
	optMiss := Optional[string]{Value: "old", Valid: true}

	mustNoErr(t, c.Scan(ctx, Cmd("SMEMBERS", "s"), &members))
	mustNoErr(t, c.Scan(ctx, Cmd("SMEMBERS", "empty"), &empty))
	mustNoErr(t, c.Scan(ctx, Cmd("HGETALL", "h"), &hm))
	mustNoErr(t, c.Scan(ctx, Cmd("SMISMEMBER", "s", 1, 2, 3), &hits))
	mustNoErr(t, c.Scan(ctx, Cmd("MGET", "a", "b", "c"), &optInts))
	mustNoErr(t, c.Scan(ctx, Cmd("MGET", "a", "b", "c"), &optStrs))
	mustNoErr(t, c.Scan(ctx, Cmd("ZMSCORE", "z", "m1", "m2"), &optFloats))
	mustNoErr(t, c.Scan(ctx, Cmd("HMGET", "u:1", "name", "age", "nick"), &name, &age, &optNick))
	mustNoErr(t, c.Scan(ctx, Cmd("GET", "missing"), &optMiss))
	if err := c.Scan(ctx, Cmd("GET", "missing"), &plain); err != ErrNil {
		t.Fatalf("nil plain: %v", err)
	}
	mustNoErr(t, c.WithReply(ctx, Cmd("LRANGE", "k", 0, -1), func(r *Reply) error { return r.ScanElements(&nested) }))
	if len(members) != 2 || members[0] != "a" || members[1] != "b" ||
		empty == nil || len(empty) != 0 || hm["f1"] != "v1" || hm["f2"] != "v2" ||
		len(hits) != 3 || !hits[0] || hits[1] || !hits[2] ||
		len(optInts) != 3 || optInts[0] != (Optional[int64]{10, true}) || optInts[1].Valid || optInts[2] != (Optional[int64]{30, true}) ||
		len(optStrs) != 3 || optStrs[0] != (Optional[string]{"k1", true}) || optStrs[1].Valid || optStrs[2] != (Optional[string]{"k3", true}) ||
		len(optFloats) != 2 || optFloats[0] != (Optional[float64]{1.5, true}) || optFloats[1].Valid ||
		name != "alice" || age != 30 || optNick.Valid || optMiss.Valid || optMiss.Value != "" ||
		len(nested) != 2 || nested[0] != "x" || nested[1] != "y" {
		t.Fatalf("scan collections mismatch: %v %#v %v %v %+v %+v %+v %q %d %+v %+v %v",
			members, empty, hm, hits, optInts, optStrs, optFloats, name, age, optNick, optMiss, nested)
	}
}

func TestScanCountsElements(t *testing.T) {
	const (
		reply    = "*4\r\n:7\r\n$-1\r\n*2\r\n+OK\r\n+fine\r\n+last\r\n"
		errReply = "*4\r\n:7\r\n$-1\r\n*2\r\n+OK\r\n-ERR first\r\n-ERR second\r\n"
	)
	for _, scan := range []struct {
		name string
		read func(*Reply, ...any) error
	}{{"Scan", (*Reply).Scan}, {"ScanElements", (*Reply).ScanElements}} {
		t.Run(scan.name, func(t *testing.T) {
			conn := newTestConn(strings.Repeat(reply, 4)+strings.Repeat(errReply, 4)+"*2\r\n:9\r\n*1\r\n$-1\r\n", 1)
			defer conn.Close()
			var first int
			var strs []string
			for _, dest := range [][]any{nil, {&first}, {&first, nil, nil, nil, nil}} {
				err := recvReply(conn, func(r *Reply) error { return scan.read(r, dest...) })
				if scan.name == "Scan" && len(dest) == 0 {
					if err != errNoDest {
						t.Errorf("0 dests: err=%v, want %v", err, errNoDest)
					}
					continue
				}
				want := fmt.Sprintf("redisgo: type mismatch: Scan into %d destinations, one per element, got an array of 4 elements", len(dest))
				if !errors.Is(err, ErrTypeMismatch) || err.Error() != want || first != 0 {
					t.Errorf("%d dests: first=%d err=%v", len(dest), first, err)
				}
			}
			if err := recvReply(conn, func(r *Reply) error { return scan.read(r, &first, 1) }); !errors.Is(err, ErrInvalidArgument) ||
				!strings.HasPrefix(err.Error(), "redisgo: invalid argument: dest[1] (int): not a pointer") {
				t.Errorf("wrong count and dest: %v", err)
			}
			for _, dest := range [][]any{{&first}, {&first, nil}} {
				if err := recvReply(conn, func(r *Reply) error { return scan.read(r, dest...) }); err != RedisError("ERR first") || first != 0 {
					t.Errorf("%d dests err: first=%d err=%v", len(dest), first, err)
				}
			}
			if err := recvReply(conn, func(r *Reply) error { return scan.read(r, &strs, nil, nil, nil) }); err != RedisError("ERR first") {
				t.Errorf("mismatch before error: %v", err)
			}
			if err := recvReply(conn, func(r *Reply) error { return scan.read(r, &first, nil, nil, nil) }); err != RedisError("ERR first") || first != 7 {
				t.Errorf("4 dests err: first=%d err=%v", first, err)
			}
			first = 0
			if err := recvReply(conn, func(r *Reply) error { return scan.read(r, &first, nil) }); err != nil || first != 9 {
				t.Fatalf("skipped nil: first=%d err=%v", first, err)
			}
		})
	}
}

func TestScanBytesAndOptionalNilReset(t *testing.T) {
	ctx := context.Background()
	c := newTestConn(tcmd(tstr("abc"), "$-1\r\n", tstr("defg"))+tstr("copy")+tstr("next"), 0)
	defer c.Close()

	buf := make([]byte, 0, 16)
	ptr := &buf[:cap(buf)][0]
	opt := Optional[[]byte]{Value: buf}
	mustNoErr(t, c.WithReply(ctx, Cmd("MGET", "a", "b", "c"), func(r *Reply) error {
		aa, _ := r.Array()
		if err := aa[0].Scan(&opt); err != nil || !opt.Valid || string(opt.Value) != "abc" {
			return fmt.Errorf("elem 0: %+v %v", opt, err)
		}
		if err := aa[1].Scan(&opt); err != nil || opt.Valid || cap(opt.Value) != 16 {
			return fmt.Errorf("elem 1: %+v cap=%d %v", opt, cap(opt.Value), err)
		}
		if err := aa[2].Scan(&opt); err != nil || !opt.Valid || string(opt.Value) != "defg" {
			return fmt.Errorf("elem 2: %+v %v", opt, err)
		}
		return nil
	}))
	if &opt.Value[:cap(opt.Value)][0] != ptr {
		t.Fatalf("Optional[[]byte] reallocated")
	}

	var raw, raw2 []byte
	mustNoErr(t, c.Scan(ctx, Cmd("GET", "k"), &raw))
	raw[0] = 'X'
	mustNoErr(t, c.Scan(ctx, Cmd("GET", "k"), &raw2))
	if string(raw2) != "next" || string(raw) != "Xopy" {
		t.Fatalf("raw=%q raw2=%q", raw, raw2)
	}

	os, ob, oi, oi64, ou, of, obo := Optional[string]{"s", true}, Optional[[]byte]{[]byte("b"), true},
		Optional[int]{1, true}, Optional[int64]{2, true}, Optional[uint64]{3, true}, Optional[float64]{4, true}, Optional[bool]{true, true}
	c2 := newTestConn("*7\r\n"+strings.Repeat("$-1\r\n", 7), 0)
	defer c2.Close()
	mustNoErr(t, c2.Scan(ctx, Cmd("MGET", "a", "b", "c", "d", "e", "f", "g"), &os, &ob, &oi, &oi64, &ou, &of, &obo))
	if ob.Valid || len(ob.Value) != 0 {
		t.Errorf("Optional[[]byte]: %+v", ob)
	}
	for _, got := range []any{os, oi, oi64, ou, of, obo} {
		if !reflect.ValueOf(got).IsZero() {
			t.Errorf("%T: %+v after nil", got, got)
		}
	}
}

func TestScanPairs(t *testing.T) {
	ctx := context.Background()
	zrange := "*4\r\n" + tstr("u2") + tstr("-2.25") + tstr("u1") + tstr("1.5")
	hgetall := "*4\r\n" + tstr("name") + tstr("alice") + tstr("nick") + tstr("")
	c := newTestConn(zrange+hgetall+"*0\r\n*0\r\n*-1\r\n*3\r\n"+tstr("a")+tstr("1")+tstr("b")+
		"*2\r\n"+tstr("a")+tstr("x")+"*2\r\n"+zrange+"*-1\r\n", 0)
	defer c.Close()

	var zms []ZMember
	var fvs []FieldValue
	mustNoErr(t, c.Scan(ctx, Cmd("ZRANGE", "r", 0, -1, "WITHSCORES"), &zms))
	mustNoErr(t, c.Scan(ctx, Cmd("HGETALL", "u"), &fvs))
	if len(zms) != 2 || zms[0] != (ZMember{"u2", -2.25}) || zms[1] != (ZMember{"u1", 1.5}) ||
		len(fvs) != 2 || fvs[0] != (FieldValue{"name", "alice"}) || fvs[1] != (FieldValue{"nick", ""}) {
		t.Fatalf("pairs: zms=%+v fvs=%+v", zms, fvs)
	}
	zms, fvs = nil, nil
	mustNoErr(t, c.Scan(ctx, Cmd("ZRANGE", "n", 0, -1, "WITHSCORES"), &zms))
	mustNoErr(t, c.Scan(ctx, Cmd("HGETALL", "n"), &fvs))
	if zms == nil || len(zms) != 0 || fvs == nil || len(fvs) != 0 {
		t.Fatalf("empty pairs: %#v %#v", zms, fvs)
	}
	if err := c.Scan(ctx, Cmd("ZRANGE", "nil"), &zms); err != ErrNil {
		t.Fatalf("nil: %v", err)
	}
	for _, tc := range []struct {
		cmd  Command
		dest any
		want string
	}{
		{Cmd("HGETALL", "odd"), &fvs, "dest[0] (*[]redisgo.FieldValue): expected an array of pairs, got one of an odd length: use Strings"},
		{Cmd("ZRANGE", "bad", 0, -1, "WITHSCORES"), &zms, "dest[0] (*[]redisgo.ZMember): expected a float, got a bulk string that is not one"},
	} {
		if err := c.Scan(ctx, tc.cmd, tc.dest); err == nil || err.Error() != "redisgo: type mismatch: "+tc.want {
			t.Fatalf("%v: %v", tc.dest, err)
		}
	}
	fvs = []FieldValue{{"stale", "stale"}}
	if err := c.WithReply(ctx, Cmd("LRANGE", "k", 0, -1), func(r *Reply) error { return r.ScanElements(&zms, &fvs) }); err != nil || fvs != nil || len(zms) != 2 || zms[0].Member != "u2" {
		t.Fatalf("ScanElements pairs: %+v %+v %v", zms, fvs, err)
	}

	c2 := newTestConn("*2\r\n"+tstr("zset")+"*2\r\n*2\r\n"+tstr("a")+tstr("1")+"*2\r\n"+tstr("b")+tstr("2.5")+
		"*2\r\n"+tstr("zset")+"*1\r\n*2\r\n"+tstr("c")+tstr("3")+"*2\r\n"+tstr("zset")+"$-1\r\n"+
		"*2\r\n*2\r\n"+tstr("a")+tstr("1")+"*3\r\n"+tstr("b")+tstr("2")+tstr("c")+
		"*2\r\n*2\r\n"+tstr("a")+tstr("1")+tstr("b")+"*1\r\n*2\r\n$-1\r\n"+tstr("1")+"*1\r\n*2\r\n"+tstr("a")+tstr("x"), 0)
	defer c2.Close()
	var key string
	mustNoErr(t, c2.Scan(ctx, Cmd("ZMPOP", 1, "zset", "MIN", "COUNT", 2), &key, &zms))
	if key != "zset" || len(zms) != 2 || zms[0] != (ZMember{"a", 1}) || zms[1] != (ZMember{"b", 2.5}) {
		t.Fatalf("ZMPOP: %q %+v", key, zms)
	}
	mustNoErr(t, c2.Scan(ctx, Cmd("BZMPOP", 0, 1, "zset", "MIN"), &key, &zms))
	if len(zms) != 1 || zms[0] != (ZMember{"c", 3}) {
		t.Fatalf("BZMPOP: %+v", zms)
	}
	if err := c2.Scan(ctx, Cmd("ZMPOP", 1, "zset", "MIN"), &key, &zms); err != nil || zms != nil {
		t.Fatalf("nil elem: %+v %v", zms, err)
	}
	for _, want := range []string{
		"dest[0] (*[]redisgo.ZMember): expected an array of a member and a score, got another array",
		"dest[0] (*[]redisgo.ZMember): expected an array, got a bulk string",
		"dest[0] (*[]redisgo.ZMember): expected an array of pairs, got one with a nil element",
		"dest[0] (*[]redisgo.ZMember): expected a float, got a bulk string that is not one",
	} {
		if err := c2.Scan(ctx, Cmd("ZMPOP", 1, "zset", "MIN"), &zms); !errors.Is(err, ErrTypeMismatch) || err.Error() != "redisgo: type mismatch: "+want {
			t.Fatalf("got %v, want %s", err, want)
		}
	}

	c3 := newTestConn("*2\r\n$-1\r\n"+tstr("1")+"*2\r\n"+tstr("m")+"$-1\r\n*2\r\n-ERR boom\r\n"+tstr("v")+"*2\r\n"+tstr("f")+"-ERR boom\r\n*2\r\n"+tstr("bulk")+"*0\r\n", 0)
	defer c3.Close()
	for range 2 {
		mustErrIs(t, c3.Scan(ctx, Cmd("ZRANGE", "r", 0, -1, "WITHSCORES"), &zms), ErrTypeMismatch)
	}
	for range 2 {
		mustErrIs(t, c3.Scan(ctx, Cmd("HGETALL", "u"), &fvs), RedisError("ERR boom"))
	}
	if err := c3.WithReply(ctx, Cmd("LRANGE", "k", 0, -1), func(r *Reply) error { return r.ScanElements(&fvs, &zms) }); !errors.Is(err, ErrTypeMismatch) ||
		!strings.Contains(err.Error(), "dest[0] (*[]redisgo.FieldValue): expected an array, got a bulk string") {
		t.Fatalf("non-array elem: %v", err)
	}
}

func TestScanInvalidDestinations(t *testing.T) {
	ctx := context.Background()
	script := NewScript("return redis.call('INCR', KEYS[1])")
	for _, clientMode := range []bool{false, true} {
		for _, tc := range []struct {
			name string
			cmd  Command
		}{{"cmd", Cmd("INCR", "c")}, {"script", script.Cmd([]string{"c"})}, {"sha", script.CmdSHA([]string{"c"})}} {
			wire := &scriptedConn{data: []byte(":1\r\n")}
			conn, _ := NewConn(wire)
			scan := conn.Scan
			if clientMode {
				cli, _ := Open("", WithDialer(func(context.Context) (*Conn, error) { return conn, nil }))
				defer cli.Close()
				scan = cli.Scan
			} else {
				defer conn.Close()
			}
			var value int64
			for _, inv := range []struct {
				dest []any
				want string
			}{
				{[]any{new(time.Duration)}, "dest[0] (*time.Duration): no unit"},
				{[]any{&value, nil, (*string)(nil)}, "dest[2] (*string): nil pointer"},
				{[]any{1}, "dest[0] (int): not a pointer"},
			} {
				if err := scan(ctx, tc.cmd, inv.dest...); !errors.Is(err, ErrInvalidArgument) ||
					!strings.Contains(err.Error(), inv.want) || wire.written.Len() != 0 || wire.off != 0 || conn.pd != 0 {
					t.Fatalf("%t/%s: err=%v sent=%q", clientMode, tc.name, err, wire.written.String())
				}
			}
			if err := scan(ctx, tc.cmd, &value); err != nil || value != 1 {
				t.Fatalf("%t/%s valid: %d %v", clientMode, tc.name, value, err)
			}
		}
	}

	busy := newTestConn("", 0)
	_ = sendRaw(busy, "PING")
	if err := busy.Scan(ctx, Cmd("INCR", "c"), new(time.Duration)); !errors.Is(err, ErrInvalidArgument) || busy.pd != 1 {
		t.Fatalf("busy: %v", err)
	}
	_ = busy.Close()
	if err := busy.Scan(ctx, Cmd("INCR", "c"), new(time.Duration)); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("closed: %v", err)
	}

	var values []int32
	var first int
	for _, tc := range []struct {
		wire, want string
		dest       []any
	}{
		{"*0\r\n", "dest[0] (*[]int32)", []any{&values}},
		{"*1\r\n:1\r\n", "dest[0] (*[]int32)", []any{&values}},
		{":1\r\n", "dest[1] (*int): nil pointer", []any{&first, (*int)(nil)}},
	} {
		c := newTestConn(tc.wire, 0)
		err := recvReply(c, func(r *Reply) error { return r.Scan(tc.dest...) })
		c.Close()
		if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("short %q: %v", tc.wire, err)
		}
	}

	cNil, _ := NewConn(&FakeConn{reply: []byte("$-1\r\n")}, WithReadTimeout(0), WithWriteTimeout(0))
	defer cNil.Close()
	var small int32
	var s string
	var opt Optional[string]
	var list []string
	const (
		unsup  = ": unsupported type: scan into "
		conv   = " and convert"
		unix   = ": a Unix time or text: scan into "
		anyT   = "a type that Reply.Scan lists"
		nilPtr = ": nil pointer: point it at a variable"
	)
	for _, tc := range []struct {
		dest []any
		want string
	}{
		{[]any{&small}, "dest[0] (*int32)" + unsup + "int64" + conv},
		{[]any{new(uint)}, "dest[0] (*uint)" + unsup + "uint64" + conv},
		{[]any{new(float32)}, "dest[0] (*float32)" + unsup + "float64" + conv},
		{[]any{new(testStatus)}, "dest[0] (*redisgo.testStatus)" + unsup + "string" + conv},
		{[]any{new(testRaw)}, "dest[0] (*redisgo.testRaw)" + unsup + "[]byte" + conv},
		{[]any{new(testPoint)}, "dest[0] (*redisgo.testPoint)" + unsup + anyT + conv},
		{[]any{new([]int32)}, "dest[0] (*[]int32)" + unsup + "[]int64" + conv},
		{[]any{new([]uint16)}, "dest[0] (*[]uint16)" + unsup + "[]uint64" + conv},
		{[]any{new([]testStatus)}, "dest[0] (*[]redisgo.testStatus)" + unsup + "[]string" + conv},
		{[]any{new([]*string)}, "dest[0] (*[]*string)" + unsup + "[]Optional[string]" + conv},
		{[]any{new([]Optional[int32])}, "dest[0] (*[]redisgo.Optional[int32])" + unsup + "[]Optional[int64]" + conv},
		{[]any{new(Optional[int32])}, "dest[0] (*redisgo.Optional[int32])" + unsup + "Optional[int64]" + conv},
		{[]any{new(*string)}, "dest[0] (**string)" + unsup + "Optional[string]" + conv},
		{[]any{new(map[string]int)}, "dest[0] (*map[string]int)" + unsup + "map[string]int64" + conv},
		{[]any{new([]time.Time)}, "dest[0] (*[]time.Time)" + unix + "[]int64 or []string" + conv},
		{[]any{new(Optional[time.Time])}, "dest[0] (*redisgo.Optional[time.Time])" + unix + "Optional[int64] or Optional[string]" + conv},
		{[]any{new(*time.Time)}, "dest[0] (**time.Time)" + unix + "Optional[int64] or Optional[string]" + conv},
		{[]any{new([]*time.Time)}, "dest[0] (*[]*time.Time)" + unix + "[]Optional[int64] or []Optional[string]" + conv},
		{[]any{new(map[string]time.Time)}, "dest[0] (*map[string]time.Time)" + unix + "map[string]int64 or map[string]string" + conv},
		{[]any{new(map[string]net.IP)}, "dest[0] (*map[string]net.IP): text or bytes: scan into map[string]string" + conv},
		{[]any{new(map[testStatus]int)}, "dest[0] (*map[redisgo.testStatus]int)" + unsup + "map[string]int64" + conv},
		{[]any{new(map[string]bool)}, "dest[0] (*map[string]bool)" + unsup + anyT + conv},
		{[]any{new(map[int]string)}, "dest[0] (*map[int]string)" + unsup + anyT + conv},
		{[]any{new([][]int32)}, "dest[0] (*[][]int32)" + unsup + anyT + conv},
		{[]any{new(any)}, "dest[0] (*interface {})" + unsup + anyT + conv},
		{[]any{&s, small}, "dest[1] (int32)" + unsup + "int64" + conv},
		{[]any{&s, s}, "dest[1] (string): not a pointer: pass &v"},
		{[]any{&s, (*string)(nil)}, "dest[1] (*string)" + nilPtr},
		{[]any{(*[]string)(nil)}, "dest[0] (*[]string)" + nilPtr},
		{[]any{&s}, ""},
		{[]any{&s, nil, &list, &opt}, ""},
	} {
		want := "redisgo: nil"
		if tc.want != "" {
			want = "redisgo: invalid argument: " + tc.want
		}
		for name, fn := range map[string]func(*Reply) error{
			"Scan":         func(r *Reply) error { return r.Scan(tc.dest...) },
			"ScanElements": func(r *Reply) error { return r.ScanElements(tc.dest...) },
		} {
			if err := cNil.WithReply(ctx, Cmd("GET", "m"), fn); err == nil || err.Error() != want {
				t.Errorf("%s(%T): got %v, want %q", name, tc.dest, err, want)
			}
		}
	}
	if err := cNil.Scan(ctx, Cmd("GET", "m"), &opt); err != nil || opt.Valid {
		t.Fatalf("Optional on nil: %+v %v", opt, err)
	}

	for _, dst := range []any{
		new(string), new([]byte), new(int), new(int64), new(uint64), new(float64), new(bool),
		new(Optional[string]), new(Optional[[]byte]), new(Optional[int]), new(Optional[int64]),
		new(Optional[uint64]), new(Optional[float64]), new(Optional[bool]),
		new([]string), new([][]byte), new([]int), new([]int64), new([]uint64), new([]float64), new([]bool),
		new([]Optional[string]), new([]Optional[[]byte]), new([]Optional[int]), new([]Optional[int64]),
		new([]Optional[uint64]), new([]Optional[float64]), new([]Optional[bool]),
		new(map[string]string), new(map[string]int64), new(map[string]float64), new([]FieldValue), new([]ZMember),
	} {
		typedNil := reflect.Zero(reflect.TypeOf(dst)).Interface()
		want := fmt.Sprintf("redisgo: invalid argument: dest[1] (%T)%s", dst, nilPtr)
		r := Reply{t: ReplyArray, array: []Reply{{t: ReplyInteger, i: 1}, {t: ReplyInteger, i: 1}}}
		if err := checkDest([]any{nil, dst}); err != nil {
			t.Errorf("%T: %v", dst, err)
		} else if err := checkDest([]any{nil, typedNil}); !errors.Is(err, ErrInvalidArgument) || err.Error() != want {
			t.Errorf("nil %T: %v", dst, err)
		} else if err := r.ScanElements(nil, typedNil); err == nil || err.Error() != want {
			t.Errorf("ScanElements nil %T: %v", dst, err)
		}
	}

	var zeroReply Reply
	if err := zeroReply.Scan(123); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("zero Reply.Scan(123): %v", err)
	}
	if err := zeroReply.Scan(&s); !errors.Is(err, ErrTypeMismatch) {
		t.Errorf("zero Reply.Scan(&s): %v", err)
	}
	for name, r := range map[string]Reply{
		"zero":   {},
		"error":  {t: ReplyError, b: []byte("ERR boom")},
		"scalar": {t: ReplyBulkString, b: []byte("hi")},
	} {
		if err := r.ScanElements(123); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("Reply(%s).ScanElements(123): %v", name, err)
		}
	}
}

func TestScanMismatchAndErrors(t *testing.T) {
	ctx := context.Background()
	hmget := "*3\r\n" + tstr("alice") + tstr("abc") + "*0\r\n"
	c := newTestConn(strings.Repeat(hmget, 8)+tstr("bulk")+tstr("bulk")+tstr("bulk")+"*0\r\n+PONG\r\n"+
		"*2\r\n-ERR boom\r\n:1\r\n$-1\r\n*3\r\n$1\r\na\r\n$1\r\nb\r\n$1\r\nc\r\n*3\r\n$1\r\na\r\n$1\r\nb\r\n$1\r\nc\r\n"+":-1\r\n"+tstr("notanumber"), 0)
	defer c.Close()

	var (
		name     string
		age      int64
		u64      uint64
		list     []string
		optional Optional[int]
		ttl      time.Duration
		ttls     []time.Duration
		maybe    Optional[time.Duration]
	)
	for _, tc := range []struct {
		dest []any
		base error
		want string
	}{
		{[]any{&name, &age, &list, &age}, ErrTypeMismatch, "Scan into 4 destinations, one per element, got an array of 3 elements"},
		{[]any{&name, nil, &age}, ErrTypeMismatch, "dest[2] (*int64): expected an integer, got an array"},
		{[]any{&name, &ttl}, ErrInvalidArgument, "dest[1] (*time.Duration): no unit: scan into int64 and convert"},
		{[]any{nil, nil, &ttls}, ErrInvalidArgument, "dest[2] (*[]time.Duration): no unit: scan into []int64 and convert"},
		{[]any{&maybe}, ErrInvalidArgument, "dest[0] (*redisgo.Optional[time.Duration]): no unit: scan into Optional[int64] and convert"},
		{[]any{&list}, ErrTypeMismatch, "dest[0] (*[]string): expected a string, got an array"},
		{[]any{nil, nil, &optional}, ErrTypeMismatch, "dest[2] (*redisgo.Optional[int]): expected an integer, got an array"},
	} {
		err := c.WithReply(ctx, Cmd("HMGET", "user", "name", "age", "tags"), func(r *Reply) error { return r.Scan(tc.dest...) })
		if !errors.Is(err, tc.base) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("got %v, want %v with %q", err, tc.base, tc.want)
		}
	}
	for _, tc := range []struct {
		want string
		call func() error
	}{
		{"redisgo: type mismatch: dest[1] (*int64): expected an integer, got a bulk string that is not one",
			func() error { return c.Scan(ctx, Cmd("HMGET", "u", "n", "a"), &name, &age, nil) }},
		{"Scan into 2 destinations, one per element, got a bulk string",
			func() error { return c.Scan(ctx, Cmd("GET", "k"), &name, &age) }},
		{"dest[0] (*[]string): expected an array, got a bulk string",
			func() error { return c.Scan(ctx, Cmd("GET", "k"), &list) }},
		{"got a bulk string", func() error { _, err := c.Strings(ctx, Cmd("GET", "k")); return err }},
		{"got an array", func() error { _, err := c.Int64(ctx, Cmd("LRANGE", "k", 0, -1)); return err }},
		{"redisgo: type mismatch: expected OK or nil, got a simple string other than OK",
			func() error { _, err := c.OK(ctx, Cmd("PING")); return err }},
	} {
		if err := tc.call(); !errors.Is(err, ErrTypeMismatch) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("got %v, want %q", err, tc.want)
		}
	}
	mustErrIs(t, c.Scan(ctx, Cmd("LRANGE", "k", 0, -1), &name, &age), RedisError("ERR boom"))
	mustErrIs(t, c.Scan(ctx, Cmd("GET", "m"), &name), ErrNil)
	_, smErr := c.StringMap(ctx, Cmd("HGETALL", "k"))
	mustErrIs(t, smErr, ErrTypeMismatch)
	var m map[string]string
	mustErrIs(t, c.Scan(ctx, Cmd("HGETALL", "k"), &m), ErrTypeMismatch)
	if c.Err() != nil {
		t.Fatalf("conn poisoned: %v", c.Err())
	}
	if err := c.Scan(ctx, Cmd("GET", "neg"), &u64); !errors.Is(err, ErrTypeMismatch) ||
		err.Error() != "redisgo: type mismatch: dest[0] (*uint64): expected an unsigned integer, got a negative integer: use Int64" {
		t.Fatalf("negative uint64: %v", err)
	}
	if _, err := c.Int64(ctx, Cmd("GET", "bad")); !errors.Is(err, ErrTypeMismatch) ||
		err.Error() != "redisgo: type mismatch: expected an integer, got a bulk string that is not one" {
		t.Fatalf("bad int64: %v", err)
	}
}

func TestScanNilElementIntoCollection(t *testing.T) {
	ctx := context.Background()
	const reply = "*4\r\n*-1\r\n*0\r\n$-1\r\n*2\r\n+a\r\n+b\r\n"
	c := newTestConn(strings.Repeat(reply, 4)+"*-1\r\n", 0)
	defer c.Close()
	for name, scan := range map[string]func(dest ...any) error{
		"Scan": func(d ...any) error { return c.Scan(ctx, Cmd("EVAL", "s", 0), d...) },
		"RecvScan": func(d ...any) error {
			return c.Pipeline(ctx, func(p Pipeline) error { p.Send(Cmd("EVAL", "s", 0)); return p.RecvScan(d...) })
		},
	} {
		a, b, m, fvs := []string{"stale"}, []string(nil), map[string]string{"stale": ""}, ([]FieldValue)(nil)
		if err := scan(&a, &b, &m, &fvs); err != nil || a != nil || b == nil || len(b) != 0 || m != nil || len(fvs) != 1 {
			t.Errorf("%s got %q %q %v %v: %v", name, a, b, m, fvs, err)
		}
		var s string
		if err := scan(nil, nil, &s, nil); !errors.Is(err, ErrTypeMismatch) ||
			err.Error() != "redisgo: type mismatch: dest[2] (*string): got nil, which only Optional, a slice, and a map take" {
			t.Errorf("%s nil into string: %v", name, err)
		}
	}
	var strs []string
	mustErrIs(t, c.Scan(ctx, Cmd("BLPOP", "q", Seconds(time.Second)), &strs), ErrNil)
}

func TestScanAndSliceErrorsBeforeMismatch(t *testing.T) {
	ctx := context.Background()
	const reply = "*3\r\n$-1\r\n+text\r\n*1\r\n-ERR deep\r\n"
	var (
		i64s []int64
		strs []string
		fvs  []FieldValue
		n    int64
		s    string
	)
	c := newTestConn(strings.Repeat(reply, 14), 0)
	defer c.Close()
	for name, dest := range map[string][]any{
		"whole []int64": {&i64s}, "whole []string": {&strs}, "whole []FieldValue": {&fvs},
		"count": {&s, &s}, "nil into string": {&s, nil, nil}, "text into number": {nil, &n, nil}, "array into string": {nil, nil, &s},
	} {
		if err := c.Scan(ctx, Cmd("EVAL", "s", 0), dest...); err != RedisError("ERR deep") {
			t.Errorf("Scan %s: %v", name, err)
		}
		if err := c.Pipeline(ctx, func(p Pipeline) error { p.Send(Cmd("EVAL", "s", 0)); return p.RecvScan(dest...) }); err != RedisError("ERR deep") {
			t.Errorf("RecvScan %s: %v", name, err)
		}
	}

	cSlice := newTestConn(strings.Repeat("*4\r\n$-1\r\n+text\r\n*1\r\n-ERR deep\r\n+x\r\n", 6), 0)
	defer cSlice.Close()
	for name, get := range map[string]func(*Reply) error{
		"Strings":    func(r *Reply) error { _, err := r.Strings(); return err },
		"BytesSlice": func(r *Reply) error { _, err := r.BytesSlice(); return err },
		"Int64s":     func(r *Reply) error { _, err := r.Int64s(); return err },
		"StringMap":  func(r *Reply) error { _, err := r.StringMap(); return err },
		"Int64Map":   func(r *Reply) error { _, err := r.Int64Map(); return err },
		"Float64Map": func(r *Reply) error { _, err := r.Float64Map(); return err },
	} {
		if err := recvReply(cSlice, get); err != RedisError("ERR deep") {
			t.Errorf("%s: %v", name, err)
		}
	}

	withReply := func(get func(*Reply) error) func(*Conn) error {
		return func(c *Conn) error { return c.WithReply(ctx, Cmd("EVAL", "s", 0), get) }
	}
	cNil, cErr := newTestConn(strings.Repeat("*2\r\n:1\r\n$-1\r\n", 6), 0), newTestConn(strings.Repeat("*2\r\n$1\r\nx\r\n-ERR boom\r\n", 6), 0)
	defer cNil.Close()
	defer cErr.Close()
	for name, get := range map[string]func(*Conn) error{
		"Scan []int64": func(c *Conn) error { var v []int64; return c.Scan(ctx, Cmd("EVAL", "s", 0), &v) },
		"Ints":         withReply(func(r *Reply) error { _, err := r.Ints(); return err }),
		"Int64s":       withReply(func(r *Reply) error { _, err := r.Int64s(); return err }),
		"Uint64s":      withReply(func(r *Reply) error { _, err := r.Uint64s(); return err }),
		"Float64s":     withReply(func(r *Reply) error { _, err := r.Float64s(); return err }),
		"Bools":        withReply(func(r *Reply) error { _, err := r.Bools(); return err }),
	} {
		if err := get(cNil); !errors.Is(err, ErrTypeMismatch) || errors.Is(err, ErrNil) {
			t.Errorf("%s nil: %v", name, err)
		}
		mustErrIs(t, get(cErr), RedisError("ERR boom"))
	}
}

func TestFloat64ShortDecimalIsStrconv(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	check := func(s string) {
		t.Helper()
		got, ok := parseFloat([]byte(s))
		want, err := strconv.ParseFloat(s, 64)
		if !ok {
			if err == nil && !inexactInt64([]byte(s)) {
				t.Errorf("%q refused, strconv=%v", s, want)
			}
			return
		}
		if err != nil || math.Float64bits(got) != math.Float64bits(want) {
			t.Errorf("%q got %v, want %v (%v)", s, got, want, err)
		}
	}
	for _, s := range []string{
		"0", "-0", "1.", ".5", "-.5", "0.1", "123.45", "-123.45", "1.5e3", "inf", "-inf", "nan", "+5",
		".", "-", "-.", "", "1..2", "1.2.3", "--1", "1-", " 1", "1 ", "3.1415926535897931",
		"999999999999999", "-999999999999999", "9999999999999999", "99999999999999.9", "9.99999999999999",
		".999999999999999", "-.999999999999999", "0.99999999999999", "0.000000000000001", "0.00000000000001",
		"123456789012345", "1234567890123456", "12345678901234.5", "1.23456789012345", "1.234567890123456",
		"1.000000000000000", "1.00000000000000", "100000000000000", "000000000000001", "0000000000000001",
		"-0.000", "0.0", "00.5", "1.50", "150.000",
		"1e5", "1E5", "1e+300", "1e-300", "1.5e+20", "-2.5E-5", "1e", "e5", "1e+", "4.9e-324", "1.8e308",
	} {
		check(s)
	}
	for range 200000 {
		n := rng.IntN(19) + 1
		b := make([]byte, 0, n+2)
		if rng.IntN(2) == 0 {
			b = append(b, '-')
		}
		dot := rng.IntN(n + 3)
		for j := range n {
			if j == dot {
				b = append(b, '.')
			}
			b = append(b, byte('0'+rng.IntN(10)))
		}
		check(string(b))
	}
}

var mismatchHints = []struct {
	hint, reply string
	call        func(*Reply) error
	want        string
	follow      func(*Reply) error
}{
	{"use OK", "+OK\r\n", func(r *Reply) error { _, err := r.Bool(); return err },
		"expected a bool, 1 or 0, got OK: use OK", func(r *Reply) error { _, err := r.OK(); return err }},
	{"use Bool", ":1\r\n", func(r *Reply) error { _, err := r.OK(); return err },
		"expected OK or nil, got an integer: use Bool", func(r *Reply) error { _, err := r.Bool(); return err }},
	{"use Int64", ":5\r\n", func(r *Reply) error { _, err := r.OK(); return err },
		"expected OK or nil, got an integer: use Int64", func(r *Reply) error { _, err := r.Int64(); return err }},
	{"use Int64", ":2\r\n", func(r *Reply) error { _, err := r.Bool(); return err },
		"expected a bool, 1 or 0, got another integer: use Int64", func(r *Reply) error { _, err := r.Int64(); return err }},
	{"use Int64", "$1\r\n2\r\n", func(r *Reply) error { _, err := r.Bool(); return err },
		"expected a bool, 1 or 0, got a bulk string of another integer: use Int64", func(r *Reply) error { _, err := r.Int64(); return err }},
	{"use Float64", "$3\r\n1.5\r\n", func(r *Reply) error { _, err := r.Int64(); return err },
		"expected an integer, got a bulk string of a float: use Float64", func(r *Reply) error { _, err := r.Float64(); return err }},
	{"use Float64", "$3\r\n1e3\r\n", func(r *Reply) error { _, err := r.Uint64(); return err },
		"expected an unsigned integer, got a bulk string of a float: use Float64", func(r *Reply) error { _, err := r.Float64(); return err }},
	{"use Int64", ":-1\r\n", func(r *Reply) error { _, err := r.Uint64(); return err },
		"expected an unsigned integer, got a negative integer: use Int64", func(r *Reply) error { _, err := r.Int64(); return err }},
	{"use Int64", "$2\r\n-1\r\n", func(r *Reply) error { _, err := r.Uint64(); return err },
		"expected an unsigned integer, got a bulk string of a negative integer: use Int64", func(r *Reply) error { _, err := r.Int64(); return err }},
	{"use Int64", ":9007199254740993\r\n", func(r *Reply) error { _, err := r.Float64(); return err },
		"expected a float, got an integer that a float64 does not hold exactly: use Int64", func(r *Reply) error { _, err := r.Int64(); return err }},
	{"use Int64", "$16\r\n9007199254740993\r\n", func(r *Reply) error { _, err := r.Float64(); return err },
		"expected a float, got an integer that a float64 does not hold exactly: use Int64", func(r *Reply) error { _, err := r.Int64(); return err }},
	{"use BytesSlice", "*2\r\n$1\r\na\r\n$-1\r\n", func(r *Reply) error { _, err := r.Strings(); return err },
		"expected an array of strings, got one with a nil element: use BytesSlice", func(r *Reply) error { _, err := r.BytesSlice(); return err }},
	{"use Strings", "*3\r\n$1\r\na\r\n$1\r\nb\r\n$1\r\nc\r\n", func(r *Reply) error { _, err := r.StringMap(); return err },
		"expected an array of pairs, got one of an odd length: use Strings", func(r *Reply) error { _, err := r.Strings(); return err }},
	{"Scan into a *[]FieldValue", "*4\r\n$1\r\nf\r\n$1\r\n1\r\n$1\r\nf\r\n$1\r\n2\r\n", func(r *Reply) error { _, err := r.StringMap(); return err },
		"expected an array of pairs, got one with a field twice, which a map does not hold: Scan into a *[]FieldValue",
		func(r *Reply) error { var fvs []FieldValue; return r.Scan(&fvs) }},
	{"Scan into a *uint64", "$20\r\n18446744073709551615\r\n", func(r *Reply) error { _, err := r.Int64(); return err },
		"expected an integer that fits an int64, got a bulk string of a larger uint64: Scan into a *uint64",
		func(r *Reply) error { var u uint64; return r.Scan(&u) }},
}

// TestMismatchHints enforces every ErrTypeMismatch hint in the source has a
// verified case in mismatchHints.
func TestMismatchHints(t *testing.T) {
	ctx := context.Background()
	held := map[string]bool{}
	for _, tc := range mismatchHints {
		held[tc.hint] = true
		if !strings.HasSuffix(tc.want, ": "+tc.hint) {
			t.Errorf("%q does not end with its hint %q", tc.want, tc.hint)
		}
		c := newTestConn(tc.reply+tc.reply, 0)
		for i, f := range []func(*Reply) error{tc.call, tc.follow} {
			err := c.WithReply(ctx, Cmd("GET", "k"), f)
			if i == 0 && (!errors.Is(err, ErrTypeMismatch) || err.Error() != "redisgo: type mismatch: "+tc.want) {
				t.Errorf("%q: %v, want %s", tc.reply, err, tc.want)
			} else if i == 1 && err != nil {
				t.Errorf("%q, following %q: %v", tc.reply, tc.hint, err)
			}
		}
		c.Close()
	}
	hint := regexp.MustCompile(`"[^"\n]*: ((?:use|Scan into) [^"\n]*)"`)
	files, err := filepath.Glob("*.go")
	mustNoErr(t, err)
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		mustNoErr(t, err)
		for _, line := range strings.Split(string(src), "\n") {
			if !strings.Contains(line, "typeMismatch(") {
				continue
			}
			for _, m := range hint.FindAllStringSubmatch(line, -1) {
				if !held[m[1]] {
					t.Errorf("%s: mismatch hint %q missing from mismatchHints", name, m[1])
				}
			}
		}
	}

	// Number maps reject duplicate fields without a hint.
	c := newTestConn("*4\r\n$1\r\nf\r\n:1\r\n$1\r\nf\r\n:2\r\n*4\r\n$1\r\nf\r\n$1\r\n1\r\n$1\r\nf\r\n$3\r\n1.5\r\n", 0)
	defer c.Close()
	var ints map[string]int64
	var floats map[string]float64
	for _, dest := range []any{&ints, &floats} {
		err := c.Scan(ctx, Cmd("HGETALL", "h"), dest)
		if !errors.Is(err, ErrTypeMismatch) || !strings.HasSuffix(err.Error(), "expected an array of pairs, got one with a field twice, which a map does not hold") {
			t.Errorf("%T: %v", dest, err)
		}
	}

	// Map/pair getters and slice getters name the expected array type on nil elements.
	nilPair := "*2\r\n$1\r\nf\r\n$-1\r\n"
	cNil := newTestConn(nilPair+nilPair+nilPair+nilPair+"*2\r\n:1\r\n$-1\r\n", 0)
	defer cNil.Close()
	var strMap map[string]string
	for name, err := range map[string]error{
		"StringMap":   func() error { _, e := cNil.StringMap(ctx, Cmd("HGETALL", "h")); return e }(),
		"Int64Map":    cNil.WithReply(ctx, Cmd("HGETALL", "h"), func(r *Reply) error { _, e := r.Int64Map(); return e }),
		"Float64Map":  cNil.WithReply(ctx, Cmd("HGETALL", "h"), func(r *Reply) error { _, e := r.Float64Map(); return e }),
		"Scan strMap": cNil.Scan(ctx, Cmd("HGETALL", "h"), &strMap),
	} {
		if !errors.Is(err, ErrTypeMismatch) || !strings.HasSuffix(err.Error(), "expected an array of pairs, got one with a nil element") {
			t.Errorf("%s nil elem: %v", name, err)
		}
	}
	if err := cNil.WithReply(ctx, Cmd("MGET", "a", "b"), func(r *Reply) error { _, e := r.Int64s(); return e }); !errors.Is(err, ErrTypeMismatch) ||
		err.Error() != "redisgo: type mismatch: expected an array of integers, got one with a nil element, which only [][]byte and []Optional take" {
		t.Errorf("Int64s nil elem: %v", err)
	}
	cPage := newTestConn("*2\r\n$1\r\n0\r\n*1\r\n$-1\r\n", 0)
	defer cPage.Close()
	if _, _, err := cPage.ScanPage(ctx, Cmd("SCAN", 0)); err != errScanPageNil {
		t.Errorf("ScanPage nil elem: %v", err)
	}

	// Zero-destination Scan / RecvScan is refused before any I/O, even against empty array replies.
	cliNoDest, wireNoDest := scriptedClient(t, "*0\r\n")
	if err := cliNoDest.Scan(ctx, Cmd("SET", "k", "v")); err != errNoDest || wireNoDest.written.Len() != 0 {
		t.Errorf("Client.Scan 0 dest: err=%v wrote=%q", err, wireNoDest.written.String())
	}
	connNoDest, wireConn := scriptedWire(t, "*0\r\n")
	if err := connNoDest.Scan(ctx, Cmd("SMEMBERS", "s")); err != errNoDest || wireConn.written.Len() != 0 {
		t.Errorf("Conn.Scan 0 dest: err=%v wrote=%q", err, wireConn.written.String())
	}
	if err := connNoDest.Pipeline(ctx, func(p Pipeline) error {
		p.Send(Cmd("SMEMBERS", "s"))
		if err := p.RecvScan(); err != errNoDest {
			return fmt.Errorf("got %v", err)
		}
		return p.Drain()
	}); err != nil {
		t.Errorf("Pipeline.RecvScan 0 dest: %v", err)
	}

	// Odd-length arrays with non-string elements omit ": use Strings".
	for _, wire := range []string{"*3\r\n:1\r\n:0\r\n:1\r\n", "*3\r\n$1\r\na\r\n$1\r\nb\r\n$-1\r\n"} {
		co := newTestConn(wire, 0)
		if _, err := co.StringMap(ctx, Cmd("HGETALL", "h")); err != errOddPairsPlain {
			t.Errorf("odd non-string %q: got %v, want %v", wire, err, errOddPairsPlain)
		}
		co.Close()
	}

	// Nil elements do not mask type mismatches on later non-nil elements.
	cBadNil := newTestConn("*2\r\n*-1\r\n*0\r\n*2\r\n$-1\r\n$3\r\nfoo\r\n", 0)
	defer cBadNil.Close()
	if _, err := cBadNil.Strings(ctx, Cmd("GEOPOS", "g", "a", "b")); !errors.Is(err, ErrTypeMismatch) ||
		err.Error() != "redisgo: type mismatch: expected a string, got an array" {
		t.Errorf("Strings [nil, array]: %v", err)
	}
	if err := cBadNil.WithReply(ctx, Cmd("MGET", "a", "b"), func(r *Reply) error { _, e := r.Int64s(); return e }); !errors.Is(err, ErrTypeMismatch) ||
		err.Error() != "redisgo: type mismatch: expected an integer, got a bulk string that is not one" {
		t.Errorf("Int64s [nil, foo]: %v", err)
	}

	// Array, map, page, and positional Scan strip scalar-only hints that fail on arrays.
	cElem := newTestConn("*1\r\n$3\r\n1.5\r\n*2\r\n$1\r\nk\r\n$3\r\n1.5\r\n*2\r\n$2\r\n-1\r\n*0\r\n*2\r\n$1\r\na\r\n$3\r\n1.5\r\n$3\r\n1.5\r\n", 0)
	defer cElem.Close()
	var i64s []int64
	var i64m map[string]int64
	var str string
	var i64 int64
	for name, err := range map[string]error{
		"[]int64":          cElem.Scan(ctx, Cmd("SMEMBERS", "s"), &i64s),
		"map[string]int64": cElem.Scan(ctx, Cmd("HGETALL", "h"), &i64m),
		"ScanPage":         func() error { _, _, e := cElem.ScanPage(ctx, Cmd("SCAN", 0)); return e }(),
		"positional Scan":  cElem.Scan(ctx, Cmd("HMGET", "u", "a", "b"), &str, &i64),
	} {
		if !errors.Is(err, ErrTypeMismatch) || strings.Contains(err.Error(), ": use ") || strings.Contains(err.Error(), ": Scan into ") {
			t.Errorf("%s leaked scalar hint: %v", name, err)
		}
	}
	if err := cElem.Scan(ctx, Cmd("GET", "k"), &i64); !errors.Is(err, ErrTypeMismatch) || !strings.HasSuffix(err.Error(), ": use Float64") {
		t.Errorf("scalar Scan kept hint: %v", err)
	}
}

// TestNumbersReadAsRedisWritesThem verifies Redis number/bool parsing for
// getters and Scan alike.
func TestNumbersReadAsRedisWritesThem(t *testing.T) {
	type read struct {
		reply string
		want  any
	}
	cases := map[string][]read{
		"int64": {
			{":3\r\n", int64(3)},
			{tstr("0"), int64(0)}, {tstr("-7"), int64(-7)}, {tstr("9223372036854775807"), int64(math.MaxInt64)},
			{tstr("-9223372036854775808"), int64(math.MinInt64)},
			{tstr("+5"), nil}, {tstr("05"), nil}, {tstr("-0"), nil}, {tstr("1_0"), nil}, {tstr("9223372036854775808"), nil},
		},
		"uint64": {
			{tstr("0"), uint64(0)}, {tstr("18446744073709551615"), uint64(math.MaxUint64)},
			{tstr("007"), nil}, {tstr("+7"), nil}, {tstr("-0"), nil},
		},
		"float64": {
			{tstr("12.5"), 12.5}, {tstr("-0.25"), -0.25}, {tstr("1e3"), 1e3}, {tstr("9007199254740992"), float64(1 << 53)},
			{":9007199254740992\r\n", float64(1 << 53)}, {":3\r\n", 3.0},
			{tstr("inf"), math.Inf(1)}, {tstr("-inf"), math.Inf(-1)}, {tstr("0.1"), 0.1}, {tstr("3"), 3.0},
			{tstr("1e+300"), 1e300}, {tstr("1e-300"), 1e-300}, {tstr("1.5e+20"), 1.5e20}, {tstr("0.000025"), 2.5e-5},
			{tstr("123456789012345680"), 123456789012345680.0},
			{tstr("0.10000000000000001"), 0.1}, {tstr("10.59999999999999964"), 10.6}, {tstr("-5.25"), -5.25},
			{tstr("150000000000000000000"), 1.5e20}, {tstr("123456789012345678901234567890"), 1.2345678901234568e29},
			{tstr("1_000"), nil}, {tstr("0x1p-2"), nil}, {tstr("-0x1p-2"), nil}, {tstr("9007199254740993"), nil},
			{":9007199254740993\r\n", nil}, {tstr("1e400"), nil},
		},
		"bool": {
			{":1\r\n", true}, {":0\r\n", false}, {tstr("1"), true}, {tstr("0"), false},
			{":2\r\n", nil}, {":-1\r\n", nil}, {tstr("true"), nil}, {tstr("t"), nil}, {tstr("F"), nil}, {tstr("01"), nil},
		},
	}
	readers := map[string][2]func(*Reply) (any, error){
		"int64":   {func(r *Reply) (any, error) { return r.Int64() }, func(r *Reply) (any, error) { var v int64; return v, r.Scan(&v) }},
		"uint64":  {func(r *Reply) (any, error) { return r.Uint64() }, func(r *Reply) (any, error) { var v uint64; return v, r.Scan(&v) }},
		"float64": {func(r *Reply) (any, error) { return r.Float64() }, func(r *Reply) (any, error) { var v float64; return v, r.Scan(&v) }},
		"bool":    {func(r *Reply) (any, error) { return r.Bool() }, func(r *Reply) (any, error) { var v bool; return v, r.Scan(&v) }},
	}
	ctx := context.Background()
	for typ, reads := range cases {
		for _, rd := range reads {
			for i, read := range readers[typ] {
				c := newTestConn(rd.reply, 0)
				var got any
				err := c.WithReply(ctx, Cmd("GET", "k"), func(r *Reply) (err error) { got, err = read(r); return err })
				c.Close()
				if rd.want == nil && !errors.Is(err, ErrTypeMismatch) {
					t.Errorf("%s[%d] %q: %v, %v, want ErrTypeMismatch", typ, i, rd.reply, got, err)
				} else if rd.want != nil && (err != nil || got != rd.want) {
					t.Errorf("%s[%d] %q: %v, %v, want %v", typ, i, rd.reply, got, err, rd.want)
				}
			}
		}
	}
}
