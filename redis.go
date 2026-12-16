package redisgo

import (
	"bufio"
	"context"
	"errors"
	"io"
	"iter"
	"net"
	"os"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"time"
)

// Conn is one connection to Redis, for one goroutine at a time: misuse is not
// detected, and the race detector finds it. Use Client to share connections.
// Close a Conn of Dial, DialURL, NewConn, or Client.Dial when done; one that a
// Client lends to a callback is of no use once the callback returns. A nil or
// zero Conn, or one returned to a pool, returns ErrClosed, and Close on it is
// a no-op. An I/O, timeout, or protocol error closes the Conn; Err reports it.
//
// While a Pipeline, Tx, or WithReply callback of a Conn runs, its other
// methods that send or read return ErrPending: send through the Pipeline or
// the Tx, or read the Reply.
type Conn struct {
	conn  net.Conn
	wr    io.Writer
	br    reader
	bw    bufio.Writer
	cmd   []byte      // scratch for commands larger than bw (up to maxCmdBuf)
	reply Reply       // scratch for single commands and scoped callbacks
	pipe  pipeline    // scratch for Client.Pipeline and Conn.Pipeline
	tx    transaction // scratch for Client.Tx and Conn.Tx

	err        error // what a call gets: *closedError after a fatal error, ErrClosed after Close, errReturned in the pool
	closed     bool
	hold       uint8  // who keeps other callers off the conn, see holdReply
	pd         int    // commands sent whose complete reply is not read yet
	writes     uint64 // incremented whenever bytes are written to conn
	state      uint8  // session state changed by commands, see track
	scoped     bool   // a Client lent c for more than one command, see Client
	inWatch    bool   // in the callback of Watch, see errWatchEnded
	watchEnded bool   // a Tx in the current Watch callback has ended

	wtimeout time.Duration
	wdlset   bool // a write deadline is set on conn

	// Kept by Client, on the pool clock.
	createdAt time.Duration // when it was dialed
	usedAt    time.Duration // when it was last used, see Client.put
	stamped   uint64        // writes at usedAt
	blocked   bool          // a Command.Blocking ran since usedAt
	blocking  bool          // current in-flight command is Command.Blocking

	// The contexts whose end interrupts the wait for a Command.Blocking reply,
	// command, see awaitStart: ctx of the method of c, wctx of an enclosing
	// Conn.Watch, and cctx of the Client call that borrowed c.
	// limitOwner is the context whose deadline is c.br.limit.
	// And owner, which ends when the Client of c is closed: it calls
	// interrupt then, until disown is called.
	ctx, wctx, cctx, limitOwner, owner context.Context
	wmore                              *watchCtx
	disown                             func() bool
	amu                                sync.Mutex // orders awaiting and the interrupts of a read
	awaiting                           bool       // c waits for a reply in await
}

// NewConn wraps an existing net.Conn as a Redis Conn. Closing the Conn, or a
// fatal error on it, closes nc. It sends no handshake; use Dial for AUTH and
// SELECT. A nil nc or invalid option fails with ErrInvalidArgument.
func NewConn(nc net.Conn, ops ...ConnOption) (*Conn, error) {
	if isNilConn(nc) {
		return nil, errNilNetConnArg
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

var errNilNetConnArg = refuse("nil net.Conn", "use Dial")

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
	c.wr = nc
	c.br.init(nc, bufSize(o.rbuf, defaultConnOptions.rbuf))
	c.br.timeout = o.rtimeout
	c.bw = *bufio.NewWriterSize(c.wr, bufSize(o.wbuf, defaultConnOptions.wbuf))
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
			return errResizeBuffered
		}
		c.bw = *bufio.NewWriterSize(c.wr, wbuf)
	}
	return nil
}

var errResizeBuffered = refuse("WithWriteBuffer for a Conn of WithDialer with commands buffered and not sent",
	"return a Conn with nothing buffered from the DialFunc")

// NetConn returns the underlying net.Conn, or nil if c is nil or zero.
// Conn manages read and write deadlines on it as needed.
func (c *Conn) NetConn() net.Conn {
	if c == nil {
		return nil
	}
	return c.conn
}

// Close closes the underlying network connection without flushing buffered
// commands. Calling Close on a nil, zero, returned, or already closed Conn is
// a no-op and returns nil.
func (c *Conn) Close() error {
	if c == nil || c.conn == nil || c.closed || c.err == errReturned {
		return nil
	}
	if c.err == nil {
		c.err = ErrClosed
	}
	c.closed = true
	return transportConn(c.conn).Close()
}

// Err returns the fatal error that closed c, as the call that it failed
// returned it, or an error matching ErrClosed if c is nil or zero, was closed
// by Close, or was returned to a Client pool. Once Err is non-nil, the
// connection cannot be reused: every call returns ErrClosed, with that error
// as the reason.
func (c *Conn) Err() error {
	if c == nil || c.conn == nil {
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
	if c == nil || c.conn == nil {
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
	if c.hold&holdTx != 0 && c.tx.local && c.tx.unwritten(err) {
		return err // which c survives: nothing of the Tx reached the network
	}
	if c.br.hasLimit && c.limitOwner != nil && c.timedOutByLimit(err) {
		err = deadlineErr(c.limitOwner)
	}
	if c.err = err; err != ErrClosed {
		c.err = &closedError{reason: err}
	}
	if !c.closed {
		c.closed = true
		transportConn(c.conn).Close()
	}
	return err
}

// ctxScope is what a call under a context changed on its Conn, to undo.
type ctxScope struct {
	prevCtx   context.Context
	prevOwner context.Context
	prevLimit time.Time
	applied   bool // the call set ctx
	limited   bool // and the limit
}

func (c *Conn) enterCtx(ctx context.Context) (ctxScope, error) {
	if ctx == nil {
		return ctxScope{}, errNilCtx
	}
	if c == nil || c.conn == nil { // nil, or zero: none that NewConn or a dial made
		return ctxScope{}, ErrClosed
	}
	if ctx.Done() == nil && c.wctx == nil && (!c.scoped || c.cctx == nil) {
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
	if err := c.wctxErr(); err != nil {
		return ctxScope{}, err
	}
	if c.scoped && c.cctx != nil {
		if err := c.cctx.Err(); err != nil {
			return ctxScope{}, err
		}
	}
	if ctx.Done() == nil {
		return ctxScope{}, nil
	}
	scope := ctxScope{prevCtx: c.ctx, applied: true}
	c.ctx = ctx
	if d, ok := ctx.Deadline(); ok && (!c.br.hasLimit || d.Before(c.br.limit)) {
		scope.prevLimit, scope.prevOwner, scope.limited = c.br.limit, c.limitOwner, true
		c.setLimit(d, ctx)
	}
	return scope, nil
}

// unboundedCtx reports whether ctx has neither a Done channel nor a deadline.
func unboundedCtx(ctx context.Context) bool {
	if ctx.Done() != nil {
		return false
	}
	_, ok := ctx.Deadline()
	return !ok
}

func (c *Conn) enterCmd(ctx context.Context, cmd *Command) (ctxScope, error) {
	if ctx == nil || c == nil || c.conn == nil || cmd.blocking || ctx.Done() != nil || c.wctx != nil || (c.scoped && c.cctx != nil) {
		return c.enterCmdSlow(ctx, cmd)
	}
	return ctxScope{}, nil
}

//go:noinline
func (c *Conn) enterCmdSlow(ctx context.Context, cmd *Command) (ctxScope, error) {
	if ctx == nil {
		return ctxScope{}, errNilCtx
	}
	if cmd.blocking && unboundedCtx(ctx) {
		return ctxScope{}, c.refusalOr(cmd, errBlockingCtx)
	}
	if c == nil || c.conn == nil {
		return ctxScope{}, c.refusalOr(cmd, ErrClosed)
	}
	if c.err != nil {
		return ctxScope{}, c.refusalOr(cmd, c.err)
	}
	if err := ctx.Err(); err != nil {
		return ctxScope{}, c.refusalOr(cmd, err)
	}
	if err := c.wctxErr(); err != nil {
		return ctxScope{}, c.refusalOr(cmd, err)
	}
	if c.scoped && c.cctx != nil {
		if err := c.cctx.Err(); err != nil {
			return ctxScope{}, c.refusalOr(cmd, err)
		}
	}
	if ctx.Done() == nil {
		if cmd.blocking {
			if d, ok := ctx.Deadline(); ok {
				scope := ctxScope{prevCtx: c.ctx, applied: true}
				c.ctx = ctx
				if !c.br.hasLimit || d.Before(c.br.limit) {
					scope.prevLimit, scope.prevOwner, scope.limited = c.br.limit, c.limitOwner, true
					c.setLimit(d, ctx)
				}
				return scope, nil
			}
		}
		return ctxScope{}, nil
	}
	scope := ctxScope{prevCtx: c.ctx, applied: true}
	c.ctx = ctx
	if d, ok := ctx.Deadline(); ok && (!c.br.hasLimit || d.Before(c.br.limit)) {
		scope.prevLimit, scope.prevOwner, scope.limited = c.br.limit, c.limitOwner, true
		c.setLimit(d, ctx)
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
		c.setLimit(scope.prevLimit, scope.prevOwner)
	}
	return err
}

// setLimit makes t, if not zero, bound every read and write of c on top of
// the timeouts, until setLimit is called again. owner is the context whose
// deadline t is, or nil when the caller translates timeouts itself.
func (c *Conn) setLimit(t time.Time, owner context.Context) {
	c.br.limit = t
	if t.IsZero() {
		c.br.hasLimit = false
		c.limitOwner = nil
		return
	}
	c.br.hasLimit = true
	c.limitOwner = owner
}

// ctxLag bounds how long deadlineErr waits for a ctx to report that its
// deadline passed, for one whose Done does not close then.
var ctxLag = time.Second

// deadlineErr is the error of a call that the deadline of ctx ended, which
// every call returns in place of the timeout of its dial, read, or write:
// ctx.Err, once it reports it. A context reports it a moment after the
// deadline that the network saw, so a caller that checks ctx.Err after the
// error would not see it yet. A ctx that does not report it within ctxLag
// gives context.DeadlineExceeded.
//
//go:noinline
func deadlineErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if done := ctx.Done(); done != nil {
		t := time.NewTimer(ctxLag)
		select {
		case <-done:
		case <-t.C:
		}
		t.Stop()
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return context.DeadlineExceeded
}

// timedOutByLimit reports whether err is a timeout caused by the limit.
func (c *Conn) timedOutByLimit(err error) bool {
	return c.br.byLimit && errors.Is(err, os.ErrDeadlineExceeded)
}

// Pipeline runs fn with a Pipeline of c, under ctx, as Client.Pipeline does
// on a connection of its pool. A nil ctx or fn fails with ErrInvalidArgument.
func (c *Conn) Pipeline(ctx context.Context, fn func(p Pipeline) error) error {
	if fn == nil {
		return errNilFunc
	}
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return err
	}
	completed := false
	defer func() {
		if !completed {
			c.endPipeline()
			c.Close() // fn panicked
		}
	}()
	err = c.runPipeline(fn)
	completed = true
	return c.exitCtx(scope, err)
}

// Tx runs fn inside a Redis MULTI/EXEC transaction on c, as Client.Tx does on
// a connection of its pool. A nil ctx or fn fails with ErrInvalidArgument.
func (c *Conn) Tx(ctx context.Context, fn func(tx Tx) error) error {
	if fn == nil {
		return errNilFunc
	}
	if ctx == nil {
		return errNilCtx
	}
	if c != nil && c.inWatch && c.hold&holdTx == 0 && (c.watchEnded || c.state&stateWatch == 0) {
		return errWatchEnded
	}
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return err
	}
	return c.exitCtx(scope, c.runTx(fn))
}

func (c *Conn) runTx(fn func(tx Tx) error) error {
	if err := c.dead(); err != nil {
		return err
	}
	if c.pd > 0 || c.hold != 0 || c.bw.Buffered() != 0 {
		return ErrPending
	}
	if c.inWatch && (c.watchEnded || c.state&stateWatch == 0) {
		return errWatchEnded
	}
	c.tx = transaction{
		Tx:         Tx{c: c, id: c.tx.id},
		inner:      c.ctx,
		cancelable: c.ctx != nil || c.wctx != nil || c.cctx != nil && c.cctx.Done() != nil,
		preState:   c.state,
		local:      true,
	}
	if err := c.tx.contextErr(); err != nil {
		c.endTx()
		return err
	}
	c.pd++ // for MULTI, which the first write sends
	c.bw.Reset(&c.tx)
	c.hold |= holdTx
	completed := false
	defer func() {
		if !completed {
			if c.inWatch {
				c.watchEnded = true
			}
			c.endTx()
			c.Close()
		}
	}()
	err := fn(c.tx.Tx)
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
	if c.inWatch {
		c.watchEnded = true
	}
	c.endTx()
	completed = true
	return err
}

// Watch runs WATCH on keys and calls fn, in which a Tx of conn commits only
// if no watched key changed since: it fails with ErrTxAborted otherwise, and
// the caller may run Watch again. keys may not be empty. Watch guards one Tx:
// once a Tx in fn ends, whether it commits or aborts, a Tx after it in fn is
// refused, for it would commit unwatched; nested Watch before a Tx ends and
// RESET in fn are also refused. When fn returns, Watch sends UNWATCH unless a
// Tx already ended the watch on Redis. If the watch cannot be ended, as when
// ctx has ended, c is closed. A nil ctx or fn, or a key over 512MB, fails
// with ErrInvalidArgument.
func (c *Conn) Watch(ctx context.Context, keys []string, fn func(conn *Conn) error) error {
	if fn == nil {
		return errNilFunc
	}
	if len(keys) == 0 {
		return errNoKeys
	}
	if err := checkStrings(keys); err != nil {
		return err
	}
	if ctx == nil {
		return errNilCtx
	}
	if c != nil && c.inWatch && !c.watchEnded {
		return errWatchNested
	}
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return err
	}
	prevWctx, prevWmore, outer, outerEnded := c.wctx, c.wmore, c.inWatch, c.watchEnded
	if done := ctx.Done(); done != nil && (c.wctx == nil || done != c.wctx.Done()) {
		if c.wctx != nil {
			c.wmore = &watchCtx{ctx: c.wctx, prev: c.wmore}
		}
		c.wctx = ctx
	}
	completed := false
	defer func() {
		c.wctx, c.wmore, c.inWatch, c.watchEnded = prevWctx, prevWmore, outer, outerEnded
		if !completed {
			c.Close() // fn panicked with the keys watched
		}
	}()
	err = c.watchKeys(keys, fn)
	completed = true
	c.wctx, c.wmore = prevWctx, prevWmore
	return c.exitCtx(scope, err)
}

func (c *Conn) watchKeys(keys []string, fn func(conn *Conn) error) error {
	if err := c.dead(); err != nil {
		return err
	}
	if c.pd > 0 || c.hold != 0 {
		return ErrPending
	}
	if c.state&stateWatch != 0 {
		if !c.watchEnded {
			return errWatchNested
		}
		if err := c.call("OK", "UNWATCH"); err != nil {
			c.seterr(errWatchOpen)
			return err
		}
		c.state &^= stateWatch
	}
	if err := c.call("OK", "WATCH", keys); err != nil {
		return err
	}
	c.state |= stateWatch
	outer, outerEnded := c.inWatch, c.watchEnded
	c.inWatch, c.watchEnded = true, false
	err := fn(c)
	c.inWatch, c.watchEnded = outer, outerEnded
	if c.state&stateWatch != 0 && c.err == nil {
		if c.pd == 0 && c.hold == 0 && !c.ended() && c.call("OK", "UNWATCH") == nil {
			c.state &^= stateWatch
		} else {
			c.seterr(errWatchOpen)
		}
	}
	return err
}

// watchCtx links an outer Conn.Watch context when a Watch callback retries
// by calling Conn.Watch again under another cancelable context.
type watchCtx struct {
	ctx  context.Context
	prev *watchCtx
}

func (c *Conn) wctxErr() error {
	if c.wctx == nil {
		return nil
	}
	if err := c.wctx.Err(); err != nil {
		return err
	}
	for w := c.wmore; w != nil; w = w.prev {
		if err := w.ctx.Err(); err != nil {
			return err
		}
	}
	return nil
}

func (c *Conn) hasWctxErr(err error) bool {
	if c.wctx == nil {
		return false
	}
	if err == c.wctx.Err() {
		return true
	}
	for w := c.wmore; w != nil; w = w.prev {
		if err == w.ctx.Err() {
			return true
		}
	}
	return false
}

// ended reports whether the context of the call on c, of an enclosing
// Conn.Watch, or of the Client call that lent c, ended.
func (c *Conn) ended() bool {
	return c.ctx != nil && c.ctx.Err() != nil ||
		c.wctxErr() != nil ||
		c.cctx != nil && c.cctx.Err() != nil
}

// How send is called: sendIdle for a single command whose reply is read next,
// and sendQueued for Pipeline or Tx.
type sendMode uint8

const (
	sendIdle sendMode = iota
	sendQueued
)

// invalidCmdName reports whether name contains ASCII whitespace or control bytes.
func invalidCmdName(name string) bool {
	for i := range len(name) {
		if b := name[i]; b-0x21 >= 0x5e && (b <= 0x20 || b == 0x7f) {
			return true
		}
	}
	return false
}

// prepareClientCmd validates ctx and cmd for a single-command Client call
// before borrowing a connection from the pool.
func prepareClientCmd(ctx context.Context, cmd *Command) (int, int, error) {
	if ctx == nil {
		return 0, 0, errNilCtx
	}
	name, args := cmd.name, cmd.args
	if cmd.script != nil {
		if cmd.script.hash == "" {
			return 0, 0, errNilScript
		}
		args = []any{cmd.scriptText(), len(cmd.keys), cmd.keys, flatArgs(cmd.args)}
	} else if name == "" {
		if args != nil {
			return 0, 0, errEmptyCommand
		}
		return 0, 0, errNoCommand
	} else if invalidCmdName(name) {
		return 0, 0, errCmdNameSpace
	}
	special := isSpecialCmd(name)
	if special {
		if err := refusedOwn(name); err != nil {
			return 0, 0, err
		}
	}
	if len(name) > maxCmdLen {
		return 0, 0, errNameTooLarge
	}
	n, size, err := argsInfo(args)
	if err != nil {
		return 0, 0, err
	}
	if special {
		added, err := trackControl(name, n, args, checkSingleClient)
		if err != nil {
			return 0, 0, err
		}
		if added != 0 {
			return 0, 0, sessionError(name, args)
		}
	}
	if cmd.blocking && unboundedCtx(ctx) {
		return 0, 0, errBlockingCtx
	}
	return n, size, nil
}

// validateCmd checks cmd framing, closed argument types, RESP2 bounds, and
// protocol-control command lists without allocating or constructing a Conn.
func validateCmd(cmd *Command, flags uint8) (int, int, error) {
	name, args := cmd.name, cmd.args
	if cmd.script != nil {
		if cmd.script.hash == "" {
			return 0, 0, errNilScript
		}
		args = []any{cmd.scriptText(), len(cmd.keys), cmd.keys, flatArgs(cmd.args)}
	} else if name == "" {
		if args != nil {
			return 0, 0, errEmptyCommand
		}
		return 0, 0, errNoCommand
	} else if invalidCmdName(name) {
		return 0, 0, errCmdNameSpace
	}
	special := isSpecialCmd(name)
	if special {
		if err := refusedOwn(name); err != nil {
			return 0, 0, err
		}
	}
	if len(name) > maxCmdLen {
		return 0, 0, errNameTooLarge
	}
	if cmd.blocking && flags&checkQueued != 0 {
		if flags&checkInTx != 0 {
			return 0, 0, errBlockingInTx
		}
		return 0, 0, errBlockingInPipe
	}
	n, size, err := argsInfo(args)
	if err != nil {
		return 0, 0, err
	}
	if special {
		added, err := trackControl(name, n, args, flags)
		if err != nil {
			return 0, 0, err
		}
		if added != 0 && flags&checkSingleClient != 0 {
			return 0, 0, sessionError(name, args)
		}
	}
	return n, size, nil
}

// enqueue validates and buffers cmd on c.
func (c *Conn) enqueue(cmd *Command, mode sendMode) error {
	name, args := cmd.name, cmd.args
	if cmd.script != nil {
		if cmd.script.hash == "" {
			return errNilScript
		}
		args = []any{cmd.scriptText(), len(cmd.keys), cmd.keys, flatArgs(cmd.args)}
	} else if name == "" {
		if args != nil {
			return errEmptyCommand
		}
		return errNoCommand
	} else if invalidCmdName(name) {
		return errCmdNameSpace
	}
	special := isSpecialCmd(name)
	if special {
		if err := refusedOwn(name); err != nil {
			return err
		}
	}
	if len(name) > maxCmdLen {
		return errNameTooLarge
	}
	if cmd.blocking && mode == sendQueued {
		if c.inTx() {
			return errBlockingInTx
		}
		return errBlockingInPipe
	}
	if err := c.dead(); err != nil {
		if mode == sendQueued {
			return c.queuedRefusalOr(cmd, err)
		}
		return c.refusalOr(cmd, err)
	}
	if mode != sendQueued && (c.pd > 0 || c.hold != 0) {
		return c.refusalOr(cmd, ErrPending)
	}
	n, size, err := argsInfo(args)
	if err != nil {
		return err
	}
	if special {
		var flags uint8
		if c.cctx != nil && !c.scoped {
			flags |= checkSingleClient
		}
		if c.inWatch {
			flags |= checkInWatch
		}
		added, err := trackControl(name, n, args, flags)
		if err != nil {
			return err
		}
		if added != 0 {
			if flags&checkSingleClient != 0 {
				return sessionError(name, args)
			}
			c.state |= added
		}
	}
	if cmd.blocking {
		if c.owner != nil && c.owner.Err() != nil {
			return ErrClosed
		}
		c.blocking = true
		c.blocked = true
	}
	return c.write(name, n, size, args)
}

func (c *Conn) checkFlags(queued bool) uint8 {
	var flags uint8
	if queued {
		flags |= checkQueued
	}
	if c != nil {
		if c.cctx != nil && !c.scoped {
			flags |= checkSingleClient
		}
		if c.inWatch {
			flags |= checkInWatch
		}
		if c.hold&holdTx != 0 {
			flags |= checkInTx
		}
	}
	return flags
}

// refusalOr returns the refusal of cmd in a single-command call on c, if it
// has one, in place of err (the error of c or ctx).
//
//go:noinline
func (c *Conn) refusalOr(cmd *Command, err error) error {
	if _, _, usage := validateCmd(cmd, c.checkFlags(false)); usage != nil {
		return usage
	}
	return err
}

// queuedRefusalOr is refusalOr for Pipeline.Send and Tx.Send.
//
//go:noinline
func (c *Conn) queuedRefusalOr(cmd *Command, err error) error {
	if _, _, usage := validateCmd(cmd, c.checkFlags(true)); usage != nil {
		return usage
	}
	return err
}

// scanRefusalOr is refusalOr for Scan, which checks dest first.
//
//go:noinline
func (c *Conn) scanRefusalOr(cmd *Command, dest []any, err error) error {
	if usage := checkScanDest(dest); usage != nil {
		return usage
	}
	return c.refusalOr(cmd, err)
}

// sendOwn buffers cmd, which an API of this package sends for its caller, such
// as EXEC for Tx: it is not refused, and the caller keeps the state it changes.
func (c *Conn) sendOwn(cmd string, args ...any) error {
	if err := c.dead(); err != nil {
		return err
	}
	n, size, err := argsInfo(args)
	if err != nil {
		return err
	}
	return c.write(cmd, n, size, args)
}

// call sends cmd as sendOwn does and reads its reply: a RedisError if Redis
// replied with one, nil for the status want, and ErrProtocol, which closes c,
// for another reply.
func (c *Conn) call(want, cmd string, args ...any) error {
	if err := c.sendOwn(cmd, args...); err != nil {
		return err
	}
	r, err := c.recvScratch()
	if err != nil {
		return err
	}
	switch {
	case r.t == ReplyError:
		err = RedisError(r.b)
	case r.t != ReplySimpleString || string(r.b) != want:
		err = ErrProtocol
	}
	c.releaseReply()
	if err == ErrProtocol {
		return c.seterr(err)
	}
	return err
}

// ownReply returns the error of reading the reply to a command that this
// package sends for its caller: ErrProtocol, which closes c, for one that it
// does not await, in place of a mismatch or ErrNil. A RedisError and the
// errors of c are returned as they are.
//
//go:noinline
func (c *Conn) ownReply(err error) error {
	if err == ErrNil || errors.Is(err, ErrTypeMismatch) {
		return c.seterr(ErrProtocol)
	}
	return err
}

// write buffers cmd with args, which expand to n bulk strings of size bytes in
// all, and counts the reply to read.
func (c *Conn) write(cmd string, n, size int, args []any) error {
	c.pd++
	need := cmdSize(cmd, size)
	if uint(need) <= uint(c.bw.Available()) {
		// The command fits: encode it straight into the spare capacity of
		// the writer. Nothing is flushed, so no write deadline is needed.
		_, err := c.bw.Write(appendCommand(c.bw.AvailableBuffer(), cmd, n, args))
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
		_, err := c.bw.Write(appendCommand(c.bw.AvailableBuffer(), cmd, n, args))
		return c.seterr(err)
	}
	if uint(need) <= maxCmdBuf {
		// Pre-size the reusable scratch buffer once so append never reallocates.
		if cap(c.cmd) < need {
			c.cmd = make([]byte, 0, need)
		}
		c.cmd = appendCommand(c.cmd[:0], cmd, n, args)
		c.writes++
		_, err := c.bw.Write(c.cmd)
		return c.seterr(err)
	}
	// Stream commands larger than maxCmdBuf through a pooled chunk buffer.
	c.writes++
	return c.seterr(writeCommand(&c.bw, cmd, n, args))
}

func (c *Conn) flushOut() error {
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
	if err := c.wctxErr(); err != nil {
		return err
	}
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

func (c *Conn) recv(reply *Reply, hintBlocking bool) error {
	if err := c.flushOut(); err != nil {
		return err
	}
	reply.wipe(false)
	c.br.reclaim()
	c.br.disarm() // the read timeout covers this reply only
	if c.blocking {
		if err := c.awaitStart(); err != nil {
			return c.seterr(err)
		}
	}
	if err := c.read(reply, 0); err != nil {
		return c.readFail(err, hintBlocking)
	}
	c.br.drop()
	c.received()
	return nil
}

// readFail fails c on a read error, adding a conditional Command.Blocking hint
// when a non-blocking user read hits WithReadTimeout.
//
//go:noinline
func (c *Conn) readFail(err error, hintBlocking bool) error {
	if hintBlocking && !c.blocking && c.br.timeout > 0 && !c.timedOutByLimit(err) && errors.Is(err, os.ErrDeadlineExceeded) {
		err = &readTimeoutError{err: err}
	}
	return c.fail(err)
}

// awaitStart waits for the first byte of a Command.Blocking reply without
// WithReadTimeout. Ending ctx or closing the owning Client interrupts the
// wait. Once the first byte arrives, WithReadTimeout applies to the rest.
func (c *Conn) awaitStart() error {
	if c.br.buffered() > 0 {
		return nil
	}
	watches := c.watchRead(c.ctx)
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

type readWatches struct {
	fixed [3]readInterrupt
	extra []readInterrupt
}

func (c *Conn) watchRead(ctx context.Context) (watches readWatches) {
	n := 0
	add := func(wctx context.Context) {
		if wctx == nil {
			return
		}
		d := wctx.Done()
		if d == nil {
			return
		}
		for i := range n {
			if i < len(watches.fixed) {
				if watches.fixed[i].ctx.Done() == d {
					return
				}
			} else if watches.extra[i-len(watches.fixed)].ctx.Done() == d {
				return
			}
		}
		wi := c.interruptOn(wctx)
		if n < len(watches.fixed) {
			watches.fixed[n] = wi
		} else {
			watches.extra = append(watches.extra, wi)
		}
		n++
	}
	add(ctx)
	add(c.wctx)
	for w := c.wmore; w != nil; w = w.prev {
		add(w.ctx)
	}
	add(c.cctx)
	return watches
}

func (watches *readWatches) end() (err error) {
	for _, watch := range watches.fixed {
		if watch.stop != nil && !watch.stop() {
			<-watch.done
			if err == nil {
				err = watch.ctx.Err()
			}
		}
	}
	for _, watch := range watches.extra {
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
		transportConn(c.conn).Close() // the only way left to end the read
	}
}

// received counts a reply read in full.
func (c *Conn) received() {
	if c.pd > 0 {
		c.pd--
	}
	c.blocking = false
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

// roundTrip executes a single synchronous command into c.reply.
// The caller must call c.releaseReply() if roundTrip returns nil error.
func (c *Conn) roundTripCmd(cmd *Command, n, size int) (*Reply, error) {
	if n >= 0 {
		if err := c.dead(); err != nil {
			return nil, err
		}
		if cmd.blocking {
			if c.owner != nil && c.owner.Err() != nil {
				return nil, ErrClosed
			}
			c.blocking = true
			c.blocked = true
		}
		args := cmd.args
		if cmd.script != nil {
			args = []any{cmd.scriptText(), len(cmd.keys), cmd.keys, flatArgs(cmd.args)}
		}
		if err := c.write(cmd.name, n, size, args); err != nil {
			return nil, err
		}
	} else {
		if c == nil {
			return nil, ErrClosed
		}
		if err := c.enqueue(cmd, sendIdle); err != nil {
			return nil, err
		}
	}
	if err := c.recv(&c.reply, !cmd.blocking); err != nil {
		c.releaseReply()
		return nil, err
	}
	return &c.reply, nil
}

func (c *Conn) roundTripInternal(cmd *Command) (*Reply, error) {
	if c == nil {
		return nil, ErrClosed
	}
	if err := c.enqueue(cmd, sendIdle); err != nil {
		return nil, err
	}
	if err := c.recv(&c.reply, false); err != nil {
		c.releaseReply()
		return nil, err
	}
	return &c.reply, nil
}

// recvScratch receives a reply into the scratch reply of c.
// The caller must call c.releaseReply() if recvScratch returns nil error.
func (c *Conn) recvScratch() (*Reply, error) {
	if c == nil {
		return nil, ErrClosed
	}
	if err := c.recv(&c.reply, false); err != nil {
		c.releaseReply()
		return nil, err
	}
	return &c.reply, nil
}

// A Conn is held, and other callers get ErrPending, while a callback uses its
// scratch reply, which the next read would overwrite along with the buffer it
// aliases, and while a Tx or Pipeline callback runs, since the Tx or the
// Pipeline counts the replies of the commands sent.
const (
	holdReply uint8 = 1 << iota // reads are kept off, until done
	holdTx                      // reads and writes are kept off, until endTx
	holdPipe                    // all but the Pipeline is kept off, until endPipeline
)

// releaseReply releases the scratch reply so the read buffer is reused on the next reply.
func (c *Conn) releaseReply() {
	c.hold &^= holdReply
	c.reply.release()
}

// endTx ends the Tx callback running on c.
func (c *Conn) endTx() {
	c.bw.Reset(c.wr)
	c.tx = transaction{Tx: Tx{id: c.tx.id + 1}}
	c.hold &^= holdTx
}

// inTx reports whether a Tx callback owns c.
func (c *Conn) inTx() bool {
	return c.hold&holdTx != 0
}

func (c *Conn) finishReply(scope ctxScope) {
	c.releaseReply()
	if scope.applied {
		c.exitCtxSlow(scope, nil)
	}
}

// Internal zero-overhead fast paths shared by Conn and Client.

func (c *Conn) doExec(cmd *Command, n, size int) error {
	r, err := c.roundTripCmd(cmd, n, size)
	if err != nil {
		return err
	}
	switch r.t {
	case ReplyError, ReplyArray:
		err = r.errIn()
	case ReplyNil:
		err = nilReply(cmd.name)
	}
	c.releaseReply()
	return err
}

// nilReply is the error of Exec for a nil reply to cmd: ErrNil, but for a
// script or a function, whose nil is that it returned nothing, which says
// nothing about what it did.
//
//go:noinline
func nilReply(cmd string) error {
	if isAny(cmd, "EVAL", "EVALSHA", "EVAL_RO", "EVALSHA_RO", "FCALL", "FCALL_RO") {
		return nil
	}
	return ErrNil
}

func (c *Conn) doOK(cmd *Command, n, size int) (bool, error) {
	r, err := c.roundTripCmd(cmd, n, size)
	if err != nil {
		return false, err
	}
	ok, err := r.OK()
	c.releaseReply()
	return ok, err
}

func (c *Conn) sendSync(cmd *Command, n, size int) error {
	if n >= 0 {
		if err := c.dead(); err != nil {
			return err
		}
		if cmd.blocking {
			if c.owner != nil && c.owner.Err() != nil {
				return ErrClosed
			}
			c.blocking = true
			c.blocked = true
		}
		args := cmd.args
		if cmd.script != nil {
			args = []any{cmd.scriptText(), len(cmd.keys), cmd.keys, flatArgs(cmd.args)}
		}
		return c.write(cmd.name, n, size, args)
	}
	if c == nil {
		return ErrClosed
	}
	return c.enqueue(cmd, sendIdle)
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

func (c *Conn) recvHeader(hintBlocking bool) (byte, []byte, error) {
	if c == nil {
		return 0, nil, ErrClosed
	}
	if err := c.flushOut(); err != nil {
		return 0, nil, err
	}
	if c.reply.t != typeUnset {
		c.reply.wipe(false)
	}
	c.br.reclaim()
	c.br.disarm()
	if c.blocking {
		if err := c.awaitStart(); err != nil {
			return 0, nil, c.seterr(err)
		}
	}
	line, err := c.br.Readline()
	if err != nil {
		return 0, nil, c.readFail(err, hintBlocking)
	}
	line = line[:len(line)-2]
	if len(line) == 0 {
		return 0, nil, c.seterr(ErrProtocol)
	}
	return line[0], line[1:], nil
}

func (c *Conn) recvBytes(dst []byte, appendMode bool) ([]byte, error) {
	hint := c != nil && !c.blocking && c.hold&(holdPipe|holdTx) == 0
	t, rest, err := c.recvHeader(hint)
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
			c.received()
			return dst, ErrNil
		}
		if c.br.oversized(n) && n+2 > c.br.buffered() {
			out, err := c.readDirectBulk(n, dst, appendMode)
			if err != nil {
				return out, c.readFail(err, hint)
			}
			c.br.drop()
			c.received()
			return out, nil
		}
		if c.br.safe >= 0 {
			c.br.safe = c.br.r
		}
		raw, err := c.br.Read(n + 2)
		if err != nil {
			return dst, c.readFail(err, hint)
		}
		if raw[n] != cr || raw[n+1] != lf {
			return dst, c.seterr(ErrProtocol)
		}
		c.br.drop()
		c.received()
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
		c.releaseReply()
		return dst, c.readFail(err, hint)
	}
	c.br.drop()
	c.received()
	var out []byte
	if appendMode {
		out, err = c.reply.AppendBytes(dst)
	} else {
		out, err = c.reply.Bytes()
	}
	c.releaseReply()
	return out, err
}

func (c *Conn) recvString() (string, error) {
	hint := c != nil && !c.blocking && c.hold&(holdPipe|holdTx) == 0
	t, rest, err := c.recvHeader(hint)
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
			c.received()
			return "", ErrNil
		}
		if c.br.oversized(n) && n+2 > c.br.buffered() {
			out, err := c.readDirectBulk(n, nil, false)
			if err != nil {
				return "", c.readFail(err, hint)
			}
			c.br.drop()
			c.received()
			return ss(out), nil
		}
		if c.br.safe >= 0 {
			c.br.safe = c.br.r
		}
		raw, err := c.br.Read(n + 2)
		if err != nil {
			return "", c.readFail(err, hint)
		}
		if raw[n] != cr || raw[n+1] != lf {
			return "", c.seterr(ErrProtocol)
		}
		c.br.drop()
		c.received()
		return string(raw[:n]), nil
	}
	if err := c.readAfterHeader(&c.reply, t, rest, 0); err != nil {
		c.releaseReply()
		return "", c.readFail(err, hint)
	}
	c.br.drop()
	c.received()
	s, err := c.reply.String()
	c.releaseReply()
	return s, err
}

func (c *Conn) doString(cmd *Command, n, size int) (string, error) {
	if err := c.sendSync(cmd, n, size); err != nil {
		return "", err
	}
	return c.recvString()
}

func (c *Conn) doBytes(cmd *Command, n, size int) ([]byte, error) {
	if err := c.sendSync(cmd, n, size); err != nil {
		return nil, err
	}
	return c.recvBytes(nil, false)
}

func (c *Conn) doAppendBytes(dst []byte, cmd *Command, n, size int) ([]byte, error) {
	if err := c.sendSync(cmd, n, size); err != nil {
		return dst, err
	}
	return c.recvBytes(dst, true)
}

func (c *Conn) doInt(cmd *Command, n, size int) (int, error) {
	r, err := c.roundTripCmd(cmd, n, size)
	if err != nil {
		return 0, err
	}
	v, err := r.Int()
	c.releaseReply()
	return v, err
}

func (c *Conn) doInt64(cmd *Command, n, size int) (int64, error) {
	r, err := c.roundTripCmd(cmd, n, size)
	if err != nil {
		return 0, err
	}
	v, err := r.Int64()
	c.releaseReply()
	return v, err
}

func (c *Conn) doFloat64(cmd *Command, n, size int) (float64, error) {
	r, err := c.roundTripCmd(cmd, n, size)
	if err != nil {
		return 0, err
	}
	v, err := r.Float64()
	c.releaseReply()
	return v, err
}

func (c *Conn) doBool(cmd *Command, n, size int) (bool, error) {
	r, err := c.roundTripCmd(cmd, n, size)
	if err != nil {
		return false, err
	}
	v, err := r.Bool()
	c.releaseReply()
	return v, err
}

func (c *Conn) doStrings(cmd *Command, n, size int) ([]string, error) {
	r, err := c.roundTripCmd(cmd, n, size)
	if err != nil {
		return nil, err
	}
	v, err := r.Strings()
	c.releaseReply()
	return v, err
}

func (c *Conn) doBytesSlice(cmd *Command, n, size int) ([][]byte, error) {
	r, err := c.roundTripCmd(cmd, n, size)
	if err != nil {
		return nil, err
	}
	v, err := r.BytesSlice()
	c.releaseReply()
	return v, err
}

func (c *Conn) doStringMap(cmd *Command, n, size int) (map[string]string, error) {
	r, err := c.roundTripCmd(cmd, n, size)
	if err != nil {
		return nil, err
	}
	v, err := r.StringMap()
	c.releaseReply()
	return v, err
}

func (c *Conn) doScan(cmd *Command, dest []any, n, size int) error {
	r, err := c.roundTripCmd(cmd, n, size)
	if err != nil {
		return err
	}
	err = r.Scan(dest...)
	c.releaseReply()
	return err
}

func (c *Conn) doWithReply(cmd *Command, fn func(r *Reply) error, n, size int) error {
	if fn == nil {
		return errNilFunc
	}
	r, err := c.roundTripCmd(cmd, n, size)
	if err != nil {
		if n < 0 {
			return c.refusalOr(cmd, err)
		}
		return err
	}
	if r.t == ReplyError {
		re := RedisError(r.b)
		c.releaseReply()
		return re
	}
	defer c.releaseReply()
	c.hold |= holdReply
	return fn(r)
}

func (c *Conn) doLoadScript(sc *Script) error {
	if sc == nil || sc.hash == "" {
		return errNilScript
	}
	reply, err := c.roundTripInternal(&Command{name: "SCRIPT", args: []any{"LOAD", sc.src}})
	if err != nil {
		return err
	}
	switch {
	case reply.t == ReplyError:
		err = RedisError(reply.b)
	case reply.t != ReplyBulkString || string(reply.b) != sc.hash:
		err = ErrProtocol // not the digest of the script
	}
	c.releaseReply()
	if err == ErrProtocol {
		return c.seterr(err)
	}
	return err
}

func (c *Conn) doScanPage(cmd *Command, n, size int) (uint64, []string, error) {
	r, err := c.roundTripCmd(cmd, n, size)
	if err != nil {
		return 0, nil, err
	}
	cursor, items, err := r.scanResult()
	c.releaseReply()
	return cursor, items, err
}

// Public Conn command methods — 100% signature-aligned with Client.

// Exec is Client.Exec on c, plus ErrPending if a Pipeline, Tx, or WithReply
// callback is active on c, and ErrClosed if c was closed by a prior error or
// returned to a pool.
func (c *Conn) Exec(ctx context.Context, cmd Command) error {
	scope, err := c.enterCmd(ctx, &cmd)
	if err != nil {
		return err
	}
	return c.exitCtx(scope, c.doExec(&cmd, -1, 0))
}

// OK is Client.OK on c.
func (c *Conn) OK(ctx context.Context, cmd Command) (bool, error) {
	scope, err := c.enterCmd(ctx, &cmd)
	if err != nil {
		return false, err
	}
	v, err := c.doOK(&cmd, -1, 0)
	return v, c.exitCtx(scope, err)
}

// String is Client.String on c.
func (c *Conn) String(ctx context.Context, cmd Command) (string, error) {
	scope, err := c.enterCmd(ctx, &cmd)
	if err != nil {
		return "", err
	}
	v, err := c.doString(&cmd, -1, 0)
	return v, c.exitCtx(scope, err)
}

// Bytes is Client.Bytes on c.
func (c *Conn) Bytes(ctx context.Context, cmd Command) ([]byte, error) {
	scope, err := c.enterCmd(ctx, &cmd)
	if err != nil {
		return nil, err
	}
	v, err := c.doBytes(&cmd, -1, 0)
	return v, c.exitCtx(scope, err)
}

// AppendBytes is Client.AppendBytes on c.
//
//	buf, err = conn.AppendBytes(ctx, buf[:0], redisgo.Cmd("GET", key))
func (c *Conn) AppendBytes(ctx context.Context, dst []byte, cmd Command) ([]byte, error) {
	scope, err := c.enterCmd(ctx, &cmd)
	if err != nil {
		return dst, err
	}
	v, err := c.doAppendBytes(dst, &cmd, -1, 0)
	return v, c.exitCtx(scope, err)
}

// Int is Client.Int on c.
func (c *Conn) Int(ctx context.Context, cmd Command) (int, error) {
	scope, err := c.enterCmd(ctx, &cmd)
	if err != nil {
		return 0, err
	}
	v, err := c.doInt(&cmd, -1, 0)
	return v, c.exitCtx(scope, err)
}

// Int64 is Client.Int64 on c.
func (c *Conn) Int64(ctx context.Context, cmd Command) (int64, error) {
	scope, err := c.enterCmd(ctx, &cmd)
	if err != nil {
		return 0, err
	}
	v, err := c.doInt64(&cmd, -1, 0)
	return v, c.exitCtx(scope, err)
}

// Float64 is Client.Float64 on c.
func (c *Conn) Float64(ctx context.Context, cmd Command) (float64, error) {
	scope, err := c.enterCmd(ctx, &cmd)
	if err != nil {
		return 0, err
	}
	v, err := c.doFloat64(&cmd, -1, 0)
	return v, c.exitCtx(scope, err)
}

// Bool is Client.Bool on c.
func (c *Conn) Bool(ctx context.Context, cmd Command) (bool, error) {
	scope, err := c.enterCmd(ctx, &cmd)
	if err != nil {
		return false, err
	}
	v, err := c.doBool(&cmd, -1, 0)
	return v, c.exitCtx(scope, err)
}

// Strings is Client.Strings on c.
func (c *Conn) Strings(ctx context.Context, cmd Command) ([]string, error) {
	scope, err := c.enterCmd(ctx, &cmd)
	if err != nil {
		return nil, err
	}
	v, err := c.doStrings(&cmd, -1, 0)
	return v, c.exitCtx(scope, err)
}

// BytesSlice is Client.BytesSlice on c.
func (c *Conn) BytesSlice(ctx context.Context, cmd Command) ([][]byte, error) {
	scope, err := c.enterCmd(ctx, &cmd)
	if err != nil {
		return nil, err
	}
	v, err := c.doBytesSlice(&cmd, -1, 0)
	return v, c.exitCtx(scope, err)
}

// StringMap is Client.StringMap on c.
func (c *Conn) StringMap(ctx context.Context, cmd Command) (map[string]string, error) {
	scope, err := c.enterCmd(ctx, &cmd)
	if err != nil {
		return nil, err
	}
	v, err := c.doStringMap(&cmd, -1, 0)
	return v, c.exitCtx(scope, err)
}

// Scan is Client.Scan on c.
func (c *Conn) Scan(ctx context.Context, cmd Command, dest ...any) error {
	if err := checkScanDest(dest); err != nil {
		return err
	}
	scope, err := c.enterCmd(ctx, &cmd)
	if err != nil {
		return err
	}
	return c.exitCtx(scope, c.doScan(&cmd, dest, -1, 0))
}

// WithReply is Client.WithReply on c.
func (c *Conn) WithReply(ctx context.Context, cmd Command, fn func(r *Reply) error) error {
	if c != nil && ctx != nil && !cmd.blocking && ctx.Done() == nil && c.wctx == nil && (!c.scoped || c.cctx == nil) {
		return c.doWithReply(&cmd, fn, -1, 0)
	}
	return c.withReplyCtx(ctx, &cmd, fn)
}

func (c *Conn) withReplyCtx(ctx context.Context, cmd *Command, fn func(r *Reply) error) error {
	if fn == nil {
		return errNilFunc
	}
	scope, err := c.enterCmd(ctx, cmd)
	if err != nil {
		return err
	}
	r, err := c.roundTripCmd(cmd, -1, 0)
	if err != nil {
		return c.exitCtx(scope, err)
	}
	if r.t == ReplyError {
		re := RedisError(r.b)
		c.releaseReply()
		return c.exitCtx(scope, re)
	}
	defer c.finishReply(scope)
	c.hold |= holdReply
	return fn(r)
}

// LoadScript is Client.LoadScript on c.
func (c *Conn) LoadScript(ctx context.Context, sc *Script) error {
	if sc == nil || sc.hash == "" {
		return errNilScript
	}
	if len(sc.src) > maxCmdLen {
		return errBulkTooLarge
	}
	scope, err := c.enterCtx(ctx)
	if err != nil {
		return err
	}
	return c.exitCtx(scope, c.doLoadScript(sc))
}

// ScanPage is Client.ScanPage on c.
func (c *Conn) ScanPage(ctx context.Context, cmd Command) (uint64, []string, error) {
	scope, err := c.enterCmd(ctx, &cmd)
	if err != nil {
		return 0, nil, err
	}
	cursor, items, err := c.doScanPage(&cmd, -1, 0)
	return cursor, items, c.exitCtx(scope, err)
}

// ScanKeys is Client.ScanKeys on c.
func (c *Conn) ScanKeys(ctx context.Context, opts ...ScanKeysOption) iter.Seq2[string, error] {
	spec := scanSpecOf(opts)
	return func(yield func(string, error) bool) {
		so, err := spec.options()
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

// SScan is Client.SScan on c.
func (c *Conn) SScan(ctx context.Context, key string, opts ...ScanOption) iter.Seq2[string, error] {
	spec := scanSpecOf(opts)
	return func(yield func(string, error) bool) {
		so, err := spec.options()
		if err != nil {
			yield("", err)
			return
		}
		if len(key) > maxCmdLen {
			yield("", errBulkTooLarge)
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

// HScan is Client.HScan on c.
func (c *Conn) HScan(ctx context.Context, key string, opts ...ScanOption) iter.Seq2[FieldValue, error] {
	spec := scanSpecOf(opts)
	return func(yield func(FieldValue, error) bool) {
		so, err := spec.options()
		if err != nil {
			yield(FieldValue{}, err)
			return
		}
		if len(key) > maxCmdLen {
			yield(FieldValue{}, errBulkTooLarge)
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

// ZScan is Client.ZScan on c.
func (c *Conn) ZScan(ctx context.Context, key string, opts ...ScanOption) iter.Seq2[ZMember, error] {
	spec := scanSpecOf(opts)
	return func(yield func(ZMember, error) bool) {
		so, err := spec.options()
		if err != nil {
			yield(ZMember{}, err)
			return
		}
		if len(key) > maxCmdLen {
			yield(ZMember{}, errBulkTooLarge)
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
	r, err := c.roundTripInternal(&Command{name: "SCAN", args: []any{cursor, flatArgs(so.tail[:so.tailLen])}})
	if err != nil {
		return 0, nil, err
	}
	next, items, err := r.scanResultInto(dst)
	c.releaseReply()
	return next, items, c.ownReply(err)
}

func (c *Conn) sscanPage(key string, cursor uint64, so *scanOptions, dst []string) (uint64, []string, error) {
	r, err := c.roundTripInternal(&Command{name: "SSCAN", args: []any{key, cursor, flatArgs(so.tail[:so.tailLen])}})
	if err != nil {
		return 0, nil, err
	}
	next, items, err := r.scanResultInto(dst)
	c.releaseReply()
	return next, items, c.ownReply(err)
}

func (c *Conn) hscanPage(key string, cursor uint64, so *scanOptions, dst []FieldValue) (uint64, []FieldValue, error) {
	r, err := c.roundTripInternal(&Command{name: "HSCAN", args: []any{key, cursor, flatArgs(so.tail[:so.tailLen])}})
	if err != nil {
		return 0, nil, err
	}
	next, items, err := r.scanHScanInto(dst)
	c.releaseReply()
	return next, items, c.ownReply(err)
}

func (c *Conn) zscanPage(key string, cursor uint64, so *scanOptions, dst []ZMember) (uint64, []ZMember, error) {
	r, err := c.roundTripInternal(&Command{name: "ZSCAN", args: []any{key, cursor, flatArgs(so.tail[:so.tailLen])}})
	if err != nil {
		return 0, nil, err
	}
	next, items, err := r.scanZScanInto(dst)
	c.releaseReply()
	return next, items, c.ownReply(err)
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
