package redisgo

import "context"

// maxAutoDrain bounds how many unread in-flight replies Client.Pipeline will
// automatically drain to salvage a healthy connection when the callback returns
// a non-fatal error after commands were already flushed to the network.
const maxAutoDrain = 64

// Pipeline batches commands on a Conn and reads their replies with sticky
// send/flush error handling and read-buffer reuse. Recv methods flush first,
// return replies in send order, and return ErrNoPending when none is left.
// An empty Pipeline does not reserve the Conn. While either has unread
// replies, use that same API to send, flush and receive; the other returns
// ErrPending (recorded by Pipeline.Send).
//
// Copies share the same commands, replies, and error. A Pipeline and its
// copies are not safe for concurrent use and must not outlive the Conn or
// Client.Pipeline callback they were obtained from.
type Pipeline struct {
	c        *Conn
	ctx      context.Context
	err      error
	n        int
	borrowed bool
}

// startPipeline leaves ctx nil when neither caller can cancel. A borrowed
// context already bounds the connection's I/O; only its Err needs checking.
func (c *Conn) startPipeline(ctx context.Context) *Pipeline {
	borrowed := ctx == nil || ctx.Done() == nil
	if borrowed {
		ctx = c.cctx
		if ctx != nil && ctx.Done() == nil {
			ctx = nil
		}
	}
	c.pipe, c.quiet = Pipeline{c: c, ctx: ctx, borrowed: borrowed}, false
	return &c.pipe
}

func (p *Pipeline) shared() *Pipeline {
	if p != nil && p.c != nil && p.c.pipe.c != nil {
		return &p.c.pipe
	}
	return nil
}

func (p *Pipeline) rawPending() bool {
	return p.n == 0 && p.c.pd != 0 && p.c.err == nil
}

func (p *Pipeline) enterCtx() (ctxScope, error) {
	if p.ctx == nil {
		return ctxScope{}, nil
	}
	if p.borrowed {
		return ctxScope{}, p.ctx.Err()
	}
	if ctx := p.c.cctx; ctx != nil {
		if err := ctx.Err(); err != nil {
			return ctxScope{}, err
		}
	}
	return p.c.enterCtxSlow(p.ctx)
}

// keep makes err the error of p for a Send, which returns none: no caller
// has seen it yet, see Conn.settle.
func (p *Pipeline) keep(err error) {
	p.err, p.c.quiet = err, true
}

// kept returns the error of p to the caller, who has seen it then.
func (p *Pipeline) kept() error {
	p.c.quiet = false
	return p.err
}

// Send buffers a command on the underlying connection. If an earlier Send or
// Flush on this Pipeline failed, Send is a no-op and preserves that error.
func (p *Pipeline) Send(cmd string, args ...any) {
	p = p.shared()
	if p == nil || p.err != nil {
		return
	}
	if p.c.inTx() || p.rawPending() {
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
	scope, err := p.enterCtx()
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
// LoadScript prepares the cache for it; use SendEval to send the source
// without relying on the cache.
func (p *Pipeline) SendEvalSHA(sc *Script, keys []string, args ...any) {
	p = p.shared()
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
	p = p.shared()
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
	p = p.shared()
	if p == nil {
		return ErrClosed
	}
	if p.err != nil {
		return p.kept()
	}
	return p.c.Err()
}

// Len returns the number of commands sent through this Pipeline whose replies
// have not yet been received in full. A read that fails partway through a
// reply leaves that command counted, even though the Conn is now closed.
func (p *Pipeline) Len() int {
	p = p.shared()
	if p == nil {
		return 0
	}
	return p.n
}

// Flush writes buffered commands to the underlying connection.
func (p *Pipeline) Flush() error {
	p = p.shared()
	if p == nil {
		return ErrClosed
	}
	if p.err != nil {
		return p.kept()
	}
	if p.c.inTx() || p.rawPending() {
		p.err = ErrPending
		return p.kept()
	}
	scope, err := p.enterCtx()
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
	p = p.shared()
	if p == nil {
		return ctxScope{}, ErrClosed
	}
	if p.err != nil {
		return ctxScope{}, p.kept()
	}
	if p.c.hold != 0 || p.rawPending() {
		return ctxScope{}, ErrPending
	}
	if p.n <= 0 {
		return ctxScope{}, ErrNoPending
	}
	return p.enterCtx()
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
	p.c.pipe.n--
	return r, scope, nil
}

// Skip receives and discards the next n replies, returning the first
// RedisError or watched EXEC conflict (ErrTxAborted) among them after
// consuming all n replies, or any fatal error. This includes errors in an
// EXEC reply array.
func (p *Pipeline) Skip(n int) error {
	p = p.shared()
	if p == nil {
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
	if p.c.hold != 0 || p.rawPending() {
		return ErrPending
	}
	if n > p.n {
		return ErrNoPending
	}
	return p.discard(n)
}

func (p *Pipeline) discard(n int) error {
	var scope ctxScope
	if p.ctx != nil {
		var err error
		scope, err = p.enterCtx()
		if err != nil {
			if p.err != nil {
				return p.kept()
			}
			return err
		}
	}
	var firstErr error
	for ; n > 0; n-- {
		exec := p.c.controlIn == 1 && p.c.controls[0].op == txExec
		r, err := p.c.recvScratch()
		if err != nil {
			return p.c.exitCtx(scope, err)
		}
		p.n--
		if firstErr == nil {
			if exec && r.t == ReplyNil {
				firstErr = ErrTxAborted
			} else {
				firstErr = r.errIn()
			}
		}
		p.c.done()
		if n > 1 && p.ctx != nil {
			if err = p.ctx.Err(); err == nil && !p.borrowed && p.c.cctx != nil {
				err = p.c.cctx.Err()
			}
			if err != nil {
				firstErr = err
				break
			}
		}
	}
	if p.err != nil {
		firstErr = p.kept()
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
	return v, p.endScalarRecv(scope, err)
}

func (p *Pipeline) endScalarRecv(scope ctxScope, err error) error {
	if p.c.err == nil {
		p.c.pipe.n--
	}
	return p.c.exitCtx(scope, err)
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
	return v, p.endScalarRecv(scope, err)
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
	return v, p.endScalarRecv(scope, err)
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
// error; otherwise it returns the first RedisError (including one in an
// EXEC array) or watched EXEC conflict (ErrTxAborted), or any fatal error
// encountered. After cancellation, Drain does not flush buffered commands
// or start reading another reply.
func (p *Pipeline) Drain() error {
	p = p.shared()
	if p == nil {
		return ErrClosed
	}
	if err := p.c.dead(); err != nil {
		if p.err != nil {
			return p.kept()
		}
		return err
	}
	if p.c.hold != 0 || p.rawPending() {
		return ErrPending
	}
	return p.discard(p.n)
}
