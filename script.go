package redisgo

import (
	"crypto/sha1"
	"encoding/hex"
)

// Command describes a Redis command or Lua script invocation for Run, Scan,
// and WithReply. Construct one with Cmd, Script.Cmd or Script.CmdSHA.
type Command struct {
	name   string
	args   []any
	script *Script
	keys   []string
}

// Cmd constructs a Command for the given Redis command name and arguments.
func Cmd(name string, args ...any) Command {
	return Command{name: name, args: args}
}

// Script holds Lua source and its SHA1 digest. Cmd and CmdSHA each send
// exactly one command. A script can return NOSCRIPT after writing data,
// so neither method retries on that reply.
type Script struct {
	src  string
	hash string
}

// NewScript creates a Script for Lua source src and precomputes its SHA1 digest.
func NewScript(src string) *Script {
	sum := sha1.Sum([]byte(src))
	return &Script{
		src:  src,
		hash: hex.EncodeToString(sum[:]),
	}
}

// Hash returns the lowercase hex SHA1 digest of the script.
func (s *Script) Hash() string {
	if s == nil {
		return ""
	}
	return s.hash
}

// Src returns the Lua source code of the script.
func (s *Script) Src() string {
	if s == nil {
		return ""
	}
	return s.src
}

// Cmd executes s by source with EVAL; the Redis script cache may be empty.
// To avoid sending a large source each time, use LoadScript and CmdSHA.
func (s *Script) Cmd(keys []string, args ...any) Command {
	if s == nil {
		return Command{}
	}
	return Command{name: "EVAL", script: s, keys: keys, args: args}
}

// CmdSHA executes s by digest with EVALSHA. LoadScript must have loaded s
// on the server, or Redis returns NOSCRIPT. Use Cmd if cache availability
// is not known. Do not retry a write solely on the basis of its error text.
func (s *Script) CmdSHA(keys []string, args ...any) Command {
	if s == nil {
		return Command{}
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
