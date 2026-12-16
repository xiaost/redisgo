package redisgo

import (
	"context"
	"crypto/tls"
	"net"
	"time"
)

// NetDialFunc establishes a raw network connection for Dial, DialURL, Open, and OpenURL.
// If ctx ends the dial, the error must match ctx.Err() with [errors.Is].
// Once it returns a connection, canceling ctx must not close that connection.
type NetDialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// DialFunc creates a ready-to-use Redis Conn for a Client (its pool,
// Client.Dial, Subscribe, PSubscribe, and Monitor), via Dial or NewConn.
// Once it returns a Conn, canceling ctx must not close that Conn.
type DialFunc func(ctx context.Context) (*Conn, error)

// Option configures [Open] and [OpenURL]. Zero turns an option off where
// supported (no timeout, no limit, nothing kept). A nil option or a negative
// number or duration fails with [ErrInvalidArgument]. When an option is given
// more than once, the last one wins.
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
		if op == nil {
			return connOptions{}, errNilOption
		}
		op.applyConn(&o)
	}
	if err := validateConnOptions(&o); err != nil {
		return connOptions{}, err
	}
	return o, nil
}

func applyDialOptions(base dialOptions, ops []DialOption) (dialOptions, error) {
	o := base
	for _, op := range ops {
		if op == nil {
			return dialOptions{}, errNilOption
		}
		op.applyDial(&o)
	}
	if err := validateDialOptions(&o); err != nil {
		return dialOptions{}, err
	}
	return o, nil
}

// The refusals of what a custom DialFunc would not use.
var (
	errDialerAddr   = refuse("an address with WithDialer, which does not use it", `pass ""`)
	errDialerURL    = refuse("OpenURL with WithDialer, which does not use the URL", "use Open")
	errDialerOption = refuse("a DialOption with WithDialer, which does not use it", "leave it out")
)

func applyClientOptions(base clientOptions, ops []Option) (clientOptions, error) {
	o := base
	for _, op := range ops {
		if op == nil {
			return clientOptions{}, errNilOption
		}
		op.applyClient(&o)
	}
	if o.dialFunc != nil {
		for _, op := range ops {
			if _, ok := op.(DialOption); ok {
				return clientOptions{}, errDialerOption
			}
		}
	}
	if err := validateClientOptions(&o); err != nil {
		return clientOptions{}, err
	}
	return o, nil
}

// The zero of an option turns its thing off; where off is impossible, it is
// refused like a negative value.
func validateConnOptions(o *connOptions) error {
	switch {
	case o.rbuf <= 0:
		return refuse("WithReadBuffer of 0 bytes or less", "leave it out")
	case o.rbuf < minReadBufferSize:
		return refuse("WithReadBuffer under 100 bytes, the least that a connection reads with", "pass 100")
	case o.wbuf <= 0:
		return refuse("WithWriteBuffer of 0 bytes or less", "leave it out")
	case o.rbuf > maxLen:
		return refuse("WithReadBuffer over 512MB, which no reply of Redis is", "leave it out")
	case o.wbuf > maxLen:
		return refuse("WithWriteBuffer over 512MB, which no argument of Redis is", "leave it out")
	case o.rtimeout < 0:
		return refuse("negative WithReadTimeout", "leave it out")
	case o.wtimeout < 0:
		return refuse("negative WithWriteTimeout", "leave it out")
	}
	return nil
}

func validateDialOptions(o *dialOptions) error {
	if err := validateConnOptions(&o.conn); err != nil {
		return err
	}
	switch {
	case o.network == "":
		return refuse("empty WithNetwork", "leave it out")
	case o.network != "tcp" && o.network != "tcp4" && o.network != "tcp6" && o.network != "unix":
		return refuse("WithNetwork other than tcp, tcp4, tcp6, or unix", `pass "tcp" or "unix"`)
	case o.dialTimeout < 0:
		return refuse("negative WithDialTimeout", "leave it out")
	case o.db < 0:
		return refuse("negative WithDB", "leave it out")
	case o.nilTLS:
		// In go-redis a nil config is no TLS, in crypto/tls it is the defaults.
		return refuse("WithTLSConfig(nil), which may mean TLS with the defaults or none; for none, leave the option out",
			"pass &tls.Config{}")
	case o.nilNetDialer:
		return refuse("WithNetDialer(nil)", "leave it out")
	case len(o.username) > maxCmdLen, len(o.password) > maxCmdLen, len(o.clientName) > maxCmdLen:
		return errBulkTooLarge
	}
	return nil
}

func validateClientOptions(o *clientOptions) error {
	if o.nilDialer {
		return refuse("WithDialer(nil)", "leave it out")
	}
	if err := validateDialOptions(&o.dial); err != nil {
		return err
	}
	switch {
	case o.maxIdleTime < 0:
		return refuse("negative WithMaxIdleTime", "leave it out")
	case o.maxConnTime < 0:
		return refuse("negative WithMaxConnTime", "leave it out")
	case o.healthCheck < 0:
		return refuse("negative WithHealthCheck", "leave it out")
	case o.maxIdle < 0:
		return refuse("negative WithMaxIdle", "leave it out")
	case o.maxActive < 0:
		return refuse("negative WithMaxActive", "leave it out")
	}
	if o.maxIdle > maxIdleConns {
		return refuse("WithMaxIdle over 65536, the most that a pool keeps", "pass 65536")
	}
	if o.maxActive > 0 && int64(o.maxIdle) > o.maxActive {
		o.maxIdle = int(o.maxActive) // no more can be idle
	}
	return nil
}

// WithReadBuffer sets the read buffer size of a connection (default 2048, at
// least 100 bytes and at most 512MB). It grows for larger replies, and growth
// up to about 64KB is kept for reuse. Zero is refused.
func WithReadBuffer(sz int) ConnOption {
	return connOptionFunc(func(o *connOptions) {
		o.rbuf = sz
	})
}

// WithWriteBuffer sets the write buffer size of a connection (default 2048,
// at most 512MB). A larger buffer batches more pipelined commands per
// write. Zero is refused.
func WithWriteBuffer(sz int) ConnOption {
	return connOptionFunc(func(o *connOptions) {
		o.wbuf = sz
	})
}

// WithReadTimeout sets the read timeout per reply (default 30s; 0 disables it).
// Commands marked with [Command.Blocking] skip this timeout until the first
// reply byte arrives.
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

// WithNetwork sets the network passed to the dialer (default "tcp"): "tcp",
// "tcp4", "tcp6", or "unix" for the path of a socket. Another network, or an
// empty one, is refused.
func WithNetwork(network string) DialOption {
	return dialOptionFunc(func(o *dialOptions) {
		o.network = network
	})
}

// WithDialTimeout sets one timeout for connecting and completing the TLS and
// Redis handshakes (default 5s). Zero disables it, not the deadline of ctx or
// the I/O timeouts.
func WithDialTimeout(t time.Duration) DialOption {
	return dialOptionFunc(func(o *dialOptions) {
		o.dialTimeout = t
	})
}

// WithUsername sets the ACL username sent with AUTH during handshake (default
// none, which is the user default of Redis). Without WithPassword, AUTH is
// sent with an empty password.
func WithUsername(username string) DialOption {
	return dialOptionFunc(func(o *dialOptions) {
		o.username = username
	})
}

// WithPassword sets the password sent with AUTH during handshake (default
// none: an empty one with WithUsername, and no AUTH without it).
func WithPassword(password string) DialOption {
	return dialOptionFunc(func(o *dialOptions) {
		o.password = password
	})
}

// WithDB sets the Redis database selected during handshake (default 0: no
// SELECT is sent).
func WithDB(db int) DialOption {
	return dialOptionFunc(func(o *dialOptions) {
		o.db = db
	})
}

// WithClientName sets the name that CLIENT SETNAME gives the connection
// during handshake (default none: no CLIENT SETNAME is sent).
func WithClientName(name string) DialOption {
	return dialOptionFunc(func(o *dialOptions) {
		o.clientName = name
	})
}

type tlsOption struct{ dialOptionFunc }

// WithTLSConfig enables TLS with cfg for Dial and Open (default none: no TLS,
// but for a rediss URL). A nil cfg is refused: pass &tls.Config{} for the
// defaults of crypto/tls.
func WithTLSConfig(cfg *tls.Config) DialOption {
	return tlsOption{dialOptionFunc(func(o *dialOptions) {
		o.tlsConfig, o.nilTLS = cfg, cfg == nil
	})}
}

// WithNetDialer sets a custom network dialer used before TLS and Redis
// handshake (default a net.Dialer). The default TCP dialer enables Keepalive
// (15s idle, 5s interval, 3 probes). A nil fn is refused: omit the option.
func WithNetDialer(fn NetDialFunc) DialOption {
	return dialOptionFunc(func(o *dialOptions) {
		o.netDialer, o.nilNetDialer = fn, fn == nil
	})
}

// WithDialer overrides Client connection creation with a custom DialFunc
// (default a Dial of the address of Open, with its options). Open then takes
// an empty address and no dial options. A nil fn is refused: omit the
// option.
func WithDialer(fn DialFunc) Option {
	return clientOptionFunc(func(o *clientOptions) {
		o.dialFunc, o.nilDialer = fn, fn == nil
	})
}

// maxIdleConns is the most idle connections that a pool has room for.
const maxIdleConns = 1 << 16

// WithMaxIdle limits the number of idle connections kept in the pool
// (default 16, at most 65536). Zero keeps none idle.
// Set it near peak concurrency to avoid redialing.
func WithMaxIdle(n int) Option {
	return clientOptionFunc(func(o *clientOptions) {
		o.maxIdle = n
	})
}

// WithMaxActive limits the total number of connections owned by the pool,
// including idle ones. Zero (default) sets no limit.
// At the limit, calls wait for a free connection until ctx is done.
func WithMaxActive(n int) Option {
	return clientOptionFunc(func(o *clientOptions) {
		o.maxActive = int64(n)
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

// WithMaxConnTime sets the maximum lifetime of a pooled connection since
// creation, checked when it is borrowed or returned. Zero (default) disables
// it.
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
