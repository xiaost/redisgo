// Package redistest provides an in-memory RESP2 mock server for testing code
// that uses [github.com/xiaost/redisgo] without starting Redis or binding
// sockets.
//
// Call [NewServer] with a command handler (or nil to record commands and reply
// +OK), connect a real [*redisgo.Client] with [Server.Client] or
// [Server.Dialer], and inspect received wire commands with [Server.Commands].
package redistest

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/xiaost/redisgo"
)

type replyKind uint8

const (
	replyDefault replyKind = iota
	replyStatus
	replyBulk
	replyInt
	replyNil
	replyNilArray
	replyArray
	replyErr
	replyClose
)

// Reply is a RESP2 reply returned by a [Server] handler.
//
// The zero value Reply{} delegates protocol-control commands (AUTH, SELECT,
// CLIENT SETNAME, PING, MULTI/EXEC/DISCARD/WATCH/UNWATCH,
// SUBSCRIBE/PSUBSCRIBE/UNSUBSCRIBE/PUNSUBSCRIBE, MONITOR) to default server
// handling and replies with an error ("-ERR redistest: unhandled command") for
// unstubbed commands when the handler is non-nil.
type Reply struct {
	kind  replyKind
	s     string
	b     []byte
	n     int64
	elems []Reply
}

var (
	// OK is the simple string reply "+OK".
	OK = Status("OK")
	// Nil is the null bulk string reply "$-1\r\n".
	Nil = Reply{kind: replyNil}
	// NilArray is the null array reply "*-1\r\n".
	NilArray = Reply{kind: replyNilArray}
	// CloseConn instructs the Server to close the current connection without
	// sending a reply, simulating a sudden disconnect or broken connection.
	CloseConn = Reply{kind: replyClose}
)

// Status returns a RESP2 simple string reply ("+s\r\n").
// It panics if s contains CR or LF.
func Status(s string) Reply {
	if strings.ContainsAny(s, "\r\n") {
		panic("redistest.Status: simple string contains CR or LF")
	}
	return Reply{kind: replyStatus, s: s}
}

// Bulk returns a RESP2 bulk string reply for s.
func Bulk(s string) Reply {
	return Reply{kind: replyBulk, s: s}
}

// BulkBytes returns a RESP2 bulk string reply copied from b.
func BulkBytes(b []byte) Reply {
	return Reply{kind: replyBulk, b: slices.Clone(b)}
}

// Int returns a RESP2 integer reply (":n\r\n").
func Int(n int64) Reply {
	return Reply{kind: replyInt, n: n}
}

// Array returns a RESP2 array reply containing elems.
// Array() encodes an empty array ("*0\r\n").
// It panics if any element is the zero Reply{} or [CloseConn].
func Array(elems ...Reply) Reply {
	for _, elem := range elems {
		if elem.kind == replyDefault || elem.kind == replyClose {
			panic("redistest.Array: element must be a concrete Reply, not zero Reply{} or CloseConn")
		}
	}
	return Reply{kind: replyArray, elems: slices.Clone(elems)}
}

// Err returns a RESP2 error reply ("-msg\r\n"), such as Err("WRONGTYPE ...").
// It panics if msg contains CR or LF.
func Err(msg string) Reply {
	if strings.ContainsAny(msg, "\r\n") {
		panic("redistest.Err: error message contains CR or LF")
	}
	return Reply{kind: replyErr, s: msg}
}

var errUnhandled = Err("ERR redistest: unhandled command")

func encodeReply(dst []byte, r Reply) []byte {
	switch r.kind {
	case replyStatus:
		dst = append(dst, '+')
		dst = append(dst, r.s...)
		return append(dst, '\r', '\n')
	case replyBulk:
		dst = append(dst, '$')
		if r.b != nil {
			dst = strconv.AppendInt(dst, int64(len(r.b)), 10)
			dst = append(dst, '\r', '\n')
			dst = append(dst, r.b...)
		} else {
			dst = strconv.AppendInt(dst, int64(len(r.s)), 10)
			dst = append(dst, '\r', '\n')
			dst = append(dst, r.s...)
		}
		return append(dst, '\r', '\n')
	case replyInt:
		dst = append(dst, ':')
		dst = strconv.AppendInt(dst, r.n, 10)
		return append(dst, '\r', '\n')
	case replyNil:
		return append(dst, "$-1\r\n"...)
	case replyNilArray:
		return append(dst, "*-1\r\n"...)
	case replyArray:
		dst = append(dst, '*')
		dst = strconv.AppendInt(dst, int64(len(r.elems)), 10)
		dst = append(dst, '\r', '\n')
		for _, elem := range r.elems {
			if elem.kind == replyDefault || elem.kind == replyClose {
				panic("redistest.Array: element must be a concrete Reply, not zero Reply{} or CloseConn")
			}
			dst = encodeReply(dst, elem)
		}
		return dst
	case replyErr:
		dst = append(dst, '-')
		dst = append(dst, r.s...)
		return append(dst, '\r', '\n')
	default:
		panic("redistest: cannot encode zero or control Reply")
	}
}

// Server is an in-memory RESP2 Redis mock server.
// Close it when done; Server is safe for concurrent use.
type Server struct {
	handler func(cmd []string) Reply

	mu     sync.Mutex
	closed bool
	cmds   [][]string
	conns  map[*serverConn]struct{}
}

type serverConn struct {
	s       *Server
	nc      *memConn
	wmu     sync.Mutex
	inTx    bool
	queued  [][]string
	monitor bool
	chans   map[string]struct{}
	pats    map[string]struct{}
}

// NewServer creates and starts an in-memory RESP2 mock server.
//
// handler may be called concurrently across pooled connections and may block
// (for example, to test [redisgo.Command.Blocking] cancellation or
// [redisgo.WithReadTimeout]).
//
// If handler is nil, protocol-control commands (AUTH, SELECT, CLIENT SETNAME,
// PING, MULTI/EXEC/DISCARD/WATCH/UNWATCH,
// SUBSCRIBE/PSUBSCRIBE/UNSUBSCRIBE/PUNSUBSCRIBE, MONITOR) use default protocol
// handling and all other commands reply [OK].
//
// If handler is non-nil, returning zero Reply{} delegates control commands to
// default handling and replies "-ERR redistest: unhandled command" for other
// commands; returning any non-zero Reply overrides even control commands (such
// as returning [NilArray] on "EXEC" to test [redisgo.ErrTxAborted]). Inside MULTI,
// queued commands reply "+QUEUED" without calling handler, and EXEC runs
// handler for each queued command unless handler overrides "EXEC" itself.
func NewServer(handler func(cmd []string) Reply) *Server {
	return &Server{
		handler: handler,
		conns:   make(map[*serverConn]struct{}),
	}
}

// Dialer returns a [redisgo.NetDialFunc] that dials in-memory connections to s,
// for use with [redisgo.WithNetDialer] in [redisgo.Open], [redisgo.OpenURL],
// [redisgo.Dial], or [redisgo.DialURL].
func (s *Server) Dialer() redisgo.NetDialFunc {
	return func(ctx context.Context, _, _ string) (net.Conn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return nil, net.ErrClosed
		}
		clientNC, serverNC := newMemConnPair()
		sc := &serverConn{
			s:     s,
			nc:    serverNC,
			chans: make(map[string]struct{}),
			pats:  make(map[string]struct{}),
		}
		s.conns[sc] = struct{}{}
		s.mu.Unlock()

		go sc.serve()
		return clientNC, nil
	}
}

// Client opens a [*redisgo.Client] wired to s with [redisgo.WithNetDialer]
// appended last after opts. It panics on invalid options, [redisgo.WithDialer],
// or [redisgo.WithTLSConfig] (the in-memory server speaks plain RESP2).
// Close the returned Client and Server when done.
func (s *Server) Client(opts ...redisgo.Option) *redisgo.Client {
	for _, opt := range opts {
		if opt != nil && reflect.TypeOf(opt).Name() == "tlsOption" {
			panic("redistest.Server.Client: WithTLSConfig is not supported by the plain RESP2 mock server")
		}
	}
	all := make([]redisgo.Option, len(opts)+1)
	copy(all, opts)
	all[len(opts)] = redisgo.WithNetDialer(s.Dialer())
	c, err := redisgo.Open("127.0.0.1:6379", all...)
	if err != nil {
		panic("redistest.Server.Client: " + err.Error())
	}
	return c
}

// Close stops accepting new connections and closes all active connections.
// Calling Close more than once is a no-op.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	conns := make([]*serverConn, 0, len(s.conns))
	for sc := range s.conns {
		conns = append(conns, sc)
	}
	s.mu.Unlock()

	for _, sc := range conns {
		sc.nc.Close()
	}
	return nil
}

// Commands returns a copy of all commands received by s in arrival order.
func (s *Server) Commands() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]string, len(s.cmds))
	for i, cmd := range s.cmds {
		out[i] = slices.Clone(cmd)
	}
	return out
}

// Reset clears the recorded command log returned by [Server.Commands] without
// affecting open connections, subscriptions, or transaction state.
func (s *Server) Reset() {
	s.mu.Lock()
	s.cmds = nil
	s.mu.Unlock()
}

// Message pushes a Pub/Sub message ("message", channel, payload) to every
// active connection currently subscribed to channel via SUBSCRIBE.
func (s *Server) Message(channel, payload string) {
	frame := encodeReply(nil, Array(Bulk("message"), Bulk(channel), Bulk(payload)))
	s.mu.Lock()
	var targets []*serverConn
	for sc := range s.conns {
		if _, ok := sc.chans[channel]; ok {
			targets = append(targets, sc)
		}
	}
	s.mu.Unlock()
	for _, sc := range targets {
		_ = sc.writeRaw(frame)
	}
}

// PMessage pushes a pattern Pub/Sub message ("pmessage", pattern, channel,
// payload) to every active connection currently subscribed to pattern via
// PSUBSCRIBE.
func (s *Server) PMessage(pattern, channel, payload string) {
	frame := encodeReply(nil, Array(Bulk("pmessage"), Bulk(pattern), Bulk(channel), Bulk(payload)))
	s.mu.Lock()
	var targets []*serverConn
	for sc := range s.conns {
		if _, ok := sc.pats[pattern]; ok {
			targets = append(targets, sc)
		}
	}
	s.mu.Unlock()
	for _, sc := range targets {
		_ = sc.writeRaw(frame)
	}
}

// MonitorLine pushes a MONITOR simple string line ("+line\r\n") to every
// active connection currently in MONITOR mode. It panics if line contains CR
// or LF.
func (s *Server) MonitorLine(line string) {
	frame := encodeReply(nil, Status(line))
	s.mu.Lock()
	var targets []*serverConn
	for sc := range s.conns {
		if sc.monitor {
			targets = append(targets, sc)
		}
	}
	s.mu.Unlock()
	for _, sc := range targets {
		_ = sc.writeRaw(frame)
	}
}

func (s *Server) record(cmd []string) {
	s.mu.Lock()
	s.cmds = append(s.cmds, slices.Clone(cmd))
	s.mu.Unlock()
}

func (sc *serverConn) writeRaw(b []byte) error {
	sc.wmu.Lock()
	defer sc.wmu.Unlock()
	_, err := sc.nc.Write(b)
	return err
}

func (sc *serverConn) writeReply(r Reply) error {
	if r.kind == replyClose {
		sc.nc.Close()
		return net.ErrClosed
	}
	return sc.writeRaw(encodeReply(nil, r))
}

func (sc *serverConn) serve() {
	defer func() {
		sc.nc.Close()
		sc.s.mu.Lock()
		delete(sc.s.conns, sc)
		sc.s.mu.Unlock()
	}()

	br := bufio.NewReader(sc.nc)
	for {
		cmd, err := readRESPCommand(br)
		if err != nil {
			return
		}
		sc.s.record(cmd)
		if !sc.handle(cmd) {
			return
		}
	}
}

func (sc *serverConn) handle(cmd []string) bool {
	upper := strings.ToUpper(cmd[0])

	if sc.inTx {
		switch upper {
		case "EXEC":
			queued := sc.queued
			sc.inTx = false
			sc.queued = nil
			if sc.s.handler != nil {
				if r := sc.s.handler(slices.Clone(cmd)); r.kind != replyDefault {
					return sc.writeReply(r) == nil
				}
			}
			results := make([]Reply, len(queued))
			for i, qcmd := range queued {
				r := sc.evalCommand(qcmd)
				if r.kind == replyClose {
					sc.nc.Close()
					return false
				}
				results[i] = r
			}
			return sc.writeReply(Array(results...)) == nil
		case "DISCARD":
			sc.inTx = false
			sc.queued = nil
			if sc.s.handler != nil {
				if r := sc.s.handler(slices.Clone(cmd)); r.kind != replyDefault {
					return sc.writeReply(r) == nil
				}
			}
			return sc.writeReply(OK) == nil
		case "MULTI":
			if sc.s.handler != nil {
				if r := sc.s.handler(slices.Clone(cmd)); r.kind != replyDefault {
					return sc.writeReply(r) == nil
				}
			}
			return sc.writeReply(Err("ERR MULTI calls can not be nested")) == nil
		default:
			sc.queued = append(sc.queued, slices.Clone(cmd))
			return sc.writeReply(Status("QUEUED")) == nil
		}
	}

	if sc.s.handler != nil {
		if r := sc.s.handler(slices.Clone(cmd)); r.kind != replyDefault {
			return sc.writeReply(r) == nil
		}
	}

	switch upper {
	case "PING":
		if len(cmd) > 1 {
			return sc.writeReply(Bulk(cmd[1])) == nil
		}
		return sc.writeReply(Status("PONG")) == nil
	case "AUTH", "SELECT", "WATCH", "UNWATCH":
		return sc.writeReply(OK) == nil
	case "CLIENT":
		if len(cmd) >= 2 && strings.EqualFold(cmd[1], "SETNAME") {
			return sc.writeReply(OK) == nil
		}
		if sc.s.handler == nil {
			return sc.writeReply(OK) == nil
		}
		return sc.writeReply(errUnhandled) == nil
	case "MULTI":
		sc.inTx = true
		sc.queued = nil
		return sc.writeReply(OK) == nil
	case "EXEC":
		return sc.writeReply(Err("ERR EXEC without MULTI")) == nil
	case "DISCARD":
		return sc.writeReply(Err("ERR DISCARD without MULTI")) == nil
	case "MONITOR":
		sc.s.mu.Lock()
		sc.monitor = true
		ok := sc.writeReply(OK) == nil
		sc.s.mu.Unlock()
		return ok
	case "SUBSCRIBE":
		return sc.handleSub(cmd[1:], false, true)
	case "PSUBSCRIBE":
		return sc.handleSub(cmd[1:], true, true)
	case "UNSUBSCRIBE":
		return sc.handleSub(cmd[1:], false, false)
	case "PUNSUBSCRIBE":
		return sc.handleSub(cmd[1:], true, false)
	default:
		if sc.s.handler == nil {
			return sc.writeReply(OK) == nil
		}
		return sc.writeReply(errUnhandled) == nil
	}
}

func (sc *serverConn) evalCommand(cmd []string) Reply {
	if sc.s.handler != nil {
		if r := sc.s.handler(slices.Clone(cmd)); r.kind != replyDefault {
			return r
		}
	}
	upper := strings.ToUpper(cmd[0])
	switch upper {
	case "PING":
		if len(cmd) > 1 {
			return Bulk(cmd[1])
		}
		return Status("PONG")
	case "AUTH", "SELECT", "WATCH", "UNWATCH":
		return OK
	case "CLIENT":
		if len(cmd) >= 2 && strings.EqualFold(cmd[1], "SETNAME") {
			return OK
		}
	}
	if sc.s.handler == nil {
		return OK
	}
	return errUnhandled
}

func (sc *serverConn) handleSub(names []string, pattern, add bool) bool {
	kind := "subscribe"
	if pattern && add {
		kind = "psubscribe"
	} else if !pattern && !add {
		kind = "unsubscribe"
	} else if pattern && !add {
		kind = "punsubscribe"
	}

	sc.s.mu.Lock()
	set := sc.chans
	if pattern {
		set = sc.pats
	}
	var frames []byte
	if !add && len(names) == 0 {
		if len(set) == 0 {
			total := int64(len(sc.chans) + len(sc.pats))
			frames = encodeReply(frames, Array(Bulk(kind), Nil, Int(total)))
		} else {
			keys := make([]string, 0, len(set))
			for k := range set {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, k := range keys {
				delete(set, k)
				total := int64(len(sc.chans) + len(sc.pats))
				frames = encodeReply(frames, Array(Bulk(kind), Bulk(k), Int(total)))
			}
		}
	} else {
		for _, name := range names {
			if add {
				set[name] = struct{}{}
			} else {
				delete(set, name)
			}
			total := int64(len(sc.chans) + len(sc.pats))
			frames = encodeReply(frames, Array(Bulk(kind), Bulk(name), Int(total)))
		}
	}
	ok := sc.writeRaw(frames) == nil
	sc.s.mu.Unlock()
	return ok
}

func readRESPCommand(br *bufio.Reader) ([]string, error) {
	line, err := readLineCRLF(br)
	if err != nil {
		return nil, err
	}
	if len(line) == 0 {
		return nil, errors.New("redistest: empty command")
	}
	if line[0] != '*' {
		fields := strings.Fields(string(line))
		if len(fields) == 0 {
			return nil, errors.New("redistest: empty inline command")
		}
		return fields, nil
	}
	n, err := strconv.Atoi(string(line[1:]))
	if err != nil || n <= 0 {
		return nil, errors.New("redistest: invalid multibulk length")
	}
	cmd := make([]string, n)
	for i := range n {
		hdr, err := readLineCRLF(br)
		if err != nil {
			return nil, err
		}
		if len(hdr) < 2 || hdr[0] != '$' {
			return nil, errors.New("redistest: expected bulk string header")
		}
		size, err := strconv.Atoi(string(hdr[1:]))
		if err != nil || size < 0 {
			return nil, errors.New("redistest: invalid bulk length")
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(br, buf); err != nil {
			return nil, err
		}
		if buf[size] != '\r' || buf[size+1] != '\n' {
			return nil, errors.New("redistest: invalid bulk terminator")
		}
		cmd[i] = string(buf[:size])
	}
	return cmd, nil
}

func readLineCRLF(br *bufio.Reader) ([]byte, error) {
	line, err := br.ReadBytes('\n')
	if err != nil {
		return nil, err
	}
	if len(line) < 2 || line[len(line)-2] != '\r' {
		return nil, errors.New("redistest: missing CRLF")
	}
	return line[:len(line)-2], nil
}
