package redisgo

import (
	"context"
	"crypto/tls"
	"errors"
	"iter"
	"sync"
	"sync/atomic"
	"time"
)

// PoolStats reports connection pool statistics for a Client: Open, InUse, and
// Idle as of now, the other fields as totals since the Client was opened. The
// connections of Dial, Subscribe, PSubscribe, and Monitor are not counted.
//
// Dials and MaxIdleClosed growing together mean WithMaxIdle is below peak
// concurrency.
type PoolStats struct {
	Open  int // total connections currently owned by the pool (InUse + Idle)
	InUse int // connections currently borrowed for active operations
	Idle  int // connections currently idle in the pool

	Dials             uint64        // connections dialed by the pool
	WaitCount         uint64        // waits for a connection at the WithMaxActive limit
	WaitDuration      time.Duration // total time of those waits
	MaxIdleClosed     uint64        // connections closed on return because the pool held WithMaxIdle idle ones
	MaxIdleTimeClosed uint64        // connections closed by WithMaxIdleTime
	MaxConnTimeClosed uint64        // connections closed by WithMaxConnTime
}

// poolEpoch is the origin of the pool clock. time.Since reads it from the
// monotonic clock alone, at less than half the cost of time.Now.
var poolEpoch = time.Now()

// poolConn is a conn borrowed from the pool.
type poolConn struct {
	c   *Conn
	now time.Duration // when it was borrowed, on the pool clock, if Client.timed
}

// Client is a pool of connections to one Redis server, safe for concurrent
// use. Close it when done; a nil or zero Client returns [ErrClosed], and
// Close on it is a no-op.
//
// Each single-command call may run on any pooled connection, so single-command
// methods refuse connection-state commands (SELECT, AUTH, HELLO with AUTH or
// SETNAME, RESET, QUIT, ASKING, READONLY, READWRITE, CLIENT SETNAME/SETINFO/
// CACHING/NO-EVICT/NO-TOUCH/TRACKING/KILL, SCRIPT DEBUG) and connection-
// dependent commands (WAIT, WAITAOF). Use dial options ([WithDB],
// [WithPassword], [WithClientName]) or [Client.WithConn] / [Client.Pipeline].
// A pooled connection mutated by a callback is closed on release instead of
// returned to the pool (WAIT and WAITAOF leave it reusable).
type Client struct {
	dial     DialFunc
	addr     string
	dialOpts dialOptions
	custom   bool // true if dial was supplied via WithDialer

	maxIdle     int
	maxActive   int64
	maxIdleTime time.Duration
	maxConnTime time.Duration
	healthCheck time.Duration

	active atomic.Int64  // conns owned, idle ones included
	slots  chan struct{} // a token per conn owned, if maxActive > 0
	closed atomic.Bool
	// Ended by Close, to wake up waiting borrows and blocking commands.
	ctx    context.Context
	cancel context.CancelFunc

	ch chan *Conn // idle conns

	subs struct {
		sync.Mutex
		m map[*Subscription]struct{} // open ones, which Close closes
	}

	// totals of PoolStats
	dials             atomic.Uint64
	waits             atomic.Uint64
	waitNanos         atomic.Int64
	maxIdleClosed     atomic.Uint64
	maxIdleTimeClosed atomic.Uint64
	maxConnTimeClosed atomic.Uint64

	clock    func() time.Duration // replaces the pool clock in tests
	listened func()               // runs in listen before it keeps a Subscription, in tests
}

// Open creates a Client for the Redis at addr, a host and a port as in
// "localhost:6379", with the given options. OpenURL takes a URL.
// Connections are dialed lazily on first use: Exec of PING verifies that one
// can be. An invalid addr or option fails with ErrInvalidArgument.
func Open(addr string, ops ...Option) (*Client, error) {
	o, err := applyClientOptions(defaultClientOptions, ops)
	if err != nil {
		return nil, err
	}
	if o.dialFunc == nil {
		if err := checkAddr(addr, &o.dial, true); err != nil {
			return nil, err
		}
	}
	return newClient(addr, o)
}

// OpenURL is Open for a URL, which it reads as DialURL does. It refuses
// WithDialer, which does not use the URL: use Open.
func OpenURL(rawurl string, ops ...Option) (*Client, error) {
	addr, baseDial, err := parseDialURL(rawurl)
	if err != nil {
		return nil, err
	}
	base := defaultClientOptions
	base.dial = baseDial
	o, err := applyClientOptions(base, ops)
	if err != nil {
		return nil, err
	}
	if o.dialFunc != nil {
		return nil, errDialerURL
	}
	if err := checkAddr(addr, &o.dial, true); err != nil {
		return nil, err
	}
	return newClient(addr, o)
}

func newClient(addr string, o clientOptions) (*Client, error) {
	if o.dialFunc != nil && addr != "" {
		return nil, errDialerAddr
	}
	d := o.dial
	if d.tlsConfig != nil {
		d.tlsConfig = d.tlsConfig.Clone()
	}
	c := &Client{
		addr:        addr,
		dialOpts:    d,
		custom:      o.dialFunc != nil,
		maxIdle:     o.maxIdle,
		maxActive:   o.maxActive,
		maxIdleTime: o.maxIdleTime,
		maxConnTime: o.maxConnTime,
		healthCheck: o.healthCheck,
	}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	if o.dialFunc != nil {
		c.dial = o.dialFunc
	} else {
		c.dial = func(ctx context.Context) (*Conn, error) {
			return dialWithOptions(ctx, addr, d)
		}
	}
	if c.maxIdle > 0 {
		c.ch = make(chan *Conn, c.maxIdle)
	}
	if c.maxActive > 0 {
		c.slots = make(chan struct{}, c.maxActive)
	}
	return c, nil
}

// Stats returns the pool's statistics, which are sampled without locking and
// approximate under concurrent use. A nil or zero Client returns a zero
// PoolStats.
func (c *Client) Stats() PoolStats {
	if c == nil {
		return PoolStats{}
	}
	open := int(c.active.Load())
	idle := min(len(c.ch), open) // sampled apart, so keep Open >= Idle
	return PoolStats{
		Open:  open,
		InUse: max(open-idle, 0),
		Idle:  idle,

		Dials:             c.dials.Load(),
		WaitCount:         c.waits.Load(),
		WaitDuration:      time.Duration(c.waitNanos.Load()),
		MaxIdleClosed:     c.maxIdleClosed.Load(),
		MaxIdleTimeClosed: c.maxIdleTimeClosed.Load(),
		MaxConnTimeClosed: c.maxConnTimeClosed.Load(),
	}
}

// Dial opens a Conn outside the pool with the Client's dial options and the
// given overrides, for long-lived use. The Conn does not count toward
// WithMaxActive, and the caller closes it: Client.Close neither closes it
// nor ends a call on it. It fails with ErrInvalidArgument for a nil ctx, an
// invalid option, or a WithDialer that returns an unusable Conn, with
// ErrClosed if c is nil, zero, closed, or closed while dialing, or with the
// error of Dial or WithDialer.
func (c *Client) Dial(ctx context.Context, ops ...ConnOption) (*Conn, error) {
	if ctx == nil {
		return nil, errNilCtx
	}
	if len(ops) > 0 {
		if _, err := applyConnOptions(defaultConnOptions, ops); err != nil {
			return nil, err
		}
	}
	if c == nil || c.ctx == nil || c.closed.Load() {
		return nil, ErrClosed
	}
	ctx, stop := c.creationContext(ctx)
	defer stop()
	conn, err := c.dialOutside(ctx, ops)
	if err == nil {
		err = ctx.Err()
	}
	if !isRefusal(err) && c.closed.Load() && (err == nil || context.Cause(ctx) == ErrClosed) {
		err = ErrClosed
	}
	if err != nil {
		if conn != nil {
			conn.Close()
		}
		return nil, err
	}
	return conn, nil
}

func (c *Client) creationContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(c.ctx, func() { cancel(ErrClosed) })
	return ctx, func() {
		stop()
		cancel(nil)
	}
}

func (c *Client) dialOutside(ctx context.Context, ops []ConnOption) (*Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !c.custom {
		d := c.dialOpts
		if len(ops) > 0 {
			co, err := applyConnOptions(d.conn, ops)
			if err != nil {
				return nil, err
			}
			d.conn = co
		}
		return dialWithOptions(ctx, c.addr, d)
	}
	if len(ops) > 0 {
		if _, err := applyConnOptions(c.dialOpts.conn, ops); err != nil {
			return nil, err
		}
	}
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, err
	}
	if err := checkDialedConn(conn); err != nil {
		return nil, err
	}
	if len(ops) > 0 {
		base := connOptions{
			rbuf:     conn.br.sz,
			wbuf:     conn.bw.Size(),
			rtimeout: conn.br.timeout,
			wtimeout: conn.wtimeout,
		}
		co, err := applyConnOptions(base, ops)
		if err != nil {
			conn.Close()
			return nil, err
		}
		conn.br.timeout = co.rtimeout
		conn.wtimeout = co.wtimeout
		if err := conn.resizeBuffers(co.rbuf, co.wbuf); err != nil {
			conn.Close()
			return nil, err
		}
	}
	return conn, nil
}

// Close closes the idle connections of the pool, the Subscriptions, and active
// Monitor streams, and makes the calls that wait, for the pool, a dial, a
// Subscription, Monitor, or the reply to a blocking command, and those to
// come, fail with ErrClosed. The other connections of the pool are closed when
// their calls finish. Calling Close on a nil, zero, or already closed Client
// is a no-op and returns nil.
func (c *Client) Close() error {
	if c == nil || c.ctx == nil {
		return nil
	}
	if c.closed.CompareAndSwap(false, true) {
		c.drain()
		c.cancel()
	}
	c.drain()
	c.subs.Lock()
	subs := c.subs.m
	c.subs.m = nil
	c.subs.Unlock()
	for s := range subs {
		s.Close()
	}
	return nil
}

func (c *Client) drain() {
	for {
		select {
		case conn := <-c.ch:
			c.closeconn(conn)
		default:
			return
		}
	}
}

func (c *Client) acquire(ctx context.Context) (poolConn, error) {
	if c == nil || c.ctx == nil { // nil, or zero: none that Open made
		return poolConn{}, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return poolConn{}, err
	}
	for {
		if c.closed.Load() {
			return poolConn{}, ErrClosed
		}
		var conn *Conn
		waited := false
		select {
		case conn = <-c.ch:
		default:
			if c.slots == nil {
				return c.dialconn(ctx)
			}
			select {
			case c.slots <- struct{}{}:
				return c.dialconn(ctx)
			default:
			}
			// At the WithMaxActive limit: wait for a conn or a slot.
			var err error
			start := time.Now()
			select {
			case conn = <-c.ch:
				waited = true
			case c.slots <- struct{}{}:
			case <-ctx.Done():
				err = ctx.Err()
			case <-c.ctx.Done():
				err = ErrClosed
			}
			c.waits.Add(1)
			c.waitNanos.Add(int64(time.Since(start)))
			if err != nil {
				return poolConn{}, err
			}
			if !waited {
				return c.dialconn(ctx)
			}
		}
		conn.err = nil // errReturned, of put
		pc := poolConn{c: conn}
		timed := c.timed()
		if timed {
			pc.now = c.now() // before the check of closed, which a clock of a test may close c for
		}
		if c.closed.Load() { // as Close may be, since c gave conn
			c.closeconn(conn)
			if err := ctx.Err(); err != nil {
				return poolConn{}, err
			}
			continue
		}
		if timed && c.expired(conn, pc.now) {
			c.closeconn(conn)
			if err := ctx.Err(); err != nil {
				return poolConn{}, err
			}
			continue
		}
		if waited && ctx.Err() != nil {
			c.recycle(pc)
			return poolConn{}, ctx.Err()
		}
		if c.healthCheck > 0 && pc.now-conn.usedAt >= c.healthCheck {
			if err := c.checkHealth(ctx, conn); err != nil {
				c.closeconn(conn)
				if cerr := ctx.Err(); cerr != nil {
					return poolConn{}, cerr
				}
				if c.closed.Load() {
					return poolConn{}, ErrClosed
				}
				if errors.Is(err, context.DeadlineExceeded) {
					return poolConn{}, err
				}
				continue
			}
			if err := ctx.Err(); err != nil {
				c.recycle(pc)
				return poolConn{}, err
			}
			if c.closed.Load() {
				c.closeconn(conn)
				return poolConn{}, ErrClosed
			}
		}
		return pc, nil
	}
}

func (c *Client) timed() bool {
	return c.maxIdleTime > 0 || c.maxConnTime > 0 || c.healthCheck > 0
}

// now returns the time on the pool clock.
func (c *Client) now() time.Duration {
	if c.clock != nil {
		return c.clock()
	}
	return time.Since(poolEpoch)
}

// expired reports whether conn is past its idle time or its lifetime at now,
// and counts it if so.
func (c *Client) expired(conn *Conn, now time.Duration) bool {
	if c.maxIdleTime > 0 && now-conn.usedAt > c.maxIdleTime {
		c.maxIdleTimeClosed.Add(1)
		return true
	}
	if c.maxConnTime > 0 && now-conn.createdAt > c.maxConnTime {
		c.maxConnTimeClosed.Add(1)
		return true
	}
	return false
}

func (c *Client) checkHealth(ctx context.Context, conn *Conn) (err error) {
	if d, ok := ctx.Deadline(); ok {
		conn.setLimit(d, nil)
		defer conn.setLimit(time.Time{}, nil)
	}
	transport := conn.conn
	if secure, ok := transport.(*tls.Conn); ok {
		transport = secure.NetConn()
	}
	interrupt := sync.OnceFunc(func() { transport.Close() })
	stopCaller := context.AfterFunc(ctx, interrupt)
	stopClient := context.AfterFunc(c.ctx, interrupt)
	defer func() {
		callerStopped, clientStopped := stopCaller(), stopClient()
		if !callerStopped || !clientStopped {
			interrupt()
			err = ctx.Err()
			if err == nil {
				err = ErrClosed
			}
		}
	}()
	err = conn.call("PONG", "PING")
	if err != nil && conn.br.hasLimit && conn.err != nil && conn.timedOutByLimit(err) {
		return deadlineErr(ctx)
	}
	return err
}

func (c *Client) dialconn(ctx context.Context) (poolConn, error) {
	c.active.Add(1)
	if c.closed.Load() {
		c.release()
		return poolConn{}, ErrClosed
	}
	dialed := false
	defer func() {
		if !dialed {
			c.release() // the DialFunc panicked
		}
	}()
	dialCtx, stop := c.creationContext(ctx)
	defer stop()
	conn, err := c.dial(dialCtx)
	dialed = true
	if err == nil {
		err = checkDialedConn(conn)
	}
	if err != nil {
		c.release()
		if !isRefusal(err) && c.closed.Load() && context.Cause(dialCtx) == ErrClosed {
			return poolConn{}, ErrClosed
		}
		return poolConn{}, err
	}
	c.dials.Add(1)
	if c.closed.Load() {
		c.closeconn(conn)
		return poolConn{}, ErrClosed
	}
	if conn.state&stateWatch != 0 {
		conn.state |= stateKill
	}
	conn.state &^= stateChanged
	conn.owner, conn.disown = c.ctx, context.AfterFunc(c.ctx, conn.interrupt)
	pc := poolConn{c: conn}
	if c.timed() {
		pc.now = c.now()
		conn.createdAt, conn.usedAt, conn.stamped = pc.now, pc.now, conn.writes
	}
	if err := ctx.Err(); err != nil {
		c.recycle(pc)
		return poolConn{}, err
	}
	return pc, nil
}

func (c *Client) release() {
	c.active.Add(-1)
	if c.slots != nil {
		<-c.slots
	}
}

func checkDialedConn(conn *Conn) error {
	switch {
	case conn == nil:
		return errNilConn
	case conn.conn == nil:
		return errZeroConn
	case conn.closed || conn.err != nil:
		return errClosedDialConn
	case conn.owner != nil || conn.hold != 0 || conn.inWatch:
		return errInUseDialConn
	}
	return nil
}

// recycle returns pc to the pool, or closes it.
func (c *Client) recycle(pc poolConn) {
	conn := pc.c
	if conn.err != nil || conn.pd != 0 || conn.state != 0 || c.closed.Load() {
		c.closeconn(conn)
		return
	}
	if c.timed() {
		// A call that wrote nothing leaves conn as idle as it was. Any other
		// used it until now, which the time it borrowed conn at stands for
		// after a single round trip: that spares a clock read. With more
		// writes or a blocking command, the call may have taken long.
		now := pc.now
		n := conn.writes - conn.stamped
		if c.maxConnTime > 0 || n > 1 || conn.blocked {
			now = c.now()
			conn.blocked = false
		}
		if n != 0 {
			conn.usedAt, conn.stamped = now, conn.writes
		}
		if c.maxConnTime > 0 && now-conn.createdAt > c.maxConnTime {
			c.maxConnTimeClosed.Add(1)
			c.closeconn(conn)
			return
		}
	}
	conn.err = errReturned // for whoever kept conn from a callback
	select {
	case c.ch <- conn:
		if c.closed.Load() {
			c.drain()
		}
	default:
		c.maxIdleClosed.Add(1)
		c.closeconn(conn)
	}
}

func (c *Client) closeconn(conn *Conn) {
	if conn.disown != nil {
		conn.disown()
	}
	conn.ctx, conn.wctx, conn.wmore, conn.cctx, conn.limitOwner, conn.pipe = nil, nil, nil, nil, nil, pipeline{}
	conn.inWatch, conn.watchEnded = false, false
	if conn.err == errReturned {
		conn.err = nil
	}
	conn.Close()
	c.release()
}

func (c *Client) begin(ctx context.Context) (poolConn, error) {
	if ctx == nil {
		return poolConn{}, errNilCtx
	}
	ic, err := c.acquire(ctx)
	if err != nil {
		return ic, err
	}
	if d, ok := ctx.Deadline(); ok {
		ic.c.setLimit(d, ctx)
	}
	ic.c.cctx = ctx
	return ic, nil
}

func (c *Client) end(ic poolConn, err error) error {
	if ic.c.br.hasLimit {
		ic.c.setLimit(time.Time{}, nil)
	}
	ic.c.cctx, ic.c.scoped = nil, false
	c.recycle(ic)
	return err
}

// Core command execution methods — 100% signature-aligned with Conn.

// Exec runs cmd and discards the reply. It returns:
//   - [ErrInvalidArgument], before borrowing a connection or doing I/O, for a
//     nil ctx, a refused cmd (or [Command.Blocking] with a ctx that cannot end),
//     or an unusable connection from [WithDialer] or [WithNetDialer];
//   - [ErrClosed] if c is nil, zero, closed, or closed while waiting;
//   - a [RedisError] for an error reply, or for the first one nested in an
//     array reply (as a script can return);
//   - [ErrNil] for a nil reply, except for EVAL, EVAL_RO, EVALSHA, EVALSHA_RO,
//     FCALL, and FCALL_RO (where nil means no return value);
//   - [ErrProtocol], closing the connection, for invalid/oversized RESP2 or an
//     unexpected handshake reply;
//   - network, timeout (ctx deadline -> context.DeadlineExceeded; option
//     timeout -> os.ErrDeadlineExceeded), or ctx errors as-is.
//
// Getters return the same errors, [ErrNil] for any top-level nil reply (except
// [Client.OK], which returns false), and [ErrTypeMismatch] when the reply does
// not fit. Array getters return nested error replies before mismatches.
func (c *Client) Exec(ctx context.Context, cmd Command) error {
	n, size, err := prepareClientCmd(ctx, &cmd)
	if err != nil {
		return err
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return err
	}
	return c.end(ic, ic.c.doExec(&cmd, n, size))
}

// OK runs cmd and reports whether Redis replied "+OK" (true) or nil (false).
// Any other non-error reply is [ErrTypeMismatch]; other errors as [Client.Exec].
func (c *Client) OK(ctx context.Context, cmd Command) (bool, error) {
	n, size, err := prepareClientCmd(ctx, &cmd)
	if err != nil {
		return false, err
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return false, err
	}
	v, err := ic.c.doOK(&cmd, n, size)
	return v, c.end(ic, err)
}

// String runs cmd and returns a simple or bulk string reply owned by the
// caller. For zero-allocation reads, see [Client.AppendBytes] and
// [Client.WithReply]. Errors as [Client.Exec].
func (c *Client) String(ctx context.Context, cmd Command) (string, error) {
	n, size, err := prepareClientCmd(ctx, &cmd)
	if err != nil {
		return "", err
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return "", err
	}
	v, err := ic.c.doString(&cmd, n, size)
	return v, c.end(ic, err)
}

// Bytes runs cmd and returns a simple or bulk string reply as a []byte owned
// by the caller. For zero-allocation reads, see [Client.AppendBytes] and
// [Client.WithReply]. Errors as [Client.Exec].
func (c *Client) Bytes(ctx context.Context, cmd Command) ([]byte, error) {
	n, size, err := prepareClientCmd(ctx, &cmd)
	if err != nil {
		return nil, err
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return nil, err
	}
	v, err := ic.c.doBytes(&cmd, n, size)
	return v, c.end(ic, err)
}

// AppendBytes runs cmd and appends the reply (as [Client.Bytes] reads it) to
// dst, allocating nothing when dst has room; [Client.Bytes] is simpler when a
// fresh slice is fine. On error the returned slice keeps dst's elements and
// capacity. Errors as [Client.Exec].
//
//	buf, err = client.AppendBytes(ctx, buf[:0], redisgo.Cmd("GET", key))
func (c *Client) AppendBytes(ctx context.Context, dst []byte, cmd Command) ([]byte, error) {
	n, size, err := prepareClientCmd(ctx, &cmd)
	if err != nil {
		return dst, err
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return dst, err
	}
	v, err := ic.c.doAppendBytes(dst, &cmd, n, size)
	return v, c.end(ic, err)
}

// Int runs cmd and returns the reply as an int (parsed like [Client.Int64]);
// values outside int range fail with [ErrTypeMismatch]. Errors as [Client.Exec].
func (c *Client) Int(ctx context.Context, cmd Command) (int, error) {
	n, size, err := prepareClientCmd(ctx, &cmd)
	if err != nil {
		return 0, err
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return 0, err
	}
	v, err := ic.c.doInt(&cmd, n, size)
	return v, c.end(ic, err)
}

// Int64 runs cmd and returns an integer reply or exact Redis integer string
// (no leading '+' or leading zeros) as int64. Errors as [Client.Exec].
func (c *Client) Int64(ctx context.Context, cmd Command) (int64, error) {
	n, size, err := prepareClientCmd(ctx, &cmd)
	if err != nil {
		return 0, err
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return 0, err
	}
	v, err := ic.c.doInt64(&cmd, n, size)
	return v, c.end(ic, err)
}

// Float64 runs cmd and returns an integer reply or float string (no '_' or
// hexadecimal) as float64. Integers that int64 holds exactly but float64 would
// round fail with [ErrTypeMismatch]. Errors as [Client.Exec].
func (c *Client) Float64(ctx context.Context, cmd Command) (float64, error) {
	n, size, err := prepareClientCmd(ctx, &cmd)
	if err != nil {
		return 0, err
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return 0, err
	}
	v, err := ic.c.doFloat64(&cmd, n, size)
	return v, c.end(ic, err)
}

// Bool runs cmd and returns 1 (true) or 0 (false) from an integer or string
// reply. Any other value fails with [ErrTypeMismatch]. Errors as [Client.Exec].
func (c *Client) Bool(ctx context.Context, cmd Command) (bool, error) {
	n, size, err := prepareClientCmd(ctx, &cmd)
	if err != nil {
		return false, err
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return false, err
	}
	v, err := ic.c.doBool(&cmd, n, size)
	return v, c.end(ic, err)
}

// Strings runs cmd and returns an array reply as []string. Nil elements fail
// with [ErrTypeMismatch]: use [Client.BytesSlice] or [Client.Scan] into
// []Optional[string]. For hot paths, see [Client.WithReply]. Errors as
// [Client.Exec].
func (c *Client) Strings(ctx context.Context, cmd Command) ([]string, error) {
	n, size, err := prepareClientCmd(ctx, &cmd)
	if err != nil {
		return nil, err
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return nil, err
	}
	v, err := ic.c.doStrings(&cmd, n, size)
	return v, c.end(ic, err)
}

// BytesSlice runs cmd and returns an array reply as owned byte slices, with
// nil for nil elements. For hot paths, see [Client.WithReply]. Errors as
// [Client.Exec].
func (c *Client) BytesSlice(ctx context.Context, cmd Command) ([][]byte, error) {
	n, size, err := prepareClientCmd(ctx, &cmd)
	if err != nil {
		return nil, err
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return nil, err
	}
	v, err := ic.c.doBytesSlice(&cmd, n, size)
	return v, c.end(ic, err)
}

// StringMap runs cmd and returns a flat field/value array reply (such as
// HGETALL) as map[string]string; nil elements or duplicate fields fail with
// [ErrTypeMismatch]. Scan into []FieldValue to preserve order or duplicates.
// Errors as [Client.Exec].
func (c *Client) StringMap(ctx context.Context, cmd Command) (map[string]string, error) {
	n, size, err := prepareClientCmd(ctx, &cmd)
	if err != nil {
		return nil, err
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return nil, err
	}
	v, err := ic.c.doStringMap(&cmd, n, size)
	return v, c.end(ic, err)
}

// Scan runs cmd and unpacks the reply into dest as [Reply.Scan] does. Use it
// for multiple values or nullable values ([Optional]); single-value getters are
// shorter otherwise. For the SCAN command, use [Client.ScanKeys]. Errors as
// [Client.Exec].
func (c *Client) Scan(ctx context.Context, cmd Command, dest ...any) error {
	if err := checkScanDest(dest); err != nil {
		return err
	}
	n, size, err := prepareClientCmd(ctx, &cmd)
	if err != nil {
		return err
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return err
	}
	return c.end(ic, ic.c.doScan(&cmd, dest, n, size))
}

// WithReply runs cmd and passes the reply to fn, where [Reply.RawBytes] and
// [Reply.Array] inspect connection memory in place without copying; do not
// retain them past fn. Top-level error replies return [RedisError] without
// calling fn; nil replies and arrays with nested errors are passed to fn
// (read nested errors with [Reply.Err] or [Reply.Scan]) and fn's error is
// returned as-is. A nil fn fails with [ErrInvalidArgument]; other errors before
// fn runs as [Client.Exec].
func (c *Client) WithReply(ctx context.Context, cmd Command, fn func(r *Reply) error) error {
	if fn == nil {
		return errNilFunc
	}
	n, size, err := prepareClientCmd(ctx, &cmd)
	if err != nil {
		return err
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return err
	}
	completed := false
	defer func() {
		if !completed {
			ic.c.releaseReply()
			ic.c.setLimit(time.Time{}, nil)
			c.closeconn(ic.c)
		}
	}()
	err = ic.c.doWithReply(&cmd, fn, n, size)
	completed = true
	return c.end(ic, err)
}

// LoadScript loads sc on the server and verifies its SHA1 digest for use with
// [Script.CmdSHA]. A nil or zero sc fails with [ErrInvalidArgument]; an
// unexpected reply closes the connection with [ErrProtocol]. Other errors as
// [Client.Exec].
func (c *Client) LoadScript(ctx context.Context, sc *Script) error {
	if sc == nil || sc.hash == "" {
		return errNilScript
	}
	if len(sc.src) > maxCmdLen {
		return errBulkTooLarge
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return err
	}
	return c.end(ic, ic.c.doLoadScript(sc))
}

// ScanPage runs one SCAN/SSCAN/HSCAN/ZSCAN command and returns the next cursor
// and flat element slice. Use it to resume from an external cursor; [Client.ScanKeys],
// [Client.SScan], [Client.HScan], and [Client.ZScan] are simpler otherwise.
// Malformed replies fail with [ErrTypeMismatch]; other errors as [Client.Exec].
func (c *Client) ScanPage(ctx context.Context, cmd Command) (uint64, []string, error) {
	n, size, err := prepareClientCmd(ctx, &cmd)
	if err != nil {
		return 0, nil, err
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return 0, nil, err
	}
	cursor, items, err := ic.c.doScanPage(&cmd, n, size)
	return cursor, items, c.end(ic, err)
}

// ScanKeys iterates over the keys that SCAN returns, from cursor 0. Each page
// borrows a connection, and none is held between pages. On error
// (ErrInvalidArgument for a nil ctx or invalid option, ErrProtocol closing
// the connection on a malformed page, or other errors as Exec), it yields
// that error and ends. ScanPage resumes from a cursor kept across calls.
func (c *Client) ScanKeys(ctx context.Context, opts ...ScanKeysOption) iter.Seq2[string, error] {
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
			next, items, err := c.scanKeysPage(ctx, cursor, &so, page)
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

func (c *Client) scanKeysPage(ctx context.Context, cursor uint64, so *scanOptions, dst []string) (uint64, []string, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return 0, nil, err
	}
	next, items, err := ic.c.scanKeysPage(cursor, so, dst)
	return next, items, c.end(ic, err)
}

// SScan is ScanKeys for the members of the set key, by SSCAN.
func (c *Client) SScan(ctx context.Context, key string, opts ...ScanOption) iter.Seq2[string, error] {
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
			next, items, err := c.sscanPage(ctx, key, cursor, &so, page)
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

func (c *Client) sscanPage(ctx context.Context, key string, cursor uint64, so *scanOptions, dst []string) (uint64, []string, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return 0, nil, err
	}
	next, items, err := ic.c.sscanPage(key, cursor, so, dst)
	return next, items, c.end(ic, err)
}

// HScan is ScanKeys for the field/value pairs of the hash key, by HSCAN.
func (c *Client) HScan(ctx context.Context, key string, opts ...ScanOption) iter.Seq2[FieldValue, error] {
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
			next, items, err := c.hscanPage(ctx, key, cursor, &so, page)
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

func (c *Client) hscanPage(ctx context.Context, key string, cursor uint64, so *scanOptions, dst []FieldValue) (uint64, []FieldValue, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return 0, nil, err
	}
	next, items, err := ic.c.hscanPage(key, cursor, so, dst)
	return next, items, c.end(ic, err)
}

// ZScan is ScanKeys for the member/score pairs of the sorted set key, by
// ZSCAN.
func (c *Client) ZScan(ctx context.Context, key string, opts ...ScanOption) iter.Seq2[ZMember, error] {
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
			next, items, err := c.zscanPage(ctx, key, cursor, &so, page)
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

func (c *Client) zscanPage(ctx context.Context, key string, cursor uint64, so *scanOptions, dst []ZMember) (uint64, []ZMember, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return 0, nil, err
	}
	next, items, err := ic.c.zscanPage(key, cursor, so, dst)
	return next, items, c.end(ic, err)
}

// WithConn borrows a connection from the pool, passes it to fn, and returns it
// to the pool when fn returns. Use it for a command that changes the state of
// the connection, such as SELECT, or to borrow once for a run of calls; the
// Client methods are simpler otherwise, and Client.Dial opens a Conn to keep.
// The deadline of ctx bounds the calls inside fn too. It returns what fn
// returns, or ErrInvalidArgument for a nil ctx or fn, ErrClosed, or the
// borrow or dial error.
func (c *Client) WithConn(ctx context.Context, fn func(conn *Conn) error) error {
	if fn == nil {
		return errNilFunc
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return err
	}
	ic.c.scoped = true
	if ctx.Done() == nil {
		ic.c.cctx = nil
	}
	completed := false
	defer func() {
		if !completed {
			ic.c.setLimit(time.Time{}, nil)
			c.closeconn(ic.c)
		}
	}()
	err = fn(ic.c)
	completed = true
	return c.end(ic, err)
}

// Pipeline borrows a connection from the pool and runs fn with a Pipeline of
// it, to send several commands in one round trip. The type Pipeline says
// what it returns. A nil ctx or fn fails with ErrInvalidArgument; borrow and
// dial errors as WithConn.
func (c *Client) Pipeline(ctx context.Context, fn func(p Pipeline) error) error {
	if fn == nil {
		return errNilFunc
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return err
	}
	ic.c.scoped = true
	if ctx.Done() == nil {
		ic.c.cctx = nil
	}
	completed := false
	defer func() {
		if !completed {
			ic.c.endPipeline()
			ic.c.setLimit(time.Time{}, nil)
			c.closeconn(ic.c)
		}
	}()
	err = ic.c.runPipeline(fn)
	completed = true
	return c.end(ic, err)
}

// Tx borrows a connection from the pool and runs fn inside a Redis MULTI/EXEC
// transaction. The type Tx says how fn commits or aborts it. A nil ctx or fn
// fails with ErrInvalidArgument; borrow and dial errors as WithConn.
func (c *Client) Tx(ctx context.Context, fn func(tx Tx) error) error {
	if fn == nil {
		return errNilFunc
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return err
	}
	ic.c.scoped = true
	if ctx.Done() == nil {
		ic.c.cctx = nil
	}
	completed := false
	defer func() {
		if !completed {
			ic.c.endTx()
			ic.c.setLimit(time.Time{}, nil)
			c.closeconn(ic.c)
		}
	}()
	err = ic.c.runTx(fn)
	completed = true
	return c.end(ic, err)
}

// Watch borrows a connection from the pool and runs Conn.Watch on it with
// keys and fn. keys may not be empty. Borrow and dial errors as WithConn.
func (c *Client) Watch(ctx context.Context, keys []string, fn func(conn *Conn) error) error {
	if fn == nil {
		return errNilFunc
	}
	if len(keys) == 0 {
		return errNoKeys
	}
	if err := checkStrings(keys); err != nil {
		return err
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return err
	}
	ic.c.scoped = true
	if ctx.Done() == nil {
		ic.c.cctx = nil
	}
	completed := false
	defer func() {
		if !completed {
			ic.c.setLimit(time.Time{}, nil)
			c.closeconn(ic.c)
		}
	}()
	err = ic.c.watchKeys(keys, fn)
	completed = true
	return c.end(ic, err)
}
