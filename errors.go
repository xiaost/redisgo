package redisgo

import (
	"context"
	"errors"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrNil is returned when Redis replies with a nil bulk string or nil array.
	ErrNil = errors.New("redisgo: nil")
	// ErrClosed is returned when an operation is attempted on a closed Client,
	// Conn, or Subscription. A Conn is closed by Close and by a fatal error,
	// which the error then names, and it is of no use after the callback of
	// Client that it was lent to.
	ErrClosed = errors.New("redisgo: closed")
	// ErrProtocol is returned when a malformed RESP reply is received, or one
	// exceeding 512MB per bulk string or 64 levels of array nesting.
	ErrProtocol = errors.New("redisgo: protocol error")
	// ErrTypeMismatch is returned when a reply has an unexpected RESP type or
	// shape. The error says what was received and, for Scan, into which
	// destination; match it with errors.Is.
	ErrTypeMismatch = errors.New("redisgo: type mismatch")
	// ErrInvalidArgType is returned for an argument that cannot be used, such
	// as a command argument or Scan destination of an unsupported type, or a
	// nil callback. The error says which and why; match it with errors.Is.
	ErrInvalidArgType = errors.New("redisgo: invalid argument")
	// ErrTxAborted is returned by Tx.Exec* when Redis aborts a watched transaction
	// (EXEC replied with a nil array).
	ErrTxAborted = errors.New("redisgo: transaction aborted")
	// ErrPending is returned when a Conn cannot take the call yet: it has unread
	// replies from Send, one of its reply callbacks is running, or a Tx callback
	// owns it.
	ErrPending = errors.New("redisgo: conn busy with unread replies or a running callback")
	// ErrPushMode is returned when a subscribe, unsubscribe, or MONITOR command
	// is sent other than with Conn.Send, or a request/reply command is attempted
	// on a Conn in Pub/Sub or MONITOR push mode. For channels and patterns,
	// Client.Subscribe and Client.PSubscribe are simpler.
	ErrPushMode = errors.New("redisgo: pub/sub and MONITOR require Conn.Send and RecvReply, or Client.Subscribe and Client.PSubscribe for channels and patterns")
	// ErrClientReply is returned when CLIENT REPLY OFF or SKIP is attempted.
	ErrClientReply = errors.New("redisgo: CLIENT REPLY OFF and SKIP are not supported")
	// ErrSessionCommand is returned when a Client method that runs a single
	// command is given one that changes the state of its connection, such as
	// SELECT, AUTH, MULTI, or WATCH, or one that must follow writes on that
	// connection (WAIT and WAITAOF). Separate calls may run on different
	// connections. The error names what to use instead: an
	// option such as WithDB, which is for every connection, Client.Tx,
	// Client.Watch, or Client.WithConn, whose callback has one to itself.
	ErrSessionCommand = errors.New("redisgo: command changes one pooled connection only")
	// ErrNoPending is returned when reading from a Pipeline with no pending replies.
	ErrNoPending = errors.New("redisgo: no pending pipeline reply")
)

// RedisError represents a server-side RESP error reply.
// https://redis.io/topics/protocol#resp-errors
type RedisError string

// Error implements the error interface.
func (e RedisError) Error() string { return string(e) }

// Code returns the leading error code before the first space, such as
// "ERR", "WRONGTYPE", "NOSCRIPT", "MOVED", or "ASK", with zero allocations.
func (e RedisError) Code() string {
	if i := strings.IndexByte(string(e), ' '); i >= 0 {
		return string(e[:i])
	}
	return string(e)
}

// detailError is ErrTypeMismatch, ErrInvalidArgType, or ErrSessionCommand
// with what went wrong.
type detailError struct {
	base   error
	detail string
}

func (e *detailError) Error() string { return e.base.Error() + ": " + e.detail }
func (e *detailError) Unwrap() error { return e.base }

// sendError is the error of Conn.Pipeline for a Send of the Pipeline before
// it that failed, which no call has returned.
type sendError struct{ err error }

func (e *sendError) Error() string {
	return "redisgo: a Send of the Pipeline before this one failed: " + e.err.Error()
}

// Is reports whether the Send failed with target, but for the end of its
// context, which is not that of the call that returns e.
func (e *sendError) Is(target error) bool {
	return target != context.Canceled && target != context.DeadlineExceeded && errors.Is(e.err, target)
}

// closedError is ErrClosed for a call on a Conn closed by an earlier error.
// It names but does not wrap that error: errors.Is finds ErrClosed alone,
// so the timeout of one call is not taken for that of the next.
type closedError struct{ reason error }

func (e *closedError) Error() string {
	return ErrClosed.Error() + " by an earlier error: " + e.reason.Error()
}
func (e *closedError) Is(target error) bool { return target == ErrClosed }

// errReturned is the error of a pooled Conn in the pool, for whoever kept it
// from a callback of Client that has returned.
var errReturned error = &detailError{base: ErrClosed, detail: "the callback this Conn was lent to has returned: use Client.Dial for a Conn to keep"}

func invalidArg(detail string) error {
	return &detailError{base: ErrInvalidArgType, detail: detail}
}

func typeMismatch(detail string) error {
	return &detailError{base: ErrTypeMismatch, detail: detail}
}

var (
	errNilFunc     = invalidArg("nil callback")
	errNilScript   = invalidArg("nil Script")
	errNoCommand   = invalidArg("Command without a name or Script")
	errNoKeys      = invalidArg("no keys to watch")
	errSkipCount   = invalidArg("negative Skip count")
	errSubcommand  = invalidArg("the subcommand of CLIENT, SCRIPT or HIMPORT must be a string without NUL bytes")
	errRESP3       = invalidArg("HELLO takes 2 here: this package reads RESP2 only")
	errHelloMap    = invalidArg("HELLO takes its protocol first, and a map has no order: pass its keys and values in a []any")
	errReplication = invalidArg("SYNC, PSYNC and REPLCONF require the replication protocol: use a dedicated replication client")
	errNilDest     = invalidArg("nil pointer")
	errNoChannels  = invalidArg("no channels to subscribe to")
	errScanCount   = invalidArg("negative SCAN COUNT")
	errScanType    = invalidArg("WithType is only supported by ScanKeys")
	errPushUnread  = &detailError{base: ErrPending, detail: "in Pub/Sub or MONITOR mode, read command replies with RecvReply before returning from the callback"}

	errOddPairs = typeMismatch("odd number of elements in a reply of pairs")
	errPair     = typeMismatch("not an array of a member and a score")
	errScanPage = typeMismatch("not a cursor and an array of elements")
)

// unitError says why cmd, or its option or argument what, cannot take the
// Duration it was given.
//
//go:noinline
func unitError(cmd, what, why string) error {
	if cmd = strings.ToUpper(cmd); what != "" {
		cmd += " " + what
	}
	return invalidArg(cmd + " " + why)
}

// sessionError is ErrSessionCommand for cmd, with what to use instead.
//
//go:noinline
func sessionError(cmd string, args []any) error {
	use := "WithConn"
	switch sub, _ := nthArg(args, 0); {
	case is(cmd, "SELECT"):
		use = "WithDB or WithConn"
	case is(cmd, "AUTH"):
		use = "WithPassword, WithUsername, or WithConn"
	case is(cmd, "HELLO"):
		use = "WithPassword, WithUsername, WithClientName, or WithConn"
	case is(cmd, "CLIENT") && is(sub, "SETNAME"):
		use = "WithClientName or WithConn"
	case is(cmd, "HIMPORT"):
		use = "WithConn or Pipeline for commands using the same fieldset"
	case is(cmd, "MULTI"):
		use = "Tx"
	case is(cmd, "WATCH"):
		use = "Watch"
	}
	return &detailError{base: ErrSessionCommand, detail: strings.ToUpper(cmd) + ": use " + use}
}

type writeWaitError struct{}

func (writeWaitError) Error() string {
	return "redisgo: WAIT and WAITAOF only cover writes on the same connection: use WithConn or Pipeline for both"
}

func (writeWaitError) Unwrap() error { return ErrSessionCommand }

// typeName returns the name of the type of v without letting v escape.
func typeName(v any) string {
	if v == nil {
		return "nil"
	}
	return reflect.TypeOf(v).String()
}

// argError returns the ErrInvalidArgType of args[i], which is a.
//
//go:noinline
func argError(i int, a any) error {
	return invalidArg("args[" + strconv.Itoa(i) + "] (" + typeName(a) + "): " + badArg(a, 0))
}

// badArg says why a, or what it holds, is not a command argument.
func badArg(a any, depth int) string {
	switch v := a.(type) {
	case []any:
		if depth >= maxArgDepth {
			return "nested too deep"
		}
		for _, elem := range v {
			if _, _, _, err := argInfoElem(elem, depth+1); err != nil {
				if _, nested := elem.([]any); nested {
					return badArg(elem, depth+1)
				}
				return "holds " + typeName(elem) + ": " + badArg(elem, depth+1)
			}
		}
	case map[string]any:
		for _, val := range v {
			if _, err := scalarArgSize(val); err != nil {
				why := badScalar(val)
				switch t := reflect.TypeOf(val); {
				case t == nil || strings.HasPrefix(why, "nil pointer"):
				case durationIn(t) == reflect.TypeFor[time.Duration]():
					why = "no unit, and a map has no order: pass Seconds(d) or Milliseconds(d) in a []any"
				case t == reflect.TypeFor[Duration]():
					why = noOrder
				case durationIn(t) != nil: // a pointer to a Duration, or an Optional of one
					why = "a map has no order, and a Duration is read by its place: pass " + passFor(t, "v", nil) + " in a []any"
				default:
					if _, _, _, err := argInfoElem(val, 0); err == nil {
						why = "a map holds one argument for each key: pass these in a []any"
					}
				}
				return "holds " + typeName(val) + ": " + why
			}
		}
	}
	return badScalar(a)
}

// noOrder is why a map cannot hold a Duration.
const noOrder = "a map has no order, and a Duration is read by its place: pass it in a []any"

// badScalar says why a is not a command argument, without looking into it.
func badScalar(a any) string {
	t := reflect.TypeOf(a)
	if t == nil {
		return "unsupported type: leave it out, or pass an empty string"
	}
	if v, ok := a.(Duration); ok && !v.ok() {
		switch {
		case v.unit == 0:
			return "zero value: pass Seconds(d) or Milliseconds(d)"
		case v.d > -time.Millisecond && v.d < time.Millisecond:
			return v.d.String() + " is less than a millisecond, the shortest time Redis takes: " +
				"pass a time.Duration, as in Seconds(90*time.Second)"
		default:
			return v.d.String() + " is not a whole number of milliseconds, the shortest time Redis takes: " +
				"round it, as in d.Round(time.Millisecond)"
		}
	}
	if v := reflect.ValueOf(a); v.Kind() == reflect.Pointer && v.IsNil() {
		return "nil pointer: leave it out, or pass an empty string"
	}
	if why, use := ambiguous(pointee(t)); use != "" {
		return why + ": pass " + use
	}
	switch k := t.Kind(); k {
	case reflect.Slice, reflect.Array, reflect.Map:
		switch elem := t.Elem(); {
		case elem == reflect.TypeFor[time.Duration]():
			return "holds time.Duration, which has no unit: pass Seconds(d) or Milliseconds(d) for each, in a []any"
		case elem == reflect.TypeFor[time.Time](), elem == reflect.TypeFor[net.IP]():
			why, use := ambiguous(elem)
			return "holds " + elem.String() + ": " + why + ": pass " + use
		case elem == reflect.TypeFor[Duration]() && k == reflect.Map:
			return noOrder
		case elem == reflect.TypeFor[Duration]():
			return "unsupported type: pass them in a []any"
		}
	}
	return "unsupported type: pass " + passFor(t, "v", nil)
}

// passFor says what to pass for a value of type t, written v, in one step:
// what it says is an argument, and is sent as v would be.
//
// seen has the types that hold t: a type may hold itself.
func passFor(t reflect.Type, v string, seen []reflect.Type) string {
	if _, use := ambiguous(pointee(t)); use != "" {
		return use
	}
	if slices.Contains(seen, t) {
		return "a string, []byte, or number"
	}
	seen = append(seen, t)
	text := ""
	switch {
	case t.Implements(reflect.TypeFor[error]()):
		text = paren(v) + ".Error()"
	case t.Implements(reflect.TypeFor[interface{ String() string }]()):
		text = paren(v) + ".String()"
	}
	use := ""
	switch k := t.Kind(); k {
	case reflect.Pointer:
		elem := t.Elem()
		switch {
		case text != "" && elem != reflect.TypeFor[Duration]():
			return text
		case elem.Kind() == reflect.Array && elem.Elem() == reflect.TypeFor[byte]():
			return paren(v) + "[:]" // which goes through the pointer
		case isArg(elem), elem.Kind() == reflect.Interface && elem.NumMethod() == 0:
			return "*" + v
		}
		return passFor(elem, "*"+v, seen)
	case reflect.Slice, reflect.Array, reflect.Map:
		switch elem := t.Elem(); {
		case elem == reflect.TypeFor[byte]() && k == reflect.Slice:
			use = "[]byte(" + v + ")"
		case elem == reflect.TypeFor[byte]() && k == reflect.Array:
			use = paren(v) + "[:]"
		case k != reflect.Map:
			use = "its elements in a []any" + each(elem, "", seen)
		case t.Key() != reflect.TypeFor[string](), elem.Kind() == reflect.Map, durationIn(elem) != nil,
			elem.Kind() == reflect.Slice && elem.Elem() != reflect.TypeFor[byte](),
			elem.Kind() == reflect.Array && elem.Elem() != reflect.TypeFor[byte]():
			// A map[string]any takes a string for each key, and one argument
			// for it, which is no Duration.
			use = "its keys and values in a []any" + each(t.Key(), " key", seen) + each(elem, " value", seen)
		default:
			use = "a map[string]any, or its keys and values in a []any" + each(elem, " value", seen)
		}
	case reflect.String:
		return "string(" + v + ")"
	case reflect.Bool:
		use = "bool(" + v + ")"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		use = "int64(" + v + ")"
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		use = "uint64(" + v + ")"
	case reflect.Float32:
		use = "float32(" + v + ")" // float64(v) has other digits
	case reflect.Float64:
		use = "float64(" + v + ")"
	case reflect.Struct:
		if val, ok := optionalOf(t); ok && text == "" {
			if v = paren(v) + ".Value"; isArg(val) {
				return v
			}
			return passFor(val, v, seen)
		}
	}
	switch {
	case use != "" && text != "":
		return use + ", or " + text + " for its text"
	case use != "":
		return use
	case text != "":
		return text
	case t.Kind() == reflect.Struct:
		return "its text or bytes, as from json.Marshal"
	}
	return "a string, []byte, or number"
}

// pointee returns the type that t points to, through its pointers, of
// which a type that points to itself has no end.
func pointee(t reflect.Type) reflect.Type {
	for i := 0; i < 8 && t.Kind() == reflect.Pointer; i++ {
		t = t.Elem()
	}
	return t
}

// durationIn returns the type of the duration that t is, points to, or is
// an Optional of, which a map cannot hold: time.Duration, Duration, or nil.
func durationIn(t reflect.Type) reflect.Type {
	t = pointee(t)
	if val, ok := optionalOf(t); ok {
		t = pointee(val)
	}
	if t == reflect.TypeFor[time.Duration]() || t == reflect.TypeFor[Duration]() {
		return t
	}
	return nil
}

// optionalOf returns T if t is an Optional[T].
func optionalOf(t reflect.Type) (reflect.Type, bool) {
	if t.Kind() != reflect.Struct || t.PkgPath() != reflect.TypeFor[Duration]().PkgPath() || !strings.HasPrefix(t.Name(), "Optional[") {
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

// each says what to pass for each element of type t, called what, of what
// is passed in a []any, if it is no argument as it is.
func each(t reflect.Type, what string, seen []reflect.Type) string {
	if t.Kind() == reflect.Interface {
		if t.NumMethod() == 0 {
			return ""
		}
	} else if isArg(t) || slices.Contains(seen, t) {
		return ""
	}
	return ", each" + what + " as " + passFor(t, "v", seen)
}

// isArg reports whether a value of type t is an argument as it is.
func isArg(t reflect.Type) bool {
	if t == reflect.TypeFor[Duration]() {
		return true // its zero value aside
	}
	_, _, _, err := argInfoElem(reflect.Zero(t).Interface(), 0)
	return err == nil
}

// ambiguous says why a value of type t is no argument, and what to pass for
// it, if it is of a type that means one thing in one command and another in
// the next, which is for the caller to tell.
func ambiguous(t reflect.Type) (why, use string) {
	switch t {
	case reflect.TypeFor[time.Duration]():
		return "no unit", "Seconds(d) or Milliseconds(d)"
	case reflect.TypeFor[time.Time]():
		return "a Unix time or text", "t.Unix(), t.UnixMilli(), or t.Format(layout)"
	case reflect.TypeFor[net.IP]():
		return "text or bytes", "its String() or []byte(ip)"
	}
	return "", ""
}

// destError makes an error of Scan say that it is about dest[i], which is
// dst: an ErrInvalidArgType, an ErrTypeMismatch, or the *strconv.NumError of
// a value that does not parse, which errors.As still finds. A RedisError and
// ErrNil are returned as they are.
//
//go:noinline
func destError(err error, i int, dst any) error {
	var detail string
	switch e := err.(type) {
	case *detailError:
		detail = e.detail
		err = e.base
	case *strconv.NumError:
		return &scanError{dest: destName(i, dst), err: err}
	default:
		if err != ErrInvalidArgType {
			return err
		}
		detail = "unsupported type"
		if t := reflect.TypeOf(dst); t != nil {
			if t.Kind() != reflect.Pointer {
				detail = "not a pointer"
			} else if why, into := destFor(t.Elem()); into != "" {
				if why != "" {
					detail = why
				}
				detail += ": scan into " + into + " and convert"
			}
		}
	}
	return &detailError{base: err, detail: destName(i, dst) + ": " + detail}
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

func destName(i int, dst any) string {
	return "dest[" + strconv.Itoa(i) + "] (" + typeName(dst) + ")"
}

// scanError is the error of a value that does not parse as its destination.
type scanError struct {
	dest string
	err  error
}

func (e *scanError) Error() string { return "redisgo: " + e.dest + ": " + e.err.Error() }
func (e *scanError) Unwrap() error { return e.err }
