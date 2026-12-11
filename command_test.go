package redisgo

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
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
	n, size, _, err := argsInfo(args)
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

func TestCommand(t *testing.T) {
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
		// A float is sent in decimals, which a command that takes an integer
		// accepts, and with an exponent only where the zeros would not end.
		{"CMD", []any{2592000.0, 1e6, float32(1e6), 123456789.5, -0.5, 0.0},
			tcmd(tstr("CMD"), tstr("2592000"), tstr("1000000"), tstr("1000000"), tstr("123456789.5"), tstr("-0.5"), tstr("0"))},
		{"CMD", []any{1e20, 1e21, 1e-6, 1e-7, float32(1e21), float32(1e-7)},
			tcmd(tstr("CMD"), tstr("100000000000000000000"), tstr("1e+21"), tstr("0.000001"), tstr("1e-07"), tstr("1e+21"), tstr("1e-07"))},
		{"INCRBY", []any{"k", float64(1 << 60)}, tcmd(tstr("INCRBY"), tstr("k"), tstr("1152921504606846976"))},
		{"INCRBY", []any{"k", float32(-1 << 60)}, tcmd(tstr("INCRBY"), tstr("k"), tstr("-1152921504606846976"))},
		{"CMD", []any{math.Nextafter(0x1p63, 0), -0x1p63, 0x1p63, math.Nextafter(-0x1p63, math.Inf(-1)), float64(1 << 64)},
			tcmd(tstr("CMD"), tstr("9223372036854774784"), tstr("-9223372036854775808"), tstr("9223372036854775808"), tstr("-9223372036854777856"), tstr("18446744073709551616"))},
		{"CMD", []any{math.Nextafter32(0x1p63, 0), float32(0x1p63), math.Nextafter32(1e21, 0), math.Nextafter(1e21, 0)},
			tcmd(tstr("CMD"), tstr("9223371487098961920"), tstr("9223372036854775808"), tstr("999999949672133165056"), tstr("999999999999999868928"))},
		{"CMD", []any{[]float32{1 << 27}, []float64{1 << 60}, map[string]float64{"a": -1 << 60}, map[string]any{"b": float32(-1 << 27)}},
			tcmd(tstr("CMD"), tstr("134217728"), tstr("1152921504606846976"), tstr("a"), tstr("-1152921504606846976"), tstr("b"), tstr("-134217728"))},
		{"CMD", []any{math.Copysign(0, -1), float32(math.Copysign(0, -1)), math.NaN()},
			tcmd(tstr("CMD"), tstr("-0"), tstr("-0"), tstr("NaN"))},
		{"CMD", []any{-0.0000012345678901234567, math.Inf(1), math.Inf(-1), []float64{1e6}, map[string]float64{"f": 1e6}, map[string]any{"f": 1e6}},
			tcmd(tstr("CMD"), tstr("-0.0000012345678901234567"), tstr("+Inf"), tstr("-Inf"), tstr("1000000"), tstr("f"), tstr("1000000"), tstr("f"), tstr("1000000"))},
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
		_, _, _, err := argsInfo([]any{"k", a})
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
			[]float32{0.5, -0.5, 1 << 27},
			[]float64{1.5, -2.5, 1 << 60, math.Nextafter(1e21, 0)},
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
			n, size, _, err := argsInfo(tc.args)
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
		n, _, _, err := argsInfo(tc.args)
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
		n, _, _, _ := argsInfo(args)
		buf = appendCommand(buf[:0], cmd, n, args)
	}
}

func BenchmarkAppendBulkFloat(b *testing.B) {
	for _, tc := range []struct {
		name  string
		value float64
		bits  int
	}{
		{"Float32Integer", 1 << 27, 32},
		{"Float32Fraction", float64(float32(0.1)), 32},
		{"Float64Integer", 1 << 60, 64},
		{"Float64Fraction", 0.1, 64},
		{"Float64OutsideInt64", math.Nextafter(1e21, 0), 64},
		{"Float64Exponent", 1e-7, 64},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			var buf [maxFloatBulk]byte
			for b.Loop() {
				appendBulkFloat(buf[:0], tc.value, tc.bits)
			}
		})
	}
}

type (
	testID     int64
	testStatus string
	testRaw    []byte
	testTTL    time.Duration
	testOctet  uint8
	testOctets []testOctet
	testOctet4 [4]byte
	testPoint  struct{ X, Y int }
	testRatio  float32
	testFlag   bool
	testTree   map[string]testTree
	testList   []testList
	testLoop   *testLoop
	testNames  []string
	testPing   []testPong
	testPong   []testPing
	testLevel  int
)

func (testLevel) String() string { return "level" }
func (testNames) String() string { return "names" }

func TestCommandDurations(t *testing.T) {
	// A duration is sent in the unit it is given in, as the number of them:
	// in seconds with the milliseconds as decimals, if there are any.
	for _, tc := range []struct {
		arg  Duration
		want string
	}{
		{Seconds(90 * time.Second), "90"},
		{Seconds(time.Hour), "3600"},
		{Seconds(1500 * time.Millisecond), "1.5"},
		{Seconds(250 * time.Millisecond), "0.25"},
		{Seconds(time.Millisecond), "0.001"},
		{Seconds(1050 * time.Millisecond), "1.05"},
		{Seconds(10010 * time.Millisecond), "10.01"},
		{Seconds(0), "0"},
		{Seconds(-time.Second), "-1"},
		{Seconds(-1500 * time.Millisecond), "-1.5"},
		{Seconds(-5 * time.Millisecond), "-0.005"},
		{Seconds(math.MaxInt64 / time.Millisecond * time.Millisecond), "9223372036.854"},
		{Seconds(math.MinInt64 / time.Millisecond * time.Millisecond), "-9223372036.854"},
		{Milliseconds(90 * time.Second), "90000"},
		{Milliseconds(1500 * time.Millisecond), "1500"},
		{Milliseconds(time.Millisecond), "1"},
		{Milliseconds(0), "0"},
		{Milliseconds(-time.Second), "-1000"},
		{Milliseconds(math.MaxInt64 / time.Millisecond * time.Millisecond), "9223372036854"},
		{Milliseconds(math.MinInt64 / time.Millisecond * time.Millisecond), "-9223372036854"},
	} {
		if got := fmt.Sprint(tc.arg); got != tc.want {
			t.Errorf("String: got %q, want %q", got, tc.want)
		}
		// By itself or in a []any, which keeps its place.
		got := encode(t, "CMD", tc.arg, []any{[]any{tc.arg}})
		if want := tcmd(tstr("CMD"), tstr(tc.want), tstr(tc.want)); got != want {
			t.Errorf("%T(%v): got %q, want %q", tc.arg, tc.arg, got, want)
		}
		// Commands past maxCmdBuf are streamed by a second encoder, through
		// a chunk buffer or straight into a large bufio.Writer.
		args := []any{strings.Repeat("x", maxCmdBuf+1), tc.arg, []any{tc.arg}}
		n, _, _, err := argsInfo(args)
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
				t.Errorf("%T(%v): streamed encoding through a %d-byte writer differs from the buffered one", tc.arg, tc.arg, size)
			}
		}
	}

	// They cost no allocation, like the basic types. The values are not
	// constants, which convert to an interface without allocating whether
	// or not the argument escapes.
	c := newTestConn(strings.Repeat("+OK\r\n", 102), 0)
	ctx := context.Background()
	ttl := time.Duration(time.Now().Unix()) * time.Second
	allocs := testing.AllocsPerRun(100, func() {
		if err := c.Exec(ctx, "SET", "k", "v", "EX", Seconds(ttl), []any{"PX", Milliseconds(ttl)}); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("expect 0 allocs, got %v", allocs)
	}

	// What Redis cannot keep, which is less than a millisecond, is no
	// argument, and nor is a number taken for a duration, nor a Duration
	// that neither Seconds nor Milliseconds made: an EXPIRE of 0 deletes.
	const less, round = " is less than a millisecond, the shortest time Redis takes: pass a time.Duration, as in Seconds(90*time.Second)",
		" is not a whole number of milliseconds, the shortest time Redis takes: round it, as in d.Round(time.Millisecond)"
	for _, tc := range []struct {
		arg  Duration
		want string
	}{
		{Seconds(90), "90ns" + less},
		{Seconds(-1), "-1ns" + less},
		{Milliseconds(1500), "1.5µs" + less},
		{Milliseconds(time.Millisecond - 1), "999.999µs" + less},
		{Seconds(1500 * time.Microsecond), "1.5ms" + round},
		{Milliseconds(time.Second + 1), "1.000000001s" + round},
		{Seconds(-time.Second - 1), "-1.000000001s" + round},
		{Duration{}, "zero value: pass Seconds(d) or Milliseconds(d)"},
		{Duration{d: time.Second}, "zero value: pass Seconds(d) or Milliseconds(d)"},
	} {
		// It prints as the time.Duration, not as what would be sent.
		if got := tc.arg.String(); got != tc.arg.d.String() {
			t.Errorf("String: got %q, want %q", got, tc.arg.d)
		}
		for _, args := range [][]any{{"k", tc.arg}, {[]any{"k", tc.arg}}, {map[string]any{"k": tc.arg}}} {
			want := tc.want
			if _, ok := args[0].(map[string]any); ok {
				want = noOrder // which comes first: out of the map, it has a place
			}
			_, _, _, err := argsInfo(args)
			if !errors.Is(err, ErrInvalidArgType) || !strings.Contains(err.Error(), fmt.Sprintf("%T", tc.arg)) || !strings.HasSuffix(err.Error(), ": "+want) {
				t.Errorf("%T in %T: got %v, want %q", tc.arg, args[len(args)-1], err, want)
			}
		}
	}

	// A type that means one thing in a command and another in the next is
	// for the caller to convert, whatever is under it and whatever its
	// methods: what to send for it would be a guess.
	ip := net.ParseIP("192.0.2.1")
	rawMessage := json.RawMessage(`{"a":1}`)
	rawMessageHint := "unsupported type: pass []byte(v)"
	if _, ok := any(rawMessage).(fmt.Stringer); ok {
		rawMessageHint += ", or v.String() for its text"
	}
	for _, tc := range []struct {
		arg  any
		want string
	}{
		{time.Minute, "no unit: pass Seconds(d) or Milliseconds(d)"},
		{ip, "text or bytes: pass its String() or []byte(ip)"},
		{time.Unix(0, 0), "a Unix time or text: pass t.Unix(), t.UnixMilli(), or t.Format(layout)"},
		// Nor is a type of the caller's taken for what is under it: the
		// error says how to pass that, and its text if it has one.
		{testTTL(time.Second), "unsupported type: pass int64(v)"},
		{testID(1), "unsupported type: pass int64(v)"},
		{testStatus("on"), "unsupported type: pass string(v)"},
		{testRaw("raw"), "unsupported type: pass []byte(v)"},
		{testLevel(7), "unsupported type: pass int64(v), or v.String() for its text"},
		{testOctets{1}, "unsupported type: pass its elements in a []any, each as uint64(v)"},
		{time.March, "unsupported type: pass int64(v), or v.String() for its text"},
		{json.Number("1.50"), "unsupported type: pass string(v)"},
		{rawMessage, rawMessageHint},
		{net.HardwareAddr{1, 2}, "unsupported type: pass []byte(v), or v.String() for its text"},
		{[4]byte{1}, "unsupported type: pass v[:]"},
		{errors.New("e"), "unsupported type: pass v.Error()"},
		{new(strings.Builder), "unsupported type: pass v.String()"},
		{new(int), "unsupported type: pass *v"},
		{new([]string), "unsupported type: pass *v"},
		{struct{ A int }{}, "unsupported type: pass its text or bytes, as from json.Marshal"},
		{map[string]bool{"k": true}, "unsupported type: pass a map[string]any, or its keys and values in a []any"},
		// What it says to pass is an argument: no hint leads to another.
		{new(testID), "unsupported type: pass int64(*v)"},
		{new(testStatus), "unsupported type: pass string(*v)"},
		{new(testRaw), "unsupported type: pass []byte(*v)"},
		{new([4]byte), "unsupported type: pass v[:]"},
		{new(testOctet4), "unsupported type: pass v[:]"},
		{new(*int), "unsupported type: pass **v"},
		{new(*testID), "unsupported type: pass int64(**v)"},
		{new(*[4]byte), "unsupported type: pass (*v)[:]"},
		{(*int)(nil), "nil pointer: leave it out, or pass an empty string"},
		{(*strings.Builder)(nil), "nil pointer: leave it out, or pass an empty string"},
		{(*time.Duration)(nil), "nil pointer: leave it out, or pass an empty string"},
		// As it would be sent: a float32 has fewer digits than its float64.
		{testRatio(0.1), "unsupported type: pass float32(v)"},
		{Optional[string]{}, "unsupported type: pass v.Value"},
		{new(Optional[int64]), "unsupported type: pass (*v).Value"},
		{[]Optional[string]{{}}, "unsupported type: pass its elements in a []any, each as v.Value"},
		{new(testLevel), "unsupported type: pass v.String()"},
		{&struct{ A int }{}, "unsupported type: pass its text or bytes, as from json.Marshal"},
		{new(testPoint), "unsupported type: pass its text or bytes, as from json.Marshal"},
		{[]testStatus{"on"}, "unsupported type: pass its elements in a []any, each as string(v)"},
		{[]testLevel{7}, "unsupported type: pass its elements in a []any, each as int64(v), or v.String() for its text"},
		{[]testPoint{{}}, "unsupported type: pass its elements in a []any, each as its text or bytes, as from json.Marshal"},
		{[]*string{nil}, "unsupported type: pass its elements in a []any, each as *v"},
		{[][]testID{{1}}, "unsupported type: pass its elements in a []any, each as its elements in a []any, each as int64(v)"},
		{[][]uint16{{1}}, "unsupported type: pass its elements in a []any, each as its elements in a []any"},
		{[][]string{{"a"}}, "unsupported type: pass its elements in a []any"},
		{[][]time.Duration{{1}}, "unsupported type: pass its elements in a []any, each as its elements in a []any, each as Seconds(d) or Milliseconds(d)"},
		{map[string][]string{"k": {"a"}}, "unsupported type: pass its keys and values in a []any"},
		{map[string][]testID{"k": {1}}, "unsupported type: pass its keys and values in a []any, each value as its elements in a []any, each as int64(v)"},
		{map[int]string{1: "a"}, "unsupported type: pass its keys and values in a []any"},
		// A key that is no argument is said too.
		{map[testStatus]testID{"k": 1}, "unsupported type: pass its keys and values in a []any, each key as string(v), each value as int64(v)"},
		{map[*string]string{nil: "a"}, "unsupported type: pass its keys and values in a []any, each key as *v"},
		{map[testPoint]string{{}: "a"}, "unsupported type: pass its keys and values in a []any, each key as its text or bytes, as from json.Marshal"},
		{map[time.Duration]string{1: "a"}, "unsupported type: pass its keys and values in a []any, each key as Seconds(d) or Milliseconds(d)"},
		// A method is called through the pointers to what has it.
		{new(*testLevel), "unsupported type: pass (*v).String()"},
		{new(error), "unsupported type: pass (*v).Error()"},
		{new(any), "unsupported type: pass *v"},
		{testFlag(true), "unsupported type: pass bool(v)"},
		// What is behind a pointer, or in an Optional, is no more of an
		// argument for it.
		{new(*time.Duration), "no unit: pass Seconds(d) or Milliseconds(d)"},
		{[]*time.Duration{nil}, "unsupported type: pass its elements in a []any, each as Seconds(d) or Milliseconds(d)"},
		{map[string]*time.Time{"k": nil}, "unsupported type: pass a map[string]any, or its keys and values in a []any, each value as t.Unix(), t.UnixMilli(), or t.Format(layout)"},
		{[]*net.IP{nil}, "unsupported type: pass its elements in a []any, each as its String() or []byte(ip)"},
		{Optional[time.Duration]{}, "unsupported type: pass Seconds(d) or Milliseconds(d)"},
		{Optional[Duration]{}, "unsupported type: pass v.Value"},
		{map[string]*time.Duration{"k": nil}, "unsupported type: pass its keys and values in a []any, each value as Seconds(d) or Milliseconds(d)"},
		{map[string]Optional[time.Duration]{"k": {}}, "unsupported type: pass its keys and values in a []any, each value as Seconds(d) or Milliseconds(d)"},
		{map[string]*Duration{"k": nil}, "unsupported type: pass its keys and values in a []any, each value as *v"},
		{Optional[*string]{}, "unsupported type: pass *v.Value"},
		{Optional[[4]byte]{}, "unsupported type: pass v.Value[:]"},
		{map[string][2]int{"k": {}}, "unsupported type: pass its keys and values in a []any, each value as its elements in a []any"},
		{testNames{"a"}, "unsupported type: pass its elements in a []any, or v.String() for its text"},
		// A type that holds itself has an end.
		{testTree{}, "unsupported type: pass its keys and values in a []any"},
		{testList{}, "unsupported type: pass its elements in a []any"},
		{[]testTree{nil}, "unsupported type: pass its elements in a []any, each as its keys and values in a []any"},
		{Optional[testList]{}, "unsupported type: pass its elements in a []any"},
		{testLoop(new(testLoop)), "unsupported type: pass a string, []byte, or number"},
		{testPing{}, "unsupported type: pass its elements in a []any, each as its elements in a []any"},
		{Optional[*Duration]{}, "unsupported type: pass *v.Value"},
		{new(Optional[Duration]), "unsupported type: pass (*v).Value"},
		{Optional[testID]{}, "unsupported type: pass int64(v.Value)"},
		{Optional[testPoint]{}, "unsupported type: pass its text or bytes, as from json.Marshal"},
		{[]error{nil}, "unsupported type: pass its elements in a []any, each as v.Error()"},
		{[]uint16{1}, "unsupported type: pass its elements in a []any"},
		{map[string]testID{"k": 1}, "unsupported type: pass a map[string]any, or its keys and values in a []any, each value as int64(v)"},
		{complex(1, 1), "unsupported type: pass a string, []byte, or number"},
		// Nor in what holds them.
		{[]time.Duration{time.Second}, "holds time.Duration, which has no unit: pass Seconds(d) or Milliseconds(d) for each, in a []any"},
		{map[string]time.Duration{"k": 1}, "holds time.Duration, which has no unit: pass Seconds(d) or Milliseconds(d) for each, in a []any"},
		{&ttl, "no unit: pass Seconds(d) or Milliseconds(d)"},
		{[]net.IP{ip}, "holds net.IP: text or bytes: pass its String() or []byte(ip)"},
		{[]time.Time{{}}, "holds time.Time: a Unix time or text: pass t.Unix(), t.UnixMilli(), or t.Format(layout)"},
		{&ip, "text or bytes: pass its String() or []byte(ip)"},
		{[]Duration{Seconds(time.Second)}, "unsupported type: pass them in a []any"},
		{map[string]Duration{"EX": Seconds(time.Second)}, "a map has no order, and a Duration is read by its place: pass it in a []any"},
		{new(Duration), "unsupported type: pass *v"},
		{new(*Duration), "unsupported type: pass **v"},
		{[]testTTL{1}, "unsupported type: pass its elements in a []any, each as int64(v)"},
	} {
		for _, args := range [][]any{{"k", tc.arg}, {[]any{"k", tc.arg}}, {map[string]any{"k": tc.arg}}} {
			want := tc.want
			if _, ok := args[0].(map[string]any); ok && !strings.HasPrefix(want, "nil pointer") {
				// A map cannot hold a duration, however it is wrapped.
				switch tc.arg.(type) {
				case time.Duration, *time.Duration, **time.Duration, Optional[time.Duration]:
					want = "no unit, and a map has no order: pass Seconds(d) or Milliseconds(d) in a []any"
				case *Duration, **Duration, Optional[Duration], Optional[*Duration], *Optional[Duration]:
					want = "a map has no order, and a Duration is read by its place: pass " + strings.TrimPrefix(want, "unsupported type: pass ") + " in a []any"
				}
			}
			_, _, _, err := argsInfo(args)
			if !errors.Is(err, ErrInvalidArgType) || !strings.Contains(err.Error(), fmt.Sprintf("%T", tc.arg)) || !strings.HasSuffix(err.Error(), ": "+want) {
				t.Errorf("%T in %T: got %v, want %q", tc.arg, args[len(args)-1], err, want)
			}
		}
	}
	if err := c.Exec(ctx, "EXPIRE", "k", time.Minute); !errors.Is(err, ErrInvalidArgType) || c.Err() != nil || c.Pending() != 0 {
		t.Fatalf("expect ErrInvalidArgType and a usable conn, got %v, conn error %v", err, c.Err())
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
		{[]any{nil}, "args[0] (nil): unsupported type: leave it out, or pass an empty string"},
		{[]any{"k", "EX", Seconds(time.Second), struct{}{}}, "args[3] (struct {}): unsupported type"},
		{[]any{[]any{"a", struct{}{}}}, "args[0] ([]interface {}): holds struct {}: unsupported type"},
		// A map holds one argument for each key, and no Duration, whose
		// place among the arguments says how the command reads it.
		{[]any{map[string]any{"k": []int{1}}}, "args[0] (map[string]interface {}): holds []int: a map holds one argument for each key: pass these in a []any"},
		{[]any{map[string]any{"k": []any{"a"}}}, "args[0] (map[string]interface {}): holds []interface {}: a map holds one argument for each key: pass these in a []any"},
		{[]any{"k", "v", map[string]any{"EX": Seconds(time.Second)}}, "args[2] (map[string]interface {}): holds redisgo.Duration: a map has no order, and a Duration is read by its place: pass it in a []any"},
		{[]any{map[string]any{"EX": Seconds(90)}}, "args[0] (map[string]interface {}): holds redisgo.Duration: a map has no order, and a Duration is read by its place: pass it in a []any"},
		{[]any{Milliseconds(1234567)}, "args[0] (redisgo.Duration): 1.234567ms is not a whole number of milliseconds, the shortest time Redis takes: round it, as in d.Round(time.Millisecond)"},
		{[]any{[]uint16{1}}, "args[0] ([]uint16): unsupported type"},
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
		_, _, _, err := argsInfo(tc.args)
		if !errors.Is(err, ErrInvalidArgType) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: got %v, want %q", tc.args, err, tc.want)
		}
	}

	// The index counts the caller's arguments, not those a Script adds.
	c := newTestConn("+OK\r\n", 0)
	ctx := context.Background()
	// A map sends each key before its value, which ZADD would take for
	// the score of the next member: it is refused, whatever it holds.
	for _, args := range [][]any{
		{"z", map[string]float64{"10": 20}},
		{"z", "NX", map[string]int{"a": 1}},
		{[]any{"z", map[string]any{"a": 1.5}}},
		{"z", map[string]string{}},
	} {
		err := c.Send(ctx, "zadd", args...)
		if want := "redisgo: invalid argument: ZADD takes each score before its member, and a map sends its key first: " +
			"pass scores and members in a []any"; !errors.Is(err, ErrInvalidArgType) || err.Error() != want || c.Pending() != 0 {
			t.Errorf("ZADD %v: got %v", args, err)
		}
	}
	for _, tc := range [][]any{{"ZADD", "z", []any{20, "10"}}, {"HSET", "h", map[string]float64{"10": 20}}, {"ZADDX", map[string]int{"a": 1}}} {
		if err := c.Send(ctx, tc[0].(string), tc[1:]...); err != nil {
			t.Errorf("%v: %v", tc, err)
		}
	}
	c = newTestConn("+OK\r\n", 0)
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
		"nil callback":                            cli.WithConn(ctx, nil),
		"nil Script":                              cli.LoadScript(ctx, nil),
		"no keys to watch":                        cli.Watch(ctx, nil, func(*Conn) error { return nil }),
		"Command without a name or Script":        c.Run(ctx, Command{}),
		"negative Skip count":                     pipe.Skip(-1),
		"subcommand of CLIENT, SCRIPT or HIMPORT": c.Exec(ctx, "CLIENT", 1),
	} {
		if !errors.Is(err, ErrInvalidArgType) || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want ErrInvalidArgType with %q", err, want)
		}
	}
}

func TestWaitNeedsSameConnectionAsWrites(t *testing.T) {
	for _, tc := range []struct {
		cmd  string
		args []any
	}{
		{"wait", []any{1, 100}},
		{"WAITAOF", []any{1, 0, Milliseconds(time.Second)}},
	} {
		wire := &captureWriteConn{FakeConn: FakeConn{reply: []byte(":1\r\n")}}
		client, err := Open("", WithDialer(func(context.Context) (*Conn, error) {
			return NewConn(wire)
		}))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { client.Close() })
		ctx := t.Context()
		err = client.Exec(ctx, tc.cmd, tc.args...)
		if !errors.Is(err, ErrSessionCommand) || !strings.Contains(err.Error(), "WithConn") || wire.buf.Len() != 0 {
			t.Errorf("single-command %s: %v; sent %q", tc.cmd, err, wire.buf.Bytes())
		}
		if err := client.WithConn(ctx, func(conn *Conn) error {
			if err := conn.Exec(ctx, "SET", "k", "v"); err != nil {
				return err
			}
			return conn.Exec(ctx, tc.cmd, tc.args...)
		}); err != nil {
			t.Errorf("scoped %s: %v", tc.cmd, err)
		}
	}
}

func TestReplicationCommandsAreNotRESP2Requests(t *testing.T) {
	conn := newTestConn("", 0)
	for _, args := range [][]string{{"sync"}, {"PSYNC", "?", "-1"}, {"REPLCONF", "ACK", "0"}} {
		err := conn.Send(t.Context(), args[0], args[1:])
		if !errors.Is(err, ErrInvalidArgType) || conn.Pending() != 0 || conn.bw.Buffered() != 0 {
			t.Fatalf("%v: got %v, pending %d, buffered %d", args, err, conn.Pending(), conn.bw.Buffered())
		}
	}
}

func TestHImportNeedsOneConnection(t *testing.T) {
	ctx := t.Context()
	wire := &captureWriteConn{FakeConn: FakeConn{reply: []byte("+OK\r\n")}}
	client, err := Open("", WithDialer(func(context.Context) (*Conn, error) {
		return NewConn(wire)
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	for _, args := range [][]any{{"prepare", "fs", "f"}, {[]byte("SET"), "k", "fs", "v"}, {"DISCARD", "fs"}, {"DISCARDALL"}} {
		if err := client.Exec(ctx, "himport", args...); !errors.Is(err, ErrSessionCommand) || !strings.Contains(err.Error(), "WithConn") || wire.buf.Len() != 0 {
			t.Fatalf("single-command HIMPORT %v: %v, sent %q", args, err, wire.buf.Bytes())
		}
	}
	err = client.WithConn(ctx, func(conn *Conn) error {
		if err := conn.Exec(ctx, "HIMPORT", "PREPARE", "fs", "f"); err != nil {
			return err
		}
		return conn.Exec(ctx, "HIMPORT", "SET", "k", "fs", "v")
	})
	if err != nil || wire.buf.Len() == 0 || client.Stats().Open != 0 {
		t.Fatalf("scoped HIMPORT: %v, sent %q, pool %+v", err, wire.buf.Bytes(), client.Stats())
	}
}

func TestSessionSubcommandRejectsNUL(t *testing.T) {
	conn := newTestConn("", 0)
	for _, cmd := range []string{"CLIENT", "SCRIPT", "HIMPORT"} {
		err := conn.Send(t.Context(), cmd, []any{[]byte("HELP\x00suffix")})
		if !errors.Is(err, ErrInvalidArgType) || !strings.Contains(err.Error(), "NUL") ||
			conn.Pending() != 0 || conn.bw.Buffered() != 0 || conn.state != 0 {
			t.Errorf("%s: %v, pending %d, buffered %d, state %d", cmd, err, conn.Pending(), conn.bw.Buffered(), conn.state)
		}
	}
}

func TestFloatArgBound(t *testing.T) {
	// A float is sent in at most maxNumLen bytes and reads back as itself,
	// with an exponent only where encoding/json writes one.
	check := func(f float64, bits int) {
		t.Helper()
		var tmp [maxNumLen]byte
		b := appendFloat(tmp[:0], f, bits)
		if len(b) > maxNumLen {
			t.Fatalf("%v: %q is %d bytes, over maxNumLen", f, b, len(b))
		}
		got, err := strconv.ParseFloat(string(b), bits)
		if err != nil || got != f && !(math.IsNaN(got) && math.IsNaN(f)) {
			t.Fatalf("%v: sent as %q, which reads back as %v, %v", f, b, got, err)
		}
		if f != 0 && f == math.Trunc(f) && f >= -0x1p63 && f < 0x1p63 {
			if integer := strconv.FormatInt(int64(f), 10); string(b) != integer {
				t.Fatalf("%v: sent as %q, want Redis integer %s", f, b, integer)
			}
		}
		if f != 0 && !math.IsInf(f, 0) && !math.IsNaN(f) {
			lower, upper := 1e-6, 1e21
			if bits == 32 {
				lower, upper = float64(float32(lower)), float64(float32(upper))
			}
			abs := math.Abs(f)
			if bytes.ContainsAny(b, "eE") != (abs < lower || abs >= upper) {
				t.Fatalf("float%d(%v): unexpected notation %q", bits, f, b)
			}
			if abs >= 0x1p63 && abs < upper {
				if want := strconv.FormatFloat(f, 'f', 0, bits); string(b) != want {
					t.Fatalf("float%d(%v): sent as %q, want exact integer %s", bits, f, b, want)
				}
			}
		}
	}
	for _, edge := range []float64{1e-6, 0x1p24, 0x1p53, 0x1p63, 0x1p64, 1e21} {
		for _, toward := range []float64{0, math.Inf(1)} {
			check(math.Nextafter(edge, toward), 64)
			check(float64(math.Nextafter32(float32(edge), float32(toward))), 32)
		}
	}
	for _, f := range []float64{0, math.Copysign(0, -1), 1, -1, 2592000, 1e6, 1e15, 1e20, 999999999999999868928, 1e21, 1e-6, 999e-9,
		-0.0000012345678901234567, -1.2345678901234567e-05, -123456789012345680000, 0.1, -math.MaxFloat64,
		math.SmallestNonzeroFloat64, -math.SmallestNonzeroFloat64, 2.2250738585072014e-308, math.MaxInt64, math.MinInt64,
		math.Inf(1), math.Inf(-1), math.NaN()} {
		check(f, 64)
		check(float64(float32(f)), 32)
	}
	rnd := rand.New(rand.NewPCG(1, 2))
	for range 200000 {
		check(math.Float64frombits(rnd.Uint64()), 64)
		check(float64(math.Float32frombits(rnd.Uint32())), 32)
		// Around the bounds of the plain form, where it is longest.
		check(-math.Float64frombits(rnd.Uint64()>>12|0x3ea<<52), 64) // 1e-6 and up
		check(-math.Float64frombits(rnd.Uint64()>>12|0x444<<52), 64) // about 1e21
	}
}

func TestStreamChunkBoundary(t *testing.T) {
	// A number that ends anywhere near the end of the chunk a large command
	// is streamed through is written as in a buffer that has the room.
	for _, arg := range []any{
		Seconds(-9223372036854 * time.Millisecond), Milliseconds(-9223372036854 * time.Millisecond),
		int64(math.MinInt64), uint64(math.MaxUint64), -0.0000012345678901234567, float32(-1.2345678e-05), true,
	} {
		for k := range 80 {
			args := []any{strings.Repeat("x", maxCmdBuf-80+k), arg, []any{arg}, map[string]any{"k": arg}}
			if _, ok := arg.(Duration); ok {
				args = args[:3] // which a map does not hold
			}
			n, _, _, err := argsInfo(args)
			if err != nil {
				t.Fatal(err)
			}
			want := appendCommand(nil, "CMD", n, args)
			var out bytes.Buffer
			bw := bufio.NewWriterSize(&out, 256)
			if err := writeCommand(bw, "CMD", n, args); err != nil {
				t.Fatal(err)
			}
			if err := bw.Flush(); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(out.Bytes(), want) {
				t.Fatalf("%T, %d bytes before the end: the streamed command differs", arg, 80-k)
			}
		}
	}
}

func TestDurationUnit(t *testing.T) {
	// Where this package knows the unit a command reads, a Duration in the
	// other one is refused, and a fraction of a second where Redis takes
	// whole seconds: it would take either for another time.
	cw := &captureWriteConn{FakeConn: FakeConn{reply: []byte("+OK\r\n")}}
	c, err := NewConn(cw, WithReadTimeout(time.Second), WithWriteTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	sec, ms, frac := Seconds(2*time.Second), Milliseconds(2*time.Second), Seconds(1500*time.Millisecond)
	fracMs, zero, zeroMs := Milliseconds(1500*time.Millisecond), Seconds(0), Milliseconds(0)
	const (
		ok       = ""
		takesSec = " takes seconds: pass Seconds(d)"
		takesMs  = " takes milliseconds: pass Milliseconds(d)"
		whole    = " takes whole seconds, which 1.5s is not: use "
		withMs   = " with Milliseconds(d), or round d"
		unix     = " takes a Unix time, not a duration: pass t.Unix()"
		unixMs   = " takes a Unix time, not a duration: pass t.UnixMilli()"
		forever  = " of 0 blocks forever: pass the number 0 to say so"
	)
	for _, tc := range []struct {
		cmd  string
		args []any
		want string
	}{
		{"EXPIRE", []any{"k", sec}, ok},
		{"EXPIRE", []any{"k", sec, "NX"}, ok},
		{"EXPIRE", []any{"k", ms}, "EXPIRE" + takesSec},
		{"expire", []any{"k", frac}, "EXPIRE" + whole + "PEXPIRE" + withMs},
		{"EXPIRE", []any{"k", fracMs}, "EXPIRE" + whole + "PEXPIRE" + withMs},
		{"EXPIRE", []any{[]any{"k", ms}}, "EXPIRE" + takesSec},
		{"PEXPIRE", []any{"k", ms}, ok},
		{"PEXPIRE", []any{"k", fracMs}, ok},
		{"PEXPIRE", []any{"k", sec, "GT"}, "PEXPIRE" + takesMs},
		{"SETEX", []any{"k", sec, "v"}, ok},
		{"SETEX", []any{"k", ms, "v"}, "SETEX" + takesSec},
		{"SETEX", []any{"k", frac, "v"}, "SETEX" + whole + "PSETEX" + withMs},
		{"PSETEX", []any{"k", ms, "v"}, ok},
		{"PSETEX", []any{"k", sec, "v"}, "PSETEX" + takesMs},
		{"HEXPIRE", []any{"h", sec, "FIELDS", 1, "f"}, ok},
		{"HEXPIRE", []any{"h", ms, "FIELDS", 1, "f"}, "HEXPIRE" + takesSec},
		{"HEXPIRE", []any{"h", frac, "FIELDS", 1, "f"}, "HEXPIRE" + whole + "HPEXPIRE" + withMs},
		{"HPEXPIRE", []any{"h", ms, "FIELDS", 1, "f"}, ok},
		{"HPEXPIRE", []any{"h", sec, "FIELDS", 1, "f"}, "HPEXPIRE" + takesMs},
		{"RESTORE", []any{"k", ms, "dump"}, ok},
		{"RESTORE", []any{"k", sec, "dump"}, "RESTORE ttl" + takesMs},
		{"RESTORE", []any{"k", ms, "dump", "REPLACE", "IDLETIME", sec, "FREQ", 1}, ok},
		{"RESTORE", []any{"k", ms, "dump", "IDLETIME", ms}, "RESTORE IDLETIME" + takesSec},
		{"RESTORE", []any{"k", ms, "dump", "IDLETIME", frac}, "RESTORE IDLETIME takes whole seconds, which 1.5s is not: round d"},
		{"RESTORE", []any{"k", ms, "dump", "REPLACE", "ABSTTL"}, "RESTORE ttl with ABSTTL" + unixMs},
		{"RESTORE", []any{"k", sec, "dump", "absttl"}, "RESTORE ttl with ABSTTL" + unixMs},
		{"RESTORE", []any{"k", int64(1700000000000), "dump", "ABSTTL"}, ok},
		{"RESTORE", []any{"k", ms, "ABSTTL"}, ok},
		{"RESTORE", []any{"k", ms, "dump", "FREQ", "ABSTTL"}, ok},
		// After an option, wherever it is among them.
		{"SET", []any{"k", "v", "EX", sec}, ok},
		{"SET", []any{"k", "v", "PX", ms}, ok},
		{"SET", []any{"k", "v", "NX", "ex", ms}, "SET EX" + takesSec},
		{"SET", []any{"k", "v", "px", sec, "GET"}, "SET PX" + takesMs},
		{"SET", []any{"k", "v", "EX", frac}, "SET EX" + whole + "PX" + withMs},
		{"set", []any{"k", "v", []any{"PX", sec}}, "SET PX" + takesMs},
		{"SET", []any{"k", []byte("v"), []byte("EX"), ms}, "SET EX" + takesSec},
		{"GETEX", []any{"k", "EX", sec}, ok},
		{"GETEX", []any{"k", "PX", sec}, "GETEX PX" + takesMs},
		{"GETEX", []any{"k", "EX", frac}, "GETEX EX" + whole + "PX" + withMs},
		{"HSETEX", []any{"h", "EX", sec, "FIELDS", 1, "f", "v"}, ok},
		{"HSETEX", []any{"h", "PX", sec, "FIELDS", 1, "f", "v"}, "HSETEX PX" + takesMs},
		{"HSETEX", []any{"h", "FNX", "PX", sec, "FIELDS", 1, "f", "v"}, "HSETEX PX" + takesMs},
		{"HGETEX", []any{"h", "PX", ms, "FIELDS", 1, "f"}, ok},
		{"HGETEX", []any{"h", "EX", ms, "FIELDS", 1, "f"}, "HGETEX EX" + takesSec},
		{"MSETEX", []any{1, "k", "v", "EX", sec}, ok},
		{"MSETEX", []any{1, "k", "v", "PX", sec}, "MSETEX PX" + takesMs},
		{"MSETEX", []any{"2", "a", "1", "b", "2", "XX", "EX", ms}, "MSETEX EX" + takesSec},
		{"MSETEX", []any{1, map[string]string{"k": "v"}, "EX", ms}, "MSETEX EX" + takesSec},
		// A key, a value, and a field are not options, whatever their name,
		// nor is the value that another option compares with.
		{"SET", []any{"EX", ms}, ok},
		{"SET", []any{"PX", sec, "EX", sec}, ok},
		{"SET", []any{"k", sec}, ok},
		{"SET", []any{"k", "EX", "PX", sec}, "SET PX" + takesMs},
		{"SET", []any{"k", "v", "IFEQ", "EX", "PX", ms}, ok},
		{"SET", []any{"k", "v", "IFEQ", "PX", "EX", ms}, "SET EX" + takesSec},
		{"SET", []any{"k", "v", "IFNE", "PX", "EX", ms}, "SET EX" + takesSec},
		{"SET", []any{"k", "v", "IFDEQ", "PX", "EX", ms}, "SET EX" + takesSec},
		{"SET", []any{"k", "v", "IFDNE", "PX", "EX", ms}, "SET EX" + takesSec},
		{"GETEX", []any{"PX", "EX", sec}, ok},
		{"GETEX", []any{"PX", "EX", ms}, "GETEX EX" + takesSec},
		{"HSETEX", []any{"h", "EX", sec, "FIELDS", 1, "PX", sec}, ok},
		{"HSETEX", []any{"h", "FIELDS", 2, "EX", ms, "PX", sec, "EX", sec}, ok},
		{"HGETEX", []any{"h", "FIELDS", 2, "EX", "PX", "PX", ms}, ok},
		{"HSETEX", []any{"h", "FIELDS", "x", "PX", sec}, ok},
		{"HSETEX", []any{"h", "FIELDS", -1, "PX", sec}, ok},
		{"HSETEX", []any{"h", "FIELDS", math.MaxInt32, "PX", sec}, ok},
		{"HSETEX", []any{"h", "FIELDS", frac, "PX", sec}, ok},
		// However the number of fields or keys is written, if it is one.
		{"HSETEX", []any{"h", "FIELDS", 1.0, "PX", "EX", "PX", sec}, "HSETEX PX" + takesMs},
		{"HGETEX", []any{"h", "FIELDS", Seconds(time.Second), "EX", "PX", sec}, "HGETEX PX" + takesMs},
		{"HGETEX", []any{"h", "FIELDS", Milliseconds(2 * time.Millisecond), "EX", "PX", "EX", ms}, "HGETEX EX" + takesSec},
		{"MSETEX", []any{true, "EX", "PX", "PX", sec}, "MSETEX PX" + takesMs},
		{"MSETEX", []any{uint8(1), "EX", "PX", "EX", ms}, "MSETEX EX" + takesSec},
		// An option may come after the fields.
		{"HSETEX", []any{"h", "FIELDS", 1, "f", "v", "PX", sec}, "HSETEX PX" + takesMs},
		{"HSETEX", []any{"h", "FIELDS", 2, "f", "v", "g", "w", "FNX", "EX", frac}, "HSETEX EX" + whole + "PX" + withMs},
		{"HSETEX", []any{"h", "fields", "1", "PX", "EX", "EXAT", sec}, "HSETEX EXAT" + unix},
		{"HGETEX", []any{"h", "FIELDS", 1, "f", "EX", ms}, "HGETEX EX" + takesSec},
		{"HGETEX", []any{"h", "FIELDS", 2, "PX", "EX", "PXAT", ms}, "HGETEX PXAT" + unixMs},
		{"HGETEX", []any{"h", "FIELDS", 1, "f", "PX", ms}, ok},
		{"HSETEX", []any{"PX", "EX", ms, "FIELDS", 1, "f", "v"}, "HSETEX EX" + takesSec},
		{"HGETEX", []any{"PX", "EX", ms, "FIELDS", 1, "f"}, "HGETEX EX" + takesSec},
		{"MSETEX", []any{2, "EX", "PX", "PX", "EX", "EX", sec}, ok},
		{"HSET", []any{"h", "EX", ms, "PX", sec}, ok},
		// A Unix time is no duration.
		{"EXPIREAT", []any{"k", sec}, "EXPIREAT" + unix},
		{"PEXPIREAT", []any{"k", ms}, "PEXPIREAT" + unixMs},
		{"HEXPIREAT", []any{"h", sec, "FIELDS", 1, "f"}, "HEXPIREAT" + unix},
		{"HPEXPIREAT", []any{"h", ms, "FIELDS", 1, "f"}, "HPEXPIREAT" + unixMs},
		{"SET", []any{"k", "v", "EXAT", sec}, "SET EXAT" + unix},
		{"GETEX", []any{"k", "pxat", ms}, "GETEX PXAT" + unixMs},
		{"HSETEX", []any{"h", "EXAT", sec, "FIELDS", 1, "f", "v"}, "HSETEX EXAT" + unix},
		{"MSETEX", []any{1, "k", "v", "PXAT", ms}, "MSETEX PXAT" + unixMs},
		{"EXPIREAT", []any{"k", 1700000000}, ok},
		{"SET", []any{"k", "v", "EXAT", 1700000000}, ok},
		// A timeout may be a fraction of a second.
		{"BLPOP", []any{"q", sec}, ok},
		{"BLPOP", []any{"q", frac}, ok},
		{"BLPOP", []any{"q", ms}, "BLPOP timeout" + takesSec},
		{"brpop", []any{"a", "b", ms}, "BRPOP timeout" + takesSec},
		{"BLMOVE", []any{"a", "b", "LEFT", "RIGHT", ms}, "BLMOVE timeout" + takesSec},
		{"BRPOPLPUSH", []any{"a", "b", ms}, "BRPOPLPUSH timeout" + takesSec},
		{"BZPOPMIN", []any{"z", ms}, "BZPOPMIN timeout" + takesSec},
		{"BZPOPMAX", []any{[]any{"z", ms}}, "BZPOPMAX timeout" + takesSec},
		{"BLMPOP", []any{frac, 1, "q", "LEFT"}, ok},
		{"BLMPOP", []any{ms, 1, "q", "LEFT"}, "BLMPOP timeout" + takesSec},
		{"BZMPOP", []any{ms, 1, "z", "MIN"}, "BZMPOP timeout" + takesSec},
		{"WAIT", []any{1, ms}, ok},
		{"WAIT", []any{1, sec}, "WAIT timeout" + takesMs},
		{"WAITAOF", []any{1, 0, sec}, "WAITAOF timeout" + takesMs},
		{"XREAD", []any{"BLOCK", ms, "STREAMS", "s", "$"}, ok},
		{"XREAD", []any{"COUNT", 1, "block", sec, "STREAMS", "s", "$"}, "XREAD BLOCK" + takesMs},
		{"XREADGROUP", []any{"GROUP", "g", "c", "BLOCK", sec, "STREAMS", "s", ">"}, "XREADGROUP BLOCK" + takesMs},
		// Zero is how Redis says forever, which a duration of zero is not.
		{"BLPOP", []any{"q", zero}, "BLPOP timeout" + forever},
		{"BLPOP", []any{"q", zeroMs}, "BLPOP timeout" + forever},
		{"BLMPOP", []any{zero, 1, "q", "LEFT"}, "BLMPOP timeout" + forever},
		{"WAIT", []any{1, zeroMs}, "WAIT timeout" + forever},
		{"XREAD", []any{"BLOCK", zeroMs, "STREAMS", "s", "$"}, "XREAD BLOCK" + forever},
		{"BLPOP", []any{"q", 0}, ok},
		{"XREAD", []any{"BLOCK", 0, "STREAMS", "s", "$"}, ok},
		{"EXPIRE", []any{"k", zero}, ok},
		{"PEXPIRE", []any{"k", zeroMs}, ok},
		// The idle times of pending stream entries.
		{"XCLAIM", []any{"s", "g", "c", ms, "0-1"}, ok},
		{"XCLAIM", []any{"s", "g", "c", zeroMs, "0-1"}, ok},
		{"XCLAIM", []any{"s", "g", "c", sec, "0-1"}, "XCLAIM min-idle-time" + takesMs},
		{"XCLAIM", []any{"s", "g", "c", ms, "0-1", "0-2", "RETRYCOUNT", 3, "IDLE", ms, "JUSTID"}, ok},
		{"XCLAIM", []any{"s", "g", "c", ms, "0-1", "IDLE", sec}, "XCLAIM IDLE" + takesMs},
		{"XCLAIM", []any{"s", "g", "c", ms, "0-1", "LASTID", "IDLE", "TIME", ms}, "XCLAIM TIME" + unixMs},
		{"XAUTOCLAIM", []any{"s", "g", "c", sec, "0"}, "XAUTOCLAIM min-idle-time" + takesMs},
		{"XPENDING", []any{"s", "g", "IDLE", ms, "-", "+", 10}, ok},
		{"XPENDING", []any{"s", "g", "IDLE", sec, "-", "+", 10}, "XPENDING IDLE" + takesMs},
		{"XREADGROUP", []any{"GROUP", "g", "c", "CLAIM", zeroMs, "STREAMS", "s", ">"}, ok},
		{"XREADGROUP", []any{"GROUP", "g", "c", "CLAIM", sec, "STREAMS", "s", ">"}, "XREADGROUP CLAIM" + takesMs},
		// A number or a string is the caller's own, and so is a Duration
		// where it is a value, or in a command this package does not know.
		{"EXPIRE", []any{"k", 1.5}, ok},
		{"PEXPIRE", []any{"k", "90"}, ok},
		{"SET", []any{"k", "v", "PX", 90}, ok},
		{"BLPOP", []any{"q", 0.5}, ok},
		{"EXPIRE", []any{ms, 1}, ok},
		{"RPUSH", []any{"q", sec, ms, frac}, ok},
		{"TOUCH", []any{sec, ms}, ok},
	} {
		written, buffered, pending, block, blockIn := cw.buf.Len(), c.bw.Buffered(), c.Pending(), c.br.block, c.blockIn
		err := c.Send(ctx, tc.cmd, tc.args...)
		if tc.want == ok {
			if err != nil || c.Pending() != pending+1 {
				t.Errorf("%s %v: %v", tc.cmd, tc.args, err)
			}
			continue
		}
		if !errors.Is(err, ErrInvalidArgType) || err.Error() != "redisgo: invalid argument: "+tc.want {
			t.Errorf("%s %v: got %v, want %q", tc.cmd, tc.args, err, tc.want)
		}
		// Nothing of it was sent or counted, and it extends no read timeout.
		if c.Err() != nil || c.Pending() != pending || cw.buf.Len() != written || c.bw.Buffered() != buffered ||
			c.br.block != block || c.blockIn != blockIn {
			t.Fatalf("%s %v: a refused command left its mark: pending %d, error %v", tc.cmd, tc.args, c.Pending(), c.Err())
		}
	}

	// A refused blocking command does not extend the read timeout, also in
	// a transaction, where it would not block.
	c = newTestConn("+OK\r\n+QUEUED\r\n*1\r\n+OK\r\n", 0)
	if err := c.Exec(ctx, "BLPOP", "q", ms); !errors.Is(err, ErrInvalidArgType) || c.br.block != 0 || c.blockIn != 0 || c.blocked {
		t.Fatalf("BLPOP in milliseconds: got %v, block %v", err, c.br.block)
	}
	err = c.Tx(ctx, func(tx *Tx) error {
		tx.Send("SET", "k", "v", "EX", sec)
		tx.Send("BLPOP", "q", ms)
		return nil
	})
	if !errors.Is(err, ErrInvalidArgType) || !strings.Contains(err.Error(), "BLPOP timeout"+takesSec) {
		t.Fatalf("BLPOP in milliseconds in a Tx: got %v", err)
	}
	// Nor does a Command or a Pipeline take one.
	c = newTestConn("+OK\r\n", 0)
	if err := c.Run(ctx, Cmd("PEXPIRE", "k", sec)); !errors.Is(err, ErrInvalidArgType) {
		t.Fatalf("Run: got %v", err)
	}
	p, err := c.Pipeline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p.Send("EXPIRE", "k", ms)
	if err := p.Flush(); !errors.Is(err, ErrInvalidArgType) {
		t.Fatalf("Pipeline: got %v", err)
	}
}
