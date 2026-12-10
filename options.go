package redisgo

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"time"
)

// NetDialFunc establishes a raw network connection for Dial, DialURL, Open, and OpenURL.
// If ctx ends the dial, the error must match ctx.Err() with [errors.Is].
// Once it returns a connection, canceling ctx must not close that connection.
type NetDialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// DialFunc creates a ready-to-use Redis Conn for a Client pool.
type DialFunc func(ctx context.Context) (*Conn, error)

// Option configures Open and OpenURL.
type Option interface {
	applyClient(*clientOptions)
}

// DialOption configures Dial, DialURL, Open, and OpenURL.
type DialOption interface {
	Option
	applyDial(*dialOptions)
}

// ConnOption configures NewConn, Client.Dial, Dial, DialURL, Open, and OpenURL.
type ConnOption interface {
	DialOption
	applyConn(*connOptions)
}

type connOptionFunc func(*connOptions)

func (f connOptionFunc) applyConn(o *connOptions)     { f(o) }
func (f connOptionFunc) applyDial(o *dialOptions)     { f(&o.conn) }
func (f connOptionFunc) applyClient(o *clientOptions) { f(&o.dial.conn) }

type dialOptionFunc func(*dialOptions)

func (f dialOptionFunc) applyDial(o *dialOptions)     { f(o) }
func (f dialOptionFunc) applyClient(o *clientOptions) { f(&o.dial) }

type clientOptionFunc func(*clientOptions)

func (f clientOptionFunc) applyClient(o *clientOptions) { f(o) }

type connOptions struct {
	rbuf     int
	wbuf     int
	rtimeout time.Duration
	wtimeout time.Duration
}

type dialOptions struct {
	conn         connOptions
	network      string
	dialTimeout  time.Duration
	username     string
	password     string
	db           int
	clientName   string
	tlsConfig    *tls.Config
	nilTLS       bool // WithTLSConfig(nil) was the last of them
	netDialer    NetDialFunc
	nilNetDialer bool
}

type clientOptions struct {
	dial        dialOptions
	dialFunc    DialFunc
	nilDialer   bool
	maxIdle     int
	maxActive   int64
	maxIdleTime time.Duration
	maxConnTime time.Duration
	healthCheck time.Duration
}

var defaultConnOptions = connOptions{
	rbuf:     2048,
	wbuf:     2048,
	rtimeout: 30 * time.Second,
	wtimeout: 30 * time.Second,
}

var defaultDialOptions = dialOptions{
	conn:        defaultConnOptions,
	network:     "tcp",
	dialTimeout: 5 * time.Second,
}

var defaultClientOptions = clientOptions{
	dial:        defaultDialOptions,
	maxIdle:     16,
	maxIdleTime: 5 * time.Minute,
}

func applyConnOptions(base connOptions, ops []ConnOption) (connOptions, error) {
	o := base
	for _, op := range ops {
		if op != nil {
			op.applyConn(&o)
		}
	}
	if err := validateConnOptions(&o); err != nil {
		return connOptions{}, err
	}
	return o, nil
}

func applyDialOptions(base dialOptions, ops []DialOption) (dialOptions, error) {
	o := base
	for _, op := range ops {
		if op != nil {
			op.applyDial(&o)
		}
	}
	if err := validateDialOptions(&o); err != nil {
		return dialOptions{}, err
	}
	return o, nil
}

// errDialerConflict rejects settings that a custom DialFunc would ignore.
var errDialerConflict = errors.New("redisgo: WithDialer cannot be combined with an address or dial options")

func applyClientOptions(base clientOptions, ops []Option) (clientOptions, error) {
	o := base
	for _, op := range ops {
		if op != nil {
			op.applyClient(&o)
		}
	}
	if o.dialFunc != nil {
		for _, op := range ops {
			if _, ok := op.(DialOption); ok {
				return clientOptions{}, errDialerConflict
			}
		}
	}
	if err := validateClientOptions(&o); err != nil {
		return clientOptions{}, err
	}
	return o, nil
}

func validateConnOptions(o *connOptions) error {
	if o.rbuf < 0 || o.wbuf < 0 {
		return errors.New("redisgo: negative buffer size")
	}
	if o.rbuf > maxLen || o.wbuf > maxLen {
		return errors.New("redisgo: buffer size over 512MB, which no reply or argument of Redis is: pass at most that")
	}
	if o.rtimeout < 0 || o.wtimeout < 0 {
		return errors.New("redisgo: negative timeout")
	}
	return nil
}

func validateDialOptions(o *dialOptions) error {
	if err := validateConnOptions(&o.conn); err != nil {
		return err
	}
	if o.dialTimeout < 0 {
		return errors.New("redisgo: negative dial timeout")
	}
	if o.db < 0 {
		return errors.New("redisgo: negative database index")
	}
	if o.nilTLS {
		// In go-redis a nil config is no TLS, in crypto/tls it is the defaults.
		return errors.New("redisgo: WithTLSConfig(nil) may mean TLS or none: pass &tls.Config{} for TLS with the defaults, or leave the option out")
	}
	if o.nilNetDialer {
		return errors.New("redisgo: WithNetDialer(nil): pass a network dialer or omit the option for the default")
	}
	return nil
}

func validateClientOptions(o *clientOptions) error {
	if o.nilDialer {
		return errors.New("redisgo: WithDialer(nil): pass a non-nil dialer to Open with an empty address, or omit WithDialer to use the address or URL")
	}
	if err := validateDialOptions(&o.dial); err != nil {
		return err
	}
	if o.maxIdleTime < 0 || o.maxConnTime < 0 || o.healthCheck < 0 {
		return errors.New("redisgo: negative pool duration")
	}
	if o.maxIdle < 0 {
		o.maxIdle = 0
	}
	if o.maxActive < 0 {
		o.maxActive = 0
	}
	if o.maxActive > 0 && int64(o.maxIdle) > o.maxActive {
		o.maxIdle = int(o.maxActive)
	}
	if o.maxIdle > maxIdleConns {
		return errors.New("redisgo: max idle over 65536, the most that a pool keeps: pass at most that")
	}
	return nil
}

// WithReadBuffer sets the read buffer size of a connection (default 2048,
// which zero stands for, at most 512MB). It grows for larger replies, and
// growth up to about 64KB is kept for reuse.
func WithReadBuffer(sz int) ConnOption {
	return connOptionFunc(func(o *connOptions) {
		o.rbuf = sz
	})
}

// WithWriteBuffer sets the write buffer size of a connection (default 2048,
// which zero stands for, at most 512MB). A larger buffer batches more
// pipelined commands per write.
func WithWriteBuffer(sz int) ConnOption {
	return connOptionFunc(func(o *connOptions) {
		o.wbuf = sz
	})
}

// WithReadTimeout sets the read timeout of each reply (default 30s). Zero
// disables it. A blocking command such as BLPOP or XREAD BLOCK gets its own
// timeout on top, or no read timeout if it blocks forever.
func WithReadTimeout(t time.Duration) ConnOption {
	return connOptionFunc(func(o *connOptions) {
		o.rtimeout = t
	})
}

// WithWriteTimeout sets the write timeout of a connection (default 30s).
// Zero disables the write timeout.
func WithWriteTimeout(t time.Duration) ConnOption {
	return connOptionFunc(func(o *connOptions) {
		o.wtimeout = t
	})
}

// WithTimeout sets both the read and the write timeout of a connection
// (default 30s each). Zero disables them. See WithReadTimeout.
func WithTimeout(t time.Duration) ConnOption {
	return connOptionFunc(func(o *connOptions) {
		o.rtimeout = t
		o.wtimeout = t
	})
}

// WithNetwork sets the network passed to the dialer (default "tcp").
func WithNetwork(network string) DialOption {
	return dialOptionFunc(func(o *dialOptions) {
		o.network = network
	})
}

// WithDialTimeout sets one timeout for connecting and completing the TLS and
// Redis handshakes (default 5s). An error caused by this timeout matches
// [os.ErrDeadlineExceeded] with [errors.Is]; one caused by the caller's
// deadline matches [context.DeadlineExceeded] instead.
// Zero disables this timeout, not the caller's deadline or the I/O timeouts.
func WithDialTimeout(t time.Duration) DialOption {
	return dialOptionFunc(func(o *dialOptions) {
		o.dialTimeout = t
	})
}

// WithUsername sets the ACL username sent during handshake.
func WithUsername(username string) DialOption {
	return dialOptionFunc(func(o *dialOptions) {
		o.username = username
	})
}

// WithPassword sets the password sent during handshake.
func WithPassword(password string) DialOption {
	return dialOptionFunc(func(o *dialOptions) {
		o.password = password
	})
}

// WithDB sets the Redis database selected during handshake.
func WithDB(db int) DialOption {
	return dialOptionFunc(func(o *dialOptions) {
		o.db = db
	})
}

// WithClientName sets the CLIENT SETNAME executed during handshake.
func WithClientName(name string) DialOption {
	return dialOptionFunc(func(o *dialOptions) {
		o.clientName = name
	})
}

// WithTLSConfig enables TLS with cfg for Dial and Open. A nil cfg is
// refused: pass &tls.Config{} for the defaults.
func WithTLSConfig(cfg *tls.Config) DialOption {
	return dialOptionFunc(func(o *dialOptions) {
		o.tlsConfig, o.nilTLS = cfg, cfg == nil
	})
}

// WithNetDialer sets a custom network dialer used before TLS and Redis handshake.
// Omit the option for the default dialer; a nil fn is refused.
func WithNetDialer(fn NetDialFunc) DialOption {
	return dialOptionFunc(func(o *dialOptions) {
		o.netDialer, o.nilNetDialer = fn, fn == nil
	})
}

// WithDialer overrides Client connection creation with a custom DialFunc.
// Open then takes an empty address and no dial options.
// Omit the option for the default dialer; a nil fn is refused.
func WithDialer(fn DialFunc) Option {
	return clientOptionFunc(func(o *clientOptions) {
		o.dialFunc, o.nilDialer = fn, fn == nil
	})
}

// maxIdleConns is the most idle connections that a pool has room for.
const maxIdleConns = 1 << 16

// WithMaxIdle limits the number of idle connections kept in the pool
// (default 16, at most 65536). When n <= 0, connections are never kept idle.
// Set it near peak concurrency to avoid redialing.
func WithMaxIdle(n int) Option {
	return clientOptionFunc(func(o *clientOptions) {
		o.maxIdle = max(n, 0)
	})
}

// WithMaxActive limits the total number of connections owned by the pool,
// including idle ones. When n <= 0 (default), the number of connections is unlimited.
// At the limit, calls wait for a free connection until ctx is done.
func WithMaxActive(n int) Option {
	return clientOptionFunc(func(o *clientOptions) {
		o.maxActive = int64(max(n, 0))
	})
}

// WithMaxIdleTime replaces a pooled connection unused for longer than t
// instead of reusing it (default 5m; zero disables it). Keep t below any
// server or proxy idle timeout. WithHealthCheck also catches other broken
// connections, at the cost of a round trip.
func WithMaxIdleTime(t time.Duration) Option {
	return clientOptionFunc(func(o *clientOptions) {
		o.maxIdleTime = t
	})
}

// WithMaxConnTime sets the maximum lifetime of a pooled connection since creation,
// checked when it is borrowed or returned.
// Zero (default) disables lifetime expiration.
func WithMaxConnTime(t time.Duration) Option {
	return clientOptionFunc(func(o *clientOptions) {
		o.maxConnTime = t
	})
}

// WithHealthCheck PINGs a pooled connection unused for interval before
// reusing it. Zero (default) disables it. Each probe costs a round trip: use
// it to catch connections broken by a restart or failover, which
// WithMaxIdleTime does not.
func WithHealthCheck(interval time.Duration) Option {
	return clientOptionFunc(func(o *clientOptions) {
		o.healthCheck = interval
	})
}
