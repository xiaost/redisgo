package redisgo

import (
	"math"
	"reflect"
	"strconv"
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

// errGot is the ErrTypeMismatch of each reply type, for a typed getter that
// got a reply of another type than it reads.
var errGot = func() (errs [len(replyNoun)]error) {
	for t, noun := range replyNoun {
		errs[t] = typeMismatch("got " + noun)
	}
	return errs
}()

// ReplyType identifies the RESP type of a Reply.
type ReplyType uint8

const (
	typeUnset ReplyType = iota
	// ReplyNil represents a RESP null bulk string ($-1) or null array (*-1).
	ReplyNil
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

// Optional represents a nullable Redis value for Scan and ScanElements
// destinations, with no pointer per value. Valid is false when Redis replied
// nil.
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

// Reply represents a parsed RESP reply passed to WithReply, RecvReply, or
// Tx.ExecReply callbacks. A Reply is reused once its callback returns; do not
// retain *Reply or slices returned by RawBytes and Array beyond the callback.
// The other getters return copies that are safe to retain.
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
// such as GET of a missing key, BLPOP on timeout, or EXEC of an aborted transaction.
func (r *Reply) IsNil() bool {
	return r.t == ReplyNil
}

// IsOK reports whether Redis replied "+OK".
func (r *Reply) IsOK() bool {
	return r.t == ReplySimpleString && len(r.b) == 2 && r.b[0] == 'O' && r.b[1] == 'K'
}

// OK reports whether Redis replied "+OK" (true) or nil (false).
func (r *Reply) OK() (bool, error) {
	if r.IsOK() {
		return true, nil
	}
	switch r.t {
	case ReplyNil:
		return false, nil
	case ReplySimpleString:
		return false, typeMismatch("got " + replyNoun[r.t] + " " + strconv.Quote(string(r.b)))
	}
	return false, r.mismatch()
}

// Err returns RedisError if r is a RESP error reply, or nil otherwise.
// Use IsNil to check for nil replies.
func (r *Reply) Err() error {
	if r.t == ReplyError {
		return RedisError(r.b)
	}
	return nil
}

// mismatch returns the error of a typed getter called on a reply of another type.
func (r *Reply) mismatch() error {
	switch r.t {
	case ReplyError:
		return RedisError(r.b)
	case ReplyNil:
		return ErrNil
	}
	return errGot[r.t]
}

// RawBytes returns a zero-copy view of a simple or bulk string aliasing the
// connection read buffer. The returned slice is only valid until the enclosing
// WithReply, RecvReply, or ExecReply callback returns and must not be mutated
// or retained beyond that scope: String and Bytes return a copy the caller
// owns.
func (r *Reply) RawBytes() ([]byte, error) {
	if r.t != ReplySimpleString && r.t != ReplyBulkString {
		return nil, r.mismatch()
	}
	return r.b, nil
}

// Bytes returns a copy of a simple or bulk string (1 alloc), safe to retain
// and mutate. RawBytes reads it in place if it is used only inside the
// callback, and AppendBytes copies it into the caller's buffer.
func (r *Reply) Bytes() ([]byte, error) {
	if r.t != ReplySimpleString && r.t != ReplyBulkString {
		return nil, r.mismatch()
	}
	if len(r.b) == 0 {
		return emptyBytes, nil
	}
	b := make([]byte, len(r.b))
	copy(b, r.b)
	return b, nil
}

// AppendBytes appends a copy of a simple or bulk string to dst, like Bytes
// but without allocating when dst has room, for a hot path that reuses dst.
func (r *Reply) AppendBytes(dst []byte) ([]byte, error) {
	if r.t != ReplySimpleString && r.t != ReplyBulkString {
		return dst, r.mismatch()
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

// String returns a copy of a simple or bulk string as a Go string (1 alloc),
// safe to retain. RawBytes reads it in place if it is used only inside the
// callback.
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
	return "", r.mismatch()
}

// Int64 returns the reply as an int64, accepting RESP integers as well as
// simple and bulk strings formatted as base-10 integers.
func (r *Reply) Int64() (int64, error) {
	switch r.t {
	case ReplyInteger:
		return r.i, nil
	case ReplySimpleString, ReplyBulkString:
		if n, err := parseInt(r.b); err == nil {
			return n, nil
		}
		// Copy on error so *strconv.NumError.Num never aliases the read buffer.
		return strconv.ParseInt(string(r.b), 10, 64)
	}
	return 0, r.mismatch()
}

// Int returns the reply as an int, accepting RESP integers as well as
// simple and bulk strings formatted as base-10 integers.
func (r *Reply) Int() (int, error) {
	n, err := r.Int64()
	if err != nil {
		return 0, err
	}
	if n < math.MinInt || n > math.MaxInt {
		return 0, &strconv.NumError{Func: "ParseInt", Num: strconv.FormatInt(n, 10), Err: strconv.ErrRange}
	}
	return int(n), nil
}

// Uint64 returns the reply as a uint64, accepting non-negative RESP integers
// as well as simple and bulk strings formatted as unsigned base-10 integers.
func (r *Reply) Uint64() (uint64, error) {
	switch r.t {
	case ReplyInteger:
		if r.i < 0 {
			return 0, &strconv.NumError{Func: "ParseUint", Num: strconv.FormatInt(r.i, 10), Err: strconv.ErrRange}
		}
		return uint64(r.i), nil
	case ReplySimpleString, ReplyBulkString:
		u, err := strconv.ParseUint(ss(r.b), 10, 64)
		if err != nil {
			return strconv.ParseUint(string(r.b), 10, 64)
		}
		return u, nil
	}
	return 0, r.mismatch()
}

// Float64 returns the reply as a float64, accepting RESP integers as well as
// simple and bulk strings parsed by strconv.ParseFloat.
func (r *Reply) Float64() (float64, error) {
	switch r.t {
	case ReplySimpleString, ReplyBulkString:
		f, err := strconv.ParseFloat(ss(r.b), 64)
		if err != nil {
			return strconv.ParseFloat(string(r.b), 64)
		}
		return f, nil
	case ReplyInteger:
		return float64(r.i), nil
	}
	return 0, r.mismatch()
}

// Bool returns the reply as a bool, accepting RESP integers (non-zero is true)
// as well as simple and bulk strings parsed by strconv.ParseBool.
func (r *Reply) Bool() (bool, error) {
	switch r.t {
	case ReplyInteger:
		return r.i != 0, nil
	case ReplySimpleString, ReplyBulkString:
		v, err := strconv.ParseBool(ss(r.b))
		if err != nil {
			return strconv.ParseBool(string(r.b))
		}
		return v, nil
	}
	return false, r.mismatch()
}

// Array returns the elements of a RESP array reply in place, without a copy.
// The returned slice is only valid until the enclosing callback returns:
// Strings, BytesSlice, and Scan return copies the caller owns.
func (r *Reply) Array() ([]Reply, error) {
	if r.t != ReplyArray {
		return nil, r.mismatch()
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

// BytesSlice returns copied byte slices for an array of strings, with nil for
// nil elements. Elements are safe to retain and mutate; Array reads them in
// place if they are used only inside the callback.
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
			return nil, err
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

// Strings returns copies of the elements of an array of strings, with "" for
// nil elements. They are safe to retain; Array reads the elements in place
// if they are used only inside the callback.
func (r *Reply) Strings() ([]string, error) {
	return r.appendStrings(nil)
}

func (r *Reply) appendStrings(dst []string) ([]string, error) {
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
		if aa[i].t == ReplyNil {
			dst[i] = ""
			continue
		}
		dst[i] = sp.nextReply(&aa[i])
	}
	return dst, nil
}

func parseSlice[T any](r *Reply, fn func(*Reply) (T, error)) ([]T, error) {
	aa, err := r.Array()
	if err != nil {
		return nil, err
	}
	ret := make([]T, len(aa))
	for i := range aa {
		v, err := fn(&aa[i])
		if err != nil {
			return nil, err
		}
		ret[i] = v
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
			return nil, err
		}
		ret[i] = Optional[T]{Value: v, Valid: true}
	}
	return ret, nil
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
	return parseSlice(r, (*Reply).Int)
}

// Int64s returns the elements of an array parsed with Int64.
func (r *Reply) Int64s() ([]int64, error) {
	return parseSlice(r, (*Reply).Int64)
}

// Uint64s returns the elements of an array parsed with Uint64.
func (r *Reply) Uint64s() ([]uint64, error) {
	return parseSlice(r, (*Reply).Uint64)
}

// Float64s returns the elements of an array parsed with Float64.
func (r *Reply) Float64s() ([]float64, error) {
	return parseSlice(r, (*Reply).Float64)
}

// Bools returns the elements of an array parsed with Bool.
func (r *Reply) Bools() ([]bool, error) {
	return parseSlice(r, (*Reply).Bool)
}

// StringMap returns a flat field/value array reply (such as HGETALL or
// CONFIG GET) as a map[string]string. Nil values become "". Scan into a
// []FieldValue keeps the order of the reply and builds no map.
func (r *Reply) StringMap() (map[string]string, error) {
	aa, err := r.Array()
	if err != nil {
		return nil, err
	}
	if len(aa)%2 != 0 {
		return nil, errOddPairs
	}
	var sp stringPacker
	for i := 0; i < len(aa); i += 2 {
		if _, err := aa[i].RawBytes(); err != nil {
			return nil, err
		}
		sp.add(&aa[i])
		if aa[i+1].t != ReplyNil {
			if _, err := aa[i+1].RawBytes(); err != nil {
				return nil, err
			}
			sp.add(&aa[i+1])
		}
	}
	m := make(map[string]string, len(aa)/2)
	for i := 0; i < len(aa); i += 2 {
		ks := sp.nextReply(&aa[i])
		var vs string
		if aa[i+1].t != ReplyNil {
			vs = sp.nextReply(&aa[i+1])
		}
		m[ks] = vs
	}
	return m, nil
}

// Int64Map returns a flat field/value array reply as a map[string]int64.
func (r *Reply) Int64Map() (map[string]int64, error) {
	aa, err := r.Array()
	if err != nil {
		return nil, err
	}
	if len(aa)%2 != 0 {
		return nil, errOddPairs
	}
	var sp stringPacker
	for i := 0; i < len(aa); i += 2 {
		if _, err := aa[i].RawBytes(); err != nil {
			return nil, err
		}
		vt := aa[i+1].t
		if vt != ReplyInteger && vt != ReplySimpleString && vt != ReplyBulkString {
			return nil, aa[i+1].mismatch()
		}
		sp.add(&aa[i])
	}
	m := make(map[string]int64, len(aa)/2)
	for i := 0; i < len(aa); i += 2 {
		v, err := aa[i+1].Int64()
		if err != nil {
			return nil, err
		}
		m[sp.nextReply(&aa[i])] = v
	}
	return m, nil
}

// Float64Map returns a flat field/value array reply as a map[string]float64.
// Scan into a []ZMember keeps the order of the reply, as ZRANGE WITHSCORES
// needs, and builds no map.
func (r *Reply) Float64Map() (map[string]float64, error) {
	aa, err := r.Array()
	if err != nil {
		return nil, err
	}
	if len(aa)%2 != 0 {
		return nil, errOddPairs
	}
	var sp stringPacker
	for i := 0; i < len(aa); i += 2 {
		if _, err := aa[i].RawBytes(); err != nil {
			return nil, err
		}
		vt := aa[i+1].t
		if vt != ReplyInteger && vt != ReplySimpleString && vt != ReplyBulkString {
			return nil, aa[i+1].mismatch()
		}
		sp.add(&aa[i])
	}
	m := make(map[string]float64, len(aa)/2)
	for i := 0; i < len(aa); i += 2 {
		v, err := aa[i+1].Float64()
		if err != nil {
			return nil, err
		}
		m[sp.nextReply(&aa[i])] = v
	}
	return m, nil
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
		return 0, nil, errScanPage
	}
	cursor, err := aa[0].Uint64()
	if err != nil {
		return 0, nil, err
	}
	items, err := aa[1].appendStrings(dst)
	if err != nil {
		return 0, nil, err
	}
	return cursor, items, nil
}

func (r *Reply) scanHScanInto(dst []FieldValue) (uint64, []FieldValue, error) {
	aa, err := r.Array()
	if err != nil {
		return 0, nil, err
	}
	if len(aa) != 2 {
		return 0, nil, errScanPage
	}
	cursor, err := aa[0].Uint64()
	if err != nil {
		return 0, nil, err
	}
	items, err := aa[1].fieldValuesInto(dst)
	if err != nil {
		return 0, nil, err
	}
	return cursor, items, nil
}

// fieldValuesInto unpacks a flat field/value array reply into dst, reusing
// its capacity. Nil values become "".
func (r *Reply) fieldValuesInto(dst []FieldValue) ([]FieldValue, error) {
	elems, err := r.Array()
	if err != nil {
		return nil, err
	}
	if len(elems)%2 != 0 {
		return nil, errOddPairs
	}
	var sp stringPacker
	for i := 0; i < len(elems); i += 2 {
		if _, err := elems[i].RawBytes(); err != nil {
			return nil, err
		}
		sp.add(&elems[i])
		if elems[i+1].t != ReplyNil {
			if _, err := elems[i+1].RawBytes(); err != nil {
				return nil, err
			}
			sp.add(&elems[i+1])
		}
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
		k := sp.nextReply(&elems[2*i])
		var v string
		if elems[2*i+1].t != ReplyNil {
			v = sp.nextReply(&elems[2*i+1])
		}
		dst[i] = FieldValue{Field: k, Value: v}
	}
	return dst, nil
}

func (r *Reply) scanZScanInto(dst []ZMember) (uint64, []ZMember, error) {
	aa, err := r.Array()
	if err != nil {
		return 0, nil, err
	}
	if len(aa) != 2 {
		return 0, nil, errScanPage
	}
	cursor, err := aa[0].Uint64()
	if err != nil {
		return 0, nil, err
	}
	items, err := aa[1].zmembersInto(dst)
	if err != nil {
		return 0, nil, err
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
		return nil, errOddPairs
	}
	var sp stringPacker
	for i := 0; i < len(elems); i += 2 {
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
		dst = make([]ZMember, n)
	} else {
		dst = dst[:n]
	}
	for i := range n {
		score, err := elems[2*i+1].Float64()
		if err != nil {
			return nil, err
		}
		dst[i] = ZMember{Member: sp.nextReply(&elems[2*i]), Score: score}
	}
	return dst, nil
}

func zmemberArraysInto(elems []Reply, dst []ZMember) ([]ZMember, error) {
	var sp stringPacker
	for i := range elems {
		pair, err := elems[i].Array()
		if err != nil {
			return nil, err
		}
		if len(pair) != 2 {
			return nil, errPair
		}
		if _, err := pair[0].RawBytes(); err != nil {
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
			return nil, err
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

// Scan unpacks a scalar or array reply into pointer destinations dest.
//
// Supported destination types are:
//   - Scalars: *string, *[]byte, *int, *int64, *uint64, *float64, *bool
//   - Optional scalars: *Optional[T] for each scalar T above
//   - Slices: *[]string, *[][]byte, *[]int, *[]int64, *[]uint64, *[]float64,
//     *[]bool, and *[]Optional[T] for each scalar T
//   - Maps: *map[string]string, *map[string]int64, *map[string]float64, for a
//     flat field/value reply looked up by field
//   - Pairs: *[]FieldValue, *[]ZMember, for the same reply in its order, which
//     a sorted set needs, without building a map; *[]ZMember also takes the
//     member/score arrays of ZMPOP
//   - nil: skips an array element (after checking for a server error)
//
// When r is an array and len(dest) == 1 with a slice or map destination, Scan
// unpacks r itself into that collection (ideal for SMEMBERS, HGETALL, MGET,
// SMISMEMBER, ZMSCORE). Otherwise array replies are unpacked positionally into
// dest[0..len(dest)-1] (for HMGET, MGET, BLPOP). Use ScanElements (or
// Tx.ExecScan) when unpacking an array of nested command replies such as EXEC.
// An error about a destination names it, and wraps the *strconv.NumError of
// a value that does not parse.
//
// A top-level nil reply sets Valid=false when len(dest) == 1 and dest[0] is an
// *Optional[T]; otherwise it returns ErrNil, if Scan can fill every dest: one
// of another type or a nil pointer is its error. In a positional unpack, dest may
// be shorter than the array. Omitted elements are checked for server errors
// just like explicit nil destinations. A nil element yields the zero value,
// or Valid=false for an Optional.
//
// Numeric and bool destinations, plain or Optional, do not allocate, and
// *[]byte reuses the destination's capacity.
func (r *Reply) Scan(dest ...any) error {
	switch r.t {
	case ReplyError:
		return RedisError(r.b)
	case ReplyNil:
		if len(dest) == 1 && isOptionalScalarDest(dest[0]) {
			return r.scanInto(dest[0], true)
		}
		if err := checkDest(dest); err != nil {
			return err
		}
		return ErrNil
	case typeUnset:
		return errGot[typeUnset]
	case ReplyArray:
		if len(dest) == 1 && isCollectionDest(dest[0]) {
			return r.scanInto(dest[0], false)
		}
		return r.scanElements(dest)
	}
	if len(dest) != 1 {
		if err := checkDest(dest); err != nil {
			return err
		}
		return typeMismatch(strconv.Itoa(len(dest)) + " destinations for " + replyNoun[r.t])
	}
	return r.scanInto(dest[0], false)
}

// ScanElements unpacks a RESP array reply strictly positionally into dest,
// matching element i to dest[i] even when len(dest) == 1 and dest[0] is a
// slice or map pointer (for example, unpacking a single-command EXEC reply).
// As with Scan, skipping or omitting elements does not hide server errors.
func (r *Reply) ScanElements(dest ...any) error {
	switch r.t {
	case ReplyError:
		return RedisError(r.b)
	case ReplyNil:
		if err := checkDest(dest); err != nil {
			return err
		}
		return ErrNil
	case ReplyArray:
		return r.scanElements(dest)
	default:
		return errGot[r.t]
	}
}

// checkDest returns the error of the first of dest that Scan cannot fill
// whatever the reply: of a type it does not take, or a nil pointer. Scan
// returns it for a nil reply too, which fills none of them.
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
			if !isOptionalScalarDest(dst) && !isCollectionDest(dst) {
				return destError(ErrInvalidArgType, i, dst)
			}
			isNil = reflect.ValueOf(dst).IsNil()
		}
		if isNil {
			return destError(errNilDest, i, dst)
		}
	}
	return nil
}

func (r *Reply) scanElements(dest []any) error {
	if len(dest) > len(r.array) {
		if err := checkDest(dest); err != nil {
			return err
		}
		return typeMismatch(strconv.Itoa(len(dest)) + " destinations for an array of length " + strconv.Itoa(len(r.array)))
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
		if err := scanValue(&r.array[i], dst, true, &sp); err != nil {
			return destError(err, i, dst)
		}
	}
	if len(dest) < len(r.array) {
		return firstReplyError(r.array[len(dest):])
	}
	return nil
}

// scanInto scans all of r into dst, the only destination.
func (r *Reply) scanInto(dst any, allowNil bool) error {
	if err := scanValue(r, dst, allowNil, nil); err != nil {
		return destError(err, 0, dst)
	}
	return nil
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

func scanValue(r *Reply, dst any, allowNil bool, sp *stringPacker) error {
	if dst == nil {
		return r.errIn() // of a reply that is skipped
	}
	isNil := allowNil && r.t == ReplyNil
	switch d := dst.(type) {
	case *string:
		if d == nil {
			return errNilDest
		}
		if isNil {
			*d = ""
			return nil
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
		if isNil {
			*d = nil
			return nil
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
		if isNil {
			*d = 0
			return nil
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
		if isNil {
			*d = 0
			return nil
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
		if isNil {
			*d = 0
			return nil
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
		if isNil {
			*d = 0
			return nil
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
		if isNil {
			*d = false
			return nil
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
		if isNil {
			*d = Optional[string]{}
			return nil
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
		if isNil {
			d.Valid = false
			if d.Value != nil {
				d.Value = d.Value[:0]
			}
			return nil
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
		if isNil {
			*d = Optional[int]{}
			return nil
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
		if isNil {
			*d = Optional[int64]{}
			return nil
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
		if isNil {
			*d = Optional[uint64]{}
			return nil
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
		if isNil {
			*d = Optional[float64]{}
			return nil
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
		if isNil {
			*d = Optional[bool]{}
			return nil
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
		if isNil {
			*d = nil
			return nil
		}
		v, err := r.Strings()
		if err != nil {
			return err
		}
		*d = v
	case *[][]byte:
		if d == nil {
			return errNilDest
		}
		if isNil {
			*d = nil
			return nil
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
		if isNil {
			*d = nil
			return nil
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
		if isNil {
			*d = nil
			return nil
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
		if isNil {
			*d = nil
			return nil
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
		if isNil {
			*d = nil
			return nil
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
		if isNil {
			*d = nil
			return nil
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
		if isNil {
			*d = nil
			return nil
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
		if isNil {
			*d = nil
			return nil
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
		if isNil {
			*d = nil
			return nil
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
		if isNil {
			*d = nil
			return nil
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
		if isNil {
			*d = nil
			return nil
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
		if isNil {
			*d = nil
			return nil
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
		if isNil {
			*d = nil
			return nil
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
		if isNil {
			*d = nil
			return nil
		}
		v, err := r.StringMap()
		if err != nil {
			return err
		}
		*d = v
	case *map[string]int64:
		if d == nil {
			return errNilDest
		}
		if isNil {
			*d = nil
			return nil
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
		if isNil {
			*d = nil
			return nil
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
		if isNil {
			*d = nil
			return nil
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
		if isNil {
			*d = nil
			return nil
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
		return ErrInvalidArgType
	}
	return nil
}

// release resets r for reuse, trimming oversized arrays so one large reply
// does not pin memory on Conn.
func (r *Reply) release() {
	r.reset(true)
}

// reset clears r, dropping arrays as described by release, and returns the
// number of elements retained across nested arrays.
func (r *Reply) reset(trim bool) int {
	prev := r.t
	r.t = typeUnset
	r.b = nil // never reuse it, it aliases the read buffer
	r.i = 0
	if len(r.array) < int(r.hide) && prev != typeUnset {
		r.unhide(len(r.array))
	}
	nested := 0
	for i := range r.array {
		nested += r.array[i].reset(true)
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
