package redisgo

import (
	"strconv"
	"strings"
	"time"
)

// Session states set by protocol-control commands. Client closes a pooled
// Conn on release when any state bit is set.
const (
	stateWatch   uint8 = 1 << iota // after WATCH, until EXEC, DISCARD, or UNWATCH
	stateChanged                   // after SELECT, AUTH, CLIENT SETNAME, etc.
	stateKill                      // after CLIENT KILL or a watched Conn from WithDialer
)

// Flags describing the call site for command validation and protocol-control tracking.
const (
	checkSingleClient uint8 = 1 << iota // single-command Client method
	checkInWatch                        // inside Watch callback
	checkInTx                           // inside Tx callback
	checkQueued                         // Pipeline.Send or Tx.Send
)

// errClientReply refuses CLIENT REPLY OFF and SKIP: every method here reads
// the reply of its command.
var errClientReply = refuse("CLIENT REPLY OFF or SKIP, as every method here reads the reply of its command", "not supported")

// specialLengths has a bit (1 << (len-4)) for each command inspected by
// refusedOwn or trackControl, indexed by a 2-byte case-folded prefix hash.
// All inspected commands have length 4..12, so shorter commands (GET, SET, DEL)
// skip the table lookup and common commands (HMGET, SADD, EVAL, RPUSH) do not
// collide with inspected commands.
var specialLengths = func() (lengths [256]uint16) {
	for _, cmd := range []string{
		"MULTI", "EXEC", "DISCARD", "MONITOR", "WATCH", "UNWATCH",
		"SUBSCRIBE", "PSUBSCRIBE", "UNSUBSCRIBE", "PUNSUBSCRIBE", "SSUBSCRIBE", "SUNSUBSCRIBE",
		"SYNC", "PSYNC", "REPLCONF",
		"AUTH", "ASKING", "CLIENT", "HELLO", "QUIT", "RESET",
		"READONLY", "READWRITE", "SELECT", "SCRIPT", "WAIT", "WAITAOF",
	} {
		if len(cmd) < 4 || len(cmd) > 12 {
			panic("redisgo: specialLengths length out of range: " + cmd)
		}
		lengths[specialHash(cmd[0], cmd[1])] |= 1 << (len(cmd) - 4)
	}
	return lengths
}()

func specialHash(b0, b1 byte) uint8 {
	return (b0|0x20)<<2 ^ (b1 | 0x20)
}

func isSpecialCmd(name string) bool {
	return uint(len(name)-4) <= 8 &&
		specialLengths[specialHash(name[0], name[1])]&(1<<uint(len(name)-4)) != 0
}

// trackControl returns the session state that cmd sets on its connection, or
// the refusal of cmd at the call site that flags describe: in a Client method
// that runs one command, any state change is one, see sessionError.
//
//go:noinline
func trackControl(cmd string, args []any, flags uint8) (uint8, error) {
	state, err := controlState(cmd, args, flags)
	if state != 0 && flags&checkSingleClient != 0 {
		return 0, sessionError(cmd, args)
	}
	return state, err
}

func controlState(cmd string, args []any, flags uint8) (uint8, error) {
	switch cmd[0] | 0x20 { // lower case
	case 'a':
		if isAny(cmd, "AUTH", "ASKING") {
			return stateChanged, nil
		}
	case 'c':
		if is(cmd, "CLIENT") {
			return trackClient(args)
		}
	case 'h':
		if is(cmd, "HELLO") {
			return trackHello(args)
		}
	case 'q':
		if is(cmd, "QUIT") {
			return stateChanged, nil
		}
	case 'r':
		if is(cmd, "RESET") {
			if flags&checkInWatch != 0 {
				return 0, errResetInWatch
			}
			return stateChanged, nil
		}
		if isAny(cmd, "READONLY", "READWRITE") {
			return stateChanged, nil
		}
	case 's':
		if is(cmd, "SELECT") {
			return stateChanged, nil
		}
		if is(cmd, "SCRIPT") {
			var tmp [maxNumLen]byte
			if sub, ok := nthWireArg(args, 0, tmp[:0]); ok && is(trimNUL(sub), "DEBUG") {
				return stateChanged, nil
			}
		}
	case 'w':
		if flags&checkSingleClient != 0 && isAny(cmd, "WAIT", "WAITAOF") {
			return 0, errWriteWait
		}
	}
	return 0, nil
}

func trackHello(args []any) (uint8, error) {
	var tmp [maxNumLen]byte
	arg0, ok := nthWireArg(args, 0, tmp[:0])
	if !ok {
		return 0, nil
	}
	if ver, ok := parseDecimal(sb(arg0)); ok && ver != 2 {
		return 0, errRESP3
	}
	if arg1, ok := nthWireArg(args, 1, tmp[:0]); ok && isAny(trimNUL(arg1), "AUTH", "SETNAME") {
		return stateChanged, nil
	}
	return 0, nil
}

func trackClient(args []any) (uint8, error) {
	var tmp [maxNumLen]byte
	sub, ok := nthWireArg(args, 0, tmp[:0])
	if !ok {
		return 0, nil
	}
	sub = trimNUL(sub)
	switch {
	case isAny(sub, "SETNAME", "SETINFO", "CACHING", "NO-EVICT", "NO-TOUCH", "TRACKING"):
		return stateChanged, nil
	case is(sub, "KILL"):
		return stateChanged | stateKill, nil
	case is(sub, "REPLY"):
		if mode, ok := nthWireArg(args, 1, tmp[:0]); ok && isAny(trimNUL(mode), "OFF", "SKIP") {
			return 0, errClientReply
		}
	}
	return 0, nil
}

// trimNUL trims at the first NUL byte for compatibility with Redis < 7, which
// compared CLIENT and SCRIPT subcommands as NUL-terminated C strings.
func trimNUL(s string) string {
	if i := strings.IndexByte(s, 0); i >= 0 {
		return s[:i]
	}
	return s
}

// nthWireArg returns the encoded RESP2 wire text of the i-th flattened argument
// in args, using buf as scratch for numeric or duration formatting.
func nthWireArg(args []any, i int, buf []byte) (string, bool) {
	s, _, ok := nthWireArgAt(args, i, 0, buf)
	return s, ok
}

func nthWireArgAt(args []any, i, depth int, buf []byte) (string, int, bool) {
	if i < 0 {
		return "", -1, false
	}
	for _, a := range args {
		switch v := a.(type) {
		case string:
			if i == 0 {
				return v, 0, true
			}
			i--
		case []byte:
			if i == 0 {
				return ss(v), 0, true
			}
			i--
		case []string:
			if i < len(v) {
				return v[i], 0, true
			}
			i -= len(v)
		case [][]byte:
			if i < len(v) {
				return ss(v[i]), 0, true
			}
			i -= len(v)
		case []bool:
			if i < len(v) {
				if v[i] {
					return "1", 0, true
				}
				return "0", 0, true
			}
			i -= len(v)
		case []int:
			if i < len(v) {
				return ss(strconv.AppendInt(buf[:0], int64(v[i]), 10)), 0, true
			}
			i -= len(v)
		case []int32:
			if i < len(v) {
				return ss(strconv.AppendInt(buf[:0], int64(v[i]), 10)), 0, true
			}
			i -= len(v)
		case []int64:
			if i < len(v) {
				return ss(strconv.AppendInt(buf[:0], v[i], 10)), 0, true
			}
			i -= len(v)
		case []uint32:
			if i < len(v) {
				return ss(strconv.AppendUint(buf[:0], uint64(v[i]), 10)), 0, true
			}
			i -= len(v)
		case []uint64:
			if i < len(v) {
				return ss(strconv.AppendUint(buf[:0], v[i], 10)), 0, true
			}
			i -= len(v)
		case []float32:
			if i < len(v) {
				return ss(appendFloat(buf[:0], float64(v[i]), 32)), 0, true
			}
			i -= len(v)
		case []float64:
			if i < len(v) {
				return ss(appendFloat(buf[:0], v[i], 64)), 0, true
			}
			i -= len(v)
		case flatArgs:
			s, rem, ok := nthWireArgAt(v, i, depth, buf)
			if ok || rem < 0 {
				return s, rem, ok
			}
			i = rem
		case []any:
			if depth >= maxArgDepth {
				return "", -1, false
			}
			s, rem, ok := nthWireArgAt(v, i, depth+1, buf)
			if ok || rem < 0 {
				return s, rem, ok
			}
			i = rem
		default:
			if i == 0 {
				s, ok := scalarWireText(a, buf)
				return s, 0, ok
			}
			i--
		}
	}
	return "", i, false
}

func scalarWireText(a any, buf []byte) (string, bool) {
	switch v := a.(type) {
	case bool:
		if v {
			return "1", true
		}
		return "0", true
	case int:
		return ss(strconv.AppendInt(buf[:0], int64(v), 10)), true
	case int8:
		return ss(strconv.AppendInt(buf[:0], int64(v), 10)), true
	case int16:
		return ss(strconv.AppendInt(buf[:0], int64(v), 10)), true
	case int32:
		return ss(strconv.AppendInt(buf[:0], int64(v), 10)), true
	case int64:
		return ss(strconv.AppendInt(buf[:0], v, 10)), true
	case uint:
		return ss(strconv.AppendUint(buf[:0], uint64(v), 10)), true
	case uint8:
		return ss(strconv.AppendUint(buf[:0], uint64(v), 10)), true
	case uint16:
		return ss(strconv.AppendUint(buf[:0], uint64(v), 10)), true
	case uint32:
		return ss(strconv.AppendUint(buf[:0], uint64(v), 10)), true
	case uint64:
		return ss(strconv.AppendUint(buf[:0], v, 10)), true
	case float32:
		return ss(appendFloat(buf[:0], float64(v), 32)), true
	case float64:
		return ss(appendFloat(buf[:0], v, 64)), true
	case Seconds:
		return ss(strconv.AppendInt(buf[:0], int64(time.Duration(v)/time.Second), 10)), true
	case Milliseconds:
		return ss(strconv.AppendInt(buf[:0], int64(time.Duration(v)/time.Millisecond), 10)), true
	}
	return "", false
}

func isAny(cmd string, names ...string) bool {
	for _, name := range names {
		if is(cmd, name) {
			return true
		}
	}
	return false
}

func is(cmd, name string) bool {
	return len(cmd) == len(name) && strings.EqualFold(cmd, name)
}
