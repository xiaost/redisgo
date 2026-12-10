package redisgo

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Dial connects to Redis at addr and runs any configured handshake commands
// (AUTH, SELECT, CLIENT SETNAME) pipelined in a single round-trip.
func Dial(ctx context.Context, addr string, ops ...DialOption) (*Conn, error) {
	o, err := applyDialOptions(defaultDialOptions, ops)
	if err != nil {
		return nil, err
	}
	return dialWithOptions(ctx, addr, o)
}

// DialURL parses a Redis URL and connects to it. Explicit ops override
// settings parsed from the URL. "rediss" enables TLS:
//
//	redis://[user[:password]@]host[:port][/db]
//	rediss://[user[:password]@]host[:port][/db]
//	unix://[user[:password]@]/path/to/redis.sock[?db=N]
func DialURL(ctx context.Context, rawurl string, ops ...DialOption) (*Conn, error) {
	addr, base, err := parseDialURL(rawurl)
	if err != nil {
		return nil, err
	}
	o, err := applyDialOptions(base, ops)
	if err != nil {
		return nil, err
	}
	return dialWithOptions(ctx, addr, o)
}

func parseDialURL(rawurl string) (string, dialOptions, error) {
	u, err := url.Parse(rawurl)
	if err != nil {
		return "", dialOptions{}, err
	}
	o := defaultDialOptions
	var addr string
	switch u.Scheme {
	case "redis", "rediss":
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
				return "", dialOptions{}, fmt.Errorf("redisgo: invalid database %q in URL", p)
			}
			o.db = db
		}
	case "unix":
		if u.Path == "" {
			return "", dialOptions{}, errors.New("redisgo: missing socket path in URL")
		}
		o.network = "unix"
		addr = u.Path
	default:
		return "", dialOptions{}, fmt.Errorf("redisgo: unsupported URL scheme %q", u.Scheme)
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
			return "", dialOptions{}, fmt.Errorf("redisgo: unsupported URL query parameter %q", k)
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
			return "", dialOptions{}, fmt.Errorf("redisgo: invalid database %q in URL", rawDB)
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
	if o.network == "" {
		o.network = "tcp"
	}
	if o.dialTimeout > 0 {
		o.deadline = time.Now().Add(o.dialTimeout)
	}
	var (
		nc  net.Conn
		err error
	)
	if o.netDialer != nil || o.tlsConfig != nil {
		dialCtx := ctx
		if o.dialTimeout > 0 {
			if d, ok := ctx.Deadline(); !ok || time.Until(d) > o.dialTimeout {
				var cancel context.CancelFunc
				dialCtx, cancel = context.WithTimeout(ctx, o.dialTimeout)
				defer cancel()
			}
		}
		if o.netDialer != nil {
			nc, err = o.netDialer(dialCtx, o.network, addr)
			if err != nil {
				return nil, err
			}
			if nc == nil {
				return nil, errors.New("redisgo: net dialer returned nil conn")
			}
			if o.tlsConfig != nil {
				cfg := o.tlsConfig.Clone()
				if cfg.ServerName == "" && !cfg.InsecureSkipVerify {
					if host, _, splitErr := net.SplitHostPort(addr); splitErr == nil {
						cfg.ServerName = host
					}
				}
				tc := tls.Client(nc, cfg)
				if err := tc.HandshakeContext(dialCtx); err != nil {
					nc.Close()
					return nil, err
				}
				nc = tc
			}
		} else {
			td := tls.Dialer{NetDialer: &net.Dialer{Timeout: o.dialTimeout}, Config: o.tlsConfig}
			nc, err = td.DialContext(dialCtx, o.network, addr)
		}
	} else {
		var d net.Dialer
		d.Timeout = o.dialTimeout
		nc, err = d.DialContext(ctx, o.network, addr)
	}
	if err != nil {
		return nil, err
	}
	return initConn(ctx, nc, o)
}

func initConn(ctx context.Context, nc net.Conn, o dialOptions) (*Conn, error) {
	c := newConn(nc, o.conn)
	if err := ctx.Err(); err != nil {
		c.Close()
		return nil, err
	}
	needAuth := o.username != "" || o.password != ""
	needDB := o.db != 0
	needName := o.clientName != ""
	if !needAuth && !needDB && !needName {
		return c, nil
	}
	var limit time.Time
	var byCtx bool
	if d, ok := ctx.Deadline(); ok {
		limit = d
		byCtx = true
	}
	if o.dialTimeout > 0 {
		dl := o.deadline // the handshake gets what connecting left
		if dl.IsZero() {
			dl = time.Now().Add(o.dialTimeout)
		}
		if !byCtx || dl.Before(limit) {
			limit = dl
			byCtx = false
		}
	}
	if !limit.IsZero() {
		c.setLimit(limit)
	}
	count := 0
	var err error
	if needAuth {
		count++
		if o.username != "" {
			err = c.send("AUTH", []any{o.username, o.password}, sendAny)
		} else {
			err = c.send("AUTH", []any{o.password}, sendAny)
		}
	}
	if err == nil && needDB {
		count++
		err = c.send("SELECT", []any{o.db}, sendAny)
	}
	if err == nil && needName {
		count++
		err = c.send("CLIENT", []any{"SETNAME", o.clientName}, sendAny)
	}
	if err == nil {
		for range count {
			r, rerr := c.recvScratch()
			if rerr != nil {
				err = rerr
				break
			}
			err = r.Err()
			c.done()
			if err != nil {
				break
			}
		}
	}
	if err != nil {
		if byCtx && c.br.hasLimit && c.Err() != nil && c.timedOutByLimit(err) {
			err = context.DeadlineExceeded
		}
		c.setLimit(time.Time{})
		c.Close()
		return nil, err
	}
	c.setLimit(time.Time{})
	return c, nil
}
