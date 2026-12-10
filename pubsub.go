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
	waiting bool        // Receive waits for a message, which the AfterFunc may interrupt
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
	conn, err := c.Dial(ctx)
	if err != nil {
		if c.closed.Load() {
			return nil, ErrClosed
		}
		return nil, err
	}
	scope, err := conn.enterCtx(ctx)
	if err == nil {
		args := [1]any{names}
		err = conn.send(cmd, args[:], sendAny)
		// Redis confirms each name, and nothing precedes that on a new conn.
		// The confirmations are awaited like the reply to a blocking command,
		// for the end of ctx or of the Client to interrupt the wait.
		conn.owner = c.ctx
		defer context.AfterFunc(c.ctx, conn.interrupt)()
		conn.br.block, conn.blockIn = 1, len(names)
		for i := 0; err == nil && i < len(names); i++ {
			var r *Reply
			if r, err = conn.recvScratch(); err == nil {
				_, err = r.Array()
				conn.done()
			}
		}
		err = conn.exitCtx(scope, err)
	}
	if err != nil {
		conn.Close()
		if c.closed.Load() {
			return nil, ErrClosed
		}
		return nil, err
	}
	s := &Subscription{cli: c, c: conn, nc: conn.conn, names: make(map[string]string, len(names))}
	for _, name := range names {
		s.names[name] = name
	}
	c.subs.Lock()
	if c.subs.m == nil {
		c.subs.m = make(map[*Subscription]struct{})
	}
	c.subs.m[s] = struct{}{}
	c.subs.Unlock()
	if c.closed.Load() { // Client.Close may have missed s
		s.Close()
		return nil, ErrClosed
	}
	return s, nil
}

// Receive waits for the next message, however long it takes. If ctx ends
// first, it returns the error of ctx and the Subscription stays usable. Any
// other error ends it, such as ErrClosed after Close or that of a broken
// connection. Subscribe again to resume.
func (s *Subscription) Receive(ctx context.Context) (Message, error) {
	if s == nil || s.c == nil {
		return Message{}, ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if s.closed.Load() {
			return Message{}, ErrClosed
		}
		if err := s.c.dead(); err != nil {
			return Message{}, err
		}
		if err := ctx.Err(); err != nil {
			return Message{}, err
		}
		if s.c.br.buffered() == 0 {
			if err := s.wait(ctx); err != nil {
				return Message{}, s.failed(err)
			}
		}
		// What began to arrive is read under the read timeout.
		r, err := s.c.recvScratch()
		if err != nil {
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
// connection good, as no part of a reply has been read.
func (s *Subscription) wait(ctx context.Context) error {
	if done := ctx.Done(); done != s.done {
		s.watch(ctx, done)
	}
	br := &s.c.br
	s.setWaiting(true)
	// Lifting the deadline may undo an interrupt that came first, so ctx is
	// checked after it. An interrupt that comes later ends the read.
	_ = s.nc.SetReadDeadline(time.Time{})
	var err error
	if ctx.Err() == nil {
		br.reclaim()
		br.armed = true // the deadline is set as it must be
		err = br.fillmore()
	}
	s.setWaiting(false)
	br.armed, br.dlset = false, true // an interrupt may have set a deadline
	if err != nil {
		cerr := ctx.Err()
		if cerr == nil || !errors.Is(err, os.ErrDeadlineExceeded) {
			err = s.c.seterr(err) // not the interrupt: the connection broke
		}
		if cerr != nil {
			return cerr
		}
		return err
	}
	if br.buffered() == 0 {
		return ctx.Err()
	}
	return nil
}

func (s *Subscription) setWaiting(waiting bool) {
	s.mu.Lock()
	s.waiting = waiting
	s.mu.Unlock()
}

// watch makes the end of ctx, whose Done is done, interrupt a wait.
func (s *Subscription) watch(ctx context.Context, done <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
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

// interrupt ends the wait of the Receive whose context ended.
func (s *Subscription) interrupt(gen uint64) {
	s.mu.Lock()
	if s.waiting && gen == s.gen {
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
