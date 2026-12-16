package redisgo

import "errors"

// maxAutoDrain bounds how many replies a Pipeline whose callback returned an
// error reads, once all of its commands were written, to keep its
// connection: one with more is closed instead.
const maxAutoDrain = 64

var errPipelineOpen = errors.New("redisgo: Pipeline could not read the replies its callback left unread, so the connection was closed")

// Pipeline sends commands on one connection without waiting for their
// replies, inside the callback of Client.Pipeline or Conn.Pipeline, and only
// there: a copy kept past the callback, and a zero Pipeline, are closed, also
// inside a later Pipeline of the same Conn. Their methods return ErrClosed,
// Send does nothing, and Len returns 0.
//
// Send buffers a command, and writes when the buffer fills; the Recv methods,
// Skip, and Drain write what is buffered and read the replies in the order
// the commands were sent. A Recv method with no reply left, and Skip of more
// replies than are left, return ErrNoPending. Once the ctx of the call has
// ended, nothing more is written, and no other reply is read.
//
// A Send that is refused keeps its error: the Sends after it do nothing, the
// Recv methods and Skip return it, and Drain returns it once it read the
// replies of the commands before it, in place of an error reply among them.
//
// The call that ran the callback then ends the Pipeline:
//   - if the callback returned nil, the call returns what Drain returns;
//   - if it returned an error, the call returns that error. What was not
//     written yet is not sent, and what was may have run.
//
// If Drain or the callback ends with an error before anything of the
// Pipeline was written (as when ctx ended first), what was buffered is
// dropped and the connection stays open. Otherwise, on an error from the
// callback, the connection is closed unless everything was written and
// Drain can read what is left: at most 64 replies, under a ctx that has not
// ended.
//
// Copies share the same commands, replies, and error. A Pipeline is for one
// goroutine at a time, as its Conn is.
type Pipeline struct {
	c  *Conn
	id uint64 // of the callback, see shared
}

// pipeline is the state of the Pipeline callback that runs on a Conn, whose
// c is nil where none runs.
type pipeline struct {
	Pipeline
	err        error // of a Send, which returns none
	n          int   // commands sent whose reply is not read
	cancelable bool  // a context of the call can end, see ctxErr
}

// runPipeline runs fn with the Pipeline of c, and ends it as Client.Pipeline
// says. The caller closes c if fn panics.
func (c *Conn) runPipeline(fn func(p Pipeline) error) error {
	if err := c.dead(); err != nil {
		return err
	}
	if c.pd > 0 || c.hold != 0 {
		return ErrPending
	}
	c.pipe = pipeline{Pipeline: Pipeline{c, c.pipe.id}, cancelable: c.ctx != nil || c.wctx != nil || c.cctx != nil && c.cctx.Done() != nil}
	c.hold |= holdPipe
	writes, state := c.writes, c.state
	fnErr := fn(c.pipe.Pipeline)
	c.hold &^= holdPipe
	err := fnErr
	p := &c.pipe
	if fnErr == nil {
		if p.n == 0 {
			if err = p.err; err == nil {
				err = c.dead()
			}
		} else {
			err = p.drain()
		}
	}
	if err != nil && p.n > 0 && c.err == nil {
		if c.writes == writes {
			p.unsend(state)
		} else if fnErr != nil && c.bw.Buffered() == 0 && p.n <= maxAutoDrain { // Drain reads nothing once ctx ended
			_ = p.drain()
		}
	}
	if c.pd != 0 && c.err == nil {
		c.seterr(errPipelineOpen)
	}
	c.endPipeline()
	return err
}

// unsend drops the commands of p, none of which was written yet, and undoes
// what sending them changed on its Conn, which had none pending before.
func (p *pipeline) unsend(state uint8) {
	c := p.c
	c.bw.Reset(c.wr)
	c.pd, p.n = 0, 0
	c.state = state
}

// endPipeline ends the Pipeline callback running on c.
func (c *Conn) endPipeline() {
	c.pipe = pipeline{Pipeline: Pipeline{id: c.pipe.id + 1}} // which a copy kept past its callback no longer has
	c.hold &^= holdPipe
}

// shared returns the state of the Pipeline that p is a copy of, or nil if p
// is zero, or its callback returned.
func (p Pipeline) shared() *pipeline {
	if p.c != nil && p.c.pipe.c != nil && p.c.pipe.id == p.id {
		return &p.c.pipe
	}
	return nil
}

// ctxErr returns the error of the context of the call that runs p, or of the
// Client call that lent its Conn, if one ended.
func (p *pipeline) ctxErr() error {
	if !p.cancelable {
		return nil
	}
	if ctx := p.c.ctx; ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if err := p.c.wctxErr(); err != nil {
		return err
	}
	if ctx := p.c.cctx; ctx != nil {
		return ctx.Err()
	}
	return nil
}

// Send buffers cmd. Commands marked with [Command.Blocking] are refused.
func (p Pipeline) Send(cmd Command) {
	s := p.shared()
	if s == nil || s.err != nil {
		return
	}
	if s.cancelable {
		if err := s.ctxErr(); err != nil {
			if dead := s.c.dead(); dead != nil {
				err = dead
			}
			s.err = s.c.queuedRefusalOr(&cmd, err)
			return
		}
	}
	if err := s.c.enqueue(&cmd, sendQueued); err != nil {
		s.err = err
		return
	}
	s.n++
}

// Err returns the error that stopped Send (a refusal or ctx.Err()), the fatal
// error of the connection, or ErrClosed if the Pipeline is closed.
func (p Pipeline) Err() error {
	s := p.shared()
	if s == nil {
		return ErrClosed
	}
	if s.err != nil {
		return s.err
	}
	return s.c.Err()
}

// Len returns the number of commands sent through this Pipeline whose replies
// have not yet been received in full. A read that fails partway through a
// reply leaves that command counted, even though the Conn is now closed.
func (p Pipeline) Len() int {
	s := p.shared()
	if s == nil {
		return 0
	}
	return s.n
}

func (p Pipeline) beginRecv() error {
	s := p.shared()
	if s == nil {
		return ErrClosed
	}
	if s.err != nil {
		return s.err
	}
	if err := s.c.dead(); err != nil {
		return err
	}
	if s.c.hold&holdReply != 0 {
		return ErrPending
	}
	if s.n <= 0 {
		return ErrNoPending
	}
	return s.ctxErr()
}

func (p Pipeline) recvScratch() (*Reply, error) {
	if err := p.beginRecv(); err != nil {
		return nil, err
	}
	r, err := p.c.recvScratch()
	if err != nil {
		return nil, err
	}
	p.c.pipe.n--
	return r, nil
}

// Skip reads and discards the next n replies, and returns the first error
// reply among them, or nested in one, once it read all n. A negative n fails
// with ErrInvalidArgument.
func (p Pipeline) Skip(n int) error {
	if n < 0 {
		return errSkipCount
	}
	s := p.shared()
	if s == nil {
		return ErrClosed
	}
	if s.err != nil {
		return s.err
	}
	if err := s.c.dead(); err != nil {
		return err
	}
	if s.c.hold&holdReply != 0 {
		return ErrPending
	}
	if n == 0 {
		return nil
	}
	if n > s.n {
		return ErrNoPending
	}
	return s.skipN(n)
}

func (p *pipeline) skipN(n int) error {
	if err := p.ctxErr(); err != nil {
		if p.err != nil {
			return p.err
		}
		return err
	}
	var firstErr error
	for ; n > 0; n-- {
		r, err := p.c.recvScratch()
		if err != nil {
			return err
		}
		p.n--
		if firstErr == nil {
			firstErr = r.errIn()
		}
		p.c.releaseReply()
		if n > 1 && p.cancelable {
			if err = p.ctxErr(); err != nil {
				firstErr = err
				break
			}
		}
	}
	if p.err != nil {
		firstErr = p.err
	}
	return firstErr
}

// RecvReply passes the next reply to fn, as Client.WithReply passes one, to
// read it in place or to read a nested reply; the other Recv methods return
// values the caller owns. While fn runs, another receive call, Skip, or Drain
// on p returns ErrPending. A nil fn fails with ErrInvalidArgument.
func (p Pipeline) RecvReply(fn func(r *Reply) error) error {
	if fn == nil {
		return errNilFunc
	}
	r, err := p.recvScratch()
	if err != nil {
		return err
	}
	if r.t == ReplyError {
		re := RedisError(r.b)
		p.c.releaseReply()
		return re
	}
	defer p.c.releaseReply()
	p.c.hold |= holdReply
	return fn(r)
}

// RecvOK receives the next reply as Client.OK reads it.
func (p Pipeline) RecvOK() (bool, error) {
	r, err := p.recvScratch()
	if err != nil {
		return false, err
	}
	v, err := r.OK()
	p.c.releaseReply()
	return v, err
}

// RecvString receives the next reply as Client.String reads it. For a hot
// path, see RecvAppendBytes and RecvReply.
func (p Pipeline) RecvString() (string, error) {
	if err := p.beginRecv(); err != nil {
		return "", err
	}
	v, err := p.c.recvString()
	p.endScalarRecv()
	return v, err
}

func (p Pipeline) endScalarRecv() {
	if p.c.err == nil {
		p.c.pipe.n--
	}
}

// RecvBytes receives the next reply as Client.Bytes reads it. For a hot path,
// see RecvAppendBytes and RecvReply.
func (p Pipeline) RecvBytes() ([]byte, error) {
	if err := p.beginRecv(); err != nil {
		return nil, err
	}
	v, err := p.c.recvBytes(nil, false)
	p.endScalarRecv()
	return v, err
}

// RecvAppendBytes receives the next reply and appends it to dst, as
// Client.AppendBytes does. It does not allocate when dst has room, for a hot
// path that reuses dst; RecvBytes is simpler where a new slice per reply is
// fine.
func (p Pipeline) RecvAppendBytes(dst []byte) ([]byte, error) {
	if err := p.beginRecv(); err != nil {
		return dst, err
	}
	v, err := p.c.recvBytes(dst, true)
	p.endScalarRecv()
	return v, err
}

// RecvInt receives the next reply as Client.Int reads it.
func (p Pipeline) RecvInt() (int, error) {
	r, err := p.recvScratch()
	if err != nil {
		return 0, err
	}
	v, err := r.Int()
	p.c.releaseReply()
	return v, err
}

// RecvInt64 receives the next reply as Client.Int64 reads it.
func (p Pipeline) RecvInt64() (int64, error) {
	r, err := p.recvScratch()
	if err != nil {
		return 0, err
	}
	v, err := r.Int64()
	p.c.releaseReply()
	return v, err
}

// RecvFloat64 receives the next reply as Client.Float64 reads it.
func (p Pipeline) RecvFloat64() (float64, error) {
	r, err := p.recvScratch()
	if err != nil {
		return 0, err
	}
	v, err := r.Float64()
	p.c.releaseReply()
	return v, err
}

// RecvBool receives the next reply as Client.Bool reads it.
func (p Pipeline) RecvBool() (bool, error) {
	r, err := p.recvScratch()
	if err != nil {
		return false, err
	}
	v, err := r.Bool()
	p.c.releaseReply()
	return v, err
}

// RecvStrings receives the next reply as Client.Strings reads it.
func (p Pipeline) RecvStrings() ([]string, error) {
	r, err := p.recvScratch()
	if err != nil {
		return nil, err
	}
	v, err := r.Strings()
	p.c.releaseReply()
	return v, err
}

// RecvBytesSlice receives the next reply as Client.BytesSlice reads it.
func (p Pipeline) RecvBytesSlice() ([][]byte, error) {
	r, err := p.recvScratch()
	if err != nil {
		return nil, err
	}
	v, err := r.BytesSlice()
	p.c.releaseReply()
	return v, err
}

// RecvStringMap receives the next reply as Client.StringMap reads it.
func (p Pipeline) RecvStringMap() (map[string]string, error) {
	r, err := p.recvScratch()
	if err != nil {
		return nil, err
	}
	v, err := r.StringMap()
	p.c.releaseReply()
	return v, err
}

// RecvScan receives the next reply and unpacks it into dest, as Client.Scan
// does.
func (p Pipeline) RecvScan(dest ...any) error {
	if err := checkScanDest(dest); err != nil {
		return err // before it reads, or writes what was sent
	}
	r, err := p.recvScratch()
	if err != nil {
		return err
	}
	err = r.Scan(dest...)
	p.c.releaseReply()
	return err
}

// Drain reads all unread replies, and returns the first error reply among
// them, or nested in one.
func (p Pipeline) Drain() error {
	s := p.shared()
	if s == nil {
		return ErrClosed
	}
	return s.drain()
}

func (p *pipeline) drain() error {
	if err := p.c.dead(); err != nil {
		if p.err != nil {
			return p.err
		}
		return err
	}
	if p.c.hold&holdReply != 0 {
		if p.err != nil {
			return p.err
		}
		return ErrPending
	}
	if p.n == 0 {
		return p.err
	}
	return p.skipN(p.n)
}
