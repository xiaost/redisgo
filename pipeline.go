package redisgo

import "context"

// maxAutoDrain bounds how many unread in-flight replies Client.Pipeline will
// automatically drain to salvage a healthy connection when the callback returns
// a non-fatal error after commands were already flushed to the network.
const maxAutoDrain = 64

// Pipeline batches commands on a Conn and reads their replies with sticky
// send/flush error handling and read-buffer reuse. Recv methods flush first,
// return replies in send order, and return ErrNoPending when none is left.
//
// A Pipeline is not safe for concurrent use and must not outlive the Conn or
// Client.Pipeline callback it was obtained from.
type Pipeline struct {
	c            *Conn
	ctx          context.Context // non-nil only for standalone Conn.Pipeline(ctx)
	err          error
	n            int
	writesBefore uint64
}

// keep makes err the error of p for a Send, which returns none: no caller
// has seen it yet, see Conn.settle.
func (p *Pipeline) keep(err error) {
	if p.err = err; p.c != nil {
		p.c.quiet = true
	}
}

// kept returns the error of p to the caller, who has seen it then.
func (p *Pipeline) kept() error {
	p.c.quiet = false
	return p.err
}

// Send buffers a command on the underlying connection. If an earlier Send or
// Flush on this Pipeline failed, Send is a no-op and preserves that error.
func (p *Pipeline) Send(cmd string, args ...any) {
	if p == nil || p.err != nil {
		return
	}
	if p.c == nil {
		p.keep(ErrClosed)
		return
	}
	if p.c.inTx() {
		p.keep(ErrPending)
		return
	}
	if p.ctx == nil {
		if err := p.c.send(cmd, args, sendReply); err != nil {
			p.keep(err)
			return
		}
		p.n++
		return
	}
	scope, err := p.c.enterCtx(p.ctx)
	if err != nil {
		p.keep(err)
		return
	}
	err = p.c.exitCtx(scope, p.c.send(cmd, args, sendReply))
	if err != nil {
		p.keep(err)
		return
	}
	p.n++
}

// SendEvalSHA buffers an EVALSHA command for sc with keys and args.
// Unlike Run/Scan/WithReply, pipelined EVALSHA does not fall back to EVAL on
// NOSCRIPT because subsequent commands are already in flight.
func (p *Pipeline) SendEvalSHA(sc *Script, keys []string, args ...any) {
	if p == nil || p.err != nil {
		return
	}
	if sc == nil {
		p.keep(errNilScript)
		return
	}
	p.Send("EVALSHA", sc.hash, len(keys), keys, flatArgs(args))
}

// SendEval buffers an EVAL command for sc with keys and args.
func (p *Pipeline) SendEval(sc *Script, keys []string, args ...any) {
	if p == nil || p.err != nil {
		return
	}
	if sc == nil {
		p.keep(errNilScript)
		return
	}
	p.Send("EVAL", sc.src, len(keys), keys, flatArgs(args))
}

// Err returns the sticky Send/Flush error recorded by this Pipeline, the
// underlying connection's fatal error, or ErrClosed if the Pipeline has no
// underlying connection.
func (p *Pipeline) Err() error {
	if p == nil || p.c == nil {
		return ErrClosed
	}
	if p.err != nil {
		return p.kept()
	}
	return p.c.Err()
}

// Len returns the number of commands sent through this Pipeline whose replies
// have not yet been received.
func (p *Pipeline) Len() int {
	if p == nil {
		return 0
	}
	return p.n
}

// Flush writes buffered commands to the underlying connection.
func (p *Pipeline) Flush() error {
	if p == nil || p.c == nil {
		return ErrClosed
	}
	if p.err != nil {
		return p.kept()
	}
	if p.c.inTx() {
		p.err = ErrPending
		return p.kept()
	}
	scope, err := p.c.enterCtx(p.ctx)
	if err != nil {
		p.err = err
		return err
	}
	err = p.c.exitCtx(scope, p.c.flush())
	if err != nil {
		p.err = err
		return err
	}
	return nil
}

func (p *Pipeline) beginRecv() (ctxScope, error) {
	if p == nil || p.c == nil {
		return ctxScope{}, ErrClosed
	}
	if p.err != nil {
		return ctxScope{}, p.kept()
	}
	if p.c.hold != 0 {
		return ctxScope{}, ErrPending
	}
	if p.n <= 0 {
		return ctxScope{}, ErrNoPending
	}
	if p.ctx == nil {
		p.n--
		return ctxScope{}, nil
	}
	scope, err := p.c.enterCtx(p.ctx)
	if err != nil {
		return ctxScope{}, err
	}
	p.n--
	return scope, nil
}

func (p *Pipeline) recvScratch() (*Reply, ctxScope, error) {
	scope, err := p.beginRecv()
	if err != nil {
		return nil, ctxScope{}, err
	}
	r, err := p.c.recvScratch()
	if err != nil {
		return nil, ctxScope{}, p.c.exitCtx(scope, err)
	}
	return r, scope, nil
}

// Skip receives and discards the next n replies, returning the first
// RedisError among them (after consuming all n replies) or any fatal error.
// An error in the array that EXEC replies is one of them.
func (p *Pipeline) Skip(n int) error {
	if p == nil || p.c == nil {
		return ErrClosed
	}
	if p.err != nil {
		return p.kept()
	}
	if n < 0 {
		return errSkipCount
	}
	if n == 0 {
		return p.c.dead()
	}
	if p.c.hold != 0 {
		return ErrPending
	}
	if n > p.n {
		return ErrNoPending
	}
	scope, err := p.c.enterCtx(p.ctx)
	if err != nil {
		return err
	}
	var firstErr error
	for range n {
		p.n--
		r, err := p.c.recvScratch()
		if err != nil {
			return p.c.exitCtx(scope, err)
		}
		if firstErr == nil {
			firstErr = r.errIn()
		}
		p.c.done()
	}
	return p.c.exitCtx(scope, firstErr)
}

// RecvReply receives the next reply and passes it to fn, to read it in place
// or to read a nested reply; the other Recv methods return values that outlive
// the call. If Redis replied with a top-level RESP error, RecvReply returns
// RedisError without calling fn. A nil reply is passed to fn so it can inspect
// r.IsNil() or call getters. Do not retain *Reply, RawBytes, or Array beyond fn.
func (p *Pipeline) RecvReply(fn func(r *Reply) error) error {
	if fn == nil {
		return errNilFunc
	}
	r, scope, err := p.recvScratch()
	if err != nil {
		return err
	}
	if r.t == ReplyError {
		re := RedisError(r.b)
		p.c.done()
		return p.c.exitCtx(scope, re)
	}
	defer p.c.finishReply(scope)
	p.c.hold |= holdReply
	return fn(r)
}

// RecvOK receives the next reply and reports whether Redis replied "+OK" (true)
// or nil (false).
func (p *Pipeline) RecvOK() (bool, error) {
	r, scope, err := p.recvScratch()
	if err != nil {
		return false, err
	}
	v, err := r.OK()
	p.c.done()
	return v, p.c.exitCtx(scope, err)
}

// RecvString receives the next reply as a string the caller owns (1 alloc).
// Prefer it unless the allocation matters: then RecvAppendBytes reuses a
// buffer, and RecvReply reads a reply of up to 64KB in place.
func (p *Pipeline) RecvString() (string, error) {
	scope, err := p.beginRecv()
	if err != nil {
		return "", err
	}
	v, err := p.c.recvString()
	return v, p.c.exitCtx(scope, err)
}

// RecvBytes receives the next reply as a []byte the caller owns (1 alloc).
// Prefer it unless the allocation matters: then RecvAppendBytes reuses a
// buffer, and RecvReply reads a reply of up to 64KB in place.
func (p *Pipeline) RecvBytes() ([]byte, error) {
	scope, err := p.beginRecv()
	if err != nil {
		return nil, err
	}
	v, err := p.c.recvBytes(nil, false)
	return v, p.c.exitCtx(scope, err)
}

// RecvAppendBytes receives the next reply and appends its bytes to dst. It
// does not allocate when dst has room, for a hot path that reuses dst;
// RecvBytes is simpler where a new slice per reply is fine.
func (p *Pipeline) RecvAppendBytes(dst []byte) ([]byte, error) {
	scope, err := p.beginRecv()
	if err != nil {
		return dst, err
	}
	v, err := p.c.recvBytes(dst, true)
	return v, p.c.exitCtx(scope, err)
}

// RecvInt receives the next reply and returns Reply.Int().
func (p *Pipeline) RecvInt() (int, error) {
	r, scope, err := p.recvScratch()
	if err != nil {
		return 0, err
	}
	v, err := r.Int()
	p.c.done()
	return v, p.c.exitCtx(scope, err)
}

// RecvInt64 receives the next reply and returns Reply.Int64().
func (p *Pipeline) RecvInt64() (int64, error) {
	r, scope, err := p.recvScratch()
	if err != nil {
		return 0, err
	}
	v, err := r.Int64()
	p.c.done()
	return v, p.c.exitCtx(scope, err)
}

// RecvFloat64 receives the next reply and returns Reply.Float64().
func (p *Pipeline) RecvFloat64() (float64, error) {
	r, scope, err := p.recvScratch()
	if err != nil {
		return 0, err
	}
	v, err := r.Float64()
	p.c.done()
	return v, p.c.exitCtx(scope, err)
}

// RecvBool receives the next reply and returns Reply.Bool().
func (p *Pipeline) RecvBool() (bool, error) {
	r, scope, err := p.recvScratch()
	if err != nil {
		return false, err
	}
	v, err := r.Bool()
	p.c.done()
	return v, p.c.exitCtx(scope, err)
}

// RecvStrings receives the next reply and returns Reply.Strings(), copies
// the caller owns. Where the copies matter, RecvReply with Reply.Array reads
// the elements in place.
func (p *Pipeline) RecvStrings() ([]string, error) {
	r, scope, err := p.recvScratch()
	if err != nil {
		return nil, err
	}
	v, err := r.Strings()
	p.c.done()
	return v, p.c.exitCtx(scope, err)
}

// RecvBytesSlice receives the next reply and returns Reply.BytesSlice(),
// copies the caller owns. Where the copies matter, RecvReply with Reply.Array
// reads the elements in place.
func (p *Pipeline) RecvBytesSlice() ([][]byte, error) {
	r, scope, err := p.recvScratch()
	if err != nil {
		return nil, err
	}
	v, err := r.BytesSlice()
	p.c.done()
	return v, p.c.exitCtx(scope, err)
}

// RecvStringMap receives the next reply and returns Reply.StringMap().
// RecvScan into a []FieldValue keeps the order of the reply and builds no map.
func (p *Pipeline) RecvStringMap() (map[string]string, error) {
	r, scope, err := p.recvScratch()
	if err != nil {
		return nil, err
	}
	v, err := r.StringMap()
	p.c.done()
	return v, p.c.exitCtx(scope, err)
}

// RecvScan receives the next reply and unpacks it into dest using Reply.Scan:
// for several values, values that may be nil (Optional), or pairs. The other
// Recv methods are shorter for one value.
func (p *Pipeline) RecvScan(dest ...any) error {
	r, scope, err := p.recvScratch()
	if err != nil {
		return err
	}
	err = r.Scan(dest...)
	p.c.done()
	return p.c.exitCtx(scope, err)
}

// Drain flushes and receives all unread replies sent through this Pipeline.
// If any Send or Flush failed, Drain still consumes replies for the commands
// already sent so the connection stays in sync, then returns the Send/Flush
// error; otherwise it returns the first RedisError among the drained replies,
// also one in the array that EXEC replies, or any fatal connection error
// encountered.
func (p *Pipeline) Drain() error {
	if p == nil || p.c == nil {
		return ErrClosed
	}
	if err := p.c.dead(); err != nil {
		if p.err != nil {
			return p.kept()
		}
		return err
	}
	if p.c.hold != 0 {
		return ErrPending
	}
	scope, err := p.c.enterCtx(p.ctx)
	if err != nil {
		if p.err != nil {
			return p.kept()
		}
		return err
	}
	var pending error
	for p.n > 0 {
		p.n--
		r, err := p.c.recvScratch()
		if err != nil {
			return p.c.exitCtx(scope, err)
		}
		if pending == nil {
			pending = r.errIn()
		}
		p.c.done()
	}
	if p.err != nil {
		return p.c.exitCtx(scope, p.kept())
	}
	return p.c.exitCtx(scope, pending)
}
