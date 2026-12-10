package redisgo

import (
	"errors"
	"reflect"
	"strconv"
	"strings"
)

var (
	// ErrNil is returned when Redis replies with a nil bulk string or nil array.
	ErrNil = errors.New("redisgo: nil")
	// ErrClosed is returned when an operation is attempted on a closed Client,
	// Conn, or Subscription.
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
	// on a Conn in Pub/Sub or MONITOR push mode. For Pub/Sub, Client.Subscribe
	// is simpler.
	ErrPushMode = errors.New("redisgo: pub/sub and MONITOR require Send and RecvReply")
	// ErrClientReply is returned when CLIENT REPLY OFF or SKIP is attempted.
	ErrClientReply = errors.New("redisgo: CLIENT REPLY OFF and SKIP are not supported")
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

// detailError is ErrTypeMismatch or ErrInvalidArgType with what went wrong.
type detailError struct {
	base   error
	detail string
}

func (e *detailError) Error() string { return e.base.Error() + ": " + e.detail }
func (e *detailError) Unwrap() error { return e.base }

func invalidArg(detail string) error {
	return &detailError{base: ErrInvalidArgType, detail: detail}
}

func typeMismatch(detail string) error {
	return &detailError{base: ErrTypeMismatch, detail: detail}
}

var (
	errNilFunc    = invalidArg("nil callback")
	errNilScript  = invalidArg("nil Script")
	errNoCommand  = invalidArg("Command without a name or Script")
	errNoKeys     = invalidArg("no keys to watch")
	errSkipCount  = invalidArg("negative Skip count")
	errSubcommand = invalidArg("the subcommand of CLIENT and SCRIPT must be a string")
	errNilDest    = invalidArg("nil pointer")
	errNoChannels = invalidArg("no channels to subscribe to")
	errScanCount  = invalidArg("negative SCAN COUNT")
	errScanType   = invalidArg("WithType is only supported by ScanKeys")

	errOddPairs = typeMismatch("odd number of elements in a reply of pairs")
	errPair     = typeMismatch("not an array of a member and a score")
	errScanPage = typeMismatch("not a cursor and an array of elements")
)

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
			if _, _, err := argInfoElem(elem, depth+1); err != nil {
				if _, nested := elem.([]any); nested {
					return badArg(elem, depth+1)
				}
				return "holds " + typeName(elem) + ": " + badArg(elem, depth+1)
			}
		}
	case map[string]any:
		for _, val := range v {
			if _, err := scalarArgSize(val); err != nil {
				return "holds " + typeName(val) + ": unsupported type"
			}
		}
	}
	return "unsupported type"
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
		if t := reflect.TypeOf(dst); t != nil && t.Kind() != reflect.Pointer {
			detail = "not a pointer"
		}
	}
	return &detailError{base: err, detail: destName(i, dst) + ": " + detail}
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
