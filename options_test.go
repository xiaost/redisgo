package redisgo

import (
	"context"
	"crypto/tls"
	"errors"
	"go/ast"
	"math"
	"net"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestOptionDefaults checks every exported WithX comment against its default
// value in defaultConnOptions, defaultDialOptions, defaultClientOptions, and
// scanSpecOf.
func TestOptionDefaults(t *testing.T) {
	funcs := map[string]any{
		"WithReadBuffer": WithReadBuffer, "WithWriteBuffer": WithWriteBuffer,
		"WithReadTimeout": WithReadTimeout, "WithWriteTimeout": WithWriteTimeout,
		"WithNetwork": WithNetwork, "WithDialTimeout": WithDialTimeout,
		"WithUsername": WithUsername, "WithPassword": WithPassword,
		"WithDB": WithDB, "WithClientName": WithClientName,
		"WithTLSConfig": WithTLSConfig, "WithNetDialer": WithNetDialer,
		"WithDialer": WithDialer, "WithMaxIdle": WithMaxIdle,
		"WithMaxActive": WithMaxActive, "WithMaxIdleTime": WithMaxIdleTime,
		"WithMaxConnTime": WithMaxConnTime, "WithHealthCheck": WithHealthCheck,
		"WithMatch": WithMatch, "WithCount": WithCount, "WithType": WithType,
	}
	builtin := map[string]string{
		"WithNetDialer": "a net.Dialer",
		"WithDialer":    "a Dial of the address of Open",
	}

	docs := withFuncDocs(t)
	for name := range funcs {
		if _, ok := docs[name]; !ok {
			t.Errorf("%s: no exported function of that name", name)
		}
	}
	for name, doc := range docs {
		fn, ok := funcs[name]
		if !ok {
			t.Errorf("%s: not covered in TestOptionDefaults", name)
			continue
		}
		stated, ok := statedDefault(doc)
		if !ok {
			t.Errorf("%s: no single stated default in %q", name, doc)
			continue
		}
		levels := optionLevels(t, name, fn)
		if len(levels) == 0 {
			t.Errorf("%s: returns no option of a known kind", name)
		}
		for _, lv := range levels {
			path, leaf, ok := changedLeaf(reflect.ValueOf(lv.before), reflect.ValueOf(lv.after), "")
			if !ok {
				t.Errorf("%s at %s: cannot tell the one field set", name, lv.level)
				continue
			}
			if phrase, ok := builtin[name]; ok {
				if stated != phrase || leaf.Kind() != reflect.Func {
					t.Errorf("%s at %s: stated %q, want %q func", name, lv.level, stated, phrase)
				} else if !leaf.IsNil() {
					t.Errorf("%s at %s: %s not nil", name, lv.level, path)
				}
				continue
			}
			if msg := matchDefault(stated, leaf); msg != "" {
				t.Errorf("%s at %s: stated %q, %s is %s", name, lv.level, stated, path, msg)
			}
		}
	}
}

func withFuncDocs(t *testing.T) map[string]string {
	t.Helper()
	docs := map[string]string{}
	for _, f := range loadSource(t).files {
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.IsExported() && strings.HasPrefix(fd.Name.Name, "With") {
				docs[fd.Name.Name] = strings.Join(strings.Fields(fd.Doc.Text()), " ")
			}
		}
	}
	if len(docs) == 0 {
		t.Fatal("no exported WithX function found")
	}
	return docs
}

var defaultForms = []*regexp.Regexp{
	regexp.MustCompile(`\(default ([^,;:)]+)`),
	regexp.MustCompile(`\b(Zero) \(default\)`),
	regexp.MustCompile(`The default, and [^,]+, is (none)\b`),
}

func statedDefault(doc string) (string, bool) {
	var found []string
	for _, re := range defaultForms {
		for _, m := range re.FindAllStringSubmatch(doc, -1) {
			found = append(found, m[1])
		}
	}
	if len(found) != 1 {
		return "", false
	}
	if found[0] == "Zero" {
		return "0", true
	}
	return found[0], true
}

type optionLevel struct {
	level         string
	before, after any
}

func optionLevels(t *testing.T, name string, fn any) []optionLevel {
	t.Helper()
	fv := reflect.ValueOf(fn)
	if fv.Type().NumIn() != 1 || fv.Type().NumOut() != 1 {
		t.Fatalf("%s: signature %s", name, fv.Type())
	}
	in := fv.Type().In(0)
	arg := reflect.New(in).Elem()
	switch in.Kind() {
	case reflect.Int, reflect.Int64:
		arg.SetInt(7)
	case reflect.String:
		arg.SetString("sample")
	case reflect.Pointer:
		arg = reflect.New(in.Elem())
	case reflect.Func:
		arg = argFor(in)
	default:
		t.Fatalf("%s: unsupported arg %s", name, in)
	}
	opt := fv.Call([]reflect.Value{arg})[0].Interface()
	outT, valT := fv.Type().Out(0), reflect.TypeOf(opt)
	for _, iface := range []reflect.Type{
		reflect.TypeFor[ConnOption](), reflect.TypeFor[DialOption](), reflect.TypeFor[Option](),
		reflect.TypeFor[ScanOption](), reflect.TypeFor[ScanKeysOption](),
	} {
		if valT.Implements(iface) != outT.Implements(iface) {
			t.Errorf("%s returns %s (%s): implements %s = %v, want %v", name, outT, valT, iface, valT.Implements(iface), outT.Implements(iface))
		}
	}

	var levels []optionLevel
	if o, ok := opt.(ConnOption); ok {
		b, err := applyConnOptions(defaultConnOptions, nil)
		if err != nil {
			t.Fatal(err)
		}
		a := b
		o.applyConn(&a)
		levels = append(levels, optionLevel{"NewConn", b, a})
	}
	if o, ok := opt.(DialOption); ok {
		b, err := applyDialOptions(defaultDialOptions, nil)
		if err != nil {
			t.Fatal(err)
		}
		a := b
		o.applyDial(&a)
		levels = append(levels, optionLevel{"Dial", b, a})
	}
	if o, ok := opt.(Option); ok {
		b, err := applyClientOptions(defaultClientOptions, nil)
		if err != nil {
			t.Fatal(err)
		}
		a := b
		o.applyClient(&a)
		levels = append(levels, optionLevel{"Open", b, a})
	}
	if o, ok := opt.(ScanKeysOption); ok {
		b := scanSpecOf[ScanKeysOption](nil)
		a := scanSpecOf([]ScanKeysOption{o})
		levels = append(levels, optionLevel{"ScanKeys", b, a})
	}
	return levels
}

func changedLeaf(before, after reflect.Value, path string) (string, reflect.Value, bool) {
	if before.Kind() == reflect.Struct {
		var found string
		var leaf reflect.Value
		var n int
		var ambiguous bool
		for i := range before.NumField() {
			p := before.Type().Field(i).Name
			if path != "" {
				p = path + "." + p
			}
			if !differs(before.Field(i), after.Field(i)) {
				continue
			}
			fp, fl, ok := changedLeaf(before.Field(i), after.Field(i), p)
			if !ok {
				ambiguous = true
			}
			found, leaf, n = fp, fl, n+1
		}
		if n != 1 || ambiguous {
			return "", reflect.Value{}, false
		}
		return found, leaf, true
	}
	return path, before, differs(before, after)
}

// differs reports whether a and b, of one type, differ, reading unexported
// fields as reflect allows.
func differs(a, b reflect.Value) bool {
	switch a.Kind() {
	case reflect.Struct:
		for i := range a.NumField() {
			if differs(a.Field(i), b.Field(i)) {
				return true
			}
		}
		return false
	case reflect.Array:
		for i := range a.Len() {
			if differs(a.Index(i), b.Index(i)) {
				return true
			}
		}
		return false
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return a.Int() != b.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return a.Uint() != b.Uint()
	case reflect.String:
		return a.String() != b.String()
	case reflect.Bool:
		return a.Bool() != b.Bool()
	case reflect.Pointer, reflect.Func, reflect.Map, reflect.Chan, reflect.Slice, reflect.UnsafePointer:
		return a.IsNil() != b.IsNil() || !a.IsNil() && a.Pointer() != b.Pointer()
	case reflect.Interface:
		if a.IsNil() || b.IsNil() {
			return a.IsNil() != b.IsNil()
		}
		return a.Elem().Type() != b.Elem().Type() || differs(a.Elem(), b.Elem())
	}
	return true
}

func matchDefault(stated string, leaf reflect.Value) string {
	if stated == "none" {
		if leaf.IsZero() {
			return ""
		}
		return "not zero"
	}
	switch {
	case leaf.Type() == reflect.TypeFor[time.Duration]():
		want, err := time.ParseDuration(stated)
		if err != nil {
			return "a time.Duration, which the stated default is not"
		}
		if got := time.Duration(leaf.Int()); got != want {
			return got.String()
		}
	case leaf.CanInt():
		want, err := strconv.ParseInt(stated, 10, 64)
		if err != nil {
			return "an integer, which the stated default is not"
		}
		if got := leaf.Int(); got != want {
			return strconv.FormatInt(got, 10)
		}
	case leaf.Kind() == reflect.String:
		want, err := strconv.Unquote(stated)
		if err != nil {
			return "a string, which the stated default is not quoted as"
		}
		if got := leaf.String(); got != want {
			return strconv.Quote(got)
		}
	default:
		return "a " + leaf.Type().String() + ", which the test cannot compare with it"
	}
	return ""
}

// Each pass and use hint of Open, OpenURL, Dial, DialURL, and NewConn leads
// out of its refusal to an accepted call.
func TestHintsOfOpenAndDialCanBeFollowed(t *testing.T) {
	ctx := context.Background()
	pipe := WithNetDialer(func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		server.Close()
		return client, nil
	})
	dialer := WithDialer(func(context.Context) (*Conn, error) { return nil, errors.New("not dialed") })
	open := func(fn func(string, ...Option) (*Client, error), addr string, ops ...Option) func() error {
		return func() error {
			cli, err := fn(addr, ops...)
			if err == nil {
				cli.Close()
			}
			return err
		}
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	dial := func(fn func(context.Context, string, ...DialOption) (*Conn, error), dctx context.Context, addr string, ops ...DialOption) func() error {
		return func() error {
			if dctx == ctx {
				ops = append(ops, pipe)
			}
			c, err := fn(dctx, addr, ops...)
			if err == nil {
				c.Close()
			}
			return err
		}
	}
	newConn := func(nc net.Conn, ops ...ConnOption) func() error {
		return func() error { _, err := NewConn(nc, ops...); return err }
	}
	const addr = "localhost:6379"
	for _, tc := range []struct {
		name, hint string
		calls      []func() error
	}{
		{"read buffer", "pass 100", []func() error{open(Open, addr, WithReadBuffer(50)), open(Open, addr, WithReadBuffer(100))}},
		{"read buffer Conn", "pass 100", []func() error{newConn(&FakeConn{}, WithReadBuffer(50)), newConn(&FakeConn{}, WithReadBuffer(100))}},
		{"network tcp", `pass "tcp" or "unix"`, []func() error{open(Open, addr, WithNetwork("udp")), open(Open, addr, WithNetwork("tcp"))}},
		{"network unix", `pass "tcp" or "unix"`, []func() error{dial(Dial, ended, "/run/redis.sock", WithNetwork("udp")), dial(Dial, ctx, "/run/redis.sock", WithNetwork("unix"))}},
		{"TLS", "pass &tls.Config{}", []func() error{dial(DialURL, ended, "redis://"+addr, WithTLSConfig(nil)), dial(DialURL, ctx, "redis://"+addr, WithTLSConfig(&tls.Config{}))}},
		{"idle", "pass 65536", []func() error{open(Open, addr, WithMaxIdle(70000)), open(Open, addr, WithMaxIdle(65536))}},
		{"dialer addr", `pass ""`, []func() error{open(Open, addr, dialer), open(Open, "", dialer)}},
		{"dialer URL", "use Open", []func() error{open(OpenURL, "redis://"+addr, dialer), open(Open, "redis://"+addr, dialer), open(Open, "", dialer)}},
		{"URL to Open", "use OpenURL", []func() error{open(Open, "redis://"+addr+"/1"), open(OpenURL, "redis://"+addr+"/1")}},
		{"URL to Dial", "use DialURL", []func() error{dial(Dial, ended, "rediss://"+addr), dial(DialURL, ctx, "rediss://"+addr)}},
		{"unix: to Open", "use OpenURL", []func() error{open(Open, "unix:/run/redis.sock"), open(OpenURL, "unix:/run/redis.sock")}},
		{"unix: to Dial", "use DialURL", []func() error{dial(Dial, ended, "unix:/run/redis.sock"), dial(DialURL, ctx, "unix:/run/redis.sock")}},
		{"path", "use WithNetwork", []func() error{open(Open, "/run/redis.sock"), open(Open, "/run/redis.sock", WithNetwork("unix"))}},
		{"path with @", "use WithNetwork or WithUsername or WithPassword", []func() error{dial(Dial, ended, "/run/redis@1.sock"), dial(Dial, ctx, "/run/redis@1.sock", WithNetwork("unix"))}},
		{"user in addr", "use WithUsername or WithPassword", []func() error{open(Open, "user:secret@"+addr), open(Open, addr, WithUsername("user"), WithPassword("secret"))}},
		{"user in URL", "use WithUsername or WithPassword", []func() error{dial(DialURL, ended, "redis://user:se?cret@"+addr), dial(DialURL, ctx, "redis://"+addr, WithUsername("user"), WithPassword("se?cret"))}},
		{"database", "use WithDB", []func() error{open(OpenURL, "redis://"+addr+"/one"), open(OpenURL, "redis://"+addr, WithDB(1))}},
		{"query", "use WithDB", []func() error{dial(DialURL, ended, "redis://"+addr+"?db=%zz"), dial(DialURL, ctx, "redis://"+addr, WithDB(1))}},
		{"addr db Open", "use WithDB or OpenURL", []func() error{open(Open, addr+"/1"), open(Open, addr, WithDB(1))}},
		{"addr db Dial", "use WithDB or DialURL", []func() error{dial(Dial, ended, addr+"?db=2"), dial(Dial, ctx, addr, WithDB(2))}},
		{"nil net.Conn", "use Dial", []func() error{newConn(nil), dial(Dial, ctx, addr)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.calls[0](); !errors.Is(err, ErrInvalidArgument) || !strings.HasSuffix(err.Error(), ": "+tc.hint) {
				t.Fatalf("got %v, want hint %q", err, tc.hint)
			}
			for i, call := range tc.calls[1:] {
				err := call()
				if i < len(tc.calls)-2 {
					msg := err.Error()
					hint := msg[strings.LastIndex(msg, ": ")+2:]
					if !errors.Is(err, ErrInvalidArgument) || !strings.HasPrefix(hint, "pass ") && !strings.HasPrefix(hint, "use ") {
						t.Fatalf("step %d: got %v", i+1, err)
					}
				} else if errors.Is(err, ErrInvalidArgument) {
					t.Fatalf("hinted call failed: %v", err)
				}
			}
		})
	}
}

func TestOptionValidation(t *testing.T) {
	ctx := context.Background()
	open := func(ops ...Option) *Client {
		t.Helper()
		cli, err := Open("localhost:6379", ops...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cli.Close() })
		return cli
	}

	for name, tc := range map[string]struct {
		zero Option
		off  func(*Client) bool
		neg  Option
	}{
		"WithReadTimeout":  {WithReadTimeout(0), func(c *Client) bool { return c.dialOpts.conn.rtimeout == 0 }, WithReadTimeout(-1)},
		"WithWriteTimeout": {WithWriteTimeout(0), func(c *Client) bool { return c.dialOpts.conn.wtimeout == 0 }, WithWriteTimeout(-1)},
		"WithDialTimeout":  {WithDialTimeout(0), func(c *Client) bool { return c.dialOpts.dialTimeout == 0 }, WithDialTimeout(-1)},
		"WithDB":           {WithDB(0), func(c *Client) bool { return c.dialOpts.db == 0 }, WithDB(-1)},
		"WithMaxIdle":      {WithMaxIdle(0), func(c *Client) bool { return cap(c.ch) == 0 }, WithMaxIdle(-1)},
		"WithMaxActive":    {WithMaxActive(0), func(c *Client) bool { return cap(c.slots) == 0 }, WithMaxActive(-1)},
		"WithMaxIdleTime":  {WithMaxIdleTime(0), func(c *Client) bool { return c.maxIdleTime == 0 }, WithMaxIdleTime(-1)},
		"WithMaxConnTime":  {WithMaxConnTime(0), func(c *Client) bool { return c.maxConnTime == 0 }, WithMaxConnTime(-1)},
		"WithHealthCheck":  {WithHealthCheck(0), func(c *Client) bool { return c.healthCheck == 0 }, WithHealthCheck(-1)},
		"WithUsername":     {WithUsername(""), func(c *Client) bool { return c.dialOpts.username == "" }, nil},
		"WithPassword":     {WithPassword(""), func(c *Client) bool { return c.dialOpts.password == "" }, nil},
		"WithClientName":   {WithClientName(""), func(c *Client) bool { return c.dialOpts.clientName == "" }, nil},
	} {
		if !tc.off(open(tc.zero)) {
			t.Errorf("%s: zero does not turn it off", name)
		}
		if tc.neg != nil {
			want := "redisgo: invalid argument: negative " + name + ": leave it out"
			if cli, err := Open("localhost:6379", tc.neg); err == nil || err.Error() != want || cli != nil {
				t.Errorf("%s: got %v, want %q", name, err, want)
			}
		}
	}

	for want, op := range map[string]Option{
		"WithReadBuffer of 0 bytes or less: leave it out": WithReadBuffer(0),
		"WithReadBuffer under " + strconv.Itoa(minReadBufferSize) + " bytes, the least that a connection reads with: pass " + strconv.Itoa(minReadBufferSize): WithReadBuffer(minReadBufferSize - 1),
		"WithReadBuffer over 512MB, which no reply of Redis is: leave it out":                                                                                 WithReadBuffer(math.MaxInt),
		"WithWriteBuffer of 0 bytes or less: leave it out":                                                                                                    WithWriteBuffer(0),
		"WithWriteBuffer over 512MB, which no argument of Redis is: leave it out":                                                                             WithWriteBuffer(maxLen + 1),
		"WithMaxIdle over 65536, the most that a pool keeps: pass 65536":                                                                                      WithMaxIdle(maxIdleConns + 1),
		"empty WithNetwork: leave it out":                                                                                                                     WithNetwork(""),
		`WithNetwork other than tcp, tcp4, tcp6, or unix: pass "tcp" or "unix"`:                                                                               WithNetwork("udp"),
		"WithNetDialer(nil): leave it out":                                                                                                                    WithNetDialer(nil),
		"WithDialer(nil): leave it out":                                                                                                                       WithDialer(nil),
		"nil option: leave it out":                                                                                                                            nil,
		"WithTLSConfig(nil), which may mean TLS with the defaults or none; for none, leave the option out: pass &tls.Config{}":                                WithTLSConfig(nil),
	} {
		if cli, err := Open("localhost:6379", op); err == nil || err.Error() != "redisgo: invalid argument: "+want || cli != nil {
			t.Errorf("Open: got %v, want %q", err, want)
		}
	}
	for _, ops := range [][]Option{
		{WithMaxIdle(math.MaxInt), WithMaxActive(maxIdleConns + 1)},
		{WithMaxIdle(100000), WithMaxActive(10)},
		{WithMaxIdle(math.MaxInt), WithMaxActive(8)},
	} {
		if cli, err := Open("localhost:6379", ops...); err == nil || !strings.HasPrefix(err.Error(), "redisgo: invalid argument: WithMaxIdle over 65536") || cli != nil {
			t.Errorf("MaxIdle>65536 (%v): got %v", ops, err)
		}
	}

	var co ConnOption = WithReadTimeout(12 * time.Second)
	var do DialOption = WithPassword("pw")
	if cli := open(co, do, WithMaxIdle(50), WithMaxActive(10)); cap(cli.ch) != 10 || cli.dialOpts.conn.rtimeout != 12*time.Second || cli.dialOpts.password != "pw" {
		t.Errorf("clamped: maxIdle=%d", cap(cli.ch))
	}
	for _, ops := range [][]Option{
		{WithReadBuffer(minReadBufferSize), WithWriteBuffer(1)},
		{WithReadBuffer(maxLen), WithWriteBuffer(maxLen)},
		{WithMaxIdle(maxIdleConns)}, {WithMaxIdle(maxIdleConns), WithMaxActive(8)}, {WithMaxActive(math.MaxInt)},
		{WithNetwork("tcp")}, {WithNetwork("tcp4")}, {WithNetwork("tcp6")}, {WithNetwork("unix")},
	} {
		_ = open(ops...)
	}

	zp := openFakeClient(t, "+OK\r\n", WithMaxIdle(0), WithMaxActive(0))
	if err := zp.WithConn(ctx, func(*Conn) error {
		return zp.WithConn(ctx, func(*Conn) error { return zp.Exec(ctx, Cmd("SET", "k", "v")) })
	}); err != nil || zp.Stats().Dials != 3 || zp.Stats().Idle != 0 || zp.Stats().Open != 0 {
		t.Fatalf("MaxIdle=0 MaxActive=0: %v %+v", err, zp.Stats())
	}

	if cli := open(WithReadTimeout(time.Second), WithReadTimeout(2*time.Second)); cli.dialOpts.conn.rtimeout != 2*time.Second {
		t.Errorf("last option: got %v", cli.dialOpts.conn.rtimeout)
	}
	if cli := open(WithTLSConfig(nil), WithTLSConfig(&tls.Config{})); cli.dialOpts.tlsConfig == nil {
		t.Error("WithTLSConfig last failed")
	}
	if cli, err := Open("localhost:6379", WithTLSConfig(&tls.Config{}), WithTLSConfig(nil)); err == nil || cli != nil {
		t.Errorf("WithTLSConfig(nil) last: %v", err)
	}
	urlCli, err := OpenURL("redis://user:pw@localhost:6379/1", WithDB(2), WithPassword("other"))
	if err != nil {
		t.Fatal(err)
	}
	defer urlCli.Close()
	if o := urlCli.dialOpts; o.db != 2 || o.password != "other" || o.username != "user" {
		t.Errorf("URL override: db=%d user=%q", o.db, o.username)
	}

	const wantNilOpt = "redisgo: invalid argument: nil option: leave it out"
	for name, err := range map[string]error{
		"NewConn nil":     func() error { _, e := NewConn(&FakeConn{}, WithReadTimeout(time.Second), nil); return e }(),
		"Dial nil":        func() error { _, e := Dial(ctx, "localhost:6379", WithReadTimeout(time.Second), nil); return e }(),
		"DialURL nil":     func() error { _, e := DialURL(ctx, "redis://localhost:6379", nil); return e }(),
		"OpenURL nil":     func() error { _, e := OpenURL("redis://localhost:6379", WithMaxIdle(1), nil); return e }(),
		"Client.Dial nil": func() error { _, e := zp.Dial(ctx, nil); return e }(),
	} {
		if err == nil || err.Error() != wantNilOpt || !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	if zp.Stats().Dials != 3 {
		t.Fatalf("Client.Dial dialed on nil option: %+v", zp.Stats())
	}
	for name, err := range map[string]error{
		"NewConn rbuf":     func() error { _, e := NewConn(&FakeConn{}, WithReadBuffer(math.MaxInt)); return e }(),
		"NewConn wbuf":     func() error { _, e := NewConn(&FakeConn{}, WithWriteBuffer(0)); return e }(),
		"Dial wbuf":        func() error { _, e := Dial(ctx, "localhost:6379", WithWriteBuffer(math.MaxInt)); return e }(),
		"Client.Dial rbuf": func() error { _, e := open().Dial(ctx, WithReadBuffer(math.MaxInt)); return e }(),
		"OpenURL TLS(nil)": func() error { _, e := OpenURL("rediss://localhost:6379", WithTLSConfig(nil)); return e }(),
		"Dial TLS(nil)":    func() error { _, e := Dial(ctx, "localhost:6379", WithTLSConfig(nil)); return e }(),
		"DialURL TLS(nil)": func() error { _, e := DialURL(ctx, "rediss://localhost:6379", WithTLSConfig(nil)); return e }(),
		"OpenURL net(nil)": func() error { _, e := OpenURL("redis://cache", WithNetDialer(nil)); return e }(),
		"Dial net(nil)":    func() error { _, e := Dial(ctx, "cache:6379", WithNetDialer(nil)); return e }(),
	} {
		if !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	if conn, err := Dial(ctx, "cache:6379", WithNetDialer(nil), netDialConn(&scriptedConn{})); err != nil {
		t.Fatalf("final net dialer: %v", err)
	} else {
		conn.Close()
	}

	called := errors.New("custom dialer called")
	validDialer := WithDialer(func(context.Context) (*Conn, error) { return nil, called })
	for name, tc := range map[string]struct {
		fn   func() (*Client, error)
		want error
	}{
		"addr":       {func() (*Client, error) { return Open("127.0.0.1:6379", validDialer) }, errDialerAddr},
		"DialOption": {func() (*Client, error) { return Open("", validDialer, WithPassword("pw")) }, errDialerOption},
		"ConnOption": {func() (*Client, error) { return Open("", WithReadTimeout(time.Second), validDialer) }, errDialerOption},
		"URL":        {func() (*Client, error) { return OpenURL("redis://127.0.0.1:6379/1", validDialer) }, errDialerURL},
		"nil then v": {func() (*Client, error) { return Open("cache:6379", WithDialer(nil), validDialer) }, errDialerAddr},
		"URL nil v":  {func() (*Client, error) { return OpenURL("redis://cache", WithDialer(nil), validDialer) }, errDialerURL},
		"v then nil": {func() (*Client, error) { return Open("cache:6379", validDialer, WithDialer(nil)) }, ErrInvalidArgument},
	} {
		if c, err := tc.fn(); !errors.Is(err, tc.want) || (tc.want != ErrInvalidArgument && err != tc.want) || c != nil {
			t.Errorf("WithDialer %s: got %v, want %v", name, err, tc.want)
		}
	}
	if _, err := openDialClient(t, nil, WithDialer(nil), validDialer).Dial(ctx); err != called {
		t.Fatalf("final dialer: got %v", err)
	}

	build := func(opts ...ScanKeysOption) ([]any, error) {
		spec := scanSpecOf(opts)
		so, err := spec.options()
		return so.tail[:so.tailLen], err
	}
	for _, tc := range []struct {
		raw  []ScanKeysOption
		want []any
	}{
		{[]ScanKeysOption{WithCount(0), WithMatch(""), WithType("")}, nil},
		{[]ScanKeysOption{WithCount(5), WithCount(0)}, nil},
		{[]ScanKeysOption{WithCount(-1), WithCount(5)}, []any{"COUNT", int64(5)}},
		{[]ScanKeysOption{WithMatch("a*"), WithType("set"), WithMatch("b*"), WithType("")}, []any{"MATCH", "b*"}},
	} {
		if tail, err := build(tc.raw...); err != nil || !slices.Equal(tail, tc.want) {
			t.Errorf("%v: got %v, %v", tc.raw, tail, err)
		}
	}
	for want, opts := range map[string][]ScanKeysOption{
		"negative WithCount: leave it out": {WithCount(5), WithCount(-1)},
		"nil option: leave it out":         {WithMatch("a*"), nil},
	} {
		if _, err := build(opts...); err == nil || err.Error() != "redisgo: invalid argument: "+want {
			t.Errorf("scan bad %v: got %v", opts, err)
		}
	}
}

func TestScanOptionScopes(t *testing.T) {
	connOpt := reflect.TypeFor[ConnOption]()
	dialOpt := reflect.TypeFor[DialOption]()
	clientOpt := reflect.TypeFor[Option]()
	scanOpt := reflect.TypeFor[ScanOption]()
	scanKeysOpt := reflect.TypeFor[ScanKeysOption]()
	if !connOpt.Implements(dialOpt) || !connOpt.Implements(clientOpt) || dialOpt.Implements(connOpt) ||
		!dialOpt.Implements(clientOpt) || clientOpt.Implements(dialOpt) || clientOpt.Implements(connOpt) {
		t.Fatal("ConnOption ⊂ DialOption ⊂ Option broken")
	}
	if !scanOpt.Implements(scanKeysOpt) || scanKeysOpt.Implements(scanOpt) {
		t.Fatal("ScanOption ⊂ ScanKeysOption broken")
	}
	for _, a := range []reflect.Type{connOpt, dialOpt, clientOpt} {
		for _, b := range []reflect.Type{scanOpt, scanKeysOpt} {
			if a.Implements(b) || b.Implements(a) {
				t.Fatalf("option families overlap: %s and %s", a, b)
			}
		}
	}
	var (
		_ ScanOption     = WithMatch("a*")
		_ ScanOption     = WithCount(10)
		_ ScanKeysOption = WithMatch("a*")
		_ ScanKeysOption = WithCount(10)
		_ ScanKeysOption = WithType("set")
	)
	if _, ok := any(WithType("set")).(ScanOption); ok {
		t.Fatal("WithType must not implement ScanOption")
	}
}
