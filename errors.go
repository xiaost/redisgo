package redisgo

import (
	"errors"
	"strings"
)

var (
	// ErrNil is returned when Redis replies with a nil bulk string or nil array.
	ErrNil = errors.New("redisgo: nil")
	// ErrClosed is returned when an operation is attempted on a closed Client or Conn.
	ErrClosed = errors.New("redisgo: closed")
	// ErrProtocol is returned when a malformed RESP reply is received, or one
	// exceeding 512MB per bulk string or 64 levels of array nesting.
	ErrProtocol = errors.New("redisgo: protocol error")
	// ErrTypeMismatch is returned when a reply has an unexpected RESP type or shape.
	ErrTypeMismatch = errors.New("redisgo: type mismatch")
	// ErrInvalidArgType is returned when an unsupported command argument or Scan
	// destination type is provided.
	ErrInvalidArgType = errors.New("redisgo: invalid argument type")
	// ErrTxAborted is returned by Tx.Exec* when Redis aborts a watched transaction
	// (EXEC replied with a nil array).
	ErrTxAborted = errors.New("redisgo: transaction aborted")
	// ErrPending is returned when a Conn cannot take the call yet: it has unread
	// replies from Send, one of its reply callbacks is running, or a Tx callback
	// owns it.
	ErrPending = errors.New("redisgo: conn busy with unread replies or a running callback")
	// ErrPushMode is returned when a subscribe, unsubscribe, or MONITOR command
	// is sent other than with Conn.Send, or a request/reply command is attempted
	// on a Conn in pub/sub or MONITOR push mode.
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
