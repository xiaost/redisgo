package redisgo

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func encode(t *testing.T, cmd string, args ...any) string {
	t.Helper()
	n, size, err := argsInfo(args)
	mustNoErr(t, err)
	b := appendCommand(nil, cmd, n, args)
	if len(b) > cmdSize(cmd, size) || strings.Count(string(b), "\r\n") != 1+2*(n+1) {
		t.Fatalf("bad encoded %d (bound %d): %q", len(b), cmdSize(cmd, size), b)
	}
	return string(b)
}

func TestCommand(t *testing.T) {
	for _, c := range []struct {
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
		{"CMD", []any{[]float32{1 << 27}, []float64{1 << 60}, []any{float64(-1 << 60), float32(-1 << 27)}},
			tcmd(tstr("CMD"), tstr("134217728"), tstr("1152921504606846976"), tstr("-1152921504606846976"), tstr("-134217728"))},
		{"CMD", []any{math.Copysign(0, -1), float32(math.Copysign(0, -1)), math.NaN()},
			tcmd(tstr("CMD"), tstr("-0"), tstr("-0"), tstr("NaN"))},
		{"CMD", []any{-0.0000012345678901234567, math.Inf(1), math.Inf(-1), []float64{1e6}, []any{1e6}},
			tcmd(tstr("CMD"), tstr("-0.0000012345678901234567"), tstr("+Inf"), tstr("-Inf"), tstr("1000000"), tstr("1000000"))},
	} {
		if got := encode(t, c.cmd, c.args...); got != c.want {
			t.Errorf("%s %v:\nexpect: %q\nget:    %q", c.cmd, c.args, c.want, got)
		}
	}

	// Bulk lengths and argument counts around the 1- and 2-digit headers that
	// appendBulkString and appendCommand write without strconv.
	for _, n := range []int{0, 1, 8, 9, 10, 11, 99, 100, 101} {
		s := strings.Repeat("a", n)
		if got, want := encode(t, "CMD", s), tcmd(tstr("CMD"), tstr(s)); got != want {
			t.Errorf("bulk of %d bytes:\nexpect: %q\nget:    %q", n, want, got)
		}
		want := tcmd(append([]string{tstr("CMD")}, slices.Repeat([]string{tstr("")}, n)...)...)
		if got := encode(t, "CMD", make([]string, n)); got != want {
			t.Errorf("%d args:\nexpect: %q\nget:    %q", n, want, got)
		}
	}
}

func TestCommandInvalidArgs(t *testing.T) {
	const mapHint = "put its keys and values in a []any, in the order that the command takes them"
	cyc := []any{nil}
	cyc[0] = cyc
	deep := []any{"leaf"}
	for range maxArgDepth {
		deep = []any{deep}
	}
	cyclicMap := map[string]any{}
	cyclicMap["self"] = cyclicMap

	for i, tc := range []struct {
		args []any
		want string
	}{
		{[]any{"k", map[string]string{"f": "v"}}, "args[1] (map[string]string): a map has no order: " + mapHint},
		{[]any{"k", map[string]any{}}, "args[1] (map[string]interface {}): a map has no order: " + mapHint},
		{[]any{"k", map[string]int{"f": 1}}, "args[1] (map[string]int): a map has no order: " + mapHint},
		{[]any{"k", []any{"f", map[string][]byte{"f": nil}}}, "args[1][1] (map[string][]uint8): a map has no order: " + mapHint},
		{[]any{"k", map[int]string{1: "v"}}, "args[1] (map[int]string): a map has no order: " + mapHint},
		{[]any{cyclicMap}, "args[0] (map[string]interface {}): a map has no order: " + mapHint},
		{[]any{"k", 1i}, "args[1]"}, {[]any{"k", []struct{}{}}, "args[1]"},
		{[]any{"k", map[string][]int{"k": {1}}}, "args[1]"}, {[]any{"k", deep}, "args[1]"},
		{[]any{"k", struct{}{}}, "args[1] (struct {}): unsupported type: encode it as a string or []byte, as json.Marshal does"},
		{[]any{nil}, "args[0] is nil: leave it out"},
		{[]any{"k", "EX", Seconds(time.Second), struct{}{}}, "args[3] (struct {}): unsupported type"},
		{[]any{[]any{"a", struct{}{}}}, "args[0][1] (struct {}): unsupported type"},
		{[]any{[]any{"a", []any{"b", testID(1)}}}, "args[0][1][1] (redisgo.testID): unsupported type: pass int64(v)"},
		{[]any{"k", cyc}, "args[1][0][0][0][0][0][0][0][0] ([]interface {}): nested more than 8 deep: flatten it into one []any"},
		{[]any{[]uint16{1}}, "args[0] ([]uint16): unsupported type: put its elements in a []any"},
		{[]any{&struct{}{}}, "args[0] (*struct {}): unsupported type"},
		{[]any{"k", testID(1)}, "args[1] (redisgo.testID): unsupported type"},
		{[]any{[]any{testLevel(1)}}, "args[0][0] (redisgo.testLevel): unsupported type: pass int64(v) or v.String()"},
		{[]any{[]testID{1}}, "args[0] ([]redisgo.testID): unsupported type"},
		{[]any{testOctets{1}}, "args[0] (redisgo.testOctets): unsupported type"},
		{[]any{[]any{[]testOctet{1}}}, "args[0][0] ([]redisgo.testOctet): unsupported type"},
	} {
		if _, _, err := argsInfo(tc.args); !errors.Is(err, ErrInvalidArgument) || !strings.HasPrefix(err.Error(), "redisgo: invalid argument: "+tc.want) {
			t.Errorf("%d: got %v, want prefix %q", i, err, tc.want)
		}
	}

	ctx := context.Background()
	c := newTestConn("+PONG\r\n+OK\r\n+OK\r\n+OK\r\n", 0)
	defer c.Close()
	if err := c.Exec(ctx, Cmd("HSET", "k", map[string]string{"f": "v"})); !errors.Is(err, ErrInvalidArgument) || c.pd != 0 || c.bw.Buffered() != 0 {
		t.Fatalf("HSET map: %v", err)
	}
	if err := sendRaw(c, "SET", "k", struct{}{}); !errors.Is(err, ErrInvalidArgument) || c.Err() != nil || c.pd != 0 || c.bw.Buffered() != 0 {
		t.Fatalf("conn poisoned: %v", c.Err())
	}
	if b, err := c.Bytes(ctx, Cmd("PING")); err != nil || string(b) != "PONG" {
		t.Fatal(b, err)
	}
	for _, args := range [][]any{{"z", map[string]float64{"10": 20}}, {"z", "NX", map[string]int{"a": 1}}, {[]any{"z", map[string]any{"a": 1.5}}}} {
		if err := sendRaw(c, "zadd", args...); !errors.Is(err, ErrInvalidArgument) || !strings.HasSuffix(err.Error(), mapHint) || c.pd != 0 {
			t.Errorf("ZADD %v: %v", args, err)
		}
	}
	for _, tc := range [][]any{{"ZADD", "z", []any{20, "10"}}, {"HSET", "h", []any{"10", 20}}} {
		mustNoErr(t, sendRaw(c, tc[0].(string), tc[1:]...))
	}

	c2 := newTestConn("+OK\r\n", 0)
	defer c2.Close()
	sc := NewScript("return 1")
	cli := openFakeClient(t, "+OK\r\n")
	for want, err := range map[string]error{
		"args[1] (struct {})": c2.Exec(ctx, sc.Cmd([]string{"key"}, "ok", struct{}{})),
		"args[0] (struct {})": c2.Pipeline(ctx, func(p Pipeline) error { p.Send(sc.CmdSHA(nil, struct{}{})); return p.Err() }),
		"nil callback":        cli.WithConn(ctx, nil),
		"nil or zero *Script": cli.LoadScript(ctx, nil),
		"Watch without keys":  cli.Watch(ctx, nil, func(*Conn) error { return nil }),
		"zero Command, or Cmd with an empty command name": c2.Exec(ctx, Command{}),
		"Cmd with an empty command name":                  c2.Exec(ctx, Cmd("", "k")),
		"negative Skip count":                             c2.Pipeline(ctx, func(p Pipeline) error { return p.Skip(-1) }),
		"over 512M elements":                              c2.Exec(ctx, Cmd("MGET", bigArgDAG())),
	} {
		if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), want) || c2.Err() != nil || c2.pd != 0 {
			t.Errorf("got %v, want %q (cerr=%v pd=%d)", err, want, c2.Err(), c2.pd)
		}
	}

	// Command names with whitespace or control bytes are refused without echoing the name.
	for _, badName := range []string{"CONFIG GET", "SET\tk", "GET\r\n", "GET\n", "GET\x00secret", "GET\x1f", "GET\x7f", " PING"} {
		for label, err := range map[string]error{
			"Client": cli.Exec(ctx, Cmd(badName, "a")),
			"Conn":   c2.Exec(ctx, Cmd(badName, "a")),
			"Pipe":   c2.Pipeline(ctx, func(p Pipeline) error { p.Send(Cmd(badName, "a")); return p.Err() }),
			"Tx":     c2.Tx(ctx, func(tx Tx) error { tx.Send(Cmd(badName, "a")); return tx.Err() }),
		} {
			if err != errCmdNameSpace || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "CONFIG") {
				t.Errorf("%s %q: got %v, want %v", label, badName, err, errCmdNameSpace)
			}
		}
	}

	// Nil ctx takes precedence identically on Client and Conn even with a bad Command.
	if err := cli.Exec(nil, Command{}); err != errNilCtx {
		t.Errorf("Client nil ctx + zero Command: got %v, want %v", err, errNilCtx)
	}
	if err := c2.Exec(nil, Command{}); err != errNilCtx {
		t.Errorf("Conn nil ctx + zero Command: got %v, want %v", err, errNilCtx)
	}

	// Outgoing RESP2 bounds (512MB bulk, 512M elements), tested at exact boundaries via maxCmdLen.
	if maxCmdLen != maxLen {
		t.Fatalf("maxCmdLen=%d, want %d", maxCmdLen, maxLen)
	}
	func() {
		defer func(n int) { maxCmdLen = n }(maxCmdLen)
		maxCmdLen = 64
		okStr, bigStr := strings.Repeat("a", 64), strings.Repeat("a", 65)
		okBytes, bigBytes := []byte(okStr), []byte(bigStr)
		okList, bigList := make([]string, 63), make([]string, 64)
		okVals, bigVals := make([]any, 63), make([]any, 64)
		for i := range okVals {
			okVals[i], bigVals[i] = "x", "x"
		}
		bigVals[63] = "x"

		for name, cmd := range map[string]Command{
			"name ok":     Cmd(okStr),
			"string ok":   Cmd("SET", okStr, okBytes),
			"[]string ok": Cmd("MGET", okList),
			"[]any ok":    Cmd("MGET", okVals),
		} {
			if err := newTestConn("+OK\r\n", 0).Exec(ctx, cmd); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
		for name, tc := range map[string]struct {
			cmd  Command
			want error
		}{
			"name too large":       {Cmd(bigStr), errNameTooLarge},
			"string too large":     {Cmd("SET", "k", bigStr), errBulkTooLarge},
			"[]byte too large":     {Cmd("SET", "k", bigBytes), errBulkTooLarge},
			"[]string elem large":  {Cmd("MGET", []string{bigStr}), errBulkTooLarge},
			"[][]byte elem large":  {Cmd("MGET", [][]byte{bigBytes}), errBulkTooLarge},
			"[]any string large":   {Cmd("MGET", []any{bigStr}), errBulkTooLarge},
			"[]any []string large": {Cmd("MGET", []any{[]string{bigStr}}), errBulkTooLarge},
			"[]string too many":    {Cmd("MGET", bigList), errCmdTooMany},
			"[][]byte too many":    {Cmd("MGET", make([][]byte, 64)), errCmdTooMany},
			"[]bool too many":      {Cmd("MGET", make([]bool, 64)), errCmdTooMany},
			"[]int too many":       {Cmd("MGET", make([]int, 64)), errCmdTooMany},
			"[]any too many":       {Cmd("MGET", bigVals), errCmdTooMany},
			"scalars too many":     {Cmd("MGET", okList, "extra"), errCmdTooMany},
		} {
			if err := newTestConn("+OK\r\n", 0).Exec(ctx, tc.cmd); err != tc.want {
				t.Errorf("%s: got %v, want %v", name, err, tc.want)
			}
		}

		// Non-Command APIs refuse >maxCmdLen before dialing, borrowing, or checking closed state.
		var closedCli *Client
		var closedConn *Conn
		var closedSub *Subscription
		bigScript := NewScript(bigStr)
		for name, err := range map[string]error{
			"Open password":     func() error { _, e := Open("localhost:6379", WithPassword(bigStr)); return e }(),
			"Dial username":     func() error { _, e := Dial(ctx, "localhost:6379", WithUsername(bigStr)); return e }(),
			"OpenURL password":  func() error { _, e := OpenURL("redis://:" + bigStr + "@localhost:6379"); return e }(),
			"Client.LoadScript": closedCli.LoadScript(ctx, bigScript),
			"Conn.LoadScript":   closedConn.LoadScript(ctx, bigScript),
			"Client.Watch":      closedCli.Watch(ctx, []string{bigStr}, func(*Conn) error { return nil }),
			"Conn.Watch":        closedConn.Watch(ctx, []string{bigStr}, func(*Conn) error { return nil }),
			"Client.Subscribe":  func() error { _, e := closedCli.Subscribe(ctx, bigStr); return e }(),
			"Client.PSubscribe": func() error { _, e := closedCli.PSubscribe(ctx, bigStr); return e }(),
			"Sub.Subscribe":     closedSub.Subscribe(ctx, bigStr),
			"Client.ScanKeys":   firstErr(closedCli.ScanKeys(ctx, WithMatch(bigStr))),
			"Conn.ScanKeys":     firstErr(closedConn.ScanKeys(ctx, WithType(bigStr))),
			"Client.SScan key":  firstErr(closedCli.SScan(ctx, bigStr)),
			"Conn.SScan key":    firstErr(closedConn.SScan(ctx, bigStr)),
			"Client.HScan key":  firstErr(closedCli.HScan(ctx, bigStr)),
			"Conn.HScan key":    firstErr(closedConn.HScan(ctx, bigStr)),
			"Client.ZScan key":  firstErr(closedCli.ZScan(ctx, bigStr)),
			"Conn.ZScan key":    firstErr(closedConn.ZScan(ctx, bigStr)),
		} {
			if err != errBulkTooLarge {
				t.Errorf("%s: got %v, want %v", name, err, errBulkTooLarge)
			}
		}
		if err := closedCli.Watch(ctx, bigList, func(*Conn) error { return nil }); err != errCmdTooMany {
			t.Errorf("Client.Watch too many keys: %v", err)
		}
		if _, err := closedCli.Subscribe(ctx, bigList...); err != errCmdTooMany {
			t.Errorf("Client.Subscribe too many channels: %v", err)
		}
	}()
}

// bigArgDAG returns a tiny []any DAG (~64KB RAM, depth 4) that expands to
// 512M elements (maxLen), exercising real count saturation without 512MB RAM.
func bigArgDAG() []any {
	leaf := make([]bool, 1<<16)
	rep := func(v any, n int) []any {
		s := make([]any, n)
		for i := range s {
			s[i] = v
		}
		return s
	}
	return rep(rep(rep(leaf, 16), 16), 32)
}

func TestSendAndStreamLargeCommands(t *testing.T) {
	ctx := context.Background()

	sink := new(bytes.Buffer)
	c, _ := NewConn(&scriptedConn{data: []byte("+OK\r\n")}, WithWriteBuffer(256), WithReadTimeout(0), WithWriteTimeout(0))
	c.bw.Reset(sink)
	val := strings.Repeat("v", 1<<20)
	if sendRaw(c, "SET", "k", val) != nil || c.flushOut() != nil || sink.String() != tcmd(tstr("SET"), tstr("k"), tstr(val)) || c.cmd != nil {
		t.Fatalf("1MB send failed or kept c.cmd=%d", cap(c.cmd))
	}
	sink.Reset()
	if sendRaw(c, "SET", "k", strings.Repeat("v", 300)) != nil || c.flushOut() != nil || cap(c.cmd) == 0 || cap(c.cmd) > maxCmdBuf {
		t.Fatalf("small scratch c.cmd=%d", cap(c.cmd))
	}

	for _, n := range []int{0, 1, 9, 10, 99, 100, 999, 1000, 9999, 10000, 100000} {
		encoded := appendBulkString(nil, strings.Repeat("a", n))
		if got := bulkSize(n); got < len(encoded) || (n < 10000 && got > len(encoded)+3) {
			t.Fatalf("n=%d: bulkSize=%d actual=%d", n, got, len(encoded))
		}
	}

	assertStream := func(cmd string, args []any, bufSizes ...int) {
		t.Helper()
		n, size, err := argsInfo(args)
		mustNoErr(t, err)
		want := appendCommand(nil, cmd, n, args)
		if len(want) > cmdSize(cmd, size) {
			t.Fatalf("len %d > cmdSize %d", len(want), cmdSize(cmd, size))
		}
		for _, bs := range bufSizes {
			var out bytes.Buffer
			bw := bufio.NewWriterSize(&out, bs)
			if err := writeCommand(bw, cmd, n, args); err != nil || bw.Flush() != nil || !bytes.Equal(out.Bytes(), want) {
				t.Fatalf("%s buf=%d mismatch (%dB vs %dB)", cmd, bs, out.Len(), len(want))
			}
		}
	}
	for _, tc := range []struct {
		cmd  string
		args []any
	}{
		{"CMD", []any{"", "abc", []byte("def"), []byte(nil), true, false,
			int8(-8), int16(-16), int32(-32), int64(math.MinInt64), math.MaxInt,
			uint8(8), uint16(16), uint32(32), uint64(math.MaxUint64), uint(math.MaxUint),
			float32(0.1), -math.MaxFloat64, math.SmallestNonzeroFloat64}},
		{"CMD", []any{
			[]string{"s1", "", "s2"}, [][]byte{[]byte("b1"), nil, []byte("b2")}, []bool{true, false},
			[]int{-1, 0, 1}, []int32{-3, 3}, []int64{math.MinInt64, math.MaxInt64},
			[]uint32{0, 7}, []uint64{0, math.MaxUint64},
			[]float32{0.5, -0.5, 1 << 27}, []float64{1.5, -2.5, 1 << 60, math.Nextafter(1e21, 0)},
			[]any{"nested", []any{int32(7), []string{"deep"}}},
		}},
		{"HSET", []any{"k", []any{
			"f3", int8(-1), "f4", int16(-2), "f5", int32(-3), "f6", int64(-4),
			"f7", uint(5), "f8", uint8(6), "f9", uint16(7), "f10", uint32(8), "f11", uint64(9),
			"f12", float32(1.5), "f13", float64(2.5), "f14", []byte("bytes"), "f15", "str", "f16", true,
		}}},
		{"SET", []any{"k", strings.Repeat("x", maxCmdBuf+1024)}},
	} {
		assertStream(tc.cmd, tc.args, 16, 256, 2048, maxCmdBuf)
	}
	for _, arg := range []any{
		Seconds(-9223372036 * time.Second), Milliseconds(-9223372036854 * time.Millisecond),
		int64(math.MinInt64), uint64(math.MaxUint64), -0.0000012345678901234567, float32(-1.2345678e-05), true,
	} {
		for k := range 80 {
			assertStream("CMD", []any{strings.Repeat("x", maxCmdBuf-80+k), arg, []any{arg}, []any{"k", arg}}, 256)
		}
	}

	big128, val1M := strings.Repeat("b", 128<<10), strings.Repeat("b", 1<<20)
	cBig, _ := NewConn(&FakeConn{reply: []byte("+OK\r\n")}, WithReadTimeout(0), WithWriteTimeout(0))
	ints := make([]int64, 50)
	for i := range ints {
		ints[i] = int64(i + 1000)
	}
	if allocs := testing.AllocsPerRun(50, func() { mustNoErr(t, cBig.Exec(ctx, Cmd("SET", "k", big128))) }); allocs != 0 || cBig.cmd != nil {
		t.Fatalf("128KB SET allocs=%v c.cmd=%d", allocs, cap(cBig.cmd))
	}
	if err := cBig.Exec(ctx, Cmd("SADD", "k", ints)); err != nil || cap(cBig.cmd) != 0 {
		t.Fatalf("50-int SADD: err=%v cap=%d", err, cap(cBig.cmd))
	}
	if allocs := testing.AllocsPerRun(50, func() {
		mustNoErr(t, cBig.Pipeline(ctx, func(pipe Pipeline) error {
			for range 200 {
				pipe.Send(Cmd("SET", "key", "value"))
			}
			return pipe.Skip(200)
		}))
	}); allocs != 0 || cap(cBig.cmd) != 0 {
		t.Fatalf("200-cmd pipe allocs=%v cap=%d", allocs, cap(cBig.cmd))
	}

	wf := &scriptedConn{writeErr: errors.New("write failed")}
	cf, _ := NewConn(wf, WithReadTimeout(0), WithWriteTimeout(0))
	if err := sendRaw(cf, "SET", "k", big128); err == nil || cf.Err() != err || !wf.closed {
		t.Fatalf("streaming fail: err=%v cerr=%v closed=%v", err, cf.Err(), wf.closed)
	}

	ints4000 := make([]int, 4000)
	for i := range ints4000 {
		ints4000[i] = i
	}
	for _, tc := range []struct {
		name      string
		wbuf      int
		preSend   bool
		cmd       string
		args      []any
		maxWrites int
	}{
		{"128KB_default", 2048, false, "SET", []any{"k", big128}, 4},
		{"1MB_default", 2048, false, "SET", []any{"k", val1M}, 18},
		{"1MB_256", 256, false, "SET", []any{"k", val1M}, 18},
		{"128KB_1", 1, false, "SET", []any{"k", big128}, 4},
		{"128KB_128K", 128 << 10, false, "SET", []any{"k", big128}, 2},
		{"4000_ints", 2048, false, "SADD", []any{"s", ints4000}, 2},
		{"128KB_prefix", 2048, true, "SET", []any{"k", big128}, 5},
	} {
		wc := &scriptedConn{data: []byte("+OK\r\n"), loop: true}
		cw, _ := NewConn(wc, WithWriteBuffer(tc.wbuf), WithReadTimeout(0), WithWriteTimeout(0))
		var want bytes.Buffer
		if tc.preSend {
			_ = sendRaw(cw, "PING")
			want.Write(appendCommand(nil, "PING", 0, nil))
		}
		if err := sendRaw(cw, tc.cmd, tc.args...); err != nil || cw.flushOut() != nil {
			t.Fatal(tc.name, err)
		}
		n, _, _ := argsInfo(tc.args)
		want.Write(appendCommand(nil, tc.cmd, n, tc.args))
		if !bytes.Equal(wc.written.Bytes(), want.Bytes()) || cw.cmd != nil || wc.writes > tc.maxWrites {
			t.Fatalf("%s: match=%v c.cmd=%d writes=%d", tc.name, bytes.Equal(wc.written.Bytes(), want.Bytes()), cap(cw.cmd), wc.writes)
		}
	}
}

func TestControlCommandsWireTextAndPoolReuse(t *testing.T) {
	ctx := t.Context()

	// Always-refused commands (not supported + dedicated APIs).
	conn := newTestConn("", 0)
	defer conn.Close()
	for _, cmd := range []Command{
		Cmd("sync"), Cmd("PSYNC", "?", -1), Cmd("REPLCONF", "ACK", 0),
		Cmd("SSUBSCRIBE", "c"), Cmd("SUNSUBSCRIBE", "c"),
		Cmd("MULTI"), Cmd("EXEC"), Cmd("DISCARD"), Cmd("WATCH", "k"), Cmd("UNWATCH"),
		Cmd("SUBSCRIBE", "c"), Cmd("PSUBSCRIBE", "c*"), Cmd("UNSUBSCRIBE", "c"), Cmd("PUNSUBSCRIBE", "c*"),
		Cmd("MONITOR"),
		Cmd("HELLO", 3), Cmd("HELLO", "3"), Cmd("HELLO", []byte("3")), Cmd("HELLO", true),
		Cmd("HELLO", Seconds(3*time.Second)), Cmd("HELLO", []int{3}), Cmd("HELLO", []any{[]byte("1")}),
		Cmd("CLIENT", "REPLY", "OFF"), Cmd("CLIENT", []byte("REPLY"), []byte("SKIP")),
		Cmd("CLIENT", []string{"reply", "off"}), Cmd("CLIENT", []byte("REPLY\x00x"), []byte("SKIP\x00y")),
	} {
		if err := conn.Exec(ctx, cmd); !errors.Is(err, ErrInvalidArgument) || conn.pd != 0 || conn.bw.Buffered() != 0 {
			t.Errorf("%s %v: got %v, want ErrInvalidArgument", cmd.name, cmd.args, err)
		}
	}

	// Non-dirty HELLO / CLIENT / SCRIPT commands succeed on single-command Client calls.
	okWire := &scriptedConn{data: []byte("+OK\r\n"), loop: true}
	okCli := openDialClient(t, func(context.Context) (*Conn, error) { return NewConn(okWire) })
	for _, cmd := range []Command{
		Cmd("HELLO"), Cmd("HELLO", 2), Cmd("HELLO", "2"), Cmd("HELLO", []byte("2")),
		Cmd("CLIENT", "ID"), Cmd("CLIENT", []byte("LIST")), Cmd("CLIENT", "REPLY", "ON"),
		Cmd("SCRIPT", "EXISTS", "deadbeef"), Cmd("SCRIPT", "FLUSH"),
	} {
		if err := okCli.Exec(ctx, cmd); err != nil {
			t.Errorf("%s %v on Client: %v", cmd.name, cmd.args, err)
		}
	}

	// WAIT / WAITAOF refused on single-command Client calls, allowed in WithConn / Pipeline while keeping Conn reusable.
	var waitDials atomic.Int32
	waitCli := openDialClient(t, func(context.Context) (*Conn, error) {
		waitDials.Add(1)
		return NewConn(&scriptedConn{data: []byte(":1\r\n"), loop: true})
	})
	for _, cmd := range []Command{Cmd("wait", 1, 100), Cmd("WAITAOF", 1, 0, Milliseconds(time.Second))} {
		if err := waitCli.Exec(ctx, cmd); !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "WithConn") {
			t.Errorf("%s on Client: %v", cmd.name, err)
		}
	}
	if waitDials.Load() != 0 {
		t.Fatalf("WAIT refusal dialed %d times", waitDials.Load())
	}
	mustNoErr(t, waitCli.WithConn(ctx, func(c *Conn) error {
		mustNoErr(t, c.Exec(ctx, Cmd("SET", "k", "v")))
		mustNoErr(t, c.Exec(ctx, Cmd("WAIT", 1, 100)))
		return c.Exec(ctx, Cmd("WAITAOF", 1, 0, Milliseconds(time.Second)))
	}))
	mustNoErr(t, waitCli.Pipeline(ctx, func(p Pipeline) error {
		p.Send(Cmd("SET", "k", "v"))
		p.Send(Cmd("WAIT", 1, 100))
		return p.Skip(2)
	}))
	mustNoErr(t, waitCli.Exec(ctx, Cmd("PING")))
	if waitDials.Load() != 1 {
		t.Fatalf("WAIT closed pooled conn: dials=%d, want 1", waitDials.Load())
	}

	// State-mutating / self-closing commands (matched across Go argument types) are refused on single-cmd Client
	// and close the pooled Conn on release when run in WithConn.
	dirtyCmds := []Command{
		Cmd("SELECT", 1),
		Cmd("AUTH", "pass"),
		Cmd("HELLO", 2, "AUTH", "default", "pass"),
		Cmd("HELLO", []byte("2"), []byte("SETNAME"), "app"),
		Cmd("RESET"),
		Cmd("QUIT"),
		Cmd("ASKING"),
		Cmd("READONLY"),
		Cmd("READWRITE"),
		Cmd("CLIENT", "SETNAME", "app"),
		Cmd("CLIENT", []byte("SETNAME"), "app"),
		Cmd("CLIENT", []string{"SETINFO", "LIB-NAME", "x"}),
		Cmd("CLIENT", []byte("CACHING"), "YES"),
		Cmd("CLIENT", "NO-EVICT", "ON"),
		Cmd("CLIENT", "NO-TOUCH", "ON"),
		Cmd("CLIENT", "TRACKING", "ON"),
		Cmd("CLIENT", "KILL", "ID", 1),
		Cmd("CLIENT", []byte("KILL\x00x"), "ID", 1),
		Cmd("SCRIPT", "DEBUG", "YES"),
		Cmd("SCRIPT", []byte("DEBUG"), "NO"),
	}
	for _, cmd := range dirtyCmds {
		var dials atomic.Int32
		cli := openDialClient(t, func(context.Context) (*Conn, error) {
			dials.Add(1)
			return NewConn(&scriptedConn{data: []byte("+OK\r\n"), loop: true})
		})
		if err := cli.Exec(ctx, cmd); !errors.Is(err, ErrInvalidArgument) || dials.Load() != 0 {
			t.Errorf("Client %s %v: err=%v dials=%d", cmd.name, cmd.args, err, dials.Load())
		}
		mustNoErr(t, cli.WithConn(ctx, func(c *Conn) error { return c.Exec(ctx, cmd) }))
		mustNoErr(t, cli.Exec(ctx, Cmd("PING")))
		if dials.Load() != 2 {
			t.Errorf("WithConn %s %v did not close pooled conn: dials=%d", cmd.name, cmd.args, dials.Load())
		}
		cli.Close()
	}
}

func TestBlockingCommandAndReadTimeoutHint(t *testing.T) {
	// Unbounded contexts are refused before borrowing (even on full pool or closed Client) and on Conn.
	var closedCli *Client
	for _, ctx := range []context.Context{context.Background(), context.TODO()} {
		if err := closedCli.Exec(ctx, Cmd("BLPOP", "q", 0).Blocking()); err != errBlockingCtx {
			t.Errorf("closed Client unbounded blocking: got %v, want %v", err, errBlockingCtx)
		}
		conn := newTestConn("+OK\r\n", 0)
		if err := conn.Exec(ctx, Cmd("BLPOP", "q", 0).Blocking()); err != errBlockingCtx || conn.pd != 0 {
			t.Errorf("Conn unbounded blocking: got %v, want %v", err, errBlockingCtx)
		}
		conn.Close()
	}

	// Full pool (WithMaxActive(1)): unbounded Blocking() refuses immediately without waiting on pool.
	entered := make(chan struct{})
	release := make(chan struct{})
	poolCli := openDialClient(t, func(context.Context) (*Conn, error) {
		return NewConn(&scriptedConn{data: []byte("+OK\r\n"), loop: true})
	}, WithMaxActive(1))
	go func() {
		_ = poolCli.WithConn(context.Background(), func(*Conn) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	if err := poolCli.Exec(context.Background(), Cmd("BLPOP", "q", 0).Blocking()); err != errBlockingCtx {
		t.Fatalf("full pool unbounded blocking: got %v, want %v", err, errBlockingCtx)
	}
	close(release)
	poolCli.Close()

	// Command.Blocking is refused in Pipeline.Send and Tx.Send, even when ctx is canceled mid-callback.
	for _, cancelBeforeSend := range []bool{false, true} {
		c := newTestConn("+OK\r\n", 0)
		bctx, bcancel := context.WithCancel(context.Background())
		if err := c.Pipeline(bctx, func(p Pipeline) error {
			if cancelBeforeSend {
				bcancel()
			}
			p.Send(Cmd("BLPOP", "q", 0).Blocking())
			return p.Err()
		}); err != errBlockingInPipe || c.pd != 0 {
			t.Errorf("Pipeline cancel=%v: got %v, want %v", cancelBeforeSend, err, errBlockingInPipe)
		}
		bcancel()
		bctx2, bcancel2 := context.WithCancel(context.Background())
		if err := c.Tx(bctx2, func(tx Tx) error {
			if cancelBeforeSend {
				bcancel2()
			}
			tx.Send(Cmd("BLPOP", "q", 0).Blocking())
			return tx.Err()
		}); err != errBlockingInTx || c.pd != 0 {
			t.Errorf("Tx cancel=%v: got %v, want %v", cancelBeforeSend, err, errBlockingInTx)
		}
		bcancel2()
		c.Close()
	}

	// Non-blocking WithReadTimeout wraps os.ErrDeadlineExceeded with conditional Command.Blocking hint
	// and does NOT match ErrInvalidArgument.
	clientSide, serverSide := net.Pipe()
	defer serverSide.Close()
	go func() {
		buf := make([]byte, 256)
		_, _ = serverSide.Read(buf)
	}()
	c, err := NewConn(clientSide, WithReadTimeout(20*time.Millisecond), WithWriteTimeout(time.Second))
	mustNoErr(t, err)
	defer c.Close()
	err = c.Exec(t.Context(), Cmd("BLPOP", "q", 0))
	ne, isNetErr := err.(net.Error)
	if !errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, ErrInvalidArgument) || !isNetErr || !ne.Timeout() || !strings.Contains(err.Error(), "Command.Blocking") {
		t.Fatalf("non-blocking ReadTimeout: got %v (net.Error=%v)", err, isNetErr)
	}

	// ctx deadline timeout does NOT add the ReadTimeout hint.
	clientSide2, serverSide2 := net.Pipe()
	defer serverSide2.Close()
	go func() {
		buf := make([]byte, 256)
		_, _ = serverSide2.Read(buf)
	}()
	c2, err := NewConn(clientSide2, WithReadTimeout(time.Second), WithWriteTimeout(time.Second))
	mustNoErr(t, err)
	defer c2.Close()
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer shortCancel()
	err = c2.Exec(shortCtx, Cmd("GET", "k"))
	if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "Command.Blocking") {
		t.Fatalf("ctx deadline: got %v", err)
	}

	// Blocking() skips ReadTimeout until the first reply byte, then re-arms ReadTimeout for the rest of the frame.
	clientSide3, serverSide3 := net.Pipe()
	defer serverSide3.Close()
	go func() {
		buf := make([]byte, 256)
		_, _ = serverSide3.Read(buf)
		time.Sleep(60 * time.Millisecond)             // longer than ReadTimeout (25ms)
		_, _ = serverSide3.Write([]byte("$10\r\nhi")) // partial frame; stalls rest
	}()
	c3, err := NewConn(clientSide3, WithReadTimeout(25*time.Millisecond), WithWriteTimeout(time.Second))
	mustNoErr(t, err)
	defer c3.Close()
	bctx, bcancel := context.WithTimeout(context.Background(), time.Second)
	defer bcancel()
	start := time.Now()
	_, err = c3.String(bctx, Cmd("BLPOP", "q", 0).Blocking())
	if elapsed := time.Since(start); elapsed < 60*time.Millisecond || !errors.Is(err, os.ErrDeadlineExceeded) || strings.Contains(err.Error(), "Command.Blocking") {
		t.Fatalf("blocking mid-frame timeout: elapsed=%v err=%v", elapsed, err)
	}

	// Client.Close interrupts Blocking() inside WithConn, but NOT a standalone Conn from Client.Dial.
	waitCli := openDialClient(t, func(context.Context) (*Conn, error) {
		cl, sv := net.Pipe()
		go func() {
			defer sv.Close()
			buf := make([]byte, 256)
			_, _ = sv.Read(buf)
			<-time.After(2 * time.Second)
		}()
		return NewConn(cl, WithReadTimeout(20*time.Millisecond), WithWriteTimeout(time.Second))
	})
	standalone, err := waitCli.Dial(t.Context())
	mustNoErr(t, err)
	defer standalone.Close()

	withConnDone := make(chan error, 1)
	go func() {
		withConnDone <- waitCli.WithConn(t.Context(), func(conn *Conn) error {
			return conn.Exec(t.Context(), Cmd("BLPOP", "q", 0).Blocking())
		})
	}()
	standaloneCtx, standaloneCancel := context.WithCancel(context.Background())
	standaloneDone := make(chan error, 1)
	go func() {
		standaloneDone <- standalone.Exec(standaloneCtx, Cmd("BLPOP", "q", 0).Blocking())
	}()
	time.Sleep(30 * time.Millisecond)
	mustNoErr(t, waitCli.Close())

	select {
	case err := <-withConnDone:
		mustErrIs(t, err, ErrClosed)
	case <-time.After(time.Second):
		t.Fatal("Client.Close did not interrupt WithConn blocking command")
	}
	select {
	case err := <-standaloneDone:
		t.Fatalf("Client.Close interrupted standalone Client.Dial conn: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	standaloneCancel()
	select {
	case err := <-standaloneDone:
		mustErrIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("canceling ctx did not interrupt standalone blocking command")
	}
}

func TestFloatArgBound(t *testing.T) {
	check := func(f float64, bits int) {
		t.Helper()
		var tmp [maxNumLen]byte
		b := appendFloat(tmp[:0], f, bits)
		if len(b) > maxNumLen {
			t.Fatalf("%v: %q > maxNumLen", f, b)
		}
		got, err := strconv.ParseFloat(string(b), bits)
		if err != nil || got != f && !(math.IsNaN(got) && math.IsNaN(f)) {
			t.Fatalf("%v: %q -> %v (%v)", f, b, got, err)
		}
		if f != 0 && f == math.Trunc(f) && f >= -0x1p63 && f < 0x1p63 {
			if want := strconv.FormatInt(int64(f), 10); string(b) != want {
				t.Fatalf("%v: %q, want %s", f, b, want)
			}
		}
		if f != 0 && !math.IsInf(f, 0) && !math.IsNaN(f) {
			lower, upper := 1e-6, 1e21
			if bits == 32 {
				lower, upper = float64(float32(lower)), float64(float32(upper))
			}
			abs := math.Abs(f)
			if bytes.ContainsAny(b, "eE") != (abs < lower || abs >= upper) {
				t.Fatalf("float%d(%v): %q", bits, f, b)
			}
			if abs >= 0x1p63 && abs < upper {
				if want := strconv.FormatFloat(f, 'f', 0, bits); string(b) != want {
					t.Fatalf("float%d(%v): %q, want %s", bits, f, b, want)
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
	for range 2000 {
		check(math.Float64frombits(rnd.Uint64()), 64)
		check(float64(math.Float32frombits(rnd.Uint32())), 32)
		check(-math.Float64frombits(rnd.Uint64()>>12|0x3ea<<52), 64)
		check(-math.Float64frombits(rnd.Uint64()>>12|0x444<<52), 64)
	}
}

func TestCommandDurations(t *testing.T) {
	for _, tc := range []struct {
		arg  any
		want string
	}{
		{Seconds(90 * time.Second), "90"},
		{Seconds(time.Hour), "3600"},
		{Seconds(0), "0"},
		{Seconds(-time.Second), "-1"},
		{Seconds(math.MaxInt64 / time.Second * time.Second), "9223372036"},
		{Seconds(math.MinInt64 / time.Second * time.Second), "-9223372036"},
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
		if got, want := encode(t, "CMD", tc.arg, []any{[]any{tc.arg}}), tcmd(tstr("CMD"), tstr(tc.want), tstr(tc.want)); got != want {
			t.Errorf("%T(%v): got %q, want %q", tc.arg, tc.arg, got, want)
		}
		args := []any{strings.Repeat("x", maxCmdBuf+1), tc.arg, []any{tc.arg}}
		n, _, _ := argsInfo(args)
		for _, size := range []int{256, maxCmdBuf} {
			var streamed bytes.Buffer
			bw := bufio.NewWriterSize(&streamed, size)
			if writeCommand(bw, "CMD", n, args) != nil || bw.Flush() != nil || streamed.String() != string(appendCommand(nil, "CMD", n, args)) {
				t.Errorf("%T(%v) buf=%d: streamed differs", tc.arg, tc.arg, size)
			}
		}
	}

	// Non-whole Seconds / Milliseconds format as time.Duration in String() and are refused at argsInfo.
	for _, tc := range []struct {
		arg     any
		wantStr string
		wantSub string
	}{
		{Seconds(60), "60ns", "give a whole-second time.Duration"},
		{Seconds(1500 * time.Millisecond), "1.5s", "Truncate(time.Second)"},
		{Seconds(4999871042), "4.999871042s", "Truncate(time.Second)"},
		{Seconds(-500 * time.Millisecond), "-500ms", "Truncate(time.Second)"},
		{Milliseconds(60), "60ns", "give a whole-millisecond time.Duration"},
		{Milliseconds(1500 * time.Microsecond), "1.5ms", "Truncate(time.Millisecond)"},
		{Milliseconds(4999871042), "4.999871042s", "Truncate(time.Millisecond)"},
		{Milliseconds(-time.Microsecond), "-1µs", "give a whole-millisecond time.Duration"},
	} {
		if got := fmt.Sprint(tc.arg); got != tc.wantStr {
			t.Errorf("%T String: got %q, want %q", tc.arg, got, tc.wantStr)
		}
		if _, _, err := argsInfo([]any{"k", tc.arg}); !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), tc.wantSub) {
			t.Errorf("%T(%v): got %v, want %q", tc.arg, tc.arg, err, tc.wantSub)
		}
	}

	c := newTestConn(strings.Repeat("+OK\r\n", 102), 0)
	defer c.Close()
	ctx, ttl := context.Background(), time.Duration(time.Now().Unix())*time.Second
	if allocs := testing.AllocsPerRun(100, func() {
		mustNoErr(t, c.Exec(ctx, Cmd("SET", "k", "v", "EX", Seconds(ttl), []any{"PX", Milliseconds(ttl)})))
	}); allocs != 0 {
		t.Fatalf("allocs=%v", allocs)
	}
	for _, cmd := range []Command{Cmd("EXPIRE", "k", time.Minute), Cmd("CLIENT", testStatus("REPLY"), "OFF")} {
		if err := c.Exec(ctx, cmd); !errors.Is(err, ErrInvalidArgument) || c.Err() != nil || c.pd != 0 {
			t.Fatalf("%s: %v", cmd.name, err)
		}
	}
}

func BenchmarkCommand(b *testing.B) {
	b.ReportAllocs()
	buf := make([]byte, 0, 1024)
	for b.Loop() {
		args := []any{"key", 1}
		n, _, _ := argsInfo(args)
		buf = appendCommand(buf[:0], "GET", n, args)
	}
}

func BenchmarkAppendBulkFloat(b *testing.B) {
	for _, tc := range []struct {
		name  string
		value float64
		bits  int
	}{
		{"Float32Integer", 1 << 27, 32}, {"Float32Fraction", float64(float32(0.1)), 32},
		{"Float64Integer", 1 << 60, 64}, {"Float64Fraction", 0.1, 64},
		{"Float64OutsideInt64", math.Nextafter(1e21, 0), 64}, {"Float64Exponent", 1e-7, 64},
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

func BenchmarkXClaimEncode(b *testing.B) {
	for _, count := range []int{1, 16, 256, 1024, 4096} {
		ids := make([]any, count)
		for i := range ids {
			ids[i] = strconv.Itoa(i+1) + "-0"
		}
		for _, flat := range []bool{true, false} {
			name := "nested"
			args := []any{"s", "g", "c", Milliseconds(time.Minute), ids}
			if flat {
				name = "flat"
				args = append([]any{"s", "g", "c", Milliseconds(time.Minute)}, ids...)
			}
			args = append(args, "IDLE", Milliseconds(time.Second), "JUSTID")
			b.Run(name+"/"+strconv.Itoa(count), func(b *testing.B) {
				b.ReportAllocs()
				_, size, _ := argsInfo(args)
				wire := make([]byte, 0, cmdSize("XCLAIM", size))
				for b.Loop() {
					total, _, _ := argsInfo(args)
					wire = appendCommand(wire[:0], "XCLAIM", total, args)
				}
			})
		}
	}
}

func bulks(t *testing.T, b []byte) (out []string) {
	t.Helper()
	for len(b) > 0 {
		if b[0] != '$' {
			t.Fatalf("no bulk string at %q", b)
		}
		i := slices.Index(b, '\r')
		n, err := strconv.Atoi(string(b[1:i]))
		mustNoErr(t, err)
		out = append(out, string(b[i+2:i+2+n]))
		b = b[i+2+n+2:]
	}
	return out
}
