package redisgo

import (
	"crypto/sha1"
	"encoding/hex"
)

// Command is a Redis command for methods that run one, built with [Cmd],
// [Script.Cmd], or [Script.CmdSHA]. Its zero value fails with
// [ErrInvalidArgument].
//
// A Command built inline in a method call of [*Client] or [*Conn] does not
// allocate; one stored in a variable or passed through an interface moves its
// arguments to the heap.
type Command struct {
	name     string
	args     []any
	script   *Script
	keys     []string
	blocking bool
}

// Blocking returns a copy of c marked as a blocking command (such as BLPOP,
// XREAD BLOCK, or WAIT on a [Conn]).
//
// While awaiting the first byte of the reply, a blocking command skips
// [WithReadTimeout] and watches ctx.Done() and [Client.Close] for immediate
// interruption; once the first byte arrives, WithReadTimeout applies to the
// rest of the frame. If interrupted, the connection is closed rather than
// returned to the pool (an element popped in flight may be lost).
//
// A blocking command refuses a ctx with ctx.Done() == nil and no deadline
// (such as context.Background) with [ErrInvalidArgument], and is refused in
// [Pipeline.Send] and [Tx.Send].
func (c Command) Blocking() Command {
	c.blocking = true
	return c
}

// scriptText returns what cmd, of a script, sends of it: its source for EVAL,
// or its digest for EVALSHA.
func (cmd *Command) scriptText() string {
	if cmd.name == "EVALSHA" {
		return cmd.script.hash
	}
	return cmd.script.src
}

// Cmd builds a [Command] from its Redis command name and arguments, as in
// client.String(ctx, redisgo.Cmd("GET", key)).
//
// An empty name, a name containing ASCII whitespace or control bytes (<= 0x20
// or 0x7F), or an unsupported argument fails at the first call with
// [ErrInvalidArgument]. See the package comment for accepted argument types
// and formatting wrappers ([Seconds], [Milliseconds]).
func Cmd(name string, args ...any) Command {
	return Command{name: name, args: args}
}

// Script holds Lua source and its SHA1 digest. Neither Cmd nor CmdSHA falls
// back to the other on NOSCRIPT, which a script can return after it wrote.
// Of a nil or zero Script, both fail at the first call with ErrInvalidArgument.
type Script struct {
	src  string
	hash string
}

var zeroScript Script

// NewScript creates a Script for Lua source src and precomputes its SHA1 digest.
func NewScript(src string) *Script {
	sum := sha1.Sum([]byte(src))
	return &Script{
		src:  src,
		hash: hex.EncodeToString(sum[:]),
	}
}

// Hash returns the lowercase hex SHA1 digest of the script, or "" if s is
// nil or zero.
func (s *Script) Hash() string {
	if s == nil {
		return ""
	}
	return s.hash
}

// Src returns the Lua source code of the script, or "" if s is nil or zero.
func (s *Script) Src() string {
	if s == nil {
		return ""
	}
	return s.src
}

// Cmd returns the command that runs s by its source, with EVAL, which needs
// nothing in the script cache of Redis. To avoid sending a large source each
// time, use LoadScript and CmdSHA. An empty keys slice sends numkeys 0; args
// are typed and flattened as for Cmd.
func (s *Script) Cmd(keys []string, args ...any) Command {
	if s == nil || s.hash == "" {
		return Command{script: &zeroScript}
	}
	return Command{name: "EVAL", script: s, keys: keys, args: args}
}

// CmdSHA returns the command that runs s by its digest, with EVALSHA.
// LoadScript must have loaded s on the server, or Redis returns NOSCRIPT:
// use Cmd where that is not known. In a Tx, NOSCRIPT fails that command
// alone, and the others take effect. keys and args as Cmd.
func (s *Script) CmdSHA(keys []string, args ...any) Command {
	if s == nil || s.hash == "" {
		return Command{script: &zeroScript}
	}
	return Command{name: "EVALSHA", script: s, keys: keys, args: args}
}

func isExecAbortReply(r *Reply) bool {
	if r.t != ReplyError {
		return false
	}
	const prefix = "EXECABORT"
	s := ss(r.b)
	return s == prefix || (len(s) > len(prefix) && s[:len(prefix)] == prefix && s[len(prefix)] == ' ')
}
