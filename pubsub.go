package redisgo

import (
	"context"
	"errors"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Message is a message published to a channel a Subscription listens to.
type Message struct {
	Channel string
	Pattern string // the pattern Channel matched, set by Client.PSubscribe
	Payload string
}

// Subscription receives the messages published to its channels or patterns
// on a connection of its own. Receive returns copies; to read payloads in
// place or to change subscriptions, use Conn.Send and Conn.RecvReply on a
// Conn from Client.Dial.
//
// Only Close may be called while another goroutine is in Receive.
type Subscription struct {
	cli   *Client
	c     *Conn             // used by the goroutine in Receive alone
	nc    net.Conn          // of c
	names map[string]string // channels or patterns, to return them without a copy

	// The context a Receive waits under is watched by an AfterFunc, kept
	// from one Receive to the next while they are given the same context.
	done <-chan struct{} // Done of the context watched

	mu      sync.Mutex
	stop    func() bool // stops the AfterFunc
	gen     uint64      // counts the contexts watched: the AfterFunc of an earlier one does nothing
	waiting bool        // a Receive is active; the AfterFunc may interrupt its I/O
	closed  atomic.Bool
}

// Subscribe opens a connection and subscribes it to channels. It returns once
// Redis confirmed them, so messages published from then on are received.
// ctx bounds only this call; the caller must Close the Subscription.
func (c *Client) Subscribe(ctx context.Context, channels ...string) (*Subscription, error) {
	return c.subscribe(ctx, "SUBSCRIBE", channels)
}

// PSubscribe is Subscribe for the channels matching glob-style patterns.
// Message.Pattern tells which pattern a message matched.
func (c *Client) PSubscribe(ctx context.Context, patterns ...string) (*Subscription, error) {
	return c.subscribe(ctx, "PSUBSCRIBE", patterns)
}

func (c *Client) subscribe(ctx context.Context, cmd string, names []string) (*Subscription, error) {
	if len(names) == 0 {
		return nil, errNoChannels
	}
	if c == nil || c.ctx == nil || c.closed.Load() {
		return nil, ErrClosed
	}
	ctx, cancel := c.creationContext(ctx)
	defer cancel()
	conn, err := c.dialOutside(ctx, nil)
	if err != nil {
		if c.closed.Load() {
			return nil, ErrClosed
		}
		return nil, err
	}
	s := &Subscription{cli: c, c: conn, nc: conn.conn, names: make(map[string]string, len(names))}
	stop := context.AfterFunc(ctx, func() { s.nc.Close() })
	err = s.confirm(ctx, cmd, names)
	stop()
	if cerr := ctx.Err(); cerr != nil {
		err = cerr
	}
	if err != nil {
		conn.Close()
		if c.closed.Load() {
			return nil, ErrClosed
		}
		return nil, err
	}
	c.subs.Lock()
	if c.closed.Load() {
		c.subs.Unlock()
		conn.Close()
		return nil, ErrClosed
	}
	if c.subs.m == nil {
		c.subs.m = make(map[*Subscription]struct{})
	}
	c.subs.m[s] = struct{}{}
	c.subs.Unlock()
	return s, nil
}

func (s *Subscription) confirm(ctx context.Context, cmd string, names []string) error {
	scope, err := s.c.enterCtx(ctx)
	if err != nil {
		return err
	}
	kind := "subscribe"
	if cmd == "PSUBSCRIBE" {
		kind = "psubscribe"
	}
	err = s.c.send(cmd, []any{names}, sendAny)
	for _, name := range names {
		if err != nil {
			break
		}
		var reply *Reply
		if reply, err = s.c.recvScratch(); err == nil {
			s.names[name] = name
			err = confirmSubscription(reply, kind, name, len(s.names))
			s.c.done()
		}
	}
	return s.c.exitCtx(scope, err)
}

func confirmSubscription(r *Reply, kind, name string, distinct int) error {
	parts, err := r.Array()
	if err != nil {
		return err
	}
	count, ok := pushAckCount(r)
	if !ok || count != int64(distinct) || parts[0].t != ReplyBulkString || ss(parts[0].b) != kind ||
		parts[1].t != ReplyBulkString || ss(parts[1].b) != name {
		return ErrProtocol
	}
	return nil
}

// Receive waits for the next message. ctx bounds the entire read; the read
// timeout applies only after the frame starts. If ctx ends while waiting for
// the first byte, Receive returns ctx.Err() and the Subscription stays usable
// unless the underlying connection does not support read deadlines.
// If cancellation interrupts an incomplete frame, Receive closes the connection
// and returns ctx.Err(); subsequent calls return an error matching ErrClosed.
// A complete message may still be returned if it races with cancellation.
// Other errors, including ErrClosed after Close, end the Subscription.
// Subscribe again to resume. Client tracking invalidations are not published
// messages; use Conn.RecvReply to read them.
func (s *Subscription) Receive(ctx context.Context) (Message, error) {
	if s == nil || s.c == nil || s.closed.Load() {
		return Message{}, ErrClosed
	}
	if err := s.c.dead(); err != nil {
		return Message{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	scope, err := s.c.enterCtx(ctx)
	if err != nil {
		return Message{}, err
	}
	s.beginReceive(ctx)
	defer s.endReceive(scope)
	for {
		if s.closed.Load() {
			return Message{}, ErrClosed
		}
		if err := ctx.Err(); err != nil {
			return Message{}, err
		}
		if s.c.br.buffered() == 0 {
			if err := s.wait(ctx); err != nil {
				return Message{}, s.failed(err)
			}
		}
		r, err := s.c.recvScratch()
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				err = s.c.closedBy(cerr)
			}
			return Message{}, s.failed(err)
		}
		m, ok, err := s.message(r)
		s.c.done()
		if err != nil {
			return Message{}, s.failed(s.c.seterr(err)) // not a message to return
		}
		if ok {
			return m, nil
		}
	}
}

// failed returns ErrClosed in place of the error Close made a read fail with.
func (s *Subscription) failed(err error) error {
	if s.closed.Load() {
		return ErrClosed
	}
	return err
}

// wait blocks until the start of a reply is buffered. Only ctx bounds it:
// its end interrupts the read through the read deadline, which leaves the
// connection good, as no frame bytes have been consumed by the parser.
func (s *Subscription) wait(ctx context.Context) error {
	br := &s.c.br
	// Setting the deadline may undo an interrupt that came first, so ctx is
	// checked after it. An interrupt that comes later ends the read.
	limitSet := false
	if err := s.nc.SetReadDeadline(br.limit); err == nil {
		br.dlset = br.hasLimit
		limitSet = br.hasLimit
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	br.reclaim()
	br.armed = true
	err := br.fillmore()
	br.armed = false
	if err == nil {
		return nil
	}
	cerr := ctx.Err()
	if errors.Is(err, os.ErrDeadlineExceeded) {
		if cerr != nil {
			return cerr
		}
		if limitSet {
			return context.DeadlineExceeded
		}
	}
	err = s.c.seterr(err)
	if cerr != nil {
		return s.c.closedBy(cerr)
	}
	return err
}

func (s *Subscription) beginReceive(ctx context.Context) {
	done := ctx.Done()
	s.c.br.watchLimit = done != nil
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waiting = true
	if done == s.done {
		return
	}
	if s.stop != nil {
		s.stop()
		s.stop = nil
	}
	s.gen++
	s.done = done
	if done != nil && !s.closed.Load() {
		gen := s.gen
		s.stop = context.AfterFunc(ctx, func() { s.interrupt(gen) })
	}
}

func (s *Subscription) endReceive(scope ctxScope) {
	s.mu.Lock()
	s.c.br.watchLimit = false
	s.waiting = false
	if s.c.br.canceled.Load() {
		s.c.br.dlset = true
		s.c.br.canceled.Store(false)
	}
	s.mu.Unlock()
	s.c.exitCtx(scope, nil)
}

// interrupt ends the read of the Receive whose context ended. The canceled
// flag keeps reader.arm from undoing the interrupt on a fragmented frame.
func (s *Subscription) interrupt(gen uint64) {
	s.mu.Lock()
	if s.waiting && gen == s.gen {
		s.c.br.canceled.Store(true)
		if err := s.nc.SetReadDeadline(time.Unix(1, 0)); err != nil {
			s.nc.Close() // the only way left to end the read
		}
	}
	s.mu.Unlock()
}

// message returns the message r holds. Other pushes, such as the confirmation
// of a subscription, hold none.
func (s *Subscription) message(r *Reply) (m Message, ok bool, err error) {
	if r.t == ReplyError {
		return m, false, RedisError(r.b)
	}
	aa := r.array
	if r.t != ReplyArray || len(aa) == 0 {
		return m, false, nil
	}
	switch kind := ss(aa[0].b); {
	case kind == "message" && len(aa) == 3:
		if m.Channel, err = s.name(&aa[1]); err == nil {
			m.Payload, err = aa[2].String()
			if err != nil && (aa[2].t == ReplyArray || aa[2].t == ReplyNil) &&
				aa[1].t == ReplyBulkString && m.Channel == "__redis__:invalidate" {
				return Message{}, false, nil
			}
		}
	case kind == "pmessage" && len(aa) == 4:
		if m.Pattern, err = s.name(&aa[1]); err == nil {
			if m.Channel, err = aa[2].String(); err == nil {
				m.Payload, err = aa[3].String()
			}
		}
	default:
		return m, false, nil
	}
	return m, err == nil, err
}

// name returns the channel or pattern r holds, as the string it was
// subscribed with if it is one of those.
func (s *Subscription) name(r *Reply) (string, error) {
	if name, ok := s.names[ss(r.b)]; ok && r.t == ReplyBulkString {
		return name, nil
	}
	return r.String()
}

// Close ends the Subscription and closes its connection. A Receive waiting in
// another goroutine fails with ErrClosed. Calling Close more than once is a
// no-op, and it always returns nil.
func (s *Subscription) Close() error {
	if s == nil || s.c == nil || !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	s.mu.Lock()
	if s.stop != nil {
		s.stop()
		s.stop = nil
	}
	s.mu.Unlock()
	// Closing the net.Conn alone is safe with a Receive in another
	// goroutine, which it unblocks: that one owns the Conn.
	s.nc.Close()
	s.cli.subs.Lock()
	delete(s.cli.subs.m, s)
	s.cli.subs.Unlock()
	return nil
}
