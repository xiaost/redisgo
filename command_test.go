package redisgo

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

func tstr(s string) string {
	b := make([]byte, 0, 30+len(s))
	b = append(b, '$')
	b = strconv.AppendInt(b, int64(len(s)), 10)
	b = append(b, crlf...)
	b = append(b, s...)
	b = append(b, crlf...)
	return string(b)
}

func tcmd(aa ...string) string {
	s := strings.Join(aa, "")
	b := make([]byte, 0, 30+len(s))
	b = append(b, '*')
	b = strconv.AppendInt(b, int64(len(aa)), 10)
	b = append(b, crlf...)
	b = append(b, s...)
	return string(b)
}

func encode(t *testing.T, cmd string, args ...any) string {
	t.Helper()
	n, size, err := argsInfo(args)
	if err != nil {
		t.Fatal(err)
	}
	b := appendCommand(nil, cmd, n, args)
	if len(b) > cmdSize(cmd, size) {
		t.Fatalf("encoded %d bytes exceeds bound %d: %q", len(b), cmdSize(cmd, size), b)
	}
	if strings.Count(string(b), "\r\n") != 1+2*(n+1) {
		t.Fatalf("bulk count mismatch: %q", b)
	}
	return string(b)
}

func TestCommandTimeZeroAlloc(t *testing.T) {
	ctx := context.Background()
	ts := time.Date(2026, 11, 29, 2, 30, 0, 123456789, time.UTC)
	c, err := NewConn(&FakeConn{reply: []byte("+OK\r\n")}, WithReadTimeout(0), WithWriteTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	allocs := testing.AllocsPerRun(100, func() {
		if err := c.Exec(ctx, "SET", "ts", ts); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("time.Time arg expect 0 allocs, got %v", allocs)
	}
}

func TestCommand(t *testing.T) {
	ts := time.Date(2026, 11, 29, 2, 30, 0, 0, time.UTC)
	cases := []struct {
		cmd  string
		args []any
		want string
	}{
		{"CMD", []any{"a0", []byte("a1"), uint(1)}, tcmd(tstr("CMD"), tstr("a0"), tstr("a1"), tstr("1"))},
		{"CMD", []any{true, false}, tcmd(tstr("CMD"), tstr("1"), tstr("0"))},
		{"CMD", []any{[]bool{true, false, true}}, tcmd(tstr("CMD"), tstr("1"), tstr("0"), tstr("1"))},
		{"CMD", []any{[]string{"a0", "a1"}, uint(1)}, tcmd(tstr("CMD"), tstr("a0"), tstr("a1"), tstr("1"))},
		{"CMD", []any{[]string{}}, tcmd(tstr("CMD"))},
		{"CMD", []any{"", []byte(nil)}, tcmd(tstr("CMD"), tstr(""), tstr(""))},
		{"CMD", []any{int8(-8), int16(-16), int32(-32), int64(math.MinInt64), math.MaxInt},
			tcmd(tstr("CMD"), tstr("-8"), tstr("-16"), tstr("-32"), tstr("-9223372036854775808"), tstr(strconv.Itoa(math.MaxInt)))},
		{"CMD", []any{uint8(8), uint16(16), uint32(32), uint64(math.MaxUint64), uint(math.MaxUint)},
			tcmd(tstr("CMD"), tstr("8"), tstr("16"), tstr("32"), tstr("18446744073709551615"), tstr(strconv.FormatUint(math.MaxUint, 10)))},
		{"CMD", []any{float32(0.1), 0.1, -math.MaxFloat64, math.SmallestNonzeroFloat64, float32(-math.MaxFloat32)},
			tcmd(tstr("CMD"), tstr("0.1"), tstr("0.1"), tstr("-1.7976931348623157e+308"), tstr("5e-324"), tstr("-3.4028235e+38"))},
		{"CMD", []any{[][]byte{[]byte("a"), nil, []byte("b")}}, tcmd(tstr("CMD"), tstr("a"), tstr(""), tstr("b"))},
		{"CMD", []any{[]int{1, -2}}, tcmd(tstr("CMD"), tstr("1"), tstr("-2"))},
		{"CMD", []any{[]int32{3, -4}}, tcmd(tstr("CMD"), tstr("3"), tstr("-4"))},
		{"CMD", []any{[]int64{10, -20}}, tcmd(tstr("CMD"), tstr("10"), tstr("-20"))},
		{"CMD", []any{[]uint32{5, 6}}, tcmd(tstr("CMD"), tstr("5"), tstr("6"))},
		{"CMD", []any{[]uint64{10, 20}}, tcmd(tstr("CMD"), tstr("10"), tstr("20"))},
		{"CMD", []any{[]float32{0.5, -1.5}}, tcmd(tstr("CMD"), tstr("0.5"), tstr("-1.5"))},
		{"CMD", []any{[]float64{1.5, -2.5}}, tcmd(tstr("CMD"), tstr("1.5"), tstr("-2.5"))},
		{"CMD", []any{[]any{"x", []any{1, []string{"y"}, true}}}, tcmd(tstr("CMD"), tstr("x"), tstr("1"), tstr("y"), tstr("1"))},
		{"CMD", []any{map[string]string{"f1": "v1"}}, tcmd(tstr("CMD"), tstr("f1"), tstr("v1"))},
		{"CMD", []any{map[string][]byte{"f1": []byte("v1")}}, tcmd(tstr("CMD"), tstr("f1"), tstr("v1"))},
		{"CMD", []any{map[string]int{"f1": 7}}, tcmd(tstr("CMD"), tstr("f1"), tstr("7"))},
		{"CMD", []any{map[string]int64{"f1": 42}}, tcmd(tstr("CMD"), tstr("f1"), tstr("42"))},
		{"CMD", []any{map[string]float64{"f1": 2.5}}, tcmd(tstr("CMD"), tstr("f1"), tstr("2.5"))},
		{"CMD", []any{map[string]any{"f1": true}}, tcmd(tstr("CMD"), tstr("f1"), tstr("1"))},
		{"CMD", []any{map[string]string{}}, tcmd(tstr("CMD"))},
		{"SET", []any{"ts", ts}, tcmd(tstr("SET"), tstr("ts"), tstr("2026-11-29T02:30:00Z"))},
	}
	for _, c := range cases {
		if got := encode(t, c.cmd, c.args...); got != c.want {
			t.Errorf("%s %v:\nexpect: %q\nget:    %q", c.cmd, c.args, c.want, got)
		}
	}
}

func TestCommandMapMultiKeys(t *testing.T) {
	got := encode(t, "HSET", "k", map[string]any{
		"s": "str",
		"b": []byte("bin"),
		"i": 7,
		"f": 2.5,
		"t": true,
	})
	if !strings.HasPrefix(got, "*12\r\n$4\r\nHSET\r\n$1\r\nk\r\n") {
		t.Fatalf("unexpected HSET header: %q", got)
	}
	for _, pair := range []string{
		tstr("s") + tstr("str"),
		tstr("b") + tstr("bin"),
		tstr("i") + tstr("7"),
		tstr("f") + tstr("2.5"),
		tstr("t") + tstr("1"),
	} {
		if !strings.Contains(got, pair) {
			t.Fatalf("missing pair %q in %q", pair, got)
		}
	}
}

func TestCommandInvalidArg(t *testing.T) {
	cyc := []any{nil}
	cyc[0] = cyc
	deep := []any{"leaf"}
	for range maxArgDepth {
		deep = []any{deep}
	}
	for _, a := range []any{
		nil, 1i, struct{}{}, []struct{}{}, &struct{}{},
		map[string][]int{"k": {1}},
		map[string]any{"k": []int{1}},
		cyc,
		deep,
	} {
		_, _, err := argsInfo([]any{"k", a})
		if !errors.Is(err, ErrInvalidArgType) || !strings.Contains(err.Error(), "args[1] (") {
			t.Errorf("%T: expect ErrInvalidArgType naming args[1], got %v", a, err)
		}
	}
}

func TestSendInvalidArgKeepsConn(t *testing.T) {
	ctx := context.Background()
	c := newTestConn("+PONG\r\n", 0)
	if err := c.Send(ctx, "SET", "k", struct{}{}); !errors.Is(err, ErrInvalidArgType) {
		t.Fatal(err)
	}
	if c.Err() != nil || c.pd != 0 || c.bw.Buffered() != 0 {
		t.Fatalf("conn poisoned: err=%v pd=%d buffered=%d", c.Err(), c.pd, c.bw.Buffered())
	}
	if b, err := c.Bytes(ctx, "PING"); err != nil || string(b) != "PONG" {
		t.Fatal(b, err)
	}
}

func TestSendLargeCommand(t *testing.T) {
	ctx := context.Background()
	sink := new(bytes.Buffer)
	fc := &chunkConn{data: []byte("+OK\r\n"), FakeConn: FakeConn{}}
	c, err := NewConn(fc, WithWriteBuffer(256), WithReadTimeout(0), WithWriteTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	c.bw.Reset(sink)
	val := strings.Repeat("v", 1<<20)
	if err := c.Send(ctx, "SET", "k", val); err != nil {
		t.Fatal(err)
	}
	if err := c.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if sink.String() != tcmd(tstr("SET"), tstr("k"), tstr(val)) {
		t.Fatal("bad encoding of large command")
	}
	if c.cmd != nil {
		t.Fatalf("scratch buffer of %d bytes kept alive", cap(c.cmd))
	}
	sink.Reset()
	if err := c.Send(ctx, "SET", "k", strings.Repeat("v", 300)); err != nil {
		t.Fatal(err)
	}
	if err := c.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if cap(c.cmd) == 0 || cap(c.cmd) > maxCmdBuf {
		t.Fatalf("expect a small scratch buffer to be kept, cap=%d", cap(c.cmd))
	}
}

func TestWriteCommandMatchesAppendCommand(t *testing.T) {
	big := strings.Repeat("x", maxCmdBuf+1024)
	cases := []struct {
		name string
		cmd  string
		args []any
	}{
		{"scalars", "CMD", []any{"", "abc", []byte("def"), []byte(nil), true, false,
			int8(-8), int16(-16), int32(-32), int64(math.MinInt64), math.MaxInt,
			uint8(8), uint16(16), uint32(32), uint64(math.MaxUint64), uint(math.MaxUint),
			float32(0.1), -math.MaxFloat64, math.SmallestNonzeroFloat64}},
		{"slices", "CMD", []any{
			[]string{"s1", "", "s2"},
			[][]byte{[]byte("b1"), nil, []byte("b2")},
			[]bool{true, false},
			[]int{-1, 0, 1},
			[]int32{-3, 3},
			[]int64{math.MinInt64, math.MaxInt64},
			[]uint32{0, 7},
			[]uint64{0, math.MaxUint64},
			[]float32{0.5, -0.5},
			[]float64{1.5, -2.5},
			[]any{"nested", []any{int32(7), []string{"deep"}}},
		}},
		{"maps_single", "HSET", []any{"k",
			map[string]string{"f1": "v1"},
			map[string][]byte{"f2": []byte("v2")},
			map[string]int{"f2a": 10},
			map[string]int64{"f2b": -20},
			map[string]float64{"f2c": 3.5},
			map[string]any{"f3": int8(-1)},
			map[string]any{"f4": int16(-2)},
			map[string]any{"f5": int32(-3)},
			map[string]any{"f6": int64(-4)},
			map[string]any{"f7": uint(5)},
			map[string]any{"f8": uint8(6)},
			map[string]any{"f9": uint16(7)},
			map[string]any{"f10": uint32(8)},
			map[string]any{"f11": uint64(9)},
			map[string]any{"f12": float32(1.5)},
			map[string]any{"f13": float64(2.5)},
			map[string]any{"f14": []byte("bytes")},
			map[string]any{"f15": "str"},
			map[string]any{"f16": true},
		}},
		{"large", "SET", []any{"k", big}},
	}
	for _, bufSize := range []int{16, 256, 2048, maxCmdBuf} {
		for _, tc := range cases {
			n, size, err := argsInfo(tc.args)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			want := appendCommand(nil, tc.cmd, n, tc.args)
			if len(want) > cmdSize(tc.cmd, size) {
				t.Fatalf("%s: len %d exceeds cmdSize %d", tc.name, len(want), cmdSize(tc.cmd, size))
			}
			var sink bytes.Buffer
			bw := bufio.NewWriterSize(&sink, bufSize)
			if err := writeCommand(bw, tc.cmd, n, tc.args); err != nil {
				t.Fatalf("%s (buf=%d): %v", tc.name, bufSize, err)
			}
			if err := bw.Flush(); err != nil {
				t.Fatalf("%s (buf=%d): %v", tc.name, bufSize, err)
			}
			if !bytes.Equal(sink.Bytes(), want) {
				t.Fatalf("%s (buf=%d): writeCommand mismatch (got %dB, want %dB)", tc.name, bufSize, sink.Len(), len(want))
			}
		}
	}
}

func TestBulkSizeBoundaries(t *testing.T) {
	for _, n := range []int{0, 1, 9, 10, 99, 100, 999, 1000, 9999, 10000, 100000} {
		s := strings.Repeat("a", n)
		encoded := appendBulkString(nil, s)
		if got := bulkSize(n); got < len(encoded) {
			t.Fatalf("n=%d: bulkSize=%d < actual=%d", n, got, len(encoded))
		}
		if n < 10000 && bulkSize(n) > len(encoded)+3 {
			t.Fatalf("n=%d: bulkSize=%d too loose for actual=%d", n, bulkSize(n), len(encoded))
		}
	}
}

func TestSendStreamingAndFlushNoAlloc(t *testing.T) {
	ctx := context.Background()
	big := strings.Repeat("b", 128<<10)
	c, err := NewConn(&FakeConn{reply: []byte("+OK\r\n")}, WithReadTimeout(0), WithWriteTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	allocs := testing.AllocsPerRun(50, func() {
		if err := c.Exec(ctx, "SET", "k", big); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("128KB SET: expect 0 allocs, got %v", allocs)
	}
	if c.cmd != nil {
		t.Fatalf("128KB SET should not allocate c.cmd, got cap=%d", cap(c.cmd))
	}

	ints := make([]int64, 50)
	for i := range ints {
		ints[i] = int64(i + 1000)
	}
	cInts, _ := NewConn(&FakeConn{reply: []byte("+OK\r\n")}, WithReadTimeout(0), WithWriteTimeout(0))
	if err := cInts.Exec(ctx, "SADD", "k", ints); err != nil {
		t.Fatal(err)
	}
	if cap(cInts.cmd) != 0 {
		t.Fatalf("50-int SADD should fit in default wbuf without c.cmd, got cap=%d", cap(cInts.cmd))
	}

	cPipe, _ := NewConn(&FakeConn{reply: []byte("+OK\r\n")}, WithReadTimeout(0), WithWriteTimeout(0))
	allocs = testing.AllocsPerRun(50, func() {
		pipe, err := cPipe.Pipeline(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for range 200 {
			pipe.Send("SET", "key", "value")
		}
		if err := pipe.Skip(200); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("200-cmd pipeline send/skip: expect 0 allocs, got %v", allocs)
	}
	if cap(cPipe.cmd) != 0 {
		t.Fatalf("pipelining small commands should not allocate c.cmd, got cap=%d", cap(cPipe.cmd))
	}

	cf, _ := NewConn(&failConn{}, WithReadTimeout(0), WithWriteTimeout(0))
	if err := cf.Send(ctx, "SET", "k", big); err == nil || cf.Err() != err || !cf.closed {
		t.Fatalf("expected fatal write error on streaming fail, err=%v cerr=%v closed=%v", err, cf.Err(), cf.closed)
	}
}

type captureWriteConn struct {
	FakeConn
	buf    bytes.Buffer
	writes int
}

func (c *captureWriteConn) Write(b []byte) (int, error) {
	c.writes++
	return c.buf.Write(b)
}

func TestSendLargeCommandWriteCalls(t *testing.T) {
	ctx := context.Background()
	val128K := strings.Repeat("a", 128<<10)
	val1M := strings.Repeat("b", 1<<20)
	ints4000 := make([]int, 4000)
	for i := range ints4000 {
		ints4000[i] = i
	}

	cases := []struct {
		name      string
		wbuf      int
		preSend   bool
		cmd       string
		args      []any
		maxWrites int
	}{
		{"128KB_default_wbuf", 2048, false, "SET", []any{"k", val128K}, 4},
		{"1MB_default_wbuf", 2048, false, "SET", []any{"k", val1M}, 18},
		{"1MB_small_wbuf_256", 256, false, "SET", []any{"k", val1M}, 18},
		{"128KB_tiny_wbuf_1", 1, false, "SET", []any{"k", val128K}, 4},
		{"128KB_large_wbuf_128K", 128 << 10, false, "SET", []any{"k", val128K}, 2},
		{"4000_ints_default_wbuf", 2048, false, "SADD", []any{"s", ints4000}, 2},
		{"128KB_with_buffered_prefix", 2048, true, "SET", []any{"k", val128K}, 5},
	}

	for _, tc := range cases {
		wc := &captureWriteConn{FakeConn: FakeConn{reply: []byte("+OK\r\n")}}
		c, err := NewConn(wc, WithWriteBuffer(tc.wbuf), WithReadTimeout(0), WithWriteTimeout(0))
		if err != nil {
			t.Fatal(err)
		}
		var want bytes.Buffer
		if tc.preSend {
			if err := c.Send(ctx, "PING"); err != nil {
				t.Fatalf("%s: preSend: %v", tc.name, err)
			}
			want.Write(appendCommand(nil, "PING", 0, nil))
		}
		if err := c.Send(ctx, tc.cmd, tc.args...); err != nil {
			t.Fatalf("%s: Send: %v", tc.name, err)
		}
		if err := c.Flush(ctx); err != nil {
			t.Fatalf("%s: Flush: %v", tc.name, err)
		}
		n, _, err := argsInfo(tc.args)
		if err != nil {
			t.Fatalf("%s: argsInfo: %v", tc.name, err)
		}
		want.Write(appendCommand(nil, tc.cmd, n, tc.args))
		if !bytes.Equal(wc.buf.Bytes(), want.Bytes()) {
			t.Fatalf("%s: wire encoding mismatch (got %dB, want %dB)", tc.name, wc.buf.Len(), want.Len())
		}
		if c.cmd != nil {
			t.Fatalf("%s: expected c.cmd == nil after >maxCmdBuf send, got cap=%d", tc.name, cap(c.cmd))
		}
		if wc.writes > tc.maxWrites {
			t.Errorf("%s: got %d conn.Write calls, want <= %d", tc.name, wc.writes, tc.maxWrites)
		}
	}
}

func BenchmarkCommand(b *testing.B) {
	b.ReportAllocs()
	buf := make([]byte, 0, 1024)
	for b.Loop() {
		cmd := "GET"
		a1 := "key"
		a2 := 1
		args := []any{a1, a2}
		n, _, _ := argsInfo(args)
		buf = appendCommand(buf[:0], cmd, n, args)
	}
}

type (
	testID     int64
	testStatus string
	testRaw    []byte
	testTTL    time.Duration
	testOctet  uint8
	testOctets []testOctet
	testLevel  int
)

func (testLevel) String() string { return "level" }

func TestCommandDurationAndIP(t *testing.T) {
	// A time.Duration is sent as nanoseconds and a net.IP as its bytes,
	// wherever a scalar is: as an argument, in []any, and as a
	// map[string]any value.
	ip := net.ParseIP("192.0.2.1")
	got := encode(t, "CMD", time.Minute, ip, net.IP{10, 0, 0, 1}, net.IP(nil),
		[]any{-time.Second, []any{ip}},
		map[string]any{"ttl": time.Duration(math.MinInt64)}, map[string]any{"ip": ip})
	want := tcmd(tstr("CMD"), tstr("60000000000"), tstr(string(ip)), tstr("\n\x00\x00\x01"), tstr(""),
		tstr("-1000000000"), tstr(string(ip)),
		tstr("ttl"), tstr("-9223372036854775808"), tstr("ip"), tstr(string(ip)))
	if got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	if len(ip) != net.IPv6len {
		t.Fatalf("expect the 16 bytes of an IP, got %d", len(ip))
	}

	// Commands past maxCmdBuf are streamed by a second encoder, through a
	// chunk buffer or straight into a large bufio.Writer.
	big := strings.Repeat("x", maxCmdBuf+1)
	args := []any{big, time.Duration(math.MaxInt64), ip, map[string]any{"k": time.Second},
		[]any{time.Duration(-7), []any{ip, map[string]any{"ip": ip}}}}
	n, _, err := argsInfo(args)
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{256, maxCmdBuf} {
		var streamed bytes.Buffer
		bw := bufio.NewWriterSize(&streamed, size)
		if err := writeCommand(bw, "CMD", n, args); err != nil {
			t.Fatal(err)
		}
		if err := bw.Flush(); err != nil {
			t.Fatal(err)
		}
		if want := string(appendCommand(nil, "CMD", n, args)); streamed.String() != want {
			t.Fatalf("streamed encoding through a %d-byte writer differs from the buffered one", size)
		}
	}

	// They cost no allocation, like the basic types. The values are not
	// constants, which convert to an interface without allocating whether
	// or not the argument escapes.
	c := newTestConn(strings.Repeat("+OK\r\n", 102), 0)
	ctx := context.Background()
	ttl := time.Duration(time.Now().UnixNano())
	addr := net.IP(strconv.AppendInt(nil, int64(ttl), 10))
	nested := []any{"nested", ttl, []any{addr}}
	allocs := testing.AllocsPerRun(100, func() {
		if err := c.Exec(ctx, "HSET", "host", "ttl", ttl, "ip", addr, nested); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("time.Duration and net.IP args: expect 0 allocs, got %v", allocs)
	}

	// No other named type is taken, whatever is under it and whatever its
	// methods: what to send for it would be a guess.
	for _, v := range []any{
		testID(1), testStatus("on"), testRaw("raw"), testTTL(time.Second), testLevel(7), testOctets{1},
		time.March, json.Number("1.50"), json.RawMessage(`{"a":1}`), net.HardwareAddr{1, 2},
		[]time.Duration{time.Second}, []net.IP{ip}, &ttl, &ip,
	} {
		for _, args := range [][]any{{"k", v}, {[]any{"k", v}}, {map[string]any{"k": v}}} {
			if _, _, err := argsInfo(args); !errors.Is(err, ErrInvalidArgType) {
				t.Errorf("%T in %T: expect ErrInvalidArgType, got %v", v, args[len(args)-1], err)
			}
		}
	}
	if err := c.Exec(ctx, "CLIENT", testStatus("REPLY"), "OFF"); !errors.Is(err, ErrInvalidArgType) || c.Err() != nil {
		t.Fatalf("expect ErrInvalidArgType and a usable conn, got %v, conn error %v", err, c.Err())
	}
}

func TestCommandArgErrorDetail(t *testing.T) {
	cyclicMap := map[string]any{}
	cyclicMap["self"] = cyclicMap
	for _, tc := range []struct {
		args []any
		want string
	}{
		{[]any{"k", struct{}{}}, "args[1] (struct {}): unsupported type"},
		{[]any{nil}, "args[0] (nil): unsupported type"},
		{[]any{"k", "EX", time.Time{}, struct{}{}}, "args[3] (struct {}): unsupported type"},
		{[]any{[]any{"a", struct{}{}}}, "args[0] ([]interface {}): holds struct {}: unsupported type"},
		{[]any{map[string]any{"k": []int{1}}}, "args[0] (map[string]interface {}): holds []int: unsupported type"},
		{[]any{[]time.Duration{1}}, "args[0] ([]time.Duration): unsupported type"},
		{[]any{&struct{}{}}, "args[0] (*struct {}): unsupported type"},
		{[]any{map[string]any{"k": struct{}{}}}, "args[0] (map[string]interface {}): holds struct {}: unsupported type"},
		{[]any{cyclicMap}, "args[0] (map[string]interface {}): holds map[string]interface {}: unsupported type"},
		{[]any{[]any{cyclicMap}}, "args[0] ([]interface {}): holds map[string]interface {}: holds map[string]interface {}: unsupported type"},
		// A named type is not taken, nor is a slice of one flattened or
		// taken for bytes.
		{[]any{"k", testID(1)}, "args[1] (redisgo.testID): unsupported type"},
		{[]any{[]any{testLevel(1)}}, "args[0] ([]interface {}): holds redisgo.testLevel: unsupported type"},
		{[]any{[]testID{1}}, "args[0] ([]redisgo.testID): unsupported type"},
		{[]any{testOctets{1}}, "args[0] (redisgo.testOctets): unsupported type"},
		{[]any{[]any{[]testOctet{1}}}, "args[0] ([]interface {}): holds []redisgo.testOctet: unsupported type"},
	} {
		_, _, err := argsInfo(tc.args)
		if !errors.Is(err, ErrInvalidArgType) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: got %v, want %q", tc.args, err, tc.want)
		}
	}

	// The index counts the caller's arguments, not those a Script adds.
	c := newTestConn("+OK\r\n", 0)
	ctx := context.Background()
	sc := NewScript("return 1")
	err := c.Run(ctx, sc.Cmd([]string{"key"}, "ok", struct{}{}))
	if !errors.Is(err, ErrInvalidArgType) || !strings.Contains(err.Error(), "args[1] (struct {})") {
		t.Fatalf("script args: got %v", err)
	}
	pipe, _ := c.Pipeline(ctx)
	pipe.SendEvalSHA(sc, nil, struct{}{})
	if err := pipe.Err(); !errors.Is(err, ErrInvalidArgType) || !strings.Contains(err.Error(), "args[0] (struct {})") {
		t.Fatalf("pipeline script args: got %v", err)
	}
	if c.Err() != nil || c.Pending() != 0 {
		t.Fatalf("rejected args must not touch the conn: err=%v pending=%d", c.Err(), c.Pending())
	}
}

func TestInvalidArgErrorsNameTheArgument(t *testing.T) {
	ctx := context.Background()
	c := newTestConn("+OK\r\n", 0)
	cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) { return newTestConn("+OK\r\n", 0), nil }))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	pipe, _ := c.Pipeline(ctx)
	for want, err := range map[string]error{
		"nil callback":                     cli.WithConn(ctx, nil),
		"nil Script":                       cli.LoadScript(ctx, nil),
		"no keys to watch":                 cli.Watch(ctx, nil, func(*Conn) error { return nil }),
		"Command without a name or Script": c.Run(ctx, Command{}),
		"negative Skip count":              pipe.Skip(-1),
		"subcommand of CLIENT and SCRIPT":  c.Exec(ctx, "CLIENT", 1),
	} {
		if !errors.Is(err, ErrInvalidArgType) || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want ErrInvalidArgType with %q", err, want)
		}
	}
}
