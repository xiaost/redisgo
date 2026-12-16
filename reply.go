package redisgo

import (
	"bytes"
	"math"
	"reflect"
	"strconv"
	"strings"
)

// replyNoun names a reply of each type in error messages.
var replyNoun = [...]string{
	typeUnset:         "no reply",
	ReplyNil:          "nil",
	ReplyError:        "an error",
	ReplyInteger:      "an integer",
	ReplySimpleString: "a simple string",
	ReplyBulkString:   "a bulk string",
	ReplyArray:        "an array",
}

// ReplyType identifies the RESP type of a Reply.
type ReplyType uint8

// typeUnset is the type of a Reply that holds none yet.
const typeUnset ReplyType = 0

const (
	// ReplyNil represents a RESP null bulk string ($-1) or null array (*-1).
	ReplyNil ReplyType = iota + 1
	// ReplyError represents a RESP error (-ERR ...).
	ReplyError
	// ReplyInteger represents a RESP integer (:123).
	ReplyInteger
	// ReplySimpleString represents a RESP simple string (+OK).
	ReplySimpleString
	// ReplyBulkString represents a RESP bulk string ($3\r\nfoo\r\n).
	ReplyBulkString
	// ReplyArray represents a RESP array (*2\r\n...).
	ReplyArray
)

// String returns a human-readable name for t.
func (t ReplyType) String() string {
	switch t {
	case ReplyNil:
		return "nil"
	case ReplyError:
		return "error"
	case ReplyInteger:
		return "integer"
	case ReplySimpleString:
		return "simple-string"
	case ReplyBulkString:
		return "bulk-string"
	case ReplyArray:
		return "array"
	default:
		return "unset"
	}
}

// Optional holds a value that may be nil, for Scan, with no pointer per
// value. Valid is false where Redis replied nil.
type Optional[T any] struct {
	Value T
	Valid bool
}

// FieldValue is a field/value pair, yielded by HScan and unpacked by Scan from
// a flat reply such as HGETALL.
type FieldValue struct {
	Field string
	Value string
}

// ZMember is a member/score pair, yielded by ZScan and unpacked by Scan from
// a flat reply such as ZRANGE WITHSCORES.
type ZMember struct {
	Member string
	Score  float64
}

// maxPackBytes bounds the size of each backing buffer allocated when packing
// strings or byte slices in Strings, BytesSlice, StringMap, Int64Map, and Scan
// so retaining one element never pins more than 4KB.
const maxPackBytes = 4 << 10

// maxPackElem bounds an individual element eligible for chunk packing; larger
// elements get their own exact allocation so they neither waste chunk space
// nor stay pinned to unrelated small elements.
const maxPackElem = maxPackBytes / 2

// emptyBytes is a non-nil, zero-capacity slice returned for empty bulk/simple
// strings so append never aliases shared memory.
var emptyBytes = []byte{}

// Reply is a RESP reply, passed to the callbacks of WithReply,
// Pipeline.RecvReply, Tx.ExecReply, and Subscription.ReceiveReply. It is
// reused once its callback returns: do not retain it, nor the slices that
// RawBytes and Array return, beyond the callback, and do not change those of
// RawBytes. The other getters return copies the caller owns. A Reply is for
// one goroutine at a time.
//
// A getter of Reply returns the errors that Client.Exec lists for a getter,
// and reads the Reply as the getter of Client of the same name, if any,
// reads a reply.
type Reply struct {
	t     ReplyType
	hide  uint32 // array[:hide] may keep nested arrays, see unhide
	b     []byte // text of simple strings, bulk strings and errors (aliases Conn read buffer)
	i     int64
	array []Reply
}

// maxNested bounds the elements kept by the arrays nested in a reply for
// reuse, all together, so that many arrays each within maxArrayPrealloc
// do not pin a huge reply either.
const maxNested = 4 * maxArrayPrealloc

// Type returns the RESP type of r.
func (r *Reply) Type() ReplyType {
	if r == nil {
		return typeUnset
	}
	return r.t
}

// queued reports whether r is the QUEUED status of a command in a transaction.
func (r *Reply) queued() bool {
	return r.t == ReplySimpleString && ss(r.b) == "QUEUED"
}

// errIn returns the error that discarding r would hide: r itself if it is
// an error reply, or the first one in it if it is an array, as EXEC replies
// for each command that failed, at any depth.
func (r *Reply) errIn() error {
	switch r.t {
	case ReplyError:
		return RedisError(r.b)
	case ReplyArray:
		return firstReplyError(r.array)
	}
	return nil
}

func firstReplyError(replies []Reply) error {
	for i := range replies {
		switch elem := &replies[i]; elem.t {
		case ReplyError:
			return RedisError(elem.b)
		case ReplyArray:
			if err := firstReplyError(elem.array); err != nil {
				return err
			}
		}
	}
	return nil
}

// IsNil reports whether Redis replied with a nil bulk string or nil array,
// such as GET of a missing key, BLPOP on timeout, or EXEC of an aborted
// transaction.
func (r *Reply) IsNil() bool {
	return r.t == ReplyNil
}

// IsOK reports whether Redis replied "+OK".
func (r *Reply) IsOK() bool {
	return r.t == ReplySimpleString && len(r.b) == 2 && r.b[0] == 'O' && r.b[1] == 'K'
}

// OK reports whether Redis replied "+OK" (true) or nil (false).
// Any other non-error reply is ErrTypeMismatch.
func (r *Reply) OK() (bool, error) {
	if r.IsOK() {
		return true, nil
	}
	switch r.t {
	case ReplyNil:
		return false, nil
	case ReplySimpleString:
		return false, errNotOK
	case ReplyInteger:
		if r.i == 0 || r.i == 1 {
			return false, errOKOfBool
		}
		return false, errOKOfInteger
	}
	return false, r.mismatch("OK or nil")
}

var (
	errOKOfBool    = typeMismatch("expected OK or nil, got an integer: use Bool")
	errOKOfInteger = typeMismatch("expected OK or nil, got an integer: use Int64")
)

var errNotOK = typeMismatch("expected OK or nil, got a simple string other than OK")

// Err returns RedisError if r is a RESP error reply, or nil otherwise.
// For an array reply, Err is nil: check Err on the elements from Array, or
// unpack with Scan or an array getter. Use IsNil to check for nil replies.
func (r *Reply) Err() error {
	if r.t == ReplyError {
		return RedisError(r.b)
	}
	return nil
}

// mismatch returns the error of a getter that reads want, called on a reply
// of another type: its RedisError, ErrNil for a nil reply, or
// ErrTypeMismatch.
//
//go:noinline
func (r *Reply) mismatch(want string) error {
	switch r.t {
	case ReplyError:
		return RedisError(r.b)
	case ReplyNil:
		return ErrNil
	}
	return typeMismatch("expected " + want + ", got " + replyNoun[r.t])
}

// unparsed returns the ErrTypeMismatch of a string reply that does not parse
// as want, which it does not quote.
//
//go:noinline
func (r *Reply) unparsed(want string) error {
	return typeMismatch("expected " + want + ", got " + replyNoun[r.t] + " that is not one")
}

// RawBytes returns a simple or bulk string in place, in the read buffer of
// the connection: String and Bytes return a copy the caller owns.
func (r *Reply) RawBytes() ([]byte, error) {
	if r.t != ReplySimpleString && r.t != ReplyBulkString {
		return nil, r.mismatch("a string")
	}
	return r.b, nil
}

// Bytes returns r as a []byte. RawBytes reads it in place, and AppendBytes
// copies it into a buffer of the caller.
func (r *Reply) Bytes() ([]byte, error) {
	if r.t != ReplySimpleString && r.t != ReplyBulkString {
		return nil, r.mismatch("a string")
	}
	if len(r.b) == 0 {
		return emptyBytes, nil
	}
	b := make([]byte, len(r.b))
	copy(b, r.b)
	return b, nil
}

// AppendBytes appends a simple or bulk string to dst, like Bytes but without
// allocating when dst has room, for a hot path that reuses dst. On error it
// returns dst unchanged.
func (r *Reply) AppendBytes(dst []byte) ([]byte, error) {
	if r.t != ReplySimpleString && r.t != ReplyBulkString {
		return dst, r.mismatch("a string")
	}
	return append(dst, r.b...), nil
}

func constSimpleString(b []byte) (string, bool) {
	switch ss(b) {
	case "OK":
		return "OK", true
	case "PONG":
		return "PONG", true
	case "QUEUED":
		return "QUEUED", true
	}
	return "", false
}

// String returns r as a string. RawBytes reads it in place.
func (r *Reply) String() (string, error) {
	switch r.t {
	case ReplyBulkString:
		return string(r.b), nil
	case ReplySimpleString:
		if s, ok := constSimpleString(r.b); ok {
			return s, nil
		}
		return string(r.b), nil
	}
	return "", r.mismatch("a string")
}

// Int64 returns r as an int64.
func (r *Reply) Int64() (int64, error) {
	switch r.t {
	case ReplyInteger:
		return r.i, nil
	case ReplySimpleString, ReplyBulkString:
		if n, ok := parseDecimal(r.b); ok {
			return n, nil
		}
		return 0, r.unparsedNumber("an integer")
	}
	return 0, r.mismatch("an integer")
}

// parseDecimal parses b as Redis writes an integer and string2ll reads one:
// an optional minus and digits, without a plus, a leading zero, or "-0".
// What it does not take, a getter does not reinterpret.
func parseDecimal(b []byte) (int64, bool) {
	neg := len(b) > 0 && b[0] == '-'
	d := b
	if neg {
		d = b[1:]
	}
	if len(d) == 0 || len(d) > 19 || d[0] == '0' && (len(d) > 1 || neg) {
		return 0, false
	}
	var n uint64 // of 19 digits at most, which it holds
	for _, ch := range d {
		if ch < '0' || ch > '9' {
			return 0, false
		}
		n = n*10 + uint64(ch-'0')
	}
	switch {
	case neg && n <= 1<<63:
		return -int64(n), true // MinInt64 included, which wraps to itself
	case !neg && n <= math.MaxInt64:
		return int64(n), true
	}
	return 0, false
}

// unparsedNumber is unparsed for an integer getter, which says to use
// Float64 for a string that is a float, Int64 for a negative integer where
// want is an unsigned one, and Scan into a *uint64 for a uint64 above
// math.MaxInt64.
//
//go:noinline
func (r *Reply) unparsedNumber(want string) error {
	if _, ok := parseDecimal(r.b); ok {
		return typeMismatch("expected " + want + ", got " + replyNoun[r.t] + " of a negative integer: use Int64")
	}
	if len(r.b) > 0 && r.b[0] >= '1' && r.b[0] <= '9' {
		if _, err := strconv.ParseUint(ss(r.b), 10, 64); err == nil {
			return typeMismatch("expected an integer that fits an int64, got " + replyNoun[r.t] + " of a larger uint64: Scan into a *uint64")
		}
	}
	if _, ok := parseFloat(r.b); ok && bytes.ContainsAny(r.b, ".eEnN") { // a fraction, an exponent, inf, or nan
		return typeMismatch("expected " + want + ", got " + replyNoun[r.t] + " of a float: use Float64")
	}
	return r.unparsed(want)
}

// Int returns r as an int.
func (r *Reply) Int() (int, error) {
	n, err := r.Int64()
	if err != nil {
		return 0, err
	}
	if n < math.MinInt || n > math.MaxInt {
		return 0, errIntRange
	}
	return int(n), nil
}

// Uint64 returns the reply as a uint64, accepting non-negative RESP integers
// as well as simple and bulk strings formatted as unsigned base-10 integers,
// with no plus sign or leading zero.
func (r *Reply) Uint64() (uint64, error) {
	switch r.t {
	case ReplyInteger:
		if r.i < 0 {
			return 0, errNegative
		}
		return uint64(r.i), nil
	case ReplySimpleString, ReplyBulkString:
		if len(r.b) > 0 && (r.b[0] != '0' || len(r.b) == 1) { // as Redis writes one
			if u, err := strconv.ParseUint(ss(r.b), 10, 64); err == nil {
				return u, nil
			}
		}
		return 0, r.unparsedNumber("an unsigned integer")
	}
	return 0, r.mismatch("an unsigned integer")
}

var errNegative = typeMismatch("expected an unsigned integer, got a negative integer: use Int64")

// Float64 returns r as a float64.
func (r *Reply) Float64() (float64, error) {
	switch r.t {
	case ReplySimpleString, ReplyBulkString:
		if f, ok := parseFloat(r.b); ok {
			return f, nil
		}
		return 0, r.unparsedFloat()
	case ReplyInteger:
		if !exactFloat(r.i) {
			return 0, errInexact
		}
		return float64(r.i), nil
	}
	return 0, r.mismatch("a float")
}

// unparsedFloat is unparsed for Float64, which says to use Int64 for an
// integer that a float64 does not hold exactly.
//
//go:noinline
func (r *Reply) unparsedFloat() error {
	if inexactInt64(r.b) {
		return errInexact // which it would round
	}
	return r.unparsed("a float")
}

var errInexact = typeMismatch("expected a float, got an integer that a float64 does not hold exactly: use Int64")

// exactFloat reports whether a float64 holds n exactly.
func exactFloat(n int64) bool {
	const limit = 1 << 53 // every integer up to it, and some above
	if n <= limit && n >= -limit {
		return true
	}
	f := float64(n)
	return f != math.MaxInt64+1 && int64(f) == n // 2^63 rounds from MaxInt64
}

// parseFloat parses b as a float that Redis writes or reads: what
// strconv.ParseFloat takes, but for Go's underscores and hexadecimal, and
// for an integer that a float64 does not hold exactly, which it would round.
func parseFloat(b []byte) (float64, bool) {
	// A decimal of at most 15 digits, as Redis writes most, is
	// float64(mantissa) / 10^frac exactly, which IEEE 754 rounds as
	// strconv.ParseFloat does.
	i, neg := 0, len(b) > 0 && b[0] == '-'
	if neg {
		i = 1
	}
	var mant uint64
	digits, frac, dot := 0, 0, false
	for ; i < len(b); i++ {
		if ch := b[i]; ch >= '0' && ch <= '9' {
			mant = mant*10 + uint64(ch-'0')
			digits++
			if dot {
				frac++
			}
		} else if ch == '.' && !dot {
			dot = true
		} else {
			break
		}
	}
	if i == len(b) && digits > 0 && digits <= 15 {
		f := float64(mant) / pow10[frac]
		if neg {
			f = -f
		}
		return f, true
	}
	return parseFloatSlow(b)
}

var pow10 = [16]float64{1e0, 1e1, 1e2, 1e3, 1e4, 1e5, 1e6, 1e7, 1e8, 1e9, 1e10, 1e11, 1e12, 1e13, 1e14, 1e15}

// parseFloatSlow is parseFloat for what is no short decimal.
//
//go:noinline
func parseFloatSlow(b []byte) (float64, bool) {
	f, err := strconv.ParseFloat(ss(b), 64)
	if err != nil || bytes.IndexByte(b, '_') >= 0 {
		return 0, false
	}
	if len(b) > 2 && (b[1]|0x20 == 'x' || b[2]|0x20 == 'x') { // after 0 or a sign and 0
		return 0, false
	}
	if len(b) > 15 && inexactInt64(b) { // of more digits than 2^53 has
		return 0, false
	}
	return f, true
}

// inexactInt64 reports whether b writes an integer as Redis does that an
// int64 holds and a float64 does not, as a counter of INCR can be: Int64
// reads it exactly. An integer beyond an int64, as INCRBYFLOAT writes a large
// float, has no exact reading but a float's.
//
//go:noinline
func inexactInt64(b []byte) bool {
	n, ok := parseDecimal(b)
	return ok && !exactFloat(n)
}

// Bool returns r as a bool.
func (r *Reply) Bool() (bool, error) {
	switch r.t {
	case ReplyInteger:
		if r.i == 0 || r.i == 1 {
			return r.i == 1, nil
		}
		return false, errBoolOfInteger
	case ReplySimpleString, ReplyBulkString:
		if len(r.b) == 1 && (r.b[0] == '0' || r.b[0] == '1') {
			return r.b[0] == '1', nil
		}
		return false, r.unparsedBool()
	}
	return false, r.mismatch("a bool")
}

var errBoolOfInteger = typeMismatch("expected a bool, 1 or 0, got another integer: use Int64")

func isDecimal(b []byte) bool {
	_, ok := parseDecimal(b)
	return ok
}

// unparsedBool is unparsed for Bool, which says to use OK for OK, as SET with
// NX replies, and Int64 for another integer.
//
//go:noinline
func (r *Reply) unparsedBool() error {
	switch {
	case r.IsOK():
		return typeMismatch("expected a bool, 1 or 0, got OK: use OK")
	case isDecimal(r.b):
		return typeMismatch("expected a bool, 1 or 0, got " + replyNoun[r.t] + " of another integer: use Int64")
	}
	return r.unparsed("a bool, 1 or 0")
}

// Array returns the elements of an array reply in place, without a copy:
// Strings, BytesSlice, and Scan return copies the caller owns.
func (r *Reply) Array() ([]Reply, error) {
	if r.t != ReplyArray {
		return nil, r.mismatch("an array")
	}
	return r.array, nil
}

// stringPacker packs small strings (length in [2, maxPackElem]) into <= maxPackBytes
// backing buffers so multi-bulk replies avoid per-element heap allocations while
// bounding the memory any single retained string can pin.
type stringPacker struct {
	buf []byte
	off int
	rem int
}

func (p *stringPacker) add(r *Reply) {
	if r.t == ReplySimpleString {
		if _, ok := constSimpleString(r.b); ok {
			return
		}
	}
	if n := len(r.b); n >= 2 && n <= maxPackElem {
		p.rem += n
	}
}

func (p *stringPacker) grow() {
	p.buf = make([]byte, min(p.rem, maxPackBytes))
	p.off = 0
}

func (p *stringPacker) next(b []byte) string {
	n := len(b)
	if n <= 1 || n > maxPackElem {
		return string(b)
	}
	if n > len(p.buf)-p.off {
		p.grow()
	}
	copy(p.buf[p.off:], b)
	s := ss(p.buf[p.off : p.off+n])
	p.off += n
	p.rem -= n
	return s
}

func (p *stringPacker) nextSimple(b []byte) string {
	if s, ok := constSimpleString(b); ok {
		return s
	}
	return p.next(b)
}

func (p *stringPacker) nextReply(r *Reply) string {
	if r.t == ReplyBulkString {
		return p.next(r.b)
	}
	return p.nextSimple(r.b)
}

// bytesPacker packs copied byte slices into <= maxPackBytes buffers with cap==len
// per slice so appending to one element cannot overwrite its neighbor.
type bytesPacker struct {
	buf []byte
	off int
	rem int
}

func (p *bytesPacker) next(b []byte) []byte {
	n := len(b)
	if n == 0 {
		return emptyBytes
	}
	if n > maxPackElem {
		c := make([]byte, n)
		copy(c, b)
		return c
	}
	if n > len(p.buf)-p.off {
		p.buf = make([]byte, min(p.rem, maxPackBytes))
		p.off = 0
	}
	dst := p.buf[p.off : p.off+n : p.off+n]
	copy(dst, b)
	p.off += n
	p.rem -= n
	return dst
}

// BytesSlice returns r as a [][]byte. Array reads the elements in place.
func (r *Reply) BytesSlice() ([][]byte, error) {
	aa, err := r.Array()
	if err != nil {
		return nil, err
	}
	var bp bytesPacker
	for i := range aa {
		if aa[i].t == ReplyNil {
			continue
		}
		b, err := aa[i].RawBytes()
		if err != nil {
			return nil, r.firstError(err)
		}
		if len(b) > 0 && len(b) <= maxPackElem {
			bp.rem += len(b)
		}
	}
	ret := make([][]byte, len(aa))
	for i := range aa {
		if aa[i].t == ReplyNil {
			continue
		}
		ret[i] = bp.next(aa[i].b)
	}
	return ret, nil
}

// Strings returns r as a []string. Array reads the elements in place.
func (r *Reply) Strings() ([]string, error) {
	v, err := r.appendStrings(nil, errStringsNil)
	if err != nil {
		return nil, r.firstError(err)
	}
	return v, nil
}

// appendStrings is Strings into dst, with nilErr for a nil element.
func (r *Reply) appendStrings(dst []string, nilErr error) ([]string, error) {
	aa, err := r.Array()
	if err != nil {
		return nil, err
	}
	var sp stringPacker
	hasNil := false
	for i := range aa {
		if aa[i].t == ReplyNil {
			hasNil = true
			continue
		}
		if _, err := aa[i].RawBytes(); err != nil {
			return nil, err
		}
		if !hasNil {
			sp.add(&aa[i])
		}
	}
	if hasNil {
		return nil, nilErr
	}
	if len(aa) == 0 {
		if dst == nil {
			return []string{}, nil
		}
		return dst[:0], nil
	}
	if cap(dst) < len(aa) {
		dst = make([]string, len(aa))
	} else {
		dst = dst[:len(aa)]
	}
	for i := range aa {
		dst[i] = sp.nextReply(&aa[i])
	}
	return dst, nil
}

func parseSlice[T any](r *Reply, fn func(*Reply) (T, error), nilErr error) ([]T, error) {
	aa, err := r.Array()
	if err != nil {
		return nil, err
	}
	ret := make([]T, len(aa))
	hasNil := false
	for i := range aa {
		if aa[i].t == ReplyNil {
			hasNil = true
			continue
		}
		v, err := fn(&aa[i])
		if err != nil {
			return nil, r.firstError(elementMismatch(err))
		}
		ret[i] = v
	}
	if hasNil {
		return nil, r.firstError(nilErr)
	}
	return ret, nil
}

func parseOptionalSlice[T any](r *Reply, fn func(*Reply) (T, error)) ([]Optional[T], error) {
	aa, err := r.Array()
	if err != nil {
		return nil, err
	}
	ret := make([]Optional[T], len(aa))
	for i := range aa {
		if aa[i].t == ReplyNil {
			continue
		}
		v, err := fn(&aa[i])
		if err != nil {
			return nil, r.firstError(elementMismatch(err))
		}
		ret[i] = Optional[T]{Value: v, Valid: true}
	}
	return ret, nil
}

// elementMismatch drops a scalar getter or single-value Scan hint when err
// came from an element of an array, map, or scan page reply, where that
// scalar call would fail on the outer array.
//
//go:noinline
func elementMismatch(err error) error {
	e, ok := err.(*detailError)
	if !ok || e.base != ErrTypeMismatch {
		return err
	}
	if i := strings.Index(e.detail, ": use "); i >= 0 {
		return typeMismatch(e.detail[:i])
	}
	if i := strings.Index(e.detail, ": Scan into "); i >= 0 {
		return typeMismatch(e.detail[:i])
	}
	return err
}

func oddPairsError(aa []Reply) error {
	for i := range aa {
		if aa[i].t != ReplySimpleString && aa[i].t != ReplyBulkString {
			return errOddPairsPlain
		}
	}
	return errOddPairs
}

func (r *Reply) optionalStrings() ([]Optional[string], error) {
	aa, err := r.Array()
	if err != nil {
		return nil, err
	}
	var sp stringPacker
	for i := range aa {
		if aa[i].t == ReplyNil {
			continue
		}
		if _, err := aa[i].RawBytes(); err != nil {
			return nil, err
		}
		sp.add(&aa[i])
	}
	ret := make([]Optional[string], len(aa))
	for i := range aa {
		if aa[i].t == ReplyNil {
			continue
		}
		ret[i] = Optional[string]{Value: sp.nextReply(&aa[i]), Valid: true}
	}
	return ret, nil
}

func (r *Reply) optionalBytesSlice() ([]Optional[[]byte], error) {
	aa, err := r.Array()
	if err != nil {
		return nil, err
	}
	var bp bytesPacker
	for i := range aa {
		if aa[i].t == ReplyNil {
			continue
		}
		b, err := aa[i].RawBytes()
		if err != nil {
			return nil, err
		}
		if len(b) > 0 && len(b) <= maxPackElem {
			bp.rem += len(b)
		}
	}
	ret := make([]Optional[[]byte], len(aa))
	for i := range aa {
		if aa[i].t == ReplyNil {
			continue
		}
		ret[i] = Optional[[]byte]{Value: bp.next(aa[i].b), Valid: true}
	}
	return ret, nil
}

// Ints returns the elements of an array parsed with Int.
func (r *Reply) Ints() ([]int, error) {
	return parseSlice(r, (*Reply).Int, errIntsNil)
}

// Int64s returns the elements of an array parsed with Int64.
func (r *Reply) Int64s() ([]int64, error) {
	return parseSlice(r, (*Reply).Int64, errIntsNil)
}

// Uint64s returns the elements of an array parsed with Uint64.
func (r *Reply) Uint64s() ([]uint64, error) {
	return parseSlice(r, (*Reply).Uint64, errUintsNil)
}

// Float64s returns the elements of an array parsed with Float64.
func (r *Reply) Float64s() ([]float64, error) {
	return parseSlice(r, (*Reply).Float64, errFloatsNil)
}

// Bools returns the elements of an array parsed with Bool.
func (r *Reply) Bools() ([]bool, error) {
	return parseSlice(r, (*Reply).Bool, errBoolsNil)
}

// StringMap returns r as a map[string]string.
func (r *Reply) StringMap() (map[string]string, error) {
	v, err := r.stringMap()
	if err != nil {
		return nil, r.firstError(err)
	}
	return v, nil
}

func (r *Reply) stringMap() (map[string]string, error) {
	aa, err := r.Array()
	if err != nil {
		return nil, err
	}
	if len(aa)%2 != 0 {
		return nil, oddPairsError(aa)
	}
	var sp stringPacker
	for i := range aa {
		if aa[i].t == ReplyNil {
			return nil, errPairsNil
		}
		if _, err := aa[i].RawBytes(); err != nil {
			return nil, err
		}
		sp.add(&aa[i])
	}
	m := make(map[string]string, len(aa)/2)
	for i := 0; i < len(aa); i += 2 {
		m[sp.nextReply(&aa[i])] = sp.nextReply(&aa[i+1])
	}
	if len(m) != len(aa)/2 {
		return nil, errFieldTwice
	}
	return m, nil
}

// errFieldTwice is the error of a map of a reply that has a field twice, as
// an entry of a stream can: the map would keep one of its values.
var (
	errFieldTwice       = typeMismatch("expected an array of pairs, got one with a field twice, which a map does not hold: Scan into a *[]FieldValue")
	errNumberFieldTwice = typeMismatch("expected an array of pairs, got one with a field twice, which a map does not hold")
)

// Int64Map returns a flat field/value array reply as a map[string]int64. A
// field that comes twice is ErrTypeMismatch.
func (r *Reply) Int64Map() (map[string]int64, error) {
	v, err := r.int64Map()
	if err != nil {
		return nil, r.firstError(err)
	}
	return v, nil
}

func (r *Reply) int64Map() (map[string]int64, error) {
	aa, err := r.Array()
	if err != nil {
		return nil, err
	}
	if len(aa)%2 != 0 {
		return nil, oddPairsError(aa)
	}
	var sp stringPacker
	for i := 0; i < len(aa); i += 2 {
		if err := stringElement(&aa[i]); err != nil {
			return nil, err
		}
		if err := numberElement(&aa[i+1], "an integer"); err != nil {
			return nil, err
		}
		sp.add(&aa[i])
	}
	m := make(map[string]int64, len(aa)/2)
	for i := 0; i < len(aa); i += 2 {
		v, err := aa[i+1].Int64()
		if err != nil {
			return nil, elementMismatch(err)
		}
		m[sp.nextReply(&aa[i])] = v
	}
	if len(m) != len(aa)/2 {
		return nil, errNumberFieldTwice
	}
	return m, nil
}

// Float64Map returns a flat field/value array reply as a map[string]float64.
// A field that comes twice is ErrTypeMismatch.
// Scan into a []ZMember keeps the order of the reply, as ZRANGE WITHSCORES
// needs, and builds no map.
func (r *Reply) Float64Map() (map[string]float64, error) {
	v, err := r.float64Map()
	if err != nil {
		return nil, r.firstError(err)
	}
	return v, nil
}

func (r *Reply) float64Map() (map[string]float64, error) {
	aa, err := r.Array()
	if err != nil {
		return nil, err
	}
	if len(aa)%2 != 0 {
		return nil, oddPairsError(aa)
	}
	var sp stringPacker
	for i := 0; i < len(aa); i += 2 {
		if err := stringElement(&aa[i]); err != nil {
			return nil, err
		}
		if err := numberElement(&aa[i+1], "a float"); err != nil {
			return nil, err
		}
		sp.add(&aa[i])
	}
	m := make(map[string]float64, len(aa)/2)
	for i := 0; i < len(aa); i += 2 {
		v, err := aa[i+1].Float64()
		if err != nil {
			return nil, elementMismatch(err)
		}
		m[sp.nextReply(&aa[i])] = v
	}
	if len(m) != len(aa)/2 {
		return nil, errNumberFieldTwice
	}
	return m, nil
}

// stringElement returns the error of an element r of a pair array that is no
// string, or nil.
func stringElement(r *Reply) error {
	switch r.t {
	case ReplySimpleString, ReplyBulkString:
		return nil
	case ReplyNil:
		return errPairsNil
	}
	return r.mismatch("a string")
}

// numberElement returns the error of an element r of a pair array that is no
// number, which want names, or nil if it may be one.
func numberElement(r *Reply, want string) error {
	switch r.t {
	case ReplyInteger, ReplySimpleString, ReplyBulkString:
		return nil
	case ReplyNil:
		return errPairsNil
	}
	return r.mismatch(want)
}

func (r *Reply) scanResult() (uint64, []string, error) {
	return r.scanResultInto(nil)
}

func (r *Reply) scanResultInto(dst []string) (uint64, []string, error) {
	aa, err := r.Array()
	if err != nil {
		return 0, nil, err
	}
	if len(aa) != 2 {
		return 0, nil, r.firstError(errScanPage)
	}
	cursor, err := aa[0].Uint64()
	if err != nil {
		return 0, nil, r.firstError(elementMismatch(err))
	}
	items, err := aa[1].appendStrings(dst, errScanPageNil)
	if err != nil {
		return 0, nil, r.firstError(err)
	}
	return cursor, items, nil
}

func (r *Reply) scanHScanInto(dst []FieldValue) (uint64, []FieldValue, error) {
	aa, err := r.Array()
	if err != nil {
		return 0, nil, err
	}
	if len(aa) != 2 {
		return 0, nil, r.firstError(errScanPage)
	}
	cursor, err := aa[0].Uint64()
	if err != nil {
		return 0, nil, r.firstError(elementMismatch(err))
	}
	items, err := aa[1].fieldValuesInto(dst)
	if err != nil {
		return 0, nil, r.firstError(err)
	}
	return cursor, items, nil
}

// fieldValuesInto unpacks a flat field/value array reply into dst, reusing
// its capacity. A nil element is ErrTypeMismatch.
func (r *Reply) fieldValuesInto(dst []FieldValue) ([]FieldValue, error) {
	elems, err := r.Array()
	if err != nil {
		return nil, err
	}
	if len(elems)%2 != 0 {
		return nil, oddPairsError(elems)
	}
	var sp stringPacker
	for i := range elems {
		if elems[i].t == ReplyNil {
			return nil, errPairsNil
		}
		if _, err := elems[i].RawBytes(); err != nil {
			return nil, err
		}
		sp.add(&elems[i])
	}
	n := len(elems) / 2
	if n == 0 {
		return dst[:0], nil
	}
	if cap(dst) < n {
		dst = make([]FieldValue, n)
	} else {
		dst = dst[:n]
	}
	for i := range n {
		dst[i] = FieldValue{Field: sp.nextReply(&elems[2*i]), Value: sp.nextReply(&elems[2*i+1])}
	}
	return dst, nil
}

func (r *Reply) scanZScanInto(dst []ZMember) (uint64, []ZMember, error) {
	aa, err := r.Array()
	if err != nil {
		return 0, nil, err
	}
	if len(aa) != 2 {
		return 0, nil, r.firstError(errScanPage)
	}
	cursor, err := aa[0].Uint64()
	if err != nil {
		return 0, nil, r.firstError(elementMismatch(err))
	}
	items, err := aa[1].zmembersInto(dst)
	if err != nil {
		return 0, nil, r.firstError(err)
	}
	return cursor, items, nil
}

// zmembersInto unpacks a flat member/score array reply into dst, reusing its
// capacity, or one with an array per member and score, as ZMPOP replies.
func (r *Reply) zmembersInto(dst []ZMember) ([]ZMember, error) {
	elems, err := r.Array()
	if err != nil {
		return nil, err
	}
	if len(elems) > 0 && elems[0].t == ReplyArray {
		return zmemberArraysInto(elems, dst)
	}
	if len(elems)%2 != 0 {
		return nil, oddPairsError(elems)
	}
	var sp stringPacker
	for i := 0; i < len(elems); i += 2 {
		if elems[i].t == ReplyNil {
			return nil, errPairsNil
		}
		if _, err := elems[i].RawBytes(); err != nil {
			return nil, err
		}
		if err := numberElement(&elems[i+1], "a float"); err != nil {
			return nil, err
		}
		sp.add(&elems[i])
	}
	n := len(elems) / 2
	if n == 0 {
		return dst[:0], nil
	}
	if cap(dst) < n {
		dst = make([]ZMember, n)
	} else {
		dst = dst[:n]
	}
	for i := range n {
		score, err := elems[2*i+1].Float64()
		if err != nil {
			return nil, elementMismatch(err)
		}
		dst[i] = ZMember{Member: sp.nextReply(&elems[2*i]), Score: score}
	}
	return dst, nil
}

func zmemberArraysInto(elems []Reply, dst []ZMember) ([]ZMember, error) {
	var sp stringPacker
	for i := range elems {
		if elems[i].t == ReplyNil {
			return nil, errPairsNil
		}
		pair, err := elems[i].Array()
		if err != nil {
			return nil, err
		}
		if len(pair) != 2 {
			return nil, errPair
		}
		if pair[0].t == ReplyNil {
			return nil, errPairsNil
		}
		if _, err := pair[0].RawBytes(); err != nil {
			return nil, err
		}
		if err := numberElement(&pair[1], "a float"); err != nil {
			return nil, err
		}
		sp.add(&pair[0])
	}
	if cap(dst) < len(elems) {
		dst = make([]ZMember, len(elems))
	} else {
		dst = dst[:len(elems)]
	}
	for i := range elems {
		pair := elems[i].array
		score, err := pair[1].Float64()
		if err != nil {
			return nil, elementMismatch(err)
		}
		dst[i] = ZMember{Member: sp.nextReply(&pair[0]), Score: score}
	}
	return dst, nil
}

func isCollectionDest(dst any) bool {
	switch dst.(type) {
	case *[]string, *[][]byte, *[]int, *[]int64, *[]uint64, *[]float64, *[]bool,
		*[]Optional[string], *[]Optional[[]byte], *[]Optional[int],
		*[]Optional[int64], *[]Optional[uint64], *[]Optional[float64], *[]Optional[bool],
		*map[string]string, *map[string]int64, *map[string]float64,
		*[]FieldValue, *[]ZMember:
		return true
	}
	return false
}

func isOptionalScalarDest(dst any) bool {
	switch dst.(type) {
	case *Optional[string], *Optional[[]byte], *Optional[int],
		*Optional[int64], *Optional[uint64], *Optional[float64], *Optional[bool]:
		return true
	}
	return false
}

// Scan unpacks r into dest, pointers to the variables to set, of these types:
//   - scalars: *string, *[]byte, *int, *int64, *uint64, *float64, *bool;
//   - *Optional[T], for each scalar T;
//   - slices: *[]string, *[][]byte, *[]int, *[]int64, *[]uint64, *[]float64,
//     *[]bool, and *[]Optional[T] for each scalar T;
//   - maps: *map[string]string, *map[string]int64, *map[string]float64, for a
//     flat field/value reply looked up by field;
//   - pairs: *[]FieldValue, *[]ZMember, for the same reply in its order, as a
//     sorted set needs; *[]ZMember also takes the member/score arrays of
//     ZMPOP;
//   - nil, untyped, to skip an element.
//
// With one slice, map, or pairs destination, Scan unpacks the whole array
// into it (SMEMBERS, HGETALL, MGET, ZRANGE WITHSCORES); a *[]byte is one
// value, and reuses the capacity of the slice it points to. Any other Scan is
// positional: dest[i] takes element i, and dest has one destination for each
// element, a reply that is no array being one (Scan(&key, &value) of BLPOP).
//
// A nil reply is ErrNil, but for one Optional destination, which it leaves
// not valid. A nil element fits:
//   - in a positional Scan, an Optional, as not valid, and a slice or map
//     destination, *[]byte included, as nil, which an empty one is not;
//   - in a whole array, only *[][]byte, as a nil []byte, and *[]Optional[T],
//     as one not valid.
//
// An empty dest, a destination of another type, or a nil pointer is
// ErrInvalidArgument. A reply that does not fit is ErrTypeMismatch, which
// names the destination.
// An error reply among the elements, a skipped one included, is returned in
// place of a mismatch.
func (r *Reply) Scan(dest ...any) error {
	if len(dest) == 0 {
		return errNoDest
	}
	switch r.t {
	case ReplyError:
		if err := checkDest(dest); err != nil {
			return err
		}
		return RedisError(r.b)
	case ReplyNil:
		if len(dest) == 1 && isOptionalScalarDest(dest[0]) {
			return r.scanInto(dest[0])
		}
		if err := checkDest(dest); err != nil {
			return err
		}
		return ErrNil
	case ReplyArray:
		if len(dest) == 1 && isCollectionDest(dest[0]) {
			return r.scanInto(dest[0])
		}
		return r.scanElements(dest)
	case typeUnset:
		if err := checkDest(dest); err != nil {
			return err
		}
		return r.mismatch("a reply")
	}
	if len(dest) != 1 {
		if err := checkDest(dest); err != nil {
			return err
		}
		return countError(len(dest), r)
	}
	return r.scanInto(dest[0])
}

// ScanElements is Scan of an array reply that is positional with one slice
// or map destination too: element i into dest[i], for each element, as
// Tx.ExecScan unpacks the reply of EXEC. An empty dest fits an empty array.
func (r *Reply) ScanElements(dest ...any) error {
	switch r.t {
	case ReplyError:
		if err := checkDest(dest); err != nil {
			return err
		}
		return RedisError(r.b)
	case ReplyNil:
		if err := checkDest(dest); err != nil {
			return err
		}
		return ErrNil
	case ReplyArray:
		return r.scanElements(dest)
	default:
		if err := checkDest(dest); err != nil {
			return err
		}
		return r.mismatch("an array")
	}
}

func checkScanDest(dest []any) error {
	if len(dest) == 0 {
		return errNoDest
	}
	return checkDest(dest)
}

// checkDest returns the refusal of the first of dest that Scan cannot fill
// whatever the reply: of a type it does not take, or a nil pointer.
// It checks the plain types itself, for a call of destCheck per destination
// costs Scan about 1.5ns each.
func checkDest(dest []any) error {
	for i, dst := range dest {
		isNil := false
		switch d := dst.(type) {
		case nil: // which skips a reply
		case *string:
			isNil = d == nil
		case *[]byte:
			isNil = d == nil
		case *int:
			isNil = d == nil
		case *int64:
			isNil = d == nil
		case *uint64:
			isNil = d == nil
		case *float64:
			isNil = d == nil
		case *bool:
			isNil = d == nil
		default:
			if err := destCheck(dst); err != nil {
				return destError(elementMismatch(err), i, dst)
			}
		}
		if isNil {
			return destError(errNilDest, i, dst)
		}
	}
	return nil
}

// destCheck returns errBadDest if Scan does not take dst, which may be nil,
// errNilDest if it is a nil pointer, or nil.
func destCheck(dst any) error {
	isNil := false
	switch d := dst.(type) {
	case nil: // which skips a reply
	case *string:
		isNil = d == nil
	case *[]byte:
		isNil = d == nil
	case *int:
		isNil = d == nil
	case *int64:
		isNil = d == nil
	case *uint64:
		isNil = d == nil
	case *float64:
		isNil = d == nil
	case *bool:
		isNil = d == nil
	default:
		if !isOptionalScalarDest(dst) && !isCollectionDest(dst) {
			return errBadDest
		}
		isNil = reflect.ValueOf(dst).IsNil()
	}
	if isNil {
		return errNilDest
	}
	return nil
}

func (r *Reply) scanElements(dest []any) error {
	if len(dest) != len(r.array) {
		if err := checkDest(dest); err != nil {
			return err
		}
		return r.firstError(countError(len(dest), r))
	}
	var sp stringPacker
	if len(dest) >= 2 {
		strCount := 0
		for i, dst := range dest {
			var want bool
			switch d := dst.(type) {
			case *string:
				want = d != nil
			case *Optional[string]:
				want = d != nil
			}
			if want {
				elem := &r.array[i]
				if elem.t == ReplyBulkString || elem.t == ReplySimpleString {
					prev := sp.rem
					sp.add(elem)
					if sp.rem != prev {
						strCount++
					}
				}
			}
		}
		if strCount < 2 {
			sp.rem = 0
		}
	}
	for i, dst := range dest {
		if err := scanValue(&r.array[i], dst, &sp); err != nil {
			if err != errNilDest && err != errBadDest {
				if usage := checkDest(dest[i+1:]); usage != nil {
					return scanElementsRefusal(dest) // a refusal comes first
				}
				if e := firstReplyError(r.array[i:]); e != nil {
					return e // which those before i did not hold
				}
			}
			return destError(elementMismatch(err), i, dst)
		}
	}
	return nil
}

// scanElementsRefusal is the refusal of dest, which has one.
//
//go:noinline
func scanElementsRefusal(dest []any) error { return checkDest(dest) }

// scanInto scans all of r into dst, the only destination.
func (r *Reply) scanInto(dst any) error {
	if err := scanValue(r, dst, nil); err != nil {
		if err != errNilDest && err != errBadDest {
			err = r.firstError(err)
		}
		return destError(err, 0, dst)
	}
	return nil
}

// firstError returns the first error reply in r, at any depth, in place of
// err, which reading r failed with: no error reply is lost to a mismatch.
//
//go:noinline
func (r *Reply) firstError(err error) error {
	if e := r.errIn(); e != nil {
		return e
	}
	return err
}

func copyBytesInto(dst *[]byte, b []byte) {
	if len(b) == 0 {
		if *dst == nil {
			*dst = emptyBytes
		} else {
			*dst = (*dst)[:0]
		}
		return
	}
	if cap(*dst) >= len(b) {
		*dst = (*dst)[:len(b)]
		copy(*dst, b)
	} else {
		*dst = append([]byte(nil), b...)
	}
}

// scanValue scans r, the whole reply or an element of it, into dst.
func scanValue(r *Reply, dst any, sp *stringPacker) error {
	if dst == nil {
		return r.errIn() // of a reply that is skipped
	}
	if r.t == ReplyNil {
		return scanNil(dst)
	}
	switch d := dst.(type) {
	case *string:
		if d == nil {
			return errNilDest
		}
		if sp != nil && sp.rem > 0 && (r.t == ReplyBulkString || r.t == ReplySimpleString) {
			*d = sp.nextReply(r)
			return nil
		}
		v, err := r.String()
		if err != nil {
			return err
		}
		*d = v
	case *[]byte:
		if d == nil {
			return errNilDest
		}
		b, err := r.RawBytes()
		if err != nil {
			return err
		}
		copyBytesInto(d, b)
	case *int:
		if d == nil {
			return errNilDest
		}
		v, err := r.Int()
		if err != nil {
			return err
		}
		*d = v
	case *int64:
		if d == nil {
			return errNilDest
		}
		v, err := r.Int64()
		if err != nil {
			return err
		}
		*d = v
	case *uint64:
		if d == nil {
			return errNilDest
		}
		v, err := r.Uint64()
		if err != nil {
			return err
		}
		*d = v
	case *float64:
		if d == nil {
			return errNilDest
		}
		v, err := r.Float64()
		if err != nil {
			return err
		}
		*d = v
	case *bool:
		if d == nil {
			return errNilDest
		}
		v, err := r.Bool()
		if err != nil {
			return err
		}
		*d = v
	case *Optional[string]:
		if d == nil {
			return errNilDest
		}
		if sp != nil && sp.rem > 0 && (r.t == ReplyBulkString || r.t == ReplySimpleString) {
			*d = Optional[string]{Value: sp.nextReply(r), Valid: true}
			return nil
		}
		v, err := r.String()
		if err != nil {
			return err
		}
		*d = Optional[string]{Value: v, Valid: true}
	case *Optional[[]byte]:
		if d == nil {
			return errNilDest
		}
		b, err := r.RawBytes()
		if err != nil {
			return err
		}
		copyBytesInto(&d.Value, b)
		d.Valid = true
	case *Optional[int]:
		if d == nil {
			return errNilDest
		}
		v, err := r.Int()
		if err != nil {
			return err
		}
		*d = Optional[int]{Value: v, Valid: true}
	case *Optional[int64]:
		if d == nil {
			return errNilDest
		}
		v, err := r.Int64()
		if err != nil {
			return err
		}
		*d = Optional[int64]{Value: v, Valid: true}
	case *Optional[uint64]:
		if d == nil {
			return errNilDest
		}
		v, err := r.Uint64()
		if err != nil {
			return err
		}
		*d = Optional[uint64]{Value: v, Valid: true}
	case *Optional[float64]:
		if d == nil {
			return errNilDest
		}
		v, err := r.Float64()
		if err != nil {
			return err
		}
		*d = Optional[float64]{Value: v, Valid: true}
	case *Optional[bool]:
		if d == nil {
			return errNilDest
		}
		v, err := r.Bool()
		if err != nil {
			return err
		}
		*d = Optional[bool]{Value: v, Valid: true}
	case *[]string:
		if d == nil {
			return errNilDest
		}
		v, err := r.appendStrings(nil, errScanStrNil)
		if err != nil {
			return err
		}
		*d = v
	case *[][]byte:
		if d == nil {
			return errNilDest
		}
		bb, err := r.BytesSlice()
		if err != nil {
			return err
		}
		*d = bb
	case *[]int:
		if d == nil {
			return errNilDest
		}
		v, err := r.Ints()
		if err != nil {
			return err
		}
		*d = v
	case *[]int64:
		if d == nil {
			return errNilDest
		}
		v, err := r.Int64s()
		if err != nil {
			return err
		}
		*d = v
	case *[]uint64:
		if d == nil {
			return errNilDest
		}
		v, err := r.Uint64s()
		if err != nil {
			return err
		}
		*d = v
	case *[]float64:
		if d == nil {
			return errNilDest
		}
		v, err := r.Float64s()
		if err != nil {
			return err
		}
		*d = v
	case *[]bool:
		if d == nil {
			return errNilDest
		}
		v, err := r.Bools()
		if err != nil {
			return err
		}
		*d = v
	case *[]Optional[string]:
		if d == nil {
			return errNilDest
		}
		v, err := r.optionalStrings()
		if err != nil {
			return err
		}
		*d = v
	case *[]Optional[[]byte]:
		if d == nil {
			return errNilDest
		}
		v, err := r.optionalBytesSlice()
		if err != nil {
			return err
		}
		*d = v
	case *[]Optional[int]:
		if d == nil {
			return errNilDest
		}
		v, err := parseOptionalSlice(r, (*Reply).Int)
		if err != nil {
			return err
		}
		*d = v
	case *[]Optional[int64]:
		if d == nil {
			return errNilDest
		}
		v, err := parseOptionalSlice(r, (*Reply).Int64)
		if err != nil {
			return err
		}
		*d = v
	case *[]Optional[uint64]:
		if d == nil {
			return errNilDest
		}
		v, err := parseOptionalSlice(r, (*Reply).Uint64)
		if err != nil {
			return err
		}
		*d = v
	case *[]Optional[float64]:
		if d == nil {
			return errNilDest
		}
		v, err := parseOptionalSlice(r, (*Reply).Float64)
		if err != nil {
			return err
		}
		*d = v
	case *[]Optional[bool]:
		if d == nil {
			return errNilDest
		}
		v, err := parseOptionalSlice(r, (*Reply).Bool)
		if err != nil {
			return err
		}
		*d = v
	case *map[string]string:
		if d == nil {
			return errNilDest
		}
		v, err := r.stringMap()
		if err != nil {
			return err
		}
		*d = v
	case *map[string]int64:
		if d == nil {
			return errNilDest
		}
		v, err := r.Int64Map()
		if err != nil {
			return err
		}
		*d = v
	case *map[string]float64:
		if d == nil {
			return errNilDest
		}
		v, err := r.Float64Map()
		if err != nil {
			return err
		}
		*d = v
	case *[]FieldValue:
		if d == nil {
			return errNilDest
		}
		v, err := r.fieldValuesInto(nil)
		if err != nil {
			return err
		}
		if v == nil {
			v = []FieldValue{}
		}
		*d = v
	case *[]ZMember:
		if d == nil {
			return errNilDest
		}
		v, err := r.zmembersInto(nil)
		if err != nil {
			return err
		}
		if v == nil {
			v = []ZMember{}
		}
		*d = v
	default:
		return errBadDest
	}
	return nil
}

// scanNil scans a nil reply into dst, which only Optional and a slice or map
// destination take: a nil element of an array, or the whole reply to one
// Optional destination.
func scanNil(dst any) error {
	if err := destCheck(dst); err != nil {
		return err
	}
	switch d := dst.(type) {
	case *[]byte:
		*d = nil
	case *Optional[[]byte]:
		d.Valid = false
		if d.Value != nil {
			d.Value = d.Value[:0]
		}
	case *Optional[string]:
		*d = Optional[string]{}
	case *Optional[int]:
		*d = Optional[int]{}
	case *Optional[int64]:
		*d = Optional[int64]{}
	case *Optional[uint64]:
		*d = Optional[uint64]{}
	case *Optional[float64]:
		*d = Optional[float64]{}
	case *Optional[bool]:
		*d = Optional[bool]{}
	default:
		if !isCollectionDest(dst) {
			return errGotNil
		}
		reflect.ValueOf(dst).Elem().SetZero() // nil, which an empty array is not
	}
	return nil
}

// release resets r for reuse, trimming oversized arrays so one large reply
// does not pin memory on Conn.
func (r *Reply) release() {
	r.wipe(true)
}

// wipe clears r, dropping arrays as described by release, and returns the
// number of elements retained across nested arrays.
func (r *Reply) wipe(trim bool) int {
	prev := r.t
	r.t = typeUnset
	r.b = nil // never reuse it, it aliases the read buffer
	r.i = 0
	if len(r.array) < int(r.hide) && prev != typeUnset {
		r.unhide(len(r.array))
	}
	nested := 0
	for i := range r.array {
		nested += r.array[i].wipe(true)
	}
	if nested > maxNested || trim && cap(r.array) > maxArrayPrealloc {
		r.array, r.hide = nil, 0
		return 0
	}
	r.array = r.array[:0]
	return cap(r.array) + nested
}

// unhide drops the nested arrays of elements from n on that are not reused by
// the current array reply.
func (r *Reply) unhide(n int) {
	if h := min(int(r.hide), cap(r.array)); h > n {
		hidden := r.array[n:h]
		for i := range hidden {
			hidden[i].array = nil
		}
	}
	r.hide = uint32(n)
}
