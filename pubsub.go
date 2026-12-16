package redisgo

import (
	"bytes"
	"context"
	"errors"
	"iter"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Message is a message published to a channel a Subscription listens to.
type Message struct {
	Channel string
	Pattern string // the pattern Channel matched, for a pattern subscription
	Payload string
}

// Subscription receives the messages published to its channels and patterns
// on a connection of its own. Subscribe, PSubscribe, Unsubscribe, and
// PUnsubscribe change them. The caller closes it; a nil or zero Subscription
// returns ErrClosed, and Close on it is a no-op.
//
// The ctx of a call, Client.Subscribe included, bounds that call alone. If
// it ends while Receive or ReceiveReply waits for a message, they return its
// error, and the Subscription stays usable: the read timeout applies only
// once a message starts to arrive. If it ends in the middle of a message, or
// after a subscription change was sent and before Redis confirmed it, the
// connection is closed. ErrInvalidArgument, ErrPending, an error returned by
// fn of ReceiveReply, ctx ending before a call sends or reads or while waiting
// for a message, and Redis refusing a subscription change before confirming
// any of it leave the Subscription usable; any other error, ErrClosed after
// Close included, ends it: subscribe again to resume.
//
// Only Close may be called while another goroutine is in a method of the
// Subscription. Inside a ReceiveReply callback, any other method except Close
// returns ErrPending.
type Subscription struct {
	cli *Client
	c   *Conn    // used by the goroutine in a method alone
	nc  net.Conn // of c

	// The channels and patterns subscribed to, to return them without a copy.
	channels, patterns map[string]string

	queue []Reply  // messages read before a confirmation, owned copies
	held  Reply    // the message of queue being returned
	lines bool     // a MONITOR stream, of lines instead of messages
	scope ctxScope // of the call, from begin to end

	// The context a call waits under is watched by an AfterFunc, kept from
	// one call to the next while they are given the same context.
	done <-chan struct{} // Done of the context watched

	mu      sync.Mutex
	stop    func() bool // stops the AfterFunc
	gen     uint64      // counts the contexts watched: the AfterFunc of an earlier one does nothing
	waiting bool        // a call is active; the AfterFunc may interrupt its I/O
	closed  atomic.Bool
}

// Subscribe opens a connection and subscribes it to channels, as
// Subscription.Subscribe adds them. channels may not be empty. It fails with
// ErrInvalidArgument for a nil ctx or invalid channel, ErrClosed, ErrProtocol
// on an unexpected confirmation, or the dial or SUBSCRIBE error.
func (c *Client) Subscribe(ctx context.Context, channels ...string) (*Subscription, error) {
	if len(channels) == 0 {
		return nil, errNoChannels
	}
	if err := checkStrings(channels); err != nil {
		return nil, err
	}
	return c.listen(ctx, func(s *Subscription) error { return s.change("SUBSCRIBE", channels) })
}

// PSubscribe is Subscribe for the channels matching glob-style patterns.
// patterns may not be empty.
func (c *Client) PSubscribe(ctx context.Context, patterns ...string) (*Subscription, error) {
	if len(patterns) == 0 {
		return nil, errNoChannels
	}
	if err := checkStrings(patterns); err != nil {
		return nil, err
	}
	return c.listen(ctx, func(s *Subscription) error { return s.change("PSUBSCRIBE", patterns) })
}

// Monitor opens a connection of its own, sends MONITOR, and yields each line
// that Redis then sends about the commands it runs. Breaking the loop closes
// the connection. On error (ErrInvalidArgument for a nil ctx, ErrClosed,
// RedisError, ErrProtocol, or a dial, network, or ctx error), Monitor yields
// that error and ends.
func (c *Client) Monitor(ctx context.Context) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		s, err := c.listen(ctx, (*Subscription).startMonitor)
		if err != nil {
			yield("", err)
			return
		}
		defer s.Close()
		for {
			line, err := s.line(ctx)
			if !yield(line, err) || err != nil {
				return
			}
		}
	}
}

// listen opens a connection outside the pool for a Subscription, which start
// sets up under ctx, and which Client.Close closes.
func (c *Client) listen(ctx context.Context, start func(s *Subscription) error) (*Subscription, error) {
	if ctx == nil {
		return nil, errNilCtx
	}
	if c == nil || c.ctx == nil || c.closed.Load() {
		return nil, ErrClosed
	}
	ctx, cancel := c.creationContext(ctx)
	defer cancel()
	conn, err := c.dialOutside(ctx, nil)
	if err != nil {
		if !isRefusal(err) && c.closed.Load() && context.Cause(ctx) == ErrClosed {
			return nil, ErrClosed
		}
		return nil, err
	}
	s := &Subscription{cli: c, c: conn, nc: transportConn(conn.conn)}
	closeRaw := sync.OnceFunc(func() { s.nc.Close() })
	stop := context.AfterFunc(ctx, closeRaw)
	scope, err := conn.enterCtx(ctx)
	if err == nil {
		err = conn.exitCtx(scope, start(s))
	}
	stopped := stop()
	if (!stopped || err == nil) && !isRefusal(err) {
		if cerr := ctx.Err(); cerr != nil {
			err = cerr
		}
	}
	if err != nil {
		closeRaw()
		conn.Close()
		if !isRefusal(err) && c.closed.Load() && context.Cause(ctx) == ErrClosed && (!stopped || errors.Is(err, context.Canceled)) {
			return nil, ErrClosed
		}
		return nil, err
	}
	if c.listened != nil {
		c.listened()
	}
	c.subs.Lock()
	if c.closed.Load() { // as Close may be, since ctx was checked
		c.subs.Unlock()
		closeRaw()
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

func (s *Subscription) startMonitor() error {
	s.lines = true
	if err := s.c.sendOwn("MONITOR"); err != nil {
		return err
	}
	r, err := s.c.recvScratch()
	if err != nil {
		return err
	}
	if !r.IsOK() {
		if err = r.Err(); err == nil {
			err = ErrProtocol
		}
	}
	s.c.releaseReply()
	return err
}

// Subscribe subscribes s to channels as well. channels may not be empty. It
// returns once Redis confirmed them, so messages published to them from then
// on are received; those that arrive before that are kept for the next
// Receive or ReceiveReply, in order. If Redis refuses the command, Subscribe
// returns its error and s is as it was.
func (s *Subscription) Subscribe(ctx context.Context, channels ...string) error {
	return s.update(ctx, "SUBSCRIBE", channels)
}

// PSubscribe is Subscribe for the channels matching glob-style patterns.
// patterns may not be empty.
func (s *Subscription) PSubscribe(ctx context.Context, patterns ...string) error {
	return s.update(ctx, "PSUBSCRIBE", patterns)
}

// Unsubscribe is Subscribe that ends the subscription to channels: once it
// returns, no message published to them is received. channels may not be
// empty; to end every subscription, Close s.
func (s *Subscription) Unsubscribe(ctx context.Context, channels ...string) error {
	return s.update(ctx, "UNSUBSCRIBE", channels)
}

// PUnsubscribe is Unsubscribe for patterns. patterns may not be empty.
func (s *Subscription) PUnsubscribe(ctx context.Context, patterns ...string) error {
	return s.update(ctx, "PUNSUBSCRIBE", patterns)
}

func (s *Subscription) update(ctx context.Context, cmd string, names []string) error {
	if len(names) == 0 {
		switch cmd {
		case "UNSUBSCRIBE":
			return errNoUnsub
		case "PUNSUBSCRIBE":
			return errNoPUnsub
		}
		return errNoChannels
	}
	if err := checkStrings(names); err != nil {
		return err
	}
	if ctx == nil {
		return errNilCtx
	}
	if err := s.begin(ctx); err != nil {
		return err
	}
	defer s.end()
	if err := s.change(cmd, names); err != nil {
		if cerr := ctx.Err(); cerr != nil && s.c.err != nil {
			err = s.c.closedBy(cerr)
		}
		return s.failed(err)
	}
	return nil
}

// change sends cmd, one of the subscription commands, for names, and reads
// the confirmation of each, keeping the messages that come first. An error
// that leaves s as it was is returned with the connection open.
func (s *Subscription) change(cmd string, names []string) error {
	kind, set, add := "subscribe", &s.channels, true
	switch cmd {
	case "PSUBSCRIBE":
		kind, set = "psubscribe", &s.patterns
	case "UNSUBSCRIBE":
		kind, add = "unsubscribe", false
	case "PUNSUBSCRIBE":
		kind, set, add = "punsubscribe", &s.patterns, false
	}
	if err := s.c.sendOwn(cmd, names); err != nil {
		return err
	}
	for i := 0; i < len(names); {
		r, err := s.c.recvScratch()
		if err != nil {
			return err
		}
		if isMessage(r) {
			s.queue = append(s.queue, r.clone())
			s.c.releaseReply()
			continue
		}
		if r.t == ReplyError {
			err := error(RedisError(r.b))
			s.c.releaseReply()
			if i == 0 {
				return err // Redis refused the command
			}
			return s.c.seterr(err) // after it confirmed a part of it
		}
		err = s.confirm(r, kind, names[i], set, add)
		s.c.releaseReply()
		if err != nil {
			return s.c.seterr(err)
		}
		i++
	}
	return nil
}

// confirm checks that r confirms the subscription change kind for name, and
// applies it to set: add name, or remove it.
func (s *Subscription) confirm(r *Reply, kind, name string, set *map[string]string, add bool) error {
	count, ok := pushAckCount(r)
	if !ok || r.array[0].t != ReplyBulkString || ss(r.array[0].b) != kind ||
		r.array[1].t != ReplyBulkString || ss(r.array[1].b) != name {
		return ErrProtocol
	}
	if add {
		if *set == nil {
			*set = make(map[string]string)
		}
		(*set)[name] = name
	} else {
		delete(*set, name)
	}
	if count != int64(len(s.channels)+len(s.patterns)) {
		return ErrProtocol
	}
	return nil
}

func pushAckCount(r *Reply) (int64, bool) {
	if r.t != ReplyArray || len(r.array) != 3 ||
		(r.array[1].t != ReplyBulkString && r.array[1].t != ReplyNil) || r.array[2].t != ReplyInteger || r.array[2].i < 0 {
		return 0, false
	}
	return r.array[2].i, true
}

// isMessage reports whether r is a message published to a channel, or to one
// that matched a pattern.
func isMessage(r *Reply) bool {
	if r.t != ReplyArray || len(r.array) < 3 || r.array[0].t != ReplyBulkString {
		return false
	}
	kind := ss(r.array[0].b)
	return kind == "message" && len(r.array) == 3 || kind == "pmessage" && len(r.array) == 4
}

// clone returns a copy of r that owns its bytes, to keep past the next read.
func (r *Reply) clone() Reply {
	c := Reply{t: r.t, i: r.i, b: bytes.Clone(r.b)}
	if r.t == ReplyArray {
		c.array = make([]Reply, len(r.array))
		for i := range r.array {
			c.array[i] = r.array[i].clone()
		}
	}
	return c
}

// Receive waits for the next message and returns a copy of it; use
// ReceiveReply to read payloads in place without a copy or to read
// non-string pushes such as client-tracking invalidations. Confirmations of
// subscription changes and client-tracking invalidations are skipped. A nil
// ctx fails with ErrInvalidArgument.
func (s *Subscription) Receive(ctx context.Context) (Message, error) {
	if ctx == nil {
		return Message{}, errNilCtx
	}
	if err := s.begin(ctx); err != nil {
		return Message{}, err
	}
	defer s.end()
	for {
		r, err := s.next(ctx)
		if err != nil {
			return Message{}, err
		}
		m, ok, err := s.message(r)
		s.release()
		if err != nil {
			return Message{}, s.failed(s.c.seterr(err)) // not a message to return
		}
		if ok {
			return m, nil
		}
	}
}

// ReceiveReply is Receive that passes the next message to fn as Redis pushed
// it, read in place: the array "message", channel, payload, or "pmessage",
// pattern, channel, payload. Unlike Receive, it also passes a message whose
// payload is not a string, such as a client-tracking invalidation on
// __redis__:invalidate. Use it to read a payload without a copy; Receive is
// simpler otherwise. It returns what fn returns. A nil ctx or fn fails with
// ErrInvalidArgument.
func (s *Subscription) ReceiveReply(ctx context.Context, fn func(r *Reply) error) error {
	if fn == nil {
		return errNilFunc
	}
	if ctx == nil {
		return errNilCtx
	}
	if err := s.begin(ctx); err != nil {
		return err
	}
	r, err := s.next(ctx)
	s.end()
	if err != nil {
		return err
	}
	defer s.release()
	s.c.hold |= holdReply
	return fn(r)
}

// line returns the next line of a MONITOR stream.
func (s *Subscription) line(ctx context.Context) (string, error) {
	if ctx == nil {
		return "", errNilCtx
	}
	if err := s.begin(ctx); err != nil {
		return "", err
	}
	defer s.end()
	r, err := s.next(ctx)
	if err != nil {
		return "", err
	}
	line := string(r.b)
	s.release()
	return line, nil
}

// begin starts a call of s under ctx, not nil, until end.
func (s *Subscription) begin(ctx context.Context) error {
	if s == nil || s.c == nil || s.closed.Load() {
		return ErrClosed
	}
	if err := s.c.dead(); err != nil {
		return err
	}
	if s.c.hold != 0 {
		return ErrPending // in the callback of ReceiveReply
	}
	scope, err := s.c.enterCtx(ctx)
	if err != nil {
		return err
	}
	s.scope = scope
	s.watchCtx(ctx)
	if err := ctx.Err(); err != nil {
		s.end()
		return err
	}
	return nil
}

// next returns the next message for s, or line if s is a MONITOR stream, read
// in place until release.
func (s *Subscription) next(ctx context.Context) (*Reply, error) {
	if s.held.t != typeUnset {
		s.held = Reply{} // released
	}
	for {
		if s.closed.Load() {
			return nil, ErrClosed
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(s.queue) > 0 {
			s.held, s.queue[0] = s.queue[0], Reply{}
			if s.queue = s.queue[1:]; len(s.queue) == 0 {
				s.queue = nil
			}
			return &s.held, nil
		}
		if s.c.br.buffered() == 0 {
			if err := s.awaitReply(ctx); err != nil {
				return nil, s.failed(err)
			}
		}
		r, err := s.c.recvScratch()
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				err = s.c.closedBy(cerr)
			}
			return nil, s.failed(err)
		}
		if r.t == ReplyError {
			err := RedisError(r.b)
			s.c.releaseReply()
			return nil, s.failed(s.c.seterr(err))
		}
		if s.lines && r.t == ReplySimpleString || !s.lines && isMessage(r) {
			return r, nil
		}
		confirmation := !s.lines && isConfirmation(r)
		s.c.releaseReply()
		if !confirmation {
			return nil, s.failed(s.c.seterr(ErrProtocol))
		}
	}
}

// isConfirmation reports whether r confirms a change of the subscriptions.
func isConfirmation(r *Reply) bool {
	if _, ok := pushAckCount(r); !ok || r.array[0].t != ReplyBulkString {
		return false
	}
	switch ss(r.array[0].b) {
	case "subscribe", "psubscribe", "unsubscribe", "punsubscribe":
		return true
	}
	return false
}

// release ends the use of the message that next returned.
func (s *Subscription) release() {
	if s.held.t != typeUnset {
		s.held.release()
		s.held = Reply{}
	}
	s.c.releaseReply()
}

// failed returns ErrClosed in place of the error Close made a read fail with.
func (s *Subscription) failed(err error) error {
	if s.closed.Load() {
		return ErrClosed
	}
	return err
}

// awaitReply blocks until the start of a reply is buffered. Only ctx bounds it:
// its end interrupts the read through the read deadline, which leaves the
// connection good, as no frame bytes have been consumed by the parser.
func (s *Subscription) awaitReply(ctx context.Context) error {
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
			return deadlineErr(ctx)
		}
	}
	err = s.c.seterr(err)
	if cerr != nil {
		return s.c.closedBy(cerr)
	}
	return err
}

// watchCtx makes the end of ctx interrupt the I/O of the call of s until end.
func (s *Subscription) watchCtx(ctx context.Context) {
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

func (s *Subscription) end() {
	s.mu.Lock()
	s.c.br.watchLimit = false
	s.waiting = false
	if s.c.br.canceled.Load() {
		s.c.br.dlset = true
		s.c.br.canceled.Store(false)
	}
	ended := s.c.err != nil // an error closed its connection
	if ended && s.stop != nil {
		s.stop()
		s.stop, s.done = nil, nil
	}
	s.mu.Unlock()
	s.c.exitCtx(s.scope, nil)
	if ended { // which Client.Close no longer needs to close
		if s.held.t != typeUnset {
			s.held.release()
			s.held = Reply{}
		}
		s.queue = nil
		s.cli.subs.Lock()
		delete(s.cli.subs.m, s)
		s.cli.subs.Unlock()
	}
}

// interrupt ends the read of the call whose context ended. The canceled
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

// message returns the message r holds, or false for a client-tracking
// invalidation, whose payload is no string. A message whose channel, pattern,
// or payload is no string is ErrProtocol: Receive does not await it.
func (s *Subscription) message(r *Reply) (m Message, ok bool, err error) {
	aa := r.array
	if len(aa) == 3 {
		if m.Channel, err = subscribed(s.channels, &aa[1]); err == nil {
			m.Payload, err = aa[2].String()
			if err != nil && (aa[2].t == ReplyArray || aa[2].t == ReplyNil) &&
				aa[1].t == ReplyBulkString && m.Channel == "__redis__:invalidate" {
				return Message{}, false, nil
			}
		}
	} else if m.Pattern, err = subscribed(s.patterns, &aa[1]); err == nil {
		if m.Channel, err = aa[2].String(); err == nil {
			m.Payload, err = aa[3].String()
		}
	}
	if err != nil {
		return Message{}, false, ErrProtocol
	}
	return m, true, nil
}

// subscribed returns the channel or pattern r holds, as the string it was
// subscribed with if it is one of names.
func subscribed(names map[string]string, r *Reply) (string, error) {
	if name, ok := names[ss(r.b)]; ok && r.t == ReplyBulkString {
		return name, nil
	}
	return r.String()
}

// Close ends the Subscription and closes its connection. A call waiting in
// another goroutine fails with ErrClosed. Calling Close on a nil, zero, or
// already closed Subscription is a no-op, and it returns nil.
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
	// Closing the net.Conn alone is safe with a call in another goroutine,
	// which it unblocks: that one owns the Conn.
	s.nc.Close()
	s.cli.subs.Lock()
	delete(s.cli.subs.m, s)
	s.cli.subs.Unlock()
	return nil
}
