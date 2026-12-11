package redisgo

import (
	"bufio"
	"context"
	"errors"
	"iter"
	"math"
	"net"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Conn represents a single Redis connection.
//
// A Conn is not safe for concurrent use. Use Client to share connections
// safely across goroutines. An I/O, timeout, or protocol error closes the
// Conn; Err reports it.
type Conn struct {
	conn  net.Conn
	br    reader
	bw    bufio.Writer
	cmd   []byte      // scratch for commands larger than bw (up to maxCmdBuf)
	reply Reply       // scratch for single commands and scoped callbacks
	pipe  Pipeline    // scratch for Client.Pipeline and Conn.Pipeline
	tx    transaction // scratch for Client.Tx and Conn.Tx

	err    error // what a call gets: *closedError after a fatal error, ErrClosed after Close, errReturned in the pool
	closed bool
	quiet  bool   // pipe.err is of a Send that returns none, and no call returned it yet, see settle
	hold   uint8  // who keeps other callers off the conn, see holdReply
	pd     int    // commands from Send still awaiting their complete reply
	writes uint64 // incremented whenever bytes are written to conn
	state  uint8  // session state changed by commands, see track
	scoped bool   // a Client lent c for more than one command, see ErrSessionCommand
	pushes *pushState

	controlIn  int // replies through the first pending transaction control
	controls   []txControl
	controlBuf [2]txControl // MULTI and EXEC fit without allocating

	wtimeout time.Duration
	wdlset   bool // a write deadline is set on conn

	// Kept by Client, on the pool clock.
	createdAt time.Duration // when it was dialed
	usedAt    time.Duration // when it was last used, see Client.put
	stamped   uint64        // writes at usedAt
	blocked   bool          // a blocking command was sent since usedAt

	blockIn int // replies to read until the one to the last blocking command, see blocks

	// The contexts whose end interrupts the wait for the reply to a blocking
	// command, see awaitStart: ctx of the method of c and cctx of the
	// Client call that borrowed c.
	// And owner, which ends when the Client of c is closed: it calls
	// interrupt then, until disown is called.
	ctx, cctx, owner context.Context
	disown           func() bool
	amu              sync.Mutex // orders awaiting and the interrupts of a read
	awaiting         bool       // c waits for a reply in await
	watched          bool       // RecvReply watches ctx, which await need not then
}

// NewConn wraps an existing net.Conn as a Redis Conn. It sends no handshake;
// use Dial for AUTH and SELECT.
func NewConn(nc net.Conn, ops ...ConnOption) (*Conn, error) {
	if isNilConn(nc) {
		return nil, errors.New("redisgo: nil net.Conn")
	}
	if len(ops) == 0 {
		return newConn(nc, defaultConnOptions), nil
	}
	o, err := applyConnOptions(defaultConnOptions, ops)
	if err != nil {
		return nil, err
	}
	return newConn(nc, o), nil
}

// isNilConn reports whether nc is nil, or holds a nil pointer, as that of a
// dial that failed: its methods would panic.
func isNilConn(nc net.Conn) bool {
	if nc == nil {
		return true
	}
	v := reflect.ValueOf(nc)
	return v.Kind() == reflect.Pointer && v.IsNil()
}

func newConn(nc net.Conn, o connOptions) *Conn {
	var c Conn
	c.conn = nc
	c.br.init(nc, bufSize(o.rbuf, defaultConnOptions.rbuf))
	c.br.timeout = o.rtimeout
	c.bw = *bufio.NewWriterSize(nc, bufSize(o.wbuf, defaultConnOptions.wbuf))
	c.wtimeout = o.wtimeout
	return &c
}

// bufSize returns sz, or def if sz is not positive.
func bufSize(sz, def int) int {
	if sz <= 0 {
		return def
	}
	return sz
}

// resizeBuffers applies new read and write buffer sizes to c between replies.
func (c *Conn) resizeBuffers(rbuf, wbuf int) error {
	c.br.resize(bufSize(rbuf, defaultConnOptions.rbuf))
	if wbuf = bufSize(wbuf, defaultConnOptions.wbuf); wbuf != c.bw.Size() {
		// The writer is replaced, which would drop or send early what it holds.
		if c.bw.Buffered() > 0 {
			return errors.New("redisgo: cannot resize the write buffer of a Conn with unsent commands")
		}
		c.bw = *bufio.NewWriterSize(c.conn, wbuf)
	}
	return nil
}

// NetConn returns the underlying net.Conn, or nil if c is nil.
// Conn manages read and write deadlines on it as needed.
func (c *Conn) NetConn() net.Conn {
	if c == nil {
		return nil
	}
	return c.conn
}

// Close closes the underlying network connection without flushing buffered
// commands. Calling Close more than once is a no-op and returns nil.
func (c *Conn) Close() error {
	if c == nil || c.closed || c.err == errReturned {
		return nil
	}
	if c.err == nil {
		c.err = ErrClosed
	}
	c.closed = true
	return c.conn.Close()
}

// Err returns the fatal error that closed c, as the call that it failed
// returned it, or ErrClosed if c is nil or was closed by Close. Once Err is
// non-nil, the connection cannot be reused: every call returns ErrClosed,
// with that error as the reason.
func (c *Conn) Err() error {
	if c == nil {
		return ErrClosed
	}
	if ce, ok := c.err.(*closedError); ok {
		return ce.reason
	}
	return c.err
}

// dead returns the error of a call on a c that cannot be used. The fatal
// error that closed c was the result of an earlier call, so it is not
// returned again as it is: a later call did not time out.
func (c *Conn) dead() error {
	if c == nil {
		return ErrClosed
	}
	return c.err
}

// closedBy makes err, which a call returns in place of the error that
// closed c, the reason that the calls after it give.
func (c *Conn) closedBy(err error) error {
	if ce, ok := c.err.(*closedError); ok {
		ce.reason = err
	}
	return err
}

// Pending returns the number of commands sent whose replies have not yet been
// received in full. A subscription change counts once until its last
// confirmation. Unsolicited Pub/Sub messages and MONITOR lines do not count.
func (c *Conn) Pending() int {
	if c == nil {
		return 0
	}
	return c.pd
}

func (c *Conn) seterr(err error) error {
	if err == nil {
		return nil
	}
	return c.fail(err)
}

func (c *Conn) fail(err error) error {
	if c.err != nil {
		return c.err
	}
	if c.br.hasLimit && (c.ctx != nil || c.cctx != nil) && c.timedOutByLimit(err) {
		err = context.DeadlineExceeded
	}
	if c.err = err; err != ErrClosed {
		c.err = &closedError{reason: err}
	}
	if !c.closed {
		c.closed = true
		c.conn.Close()
	}
	return err
}

// ctxScope is what a call under a context changed on its Conn, to undo.
type ctxScope struct {
	prevCtx   context.Context
	prevLimit time.Time
	applied   bool // the call set ctx
	limited   bool // and the limit
}

func (c *Conn) enterCtx(ctx context.Context) (ctxScope, error) {
	if c == nil {
		return ctxScope{}, ErrClosed
	}
	if ctx == nil || ctx.Done() == nil {
		return ctxScope{}, nil
	}
	return c.enterCtxSlow(ctx)
}

func (c *Conn) enterCtxSlow(ctx context.Context) (ctxScope, error) {
	if c.err != nil {
		return ctxScope{}, c.err
	}
	if err := ctx.Err(); err != nil {
		return ctxScope{}, err
	}
	scope := ctxScope{prevCtx: c.ctx, applied: true}
	c.ctx = ctx
	if d, ok := ctx.Deadline(); ok && (!c.br.hasLimit || d.Before(c.br.limit)) {
		scope.prevLimit, scope.limited = c.br.limit, true
		c.setLimit(d)
	}
	return scope, nil
}

func (c *Conn) exitCtx(scope ctxScope, err error) error {
	if !scope.applied {
		return err
	}
	return c.exitCtxSlow(scope, err)
}

func (c *Conn) exitCtxSlow(scope ctxScope, err error) error {
	c.ctx = scope.prevCtx
	if scope.limited {
		c.setLimit(scope.prevLimit)
	}
	return err
}

// setLimit makes t, if not zero, bound every read and write of c on top of
// the timeouts, until setLimit is called again.
func (c *Conn) setLimit(t time.Time) {
	c.br.limit = t
	c.br.hasLimit = !t.IsZero()
}

// timedOutByLimit reports whether err is a timeout caused by the limit.
func (c *Conn) timedOutByLimit(err error) bool {
	return c.br.byLimit && errors.Is(err, os.ErrDeadlineExceeded)
}

// Send buffers a command for Redis. Nothing is written to the network until
// Flush or RecvReply is called or the write buffer fills up.
// Send returns ErrInvalidArgType without touching the connection if an arg has
// an unsupported type.
//
// Read each reply with RecvReply. Prefer Pipeline for batching. After sending
// MULTI, wait for its failure or read the reply to EXEC or DISCARD before
// sending Pub/Sub subscription changes or MONITOR.
//
// The first subscription change or MONITOR may follow buffered ordinary
// commands. From that Send onward, read all pending replies (including every
// subscription confirmation) with RecvReply before sending another command;
// otherwise Send returns an error matching [ErrPending] without sending it.
// After MONITOR replies +OK, only read the stream with RecvReply or close c.
//
// Send refuses SUNSUBSCRIBE, with or without channel names, with an error
// matching [ErrPushMode] if c has shard subscriptions. Redis Cluster sends
// indistinguishable notifications when a slot moves. To leave all subscriptions, close c.
// To keep some shard channels, send SSUBSCRIBE for them on a new connection,
// read their confirmations, then close c. The subscriptions can overlap.
func (c *Conn) Send(ctx context.Context, cmd string, args ...any) error {
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return err
	}
	if c.inTx() || c.pipe.n != 0 && c.err == nil {
		return c.exitCtx(scope, ErrPending)
	}
	return c.exitCtx(scope, c.send(cmd, args, sendAny))
}

// Flush writes any buffered commands to Redis.
func (c *Conn) Flush(ctx context.Context) error {
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return err
	}
	if c.inTx() || c.pipe.n != 0 && c.err == nil {
		return c.exitCtx(scope, ErrPending)
	}
	return c.exitCtx(scope, c.flush())
}

// RecvReply flushes buffered commands, receives the next reply from Redis, and
// passes it to fn. The Reply aliases the read buffer and is valid only until
// fn returns. Use it for MONITOR, and for Pub/Sub that reads messages in place
// or changes subscriptions; Client.Subscribe is simpler otherwise.
//
// If Redis replies with a top-level RESP error, RecvReply returns RedisError
// without calling fn. Canceling ctx interrupts the read and closes the Conn;
// watching a ctx that can be canceled allocates on every call. The read
// timeout still applies while a command awaits its reply, including the last
// subscription confirmation. Only an active subscription or MONITOR with no
// commands pending waits for the start of a message without that timeout.
func (c *Conn) RecvReply(ctx context.Context, fn func(r *Reply) error) error {
	if c == nil {
		return ErrClosed
	}
	if fn == nil {
		return errNilFunc
	}
	if c.hold != 0 || c.pipe.n != 0 && c.err == nil {
		return ErrPending
	}
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return err
	}
	if scope.applied || c.cctx != nil && c.cctx.Done() != nil {
		err = c.recvWatched(ctx)
	} else {
		err = c.recv(&c.reply)
	}
	if err != nil {
		c.done()
		return c.exitCtx(scope, err)
	}
	if c.reply.t == ReplyError {
		re := RedisError(c.reply.b)
		c.done()
		return c.exitCtx(scope, re)
	}
	defer c.finishReply(scope)
	c.hold |= holdReply
	return fn(&c.reply)
}

func (c *Conn) recvWatched(ctx context.Context) error {
	watches := c.watchRead(ctx)
	c.watched = true
	err := c.recv(&c.reply)
	c.watched = false
	if canceled := watches.end(); canceled != nil {
		if err == nil && !c.br.broken.Load() {
			c.br.dlset = true
		} else {
			err = canceled
			c.seterr(err)
			c.closedBy(err)
		}
		c.br.canceled.Store(false)
	}
	return err
}

// Pipeline returns a Pipeline bound to c for batching commands and reading
// their replies without allocating a Reply per command. It returns ErrPending
// if c already has unread pending replies from earlier Send calls.
// The Pipeline uses ctx for all its I/O; read or Drain every reply before
// using c for anything else. A Conn has one Pipeline, which a later call
// resets: if a Send of it failed and no call has returned that error, this
// one does.
func (c *Conn) Pipeline(ctx context.Context) (*Pipeline, error) {
	if err := c.dead(); err != nil {
		return nil, err
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if c.pd > 0 || c.hold != 0 {
		return nil, ErrPending
	}
	if c.quiet { // or it is lost with the Pipeline that kept it
		c.quiet = false
		return nil, &sendError{c.pipe.err}
	}
	return c.startPipeline(ctx), nil
}

// Tx runs fn inside a Redis MULTI/EXEC transaction on c. See Tx for commit
// and abort rules.
func (c *Conn) Tx(ctx context.Context, fn func(tx *Tx) error) error {
	if fn == nil {
		return errNilFunc
	}
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return err
	}
	return c.exitCtx(scope, c.runTx(fn))
}

func (c *Conn) runTx(fn func(tx *Tx) error) error {
	if err := c.dead(); err != nil {
		return err
	}
	if c.pd > 0 || c.hold != 0 || c.bw.Buffered() != 0 {
		return ErrPending
	}
	if c.state&statePush != 0 {
		return ErrPushMode
	}
	if c.state&stateMulti != 0 {
		return errTxInProgress
	}
	c.tx = transaction{
		Tx:         Tx{c: c, id: c.tx.id},
		inner:      c.ctx,
		cancelable: c.ctx != nil || c.cctx != nil && c.cctx.Done() != nil,
		preState:   c.state,
		local:      true,
	}
	if err := c.tx.contextErr(); err != nil {
		c.endTx()
		return err
	}
	if err := c.trackControl(txMulti, "MULTI", nil); err != nil {
		c.endTx()
		return err
	}
	c.pd++
	c.bw.Reset(&c.tx)
	c.hold |= holdTx
	completed := false
	defer func() {
		if !completed {
			c.endTx()
			c.Close()
		}
	}()
	err := fn(&c.tx.Tx)
	if !c.tx.done {
		if err == nil && c.tx.err == nil {
			err = c.tx.Exec()
		} else {
			if err == nil {
				err = c.tx.err
			}
			_ = c.tx.Discard()
		}
	} else if err == nil {
		err = c.tx.Err()
	}
	if c.state&stateMulti != 0 && c.err == nil {
		c.seterr(errTxOpen)
		if err == nil {
			err = errTxOpen
		}
	}
	c.endTx()
	completed = true
	return err
}

// How send treats a command.
const (
	sendAny   uint8 = iota // Conn.Send: pub/sub and MONITOR are allowed
	sendReply              // one reply per command: those are rejected
	sendIdle               // sendReply on a conn with no reply to read and not held
)

// send is Send. Unless mode is sendAny, the caller relies on one reply per
// command, so pub/sub and MONITOR commands are rejected, as is any command on
// a conn that already entered push mode.
func (c *Conn) send(cmd string, args []any, mode uint8) error {
	if err := c.dead(); err != nil {
		return err
	}
	if p := c.pushes; p != nil {
		switch {
		case c.pd != 0:
			return errPushPending
		case p.monitor:
			return errMonitorActive
		case mode != sendAny:
			return ErrPushMode
		}
	}
	if mode == sendIdle && (c.pd > 0 || c.hold != 0) {
		return ErrPending
	}
	do := mode != sendAny
	n, size, flags, err := argsInfo(args)
	if err != nil {
		return err
	}
	if flags != 0 {
		if err := checkArgs(cmd, args, flags); err != nil {
			return err
		}
	}
	state := c.state
	if err := c.track(cmd, n, args, do); err != nil {
		return err
	}
	if c.state != state && c.cctx != nil && !c.scoped && (c.state^state)&^stateKill != 0 {
		c.state, c.controlIn, c.controls = state, 0, nil // nothing is sent, so no reply is to come
		return sessionError(cmd, args)
	}
	if c.state&statePush != 0 {
		c.sentPush(cmd, n)
	}
	c.pd++
	need := cmdSize(cmd, size)
	if uint(need) <= uint(c.bw.Available()) {
		// The command fits: encode it straight into the spare capacity of
		// the writer. Nothing is flushed, so no write deadline is needed.
		_, err = c.bw.Write(appendCommand(c.bw.AvailableBuffer(), cmd, n, args))
		return c.seterr(err)
	}
	// bufio flushes while writing a command that does not fit
	if err := c.armWrite(); err != nil {
		return c.seterr(err)
	}
	if uint(need) <= uint(c.bw.Size()) {
		// Command fits in an empty write buffer: flush buffered data first
		// and encode directly into it without allocating c.cmd.
		if c.bw.Buffered() > 0 {
			c.writes++
			if err := c.bw.Flush(); err != nil {
				return c.seterr(err)
			}
		}
		_, err = c.bw.Write(appendCommand(c.bw.AvailableBuffer(), cmd, n, args))
		return c.seterr(err)
	}
	if uint(need) <= maxCmdBuf {
		// Pre-size the reusable scratch buffer once so append never reallocates.
		if cap(c.cmd) < need {
			c.cmd = make([]byte, 0, need)
		}
		c.cmd = appendCommand(c.cmd[:0], cmd, n, args)
		c.writes++
		_, err = c.bw.Write(c.cmd)
		return c.seterr(err)
	}
	// Stream commands larger than maxCmdBuf through a pooled chunk buffer.
	c.writes++
	return c.seterr(writeCommand(&c.bw, cmd, n, args))
}

func (c *Conn) flush() error {
	if err := c.dead(); err != nil {
		return err
	}
	if c.bw.Buffered() == 0 {
		return nil
	}
	if err := c.armWrite(); err != nil {
		return c.seterr(err)
	}
	c.writes++
	return c.seterr(c.bw.Flush())
}

// armWrite sets the write deadline before writing to the network, or lifts
// the one of an earlier write if no deadline applies.
func (c *Conn) armWrite() error {
	if c.scoped && c.cctx != nil {
		if err := c.cctx.Err(); err != nil {
			return err
		}
	}
	if c.wtimeout > 0 || c.br.hasLimit || c.wdlset {
		return c.setWriteDeadline()
	}
	return nil
}

func (c *Conn) setWriteDeadline() error {
	t := c.br.deadline(c.wtimeout)
	if err := c.conn.SetWriteDeadline(t); err != nil {
		return err
	}
	c.wdlset = !t.IsZero()
	return nil
}

func (c *Conn) recv(reply *Reply) error {
	if err := c.flush(); err != nil {
		return err
	}
	reply.reset(false)
	c.br.reclaim()
	c.br.disarm() // the read timeout covers this reply only
	if c.br.block != 0 {
		if err := c.awaitStart(); err != nil {
			return c.seterr(err)
		}
	} else if c.pd == 0 && c.pushes != nil && c.pushes.active() && c.br.buffered() == 0 {
		c.br.block = -1
		err := c.awaitStart()
		c.br.block = 0
		if err != nil {
			return c.seterr(err)
		}
	}
	if err := c.read(reply, 0); err != nil {
		return c.seterr(err)
	}
	c.br.drop()
	if c.pushes != nil {
		if complete, err := c.pushes.replied(c.pd, reply); err != nil {
			return c.seterr(err)
		} else if !complete {
			return nil
		}
	}
	c.received(reply)
	return nil
}

func (c *Conn) finishBlock() {
	if c.blockIn--; c.blockIn == 0 {
		c.br.block = 0
	}
}

// awaitStart waits for the start of a reply that a blocking command may delay,
// for as long as the command says on top of the read timeout. The end of the
// context of the call interrupts the wait, and so does closing the Client of
// c. The rest of the reply is read under the read timeout.
func (c *Conn) awaitStart() error {
	if c.br.buffered() > 0 {
		return nil
	}
	var watches readWatches
	if !c.watched {
		watches = c.watchRead(c.ctx)
	}
	if c.owner != nil {
		c.amu.Lock()
		c.awaiting = true
		c.amu.Unlock()
		if c.owner.Err() != nil {
			c.interrupt() // which missed the wait
		}
	}
	c.br.await = true
	err := c.br.fillmore()
	c.br.await = false
	c.br.disarm() // the read timeout alone is for the rest

	canceled := watches.end()
	closed := false
	if c.owner != nil {
		c.amu.Lock()
		c.awaiting = false
		c.amu.Unlock()
		closed = c.owner.Err() != nil
	}
	if canceled != nil || closed {
		c.br.dlset = true // maybe in the past
		c.br.canceled.Store(false)
		if err != nil || c.br.broken.Load() {
			if err = ErrClosed; !closed {
				err = canceled
			}
		}
	}
	return err
}

type readInterrupt struct {
	ctx  context.Context
	stop func() bool
	done chan struct{}
}

type readWatches [2]readInterrupt

func (c *Conn) watchRead(ctx context.Context) (watches readWatches) {
	var done <-chan struct{}
	if ctx != nil {
		done = ctx.Done()
		if done != nil {
			watches[0] = c.interruptOn(ctx)
		}
	}
	if c.cctx != nil {
		if outer := c.cctx.Done(); outer != nil && outer != done {
			watches[1] = c.interruptOn(c.cctx)
		}
	}
	return watches
}

func (watches *readWatches) end() (err error) {
	for _, watch := range watches {
		if watch.stop != nil && !watch.stop() {
			<-watch.done
			if err == nil {
				err = watch.ctx.Err()
			}
		}
	}
	return err
}

func (c *Conn) interruptOn(ctx context.Context) readInterrupt {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		c.amu.Lock()
		c.interruptRead()
		c.amu.Unlock()
		close(done)
	})
	return readInterrupt{ctx, stop, done}
}

// interrupt is called when the Client of c is closed: it ends the wait of c
// for the reply to a blocking command, if there is one.
func (c *Conn) interrupt() {
	c.amu.Lock()
	if c.awaiting {
		c.interruptRead()
	}
	c.amu.Unlock()
}

// interruptRead makes a read of c in another goroutine fail, and those to
// come until canceled is reset. The caller holds amu.
func (c *Conn) interruptRead() {
	c.br.canceled.Store(true)
	if c.conn.SetReadDeadline(time.Unix(1, 0)) != nil {
		c.br.broken.Store(true)
		c.conn.Close() // the only way left to end the read
	}
}

func (c *Conn) received(reply *Reply) {
	if c.pd > 0 {
		c.pd--
	}
	if c.blockIn != 0 || c.controlIn != 0 {
		c.advanceReply(reply)
	}
}

func (c *Conn) advanceReply(reply *Reply) {
	if c.blockIn != 0 {
		c.finishBlock()
	}
	if c.controlIn > 0 {
		if c.controlIn--; c.controlIn == 0 {
			c.finishControl(reply)
			if c.blockIn != 0 && c.queuedInMulti(c.blockIn) {
				c.br.block, c.blockIn = 0, 0
			}
		}
	}
}

// maxLen bounds the bulk string length and array size accepted from the
// server. It matches the default proto-max-bulk-len of Redis (512MB).
const maxLen = 512 << 20

// maxDepth bounds the nesting of arrays.
const maxDepth = 64

// maxArrayPrealloc bounds the array capacity allocated up front from a single
// header, so a bogus header cannot trigger a huge allocation.
const maxArrayPrealloc = 1024

// parseInt parses a RESP integer: an optional '+' or '-' followed by digits.
func parseInt(b []byte) (int64, error) {
	if len(b) > 18 {
		n, err := strconv.ParseInt(ss(b), 10, 64)
		if err != nil {
			return 0, ErrProtocol
		}
		return n, nil
	}
	d := b
	if len(d) > 0 && (d[0] == '-' || d[0] == '+') {
		d = d[1:]
	}
	if len(d) == 0 {
		return 0, ErrProtocol
	}
	var n int64
	for _, ch := range d {
		if ch < '0' || ch > '9' {
			return 0, ErrProtocol
		}
		n = n*10 + int64(ch-'0')
	}
	if b[0] == '-' {
		n = -n
	}
	return n, nil
}

// parseLen parses the length field of a bulk string or array header.
func parseLen(b []byte) (int, error) {
	if len(b) > 0 && b[0] < '0' {
		if ss(b) == "-1" {
			return -1, nil
		}
		return 0, ErrProtocol
	}
	n, err := parseInt(b)
	if err != nil || n < -1 || n > maxLen {
		return 0, ErrProtocol
	}
	return int(n), nil
}

// read reads a reply into r, which is nested in depth arrays.
func (c *Conn) read(r *Reply, depth int) (err error) {
	var b []byte
	b, err = c.br.Readline()
	if err != nil {
		return
	}
	b = b[:len(b)-2] // remove CRLF
	if len(b) == 0 {
		return ErrProtocol
	}
	return c.readAfterHeader(r, b[0], b[1:], depth)
}

func (c *Conn) readAfterHeader(r *Reply, t byte, b []byte, depth int) (err error) {
	var n int
	switch t {
	case '+': // Simple Strings
		if len(b) == 0 {
			r.b = emptyBytes
		} else {
			r.b = b
		}
		r.t = ReplySimpleString
	case '$': // Bulk Strings
		if n, err = parseLen(b); err != nil {
			return
		}
		if n < 0 {
			r.t = ReplyNil
			return
		}
		if depth == 0 && c.br.safe >= 0 {
			c.br.safe = c.br.r // header parsed and not retained
		}
		if r.b, err = c.br.Read(n + 2); err != nil {
			return
		}
		if r.b[n] != cr || r.b[n+1] != lf {
			return ErrProtocol
		}
		if n == 0 {
			r.b = emptyBytes
		} else {
			r.b = r.b[:n:n]
		}
		r.t = ReplyBulkString
	case ':': // Integers
		if r.i, err = parseInt(b); err != nil {
			return
		}
		r.t = ReplyInteger
	case '*': // Arrays
		if n, err = parseLen(b); err != nil {
			return
		}
		if n < 0 {
			r.t = ReplyNil
			return
		}
		if depth >= maxDepth {
			return ErrProtocol
		}
		if depth == 0 && c.br.safe >= 0 {
			c.br.safe = c.br.r // header parsed and not retained
		}
		if r.array == nil || cap(r.array) < n {
			r.array = make([]Reply, 0, min(n, maxArrayPrealloc))
		} else {
			r.unhide(n)
		}
		r.hide = uint32(n)
		for i := 0; i < n; i++ {
			if i < cap(r.array) {
				r.array = r.array[:i+1]
			} else {
				r.array = append(r.array, Reply{})
			}
			if err = c.read(&r.array[i], depth+1); err != nil {
				return
			}
		}
		r.t = ReplyArray
	case '-': // Errors
		if len(b) == 0 {
			r.b = emptyBytes
		} else {
			r.b = b
		}
		r.t = ReplyError
	default:
		err = ErrProtocol
	}
	return
}

// do executes a single synchronous command into c.reply.
// The caller must call c.done() if do returns nil error.
func (c *Conn) do(cmd string, args []any) (*Reply, error) {
	if c == nil {
		return nil, ErrClosed
	}
	if err := c.send(cmd, args, sendIdle); err != nil {
		return nil, err
	}
	if err := c.recv(&c.reply); err != nil {
		c.done()
		return nil, err
	}
	return &c.reply, nil
}

func (c *Conn) doCommand(cmd Command) (*Reply, error) {
	if cmd.script != nil {
		text := cmd.script.src
		if cmd.name == "EVALSHA" {
			text = cmd.script.hash
		}
		return c.do(cmd.name, []any{text, len(cmd.keys), cmd.keys, flatArgs(cmd.args)})
	}
	if cmd.name == "" {
		return nil, errNoCommand
	}
	return c.do(cmd.name, cmd.args)
}

// recvScratch receives a reply into the scratch reply of c.
// The caller must call c.done() if recvScratch returns nil error.
func (c *Conn) recvScratch() (*Reply, error) {
	if c == nil {
		return nil, ErrClosed
	}
	if err := c.recv(&c.reply); err != nil {
		c.done()
		return nil, err
	}
	return &c.reply, nil
}

// A Conn is held, and other callers get ErrPending, while a callback uses its
// scratch reply, which the next read would overwrite along with the buffer it
// aliases, and while a Tx callback runs, since the Tx counts the replies of
// the commands sent.
const (
	holdReply uint8 = 1 << iota // reads are kept off, until done
	holdTx                      // reads and writes are kept off, until endTx
)

// done releases the scratch reply so the read buffer is reused on the next reply.
func (c *Conn) done() {
	c.hold &^= holdReply
	c.reply.release()
}

// endTx ends the Tx callback running on c.
func (c *Conn) endTx() {
	c.bw.Reset(c.conn)
	c.tx = transaction{Tx: Tx{id: c.tx.id + 1}}
	c.hold &^= holdTx
}

// inTx reports whether a Tx callback owns c.
func (c *Conn) inTx() bool {
	return c.hold&holdTx != 0
}

func (c *Conn) finishReply(scope ctxScope) {
	c.done()
	if scope.applied {
		c.exitCtxSlow(scope, nil)
	}
}

// Internal zero-overhead fast paths shared by Conn and Client.

func (c *Conn) doExec(cmd string, args []any) error {
	r, err := c.do(cmd, args)
	if err != nil {
		return err
	}
	switch r.t {
	case ReplyError, ReplyArray:
		err = r.errIn()
	case ReplyNil:
		err = nilReply(cmd)
	}
	c.done()
	return err
}

// nilReply is the error of Exec and Run for a nil reply to cmd: ErrNil, but
// for a script or a function, whose nil is that it returned nothing, which
// says nothing about what it did.
//
//go:noinline
func nilReply(cmd string) error {
	if isAny(cmd, "EVAL", "EVALSHA", "EVAL_RO", "EVALSHA_RO", "FCALL", "FCALL_RO") {
		return nil
	}
	return ErrNil
}

// settle ends a callback of Client that returned err and left something
// undone on c: replies unread, the error of a Send of its Pipeline that no
// call returned, or a MULTI. If err is nil, it flushes what the callback
// sent and reads the replies, as Pipeline.Drain does, so that returning nil
// does not drop commands with the connection, and it returns what makes nil
// untrue: that error of a Send, the first error reply, or that a MULTI is
// open. A transaction after WATCH is not flushed: see txUnread.
func (c *Conn) settle(err error) error {
	defer func() { c.pipe, c.quiet = Pipeline{}, false }()
	if err != nil {
		return err
	}
	var kept error
	if c.quiet {
		kept = c.pipe.err
	}
	if c.err != nil {
		if kept == nil && c.err == ErrClosed {
			if c.pd > 0 {
				return ErrClosed
			}
			if c.state&stateMulti != 0 {
				return errTxOpen
			}
		}
		return kept
	}
	if c.pd > 0 {
		switch {
		case c.txUnread():
			kept = c.unreadTxError(kept)
		case c.state&statePush != 0:
			if kept == nil {
				kept = errPushUnread
			}
		default:
			if c.pipe.n == 0 {
				c.startPipeline(nil)
			}
			c.pipe.n, c.pipe.err = c.pd, kept
			kept = c.pipe.Drain()
		}
	}
	if kept == nil && c.state&stateMulti != 0 {
		return errTxOpen
	}
	return kept
}

func (c *Conn) unreadTxError(sendErr error) error {
	if sendErr != nil {
		return sendErr
	}
	if err := c.cctx.Err(); err != nil {
		return err
	}
	if c.pipe.n > 0 && !c.pipe.borrowed && c.pipe.ctx != nil {
		if err := c.pipe.ctx.Err(); err != nil {
			return err
		}
	}
	return errTxUnread
}

// txUnread reports whether draining c could hide the outcome of a watched
// transaction. An unread control can fail, so a watch is not lifted until
// its end is confirmed. A WATCH sent after a MULTI cannot affect that MULTI.
func (c *Conn) txUnread() bool {
	if c.pd == 0 {
		return false
	}
	watched, inMulti := c.state&stateWatch != 0, c.state&stateMulti != 0
	if watched && inMulti {
		return true
	}
	for _, control := range c.controls {
		switch control.op {
		case txWatch:
			watched = watched || !inMulti
		case txMulti:
			if watched {
				return true
			}
		case txExec, txEnd:
			inMulti = false
		}
	}
	return false
}

func (c *Conn) doOK(cmd string, args []any) (bool, error) {
	r, err := c.do(cmd, args)
	if err != nil {
		return false, err
	}
	ok, err := r.OK()
	c.done()
	return ok, err
}

func (c *Conn) sendSync(cmd string, args []any) error {
	if c == nil {
		return ErrClosed
	}
	return c.send(cmd, args, sendIdle)
}

// readDirectBulk reads an unbuffered bulk string that is oversized for the
// read buffer directly into dst (when appendMode is true) or a freshly
// allocated slice, avoiding a temporary read buffer allocation and second copy.
func (c *Conn) readDirectBulk(n int, dst []byte, appendMode bool) ([]byte, error) {
	if c.br.safe >= 0 {
		c.br.safe = c.br.r
	}
	base := len(dst)
	var out []byte
	if appendMode {
		if cap(dst)-base < n {
			dst = slices.Grow(dst, n)
		}
		dst = dst[:base+n]
		out = dst[base : base+n]
	} else {
		out = make([]byte, n)
		dst = out
	}
	k := copy(out, c.br.bytes())
	c.br.r += k
	if c.br.r == c.br.w {
		c.br.r, c.br.w = 0, 0
	}
	if c.br.safe >= 0 {
		c.br.safe = c.br.r // the copied bytes are not referenced
	}
	if k < n {
		if err := c.br.readFull(out[k:]); err != nil {
			if appendMode {
				return dst[:base], err
			}
			return nil, err
		}
	}
	crlf, err := c.br.Read(2)
	if err != nil {
		if appendMode {
			return dst[:base], err
		}
		return nil, err
	}
	if crlf[0] != cr || crlf[1] != lf {
		if appendMode {
			return dst[:base], ErrProtocol
		}
		return nil, ErrProtocol
	}
	return dst, nil
}

func (c *Conn) recvHeader() (byte, []byte, error) {
	if c == nil {
		return 0, nil, ErrClosed
	}
	if err := c.flush(); err != nil {
		return 0, nil, err
	}
	if c.reply.t != typeUnset {
		c.reply.reset(false)
	}
	c.br.reclaim()
	c.br.disarm()
	if c.br.block != 0 {
		if err := c.awaitStart(); err != nil {
			return 0, nil, c.seterr(err)
		}
	}
	line, err := c.br.Readline()
	if err != nil {
		return 0, nil, c.seterr(err)
	}
	line = line[:len(line)-2]
	if len(line) == 0 {
		return 0, nil, c.seterr(ErrProtocol)
	}
	return line[0], line[1:], nil
}

func (c *Conn) recvBytes(dst []byte, appendMode bool) ([]byte, error) {
	t, rest, err := c.recvHeader()
	if err != nil {
		return dst, err
	}
	if t == '$' {
		n, err := parseLen(rest)
		if err != nil {
			return dst, c.seterr(err)
		}
		if n < 0 {
			c.br.drop()
			c.received(nil)
			return dst, ErrNil
		}
		if c.br.oversized(n) && n+2 > c.br.buffered() {
			out, err := c.readDirectBulk(n, dst, appendMode)
			if err != nil {
				return out, c.seterr(err)
			}
			c.br.drop()
			c.received(nil)
			return out, nil
		}
		if c.br.safe >= 0 {
			c.br.safe = c.br.r
		}
		raw, err := c.br.Read(n + 2)
		if err != nil {
			return dst, c.seterr(err)
		}
		if raw[n] != cr || raw[n+1] != lf {
			return dst, c.seterr(ErrProtocol)
		}
		c.br.drop()
		c.received(nil)
		if n == 0 {
			if appendMode {
				return dst, nil
			}
			return emptyBytes, nil
		}
		if appendMode {
			return append(dst, raw[:n]...), nil
		}
		out := make([]byte, n)
		copy(out, raw[:n])
		return out, nil
	}
	if err := c.readAfterHeader(&c.reply, t, rest, 0); err != nil {
		c.done()
		return dst, c.seterr(err)
	}
	c.br.drop()
	c.received(&c.reply)
	var out []byte
	if appendMode {
		out, err = c.reply.AppendBytes(dst)
	} else {
		out, err = c.reply.Bytes()
	}
	c.done()
	return out, err
}

func (c *Conn) recvString() (string, error) {
	t, rest, err := c.recvHeader()
	if err != nil {
		return "", err
	}
	if t == '$' {
		n, err := parseLen(rest)
		if err != nil {
			return "", c.seterr(err)
		}
		if n < 0 {
			c.br.drop()
			c.received(nil)
			return "", ErrNil
		}
		if c.br.oversized(n) && n+2 > c.br.buffered() {
			out, err := c.readDirectBulk(n, nil, false)
			if err != nil {
				return "", c.seterr(err)
			}
			c.br.drop()
			c.received(nil)
			return ss(out), nil
		}
		if c.br.safe >= 0 {
			c.br.safe = c.br.r
		}
		raw, err := c.br.Read(n + 2)
		if err != nil {
			return "", c.seterr(err)
		}
		if raw[n] != cr || raw[n+1] != lf {
			return "", c.seterr(ErrProtocol)
		}
		c.br.drop()
		c.received(nil)
		return string(raw[:n]), nil
	}
	if err := c.readAfterHeader(&c.reply, t, rest, 0); err != nil {
		c.done()
		return "", c.seterr(err)
	}
	c.br.drop()
	c.received(&c.reply)
	s, err := c.reply.String()
	c.done()
	return s, err
}

func (c *Conn) doString(cmd string, args []any) (string, error) {
	if err := c.sendSync(cmd, args); err != nil {
		return "", err
	}
	return c.recvString()
}

func (c *Conn) doBytes(cmd string, args []any) ([]byte, error) {
	if err := c.sendSync(cmd, args); err != nil {
		return nil, err
	}
	return c.recvBytes(nil, false)
}

func (c *Conn) doAppendBytes(dst []byte, cmd string, args []any) ([]byte, error) {
	if err := c.sendSync(cmd, args); err != nil {
		return dst, err
	}
	return c.recvBytes(dst, true)
}

func (c *Conn) doInt(cmd string, args []any) (int, error) {
	r, err := c.do(cmd, args)
	if err != nil {
		return 0, err
	}
	v, err := r.Int()
	c.done()
	return v, err
}

func (c *Conn) doInt64(cmd string, args []any) (int64, error) {
	r, err := c.do(cmd, args)
	if err != nil {
		return 0, err
	}
	v, err := r.Int64()
	c.done()
	return v, err
}

func (c *Conn) doFloat64(cmd string, args []any) (float64, error) {
	r, err := c.do(cmd, args)
	if err != nil {
		return 0, err
	}
	v, err := r.Float64()
	c.done()
	return v, err
}

func (c *Conn) doBool(cmd string, args []any) (bool, error) {
	r, err := c.do(cmd, args)
	if err != nil {
		return false, err
	}
	v, err := r.Bool()
	c.done()
	return v, err
}

func (c *Conn) doStrings(cmd string, args []any) ([]string, error) {
	r, err := c.do(cmd, args)
	if err != nil {
		return nil, err
	}
	v, err := r.Strings()
	c.done()
	return v, err
}

func (c *Conn) doBytesSlice(cmd string, args []any) ([][]byte, error) {
	r, err := c.do(cmd, args)
	if err != nil {
		return nil, err
	}
	v, err := r.BytesSlice()
	c.done()
	return v, err
}

func (c *Conn) doStringMap(cmd string, args []any) (map[string]string, error) {
	r, err := c.do(cmd, args)
	if err != nil {
		return nil, err
	}
	v, err := r.StringMap()
	c.done()
	return v, err
}

func (c *Conn) doRun(cmd Command) error {
	r, err := c.doCommand(cmd)
	if err != nil {
		return err
	}
	switch r.t {
	case ReplyError, ReplyArray:
		err = r.errIn()
	case ReplyNil:
		if cmd.script == nil {
			err = nilReply(cmd.name)
		}
	}
	c.done()
	return err
}

func (c *Conn) doScan(cmd Command, dest []any) error {
	if err := checkDest(dest); err != nil {
		if closed := c.dead(); closed != nil {
			return closed
		}
		if c.pd > 0 || c.hold != 0 {
			return ErrPending
		}
		return err
	}
	r, err := c.doCommand(cmd)
	if err != nil {
		return err
	}
	err = r.Scan(dest...)
	c.done()
	return err
}

func (c *Conn) doWithReply(cmd Command, fn func(r *Reply) error) error {
	if fn == nil {
		return errNilFunc
	}
	r, err := c.doCommand(cmd)
	if err != nil {
		return err
	}
	if r.t == ReplyError {
		re := RedisError(r.b)
		c.done()
		return re
	}
	defer c.done()
	c.hold |= holdReply
	return fn(r)
}

func (c *Conn) doLoadScript(sc *Script) error {
	if sc == nil {
		return errNilScript
	}
	reply, err := c.do("SCRIPT", []any{"LOAD", sc.src})
	if err != nil {
		return err
	}
	if reply.t != ReplyBulkString {
		err = reply.mismatch()
	} else if string(reply.b) != sc.hash {
		err = typeMismatch("SCRIPT LOAD returned a different SHA1 digest")
	}
	c.done()
	return err
}

func (c *Conn) doScanPage(cmd string, args []any) (uint64, []string, error) {
	r, err := c.do(cmd, args)
	if err != nil {
		return 0, nil, err
	}
	cursor, items, err := r.scanResult()
	c.done()
	return cursor, items, err
}

// Public Conn command methods — 100% signature-aligned with Client.

// Exec sends cmd and discards the reply. An error reply is returned as a
// RedisError, as is the first one in an array reply, which is how EXEC says
// that a command failed, and a nil reply as ErrNil, as that of SET with NX
// that did not set and of BLPOP that timed out: OK tells the former without
// an error. A script that returns nothing is no error.
func (c *Conn) Exec(ctx context.Context, cmd string, args ...any) error {
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return err
	}
	return c.exitCtx(scope, c.doExec(cmd, args))
}

// OK sends cmd and reports whether Redis replied "+OK" (true) or nil (false).
func (c *Conn) OK(ctx context.Context, cmd string, args ...any) (bool, error) {
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return false, err
	}
	v, err := c.doOK(cmd, args)
	return v, c.exitCtx(scope, err)
}

// String sends cmd and returns the reply as a string the caller owns (1
// alloc), or ErrNil for a nil reply. Prefer it unless the allocation matters:
// then AppendBytes reuses a buffer, and WithReply reads a reply of up to 64KB
// in place.
func (c *Conn) String(ctx context.Context, cmd string, args ...any) (string, error) {
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return "", err
	}
	v, err := c.doString(cmd, args)
	return v, c.exitCtx(scope, err)
}

// Bytes sends cmd and returns the reply as a []byte the caller owns (1 alloc),
// or ErrNil for a nil reply. Prefer it unless the allocation matters: then
// AppendBytes reuses a buffer, and WithReply reads a reply of up to 64KB in
// place.
func (c *Conn) Bytes(ctx context.Context, cmd string, args ...any) ([]byte, error) {
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return nil, err
	}
	v, err := c.doBytes(cmd, args)
	return v, c.exitCtx(scope, err)
}

// AppendBytes sends cmd and appends the reply to dst, like append. It does not
// allocate when dst has room, which suits a hot path that keeps a buffer;
// Bytes is simpler where a new slice per call is fine.
//
//	buf, err = conn.AppendBytes(ctx, buf[:0], "GET", key)
func (c *Conn) AppendBytes(ctx context.Context, dst []byte, cmd string, args ...any) ([]byte, error) {
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return dst, err
	}
	v, err := c.doAppendBytes(dst, cmd, args)
	return v, c.exitCtx(scope, err)
}

// Int sends cmd and returns the reply as an int: an integer reply, or a
// string that is a base-10 integer, as GET replies for a counter. A nil
// reply is ErrNil.
func (c *Conn) Int(ctx context.Context, cmd string, args ...any) (int, error) {
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return 0, err
	}
	v, err := c.doInt(cmd, args)
	return v, c.exitCtx(scope, err)
}

// Int64 sends cmd and returns the reply as an int64: an integer reply, or a
// string that is a base-10 integer, as GET replies for a counter. A nil
// reply is ErrNil.
func (c *Conn) Int64(ctx context.Context, cmd string, args ...any) (int64, error) {
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return 0, err
	}
	v, err := c.doInt64(cmd, args)
	return v, c.exitCtx(scope, err)
}

// Float64 sends cmd and returns the reply as a float64: an integer reply, or
// a string that strconv.ParseFloat takes, as ZSCORE replies. A nil reply is
// ErrNil.
func (c *Conn) Float64(ctx context.Context, cmd string, args ...any) (float64, error) {
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return 0, err
	}
	v, err := c.doFloat64(cmd, args)
	return v, c.exitCtx(scope, err)
}

// Bool sends cmd and returns the reply as a bool: whether an integer reply
// is not 0, as EXISTS and SISMEMBER reply, or what strconv.ParseBool makes
// of a string. A nil reply is ErrNil.
func (c *Conn) Bool(ctx context.Context, cmd string, args ...any) (bool, error) {
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return false, err
	}
	v, err := c.doBool(cmd, args)
	return v, c.exitCtx(scope, err)
}

// Strings sends cmd and returns the array reply as []string, with "" for nil
// elements (Scan into a []Optional[string] tells those apart). Where the
// copies matter, WithReply with Reply.Array reads the elements in place.
func (c *Conn) Strings(ctx context.Context, cmd string, args ...any) ([]string, error) {
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return nil, err
	}
	v, err := c.doStrings(cmd, args)
	return v, c.exitCtx(scope, err)
}

// BytesSlice sends cmd and returns the array reply as byte slices the caller
// owns, with nil for nil elements. Where the copies matter, WithReply with
// Reply.Array reads the elements in place.
func (c *Conn) BytesSlice(ctx context.Context, cmd string, args ...any) ([][]byte, error) {
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return nil, err
	}
	v, err := c.doBytesSlice(cmd, args)
	return v, c.exitCtx(scope, err)
}

// StringMap sends cmd and returns a flat field/value array reply, such as
// HGETALL, as map[string]string. Scan into a []FieldValue keeps the order of
// the reply and builds no map.
func (c *Conn) StringMap(ctx context.Context, cmd string, args ...any) (map[string]string, error) {
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return nil, err
	}
	v, err := c.doStringMap(cmd, args)
	return v, c.exitCtx(scope, err)
}

// Run executes a Command (from Cmd or Script.Cmd) and discards its reply,
// with the errors of Exec.
func (c *Conn) Run(ctx context.Context, cmd Command) error {
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return err
	}
	return c.exitCtx(scope, c.doRun(cmd))
}

// Scan executes a Command (from Cmd or Script.Cmd) and unpacks the reply into
// dest using Reply.Scan. Use it for several values at once, for values that
// may be nil (Optional), and for a Script; for one value of a plain command
// the typed getters, such as String and Int64, are shorter.
func (c *Conn) Scan(ctx context.Context, cmd Command, dest ...any) error {
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return err
	}
	return c.exitCtx(scope, c.doScan(cmd, dest))
}

// WithReply executes a Command (from Cmd or Script.Cmd) and passes the reply
// to fn, where Reply.RawBytes and Reply.Array read it in place, without a copy:
// use it to decode a value (json.Unmarshal) or to read a nested reply. The
// getters and Scan are simpler and return values the caller owns. If
// Redis replies with a top-level RESP error, WithReply returns RedisError
// without calling fn. Do not retain *Reply, RawBytes, or Array beyond fn.
func (c *Conn) WithReply(ctx context.Context, cmd Command, fn func(r *Reply) error) error {
	if ctx == nil || ctx.Done() == nil {
		return c.doWithReply(cmd, fn)
	}
	return c.withReplyCtx(ctx, cmd, fn)
}

func (c *Conn) withReplyCtx(ctx context.Context, cmd Command, fn func(r *Reply) error) error {
	if fn == nil {
		return errNilFunc
	}
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return err
	}
	r, err := c.doCommand(cmd)
	if err != nil {
		return c.exitCtx(scope, err)
	}
	if r.t == ReplyError {
		re := RedisError(r.b)
		c.done()
		return c.exitCtx(scope, re)
	}
	defer c.finishReply(scope)
	c.hold |= holdReply
	return fn(r)
}

// LoadScript loads sc and verifies its digest for use with Script.CmdSHA.
func (c *Conn) LoadScript(ctx context.Context, sc *Script) error {
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return err
	}
	return c.exitCtx(scope, c.doLoadScript(sc))
}

// ScanPage executes a single page of SCAN/SSCAN/HSCAN/ZSCAN and returns the
// next cursor and elements. HSCAN and ZSCAN pairs are returned flat. Use it
// to resume from a cursor kept across calls; ScanKeys, SScan, HScan, and ZScan
// are simpler otherwise.
func (c *Conn) ScanPage(ctx context.Context, cmd string, args ...any) (uint64, []string, error) {
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return 0, nil, err
	}
	cursor, items, err := c.doScanPage(cmd, args)
	return cursor, items, c.exitCtx(scope, err)
}

// ScanKeys iterates over keys returned by Redis SCAN starting from cursor 0.
// To resume from a cursor kept across calls, use ScanPage.
func (c *Conn) ScanKeys(ctx context.Context, opts ...ScanOption) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		so, err := buildScanOptions(opts, true)
		if err != nil {
			yield("", err)
			return
		}
		var cursor uint64
		var page []string
		for {
			next, items, err := c.scanKeysPageCtx(ctx, cursor, &so, page)
			if err != nil {
				yield("", err)
				return
			}
			page = items
			for _, k := range page {
				if !yield(k, nil) {
					return
				}
			}
			clear(page)
			if next == 0 {
				return
			}
			cursor = next
		}
	}
}

// SScan iterates over members of set key returned by Redis SSCAN.
// To resume from a cursor kept across calls, use ScanPage.
func (c *Conn) SScan(ctx context.Context, key string, opts ...ScanOption) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		so, err := buildScanOptions(opts, false)
		if err != nil {
			yield("", err)
			return
		}
		var cursor uint64
		var page []string
		for {
			next, items, err := c.sscanPageCtx(ctx, key, cursor, &so, page)
			if err != nil {
				yield("", err)
				return
			}
			page = items
			for _, m := range page {
				if !yield(m, nil) {
					return
				}
			}
			clear(page)
			if next == 0 {
				return
			}
			cursor = next
		}
	}
}

// HScan iterates over field/value pairs of hash key returned by Redis HSCAN.
// To resume from a cursor kept across calls, use ScanPage.
func (c *Conn) HScan(ctx context.Context, key string, opts ...ScanOption) iter.Seq2[FieldValue, error] {
	return func(yield func(FieldValue, error) bool) {
		so, err := buildScanOptions(opts, false)
		if err != nil {
			yield(FieldValue{}, err)
			return
		}
		var cursor uint64
		var page []FieldValue
		for {
			next, items, err := c.hscanPageCtx(ctx, key, cursor, &so, page)
			if err != nil {
				yield(FieldValue{}, err)
				return
			}
			page = items
			for _, fv := range page {
				if !yield(fv, nil) {
					return
				}
			}
			clear(page)
			if next == 0 {
				return
			}
			cursor = next
		}
	}
}

// ZScan iterates over member/score pairs of sorted set key returned by Redis ZSCAN.
// To resume from a cursor kept across calls, use ScanPage.
func (c *Conn) ZScan(ctx context.Context, key string, opts ...ScanOption) iter.Seq2[ZMember, error] {
	return func(yield func(ZMember, error) bool) {
		so, err := buildScanOptions(opts, false)
		if err != nil {
			yield(ZMember{}, err)
			return
		}
		var cursor uint64
		var page []ZMember
		for {
			next, items, err := c.zscanPageCtx(ctx, key, cursor, &so, page)
			if err != nil {
				yield(ZMember{}, err)
				return
			}
			page = items
			for _, zm := range page {
				if !yield(zm, nil) {
					return
				}
			}
			clear(page)
			if next == 0 {
				return
			}
			cursor = next
		}
	}
}

func (c *Conn) scanKeysPage(cursor uint64, so *scanOptions, dst []string) (uint64, []string, error) {
	r, err := c.do("SCAN", []any{cursor, flatArgs(so.tail[:so.tailLen])})
	if err != nil {
		return 0, nil, err
	}
	next, items, err := r.scanResultInto(dst)
	c.done()
	return next, items, err
}

func (c *Conn) sscanPage(key string, cursor uint64, so *scanOptions, dst []string) (uint64, []string, error) {
	r, err := c.do("SSCAN", []any{key, cursor, flatArgs(so.tail[:so.tailLen])})
	if err != nil {
		return 0, nil, err
	}
	next, items, err := r.scanResultInto(dst)
	c.done()
	return next, items, err
}

func (c *Conn) hscanPage(key string, cursor uint64, so *scanOptions, dst []FieldValue) (uint64, []FieldValue, error) {
	r, err := c.do("HSCAN", []any{key, cursor, flatArgs(so.tail[:so.tailLen])})
	if err != nil {
		return 0, nil, err
	}
	next, items, err := r.scanHScanInto(dst)
	c.done()
	return next, items, err
}

func (c *Conn) zscanPage(key string, cursor uint64, so *scanOptions, dst []ZMember) (uint64, []ZMember, error) {
	r, err := c.do("ZSCAN", []any{key, cursor, flatArgs(so.tail[:so.tailLen])})
	if err != nil {
		return 0, nil, err
	}
	next, items, err := r.scanZScanInto(dst)
	c.done()
	return next, items, err
}

func (c *Conn) scanKeysPageCtx(ctx context.Context, cursor uint64, so *scanOptions, dst []string) (uint64, []string, error) {
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return 0, nil, err
	}
	next, items, err := c.scanKeysPage(cursor, so, dst)
	return next, items, c.exitCtx(scope, err)
}

func (c *Conn) sscanPageCtx(ctx context.Context, key string, cursor uint64, so *scanOptions, dst []string) (uint64, []string, error) {
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return 0, nil, err
	}
	next, items, err := c.sscanPage(key, cursor, so, dst)
	return next, items, c.exitCtx(scope, err)
}

func (c *Conn) hscanPageCtx(ctx context.Context, key string, cursor uint64, so *scanOptions, dst []FieldValue) (uint64, []FieldValue, error) {
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return 0, nil, err
	}
	next, items, err := c.hscanPage(key, cursor, so, dst)
	return next, items, c.exitCtx(scope, err)
}

func (c *Conn) zscanPageCtx(ctx context.Context, key string, cursor uint64, so *scanOptions, dst []ZMember) (uint64, []ZMember, error) {
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return 0, nil, err
	}
	next, items, err := c.zscanPage(key, cursor, so, dst)
	return next, items, c.exitCtx(scope, err)
}

// Session states set by commands. Client closes a conn in any of them
// instead of handing it to the next caller.
const (
	stateMulti   uint8 = 1 << iota // after MULTI, until EXEC, DISCARD or RESET
	stateWatch                     // after WATCH, until EXEC, DISCARD, UNWATCH or RESET
	stateChanged                   // after SELECT, CLIENT, ..., for good
	statePush                      // after a pub/sub command or MONITOR, for good
	stateKill                      // after CLIENT KILL, maybe of this conn, for good
)

// track updates the session state of c for cmd with args, which expand to
// n bulk strings, or rejects cmd.
func (c *Conn) track(cmd string, n int, args []any, do bool) error {
	if len(cmd) >= 4 && len(cmd) <= 12 {
		return c.track4(cmd, n, args, do)
	}
	return nil
}

func (c *Conn) track4(cmd string, n int, args []any, do bool) error {
	switch cmd[0] | 0x20 { // lower case
	case 'a':
		c.change(cmd, "AUTH", "ASKING")
	case 'b':
		switch cmd[1] | 0x20 { // BITCOUNT and the like stop here
		case 'l', 'r', 'z':
			if isAny(cmd, "BLPOP", "BRPOP", "BLMOVE", "BRPOPLPUSH", "BZPOPMIN", "BZPOPMAX") {
				return c.blocks(cmd, args, n-1, &timeoutSeconds)
			} else if isAny(cmd, "BLMPOP", "BZMPOP") {
				return c.blocks(cmd, args, 0, &timeoutSeconds)
			} else if is(cmd, "BLMOVEM") {
				return c.blocks(cmd, args, 4, &timeoutSeconds)
			} else if is(cmd, "BZMOVE") {
				return c.blocks(cmd, args, 3, &timeoutSeconds)
			}
		}
	case 'c':
		if is(cmd, "CLIENT") {
			return c.client(n, args)
		}
	case 'd':
		if is(cmd, "DISCARD") && n == 0 {
			return c.trackControl(txEnd, cmd, args)
		}
	case 'e':
		if is(cmd, "EXEC") {
			return c.trackControl(txExec, cmd, args)
		}
	case 'h':
		if is(cmd, "HELLO") {
			return c.hello(n, args)
		} else if is(cmd, "HIMPORT") {
			sub, err := sessionSubcommand(n, args)
			if err != nil {
				return err
			}
			if isAny(sub, "PREPARE", "DISCARD", "DISCARDALL") {
				c.state |= stateChanged
			} else if is(sub, "SET") && c.cctx != nil && !c.scoped {
				return sessionError(cmd, args)
			}
		}
	case 'm':
		if is(cmd, "MULTI") {
			return c.trackControl(txMulti, cmd, args)
		} else if is(cmd, "MONITOR") {
			return c.push(cmd, do)
		}
	case 'p', 's', 'u':
		if isAny(cmd, "SUBSCRIBE", "PSUBSCRIBE", "SSUBSCRIBE",
			"UNSUBSCRIBE", "PUNSUBSCRIBE", "SUNSUBSCRIBE") {
			return c.push(cmd, do)
		} else if is(cmd, "SELECT") {
			c.state |= stateChanged
		} else if is(cmd, "SCRIPT") {
			sub, err := sessionSubcommand(n, args)
			if err != nil {
				return err
			}
			if is(sub, "DEBUG") {
				c.state |= stateChanged
			}
		} else if is(cmd, "UNWATCH") && n == 0 {
			return c.trackControl(txUnwatch, cmd, args)
		} else if isAny(cmd, "SYNC", "PSYNC") {
			return errReplication
		}
	case 'q':
		c.change(cmd, "QUIT")
	case 'r':
		if is(cmd, "RESET") {
			c.state |= stateChanged
			if n == 0 {
				return c.trackControl(txEnd, cmd, args)
			}
		} else if is(cmd, "REPLCONF") {
			return errReplication
		} else {
			c.change(cmd, "READONLY", "READWRITE")
		}
	case 'w':
		if is(cmd, "WATCH") {
			return c.trackControl(txWatch, cmd, args)
		} else if isAny(cmd, "WAIT", "WAITAOF") {
			if c.cctx != nil && !c.scoped {
				return writeWaitError{}
			}
			timeoutAt := 1
			if is(cmd, "WAITAOF") {
				timeoutAt = 2
			}
			return c.blocks(cmd, args, timeoutAt, &timeoutMillis)
		}
	case 'x':
		if isAny(cmd, "XREAD", "XREADGROUP") {
			return c.xblocks(cmd, args)
		}
	}
	return nil
}

// How a command reads a time argument.
const (
	inSeconds   uint8 = iota + 1 // an expiry, in whole seconds
	inMillis                     // milliseconds
	restoreTTL                   // milliseconds, with 0 meaning no expiry
	inTimeout                    // how long to block, in seconds, which may have a fraction
	inBlock                      // how long to block, in milliseconds
	atUnix                       // a Unix time in seconds, which a Duration is not
	atUnixMilli                  // or in milliseconds
	noTime                       // the value of an option, which is no option itself
	absolute                     // an option without a value, with which the argument is a Unix time
	counted
	groupNames
	streams
)

// timeArg is an argument of a command, or the value of its option name, and
// how the command reads it.
type timeArg struct {
	name string // in an error too, where the command alone does not tell
	as   uint8
	alt  string // for inSeconds, what takes the same time in milliseconds
}

var (
	// The options of the commands that set a value and its expiry.
	expiryOpts = []timeArg{
		{"EX", inSeconds, "PX"}, {"PX", inMillis, ""}, {"EXAT", atUnix, ""}, {"PXAT", atUnixMilli, ""},
	}
	setOpts = append(expiryOpts,
		timeArg{"IFEQ", noTime, ""}, timeArg{"IFNE", noTime, ""}, timeArg{"IFDEQ", noTime, ""}, timeArg{"IFDNE", noTime, ""},
	)
	incrOpts = append(expiryOpts,
		timeArg{"BYINT", noTime, ""}, timeArg{"BYFLOAT", noTime, ""}, timeArg{"LBOUND", noTime, ""}, timeArg{"UBOUND", noTime, ""},
	)
	hashOpts   = append(expiryOpts, timeArg{"FIELDS", counted, ""})
	memberOpts = append(expiryOpts, timeArg{"MEMBERS", counted, ""})
	// Those of the commands that claim or list pending stream entries.
	claimOpts = []timeArg{
		{"IDLE", inMillis, ""}, {"TIME", atUnixMilli, ""}, {"RETRYCOUNT", noTime, ""}, {"LASTID", noTime, ""},
	}
	idleOpts = claimOpts[:1]
	// Those of RESTORE, whose ttl is a Unix time with ABSTTL.
	restoreOpts = []timeArg{{"IDLETIME", inSeconds, ""}, {"FREQ", noTime, ""}, {"ABSTTL", absolute, ""}}
	absTTL      = timeArg{"ttl with ABSTTL", atUnixMilli, ""}

	// The time of the blocking commands.
	timeoutSeconds = timeArg{"timeout", inTimeout, ""}
	timeoutMillis  = timeArg{"timeout", inBlock, ""}
	blockOpt       = timeArg{"BLOCK", inBlock, ""}
	claimOpt       = timeArg{"CLAIM", inMillis, ""}
	readOpts       = []timeArg{blockOpt, {"COUNT", noTime, ""}, {"STREAMS", streams, ""}}
	readGroupOpts  = append(readOpts, claimOpt, timeArg{"GROUP", groupNames, ""})
)

// unitCmds are the commands, other than the blocking ones, of which this
// package knows where they take a time and how: as arg, their argument at,
// and after opts, which are among the arguments from from on.
var unitCmds = [...]struct {
	name   string
	at     int
	arg    timeArg
	from   int // -1 for after the keys and values of MSETEX
	opts   []timeArg
	fields int // arguments per counted field or member: 1, or 2 with values
}{
	{name: "SET", from: 2, opts: setOpts},
	{name: "INCREX", from: 1, opts: incrOpts},
	{name: "GETEX", from: 1, opts: expiryOpts},
	{name: "HSETEX", from: 1, opts: hashOpts, fields: 2},
	{name: "HGETEX", from: 1, opts: hashOpts, fields: 1},
	{name: "SADDEX", from: 1, opts: memberOpts, fields: 1},
	{name: "MSETEX", from: -1, opts: expiryOpts},
	{name: "EXPIRE", at: 1, arg: timeArg{as: inSeconds, alt: "PEXPIRE"}},
	{name: "SETEX", at: 1, arg: timeArg{as: inSeconds, alt: "PSETEX"}},
	{name: "HEXPIRE", at: 1, arg: timeArg{as: inSeconds, alt: "HPEXPIRE"}},
	{name: "SEXPIRE", at: 1, arg: timeArg{as: inSeconds, alt: "SPEXPIRE"}},
	{name: "PEXPIRE", at: 1, arg: timeArg{as: inMillis}},
	{name: "PSETEX", at: 1, arg: timeArg{as: inMillis}},
	{name: "HPEXPIRE", at: 1, arg: timeArg{as: inMillis}},
	{name: "SPEXPIRE", at: 1, arg: timeArg{as: inMillis}},
	{name: "EXPIREAT", at: 1, arg: timeArg{as: atUnix}},
	{name: "HEXPIREAT", at: 1, arg: timeArg{as: atUnix}},
	{name: "SEXPIREAT", at: 1, arg: timeArg{as: atUnix}},
	{name: "PEXPIREAT", at: 1, arg: timeArg{as: atUnixMilli}},
	{name: "HPEXPIREAT", at: 1, arg: timeArg{as: atUnixMilli}},
	{name: "SPEXPIREAT", at: 1, arg: timeArg{as: atUnixMilli}},
	{name: "RESTORE", at: 1, arg: timeArg{name: "ttl", as: restoreTTL}, from: 3, opts: restoreOpts},
	{name: "RESTORE-ASKING", at: 1, arg: timeArg{name: "ttl", as: restoreTTL}, from: 3, opts: restoreOpts},
	{name: "XCLAIM", at: 3, arg: timeArg{name: "min-idle-time", as: inMillis}, from: 4, opts: claimOpts},
	{name: "XAUTOCLAIM", at: 3, arg: timeArg{name: "min-idle-time", as: inMillis}},
	{name: "XPENDING", from: 2, opts: idleOpts},
}

// Flags of argsInfo for what send has to look at with the command.
const (
	hasDuration uint8 = 1 << iota
	hasMap
	multiMapEven
	multiMapOdd
	multiMap = multiMapEven | multiMapOdd
)

func mapFlags(entries int) uint8 {
	if entries > 1 {
		return hasMap | multiMapEven
	}
	return hasMap
}

func flagsAt(flags uint8, offset int) uint8 {
	if offset%2 == 0 {
		return flags
	}
	return flags&^(multiMapEven|multiMapOdd) | (flags&multiMapEven)<<1 | (flags&multiMapOdd)>>1
}

// checkArgs accepts a multi-entry map only in an aligned group of pairs.
func checkArgs(cmd string, args []any, flags uint8) error {
	if flags&hasMap != 0 && is(cmd, "ZADD") {
		return invalidArg("ZADD takes each score before its member, and a map sends its key first: " +
			"pass scores and members in a []any")
	}
	if maps := flags & multiMap; maps != 0 {
		switch {
		case maps == multiMapOdd && isAny(cmd, "HSET", "HMSET"),
			maps == multiMapEven && isAny(cmd, "MSET", "MSETNX"):
			return nil
		case isAny(cmd, "HSETEX", "MSETEX"):
			return units(cmd, args, true)
		default:
			return mapPositionError(cmd)
		}
	}
	if flags&hasDuration != 0 {
		return units(cmd, args, false)
	}
	return nil
}

func mapPositionError(cmd string) error {
	return unitError(cmd, "", "cannot use a multi-entry map here: pass ordered arguments in a []any")
}

// units checks the Durations that cmd takes as an expiry or an idle time,
// if it is one of unitCmds: each says its unit, and where Redis reads the
// other one, whole seconds, or a Unix time, it is refused instead of taken
// for another time. A number or a string is sent as it is, and so is a
// Duration anywhere else. The time of a blocking command is for blocks.
func units(cmd string, args []any, checkPairs bool) error {
	for i := range unitCmds {
		u := &unitCmds[i]
		if !is(cmd, u.name) {
			continue
		}
		arg := &u.arg
		if len(u.opts) != 0 {
			scan := unitOptions{cmd: cmd, opts: u.opts, skip: u.from, per: u.fields}
			if u.from < 0 {
				scan.skip, scan.next, scan.per = 0, -1, 2
			}
			if err := scan.walk(args); err != nil {
				return err
			}
			if checkPairs && scan.skip < 0 {
				return mapPositionError(cmd)
			}
			if scan.absttl {
				arg = &absTTL
			}
		}
		if arg.as != 0 {
			v, _, _ := nthArgAt(args, u.at, 0, false)
			return v.inUnit(cmd, arg)
		}
		return nil
	}
	return nil
}

// unitOptions walks the validated arguments in wire order. skip counts data,
// not options; -1 ends the scan at STREAMS or an invalid field or key count.
type unitOptions struct {
	cmd        string
	opts       []timeArg
	skip       int
	per        int
	next       int // one-based option index, or -1 for a count
	absttl     bool
	streamRead bool
	block      time.Duration
}

// take compares option names as NUL-terminated strings, as Redis does.
// Keys, values, and other operands retain their full bulk string.
func (scan *unitOptions) take(value basicArg) error {
	if scan.skip > 0 {
		scan.skip--
	} else if scan.next < 0 {
		scan.next = 0
		count, ok := value.int64()
		if !ok || count < 0 || count > math.MaxInt32/4 {
			scan.skip = -1
		} else {
			scan.skip = int(count) * scan.per
		}
	} else if scan.next > 0 {
		opt := &scan.opts[scan.next-1]
		scan.next = 0
		if err := value.inUnit(scan.cmd, opt); err != nil {
			return err
		}
		if opt.as == inBlock {
			scan.block = value.blockTime(opt)
		}
	} else if scan.skip == 0 {
		if value.kind != argString {
			if scan.streamRead {
				scan.skip = -1
			}
			return nil
		}
		if !scan.streamRead && (value.s == "" || value.s[0] < 'A') {
			return nil
		}
		word, _, _ := strings.Cut(value.s, "\x00")
		for index := range scan.opts {
			opt := &scan.opts[index]
			if !is(word, opt.name) {
				continue
			}
			switch opt.as {
			case groupNames:
				scan.skip = 2
			case streams:
				scan.skip = -1
			case absolute:
				scan.absttl = true
			case counted:
				scan.next = -1
			default:
				scan.next = index + 1
			}
			return nil
		}
		if scan.streamRead && !is(word, "NOACK") {
			scan.skip = 1
		}
	}
	return nil
}

func (scan *unitOptions) walk(args []any) error {
	for index, item := range args {
		if scan.skip < 0 {
			break
		}
		var err error
		switch value := item.(type) {
		case string:
			err = scan.take(strArg(value))
		case []any:
			err = scan.walk(value)
		case flatArgs:
			err = scan.walk(value)
		case []string:
			for _, word := range value {
				if scan.skip < 0 {
					break
				}
				if err = scan.take(strArg(word)); err != nil {
					return err
				}
			}
		case map[string]string:
			err = scanUnitMap(scan, value)
		case map[string][]byte:
			err = scanUnitMap(scan, value)
		case map[string]int:
			err = scanUnitMap(scan, value)
		case map[string]int64:
			err = scanUnitMap(scan, value)
		case map[string]float64:
			err = scanUnitMap(scan, value)
		case map[string]any:
			err = scanUnitMap(scan, value)
		default:
			if scalar, ok := basicOf(item); ok {
				err = scan.take(scalar)
				break
			}
			for offset := 0; scan.skip >= 0; offset++ {
				part, _, ok := nthArgAt(args[index:index+1], offset, 0, false)
				if !ok {
					break
				}
				if err = scan.take(part); err != nil {
					return err
				}
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func scanUnitMap[T any](scan *unitOptions, pairs map[string]T) error {
	if len(pairs) > 1 {
		if scan.skip%2 != 0 || len(pairs) > scan.skip/2 {
			return mapPositionError(scan.cmd)
		}
		scan.skip -= 2 * len(pairs)
		return nil
	}
	for key, value := range pairs {
		if err := scan.take(strArg(key)); err != nil {
			return err
		}
		scalar, _ := basicOf(value)
		return scan.take(scalar)
	}
	return nil
}

// int64 returns the integer that v is sent as, if it is sent as one.
func (v basicArg) int64() (int64, bool) {
	switch v.kind {
	case argInt, argBool:
		return int64(v.n), true
	case argUint:
		return int64(v.n), v.n <= math.MaxInt64
	case argString:
		n, err := strconv.ParseInt(v.s, 10, 64)
		return n, err == nil
	case argFloat:
		f := math.Float64frombits(v.n)
		return int64(f), f == math.Trunc(f) && math.Abs(f) < 1<<63
	case argSeconds:
		return int64(v.n) / int64(time.Second), int64(v.n)%int64(time.Second) == 0
	case argMillis:
		return int64(v.n) / int64(time.Millisecond), true
	}
	return 0, false
}

// inUnit returns an error if v is a Duration that cmd would take for another
// time than it says, reading it as a says.
func (v basicArg) inUnit(cmd string, a *timeArg) error {
	if v.kind != argSeconds && v.kind != argMillis {
		return nil
	}
	d := time.Duration(v.n)
	switch a.as {
	case atUnix:
		return unitError(cmd, a.name, "takes a Unix time, not a duration: pass t.Unix()")
	case atUnixMilli:
		return unitError(cmd, a.name, "takes a Unix time, not a duration: pass t.UnixMilli()")
	case inTimeout, inBlock:
		if d == 0 {
			return unitError(cmd, a.name, "of 0 blocks forever: pass the number 0 to say so")
		}
	case restoreTTL:
		if d == 0 {
			return unitError(cmd, a.name, "of 0 means no expiry: pass the number 0 to say so")
		}
	case inSeconds:
		if d%time.Second != 0 {
			use := "round d"
			if a.alt != "" {
				use = "use " + a.alt + " with Milliseconds(d), or round d"
			}
			return unitError(cmd, a.name, "takes whole seconds, which "+d.String()+" is not: "+use)
		}
	}
	switch a.as {
	case inSeconds, inTimeout:
		if v.kind == argMillis {
			return unitError(cmd, a.name, "takes seconds: pass Seconds(d)")
		}
	case inMillis, inBlock, restoreTTL:
		if v.kind == argSeconds {
			return unitError(cmd, a.name, "takes milliseconds: pass Milliseconds(d)")
		}
	}
	return nil
}

// maxBlock is the longest a blocking command extends the read timeout by.
// One that blocks for longer removes it, as does one that blocks forever.
const maxBlock = 1 << 55 // over a year

// blockSlack is how late Redis may answer a blocking command that timed out:
// it looks at the timeouts once per tick, of which there are hz in a second,
// and at least one.
const blockSlack = time.Second

// blocks makes the read timeout of c allow for a command that blocks for as
// long as its i-th argument says, read as a says: the replies up to its own
// get that much longer and blockSlack, or no read timeout if it is the number
// zero, which blocks forever. A context deadline bounds them as ever.
//
// A queued command uses the normal read timeout. For a manual transaction
// this requires a confirmed MULTI with no outstanding EXEC, DISCARD or RESET.
func (c *Conn) blocks(cmd string, args []any, i int, a *timeArg) error {
	v, _, ok := nthArgAt(args, i, 0, true)
	if !ok {
		return nil
	}
	if err := v.inUnit(cmd, a); err != nil {
		return err
	}
	c.addBlock(v.blockTime(a))
	return nil
}

func (v basicArg) blockTime(a *timeArg) time.Duration {
	unit := time.Second
	if a.as == inBlock {
		unit = time.Millisecond
	}
	var f float64
	switch v.kind {
	case argString:
		var err error
		if f, err = strconv.ParseFloat(v.s, 64); err != nil {
			return 0
		}
	case argInt:
		f = float64(int64(v.n))
	case argUint, argBool:
		f = float64(v.n)
	case argFloat:
		f = math.Float64frombits(v.n)
	case argSeconds, argMillis: // in unit, as checked
		f = float64(int64(v.n)) / float64(unit)
	default:
		return 0
	}
	if f *= float64(unit); unit == time.Second {
		f = math.Ceil(f/1e6) * 1e6 // to the millisecond, as Redis does
	}
	switch {
	case f == 0 || f > maxBlock:
		return -1
	case !(f > 0):
		return 0
	}
	return time.Duration(f) + blockSlack
}

func (c *Conn) addBlock(wait time.Duration) {
	if wait == 0 || c.inTx() || c.queuedInMulti(c.pd+1) {
		return
	}
	if wait < 0 || c.br.block >= 0 && wait > c.br.block {
		c.br.block = wait
	}
	c.blockIn, c.blocked = c.pd+1, true
}

func (c *Conn) queuedInMulti(position int) bool {
	if c.state&stateMulti == 0 {
		return false
	}
	for _, control := range c.controls {
		if c.controlIn+(control.at-c.controls[0].at) >= position {
			break
		}
		if control.op == txExec || control.op == txEnd {
			return false
		}
	}
	return true
}

// xblocks is blocks for the BLOCK option of XREAD and XREADGROUP, which
// comes before STREAMS among the other options, in any order. The last one
// counts. CLAIM takes an idle time.
func (c *Conn) xblocks(cmd string, args []any) error {
	scan := unitOptions{cmd: cmd, opts: readOpts, streamRead: true}
	if is(cmd, "XREADGROUP") {
		scan.opts = readGroupOpts
	}
	if err := scan.walk(args); err != nil {
		return err
	}
	c.addBlock(scan.block)
	return nil
}

// hello is track for HELLO, which only asks about the server if it comes
// alone or with the protocol this package reads.
func (c *Conn) hello(n int, args []any) error {
	if n == 0 {
		return nil
	}
	v, _, ok := nthArgAt(args, 0, 0, false)
	if !ok {
		return errHelloMap
	}
	if ver, ok := v.int64(); ok && ver != 2 {
		return errRESP3
	}
	if n > 1 { // AUTH or SETNAME
		c.state |= stateChanged
	}
	return nil
}

func (c *Conn) client(n int, args []any) error {
	sub, err := sessionSubcommand(n, args)
	if err != nil || n == 0 {
		return err
	}
	switch {
	case isAny(sub, "ID", "INFO", "LIST", "GETNAME", "GETREDIR", "TRACKINGINFO",
		"PAUSE", "UNPAUSE", "UNBLOCK", "HELP"): // not about this conn
	case is(sub, "KILL"):
		c.state |= stateKill
	case is(sub, "REPLY"):
		if mode, _ := nthArg(args, 1); !is(mode, "ON") {
			return ErrClientReply
		}
	default:
		c.state |= stateChanged
	}
	return nil
}

// Redis versions before 7 compare these subcommands as NUL-terminated
// strings; newer versions look them up using the full bulk string.
func sessionSubcommand(n int, args []any) (string, error) {
	if n == 0 {
		return "", nil
	}
	sub, ok := nthArg(args, 0)
	if !ok || strings.IndexByte(sub, 0) >= 0 {
		return "", errSubcommand
	}
	return sub, nil
}

// nthArg returns the i-th bulk string args expand to, if it is a string or []byte.
func nthArg(args []any, i int) (string, bool) {
	v, _, ok := nthArgAt(args, i, 0, false)
	return v.s, ok && v.kind == argString
}

// nthArgAt returns the i-th bulk string args expand to, counted from 0. If
// there is none, it returns how many more bulk strings come before it, or -1
// if it is a map entry. When allowPair is set, a single map entry is read
// as its key followed by its value.
func nthArgAt(args []any, i, depth int, allowPair bool) (basicArg, int, bool) {
	if i < 0 {
		return basicArg{}, -1, false
	}
	for _, a := range args {
		switch v := a.(type) {
		case string:
			if i == 0 {
				return strArg(v), 0, true
			}
			i--
		case int:
			if i == 0 {
				return intArg(int64(v)), 0, true
			}
			i--
		case int64:
			if i == 0 {
				return intArg(v), 0, true
			}
			i--
		case float64:
			if i == 0 {
				return floatArg(v), 0, true
			}
			i--
		case []byte:
			if i == 0 {
				return strArg(ss(v)), 0, true
			}
			i--
		case []string:
			if i < len(v) {
				return strArg(v[i]), 0, true
			}
			i -= len(v)
		case [][]byte:
			if i < len(v) {
				return strArg(ss(v[i])), 0, true
			}
			i -= len(v)
		case []bool:
			if i < len(v) {
				b, ok := basicOf(v[i])
				return b, 0, ok
			}
			i -= len(v)
		case []int:
			if i < len(v) {
				return intArg(int64(v[i])), 0, true
			}
			i -= len(v)
		case []int32:
			if i < len(v) {
				return intArg(int64(v[i])), 0, true
			}
			i -= len(v)
		case []int64:
			if i < len(v) {
				return intArg(v[i]), 0, true
			}
			i -= len(v)
		case []uint32:
			if i < len(v) {
				return uintArg(uint64(v[i])), 0, true
			}
			i -= len(v)
		case []uint64:
			if i < len(v) {
				return uintArg(v[i]), 0, true
			}
			i -= len(v)
		case []float32:
			if i < len(v) {
				return floatArg(float64(v[i])), 0, true
			}
			i -= len(v)
		case []float64:
			if i < len(v) {
				return floatArg(v[i]), 0, true
			}
			i -= len(v)
		case flatArgs:
			val, rem, ok := nthArgAt(v, i, depth, allowPair)
			if ok || rem < 0 {
				return val, rem, ok
			}
			i = rem
		case []any:
			if depth >= maxArgDepth {
				return basicArg{}, -1, false
			}
			val, rem, ok := nthArgAt(v, i, depth+1, allowPair)
			if ok || rem < 0 {
				return val, rem, ok
			}
			i = rem
		case map[string]string:
			if i < 2*len(v) {
				return nthMapArg(v, i, allowPair)
			}
			i -= 2 * len(v)
		case map[string][]byte:
			if i < 2*len(v) {
				return nthMapArg(v, i, allowPair)
			}
			i -= 2 * len(v)
		case map[string]int:
			if i < 2*len(v) {
				return nthMapArg(v, i, allowPair)
			}
			i -= 2 * len(v)
		case map[string]int64:
			if i < 2*len(v) {
				return nthMapArg(v, i, allowPair)
			}
			i -= 2 * len(v)
		case map[string]float64:
			if i < 2*len(v) {
				return nthMapArg(v, i, allowPair)
			}
			i -= 2 * len(v)
		case map[string]any:
			if i < 2*len(v) {
				return nthMapArg(v, i, allowPair)
			}
			i -= 2 * len(v)
		default:
			if i == 0 {
				if b, ok := basicOf(a); ok {
					return b, 0, true
				}
				return basicArg{}, -1, false
			}
			i--
		}
	}
	return basicArg{}, i, false
}

func nthMapArg[T any](pairs map[string]T, index int, allowPair bool) (basicArg, int, bool) {
	if allowPair && len(pairs) == 1 {
		for key, value := range pairs {
			if index == 0 {
				return strArg(key), 0, true
			}
			scalar, ok := basicOf(value)
			return scalar, 0, ok
		}
	}
	return basicArg{}, -1, false
}

// basicArg is a scalar argument as nthArgAt returns it, for the code that
// reads what a command was given.
type basicArg struct {
	kind argKind
	s    string // of an argString
	n    uint64 // the integer, the bits of the float, 1 for true, or the nanoseconds
}

type argKind uint8

const (
	argString argKind = iota + 1 // also bytes
	argBool
	argInt
	argUint
	argFloat
	argSeconds // a Duration of Seconds
	argMillis  // a Duration of Milliseconds
)

func strArg(s string) basicArg    { return basicArg{kind: argString, s: s} }
func intArg(n int64) basicArg     { return basicArg{kind: argInt, n: uint64(n)} }
func uintArg(n uint64) basicArg   { return basicArg{kind: argUint, n: n} }
func floatArg(f float64) basicArg { return basicArg{kind: argFloat, n: math.Float64bits(f)} }

// basicOf returns the scalar a as a basicArg.
func basicOf(a any) (basicArg, bool) {
	switch v := a.(type) {
	case string:
		return strArg(v), true
	case []byte:
		return strArg(ss(v)), true
	case bool:
		if v {
			return basicArg{kind: argBool, n: 1}, true
		}
		return basicArg{kind: argBool}, true
	case int:
		return intArg(int64(v)), true
	case int8:
		return intArg(int64(v)), true
	case int16:
		return intArg(int64(v)), true
	case int32:
		return intArg(int64(v)), true
	case int64:
		return intArg(v), true
	case uint:
		return uintArg(uint64(v)), true
	case uint8:
		return uintArg(uint64(v)), true
	case uint16:
		return uintArg(uint64(v)), true
	case uint32:
		return uintArg(uint64(v)), true
	case uint64:
		return uintArg(v), true
	case float32:
		return floatArg(float64(v)), true
	case float64:
		return floatArg(v), true
	case Duration:
		if v.unit == unitMillis {
			return basicArg{kind: argMillis, n: uint64(v.d)}, true
		}
		return basicArg{kind: argSeconds, n: uint64(v.d)}, true
	}
	return basicArg{}, false
}

type txControl struct {
	at int // reply position relative to the start of this run of controls
	op uint8
}

const (
	txWatch uint8 = iota
	txMulti
	txExec
	txEnd // DISCARD or RESET
	txUnwatch
)

func (c *Conn) trackControl(op uint8, cmd string, args []any) error {
	if op == txWatch || op == txMulti {
		if c.cctx != nil && !c.scoped {
			return sessionError(cmd, args)
		}
	} else if len(c.controls) == 0 && c.state&(stateWatch|stateMulti) == 0 {
		return nil
	}
	at := c.pd + 1
	if len(c.controls) == 0 {
		c.controlIn = at
		c.controls = c.controlBuf[:0]
	} else {
		at += c.controls[0].at - c.controlIn
	}
	c.controls = append(c.controls, txControl{at, op})
	return nil
}

// finishControl applies only the control whose reply arrived. A nil reply
// here stands for a bulk string read without constructing a Reply.
func (c *Conn) finishControl(reply *Reply) {
	control := c.controls[0]
	c.controls = c.controls[1:]
	if len(c.controls) != 0 {
		c.controlIn = c.controls[0].at - control.at
	} else {
		c.controls = nil
	}
	if reply != nil {
		if reply.queued() || reply.t == ReplyError && (control.op != txExec || !isExecAbortReply(reply)) {
			return
		}
	}
	switch control.op {
	case txWatch:
		c.state |= stateWatch
	case txMulti:
		c.state |= stateMulti
	case txUnwatch:
		c.state &^= stateWatch
	default:
		c.state &^= stateWatch | stateMulti
	}
}

func (c *Conn) change(cmd string, names ...string) {
	if isAny(cmd, names...) {
		c.state |= stateChanged
	}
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
