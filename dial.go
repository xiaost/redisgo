package redisgo

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Dial connects to Redis at addr and runs any configured handshake commands
// (AUTH, SELECT, CLIENT SETNAME) pipelined in a single round-trip. DialURL
// takes a URL. Canceling ctx interrupts dialing and the handshake, not a
// returned Conn. It fails with ErrInvalidArgument for a nil ctx, an invalid
// addr or option, or a WithNetDialer that returns a nil net.Conn, with a
// RedisError if Redis refuses the handshake (echoed AUTH arguments cut), with
// ErrProtocol for another handshake reply, or with the network, ctx, or
// os.ErrDeadlineExceeded timeout error.
func Dial(ctx context.Context, addr string, ops ...DialOption) (*Conn, error) {
	if ctx == nil {
		return nil, errNilCtx
	}
	o, err := applyDialOptions(defaultDialOptions, ops)
	if err != nil {
		return nil, err
	}
	if err := checkAddr(addr, &o, false); err != nil {
		return nil, err
	}
	return dialWithOptions(ctx, addr, o)
}

// checkAddr returns an error for an addr that no dial of the default dialer
// gets through with, so that Open, which does not dial, fails for it too.
// The error is of Open if open is set, and of Dial otherwise.
//
// A malformed address has no reliable boundary between credentials and the
// parts that could otherwise be shown in an error: it shows none of addr.
func checkAddr(addr string, o *dialOptions, open bool) error {
	if addr == "" {
		return errNoAddr
	}
	if o.netDialer != nil || !strings.HasPrefix(o.network, "tcp") {
		return nil
	}
	host, port, err := net.SplitHostPort(addr)
	if err == nil && isHost(host) && isPort(port) {
		return nil
	}
	separator := strings.IndexAny(addr, "?,;")
	scheme, rest, hasScheme := strings.Cut(addr, ":")
	isURL := strings.HasPrefix(rest, "//") && isScheme(scheme)
	scheme = strings.ToLower(scheme)
	redisScheme := scheme == "redis" || scheme == "rediss"
	schemeNoSlash := err != nil || !isHost(host) || rest == "" || strings.HasPrefix(rest, "/")
	switch {
	case isURL && (redisScheme || scheme == "unix"):
		return forURL(open, addr, "address that is a URL")
	case isURL:
		return refuse("address that is a URL of an unsupported scheme",
			`give its host and port alone, as "localhost:6379"`)
	case hasScheme && redisScheme && schemeNoSlash:
		uAddr, uOpts, uerr := parseDialURL(scheme + "://" + strings.TrimPrefix(rest, "/"))
		if uerr != nil {
			return uerr
		}
		if uerr := checkAddr(uAddr, &uOpts, open); uerr != nil {
			return uerr
		}
		const what = `address that looks like a URL, which begins with "redis://" or "rediss://"`
		if open {
			return refuse(what, "use OpenURL")
		}
		return refuse(what, "use DialURL")
	case hasScheme && scheme == "unix" && schemeNoSlash:
		return forURL(open, "unix:"+rest, `address that names a socket with "unix:", as a URL does`)
	case addr[0] == '/', addr[0] == '.', strings.Contains(addr, `\`),
		len(addr) > 2 && addr[1] == ':' && addr[2] == '/': // as in C:/redis.sock
		if strings.Contains(addr, "@") {
			// A user or a password may hold what a path has: either is
			// said, since a dial of the path would show them.
			return refuse(`address that is the path of a socket, which needs WithNetwork("unix"), or holds a user or password`,
				"use WithNetwork or WithUsername or WithPassword")
		}
		return refuse(`address that is a path, which needs WithNetwork("unix")`, "use WithNetwork")
	case strings.Contains(addr, "@"):
		return refuse("address that holds a user or password", "use WithUsername or WithPassword")
	case separator >= 0 && addr[separator] != '?':
		return refuse("address that is a list, or holds settings",
			"give one host and port, and the settings as options, as WithPassword")
	case isIPv6(addr):
		return refuse("address with an IPv6 host out of brackets", `put the host in brackets, as "[::1]:6379"`)
	case err == nil && isHost(host) && morePort(port):
		if _, _, uerr := parseDialURL("redis://" + addr); uerr != nil {
			return uerr
		}
		if open {
			return refuse(`address with more after its port, which needs WithDB, or "redis://" for OpenURL`, "use WithDB or OpenURL")
		}
		return refuse(`address with more after its port, which needs WithDB, or "redis://" for DialURL`, "use WithDB or DialURL")
	}
	return refuse("address that is no host and port", `give a host and a port, as "localhost:6379"`)
}

// errNoAddr refuses an empty address.
var errNoAddr = refuse("empty address", `give a host and a port, as "localhost:6379"`)

// forURL refuses addr, an address that is a URL, or looks like one, which
// what says: OpenURL or DialURL takes it, or it is refused as they refuse it.
func forURL(open bool, addr, what string) error {
	if _, _, err := parseDialURL(addr); err != nil {
		return err
	}
	if open {
		return refuse(what, "use OpenURL")
	}
	return refuse(what, "use DialURL")
}

// isScheme reports whether s can be the scheme of a URL.
func isScheme(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c|0x20 < 'a' || c|0x20 > 'z') && (i == 0 || !strings.ContainsRune("0123456789+-.", rune(c))) {
			return false
		}
	}
	return s != ""
}

// isIPv6 reports whether addr is an IPv6 address, with or without a port
// after it, that is not in brackets.
func isIPv6(addr string) bool {
	if ip, err := netip.ParseAddr(addr); err == nil {
		return ip.Is6()
	}
	if i := strings.LastIndexByte(addr, ':'); i > 0 {
		ip, err := netip.ParseAddr(addr[:i])
		return err == nil && ip.Is6()
	}
	return false
}

const addrDelimiters = `/\@,;?#&=`

// isHost reports whether host can be the host of an address: one with a
// colon is an IPv6 address.
func isHost(host string) bool {
	ipv6 := strings.Contains(host, ":")
	if ipv6 {
		ip, err := netip.ParseAddr(host)
		if err != nil {
			return false
		}
		host = ip.Zone()
	}
	for i := 0; i < len(host); i++ {
		if c := host[i]; c < ' ' || c == ' ' && !ipv6 || c == 0x7f || strings.IndexByte(addrDelimiters, c) >= 0 {
			return false
		}
	}
	return true
}

// isPort reports whether port is a port number or the name of a service,
// as in "3com-tsmux" or "z39.50": one with a letter, and with nothing that
// has a meaning of its own in an address or after one.
func isPort(port string) bool {
	if n, err := strconv.Atoi(port); err == nil {
		return n >= 0 && n <= 65535
	}
	letter := false
	for i := 0; i < len(port); i++ {
		switch c := port[i]; {
		case c|0x20 >= 'a' && c|0x20 <= 'z':
			letter = true
		case c <= ' ', c >= 0x7f, strings.IndexByte(addrDelimiters+":[]", c) >= 0:
			return false
		}
	}
	return letter
}

// morePort reports whether port is a port number with a database or a
// query after it, as a URL has them.
func morePort(port string) bool {
	i := 0
	for i < len(port) && port[i] >= '0' && port[i] <= '9' {
		i++
	}
	return i > 0 && i < len(port) && (port[i] == '/' || port[i] == '?') && isPort(port[:i])
}

// DialURL is Dial for an address that arrives as a URL, in one of these
// forms, of which "rediss" enables TLS:
//
//	redis://[user[:password]@]host[:port][/db]
//	rediss://[user[:password]@]host[:port][/db]
//	unix://[user[:password]@]/path/to/redis.sock
//
// The port defaults to 6379. Each form also takes the db as the query
// ?db=N, but not in both places, and takes no other query. The user, the
// password, and the db act as WithUsername, WithPassword, and WithDB do, and
// an option counts over what the URL says.
//
// In a Unix socket path with credentials, write "%40" for a literal "@".
// In an IPv6 host, write "%25" for the zone separator and "%20" for a space.
func DialURL(ctx context.Context, rawurl string, ops ...DialOption) (*Conn, error) {
	if ctx == nil {
		return nil, errNilCtx
	}
	addr, base, err := parseDialURL(rawurl)
	if err != nil {
		return nil, err
	}
	o, err := applyDialOptions(base, ops)
	if err != nil {
		return nil, err
	}
	if err := checkAddr(addr, &o, false); err != nil {
		return nil, err
	}
	return dialWithOptions(ctx, addr, o)
}

// errURLUser is the error for a URL whose user and password do not parse,
// or end before the "@".
var errURLUser = refuse("URL whose user or password does not parse, which is not shown",
	"use WithUsername or WithPassword")

// errURLScheme is the error for a URL without a scheme, as an address is,
// or of another one.
var errURLScheme = refuse("URL without the scheme of Redis", `begin it with "redis://", "rediss://", or "unix://"`)

var errURLDatabase = refuse("URL with a database that is no number of 0 or more", "use WithDB")

// urlParseReason says what is wrong with a URL that url.Parse refused with
// err, which quotes the URL.
func urlParseReason(err error) string {
	var parseErr *url.Error
	if errors.As(err, &parseErr) {
		switch parseErr.Err.(type) {
		case url.InvalidHostError:
			return "an invalid character in its host"
		case url.EscapeError:
			return "an invalid percent escape"
		}
		switch msg := parseErr.Err.Error(); {
		case strings.HasPrefix(msg, "invalid port "):
			return "an invalid port"
		case msg == "missing ']' in host":
			return "a missing ']' in its host"
		case msg == "net/url: invalid control character in URL":
			return "a control character"
		case msg == "invalid IP-literal", strings.HasPrefix(msg, "invalid host: "):
			return "an invalid IPv6 host"
		}
	}
	return "a syntax error or an invalid percent escape"
}

func parseDialURL(rawurl string) (string, dialOptions, error) {
	u, err := url.Parse(rawurl)
	if err != nil {
		if !strings.Contains(rawurl, "://") {
			return "", dialOptions{}, errURLScheme
		}
		// The error of url.Parse quotes the URL, and parts of it, which may
		// hold a password: the reason alone is returned. A URL that parses
		// without its user and password has the reason in them.
		if i := strings.LastIndexByte(rawurl, '@'); i >= 0 {
			rest := rawurl[i+1:]
			if j := strings.Index(rawurl[:i], "://"); j >= 0 {
				rest = rawurl[:j+3] + rest
			}
			if _, err = url.Parse(rest); err == nil {
				return "", dialOptions{}, errURLUser
			}
		}
		return "", dialOptions{}, refuse("URL with "+urlParseReason(err), "write it as url.Parse takes it")
	}
	// Look for a literal "@" after the authority, before percent decoding.
	// A socket path without an authority may itself contain a literal "@".
	if at := strings.LastIndexByte(rawurl, '@'); at >= 0 && u.Scheme != "" {
		before := strings.TrimPrefix(rawurl[len(u.Scheme)+1:at], "//")
		delimiters := "/?#"
		if u.Scheme == "unix" && u.Host == "" && u.User == nil {
			delimiters = "?#"
		}
		if strings.ContainsAny(before, delimiters) {
			return "", dialOptions{}, errURLUser
		}
	}
	o := defaultDialOptions
	var addr string
	switch u.Scheme {
	case "redis", "rediss":
		if isIPv6(u.Host) {
			// Which of the colons would begin the port is not known.
			return "", dialOptions{}, refuse("URL with an IPv6 host out of brackets", `put the host in brackets, as "redis://[::1]:6379"`)
		}
		host := u.Hostname()
		if host == "" {
			return "", dialOptions{}, refuse("URL without a host", `give a host, as "redis://localhost:6379"`)
		}
		port := u.Port()
		if port == "" {
			port = "6379"
		}
		addr = net.JoinHostPort(host, port)
		if u.Scheme == "rediss" {
			o.tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		if u.Path != "" && u.Path != "/" {
			p := strings.TrimPrefix(u.Path, "/")
			db, err := parseNonNegInt(p)
			if err != nil {
				return "", dialOptions{}, errURLDatabase
			}
			o.db = db
		}
	case "unix":
		if u.Host != "" { // which would be left out, and with it the path it begins
			return "", dialOptions{}, refuse("unix URL with a host", `write the path of the socket after "unix://", as "unix:///run/redis.sock"`)
		}
		if u.Path == "" {
			return "", dialOptions{}, refuse("unix URL without a path", `write the path of the socket after "unix://", as "unix:///run/redis.sock"`)
		}
		o.network = "unix"
		addr = u.Path
	default:
		return "", dialOptions{}, errURLScheme
	}
	if strings.Contains(rawurl, "#") {
		// What follows it would be left out, and so would it: the end of
		// a path, or of a database.
		return "", dialOptions{}, refuse(`URL with "#", which ends it`, `write "%23" for a "#" in a path, a user, or a password`)
	}
	if u.User != nil {
		o.username = u.User.Username()
		if pw, ok := u.User.Password(); ok {
			o.password = pw
		}
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", dialOptions{}, refuse("URL with a query that does not parse", "use WithDB")
	}
	for k, vals := range q {
		if k != "db" {
			return "", dialOptions{}, refuse("URL with a query parameter other than db", "set the others with options")
		}
		if len(vals) > 1 {
			return "", dialOptions{}, refuse("URL with db twice", "leave one out")
		}
	}
	if q.Has("db") {
		if u.Scheme != "unix" && u.Path != "" && u.Path != "/" {
			return "", dialOptions{}, refuse("URL with a database in both its path and its query", "leave one out")
		}
		rawDB := q.Get("db")
		db, err := parseNonNegInt(rawDB)
		if err != nil {
			return "", dialOptions{}, errURLDatabase
		}
		o.db = db
	}
	return addr, o, nil
}

func parseNonNegInt(s string) (int, error) {
	if s == "" {
		return 0, errors.New("empty integer")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, errors.New("invalid digit")
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, errors.New("out of range")
	}
	return n, nil
}

func dialWithOptions(ctx context.Context, addr string, o dialOptions) (*Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if o.dialTimeout > 0 {
		deadline := time.Now().Add(o.dialTimeout)
		if parent, ok := ctx.Deadline(); !ok || deadline.Before(parent) {
			dialCtx, cancel := context.WithDeadline(ctx, deadline)
			defer cancel()
			conn, err := dialConn(dialCtx, addr, o)
			if errors.Is(err, context.DeadlineExceeded) && !time.Now().Before(deadline) {
				return nil, os.ErrDeadlineExceeded
			}
			return conn, err
		}
	}
	conn, err := dialConn(ctx, addr, o) // which the deadline of ctx bounds, if any
	if err != nil && (errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded)) {
		if d, ok := ctx.Deadline(); ok && !time.Now().Before(d) {
			return nil, deadlineErr(ctx)
		}
	}
	return conn, err
}

func dialConn(ctx context.Context, addr string, o dialOptions) (*Conn, error) {
	var nc net.Conn
	var err error
	switch {
	case o.netDialer != nil:
		nc, err = o.netDialer(ctx, o.network, addr)
		if err != nil {
			return nil, err
		}
		if isNilConn(nc) {
			return nil, errNilNetConn
		}
		if o.tlsConfig != nil {
			cfg := o.tlsConfig.Clone()
			if cfg.ServerName == "" {
				if host, _, err := net.SplitHostPort(addr); err == nil {
					cfg.ServerName = host
				} else {
					cfg.ServerName = strings.TrimSuffix(strings.TrimPrefix(addr, "["), "]")
				}
			}
			tc := tls.Client(nc, cfg)
			if err := tc.HandshakeContext(ctx); err != nil {
				nc.Close()
				return nil, err
			}
			nc = tc
		}
	case o.tlsConfig != nil:
		td := tls.Dialer{
			NetDialer: &net.Dialer{KeepAliveConfig: defaultKeepAlive},
			Config:    o.tlsConfig,
		}
		nc, err = td.DialContext(ctx, o.network, addr)
	default:
		d := net.Dialer{KeepAliveConfig: defaultKeepAlive}
		nc, err = d.DialContext(ctx, o.network, addr)
	}
	if err != nil {
		return nil, err
	}
	return initConn(ctx, nc, o)
}

// defaultKeepAlive detects dead peers on idle TCP connections in ~30s where
// supported by the OS.
var defaultKeepAlive = net.KeepAliveConfig{
	Enable:   true,
	Idle:     15 * time.Second,
	Interval: 5 * time.Second,
	Count:    3,
}

// errNilNetConn, errNilConn, and errZeroConn refuse what a dial function
// returned: no usable connection and no error.
var (
	errNilNetConn     = refuse("WithNetDialer function that returned a nil net.Conn and no error", "return a net.Conn or an error")
	errNilConn        = refuse("WithDialer function that returned a nil *Conn and no error", "return a *Conn or an error")
	errZeroConn       = refuse("WithDialer function that returned a zero *Conn", "use Dial or NewConn")
	errClosedDialConn = refuse("WithDialer function that returned a closed *Conn", "return a fresh *Conn from Dial or NewConn")
	errInUseDialConn  = refuse("WithDialer function that returned a *Conn already in use or owned by a Client", "return a fresh *Conn from Dial or NewConn")
)

// transportConn unwraps a *tls.Conn to its underlying net.Conn so closing or
// tearing down a Conn or Subscription closes the transport at once instead of
// blocking up to 5s in (*tls.Conn).Close sending close_notify.
func transportConn(nc net.Conn) net.Conn {
	if secure, ok := nc.(*tls.Conn); ok {
		return secure.NetConn()
	}
	return nc
}

type handshakeTLSConn struct{ *tls.Conn }

func (conn handshakeTLSConn) Close() error { return conn.NetConn().Close() }

func initConn(ctx context.Context, nc net.Conn, o dialOptions) (*Conn, error) {
	transport := nc
	if secure, ok := nc.(*tls.Conn); ok {
		transport = handshakeTLSConn{secure}
	}
	if err := ctx.Err(); err != nil {
		transport.Close()
		return nil, err
	}
	c := newConn(nc, o.conn)
	if o.username == "" && o.password == "" && o.db == 0 && o.clientName == "" {
		return c, nil
	}
	c.conn = transport
	deadline, _ := ctx.Deadline()
	c.setLimit(deadline, nil)
	var stop func() bool
	var stopped chan struct{}
	if ctx.Done() != nil {
		stopped = make(chan struct{})
		stop = context.AfterFunc(ctx, func() {
			transport.Close()
			close(stopped)
		})
	}
	err := c.handshake(o)
	if stop != nil && !stop() {
		<-stopped
	}
	if canceled := ctx.Err(); canceled != nil {
		err = canceled
	} else if c.err != nil && c.timedOutByLimit(err) && !time.Now().Before(deadline) {
		err = context.DeadlineExceeded // which dialWithOptions returns once ctx reports it
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	c.setLimit(time.Time{}, nil)
	c.conn = nc
	return c, nil
}

func (c *Conn) handshake(o dialOptions) error {
	var commands [3]string
	count := 0
	send := func(cmd string, args ...any) error {
		commands[count] = cmd
		count++
		return c.sendOwn(cmd, args...)
	}
	var err error
	if o.username != "" || o.password != "" {
		if o.username != "" {
			err = send("AUTH", o.username, o.password)
		} else {
			err = send("AUTH", o.password)
		}
	}
	if err == nil && o.db != 0 {
		err = send("SELECT", o.db)
	}
	if err == nil && o.clientName != "" {
		err = send("CLIENT", "SETNAME", o.clientName)
	}
	if err != nil {
		return err
	}
	for _, cmd := range commands[:count] {
		reply, err := c.recvScratch()
		if err != nil {
			return err
		}
		if !reply.IsOK() {
			switch reply.t {
			case ReplyError:
				message := reply.b
				if cmd == "AUTH" {
					message, _, _ = bytes.Cut(message, []byte(", with args beginning with:"))
				}
				err = RedisError(message)
			default: // a reply that the handshake does not await
				err = ErrProtocol
			}
		}
		c.releaseReply()
		if err != nil {
			return err
		}
	}
	return nil
}
