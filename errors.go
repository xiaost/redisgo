package redisgo

import (
	"errors"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrNil is returned for a nil reply, as to GET of a missing key, where
	// the result cannot say nil. A write can succeed with one: SET with GET
	// replies nil where there was no old value.
	ErrNil = errors.New("redisgo: nil")
	// ErrClosed is returned by a call on a closed Client, Conn, or
	// Subscription, on a nil or zero one, and on a zero Pipeline or Tx, or
	// one kept past its callback.
	ErrClosed = errors.New("redisgo: closed")
	// ErrProtocol is returned, and the connection closed, for a reply that is
	// no RESP2 or exceeds a bound (512MB per bulk string or line, 512M elements
	// per array, 64 levels of array nesting), or that a command this package
	// sends of its own does not await: of a handshake, Tx, Watch, Subscribe,
	// Monitor, LoadScript, or an iterator; and for a push that a Subscription
	// does not await. An error reply to such a command is a RedisError.
	ErrProtocol = errors.New("redisgo: protocol error")
	// ErrTypeMismatch is returned, after the command ran, for a reply that
	// the getter or the Scan destinations do not take: one of another RESP
	// type or shape, a string that does not parse as Redis writes the number
	// or bool asked for, a value that the type asked does not hold exactly,
	// a field that comes twice for a map, another count of elements than
	// destinations, or a nil element where none fits. The error says what
	// was expected and what came, never the value, and what to use where one
	// getter or destination takes the reply.
	ErrTypeMismatch = errors.New("redisgo: type mismatch")
	// ErrInvalidArgument is returned for what the caller passed that cannot
	// be used: a context, net.Conn, command, argument, Scan destination,
	// callback, Script, option, address, or URL. It is returned before the call
	// writes or reads anything, whatever the state of the connection and of ctx:
	// by a method of Client that runs one command, with or without a server; in
	// a callback, when the callback runs. The error names what is wrong,
	// never a key, a value, or a password, and ends with what to write
	// instead.
	ErrInvalidArgument = errors.New("redisgo: invalid argument")
	// ErrTxAborted is returned by Tx.Exec, Tx.ExecScan, and Tx.ExecReply, and
	// by Client.Tx and Conn.Tx where their callback commits, when Redis
	// aborted the transaction, as a watched key changed: EXEC replied nil.
	ErrTxAborted = errors.New("redisgo: transaction aborted")
	// ErrPending is returned for a call that sends or reads on a Conn or a
	// Subscription inside its Pipeline, Tx, or func(*Reply) error callback,
	// and for a receive call on a Pipeline inside its RecvReply callback.
	ErrPending = errors.New("redisgo: called from inside a callback on the same connection")
	// ErrNoPending is returned by a Pipeline that has no reply left to
	// receive.
	ErrNoPending = errors.New("redisgo: no pending pipeline reply")
)

// RedisError represents a server-side RESP error reply.
// https://redis.io/docs/latest/develop/reference/protocol-spec/#simple-errors
type RedisError string

// Error implements the error interface.
func (e RedisError) Error() string { return string(e) }

// Code returns the leading error code before the first space, such as
// "ERR", "WRONGTYPE", "NOSCRIPT", "MOVED", or "ASK".
func (e RedisError) Code() string {
	if i := strings.IndexByte(string(e), ' '); i >= 0 {
		return string(e[:i])
	}
	return string(e)
}

// detailError is ErrTypeMismatch or ErrInvalidArgument with what went wrong.
type detailError struct {
	base   error
	detail string
}

func (e *detailError) Error() string { return e.base.Error() + ": " + e.detail }
func (e *detailError) Unwrap() error { return e.base }

// closedError is ErrClosed for a call on a Conn closed by an earlier error.
// It names but does not wrap that error: errors.Is finds ErrClosed alone,
// so the timeout of one call is not taken for that of the next.
type closedError struct{ reason error }

func (e *closedError) Error() string {
	return ErrClosed.Error() + " by an earlier error: " + e.reason.Error()
}
func (e *closedError) Is(target error) bool { return target == ErrClosed }

// readTimeoutError wraps an os.ErrDeadlineExceeded caused by WithReadTimeout
// on a non-blocking read to note conditionally that blocking commands need
// Command.Blocking. It does not match ErrInvalidArgument.
type readTimeoutError struct{ err error }

func (e *readTimeoutError) Error() string {
	return e.err.Error() + " (if running a blocking command, use Command.Blocking)"
}
func (e *readTimeoutError) Unwrap() error   { return e.err }
func (e *readTimeoutError) Timeout() bool   { return true }
func (e *readTimeoutError) Temporary() bool { return true }

// errReturned is the error of a pooled Conn in the pool, for whoever kept it
// from a callback of Client that has returned.
var errReturned error = &detailError{base: ErrClosed, detail: "the callback this Conn was lent to has returned: use Client.Dial for a Conn to keep"}

// refuse returns the ErrInvalidArgument of what the caller passed: what
// names it and says what is wrong, and hint says what to write instead, in
// one of the forms that TestRefusalHints holds. Every refusal is made here,
// with a hint that is a constant, a call of passFor or scanFor, or a
// parameter that its callers give a constant.
//
//go:noinline
func refuse(what, hint string) error {
	return &detailError{base: ErrInvalidArgument, detail: what + ": " + hint}
}

// isRefusal reports whether err is a refusal made by refuse.
// TestRefusalHints holds that the only detailErrors are ErrInvalidArgument,
// ErrTypeMismatch, and ErrClosed, so checking the other two keeps
// ErrInvalidArgument confined to refuse.
func isRefusal(err error) bool {
	var de *detailError
	return errors.As(err, &de) && de.base != ErrTypeMismatch && de.base != ErrClosed
}

func typeMismatch(detail string) error {
	return &detailError{base: ErrTypeMismatch, detail: detail}
}

// errBadArg and errBadDest tell, inside this package, that an argument or a
// Scan destination is of no type that is taken: argError and destError
// make the refusal, which names it.
var (
	errBadArg  = errors.New("redisgo: unsupported argument")
	errBadDest = errors.New("redisgo: unsupported destination")
	errNilDest = errors.New("redisgo: nil destination")
)

var (
	errNilCtx         = refuse("nil ctx", "pass context.Background()")
	errNilFunc        = refuse("nil callback", "give a function")
	errNilScript      = refuse("nil or zero *Script", "use NewScript")
	errNoCommand      = refuse("zero Command, or Cmd with an empty command name", "give Cmd a command name, or use Script.Cmd or Script.CmdSHA")
	errEmptyCommand   = refuse("Cmd with an empty command name", "name the command")
	errCmdNameSpace   = refuse("command name containing whitespace or a control character", "give Cmd the command name and each argument separately")
	errBlockingCtx    = refuse("blocking command with a context that cannot end", "give a ctx from context.WithTimeout or context.WithCancel")
	errBlockingInPipe = refuse("Command.Blocking in Pipeline", "send it outside Pipeline")
	errBlockingInTx   = refuse("Command.Blocking in Tx", "leave it out")
	errNoKeys         = refuse("Watch without keys", "name the keys to watch")
	errSkipCount      = refuse("negative Skip count", "give a count of 0 or more")
	errRESP3          = refuse("HELLO with a protocol other than 2, which this RESP2 client does not read", "not supported")
	errNoChannels     = refuse("no channels or patterns", "name at least one")
	errNoUnsub        = refuse("Unsubscribe without channels", "name the channels, or call Subscription.Close to end every subscription")
	errNoPUnsub       = refuse("PUnsubscribe without patterns", "name the patterns, or call Subscription.Close to end every subscription")
	errScanCount      = refuse("negative WithCount", "leave it out")
	errNilOption      = refuse("nil option", "leave it out")
	errNoDest         = refuse("Scan without destinations", "give at least one destination")

	errOddPairs      = typeMismatch("expected an array of pairs, got one of an odd length: use Strings")
	errOddPairsPlain = typeMismatch("expected an array of pairs, got one of an odd length")
	errPair          = typeMismatch("expected an array of a member and a score, got another array")
	errScanPage      = typeMismatch("expected an array of a cursor and an array, got another array")
	errScanPageNil   = typeMismatch("expected an array of strings, got one with a nil element")
	// The nil of an element, which only []byte and Optional take (or [][]byte and []Optional in a whole-array Scan).
	errGotNil     = typeMismatch("got nil, which only Optional, a slice, and a map take")
	errStringsNil = typeMismatch("expected an array of strings, got one with a nil element: use BytesSlice")
	errScanStrNil = typeMismatch("expected an array of strings, got one with a nil element, which only [][]byte and []Optional take")
	errIntsNil    = typeMismatch("expected an array of integers, got one with a nil element, which only [][]byte and []Optional take")
	errUintsNil   = typeMismatch("expected an array of unsigned integers, got one with a nil element, which only [][]byte and []Optional take")
	errFloatsNil  = typeMismatch("expected an array of floats, got one with a nil element, which only [][]byte and []Optional take")
	errBoolsNil   = typeMismatch("expected an array of bools, got one with a nil element, which only [][]byte and []Optional take")
	errPairsNil   = typeMismatch("expected an array of pairs, got one with a nil element")
	errIntRange   = typeMismatch("expected an integer that fits an int, got a larger one: use Int64")
)

// sessionError refuses cmd, which changes the state of its connection, in a
// Client method that runs one command, with what to use instead.
//
//go:noinline
func sessionError(cmd string, args []any) error {
	what := strings.ToUpper(cmd) + ", which changes its connection, in a Client method that runs one command"
	var tmp [maxNumLen]byte
	switch sub, _ := nthWireArg(args, 0, tmp[:0]); {
	case is(cmd, "SELECT"):
		return refuse(what, "use WithDB or Client.WithConn")
	case is(cmd, "AUTH"):
		return refuse(what, "use WithPassword or WithUsername or Client.WithConn")
	case is(cmd, "HELLO"):
		return refuse(what, "use WithPassword or WithUsername or WithClientName or Client.WithConn")
	case is(cmd, "CLIENT") && is(trimNUL(sub), "SETNAME"):
		return refuse(what, "use WithClientName or Client.WithConn")
	}
	return refuse(what, "use Client.WithConn")
}

// errWriteWait refuses WAIT and WAITAOF in a Client method that runs one
// command: they only cover the writes of their own connection.
var errWriteWait = refuse("WAIT or WAITAOF, which only cover the writes of their own connection, in a Client method that runs one command",
	"use Client.WithConn or Client.Pipeline")

// refusedOwn returns the refusal of cmd if it is one that only an API of its
// own sends, or that this client does not serve.
//
//go:noinline
func refusedOwn(cmd string) error {
	switch cmd[0] | 0x20 { // lower case
	case 'd', 'e', 'm':
		if isAny(cmd, "MULTI", "EXEC", "DISCARD") {
			return refuse(strings.ToUpper(cmd)+", which Tx sends", "use Client.Tx or Conn.Tx")
		} else if is(cmd, "MONITOR") {
			return refuse("MONITOR, which Monitor sends", "use Client.Monitor")
		}
	case 'w':
		if is(cmd, "WATCH") {
			return refuse("WATCH, which Watch sends", "use Client.Watch or Conn.Watch")
		}
	case 'p', 's', 'u':
		switch {
		case is(cmd, "UNWATCH"):
			return refuse("UNWATCH, which Watch sends", "use Client.Watch or Conn.Watch")
		case is(cmd, "SUBSCRIBE"):
			return refuse("SUBSCRIBE, which Subscribe sends", "use Client.Subscribe or Subscription.Subscribe")
		case is(cmd, "PSUBSCRIBE"):
			return refuse("PSUBSCRIBE, which PSubscribe sends", "use Client.PSubscribe or Subscription.PSubscribe")
		case is(cmd, "UNSUBSCRIBE"):
			return refuse("UNSUBSCRIBE, which Unsubscribe sends", "use Subscription.Unsubscribe or Subscription.Close")
		case is(cmd, "PUNSUBSCRIBE"):
			return refuse("PUNSUBSCRIBE, which PUnsubscribe sends", "use Subscription.PUnsubscribe or Subscription.Close")
		case isAny(cmd, "SSUBSCRIBE", "SUNSUBSCRIBE"):
			return refuse(strings.ToUpper(cmd)+", of sharded Pub/Sub", "not supported")
		case isAny(cmd, "SYNC", "PSYNC"):
			return refuse(strings.ToUpper(cmd)+", of the replication protocol", "not supported")
		}
	case 'r':
		if is(cmd, "REPLCONF") {
			return refuse("REPLCONF, of the replication protocol", "not supported")
		}
	}
	return nil
}

func typeString(t reflect.Type) string {
	if t == nil {
		return "nil"
	}
	return t.String()
}

// typeName returns the name of the type of v without letting v escape.
func typeName(v any) string {
	if v == nil {
		return "nil"
	}
	return typeString(reflect.TypeOf(v))
}

// argError returns the refusal of args[i], which is a, or of the value in
// it that is refused, if a is a []any.
//
//go:noinline
func argError(i int, a any) error {
	at := "args[" + strconv.Itoa(i) + "]"
	for depth := 1; depth <= maxArgDepth; depth++ {
		s, ok := a.([]any)
		if !ok {
			break
		}
		j := slices.IndexFunc(s, func(elem any) bool {
			_, _, err := argInfoElem(elem, depth)
			return err != nil
		})
		if j < 0 {
			break
		}
		at += "[" + strconv.Itoa(j) + "]"
		a = s[j]
	}
	what := at + " (" + typeName(a) + ")"
	t := reflect.TypeOf(a)
	if t == nil {
		return refuse(at+" is nil", "leave it out")
	}
	switch v := a.(type) {
	case Seconds:
		d := time.Duration(v)
		if d > -time.Millisecond && d < time.Millisecond {
			return refuse(what+": "+d.String()+" is not a whole number of seconds (untyped numbers are nanoseconds)",
				"give a whole-second time.Duration, as Seconds(60*time.Second)")
		}
		return refuse(what+": "+d.String()+" is not a whole number of seconds",
			"pass Seconds(time.Duration(v).Truncate(time.Second)) or Seconds(time.Duration(v).Round(time.Second)) or time.Duration(v).Seconds()")
	case Milliseconds:
		d := time.Duration(v)
		if d > -time.Millisecond && d < time.Millisecond {
			return refuse(what+": "+d.String()+" is not a whole number of milliseconds (untyped numbers are nanoseconds)",
				"give a whole-millisecond time.Duration, as Milliseconds(60*time.Millisecond)")
		}
		return refuse(what+": "+d.String()+" is not a whole number of milliseconds",
			"pass Milliseconds(time.Duration(v).Truncate(time.Millisecond)) or Milliseconds(time.Duration(v).Round(time.Millisecond))")
	}
	if rv := reflect.ValueOf(a); rv.Kind() == reflect.Pointer && rv.IsNil() {
		return refuse(what+": nil pointer", "leave it out")
	}
	switch k := t.Kind(); {
	case k == reflect.Map:
		return refuse(what+": a map has no order",
			"put its keys and values in a []any, in the order that the command takes them")
	case t == reflect.TypeFor[[]any]():
		return refuse(what+": nested more than "+strconv.Itoa(maxArgDepth)+" deep", "flatten it into one []any")
	}
	why := "unsupported type"
	switch pointee(t) {
	case reflect.TypeFor[time.Duration]():
		why = "no unit"
	case reflect.TypeFor[time.Time]():
		why = "a Unix time or text"
	case reflect.TypeFor[net.IP]():
		why = "text or bytes"
	}
	return refuse(what+": "+why, passFor(t, "v"))
}

// pointee returns the type that t points to, through its pointers, of
// which a type that points to itself has no end.
func pointee(t reflect.Type) reflect.Type {
	for i := 0; i < 8 && t.Kind() == reflect.Pointer; i++ {
		t = t.Elem()
	}
	return t
}

// passFor says what to write for a value of type t, written v, that is no
// command argument: pass an expression that is one and sends what v means,
// or, where no expression does, what to do.
func passFor(t reflect.Type, v string) string {
	return passIn(t, v, nil)
}

// passIn is passFor of a t that is held by the types in seen, of which a
// type may hold itself.
func passIn(t reflect.Type, v string, seen []reflect.Type) string {
	switch t {
	case reflect.TypeFor[time.Duration]():
		return "pass Seconds(" + v + ") or Milliseconds(" + v + ") or " + paren(v) + ".Seconds()"
	case reflect.TypeFor[time.Time]():
		v = paren(v)
		return "pass " + v + ".Unix() or " + v + ".UnixMilli() or " + v + ".Format(time.RFC3339Nano)"
	case reflect.TypeFor[net.IP]():
		return "pass " + paren(v) + ".String() or []byte(" + v + ")"
	}
	switch {
	case t == reflect.TypeFor[FieldValue](), (t.Kind() == reflect.Slice || t.Kind() == reflect.Array) && t.Elem() == reflect.TypeFor[FieldValue]():
		return "put Field and Value in a []any, in order"
	case t == reflect.TypeFor[ZMember](), (t.Kind() == reflect.Slice || t.Kind() == reflect.Array) && t.Elem() == reflect.TypeFor[ZMember]():
		return "put Score and Member in a []any, in the order that the command takes them"
	}
	if slices.Contains(seen, t) {
		return convertHint
	}
	seen = append(seen, t)
	method := ""
	switch {
	case t.Implements(reflect.TypeFor[error]()):
		method = paren(v) + ".Error()"
	case t.Implements(reflect.TypeFor[interface{ String() string }]()):
		method = paren(v) + ".String()"
	}
	conv := ""
	switch k := t.Kind(); k {
	case reflect.Pointer:
		elem := t.Elem()
		switch elem {
		case reflect.TypeFor[time.Duration](), reflect.TypeFor[time.Time](), reflect.TypeFor[net.IP]():
			return passIn(elem, "*"+v, seen) // not by the methods they have
		}
		switch {
		case isArg(elem), elem.Kind() == reflect.Interface && elem.NumMethod() == 0:
			return "pass *" + v
		case method != "":
			return "pass " + method
		case elem.Kind() == reflect.Array && elem.Elem() == reflect.TypeFor[byte]():
			return "pass " + paren(v) + "[:]" // which goes through the pointer
		}
		return passIn(elem, "*"+v, seen)
	case reflect.String:
		return "pass string(" + v + ")" // which its String method would be
	case reflect.Bool:
		conv = "bool(" + v + ")"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		conv = "int64(" + v + ")"
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		conv = "uint64(" + v + ")"
	case reflect.Float32:
		conv = "float32(" + v + ")" // float64(v) has other digits
	case reflect.Float64:
		conv = "float64(" + v + ")"
	case reflect.Slice:
		if t.Elem() == reflect.TypeFor[byte]() {
			conv = "[]byte(" + v + ")"
		} else if s := reflect.SliceOf(t.Elem()); s != t && isArg(s) {
			conv = s.String() + "(" + v + ")" // of a named slice
		}
	case reflect.Array:
		if t.Elem() == reflect.TypeFor[byte]() {
			conv = paren(v) + "[:]"
		}
	case reflect.Struct:
		if val, ok := optionalOf(t); ok && method == "" {
			if v = paren(v) + ".Value"; isArg(val) {
				return "pass " + v
			}
			return passIn(val, v, seen)
		}
	}
	switch k := t.Kind(); {
	case conv != "" && method != "":
		return "pass " + conv + " or " + method
	case conv != "":
		return "pass " + conv
	case method != "":
		return "pass " + method
	case k == reflect.Struct:
		return "encode it as a string or []byte, as json.Marshal does"
	case k == reflect.Map:
		return "put its keys and values in a []any, in the order that the command takes them"
	case k == reflect.Slice, k == reflect.Array:
		if elem := t.Elem(); isArg(elem) || elem.Kind() == reflect.Interface && elem.NumMethod() == 0 {
			return "put its elements in a []any"
		}
		return "convert each element to a string, []byte, or number, in a []any"
	}
	return convertHint
}

// convertHint is what passFor says of a type that holds no string, bytes,
// or number that it could name.
const convertHint = "convert it to a string, []byte, or number"

// optionalOf returns T if t is an Optional[T].
func optionalOf(t reflect.Type) (reflect.Type, bool) {
	if t.Kind() != reflect.Struct || t.PkgPath() != reflect.TypeFor[Seconds]().PkgPath() || !strings.HasPrefix(t.Name(), "Optional[") {
		return nil, false
	}
	return t.Field(0).Type, true
}

// paren returns v for what binds tighter than the * it may begin with.
func paren(v string) string {
	if v[0] == '*' {
		return "(" + v + ")"
	}
	return v
}

// isArg reports whether a value of type t is an argument as it is.
func isArg(t reflect.Type) bool {
	_, _, err := argInfoElem(reflect.Zero(t).Interface(), 0)
	return err == nil
}

// destError makes an error of Scan say that it is about dest[i], which is
// dst: the refusal of a destination of no type that Scan takes or of a nil
// pointer, or an ErrTypeMismatch. A RedisError and ErrNil are returned as
// they are.
//
//go:noinline
func destError(err error, i int, dst any) error {
	name := "dest[" + strconv.Itoa(i) + "] (" + typeName(dst) + ")"
	if e, ok := err.(*detailError); ok && e.base == ErrTypeMismatch {
		return typeMismatch(name + ": " + e.detail)
	}
	switch err {
	case errNilDest:
		return refuse(name+": nil pointer", "point it at a variable")
	case errBadDest:
		t := reflect.TypeOf(dst)
		pt := t
		why := "unsupported type"
		if t.Kind() != reflect.Pointer {
			pt = reflect.PointerTo(t)
			if isDest(pt) {
				why = "not a pointer"
			}
		}
		if why != "not a pointer" {
			if w, _ := destFor(pt.Elem()); w != "" {
				why = w
			}
		}
		return refuse(name+": "+why, scanFor(t))
	}
	return err
}

func isDest(t reflect.Type) bool {
	return t.Kind() == reflect.Pointer && destCheck(reflect.Zero(t).Interface()) != errBadDest
}

// scanFor says what to write for a Scan destination of type t, which Scan
// does not take: pass a pointer, or scan into a type that it takes and
// convert.
func scanFor(t reflect.Type) string {
	if t.Kind() != reflect.Pointer {
		pt := reflect.PointerTo(t)
		if isDest(pt) {
			return "pass &v"
		}
		t = pt
	}
	switch t.Elem() {
	case reflect.TypeFor[FieldValue]():
		return "scan into []FieldValue, or &v.Field, &v.Value"
	case reflect.TypeFor[ZMember]():
		return "scan into []ZMember, or &v.Member, &v.Score"
	}
	if _, into := destFor(t.Elem()); into != "" {
		return "scan into " + into + " and convert"
	}
	return "scan into a type that Reply.Scan lists and convert"
}

// destFor says what to scan into for a destination that points to a t, of
// a shape that Scan fills, and why if t means one thing here and another
// there, which is the caller's to tell.
func destFor(t reflect.Type) (why, into string) {
	if why, into = scalarDest(t); into != "" {
		return why, into
	}
	inner, pre, post := t, "", ""
	switch t.Kind() {
	case reflect.Slice:
		inner, pre = t.Elem(), "[]"
		if val, ok := optionalOf(inner); ok {
			inner, pre, post = val, "[]Optional[", "]"
		} else if inner.Kind() == reflect.Pointer {
			inner, pre, post = inner.Elem(), "[]Optional[", "]"
		}
	case reflect.Pointer: // for a reply that may be nil
		inner, pre, post = t.Elem(), "Optional[", "]"
	case reflect.Struct:
		val, ok := optionalOf(t)
		if !ok {
			return "", ""
		}
		inner, pre, post = val, "Optional[", "]"
	case reflect.Map:
		if t.Key().Kind() != reflect.String {
			return "", ""
		}
		inner, pre = t.Elem(), "map[string]"
	default:
		return "", ""
	}
	why, scalar := scalarDest(inner)
	if scalar == "" {
		return "", ""
	}
	into = ""
	for _, a := range strings.Split(scalar, " or ") {
		if pre == "map[string]" && a != "string" && a != "int64" && a != "float64" {
			continue // Scan fills no map of it
		}
		if into != "" {
			into += " or "
		}
		into += pre + a + post
	}
	if into == "" {
		why = ""
	}
	return why, into
}

// scalarDest is destFor for a t that is one value of a reply.
func scalarDest(t reflect.Type) (why, into string) {
	switch t {
	case reflect.TypeFor[time.Duration]():
		return "no unit", "int64"
	case reflect.TypeFor[time.Time]():
		return "a Unix time or text", "int64 or string"
	case reflect.TypeFor[net.IP]():
		return "text or bytes", "string or []byte"
	}
	switch t.Kind() {
	case reflect.String:
		into = "string"
	case reflect.Bool:
		into = "bool"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		into = "int64"
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		into = "uint64"
	case reflect.Float32, reflect.Float64:
		into = "float64"
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			into = "[]byte"
		}
	}
	return "", into
}

// countError is the ErrTypeMismatch of a positional Scan of n destinations
// of a reply r that has another count of elements, a reply that is no array
// being one.
//
//go:noinline
func countError(n int, r *Reply) error {
	got := replyNoun[r.t]
	if r.t == ReplyArray {
		got = "an array of " + strconv.Itoa(len(r.array)) + " elements"
	}
	return typeMismatch("Scan into " + strconv.Itoa(n) + " destinations, one per element, got " + got)
}
