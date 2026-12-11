package redisgo

import (
	"bufio"
	"math"
	"strconv"
	"sync"
	"time"
)

const (
	// maxNumLen is the longest text produced for a numeric arg, which is
	// that of a float, see appendFloat: "-0.0000012345678901234567" is 25
	// bytes, int64 and uint64 need at most 20.
	maxNumLen = 25
	// argOverhead is the RESP framing of one bulk string whose length has at
	// most 20 digits: '$' + len + CRLF + CRLF. The '*' header of a command
	// fits in it as well.
	argOverhead = 1 + 20 + 2 + 2
	// Tight upper bounds for encoded scalar bulk strings: "$<len>\r\n<payload>\r\n".
	maxBoolBulk  = 1 + 1 + 2 + 1 + 2         // "$1\r\n1\r\n"
	maxInt32Bulk = 1 + 2 + 2 + 11 + 2        // "-2147483648"
	maxIntBulk   = 1 + 2 + 2 + 20 + 2        // "-9223372036854775808" / max uint64
	maxFloatBulk = 1 + 2 + 2 + maxNumLen + 2 // see maxNumLen; a Duration needs less
	// maxCmdBuf bounds the scratch buffer a Conn keeps for commands that do
	// not fit into its bufio.Writer.
	maxCmdBuf = 64 << 10
	// maxArgDepth bounds nested []any flattening so cyclic slices do not
	// overflow the stack.
	maxArgDepth = 8
)

// bulkSize returns a tight upper bound of the RESP bulk string byte length
// for a payload of n bytes.
func bulkSize(n int) int {
	if n < 10000 {
		return n + 9
	}
	return n + argOverhead
}

// argsInfo validates args and returns the number of bulk strings they
// expand to, an upper bound of their encoded size, and the duration and
// map-position flags that checkArgs holds against the command.
//
// Supported types (all strictly concrete and non-escaping so args never escape to heap):
//   - string, []byte, bool ("1"/"0")
//   - int, int8, int16, int32, int64
//   - uint, uint8, uint16, uint32, uint64
//   - float32, float64, see appendFloat
//   - []string, [][]byte, []bool, []int, []int32, []int64, []uint32, []uint64, []float32, []float64, []any
//   - map[string]string, map[string][]byte, map[string]int, map[string]int64, map[string]float64, map[string]any (scalar values)
//   - Duration, of a whole number of milliseconds, by itself or in a []any
func argsInfo(args []any) (n, size int, flags uint8, err error) {
	for i, a := range args {
		switch v := a.(type) {
		case string:
			n++
			size += bulkSize(len(v))
		case []byte:
			n++
			size += bulkSize(len(v))
		case []string:
			n += len(v)
			for _, s := range v {
				size += bulkSize(len(s))
			}
		case int, int64, uint, uint64:
			n++
			size += maxIntBulk
		case int8, int16, int32, uint8, uint16, uint32:
			n++
			size += maxInt32Bulk
		case float32, float64:
			n++
			size += maxFloatBulk
		case bool:
			n++
			size += maxBoolBulk
		default:
			var cn, cs int
			var f uint8
			var err error
			if v, ok := a.(flatArgs); ok {
				cn, cs, f, err = argsInfo(v)
			} else {
				cn, cs, f, err = argInfoExtra(a, 0)
			}
			if err != nil {
				if err == ErrInvalidArgType {
					err = argError(i, a)
				}
				return 0, 0, 0, err
			}
			flags |= flagsAt(f, n)
			n += cn
			size += cs
		}
	}
	return n, size, flags, nil
}

// Duration is a time.Duration as a command argument, in the unit that
// Seconds or Milliseconds gave it. Its zero value has none and is no argument.
//
// A time.Duration is no argument by itself, for only the caller knows which
// unit the command takes.
type Duration struct {
	d    time.Duration
	unit uint8 // unitSeconds or unitMillis
}

const (
	unitSeconds uint8 = iota + 1
	unitMillis
)

// Seconds returns d as an argument in seconds, the unit of EXPIRE, of the EX
// option of SET, and of the timeout of BLPOP: Seconds(90*time.Second) is sent
// as 90, and Seconds(1500*time.Millisecond) as 1.5.
//
// What Redis would take for another time fails with ErrInvalidArgType
// instead of being sent:
//   - a d that is not a whole number of milliseconds, the shortest time
//     Redis takes, such as Seconds(90), which is 90 nanoseconds;
//   - where this package knows how the command reads it, which is in the
//     commands that set an expiry (SET, GETEX, MSETEX, INCREX, EXPIRE, RESTORE, and
//     those of hash fields and set members), that block (BLPOP, XREAD, WAIT, and the like),
//     and that take the idle time of a stream entry: the other unit, a
//     fraction of a second where EXPIRE and EX take whole seconds, a Unix
//     time, as of EXPIREAT, and a zero that means forever (a blocking
//     timeout or the TTL of RESTORE and RESTORE-ASKING): pass the number 0
//     to say so;
//   - any d in a map, which has no order, while its place among the
//     arguments tells how it is read.
func Seconds(d time.Duration) Duration { return Duration{d, unitSeconds} }

// Milliseconds returns d as an argument in milliseconds, the unit of PEXPIRE,
// of the PX option of SET, and of the BLOCK option of XREAD:
// Milliseconds(90*time.Second) is sent as 90000. See Seconds.
func Milliseconds(d time.Duration) Duration { return Duration{d, unitMillis} }

// String returns d as it is sent, or as a time.Duration if it cannot be.
func (d Duration) String() string {
	if !d.ok() {
		return d.d.String()
	}
	var tmp [maxNumLen]byte
	return string(appendMillis(tmp[:0], d.d.Milliseconds(), d.unit == unitSeconds))
}

// ok reports whether d can be sent: it has a unit, and Redis can keep it,
// which it does to the millisecond.
func (d Duration) ok() bool { return d.unit != 0 && d.d%time.Millisecond == 0 }

func appendBulkDuration(b []byte, d Duration) []byte {
	var tmp [maxNumLen]byte
	return appendBulkString(b, ss(appendMillis(tmp[:0], d.d.Milliseconds(), d.unit == unitSeconds)))
}

// appendMillis appends ms milliseconds, as that number or in seconds: 1500
// as 1.5. It needs no more than maxNumLen bytes.
func appendMillis(b []byte, ms int64, seconds bool) []byte {
	if !seconds {
		return strconv.AppendInt(b, ms, 10)
	}
	if ms < 0 && ms > -1000 {
		b = append(b, '-') // which the 0 before the point does not print
	}
	b = strconv.AppendInt(b, ms/1000, 10)
	frac := ms % 1000
	if frac == 0 {
		return b
	}
	if frac < 0 {
		frac = -frac
	}
	b = append(b, '.', byte('0'+frac/100), byte('0'+frac/10%10), byte('0'+frac%10))
	for b[len(b)-1] == '0' {
		b = b[:len(b)-1]
	}
	return b
}

// flatArgs wraps a caller's []any slice so internal wrappers (such as
// Script) can prepend fixed arguments in a stack-allocated []any without
// adding an extra []any nesting level or escaping the slice.
type flatArgs []any

func argInfoExtra(a any, depth int) (n, size int, flags uint8, err error) {
	switch v := a.(type) {
	case flatArgs:
		return argsInfo(v)
	case Duration:
		if !v.ok() {
			return 0, 0, 0, ErrInvalidArgType
		}
		return 1, maxFloatBulk, hasDuration, nil
	case [][]byte:
		n = len(v)
		for _, x := range v {
			size += bulkSize(len(x))
		}
	case []bool:
		n = len(v)
		size = maxBoolBulk * len(v)
	case []int:
		n = len(v)
		size = maxIntBulk * len(v)
	case []int32:
		n = len(v)
		size = maxInt32Bulk * len(v)
	case []int64:
		n = len(v)
		size = maxIntBulk * len(v)
	case []uint32:
		n = len(v)
		size = maxInt32Bulk * len(v)
	case []uint64:
		n = len(v)
		size = maxIntBulk * len(v)
	case []float32:
		n = len(v)
		size = maxFloatBulk * len(v)
	case []float64:
		n = len(v)
		size = maxFloatBulk * len(v)
	case []any:
		if depth >= maxArgDepth {
			return 0, 0, 0, ErrInvalidArgType
		}
		for _, elem := range v {
			cn, cs, f, err := argInfoElem(elem, depth+1)
			if err != nil {
				return 0, 0, 0, err
			}
			flags |= flagsAt(f, n)
			n += cn
			size += cs
		}
	case map[string]string:
		n, flags = 2*len(v), mapFlags(len(v))
		for k, val := range v {
			size += bulkSize(len(k)) + bulkSize(len(val))
		}
	case map[string][]byte:
		n, flags = 2*len(v), mapFlags(len(v))
		for k, val := range v {
			size += bulkSize(len(k)) + bulkSize(len(val))
		}
	case map[string]int:
		n, flags = 2*len(v), mapFlags(len(v))
		for k := range v {
			size += bulkSize(len(k)) + maxIntBulk
		}
	case map[string]int64:
		n, flags = 2*len(v), mapFlags(len(v))
		for k := range v {
			size += bulkSize(len(k)) + maxIntBulk
		}
	case map[string]float64:
		n, flags = 2*len(v), mapFlags(len(v))
		for k := range v {
			size += bulkSize(len(k)) + maxFloatBulk
		}
	case map[string]any:
		n, flags = 2*len(v), mapFlags(len(v))
		for k, val := range v {
			vsz, err := scalarArgSize(val)
			if err != nil {
				return 0, 0, 0, err
			}
			size += bulkSize(len(k)) + vsz
		}
	default:
		return 0, 0, 0, ErrInvalidArgType
	}
	return n, size, flags, nil
}

func argInfoElem(a any, depth int) (n, size int, flags uint8, err error) {
	if sz, ok := plainArgSize(a); ok {
		return 1, sz, 0, nil
	}
	if s, ok := a.([]string); ok {
		size := 0
		for _, x := range s {
			size += bulkSize(len(x))
		}
		return len(s), size, 0, nil
	}
	return argInfoExtra(a, depth)
}

// scalarArgSize is plainArgSize for the value of a map, which is where a
// Duration cannot be: a map has no order, and its place tells how the
// command reads it.
func scalarArgSize(a any) (int, error) {
	if sz, ok := plainArgSize(a); ok {
		return sz, nil
	}
	return 0, ErrInvalidArgType
}

// plainArgSize returns the size bound of a, if it is an argument that is one
// bulk string and that a map can hold.
func plainArgSize(a any) (int, bool) {
	switch v := a.(type) {
	case string:
		return bulkSize(len(v)), true
	case []byte:
		return bulkSize(len(v)), true
	case bool:
		return maxBoolBulk, true
	case int, int64, uint, uint64:
		return maxIntBulk, true
	case int8, int16, int32, uint8, uint16, uint32:
		return maxInt32Bulk, true
	case float32, float64:
		return maxFloatBulk, true
	}
	return 0, false
}

// cmdSize returns an upper bound of the encoded size of a command,
// given the size bound of its args from argsInfo.
func cmdSize(cmd string, argsize int) int {
	return argOverhead + bulkSize(len(cmd)) + argsize
}

// appendCommand appends the RESP encoding of cmd and args to b.
// n is the number of bulk strings args expand to, as returned by argsInfo,
// which must have validated args already.
func appendCommand(b []byte, cmd string, n int, args []any) []byte {
	b = append(b, '*')
	b = strconv.AppendInt(b, int64(n+1), 10)
	b = append(b, cr, lf)
	b = appendBulkString(b, cmd)
	return appendArgs(b, args)
}

func appendArgs(b []byte, args []any) []byte {
	for _, a := range args {
		switch v := a.(type) {
		case string:
			b = appendBulkString(b, v)
		case []byte:
			b = appendBulkString(b, ss(v))
		case []string:
			for _, s := range v {
				b = appendBulkString(b, s)
			}
		case int:
			b = appendBulkInt(b, int64(v))
		case int8:
			b = appendBulkInt(b, int64(v))
		case int16:
			b = appendBulkInt(b, int64(v))
		case int32:
			b = appendBulkInt(b, int64(v))
		case int64:
			b = appendBulkInt(b, v)
		case uint:
			b = appendBulkUint(b, uint64(v))
		case uint8:
			b = appendBulkUint(b, uint64(v))
		case uint16:
			b = appendBulkUint(b, uint64(v))
		case uint32:
			b = appendBulkUint(b, uint64(v))
		case uint64:
			b = appendBulkUint(b, v)
		case float32:
			b = appendBulkFloat(b, float64(v), 32)
		case float64:
			b = appendBulkFloat(b, v, 64)
		case bool:
			b = appendBulkBool(b, v)
		default:
			b = appendArgExtra(b, a)
		}
	}
	return b
}

func appendArgExtra(b []byte, a any) []byte {
	switch v := a.(type) {
	case flatArgs:
		return appendArgs(b, v)
	case Duration:
		return appendBulkDuration(b, v)
	case [][]byte:
		for _, x := range v {
			b = appendBulkString(b, ss(x))
		}
	case []bool:
		for _, x := range v {
			b = appendBulkBool(b, x)
		}
	case []int:
		for _, x := range v {
			b = appendBulkInt(b, int64(x))
		}
	case []int32:
		for _, x := range v {
			b = appendBulkInt(b, int64(x))
		}
	case []int64:
		for _, x := range v {
			b = appendBulkInt(b, x)
		}
	case []uint32:
		for _, x := range v {
			b = appendBulkUint(b, uint64(x))
		}
	case []uint64:
		for _, x := range v {
			b = appendBulkUint(b, x)
		}
	case []float32:
		for _, x := range v {
			b = appendBulkFloat(b, float64(x), 32)
		}
	case []float64:
		for _, x := range v {
			b = appendBulkFloat(b, x, 64)
		}
	case []any:
		b = appendArgs(b, v)
	case map[string]string:
		for k, val := range v {
			b = appendBulkString(b, k)
			b = appendBulkString(b, val)
		}
	case map[string][]byte:
		for k, val := range v {
			b = appendBulkString(b, k)
			b = appendBulkString(b, ss(val))
		}
	case map[string]int:
		for k, val := range v {
			b = appendBulkString(b, k)
			b = appendBulkInt(b, int64(val))
		}
	case map[string]int64:
		for k, val := range v {
			b = appendBulkString(b, k)
			b = appendBulkInt(b, val)
		}
	case map[string]float64:
		for k, val := range v {
			b = appendBulkString(b, k)
			b = appendBulkFloat(b, val, 64)
		}
	case map[string]any:
		for k, val := range v {
			b = appendBulkString(b, k)
			b = appendScalarArg(b, val)
		}
	}
	return b
}

func appendScalarArg(b []byte, a any) []byte {
	switch v := a.(type) {
	case string:
		return appendBulkString(b, v)
	case []byte:
		return appendBulkString(b, ss(v))
	case bool:
		return appendBulkBool(b, v)
	case int:
		return appendBulkInt(b, int64(v))
	case int8:
		return appendBulkInt(b, int64(v))
	case int16:
		return appendBulkInt(b, int64(v))
	case int32:
		return appendBulkInt(b, int64(v))
	case int64:
		return appendBulkInt(b, v)
	case uint:
		return appendBulkUint(b, uint64(v))
	case uint8:
		return appendBulkUint(b, uint64(v))
	case uint16:
		return appendBulkUint(b, uint64(v))
	case uint32:
		return appendBulkUint(b, uint64(v))
	case uint64:
		return appendBulkUint(b, v)
	case float32:
		return appendBulkFloat(b, float64(v), 32)
	case float64:
		return appendBulkFloat(b, v, 64)
	}
	return b
}

func appendBulkBool(b []byte, v bool) []byte {
	if v {
		return append(b, "$1\r\n1\r\n"...)
	}
	return append(b, "$1\r\n0\r\n"...)
}

func appendBulkString(b []byte, s string) []byte {
	b = append(b, '$')
	b = strconv.AppendInt(b, int64(len(s)), 10)
	b = append(b, cr, lf)
	b = append(b, s...)
	return append(b, cr, lf)
}

func appendBulkInt(b []byte, i int64) []byte {
	var tmp [maxNumLen]byte
	return appendBulkString(b, ss(strconv.AppendInt(tmp[:0], i, 10)))
}

func appendBulkUint(b []byte, u uint64) []byte {
	var tmp [maxNumLen]byte
	return appendBulkString(b, ss(strconv.AppendUint(tmp[:0], u, 10)))
}

func appendBulkFloat(b []byte, f float64, bits int) []byte {
	var tmp [maxNumLen]byte
	return appendBulkString(b, ss(appendFloat(tmp[:0], f, bits)))
}

// appendFloat uses the same exponent thresholds as encoding/json. In fixed
// notation it writes whole numbers exactly: a shorter decimal that rounds
// back to f can mean a different integer to Redis. Negative zero keeps its sign.
func appendFloat(b []byte, f float64, bits int) []byte {
	lower, upper := 1e-6, 1e21
	if bits == 32 {
		lower, upper = float64(float32(lower)), float64(float32(upper))
	}
	switch abs := math.Abs(f); {
	case abs == 0:
		if math.Signbit(f) {
			return append(b, '-', '0')
		}
		return append(b, '0')
	case abs < lower || abs >= upper:
		return strconv.AppendFloat(b, f, 'e', -1, bits)
	case f != math.Trunc(f):
		return strconv.AppendFloat(b, f, 'f', -1, bits)
	case f >= -0x1p63 && f < 0x1p63:
		return strconv.AppendInt(b, int64(f), 10)
	default:
		return strconv.AppendFloat(b, f, 'f', 0, bits)
	}
}

var cmdChunkPool = sync.Pool{
	New: func() any {
		return new([maxCmdBuf]byte)
	},
}

// cmdWriter streams the RESP encoding of commands larger than maxCmdBuf.
type cmdWriter struct {
	bw  *bufio.Writer
	buf []byte
	n   int
}

func writeCommand(bw *bufio.Writer, cmd string, n int, args []any) error {
	var cw cmdWriter
	cw.bw = bw
	var bp *[maxCmdBuf]byte
	if bw.Size() < maxCmdBuf {
		bp = cmdChunkPool.Get().(*[maxCmdBuf]byte)
		cw.buf = bp[:]
	}
	err := cw.writeCommand(cmd, n, args)
	if bp != nil {
		cmdChunkPool.Put(bp)
	}
	return err
}

func (w *cmdWriter) writeCommand(cmd string, n int, args []any) error {
	var hdr [argOverhead]byte
	b := append(hdr[:0], '*')
	b = strconv.AppendInt(b, int64(n+1), 10)
	b = append(b, cr, lf)
	if err := w.write(ss(b)); err != nil {
		return err
	}
	if err := w.writeBulkString(cmd); err != nil {
		return err
	}
	if err := w.writeArgs(args); err != nil {
		return err
	}
	return w.flush()
}

func (w *cmdWriter) flush() error {
	if w.n == 0 {
		return nil
	}
	_, err := w.bw.Write(w.buf[:w.n])
	w.n = 0
	return err
}

func (w *cmdWriter) write(s string) error {
	if w.buf == nil {
		return writeRaw(w.bw, s)
	}
	for len(s) > 0 {
		if w.n == len(w.buf) {
			if err := w.flush(); err != nil {
				return err
			}
		}
		n := copy(w.buf[w.n:], s)
		w.n += n
		s = s[n:]
	}
	return nil
}

func writeRaw(bw *bufio.Writer, s string) error {
	for len(s) > 0 {
		if bw.Available() == 0 {
			if err := bw.Flush(); err != nil {
				return err
			}
		}
		dst := bw.AvailableBuffer()
		n := copy(dst[:cap(dst)], s)
		if _, err := bw.Write(dst[:n]); err != nil {
			return err
		}
		s = s[n:]
	}
	return nil
}

func (w *cmdWriter) writeBulkBool(v bool) error {
	if v {
		return w.write("$1\r\n1\r\n")
	}
	return w.write("$1\r\n0\r\n")
}

func (w *cmdWriter) writeBulkString(s string) error {
	if w.buf != nil && len(s) <= len(w.buf)-w.n-argOverhead {
		w.n = len(appendBulkString(w.buf[:w.n], s))
		return nil
	}
	var hdr [argOverhead]byte
	b := append(hdr[:0], '$')
	b = strconv.AppendInt(b, int64(len(s)), 10)
	b = append(b, cr, lf)
	if err := w.write(ss(b)); err != nil {
		return err
	}
	if err := w.write(s); err != nil {
		return err
	}
	return w.write(crlf)
}

func (w *cmdWriter) writeBulkInt(i int64) error {
	if w.buf != nil && len(w.buf)-w.n >= maxIntBulk {
		w.n = len(appendBulkInt(w.buf[:w.n], i))
		return nil
	}
	var tmp [maxIntBulk]byte
	return w.write(ss(appendBulkInt(tmp[:0], i)))
}

func (w *cmdWriter) writeBulkUint(u uint64) error {
	if w.buf != nil && len(w.buf)-w.n >= maxIntBulk {
		w.n = len(appendBulkUint(w.buf[:w.n], u))
		return nil
	}
	var tmp [maxIntBulk]byte
	return w.write(ss(appendBulkUint(tmp[:0], u)))
}

func (w *cmdWriter) writeBulkFloat(f float64, bits int) error {
	if w.buf != nil && len(w.buf)-w.n >= maxFloatBulk {
		w.n = len(appendBulkFloat(w.buf[:w.n], f, bits))
		return nil
	}
	var tmp [maxFloatBulk]byte
	return w.write(ss(appendBulkFloat(tmp[:0], f, bits)))
}

func (w *cmdWriter) writeBulkDuration(d Duration) error {
	if w.buf != nil && len(w.buf)-w.n >= maxFloatBulk {
		w.n = len(appendBulkDuration(w.buf[:w.n], d))
		return nil
	}
	var tmp [maxFloatBulk]byte
	return w.write(ss(appendBulkDuration(tmp[:0], d)))
}

func (w *cmdWriter) writeArgs(args []any) error {
	for _, a := range args {
		var err error
		switch v := a.(type) {
		case string:
			err = w.writeBulkString(v)
		case []byte:
			err = w.writeBulkString(ss(v))
		case []string:
			for _, s := range v {
				if err = w.writeBulkString(s); err != nil {
					return err
				}
			}
		case int:
			err = w.writeBulkInt(int64(v))
		case int8:
			err = w.writeBulkInt(int64(v))
		case int16:
			err = w.writeBulkInt(int64(v))
		case int32:
			err = w.writeBulkInt(int64(v))
		case int64:
			err = w.writeBulkInt(v)
		case uint:
			err = w.writeBulkUint(uint64(v))
		case uint8:
			err = w.writeBulkUint(uint64(v))
		case uint16:
			err = w.writeBulkUint(uint64(v))
		case uint32:
			err = w.writeBulkUint(uint64(v))
		case uint64:
			err = w.writeBulkUint(v)
		case float32:
			err = w.writeBulkFloat(float64(v), 32)
		case float64:
			err = w.writeBulkFloat(v, 64)
		case bool:
			err = w.writeBulkBool(v)
		default:
			err = w.writeArgExtra(a)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (w *cmdWriter) writeArgExtra(a any) error {
	switch v := a.(type) {
	case flatArgs:
		return w.writeArgs(v)
	case Duration:
		return w.writeBulkDuration(v)
	case [][]byte:
		for _, x := range v {
			if err := w.writeBulkString(ss(x)); err != nil {
				return err
			}
		}
	case []bool:
		for _, x := range v {
			if err := w.writeBulkBool(x); err != nil {
				return err
			}
		}
	case []int:
		for _, x := range v {
			if err := w.writeBulkInt(int64(x)); err != nil {
				return err
			}
		}
	case []int32:
		for _, x := range v {
			if err := w.writeBulkInt(int64(x)); err != nil {
				return err
			}
		}
	case []int64:
		for _, x := range v {
			if err := w.writeBulkInt(x); err != nil {
				return err
			}
		}
	case []uint32:
		for _, x := range v {
			if err := w.writeBulkUint(uint64(x)); err != nil {
				return err
			}
		}
	case []uint64:
		for _, x := range v {
			if err := w.writeBulkUint(x); err != nil {
				return err
			}
		}
	case []float32:
		for _, x := range v {
			if err := w.writeBulkFloat(float64(x), 32); err != nil {
				return err
			}
		}
	case []float64:
		for _, x := range v {
			if err := w.writeBulkFloat(x, 64); err != nil {
				return err
			}
		}
	case []any:
		return w.writeArgs(v)
	case map[string]string:
		for k, val := range v {
			if err := w.writeBulkString(k); err != nil {
				return err
			}
			if err := w.writeBulkString(val); err != nil {
				return err
			}
		}
	case map[string][]byte:
		for k, val := range v {
			if err := w.writeBulkString(k); err != nil {
				return err
			}
			if err := w.writeBulkString(ss(val)); err != nil {
				return err
			}
		}
	case map[string]int:
		for k, val := range v {
			if err := w.writeBulkString(k); err != nil {
				return err
			}
			if err := w.writeBulkInt(int64(val)); err != nil {
				return err
			}
		}
	case map[string]int64:
		for k, val := range v {
			if err := w.writeBulkString(k); err != nil {
				return err
			}
			if err := w.writeBulkInt(val); err != nil {
				return err
			}
		}
	case map[string]float64:
		for k, val := range v {
			if err := w.writeBulkString(k); err != nil {
				return err
			}
			if err := w.writeBulkFloat(val, 64); err != nil {
				return err
			}
		}
	case map[string]any:
		for k, val := range v {
			if err := w.writeBulkString(k); err != nil {
				return err
			}
			if err := w.writeScalarArg(val); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *cmdWriter) writeScalarArg(a any) error {
	switch v := a.(type) {
	case string:
		return w.writeBulkString(v)
	case []byte:
		return w.writeBulkString(ss(v))
	case bool:
		return w.writeBulkBool(v)
	case int:
		return w.writeBulkInt(int64(v))
	case int8:
		return w.writeBulkInt(int64(v))
	case int16:
		return w.writeBulkInt(int64(v))
	case int32:
		return w.writeBulkInt(int64(v))
	case int64:
		return w.writeBulkInt(v)
	case uint:
		return w.writeBulkUint(uint64(v))
	case uint8:
		return w.writeBulkUint(uint64(v))
	case uint16:
		return w.writeBulkUint(uint64(v))
	case uint32:
		return w.writeBulkUint(uint64(v))
	case uint64:
		return w.writeBulkUint(v)
	case float32:
		return w.writeBulkFloat(float64(v), 32)
	case float64:
		return w.writeBulkFloat(v, 64)
	}
	return nil
}
