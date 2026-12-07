package redisgo

import (
	"context"
	"errors"
	"iter"
	"sync/atomic"
	"time"
)

// PoolStats reports connection pool statistics for a Client.
type PoolStats struct {
	Open  int // total connections currently owned by the pool (InUse + Idle)
	InUse int // connections currently borrowed for active operations
	Idle  int // connections currently idle in the pool
}

// idleConn is a conn parked in the pool.
type idleConn struct {
	c       *Conn
	freedAt time.Time
}

// Client is a concurrency-safe Redis client backed by a connection pool.
//
// A pooled connection is closed instead of returned to the pool if it has
// pending replies, has encountered a fatal error, or its session state was
// altered (SELECT, AUTH, HELLO, RESET, ASKING, READONLY, READWRITE, MONITOR,
// QUIT, SCRIPT DEBUG, non-read-only CLIENT subcommands, pub/sub commands, or
// an unfinished MULTI/WATCH). State established during dial handshake (such as
// AUTH and SELECT) is preserved as the base state of every pooled connection.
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
	done   chan struct{} // closed by Close to wake up waiting borrows

	ch chan idleConn

	nowfunc func() time.Time
}

// Open creates a Client connected to addr with the given options.
// Connections are dialed lazily on first use; call Ping to verify connectivity.
func Open(addr string, ops ...Option) (*Client, error) {
	o, err := applyClientOptions(defaultClientOptions, ops)
	if err != nil {
		return nil, err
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
		done:        make(chan struct{}),
		nowfunc:     time.Now,
	}
	if o.dialFunc != nil {
		c.dial = o.dialFunc
	} else {
		c.dial = func(ctx context.Context) (*Conn, error) {
			return dialWithOptions(ctx, addr, d)
		}
	}
	if c.maxIdle > 0 {
		c.ch = make(chan idleConn, c.maxIdle)
	}
	if c.maxActive > 0 {
		c.slots = make(chan struct{}, c.maxActive)
	}
	return c, nil
}

// Stats returns the pool's connection counts, which are sampled without
// locking and approximate under concurrent use.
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
	}
}

// Ping verifies connectivity to Redis by sending PING.
func (c *Client) Ping(ctx context.Context) error {
	return c.Exec(ctx, "PING")
}

// Dial opens a dedicated standalone Conn using this Client's dial configuration,
// with optional per-connection overrides (such as WithReadTimeout(0) for
// Pub/Sub or MONITOR). The returned Conn is not managed by the pool and does
// not consume a MaxActive slot; the caller must close it when done.
func (c *Client) Dial(ctx context.Context, ops ...ConnOption) (*Conn, error) {
	if c == nil || c.closed.Load() {
		return nil, ErrClosed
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

// Close closes all idle connections and causes waiting and future operations
// to fail with ErrClosed. Active connections are closed when they finish.
// Calling Close more than once is a no-op and always returns nil.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	if c.closed.CompareAndSwap(false, true) {
		close(c.done)
	}
	c.drain()
	return nil
}

func (c *Client) drain() {
	for {
		select {
		case ic := <-c.ch:
			c.closeconn(ic.c)
		default:
			return
		}
	}
}

func (c *Client) get(ctx context.Context) (idleConn, error) {
	if c == nil {
		return idleConn{}, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return idleConn{}, err
	}
	for {
		if c.closed.Load() {
			return idleConn{}, ErrClosed
		}
		var ic idleConn
		waited := false
		select {
		case ic = <-c.ch:
		default:
			if c.slots == nil {
				return c.dialconn(ctx)
			}
			select {
			case ic = <-c.ch:
				waited = true
			case c.slots <- struct{}{}:
				return c.dialconn(ctx)
			case <-ctx.Done():
				return idleConn{}, ctx.Err()
			case <-c.done:
				return idleConn{}, ErrClosed
			}
		}
		if c.closed.Load() {
			c.closeconn(ic.c)
			if err := ctx.Err(); err != nil {
				return idleConn{}, err
			}
			continue
		}
		if c.timed() {
			now := c.nowfunc()
			if c.expiredAt(ic, now) {
				c.closeconn(ic.c)
				if err := ctx.Err(); err != nil {
					return idleConn{}, err
				}
				continue
			}
			if waited && ctx.Err() != nil {
				c.put(ic.c)
				return idleConn{}, ctx.Err()
			}
			if c.healthCheck > 0 && now.Sub(ic.freedAt) >= c.healthCheck {
				if err := c.checkHealth(ctx, ic.c); err != nil {
					c.closeconn(ic.c)
					if err == context.DeadlineExceeded {
						return idleConn{}, err
					}
					if cerr := ctx.Err(); cerr != nil {
						return idleConn{}, cerr
					}
					continue
				}
			}
			return ic, nil
		}
		if waited && ctx.Err() != nil {
			c.put(ic.c)
			return idleConn{}, ctx.Err()
		}
		return ic, nil
	}
}

func (c *Client) timed() bool {
	return c.maxIdleTime > 0 || c.maxConnTime > 0 || c.healthCheck > 0
}

func (c *Client) expiredAt(ic idleConn, now time.Time) bool {
	return (c.maxIdleTime > 0 && now.Sub(ic.freedAt) > c.maxIdleTime) ||
		(c.maxConnTime > 0 && now.Sub(ic.c.createdAt) > c.maxConnTime)
}

func (c *Client) checkHealth(ctx context.Context, conn *Conn) error {
	if d, ok := ctx.Deadline(); ok {
		conn.setLimit(d)
		defer conn.setLimit(time.Time{})
	}
	err := conn.doExec("PING", nil)
	if err != nil && conn.br.hasLimit && conn.Err() != nil && conn.timedOutByLimit(err) {
		return context.DeadlineExceeded
	}
	return err
}

func (c *Client) dialconn(ctx context.Context) (idleConn, error) {
	c.active.Add(1)
	if c.closed.Load() {
		c.release()
		return idleConn{}, ErrClosed
	}
	dialed := false
	defer func() {
		if !dialed {
			c.release() // the DialFunc panicked
		}
	}()
	conn, err := c.dial(ctx)
	dialed = true
	if err == nil && conn == nil {
		err = errors.New("redisgo: dialer returned nil conn")
	}
	if err != nil {
		c.release()
		return idleConn{}, err
	}
	if c.closed.Load() {
		c.closeconn(conn)
		return idleConn{}, ErrClosed
	}
	if conn.state&^stateChanged != 0 {
		conn.state |= stateChanged
	} else {
		conn.state = 0
	}
	if c.maxConnTime > 0 {
		conn.createdAt = c.nowfunc()
	}
	if err := ctx.Err(); err != nil {
		c.put(conn)
		return idleConn{}, err
	}
	return idleConn{c: conn}, nil
}

func (c *Client) release() {
	c.active.Add(-1)
	if c.slots != nil {
		<-c.slots
	}
}

func (c *Client) put(conn *Conn) {
	if conn.Err() != nil || conn.pd != 0 || conn.state != 0 || c.closed.Load() {
		c.closeconn(conn)
		return
	}
	var now time.Time
	if c.timed() {
		now = c.nowfunc()
		if c.maxConnTime > 0 && now.Sub(conn.createdAt) > c.maxConnTime {
			c.closeconn(conn)
			return
		}
	}
	select {
	case c.ch <- idleConn{c: conn, freedAt: now}:
		if c.closed.Load() {
			c.drain()
		}
	default:
		c.closeconn(conn)
	}
}

func (c *Client) closeconn(conn *Conn) {
	conn.Close()
	c.release()
}

func (c *Client) begin(ctx context.Context) (idleConn, error) {
	ic, err := c.get(ctx)
	if err != nil {
		return ic, err
	}
	if d, ok := ctx.Deadline(); ok {
		ic.c.setLimit(d)
	}
	return ic, nil
}

func (c *Client) end(ic idleConn, err error) error {
	if ic.c.br.hasLimit {
		if err != nil && ic.c.Err() != nil && ic.c.timedOutByLimit(err) {
			err = context.DeadlineExceeded
		}
		ic.c.setLimit(time.Time{})
	}
	c.put(ic.c)
	return err
}

// Core command execution methods — 100% signature-aligned with Conn.

// Exec sends cmd and discards the reply, returning an error reply as
// RedisError. Nil replies ($-1 / *-1) return nil; use OK when you need to
// distinguish "+OK" from nil (such as SET NX).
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

// String sends cmd and returns the reply as a string (1 alloc), or ErrNil for
// a nil reply. To avoid the allocation, use AppendBytes, or WithReply for
// replies up to 64KB.
func (c *Client) String(ctx context.Context, cmd string, args ...any) (string, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return "", err
	}
	v, err := ic.c.doString(cmd, args)
	return v, c.end(ic, err)
}

// Bytes sends cmd and returns the reply as an owned []byte (1 alloc), or ErrNil
// for a nil reply. To avoid the allocation, use AppendBytes, or WithReply for
// replies up to 64KB.
func (c *Client) Bytes(ctx context.Context, cmd string, args ...any) ([]byte, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return nil, err
	}
	v, err := ic.c.doBytes(cmd, args)
	return v, c.end(ic, err)
}

// AppendBytes sends cmd and appends the reply to dst, like append. It does not
// allocate when dst has room:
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

// Int sends cmd and parses the reply as an int.
func (c *Client) Int(ctx context.Context, cmd string, args ...any) (int, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return 0, err
	}
	v, err := ic.c.doInt(cmd, args)
	return v, c.end(ic, err)
}

// Int64 sends cmd and parses the reply as an int64.
func (c *Client) Int64(ctx context.Context, cmd string, args ...any) (int64, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return 0, err
	}
	v, err := ic.c.doInt64(cmd, args)
	return v, c.end(ic, err)
}

// Float64 sends cmd and parses the reply as a float64.
func (c *Client) Float64(ctx context.Context, cmd string, args ...any) (float64, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return 0, err
	}
	v, err := ic.c.doFloat64(cmd, args)
	return v, c.end(ic, err)
}

// Bool sends cmd and parses the reply as a bool.
func (c *Client) Bool(ctx context.Context, cmd string, args ...any) (bool, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return false, err
	}
	v, err := ic.c.doBool(cmd, args)
	return v, c.end(ic, err)
}

// Strings sends cmd and returns the array reply as []string.
func (c *Client) Strings(ctx context.Context, cmd string, args ...any) ([]string, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return nil, err
	}
	v, err := ic.c.doStrings(cmd, args)
	return v, c.end(ic, err)
}

// BytesSlice sends cmd and returns copied byte slices for the array reply.
func (c *Client) BytesSlice(ctx context.Context, cmd string, args ...any) ([][]byte, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return nil, err
	}
	v, err := ic.c.doBytesSlice(cmd, args)
	return v, c.end(ic, err)
}

// StringMap sends cmd and returns a flat field/value array reply as map[string]string.
func (c *Client) StringMap(ctx context.Context, cmd string, args ...any) (map[string]string, error) {
	ic, err := c.begin(ctx)
	if err != nil {
		return nil, err
	}
	v, err := ic.c.doStringMap(cmd, args)
	return v, c.end(ic, err)
}

// Run executes a Command (from Cmd or Script.Cmd) and discards its reply,
// returning an error reply as RedisError.
func (c *Client) Run(ctx context.Context, cmd Command) error {
	ic, err := c.begin(ctx)
	if err != nil {
		return err
	}
	return c.end(ic, ic.c.doRun(cmd))
}

// Scan executes a Command (from Cmd or Script.Cmd) and unpacks the reply into
// dest using Reply.Scan.
func (c *Client) Scan(ctx context.Context, cmd Command, dest ...any) error {
	ic, err := c.begin(ctx)
	if err != nil {
		return err
	}
	return c.end(ic, ic.c.doScan(cmd, dest))
}

// WithReply executes a Command (from Cmd or Script.Cmd) and passes the reply
// to fn. If Redis replies with a top-level RESP error, WithReply returns
// RedisError without calling fn. Inside fn, Reply.RawBytes reads the reply in
// place, without a copy; do not retain *Reply, RawBytes, or Array beyond fn.
func (c *Client) WithReply(ctx context.Context, cmd Command, fn func(r *Reply) error) error {
	if fn == nil {
		return ErrInvalidArgType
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

// LoadScript runs SCRIPT LOAD for sc so subsequent EVALSHA calls succeed.
func (c *Client) LoadScript(ctx context.Context, sc *Script) error {
	if sc == nil {
		return ErrInvalidArgType
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return err
	}
	return c.end(ic, ic.c.doLoadScript(sc))
}

// ScanPage executes a single page of SCAN/SSCAN/HSCAN/ZSCAN and returns the
// next cursor and elements. HSCAN and ZSCAN pairs are returned flat.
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
// to the pool when fn finishes. Operations inside fn are bounded by ctx's deadline.
func (c *Client) WithConn(ctx context.Context, fn func(conn *Conn) error) error {
	if fn == nil {
		return ErrInvalidArgType
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return err
	}
	completed := false
	defer func() {
		if !completed {
			ic.c.setLimit(time.Time{})
			c.closeconn(ic.c)
		}
	}()
	err = fn(ic.c)
	completed = true
	return c.end(ic, err)
}

// Pipeline borrows a connection from the pool, runs fn with a Pipeline bound
// to it, and returns the connection to the pool.
//
// If fn returns nil, any unread replies are flushed and drained. If fn returns
// an error, Pipeline returns it. The connection then stays pooled only if every
// command sent was flushed and at most 64 replies are unread, which are
// drained; otherwise it is closed and unflushed commands are dropped.
func (c *Client) Pipeline(ctx context.Context, fn func(p *Pipeline) error) error {
	if fn == nil {
		return ErrInvalidArgType
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return err
	}
	ic.c.pipe = Pipeline{c: ic.c, writesBefore: ic.c.writes}
	completed := false
	defer func() {
		if !completed {
			ic.c.pipe = Pipeline{}
			ic.c.setLimit(time.Time{})
			c.closeconn(ic.c)
		}
	}()
	err = fn(&ic.c.pipe)
	if err == nil {
		err = ic.c.pipe.Drain()
	} else if ic.c.Err() == nil && ic.c.bw.Buffered() == 0 && ic.c.writes != ic.c.pipe.writesBefore && ic.c.pipe.n > 0 && ic.c.pipe.n <= maxAutoDrain {
		_ = ic.c.pipe.Drain()
	}
	ic.c.pipe = Pipeline{}
	completed = true
	return c.end(ic, err)
}

// Tx borrows a connection from the pool and runs fn inside a Redis MULTI/EXEC
// transaction. See Tx for commit and abort rules.
func (c *Client) Tx(ctx context.Context, fn func(tx *Tx) error) error {
	if fn == nil {
		return ErrInvalidArgType
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return err
	}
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
// conn.Tx returns ErrTxAborted and the caller may retry Watch.
func (c *Client) Watch(ctx context.Context, keys []string, fn func(conn *Conn) error) error {
	if fn == nil || len(keys) == 0 {
		return ErrInvalidArgType
	}
	ic, err := c.begin(ctx)
	if err != nil {
		return err
	}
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
	if ic.c.state&stateWatch != 0 && ic.c.state&(stateMulti|stateChanged|statePush) == 0 && ic.c.Err() == nil && ic.c.pd == 0 {
		_ = ic.c.doExec("UNWATCH", nil)
	}
	completed = true
	return c.end(ic, err)
}
