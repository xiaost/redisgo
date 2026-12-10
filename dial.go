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
// (AUTH, SELECT, CLIENT SETNAME) pipelined in a single round-trip.
// Canceling ctx interrupts dialing and the handshake, not a returned Conn.
func Dial(ctx context.Context, addr string, ops ...DialOption) (*Conn, error) {
	o, err := applyDialOptions(defaultDialOptions, ops)
	if err != nil {
		return nil, err
	}
	if err := checkAddr(addr, &o, "DialURL"); err != nil {
		return nil, err
	}
	return dialWithOptions(ctx, addr, o)
}

// checkAddr returns an error for an addr that no dial of the default dialer
// gets through with, so that Open, which does not dial, fails for it too.
func checkAddr(addr string, o *dialOptions, forURL string) error {
	if addr == "" || o.netDialer != nil || o.network != "" && !strings.HasPrefix(o.network, "tcp") {
		return nil
	}
	host, port, err := net.SplitHostPort(addr)
	if err == nil && isHost(host) && isPort(port) {
		return nil
	}
	// A malformed address has no reliable boundary between credentials
	// and the parts that could otherwise be shown in an error.
	why := ""
	separator := strings.IndexAny(addr, "?,;")
	scheme, rest, hasScheme := strings.Cut(addr, ":")
	isURL := strings.HasPrefix(rest, "//") && isScheme(scheme)
	scheme = strings.ToLower(scheme)
	redisScheme := scheme == "redis" || scheme == "rediss"
	switch {
	case isURL && (redisScheme || scheme == "unix"):
		why = " is a URL: use " + forURL
	case isURL:
		why = " has an unsupported URL scheme: pass its host and port alone"
	case hasScheme && redisScheme:
		why = ` looks like a malformed Redis URL: use ` + forURL + ` with "` + scheme + `://", or pass the host and port alone`
	case strings.HasPrefix(addr, "unix:"), addr[0] == '/', addr[0] == '.', strings.Contains(addr, `\`),
		len(addr) > 2 && addr[1] == ':' && addr[2] == '/': // as in C:/redis.sock
		switch {
		case strings.Contains(addr, "@"):
			// A user or a password may hold what a path has: either is
			// said, since a dial of the path would show them.
			why = ` is the path of a socket, or holds a user or password: pass the path alone with WithNetwork("unix"), or the user and password with WithUsername and WithPassword`
		case strings.HasPrefix(addr, "unix:"):
			why = ` names a socket: pass its path alone, with WithNetwork("unix")`
		default:
			why = ` is a path: add WithNetwork("unix")`
		}
	case strings.Contains(addr, "@"):
		why = ` holds a user or password: use ` + forURL + ` with "redis://" before it, or pass them with WithUsername and WithPassword`
	case separator >= 0 && addr[separator] != '?':
		why = " is a list: pass one host and port, and any setting in it as an option, as WithPassword"
	case isIPv6(addr):
		why = ` has an IPv6 host, which goes in brackets, as in "[::1]:6379"`
	case err == nil && morePort(port):
		why = " has more after its port: use " + forURL + ` with "redis://" before it`
	default:
		why = ` is not a host and a port, as in "localhost:6379"`
	}
	return errors.New("redisgo: address" + why)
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

// DialURL parses a Redis URL and connects to it. Explicit ops override
// settings parsed from the URL. "rediss" enables TLS:
//
//	redis://[user[:password]@]host[:port][/db]
//	rediss://[user[:password]@]host[:port][/db]
//	unix://[user[:password]@]/path/to/redis.sock[?db=N]
//
// In a Unix socket path with credentials, write "%40" for a literal "@".
// In an IPv6 host, write "%25" for the zone separator and "%20" for a space.
func DialURL(ctx context.Context, rawurl string, ops ...DialOption) (*Conn, error) {
	addr, base, err := parseDialURL(rawurl)
	if err != nil {
		return nil, err
	}
	o, err := applyDialOptions(base, ops)
	if err != nil {
		return nil, err
	}
	if err := checkAddr(addr, &o, "DialURL"); err != nil {
		return nil, err
	}
	return dialWithOptions(ctx, addr, o)
}

// errURLUser is the error for a URL whose user and password do not parse,
// or end before the "@".
var errURLUser = errors.New("redisgo: invalid URL, not shown for its password: escape the user and password " +
	"as url.UserPassword(user, password).String() does, or pass them with WithUsername and WithPassword")

// errURLScheme is the error for a URL without a scheme, as an address is.
var errURLScheme = errors.New(`redisgo: URL without a scheme: a URL begins with "redis://", "rediss://", or "unix://"`)

var errURLDatabase = errors.New("redisgo: invalid database in URL: use a non-negative integer")

func urlParseReason(err error) string {
	var parseErr *url.Error
	if errors.As(err, &parseErr) {
		switch parseErr.Err.(type) {
		case url.InvalidHostError:
			return "invalid character in host name"
		case url.EscapeError:
			return "invalid URL escape"
		}
		switch msg := parseErr.Err.Error(); {
		case strings.HasPrefix(msg, "invalid port "):
			return "invalid port after host"
		case msg == "missing ']' in host", msg == "net/url: invalid control character in URL":
			return msg
		case msg == "invalid IP-literal", strings.HasPrefix(msg, "invalid host: "):
			return "invalid IPv6 host"
		}
	}
	return "check the URL syntax and percent escapes"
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
		return "", dialOptions{}, errors.New("redisgo: invalid URL: " + urlParseReason(err))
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
			return "", dialOptions{}, errors.New(`redisgo: an IPv6 host in a URL goes in brackets, as in "redis://[::1]:6379"`)
		}
		host := u.Hostname()
		if host == "" {
			return "", dialOptions{}, errors.New("redisgo: missing host in URL")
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
			return "", dialOptions{}, errors.New(`redisgo: a unix URL has no host: write the path of the socket after "unix://", as in "unix:///run/redis.sock"`)
		}
		if u.Path == "" {
			return "", dialOptions{}, errors.New("redisgo: missing socket path in URL")
		}
		o.network = "unix"
		addr = u.Path
	case "":
		return "", dialOptions{}, errURLScheme
	default:
		return "", dialOptions{}, errors.New(`redisgo: unsupported URL scheme: a URL begins with "redis://", "rediss://", or "unix://"`)
	}
	if strings.Contains(rawurl, "#") {
		// What follows it would be left out, and so would it: the end of
		// a path, or of a database.
		return "", dialOptions{}, errors.New(`redisgo: "#" in URL, which no part of it follows: write "%23" for one in a path, a user, or a password`)
	}
	if u.User != nil {
		o.username = u.User.Username()
		if pw, ok := u.User.Password(); ok {
			o.password = pw
		}
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", dialOptions{}, errors.New("redisgo: invalid query in URL")
	}
	for k, vals := range q {
		if k != "db" {
			return "", dialOptions{}, errors.New("redisgo: unsupported URL query parameter: a URL takes db alone, and options set the rest")
		}
		if len(vals) > 1 {
			return "", dialOptions{}, errors.New("redisgo: duplicate db query parameter in URL")
		}
	}
	if q.Has("db") {
		if u.Scheme != "unix" && u.Path != "" && u.Path != "/" {
			return "", dialOptions{}, errors.New("redisgo: database specified in both path and query")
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
	if addr == "" {
		return nil, errors.New("redisgo: empty address")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if o.network == "" {
		o.network = "tcp"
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
	return dialConn(ctx, addr, o)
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
			return nil, errors.New("redisgo: net dialer returned nil conn")
		}
		if o.tlsConfig != nil {
			cfg := o.tlsConfig.Clone()
			if cfg.ServerName == "" {
				cfg.ServerName, _, _ = net.SplitHostPort(addr)
			}
			tc := tls.Client(nc, cfg)
			if err := tc.HandshakeContext(ctx); err != nil {
				nc.Close()
				return nil, err
			}
			nc = tc
		}
	case o.tlsConfig != nil:
		td := tls.Dialer{Config: o.tlsConfig}
		nc, err = td.DialContext(ctx, o.network, addr)
	default:
		var d net.Dialer
		nc, err = d.DialContext(ctx, o.network, addr)
	}
	if err != nil {
		return nil, err
	}
	return initConn(ctx, nc, o)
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
	c.setLimit(deadline)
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
		err = context.DeadlineExceeded
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	c.setLimit(time.Time{})
	c.conn = nc
	return c, nil
}

func (c *Conn) handshake(o dialOptions) error {
	var commands [3]string
	count := 0
	send := func(cmd string, args ...any) error {
		commands[count] = cmd
		count++
		return c.send(cmd, args, sendAny)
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
			case ReplyNil:
				err = ErrNil
			default:
				err = typeMismatch(cmd + " handshake: expected +OK, got " + replyNoun[reply.t])
			}
		}
		c.done()
		if err != nil {
			return err
		}
	}
	return nil
}
