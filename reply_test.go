package redisgo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// chunkConn serves a fixed RESP stream in reads of at most chunk bytes,
// so tests can exercise replies split across several reads.
type chunkConn struct {
	FakeConn
	data  []byte
	off   int
	chunk int
}

func (c *chunkConn) Read(b []byte) (int, error) {
	if c.off >= len(c.data) {
		return 0, io.EOF
	}
	if c.chunk > 0 && len(b) > c.chunk {
		b = b[:c.chunk]
	}
	n := copy(b, c.data[c.off:])
	c.off += n
	return n, nil
}

func newTestConn(resp string, chunk int) *Conn {
	c, err := NewConn(&chunkConn{data: []byte(resp), chunk: chunk},
		WithReadTimeout(0), WithWriteTimeout(0))
	if err != nil {
		panic(err)
	}
	return c
}

func TestRedisErrorComparableAndCode(t *testing.T) {
	var e1 error = RedisError("WRONGTYPE Operation against a key holding the wrong kind of value")
	var e2 error = RedisError("WRONGTYPE Operation against a key holding the wrong kind of value")
	var e3 error = RedisError("NOSCRIPT_CUSTOM foo")
	var e4 error = RedisError("NOSCRIPT")

	// Comparing two RedisError values must never panic!
	if e1 != e2 {
		t.Fatal("equal RedisError values did not match")
	}
	if e1 == e3 {
		t.Fatal("distinct RedisError values matched")
	}
	// Map key lookup must never panic!
	m := map[error]int{e1: 1, e3: 2}
	if m[e2] != 1 || m[e3] != 2 {
		t.Fatalf("map[error] lookup failed: %v", m)
	}
	if re := e1.(RedisError); re.Code() != "WRONGTYPE" {
		t.Fatalf("expect WRONGTYPE, got %q", re.Code())
	}
	if re := e3.(RedisError); re.Code() != "NOSCRIPT_CUSTOM" {
		t.Fatalf("expect NOSCRIPT_CUSTOM, got %q", re.Code())
	}
	if re := e4.(RedisError); re.Code() != "NOSCRIPT" {
		t.Fatalf("expect NOSCRIPT, got %q", re.Code())
	}
	allocs := testing.AllocsPerRun(200, func() {
		if RedisError("WRONGTYPE wrong type").Code() != "WRONGTYPE" {
			t.Fatal("bad code")
		}
	})
	if allocs != 0 {
		t.Fatalf("RedisError.Code() allocated: %v", allocs)
	}
}

func TestReplyParseAndTypes(t *testing.T) {
	ctx := context.Background()
	const resp = "+OK\r\n" +
		"-ERR boom\r\n" +
		":-42\r\n" +
		"$5\r\nhello\r\n" +
		"$0\r\n\r\n" +
		"$-1\r\n" +
		"*-1\r\n" +
		"*0\r\n" +
		"*3\r\n$1\r\na\r\n:1\r\n*2\r\n+x\r\n$-1\r\n"

	for _, chunk := range []int{0, 1, 3, 7} {
		c := newTestConn(resp, chunk)

		if err := c.RecvReply(ctx, func(r *Reply) error {
			if r.Type() != ReplySimpleString || !r.IsOK() || r.Err() != nil {
				t.Fatalf("chunk=%d: expect +OK, got type=%v", chunk, r.Type())
			}
			return nil
		}); err != nil {
			t.Fatalf("chunk=%d: %v", chunk, err)
		}

		// Top-level -ERR returns RedisError without calling fn.
		called := false
		err := c.RecvReply(ctx, func(r *Reply) error {
			called = true
			return nil
		})
		var re RedisError
		if called || !errors.As(err, &re) || re.Error() != "ERR boom" || re.Code() != "ERR" {
			t.Fatalf("chunk=%d: expect ERR boom without fn, called=%v err=%v", chunk, called, err)
		}

		if err := c.RecvReply(ctx, func(r *Reply) error {
			if r.Type() != ReplyInteger {
				t.Fatalf("chunk=%d: type=%v", chunk, r.Type())
			}
			i, err := r.Int64()
			if err != nil || i != -42 {
				t.Fatalf("chunk=%d: expect -42, got %d %v", chunk, i, err)
			}
			return nil
		}); err != nil {
			t.Fatalf("chunk=%d: %v", chunk, err)
		}

		var copied []byte
		if err := c.RecvReply(ctx, func(r *Reply) error {
			if r.Type() != ReplyBulkString {
				t.Fatalf("chunk=%d: type=%v", chunk, r.Type())
			}
			raw, err := r.RawBytes()
			if err != nil || string(raw) != "hello" {
				t.Fatalf("chunk=%d: raw=%q err=%v", chunk, raw, err)
			}
			copied, err = r.Bytes()
			return err
		}); err != nil || string(copied) != "hello" {
			t.Fatalf("chunk=%d: copied=%q err=%v", chunk, copied, err)
		}

		if err := c.RecvReply(ctx, func(r *Reply) error {
			b, err := r.Bytes()
			if err != nil || b == nil || len(b) != 0 {
				t.Fatalf("chunk=%d: expect non-nil empty slice, got %#v %v", chunk, b, err)
			}
			return nil
		}); err != nil {
			t.Fatalf("chunk=%d: %v", chunk, err)
		}

		// Nil bulk string: IsNil()==true, Err()==nil, getters return ErrNil.
		if err := c.RecvReply(ctx, func(r *Reply) error {
			if r.Type() != ReplyNil || !r.IsNil() || r.Err() != nil {
				t.Fatalf("chunk=%d: nil bulk type=%v err=%v", chunk, r.Type(), r.Err())
			}
			if _, err := r.String(); err != ErrNil {
				t.Fatalf("chunk=%d: expect ErrNil from String(), got %v", chunk, err)
			}
			if ok, err := r.OK(); err != nil || ok {
				t.Fatalf("chunk=%d: expect (false, nil) from OK(), got %v %v", chunk, ok, err)
			}
			return nil
		}); err != nil {
			t.Fatalf("chunk=%d: %v", chunk, err)
		}

		// Nil array.
		if err := c.RecvReply(ctx, func(r *Reply) error {
			if !r.IsNil() || r.Err() != nil {
				t.Fatalf("chunk=%d: nil array", chunk)
			}
			if aa, err := r.Array(); aa != nil || err != ErrNil {
				t.Fatalf("chunk=%d: expect ErrNil, got %v %v", chunk, aa, err)
			}
			return nil
		}); err != nil {
			t.Fatalf("chunk=%d: %v", chunk, err)
		}

		// Empty array.
		if err := c.RecvReply(ctx, func(r *Reply) error {
			if r.Type() != ReplyArray {
				t.Fatalf("chunk=%d: type=%v", chunk, r.Type())
			}
			aa, err := r.Array()
			if err != nil || aa == nil || len(aa) != 0 {
				t.Fatalf("chunk=%d: expect empty array, got %v %v", chunk, aa, err)
			}
			return nil
		}); err != nil {
			t.Fatalf("chunk=%d: %v", chunk, err)
		}

		// Nested array.
		if err := c.RecvReply(ctx, func(r *Reply) error {
			aa, err := r.Array()
			if err != nil || len(aa) != 3 {
				t.Fatalf("chunk=%d: len=%d err=%v", chunk, len(aa), err)
			}
			if s, _ := aa[0].String(); s != "a" {
				t.Fatalf("chunk=%d: a=%q", chunk, s)
			}
			if i, _ := aa[1].Int64(); i != 1 {
				t.Fatalf("chunk=%d: i=%d", chunk, i)
			}
			inner, err := aa[2].Array()
			if err != nil || len(inner) != 2 || !inner[1].IsNil() {
				t.Fatalf("chunk=%d: inner=%v err=%v", chunk, inner, err)
			}
			return nil
		}); err != nil {
			t.Fatalf("chunk=%d: %v", chunk, err)
		}

		// Copied bytes survived subsequent replies reusing the read buffer.
		if string(copied) != "hello" {
			t.Fatalf("chunk=%d: copied bytes corrupted: %q", chunk, copied)
		}

		if err := c.RecvReply(ctx, func(r *Reply) error { return nil }); err != io.EOF {
			t.Fatalf("chunk=%d: expect EOF, got %v", chunk, err)
		}
	}
}

func TestReplyMalformed(t *testing.T) {
	ctx := context.Background()
	cases := []string{
		"$-2\r\n",
		"*-2\r\n",
		"$9223372036854775807\r\n",
		"*9223372036854775807\r\n",
		"$536870913\r\n",
		"$abc\r\n",
		"$1x\r\n",
		":1.5\r\n",
		"?\r\n",
		"\r\n",
		"$3\r\nabcde\r\n",
		"$+1\r\nx\r\n",
		"*+0\r\n",
		"*-0\r\n",
		"$-01\r\n",
	}
	for _, in := range cases {
		c := newTestConn(in+"+OK\r\n", 0)
		if err := c.RecvReply(ctx, func(r *Reply) error { return nil }); err != ErrProtocol {
			t.Errorf("%q: expect ErrProtocol, got %v", in, err)
		}
		if c.Err() == nil {
			t.Errorf("%q: conn should be marked broken", in)
		}
	}
}

func TestParseIntAndMaxDepth(t *testing.T) {
	ok := []string{"0", "-0", "+0", "7", "-1", "+1", "007", "123456789012345678", "-12345678901234567",
		"+12345678901234567", "1234567890123456789", "9223372036854775807", "-9223372036854775808",
		"+9223372036854775807"}
	for _, s := range ok {
		want, _ := strconv.ParseInt(s, 10, 64)
		if n, err := parseInt([]byte(s)); err != nil || n != want {
			t.Errorf("%q: expect %d, got %d %v", s, want, n, err)
		}
	}
	bad := []string{"", "-", "+", "+-1", "-+1", "1-", "--1", "++1", " 1", "1 ", "0x1", "1.0",
		"9223372036854775808", "-9223372036854775809", "+9223372036854775808"}
	for _, s := range bad {
		if n, err := parseInt([]byte(s)); err != ErrProtocol {
			t.Errorf("%q: expect ErrProtocol, got %d %v", s, n, err)
		}
	}

	nested := func(depth int) string {
		return strings.Repeat("*1\r\n", depth) + ":1\r\n"
	}
	ctx := context.Background()
	c := newTestConn(nested(maxDepth)+"+OK\r\n", 0)
	if err := c.RecvReply(ctx, func(r *Reply) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := c.RecvReply(ctx, func(r *Reply) error {
		if !r.IsOK() {
			t.Fatal("expect OK")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, depth := range []int{maxDepth + 1, 1 << 20} {
		c = newTestConn(nested(depth), 0)
		if err := c.RecvReply(ctx, func(r *Reply) error { return nil }); err != ErrProtocol {
			t.Fatalf("depth %d: expect ErrProtocol, got %v", depth, err)
		}
	}
}

func TestReplyReuseNoAllocAndBoundedMemory(t *testing.T) {
	ctx := context.Background()
	const one = "*2\r\n*2\r\n+a\r\n$1\r\nb\r\n*1\r\n:1\r\n"
	c := newTestConn(strings.Repeat(one, 64), 0)
	if err := c.RecvReply(ctx, func(r *Reply) error { return nil }); err != nil {
		t.Fatal(err)
	}
	buf := &c.br.b[0]
	allocs := testing.AllocsPerRun(32, func() {
		if err := c.RecvReply(ctx, func(r *Reply) error {
			aa, err := r.Array()
			if err != nil || len(aa) != 2 {
				t.Fatal(len(aa), err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("expect 0 allocs in RecvReply loop, got %v", allocs)
	}
	if &c.br.b[0] != buf {
		t.Fatal("RecvReply replaced read buffer instead of reusing it")
	}

	// Oversized nested array is dropped on release.
	inner := make([]string, 2*maxArrayPrealloc)
	for i := range inner {
		inner[i] = ":1\r\n"
	}
	c2 := newTestConn(tcmd(tcmd(inner...))+"+OK\r\n", 0)
	if err := c2.Exec(ctx, "EXEC"); err != nil {
		t.Fatal(err)
	}
	if aa := c2.reply.array[:cap(c2.reply.array)]; len(aa) == 0 || cap(aa[0].array) > maxArrayPrealloc {
		t.Fatalf("nested array of %d kept", cap(aa[0].array))
	}
}

func TestReplyScanTopLevelCollectionsAndScanElements(t *testing.T) {
	ctx := context.Background()
	resp := tcmd(tstr("a"), tstr("b")) +
		"*0\r\n" +
		tcmd(tstr("f1"), tstr("v1"), tstr("f2"), tstr("v2")) +
		tcmd(":1\r\n", ":0\r\n", ":1\r\n") +
		tcmd(tstr("10"), "$-1\r\n", tstr("30")) +
		tcmd(tstr("k1"), "$-1\r\n", tstr("k3")) +
		tcmd(tstr("1.5"), "$-1\r\n") +
		tcmd(tstr("alice"), ":30\r\n", "$-1\r\n") +
		"$-1\r\n" +
		"$-1\r\n" +
		tcmd(tcmd(tstr("x"), tstr("y")))

	c := newTestConn(resp, 0)

	// 1. SMEMBERS flat array -> *[]string
	var members []string
	if err := c.Scan(ctx, Cmd("SMEMBERS", "s"), &members); err != nil || len(members) != 2 || members[0] != "a" || members[1] != "b" {
		t.Fatalf("SMEMBERS scan: %v %v", members, err)
	}

	// 2. Empty SMEMBERS (*0) -> empty *[]string
	var empty []string
	if err := c.Scan(ctx, Cmd("SMEMBERS", "empty"), &empty); err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty SMEMBERS scan: %#v %v", empty, err)
	}

	// 3. HGETALL flat array -> *map[string]string
	var hm map[string]string
	if err := c.Scan(ctx, Cmd("HGETALL", "h"), &hm); err != nil || hm["f1"] != "v1" || hm["f2"] != "v2" {
		t.Fatalf("HGETALL scan: %v %v", hm, err)
	}

	// 4. SMISMEMBER -> *[]bool
	var hits []bool
	if err := c.Scan(ctx, Cmd("SMISMEMBER", "s", 1, 2, 3), &hits); err != nil || len(hits) != 3 || !hits[0] || hits[1] || !hits[2] {
		t.Fatalf("SMISMEMBER scan: %v %v", hits, err)
	}

	// 5. MGET with missing key -> *[]Optional[int64]
	var optInts []Optional[int64]
	if err := c.Scan(ctx, Cmd("MGET", "a", "b", "c"), &optInts); err != nil ||
		len(optInts) != 3 || !optInts[0].Valid || optInts[0].Value != 10 || optInts[1].Valid || !optInts[2].Valid || optInts[2].Value != 30 {
		t.Fatalf("MGET Optional[int64] scan: %+v %v", optInts, err)
	}

	// 6. MGET with missing key -> *[]Optional[string]
	var optStrs []Optional[string]
	if err := c.Scan(ctx, Cmd("MGET", "a", "b", "c"), &optStrs); err != nil ||
		len(optStrs) != 3 || !optStrs[0].Valid || optStrs[0].Value != "k1" || optStrs[1].Valid || !optStrs[2].Valid || optStrs[2].Value != "k3" {
		t.Fatalf("MGET Optional[string] scan: %+v %v", optStrs, err)
	}

	// 7. ZMSCORE with missing member -> *[]Optional[float64]
	var optFloats []Optional[float64]
	if err := c.Scan(ctx, Cmd("ZMSCORE", "z", "m1", "m2"), &optFloats); err != nil ||
		len(optFloats) != 2 || !optFloats[0].Valid || optFloats[0].Value != 1.5 || optFloats[1].Valid {
		t.Fatalf("ZMSCORE Optional[float64] scan: %+v %v", optFloats, err)
	}

	// 8. HMGET positional with Optional scalar
	var name string
	var age int
	var optNick Optional[string]
	optNick.Valid = true
	if err := c.Scan(ctx, Cmd("HMGET", "u:1", "name", "age", "nick"), &name, &age, &optNick); err != nil ||
		name != "alice" || age != 30 || optNick.Valid {
		t.Fatalf("HMGET scan: %q %d %+v err=%v", name, age, optNick, err)
	}

	// 9. Top-level nil with *Optional[string] sets Valid=false and returns nil!
	var optMiss Optional[string]
	optMiss = Optional[string]{Value: "old", Valid: true}
	if err := c.Scan(ctx, Cmd("GET", "missing"), &optMiss); err != nil || optMiss.Valid || optMiss.Value != "" {
		t.Fatalf("top-level nil Optional: %+v err=%v", optMiss, err)
	}

	// 10. Top-level nil with plain *string returns ErrNil.
	var plain string
	if err := c.Scan(ctx, Cmd("GET", "missing"), &plain); err != ErrNil {
		t.Fatalf("top-level nil plain *string: expect ErrNil, got %v", err)
	}

	// 11. ScanElements strictly unpacks nested 1-element array [[x, y]] into *[]string.
	var nested []string
	if err := c.WithReply(ctx, Cmd("EXEC"), func(r *Reply) error {
		return r.ScanElements(&nested)
	}); err != nil || len(nested) != 2 || nested[0] != "x" || nested[1] != "y" {
		t.Fatalf("ScanElements nested: %v %v", nested, err)
	}
}

func TestReplyNumericConversionsAndOverflow(t *testing.T) {
	ctx := context.Background()
	resp := ":-1\r\n" +
		tstr(strconv.FormatUint(math.MaxUint64, 10)) +
		tstr("true") +
		tstr("0") +
		tstr("notanumber")
	c := newTestConn(resp, 0)

	var u uint64
	if err := c.Scan(ctx, Cmd("GET", "neg"), &u); !errors.Is(err, strconv.ErrRange) {
		t.Fatalf("expect ErrRange for negative uint64, got %v", err)
	}
	if err := c.Scan(ctx, Cmd("GET", "maxu"), &u); err != nil || u != math.MaxUint64 {
		t.Fatalf("expect MaxUint64, got %d %v", u, err)
	}
	if b, err := c.Bool(ctx, "GET", "t"); err != nil || !b {
		t.Fatalf("expect true, got %v %v", b, err)
	}
	if b, err := c.Bool(ctx, "GET", "f"); err != nil || b {
		t.Fatalf("expect false, got %v %v", b, err)
	}
	if _, err := c.Int64(ctx, "GET", "bad"); !errors.Is(err, strconv.ErrSyntax) {
		t.Fatalf("expect ErrSyntax, got %v", err)
	}
}

func TestScanOmittedElements(t *testing.T) {
	const reply = "*4\r\n:7\r\n$-1\r\n*2\r\n+OK\r\n-ERR first\r\n-ERR second\r\n"
	for _, scan := range []struct {
		name string
		read func(*Reply, ...any) error
	}{
		{"Scan", (*Reply).Scan},
		{"ScanElements", (*Reply).ScanElements},
	} {
		t.Run(scan.name, func(t *testing.T) {
			ctx := t.Context()
			conn := newTestConn(strings.Repeat(reply, 3)+"*2\r\n:9\r\n*1\r\n$-1\r\n", 1)
			defer conn.Close()
			var first int
			for _, dest := range [][]any{nil, {&first}, {&first, nil, nil, nil}} {
				err := conn.RecvReply(ctx, func(r *Reply) error { return scan.read(r, dest...) })
				if err != RedisError("ERR first") || len(dest) > 0 && first != 7 {
					t.Errorf("%d destinations: first = %d, err = %v", len(dest), first, err)
				}
			}
			err := conn.RecvReply(ctx, func(r *Reply) error { return scan.read(r, &first) })
			if err != nil || first != 9 {
				t.Fatalf("omitted nil: first = %d, err = %v", first, err)
			}
		})
	}
}

func TestReplyOptionalBytesPreservesCap(t *testing.T) {
	ctx := context.Background()
	c := newTestConn(tcmd(tstr("abc"), "$-1\r\n", tstr("defg")), 0)
	buf := make([]byte, 0, 16)
	ptr := &buf[:cap(buf)][0]
	opt := Optional[[]byte]{Value: buf}

	// Scan non-nil, then nil, then non-nil into same Optional[[]byte] via WithReply.
	if err := c.WithReply(ctx, Cmd("MGET", "a", "b", "c"), func(r *Reply) error {
		aa, _ := r.Array()
		if err := aa[0].Scan(&opt); err != nil || !opt.Valid || string(opt.Value) != "abc" {
			t.Fatalf("elem 0: %+v %v", opt, err)
		}
		if err := aa[1].Scan(&opt); err != nil || opt.Valid || cap(opt.Value) != 16 {
			t.Fatalf("elem 1 nil lost cap: %+v cap=%d %v", opt, cap(opt.Value), err)
		}
		if err := aa[2].Scan(&opt); err != nil || !opt.Valid || string(opt.Value) != "defg" {
			t.Fatalf("elem 2: %+v %v", opt, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if &opt.Value[:cap(opt.Value)][0] != ptr {
		t.Fatal("Optional[[]byte] reallocated backing buffer instead of preserving capacity")
	}
}

func TestScanPairs(t *testing.T) {
	ctx := context.Background()
	zrange := "*4\r\n" + tstr("u2") + tstr("-2.25") + tstr("u1") + tstr("1.5")
	hgetall := "*4\r\n" + tstr("name") + tstr("alice") + tstr("nick") + "$-1\r\n"
	c := newTestConn(zrange+hgetall+"*0\r\n*0\r\n*-1\r\n*3\r\n"+tstr("a")+tstr("1")+tstr("b")+
		"*2\r\n"+tstr("a")+tstr("x")+
		"*2\r\n"+zrange+"*-1\r\n", 0)

	// The order of the reply is kept, which a map destination loses.
	var zms []ZMember
	if err := c.Scan(ctx, Cmd("ZRANGE", "rank", 0, -1, "WITHSCORES"), &zms); err != nil {
		t.Fatal(err)
	}
	if len(zms) != 2 || zms[0] != (ZMember{"u2", -2.25}) || zms[1] != (ZMember{"u1", 1.5}) {
		t.Fatalf("ZMember scan got %+v", zms)
	}
	var fvs []FieldValue
	if err := c.Scan(ctx, Cmd("HGETALL", "user"), &fvs); err != nil {
		t.Fatal(err)
	}
	if len(fvs) != 2 || fvs[0] != (FieldValue{"name", "alice"}) || fvs[1] != (FieldValue{"nick", ""}) {
		t.Fatalf("FieldValue scan got %+v", fvs)
	}

	// An empty array is an empty slice, a nil reply is ErrNil.
	zms, fvs = nil, nil
	if err := c.Scan(ctx, Cmd("ZRANGE", "none", 0, -1, "WITHSCORES"), &zms); err != nil || zms == nil || len(zms) != 0 {
		t.Fatalf("empty ZMember scan: %v %v", zms, err)
	}
	if err := c.Scan(ctx, Cmd("HGETALL", "none"), &fvs); err != nil || fvs == nil || len(fvs) != 0 {
		t.Fatalf("empty FieldValue scan: %v %v", fvs, err)
	}
	if err := c.Scan(ctx, Cmd("ZRANGE", "nil"), &zms); err != ErrNil {
		t.Fatalf("expect ErrNil, got %v", err)
	}

	// Malformed pairs are a type mismatch that names the destination.
	err := c.Scan(ctx, Cmd("HGETALL", "odd"), &fvs)
	if !errors.Is(err, ErrTypeMismatch) || !strings.Contains(err.Error(), "dest[0] (*[]redisgo.FieldValue): odd number of elements") {
		t.Fatalf("odd pairs: got %v", err)
	}
	var numErr *strconv.NumError
	err = c.Scan(ctx, Cmd("ZRANGE", "bad", 0, -1, "WITHSCORES"), &zms)
	if !errors.As(err, &numErr) || !strings.Contains(err.Error(), "dest[0] (*[]redisgo.ZMember): strconv.ParseFloat") {
		t.Fatalf("expect the *strconv.NumError of a score that is not a number, got %v", err)
	}

	// As an element of an EXEC reply, with nil for a nil element.
	fvs = []FieldValue{{"stale", "stale"}}
	if err := c.WithReply(ctx, Cmd("EXEC"), func(r *Reply) error {
		return r.ScanElements(&zms, &fvs)
	}); err != nil {
		t.Fatal(err)
	}
	if len(zms) != 2 || zms[0].Member != "u2" || fvs != nil {
		t.Fatalf("ScanElements pairs: %+v %+v", zms, fvs)
	}

	// An array per member and score, as ZMPOP and BZMPOP reply, with nil
	// for a nil reply.
	c = newTestConn("*2\r\n"+tstr("zset")+"*2\r\n*2\r\n"+tstr("a")+tstr("1")+"*2\r\n"+tstr("b")+tstr("2.5")+
		"*2\r\n"+tstr("zset")+"*1\r\n*2\r\n"+tstr("c")+tstr("3")+
		"*2\r\n"+tstr("zset")+"$-1\r\n"+
		"*2\r\n*2\r\n"+tstr("a")+tstr("1")+"*3\r\n"+tstr("b")+tstr("2")+tstr("c")+
		"*2\r\n*2\r\n"+tstr("a")+tstr("1")+tstr("b"), 0)
	var key string
	if err := c.Scan(ctx, Cmd("ZMPOP", 1, "zset", "MIN", "COUNT", 2), &key, &zms); err != nil {
		t.Fatal(err)
	}
	if key != "zset" || len(zms) != 2 || zms[0] != (ZMember{"a", 1}) || zms[1] != (ZMember{"b", 2.5}) {
		t.Fatalf("ZMPOP got %q %+v", key, zms)
	}
	if err := c.Scan(ctx, Cmd("BZMPOP", 0, 1, "zset", "MIN"), &key, &zms); err != nil || len(zms) != 1 || zms[0] != (ZMember{"c", 3}) {
		t.Fatalf("BZMPOP got %+v %v", zms, err)
	}
	if err := c.Scan(ctx, Cmd("ZMPOP", 1, "zset", "MIN"), &key, &zms); err != nil || zms != nil {
		t.Fatalf("expect nil for a nil element, got %+v %v", zms, err)
	}
	for _, want := range []string{"not an array of a member and a score", "got a bulk string"} {
		err := c.Scan(ctx, Cmd("ZMPOP", 1, "zset", "MIN"), &zms)
		if !errors.Is(err, ErrTypeMismatch) || !strings.Contains(err.Error(), "dest[0] (*[]redisgo.ZMember): "+want) {
			t.Fatalf("expect a type mismatch of dest[0]: %s, got %v", want, err)
		}
	}
	c = newTestConn("*1\r\n*2\r\n$-1\r\n"+tstr("1")+"*1\r\n*2\r\n"+tstr("a")+tstr("x"), 0)
	if err := c.Scan(ctx, Cmd("ZMPOP", 1, "zset", "MIN"), &zms); err != ErrNil {
		t.Fatalf("expect ErrNil for a nil member, got %v", err)
	}
	if err := c.Scan(ctx, Cmd("ZMPOP", 1, "zset", "MIN"), &zms); !errors.As(err, &numErr) {
		t.Fatalf("expect the *strconv.NumError of a score that is not a number, got %v", err)
	}

	// Elements that make no pair: a nil member or score and an error of the
	// server come back as they are, and an element that is no array is a
	// type mismatch of its destination.
	c = newTestConn("*2\r\n$-1\r\n"+tstr("1")+"*2\r\n"+tstr("m")+"$-1\r\n"+
		"*2\r\n-ERR boom\r\n"+tstr("v")+"*2\r\n"+tstr("f")+"-ERR boom\r\n"+
		"*2\r\n"+tstr("bulk")+"*0\r\n", 0)
	for _, want := range []error{ErrNil, ErrNil} {
		if err := c.Scan(ctx, Cmd("ZRANGE", "rank", 0, -1, "WITHSCORES"), &zms); err != want {
			t.Fatalf("expect %v, got %v", want, err)
		}
	}
	for range 2 {
		if err := c.Scan(ctx, Cmd("HGETALL", "user"), &fvs); err != RedisError("ERR boom") {
			t.Fatalf("expect the RedisError of the element, got %v", err)
		}
	}
	err = c.WithReply(ctx, Cmd("EXEC"), func(r *Reply) error { return r.ScanElements(&fvs, &zms) })
	if !errors.Is(err, ErrTypeMismatch) || !strings.Contains(err.Error(), "dest[0] (*[]redisgo.FieldValue): got a bulk string") {
		t.Fatalf("expect a type mismatch of dest[0], got %v", err)
	}
}

func TestScanRejectsDestBeforeSend(t *testing.T) {
	script := NewScript("return redis.call('INCR', KEYS[1])")
	for _, caller := range []string{"Conn", "Client"} {
		for _, tc := range []struct {
			name  string
			cmd   Command
			reply string
		}{
			{"command", Cmd("INCR", "counter"), ":1\r\n"},
			{"script", script.Cmd([]string{"counter"}), ":1\r\n"},
			{"script by digest", script.CmdSHA([]string{"counter"}), ":1\r\n"},
		} {
			t.Run(caller+"/"+tc.name, func(t *testing.T) {
				wire := &scriptedConn{chunkConn: chunkConn{data: []byte(tc.reply)}}
				conn, err := NewConn(wire)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				scan := conn.Scan
				if caller == "Client" {
					client, err := Open("", WithDialer(func(context.Context) (*Conn, error) { return conn, nil }))
					if err != nil {
						t.Fatal(err)
					}
					defer client.Close()
					scan = client.Scan
				}
				var value int64
				for _, invalid := range []struct {
					dest []any
					want string
				}{
					{[]any{new(time.Duration)}, "dest[0] (*time.Duration): no unit"},
					{[]any{&value, nil, (*string)(nil)}, "dest[2] (*string): nil pointer"},
					{[]any{1}, "dest[0] (int): not a pointer"},
				} {
					err := scan(t.Context(), tc.cmd, invalid.dest...)
					if !errors.Is(err, ErrInvalidArgType) || !strings.Contains(err.Error(), invalid.want) ||
						wire.written.Len() != 0 || wire.off != 0 || conn.Pending() != 0 {
						t.Fatalf("want %s before sending: err=%v, sent=%q, read=%d, pending=%d", invalid.want, err, wire.written.String(), wire.off, conn.Pending())
					}
				}
				if err := scan(t.Context(), tc.cmd, &value); err != nil || value != 1 {
					t.Fatalf("valid Scan after rejection: %d, %v", value, err)
				}
			})
		}
	}
}

func TestScanInvalidDestOnUnavailableConn(t *testing.T) {
	ctx := context.Background()
	conn := newTestConn("", 0)
	defer conn.Close()
	if err := conn.Send(ctx, "PING"); err != nil {
		t.Fatal(err)
	}
	cmd := Cmd("INCR", "counter")
	if err := conn.Scan(ctx, cmd, new(time.Duration)); err != ErrPending || conn.Pending() != 1 {
		t.Fatalf("busy connection: err=%v, pending=%d", err, conn.Pending())
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := conn.Scan(ctx, cmd, new(time.Duration)); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed connection: %v", err)
	}
}

func TestScanNilChecksDestinations(t *testing.T) {
	// A destination of a type that Scan does not take is an error whatever
	// the reply, also one that is nil and fills no destination: or a call
	// that never works would pass for a missing key.
	ctx := context.Background()
	c, _ := NewConn(&FakeConn{reply: []byte("$-1\r\n")}, WithReadTimeout(0), WithWriteTimeout(0))
	var (
		small int32
		s     string
		opt   Optional[string]
		list  []string
	)
	for _, tc := range []struct {
		dest []any
		want string
	}{
		{[]any{&small}, "redisgo: invalid argument: dest[0] (*int32): unsupported type: scan into int64 and convert"},
		{[]any{new(uint)}, "redisgo: invalid argument: dest[0] (*uint): unsupported type: scan into uint64 and convert"},
		{[]any{new(float32)}, "redisgo: invalid argument: dest[0] (*float32): unsupported type: scan into float64 and convert"},
		{[]any{new(testStatus)}, "redisgo: invalid argument: dest[0] (*redisgo.testStatus): unsupported type: scan into string and convert"},
		{[]any{new(testRaw)}, "redisgo: invalid argument: dest[0] (*redisgo.testRaw): unsupported type: scan into []byte and convert"},
		{[]any{new(testPoint)}, "redisgo: invalid argument: dest[0] (*redisgo.testPoint): unsupported type"},
		// In the shape of the destination, where Scan fills that shape.
		{[]any{new([]int32)}, "redisgo: invalid argument: dest[0] (*[]int32): unsupported type: scan into []int64 and convert"},
		{[]any{new([]uint16)}, "redisgo: invalid argument: dest[0] (*[]uint16): unsupported type: scan into []uint64 and convert"},
		{[]any{new([]testStatus)}, "redisgo: invalid argument: dest[0] (*[]redisgo.testStatus): unsupported type: scan into []string and convert"},
		{[]any{new([]*string)}, "redisgo: invalid argument: dest[0] (*[]*string): unsupported type: scan into []Optional[string] and convert"},
		{[]any{new([]Optional[int32])}, "redisgo: invalid argument: dest[0] (*[]redisgo.Optional[int32]): unsupported type: scan into []Optional[int64] and convert"},
		{[]any{new(Optional[int32])}, "redisgo: invalid argument: dest[0] (*redisgo.Optional[int32]): unsupported type: scan into Optional[int64] and convert"},
		{[]any{new(*string)}, "redisgo: invalid argument: dest[0] (**string): unsupported type: scan into Optional[string] and convert"},
		{[]any{new(map[string]int)}, "redisgo: invalid argument: dest[0] (*map[string]int): unsupported type: scan into map[string]int64 and convert"},
		{[]any{new([]time.Time)}, "redisgo: invalid argument: dest[0] (*[]time.Time): a Unix time or text: scan into []int64 or []string and convert"},
		{[]any{new(Optional[time.Time])}, "redisgo: invalid argument: dest[0] (*redisgo.Optional[time.Time]): a Unix time or text: scan into Optional[int64] or Optional[string] and convert"},
		{[]any{new(*time.Time)}, "redisgo: invalid argument: dest[0] (**time.Time): a Unix time or text: scan into Optional[int64] or Optional[string] and convert"},
		{[]any{new([]*time.Time)}, "redisgo: invalid argument: dest[0] (*[]*time.Time): a Unix time or text: scan into []Optional[int64] or []Optional[string] and convert"},
		{[]any{new(map[string]time.Time)}, "redisgo: invalid argument: dest[0] (*map[string]time.Time): a Unix time or text: scan into map[string]int64 or map[string]string and convert"},
		{[]any{new(map[string]net.IP)}, "redisgo: invalid argument: dest[0] (*map[string]net.IP): text or bytes: scan into map[string]string and convert"},
		{[]any{new(map[testStatus]int)}, "redisgo: invalid argument: dest[0] (*map[redisgo.testStatus]int): unsupported type: scan into map[string]int64 and convert"},
		{[]any{new(map[string]bool)}, "redisgo: invalid argument: dest[0] (*map[string]bool): unsupported type"},
		{[]any{new(map[int]string)}, "redisgo: invalid argument: dest[0] (*map[int]string): unsupported type"},
		{[]any{new([][]int32)}, "redisgo: invalid argument: dest[0] (*[][]int32): unsupported type"},
		{[]any{new(any)}, "redisgo: invalid argument: dest[0] (*interface {}): unsupported type"},
		{[]any{&s, small}, "redisgo: invalid argument: dest[1] (int32): not a pointer"},
		{[]any{&s, (*string)(nil)}, "redisgo: invalid argument: dest[1] (*string): nil pointer"},
		{[]any{(*[]string)(nil)}, "redisgo: invalid argument: dest[0] (*[]string): nil pointer"},
		{[]any{&s}, "redisgo: nil"},
		{[]any{&s, nil, &list, &opt}, "redisgo: nil"},
	} {
		err := c.WithReply(ctx, Cmd("GET", "missing"), func(r *Reply) error { return r.Scan(tc.dest...) })
		if err == nil || err.Error() != tc.want {
			t.Errorf("Scan(%T): got %v, want %q", tc.dest, err, tc.want)
		}
		if err := c.WithReply(ctx, Cmd("EXEC"), func(r *Reply) error { return r.ScanElements(tc.dest...) }); err == nil || err.Error() != tc.want {
			t.Errorf("ScanElements(%T): got %v, want %q", tc.dest, err, tc.want)
		}
	}
	if err := c.Scan(ctx, Cmd("GET", "missing"), &opt); err != nil || opt.Valid {
		t.Fatalf("Optional: got %+v, %v", opt, err)
	}

	// Every type that Scan takes passes, and its nil pointer does not.
	for _, dst := range []any{
		new(string), new([]byte), new(int), new(int64), new(uint64), new(float64), new(bool),
		new(Optional[string]), new(Optional[[]byte]), new(Optional[int]), new(Optional[int64]),
		new(Optional[uint64]), new(Optional[float64]), new(Optional[bool]),
		new([]string), new([][]byte), new([]int), new([]int64), new([]uint64), new([]float64), new([]bool),
		new([]Optional[string]), new([]Optional[[]byte]), new([]Optional[int]), new([]Optional[int64]),
		new([]Optional[uint64]), new([]Optional[float64]), new([]Optional[bool]),
		new(map[string]string), new(map[string]int64), new(map[string]float64), new([]FieldValue), new([]ZMember),
	} {
		if err := checkDest([]any{nil, dst}); err != nil {
			t.Errorf("%T: %v", dst, err)
		}
		typedNil := reflect.Zero(reflect.TypeOf(dst)).Interface()
		want := fmt.Sprintf("redisgo: invalid argument: dest[1] (%T): nil pointer", dst)
		if err := checkDest([]any{nil, typedNil}); !errors.Is(err, ErrInvalidArgType) || err.Error() != want {
			t.Errorf("nil %T: got %v, want %q", dst, err, want)
		}
		// As Scan says of it once the reply is there.
		r := Reply{t: ReplyArray, array: []Reply{{t: ReplyInteger, i: 1}, {t: ReplyInteger, i: 1}}}
		if err := r.ScanElements(nil, typedNil); err == nil || err.Error() != want {
			t.Errorf("ScanElements into a nil %T: got %v, want %q", dst, err, want)
		}
	}
}

func TestScanInvalidDestinationOnShortReply(t *testing.T) {
	var values []int32
	var first int
	for _, tc := range []struct {
		wire string
		dest []any
		want string
	}{
		{"*0\r\n", []any{&values}, "dest[0] (*[]int32)"},
		{"*1\r\n:1\r\n", []any{&values}, "dest[0] (*[]int32)"},
		{":1\r\n", []any{&first, (*int)(nil)}, "dest[1] (*int): nil pointer"},
	} {
		conn := newTestConn(tc.wire, 0)
		err := conn.RecvReply(t.Context(), func(reply *Reply) error { return reply.Scan(tc.dest...) })
		conn.Close()
		if !errors.Is(err, ErrInvalidArgType) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Scan on %q: got %v, want ErrInvalidArgType naming %s", tc.wire, err, tc.want)
		}
	}
}

func TestScanErrorDetail(t *testing.T) {
	ctx := context.Background()
	hmget := "*3\r\n" + tstr("alice") + tstr("abc") + "*0\r\n"
	c := newTestConn(strings.Repeat(hmget, 14)+tstr("bulk")+tstr("bulk")+tstr("bulk")+"*0\r\n+PONG\r\n"+
		"*2\r\n-ERR boom\r\n:1\r\n$-1\r\n", 0)

	var (
		name     string
		age      int64
		small    int32
		nilInt   *int64
		list     []string
		optional Optional[int]
		ttl      time.Duration
		ip       net.IP
		at       time.Time
		ttls     []time.Duration
		maybe    Optional[time.Duration]
	)
	for _, tc := range []struct {
		dest []any
		base error
		want string
	}{
		{[]any{&name, &age, &list, &age}, ErrTypeMismatch, "4 destinations for an array of length 3"},
		{[]any{&name, nil, &age}, ErrTypeMismatch, "dest[2] (*int64): got an array"},
		{[]any{&name, &small}, ErrInvalidArgType, "dest[1] (*int32): unsupported type"},
		// What a number or a string stands for is the caller's to tell.
		{[]any{&name, &ttl}, ErrInvalidArgType, "dest[1] (*time.Duration): no unit: scan into int64 and convert"},
		{[]any{&ip}, ErrInvalidArgType, "dest[0] (*net.IP): text or bytes: scan into string or []byte and convert"},
		{[]any{&at}, ErrInvalidArgType, "dest[0] (*time.Time): a Unix time or text: scan into int64 or string and convert"},
		{[]any{nil, nil, &ttls}, ErrInvalidArgType, "dest[2] (*[]time.Duration): no unit: scan into []int64 and convert"},
		{[]any{&maybe}, ErrInvalidArgType, "dest[0] (*redisgo.Optional[time.Duration]): no unit: scan into Optional[int64] and convert"},
		{[]any{ttl}, ErrInvalidArgType, "dest[0] (time.Duration): not a pointer"},
		{[]any{&name, age}, ErrInvalidArgType, "dest[1] (int64): not a pointer"},
		{[]any{&name, nilInt}, ErrInvalidArgType, "dest[1] (*int64): nil pointer"},
		{[]any{&list}, ErrTypeMismatch, "dest[0] (*[]string): got an array"},
		{[]any{nil, nil, &optional}, ErrTypeMismatch, "dest[2] (*redisgo.Optional[int]): got an array"},
	} {
		err := c.WithReply(ctx, Cmd("HMGET", "user", "name", "age", "tags"), func(r *Reply) error { return r.Scan(tc.dest...) })
		if !errors.Is(err, tc.base) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("got %v, want %v with %q", err, tc.base, tc.want)
		}
	}
	// A value that does not parse: the strconv error, with its destination.
	var numErr *strconv.NumError
	err := c.Scan(ctx, Cmd("HMGET", "user", "name", "age"), &name, &age)
	if !errors.As(err, &numErr) || numErr.Num != "abc" || errors.Is(err, ErrTypeMismatch) ||
		err.Error() != `redisgo: dest[1] (*int64): strconv.ParseInt: parsing "abc": invalid syntax` {
		t.Fatalf("expect the *strconv.NumError of dest[1], got %v", err)
	}

	// Scalars: the number of destinations, their type, and typed getters.
	err = c.Scan(ctx, Cmd("GET", "k"), &name, &age)
	if !errors.Is(err, ErrTypeMismatch) || !strings.Contains(err.Error(), "2 destinations for a bulk string") {
		t.Fatalf("got %v", err)
	}
	err = c.Scan(ctx, Cmd("GET", "k"), &list)
	if !errors.Is(err, ErrTypeMismatch) || !strings.Contains(err.Error(), "dest[0] (*[]string): got a bulk string") {
		t.Fatalf("got %v", err)
	}
	if _, err = c.Strings(ctx, "GET", "k"); !errors.Is(err, ErrTypeMismatch) || !strings.Contains(err.Error(), "got a bulk string") {
		t.Fatalf("got %v", err)
	}
	if _, err = c.Int64(ctx, "LRANGE", "k", 0, -1); !errors.Is(err, ErrTypeMismatch) || !strings.Contains(err.Error(), "got an array") {
		t.Fatalf("got %v", err)
	}
	if _, err = c.OK(ctx, "PING"); !errors.Is(err, ErrTypeMismatch) || !strings.Contains(err.Error(), `got a simple string "PONG"`) {
		t.Fatalf("got %v", err)
	}

	// Errors of the server and nil replies are returned as they are.
	if err := c.Scan(ctx, Cmd("EXEC"), &name, &age); err != RedisError("ERR boom") {
		t.Fatalf("expect the RedisError of the element, got %v", err)
	}
	if err := c.Scan(ctx, Cmd("GET", "missing"), &name); err != ErrNil {
		t.Fatalf("expect ErrNil, got %v", err)
	}
	if c.Err() != nil {
		t.Fatalf("scan errors must leave the conn usable, got %v", c.Err())
	}
}
