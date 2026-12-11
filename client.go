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
// connections of Dial and Subscribe are not counted.
//
// Dials and MaxIdleClosed growing together mean WithMaxIdle is below peak
// concurrency, so connections are redialed instead of reused.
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

// Client is a concurrency-safe Redis client backed by a connection pool.
//
// Each call may run on another connection, so a method that runs one command
// refuses those that change the state of their connection, with
// ErrSessionCommand: SELECT, AUTH, HELLO with more than the protocol, RESET,
// ASKING, READONLY, READWRITE, QUIT, SCRIPT DEBUG, MULTI, WATCH, and the
// CLIENT subcommands that set up the connection. Use WithConn or Pipeline to
// send these on one connection, or Tx and Watch to manage a transaction.
// A connection that a callback leaves changed is closed instead of pooled,
// as is one with unread replies or a fatal error. State established during dial handshake
// (such as AUTH and SELECT) is the base state of every pooled connection.
// WAIT and WAITAOF only cover writes on their own connection: send the write
// and the wait in the same WithConn or Pipeline, not in separate Client calls.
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

	clock func() time.Duration // replaces the pool clock in tests
}

// Open creates a Client for the Redis at addr, a host and a port as in
// "localhost:6379", with the given options. OpenURL takes a URL.
// Connections are dialed lazily on first use; call Ping to verify connectivity.
func Open(addr string, ops ...Option) (*Client, error) {
	o, err := applyClientOptions(defaultClientOptions, ops)
	if err != nil {
		return nil, err
	}
	if o.dialFunc == nil {
		if err := checkAddr(addr, &o.dial, "OpenURL"); err != nil {
			return nil, err
		}
	}
	return newClient(addr, o)
}

// OpenURL parses a Redis URL (see DialURL) and creates a Client. Explicit ops
// override settings parsed from the URL.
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
	if o.dialFunc == nil {
		if err := checkAddr(addr, &o.dial, "OpenURL"); err != nil {
			return nil, err
		}
	}
	return newClient(addr, o)
}

func newClient(addr string, o clientOptions) (*Client, error) {
	if o.dialFunc == nil && addr == "" {
		return nil, errors.New("redisgo: empty address")
	}
	if o.dialFunc != nil && addr != "" {
		return nil, errDialerConflict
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
// approximate under concurrent use.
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

// Ping verifies connectivity to Redis by sending PING.
func (c *Client) Ping(ctx context.Context) error {
	return c.Exec(ctx, "PING")
}

// Dial opens a Conn outside the pool with the Client's dial options and the
// given overrides, for long-lived use such as MONITOR. Client.Close interrupts
// an in-flight dial but does not close a returned Conn. The Conn does not
// count toward WithMaxActive; the caller must Close it. For Pub/Sub, Subscribe
// is simpler.
func (c *Client) Dial(ctx context.Context, ops ...ConnOption) (*Conn, error) {
	if c == nil || c.ctx == nil || c.closed.Load() {
		return nil, ErrClosed
	}
	ctx, stop := c.creationContext(ctx)
	defer stop()
	conn, err := c.dialOutside(ctx, ops)
	if err == nil {
		err = ctx.Err()
	}
	if c.closed.Load() && (err == nil || context.Cause(ctx) == ErrClosed) {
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
	if ctx == nil {
		ctx = context.Background()
	}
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
	if conn == nil {
		return nil, errors.New("redisgo: dialer returned nil conn")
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

// Close closes all idle connections and Subscriptions, and causes waiting and
// future operations to fail with ErrClosed, as well as blocking commands
// waiting for their reply. Other active connections are closed when they
// finish. Calling Close more than once is a no-op and always returns nil.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	if c.closed.CompareAndSwap(false, true) {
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

func (c *Client) get(ctx context.Context) (poolConn, error) {
	if c == nil {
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
		conn.err, conn.quiet = nil, false // errReturned, of put, and what was done to conn since
		if c.closed.Load() {
			c.closeconn(conn)
			if err := ctx.Err(); err != nil {
				return poolConn{}, err
			}
			continue
		}
		pc := poolConn{c: conn}
		if c.timed() {
			pc.now = c.now()
			if c.expired(conn, pc.now) {
				c.closeconn(conn)
				if err := ctx.Err(); err != nil {
					return poolConn{}, err
				}
				continue
			}
		}
		if waited && ctx.Err() != nil {
			c.put(pc)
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
				if err == context.DeadlineExceeded {
					return poolConn{}, err
				}
				continue
			}
			if err := ctx.Err(); err != nil {
				c.put(pc)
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
		conn.setLimit(d)
		defer conn.setLimit(time.Time{})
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
	err = conn.doExec("PING", nil)
	if err != nil && conn.br.hasLimit && conn.err != nil && conn.timedOutByLimit(err) {
		return context.DeadlineExceeded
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
	if err == nil && conn == nil {
		err = errors.New("redisgo: dialer returned nil conn")
	}
	if err != nil {
		c.release()
		if c.closed.Load() && context.Cause(dialCtx) == ErrClosed {
			return poolConn{}, ErrClosed
		}
		return poolConn{}, err
	}
	c.dials.Add(1)
	if c.closed.Load() {
		c.closeconn(conn)
		return poolConn{}, ErrClosed
	}
	if conn.state&^stateChanged != 0 {
		conn.state |= stateChanged
	} else {
		conn.state = 0
	}
	conn.owner, conn.disown = c.ctx, context.AfterFunc(c.ctx, conn.interrupt)
	pc := poolConn{c: conn}
	if c.timed() {
		pc.now = c.now()
		conn.createdAt, conn.usedAt, conn.stamped = pc.now, pc.now, conn.writes
	}
	if err := ctx.Err(); err != nil {
		c.put(pc)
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

// put returns pc to the pool, or closes it.
func (c *Client) put(pc poolConn) {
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
	conn.ctx, conn.cctx, conn.pipe = nil, nil, Pipeline{}
	if conn.err == errReturned {
		conn.err = nil
	}
	conn.Close()
	c.release()
}

func (c *Client) begin(ctx context.Context) (poolConn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ic, err := c.get(ctx)
	if err != nil {
		return ic, err
	}
	if d, ok := ctx.Deadline(); ok {
		ic.c.setLimit(d)
	}
	ic.c.cctx = ctx
	return ic, nil
}

func (c *Client) end(ic poolConn, err error) error {
	if ic.c.br.hasLimit {
		ic.c.setLimit(time.Time{})
	}
	ic.c.cctx, ic.c.scoped = nil, false
	c.put(ic)
	return err
}

// Core command execution methods — 100% signature-aligned with Conn.

// Exec sends cmd and discards the reply. An error reply is returned as a
// RedisError, as is the first one in an array reply, which is how EXEC says
// that a command failed, and a nil reply as ErrNil, as that of SET with NX
// that did not set and of BLPOP that timed out: OK tells the former without
// an error. A script that returns nothing is no error.
func (c *Client) Exec(ctx context.Context, cmd string, args ...any) error {
	ic, err := c.begin(ctx)
	if err != nil {
		return err
	}
	return c.end(ic, ic.c.doExec(cmd, args))
}

// OK sends cmd and reports whether Redis replied "+OK" (true) or nil (false).
func (c *Client) OK(ctx context.Context, cmd string, args ...any) (bool, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return false, err
	}
	v, err := ic.c.doOK(cmd, args)
	return v, c.end(ic, err)
}

// String sends cmd and returns the reply as a string the caller owns (1
// alloc), or ErrNil for a nil reply. Prefer it unless the allocation matters:
// then AppendBytes reuses a buffer, and WithReply reads a reply of up to 64KB
// in place.
func (c *Client) String(ctx context.Context, cmd string, args ...any) (string, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return "", err
	}
	v, err := ic.c.doString(cmd, args)
	return v, c.end(ic, err)
}

// Bytes sends cmd and returns the reply as a []byte the caller owns (1 alloc),
// or ErrNil for a nil reply. Prefer it unless the allocation matters: then
// AppendBytes reuses a buffer, and WithReply reads a reply of up to 64KB in
// place.
func (c *Client) Bytes(ctx context.Context, cmd string, args ...any) ([]byte, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return nil, err
	}
	v, err := ic.c.doBytes(cmd, args)
	return v, c.end(ic, err)
}

// AppendBytes sends cmd and appends the reply to dst, like append. It does not
// allocate when dst has room, which suits a hot path that keeps a buffer;
// Bytes is simpler where a new slice per call is fine.
//
//	buf, err = client.AppendBytes(ctx, buf[:0], "GET", key)
func (c *Client) AppendBytes(ctx context.Context, dst []byte, cmd string, args ...any) ([]byte, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return dst, err
	}
	v, err := ic.c.doAppendBytes(dst, cmd, args)
	return v, c.end(ic, err)
}

// Int sends cmd and returns the reply as an int: an integer reply, or a
// string that is a base-10 integer, as GET replies for a counter. A nil
// reply is ErrNil.
func (c *Client) Int(ctx context.Context, cmd string, args ...any) (int, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return 0, err
	}
	v, err := ic.c.doInt(cmd, args)
	return v, c.end(ic, err)
}

// Int64 sends cmd and returns the reply as an int64: an integer reply, or a
// string that is a base-10 integer, as GET replies for a counter. A nil
// reply is ErrNil.
func (c *Client) Int64(ctx context.Context, cmd string, args ...any) (int64, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return 0, err
	}
	v, err := ic.c.doInt64(cmd, args)
	return v, c.end(ic, err)
}

// Float64 sends cmd and returns the reply as a float64: an integer reply, or
// a string that strconv.ParseFloat takes, as ZSCORE replies. A nil reply is
// ErrNil.
func (c *Client) Float64(ctx context.Context, cmd string, args ...any) (float64, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return 0, err
	}
	v, err := ic.c.doFloat64(cmd, args)
	return v, c.end(ic, err)
}

// Bool sends cmd and returns the reply as a bool: whether an integer reply
// is not 0, as EXISTS and SISMEMBER reply, or what strconv.ParseBool makes
// of a string. A nil reply is ErrNil.
func (c *Client) Bool(ctx context.Context, cmd string, args ...any) (bool, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return false, err
	}
	v, err := ic.c.doBool(cmd, args)
	return v, c.end(ic, err)
}

// Strings sends cmd and returns the array reply as []string, with "" for nil
// elements (Scan into a []Optional[string] tells those apart). Where the
// copies matter, WithReply with Reply.Array reads the elements in place.
func (c *Client) Strings(ctx context.Context, cmd string, args ...any) ([]string, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return nil, err
	}
	v, err := ic.c.doStrings(cmd, args)
	return v, c.end(ic, err)
}

// BytesSlice sends cmd and returns the array reply as byte slices the caller
// owns, with nil for nil elements. Where the copies matter, WithReply with
// Reply.Array reads the elements in place.
func (c *Client) BytesSlice(ctx context.Context, cmd string, args ...any) ([][]byte, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return nil, err
	}
	v, err := ic.c.doBytesSlice(cmd, args)
	return v, c.end(ic, err)
}

// StringMap sends cmd and returns a flat field/value array reply, such as
// HGETALL, as map[string]string. Scan into a []FieldValue keeps the order of
// the reply and builds no map.
func (c *Client) StringMap(ctx context.Context, cmd string, args ...any) (map[string]string, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return nil, err
	}
	v, err := ic.c.doStringMap(cmd, args)
	return v, c.end(ic, err)
}

// Run executes a Command (from Cmd or Script.Cmd) and discards its reply,
// with the errors of Exec.
func (c *Client) Run(ctx context.Context, cmd Command) error {
	ic, err := c.begin(ctx)
	if err != nil {
		return err
	}
	return c.end(ic, ic.c.doRun(cmd))
}

// Scan executes a Command (from Cmd or Script.Cmd) and unpacks the reply into
// dest using Reply.Scan. Use it for several values at once, for values that
// may be nil (Optional), and for a Script; for one value of a plain command
// the typed getters, such as String and Int64, are shorter.
func (c *Client) Scan(ctx context.Context, cmd Command, dest ...any) error {
	ic, err := c.begin(ctx)
	if err != nil {
		return err
	}
	return c.end(ic, ic.c.doScan(cmd, dest))
}

// WithReply executes a Command (from Cmd or Script.Cmd) and passes the reply
// to fn, where Reply.RawBytes and Reply.Array read it in place, without a copy:
// use it to decode a value (json.Unmarshal) or to read a nested reply. The
// getters and Scan are simpler and return values the caller owns. If
// Redis replies with a top-level RESP error, WithReply returns RedisError
// without calling fn. Do not retain *Reply, RawBytes, or Array beyond fn.
func (c *Client) WithReply(ctx context.Context, cmd Command, fn func(r *Reply) error) error {
	if fn == nil {
		return errNilFunc
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return err
	}
	completed := false
	defer func() {
		if !completed {
			ic.c.done()
			ic.c.setLimit(time.Time{})
			c.closeconn(ic.c)
		}
	}()
	err = ic.c.doWithReply(cmd, fn)
	completed = true
	return c.end(ic, err)
}

// LoadScript loads sc and verifies its digest for use with Script.CmdSHA.
func (c *Client) LoadScript(ctx context.Context, sc *Script) error {
	if sc == nil {
		return errNilScript
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return err
	}
	return c.end(ic, ic.c.doLoadScript(sc))
}

// ScanPage executes a single page of SCAN/SSCAN/HSCAN/ZSCAN and returns the
// next cursor and elements. HSCAN and ZSCAN pairs are returned flat. Use it
// to resume from a cursor kept across calls; ScanKeys, SScan, HScan, and ZScan
// are simpler otherwise.
func (c *Client) ScanPage(ctx context.Context, cmd string, args ...any) (uint64, []string, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return 0, nil, err
	}
	cursor, items, err := ic.c.doScanPage(cmd, args)
	return cursor, items, c.end(ic, err)
}

// ScanKeys iterates over keys returned by Redis SCAN starting from cursor 0.
// Each page borrows a connection so no connection is held across loop iterations.
// To resume from a cursor kept across calls, use ScanPage.
func (c *Client) ScanKeys(ctx context.Context, opts ...ScanOption) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		so, err := buildScanOptions(opts, true)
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

// SScan iterates over members of set key returned by Redis SSCAN.
// Each page borrows a connection so no connection is held across loop iterations.
// To resume from a cursor kept across calls, use ScanPage.
func (c *Client) SScan(ctx context.Context, key string, opts ...ScanOption) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		so, err := buildScanOptions(opts, false)
		if err != nil {
			yield("", err)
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

// HScan iterates over field/value pairs of hash key returned by Redis HSCAN.
// Each page borrows a connection so no connection is held across loop iterations.
// To resume from a cursor kept across calls, use ScanPage.
func (c *Client) HScan(ctx context.Context, key string, opts ...ScanOption) iter.Seq2[FieldValue, error] {
	return func(yield func(FieldValue, error) bool) {
		so, err := buildScanOptions(opts, false)
		if err != nil {
			yield(FieldValue{}, err)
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

// ZScan iterates over member/score pairs of sorted set key returned by Redis ZSCAN.
// Each page borrows a connection so no connection is held across loop iterations.
// To resume from a cursor kept across calls, use ScanPage.
func (c *Client) ZScan(ctx context.Context, key string, opts ...ScanOption) iter.Seq2[ZMember, error] {
	return func(yield func(ZMember, error) bool) {
		so, err := buildScanOptions(opts, false)
		if err != nil {
			yield(ZMember{}, err)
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
// to the pool when fn finishes. Use it for Conn-only methods such as Send and
// RecvReply, for a command that changes the state of the connection, such as
// SELECT, after which it is closed instead, or to borrow once for a run of
// calls; the Client methods are simpler otherwise. Operations inside fn are
// bounded by ctx's deadline.
//
// If fn returns nil with replies unread, to commands it sent with Send or
// through a Pipeline of the Conn, they are read as by Pipeline.Drain, whose
// error WithConn then returns. The Pipeline's context still applies while
// reading its replies. In Pub/Sub or MONITOR mode, fn must read the command
// replies with RecvReply itself: otherwise WithConn returns ErrPending and
// closes the connection without flushing buffered commands.
// A MULTI that no EXEC followed is an error,
// and so are unread replies of a transaction after WATCH, which is then not
// sent on: only the reply of its EXEC says whether it ran, so read it, or
// use Tx. The Conn is of no use once fn has returned: Client.Dial gives one
// to keep.
func (c *Client) WithConn(ctx context.Context, fn func(conn *Conn) error) error {
	if fn == nil {
		return errNilFunc
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return err
	}
	ic.c.scoped = true
	completed := false
	defer func() {
		if !completed {
			ic.c.setLimit(time.Time{})
			c.closeconn(ic.c)
		}
	}()
	err = fn(ic.c)
	if ic.c.pipe.c != nil || ic.c.pd != 0 || ic.c.state&stateMulti != 0 {
		err = ic.c.settle(err)
	}
	completed = true
	return c.end(ic, err)
}

// Pipeline borrows a connection from the pool, runs fn with a Pipeline bound
// to it, and returns the connection to the pool. Use it to send several
// commands in one round trip.
//
// If fn returns nil, any unread replies are flushed and drained, and Pipeline
// returns the error of Drain. That is the error of a Send that was refused,
// if there is one: the commands before it still run, and those after it do
// not. A transaction sent by hand ends as in WithConn, where one after WATCH
// that is left unread is an error, and what the write buffer still holds is
// then not sent; Tx is simpler.
// If fn returns an error, Pipeline returns it. The connection then
// stays pooled only if every command sent was flushed and at most 64 replies
// are unread, which are drained; otherwise it is closed and unflushed
// commands are dropped.
func (c *Client) Pipeline(ctx context.Context, fn func(p *Pipeline) error) error {
	if fn == nil {
		return errNilFunc
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return err
	}
	ic.c.scoped = true
	writesBefore := ic.c.writes
	pipe := ic.c.startPipeline(nil)
	completed := false
	defer func() {
		if !completed {
			ic.c.pipe = Pipeline{}
			ic.c.setLimit(time.Time{})
			c.closeconn(ic.c)
		}
	}()
	err = fn(pipe)
	if err == nil {
		switch {
		case pipe.n == 0:
			if err = pipe.err; err == nil {
				err = ic.c.dead()
			}
		case ic.c.txUnread():
			err = ic.c.unreadTxError(pipe.err)
		default:
			err = pipe.Drain()
		}
		if err == nil && ic.c.state&stateMulti != 0 {
			err = errTxOpen
		}
	} else if ic.c.err == nil && ic.c.bw.Buffered() == 0 && ic.c.writes != writesBefore &&
		pipe.n > 0 && pipe.n <= maxAutoDrain && ic.c.br.block == 0 && ic.c.cctx.Err() == nil {
		_ = pipe.Drain()
	}
	ic.c.pipe = Pipeline{}
	completed = true
	return c.end(ic, err)
}

// Tx borrows a connection from the pool and runs fn inside a Redis MULTI/EXEC
// transaction. See Tx for commit and abort rules.
func (c *Client) Tx(ctx context.Context, fn func(tx *Tx) error) error {
	if fn == nil {
		return errNilFunc
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return err
	}
	ic.c.scoped = true
	completed := false
	defer func() {
		if !completed {
			ic.c.endTx()
			ic.c.setLimit(time.Time{})
			c.closeconn(ic.c)
		}
	}()
	err = ic.c.runTx(fn)
	completed = true
	return c.end(ic, err)
}

// Watch borrows a connection, runs WATCH on keys, and invokes fn so it can read
// watched keys and commit via conn.Tx(ctx, ...). If fn returns without ending
// the watch and the connection is healthy, Watch automatically sends UNWATCH
// so the connection can be returned to the pool. If a watched key changed,
// conn.Tx returns ErrTxAborted and the caller may retry Watch. What fn sent
// and left unread is read as by WithConn.
func (c *Client) Watch(ctx context.Context, keys []string, fn func(conn *Conn) error) error {
	if fn == nil {
		return errNilFunc
	}
	if len(keys) == 0 {
		return errNoKeys
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return err
	}
	ic.c.scoped = true
	completed := false
	defer func() {
		if !completed {
			ic.c.setLimit(time.Time{})
			c.closeconn(ic.c)
		}
	}()
	if err = ic.c.doExec("WATCH", []any{keys}); err != nil {
		completed = true
		return c.end(ic, err)
	}
	err = fn(ic.c)
	if ic.c.pipe.c != nil || ic.c.pd != 0 || ic.c.state&stateMulti != 0 {
		err = ic.c.settle(err)
	}
	if ic.c.state&stateWatch != 0 && ic.c.state&(stateMulti|stateChanged|statePush) == 0 && ic.c.err == nil && ic.c.pd == 0 && ic.c.cctx.Err() == nil {
		_ = ic.c.doExec("UNWATCH", nil)
	}
	completed = true
	return c.end(ic, err)
}
