package redisgo

import (
	"crypto/sha1"
	"encoding/hex"
)

// Command describes a Redis command or Lua script invocation for Run, Scan,
// and WithReply. Construct one with Cmd or (*Script).Cmd.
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

// Script represents a Lua script cached on Redis by its SHA1 digest.
// When executed through Client or Conn (via Run, Scan, or WithReply), it sends
// EVALSHA and transparently falls back to EVAL if Redis responds with NOSCRIPT.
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

// Cmd constructs a Command executing s with keys and args. The number of keys
// sent to EVALSHA/EVAL is len(keys).
func (s *Script) Cmd(keys []string, args ...any) Command {
	return Command{script: s, keys: keys, args: args}
}

func isNoScriptReply(r *Reply) bool {
	if r.t != ReplyError {
		return false
	}
	const prefix = "NOSCRIPT"
	s := ss(r.b)
	return s == prefix || (len(s) > len(prefix) && s[:len(prefix)] == prefix && s[len(prefix)] == ' ')
}

func isExecAbortReply(r *Reply) bool {
	if r.t != ReplyError {
		return false
	}
	const prefix = "EXECABORT"
	s := ss(r.b)
	return s == prefix || (len(s) > len(prefix) && s[:len(prefix)] == prefix && s[len(prefix)] == ' ')
}

func (s *Script) do(c *Conn, keys []string, args []any) (*Reply, error) {
	r, err := c.do("EVALSHA", []any{s.hash, len(keys), keys, flatArgs(args)})
	if err != nil {
		return nil, err
	}
	if isNoScriptReply(r) {
		c.done()
		return c.do("EVAL", []any{s.src, len(keys), keys, flatArgs(args)})
	}
	return r, nil
}
