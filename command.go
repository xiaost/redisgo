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
	maxFloatBulk = 1 + 2 + 2 + maxNumLen + 2 // see maxNumLen
	// maxCmdBuf bounds the scratch buffer a Conn keeps for commands that do
	// not fit into its bufio.Writer.
	maxCmdBuf = 64 << 10
	// maxArgDepth bounds nested []any flattening so cyclic slices do not
	// overflow the stack.
	maxArgDepth = 8
)

// maxCmdLen bounds the bulk string length and array element count of a
// command sent to Redis, matching maxLen (512MB / 512M elements).
// Tests lower it to exercise the bound without 512MB allocations.
var maxCmdLen = maxLen

var (
	errNameTooLarge = refuse("command name over 512MB, the RESP2 bulk string limit of Redis", "send values of at most 512MB")
	errBulkTooLarge = refuse("argument over 512MB, the RESP2 bulk string limit of Redis", "send values of at most 512MB")
	errCmdTooMany   = refuse("command of over 512M elements, the RESP2 array limit", "split it into smaller commands")
)

func checkStrings(ss []string) error {
	if len(ss) >= maxCmdLen {
		return errCmdTooMany
	}
	for _, s := range ss {
		if len(s) > maxCmdLen {
			return errBulkTooLarge
		}
	}
	return nil
}

// bulkSize returns a tight upper bound of the RESP bulk string byte length
// for a payload of n bytes.
func bulkSize(n int) int {
	if n < 10000 {
		return n + 9
	}
	if n > math.MaxInt-argOverhead {
		return math.MaxInt
	}
	return n + argOverhead
}

func addSize(size, add int) int {
	if add < 0 || add > math.MaxInt-size {
		return math.MaxInt
	}
	return size + add
}

func mulSize(elemSize, count int) int {
	if count > math.MaxInt/elemSize {
		return math.MaxInt
	}
	return elemSize * count
}

// argsInfo validates args and returns the number of bulk strings they
// expand to and an upper bound of their encoded size.
//
// Supported types (all strictly concrete and non-escaping so args never escape to heap):
//   - string, []byte, bool ("1"/"0")
//   - int, int8, int16, int32, int64
//   - uint, uint8, uint16, uint32, uint64
//   - float32, float64, see appendFloat
//   - Seconds, Milliseconds (exact whole-unit durations)
//   - []string, [][]byte, []bool, []int, []int32, []int64, []uint32, []uint64, []float32, []float64, []any
//
// A map is refused, for it has no order.
func argsInfo(args []any) (n, size int, err error) {
	for i, a := range args {
		switch v := a.(type) {
		case string:
			if len(v) > maxCmdLen {
				return 0, 0, errBulkTooLarge
			}
			n++
			size = addSize(size, bulkSize(len(v)))
		case []byte:
			if len(v) > maxCmdLen {
				return 0, 0, errBulkTooLarge
			}
			n++
			size = addSize(size, bulkSize(len(v)))
		case []string:
			if len(v) >= maxCmdLen-n {
				return 0, 0, errCmdTooMany
			}
			n += len(v)
			for _, s := range v {
				if len(s) > maxCmdLen {
					return 0, 0, errBulkTooLarge
				}
				size = addSize(size, bulkSize(len(s)))
			}
		case int, int64, uint, uint64:
			n++
			size = addSize(size, maxIntBulk)
		case int8, int16, int32, uint8, uint16, uint32:
			n++
			size = addSize(size, maxInt32Bulk)
		case float32, float64:
			n++
			size = addSize(size, maxFloatBulk)
		case bool:
			n++
			size = addSize(size, maxBoolBulk)
		default:
			var cn, cs int
			var err error
			if v, ok := a.(flatArgs); ok {
				cn, cs, err = argsInfo(v)
			} else {
				cn, cs, err = argInfoExtra(a, 0)
			}
			if err != nil {
				if err == errBadArg {
					err = argError(i, a)
				}
				return 0, 0, err
			}
			if cn >= maxCmdLen-n {
				return 0, 0, errCmdTooMany
			}
			n += cn
			size = addSize(size, cs)
		}
		if n >= maxCmdLen {
			return 0, 0, errCmdTooMany
		}
	}
	return n, size, nil
}

// Seconds formats a time.Duration as an exact signed integer number of seconds
// for a Redis command argument (for example EX on SET, or the timeout of
// EXPIRE or BLPOP). Seconds(time.Minute) encodes as "60", Seconds(0) as "0",
// and Seconds(-time.Second) as "-1".
//
// Any duration that is not a whole number of seconds — including untyped
// Seconds(60), which is 60 nanoseconds, or Seconds(1500*time.Millisecond) —
// fails at the first call with [ErrInvalidArgument], never rounded or
// truncated. For fractional seconds (such as BLPOP 0.5), pass d.Seconds().
type Seconds time.Duration

// String formats s as integer seconds when exact, or as a time.Duration otherwise.
func (s Seconds) String() string {
	d := time.Duration(s)
	if d%time.Second != 0 {
		return d.String()
	}
	return strconv.FormatInt(int64(d/time.Second), 10)
}

// Milliseconds formats a time.Duration as an exact signed integer number of
// milliseconds for a Redis command argument (for example PX on SET, PEXPIRE,
// or BLOCK on XREAD). Milliseconds(2*time.Second) encodes as "2000",
// Milliseconds(0) as "0", and Milliseconds(-time.Millisecond) as "-1".
//
// Any duration that is not a whole number of milliseconds — including untyped
// Milliseconds(60), which is 60 nanoseconds — fails at the first call with
// [ErrInvalidArgument], never rounded or truncated.
type Milliseconds time.Duration

// String formats m as integer milliseconds when exact, or as a time.Duration otherwise.
func (m Milliseconds) String() string {
	d := time.Duration(m)
	if d%time.Millisecond != 0 {
		return d.String()
	}
	return strconv.FormatInt(int64(d/time.Millisecond), 10)
}

// flatArgs wraps a caller's []any slice so internal wrappers (such as
// Script) can prepend fixed arguments in a stack-allocated []any without
// adding an extra []any nesting level or escaping the slice.
type flatArgs []any

func argInfoExtra(a any, depth int) (n, size int, err error) {
	switch v := a.(type) {
	case flatArgs:
		return argsInfo(v)
	case Seconds:
		if time.Duration(v)%time.Second != 0 {
			return 0, 0, errBadArg
		}
		return 1, maxIntBulk, nil
	case Milliseconds:
		if time.Duration(v)%time.Millisecond != 0 {
			return 0, 0, errBadArg
		}
		return 1, maxIntBulk, nil
	case [][]byte:
		if len(v) >= maxCmdLen {
			return 0, 0, errCmdTooMany
		}
		n = len(v)
		for _, x := range v {
			if len(x) > maxCmdLen {
				return 0, 0, errBulkTooLarge
			}
			size = addSize(size, bulkSize(len(x)))
		}
	case []bool:
		if len(v) >= maxCmdLen {
			return 0, 0, errCmdTooMany
		}
		n = len(v)
		size = mulSize(maxBoolBulk, len(v))
	case []int:
		if len(v) >= maxCmdLen {
			return 0, 0, errCmdTooMany
		}
		n = len(v)
		size = mulSize(maxIntBulk, len(v))
	case []int32:
		if len(v) >= maxCmdLen {
			return 0, 0, errCmdTooMany
		}
		n = len(v)
		size = mulSize(maxInt32Bulk, len(v))
	case []int64:
		if len(v) >= maxCmdLen {
			return 0, 0, errCmdTooMany
		}
		n = len(v)
		size = mulSize(maxIntBulk, len(v))
	case []uint32:
		if len(v) >= maxCmdLen {
			return 0, 0, errCmdTooMany
		}
		n = len(v)
		size = mulSize(maxInt32Bulk, len(v))
	case []uint64:
		if len(v) >= maxCmdLen {
			return 0, 0, errCmdTooMany
		}
		n = len(v)
		size = mulSize(maxIntBulk, len(v))
	case []float32:
		if len(v) >= maxCmdLen {
			return 0, 0, errCmdTooMany
		}
		n = len(v)
		size = mulSize(maxFloatBulk, len(v))
	case []float64:
		if len(v) >= maxCmdLen {
			return 0, 0, errCmdTooMany
		}
		n = len(v)
		size = mulSize(maxFloatBulk, len(v))
	case []any:
		if depth >= maxArgDepth {
			return 0, 0, errBadArg
		}
		for _, elem := range v {
			cn, cs, err := argInfoElem(elem, depth+1)
			if err != nil {
				return 0, 0, err
			}
			if cn >= maxCmdLen-n {
				return 0, 0, errCmdTooMany
			}
			n += cn
			size = addSize(size, cs)
		}
	default:
		return 0, 0, errBadArg
	}
	return n, size, nil
}

func argInfoElem(a any, depth int) (n, size int, err error) {
	if sz, ok, err := plainArgSize(a); ok {
		if err != nil {
			return 0, 0, err
		}
		return 1, sz, nil
	}
	if s, ok := a.([]string); ok {
		if len(s) >= maxCmdLen {
			return 0, 0, errCmdTooMany
		}
		size := 0
		for _, x := range s {
			if len(x) > maxCmdLen {
				return 0, 0, errBulkTooLarge
			}
			size = addSize(size, bulkSize(len(x)))
		}
		return len(s), size, nil
	}
	return argInfoExtra(a, depth)
}

// plainArgSize returns the size bound of a, if it is a scalar argument
// other than Seconds or Milliseconds.
func plainArgSize(a any) (int, bool, error) {
	switch v := a.(type) {
	case string:
		if len(v) > maxCmdLen {
			return 0, true, errBulkTooLarge
		}
		return bulkSize(len(v)), true, nil
	case []byte:
		if len(v) > maxCmdLen {
			return 0, true, errBulkTooLarge
		}
		return bulkSize(len(v)), true, nil
	case bool:
		return maxBoolBulk, true, nil
	case int, int64, uint, uint64:
		return maxIntBulk, true, nil
	case int8, int16, int32, uint8, uint16, uint32:
		return maxInt32Bulk, true, nil
	case float32, float64:
		return maxFloatBulk, true, nil
	}
	return 0, false, nil
}

// cmdSize returns an upper bound of the encoded size of a command,
// given the size bound of its args from argsInfo.
func cmdSize(cmd string, argsize int) int {
	return addSize(addSize(argOverhead, bulkSize(len(cmd))), argsize)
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
	case Seconds:
		return appendBulkInt(b, int64(time.Duration(v)/time.Second))
	case Milliseconds:
		return appendBulkInt(b, int64(time.Duration(v)/time.Millisecond))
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
	case Seconds:
		return w.writeBulkInt(int64(time.Duration(v) / time.Second))
	case Milliseconds:
		return w.writeBulkInt(int64(time.Duration(v) / time.Millisecond))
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
	}
	return nil
}
