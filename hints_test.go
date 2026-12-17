package redisgo

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"net"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	hintPass         = "pass"
	hintUse          = "use"
	hintLeaveItOut   = "leave it out"
	hintNotSupported = "not supported"
	hintImperative   = "imperative"
)

type hintAlt struct{ form, text string }

func refusalForm(hint string) string {
	switch {
	case strings.HasPrefix(hint, "pass "):
		return hintPass
	case strings.HasPrefix(hint, "use "):
		return hintUse
	case hint == hintLeaveItOut, hint == hintNotSupported:
		return hint
	}
	return hintImperative
}

func refusalAlts(hint string) []hintAlt {
	form := refusalForm(hint)
	if form != hintPass && form != hintUse {
		return []hintAlt{{form, hint}}
	}
	var alts []hintAlt
	for _, part := range strings.Split(hint, " or ") {
		if f := refusalForm(part); f == hintPass || f == hintUse {
			form, part = f, strings.TrimPrefix(part, f+" ")
		}
		alts = append(alts, hintAlt{form, part})
	}
	return alts
}

func refusalPlain(hint string) bool {
	return hint != "" && hint == strings.TrimSpace(hint) && !strings.HasSuffix(hint, ".") && !strings.Contains(hint, "\n")
}

type hint struct {
	form, text, vType string
}

var refusalHints = func() (out []hint) {
	add := func(form string, texts ...string) {
		for _, text := range texts {
			out = append(out, hint{form: form, text: text})
		}
	}
	for text, vType := range map[string]string{
		"pass context.Background()": "context.Context", `pass ""`: "string", "pass &tls.Config{}": "*tls.Config",
		"pass 65536": "int", "pass 100": "int", `pass "tcp" or "unix"`: "string",
		"pass Seconds(time.Duration(v).Truncate(time.Second)) or Seconds(time.Duration(v).Round(time.Second)) or time.Duration(v).Seconds()": "Seconds",
		"pass Milliseconds(time.Duration(v).Truncate(time.Millisecond)) or Milliseconds(time.Duration(v).Round(time.Millisecond))":           "Milliseconds",
	} {
		out = append(out, hint{hintPass, text, vType})
	}
	add(hintUse,
		"use NewScript", "use Dial", "use DialURL", "use OpenURL", "use Open", "use WithDB",
		"use WithDB or OpenURL", "use WithDB or DialURL", "use WithNetwork",
		"use WithNetwork or WithUsername or WithPassword", "use WithUsername or WithPassword", "use Client.Tx or Conn.Tx",
		"use Client.Watch or Conn.Watch", "use Client.Monitor", "use Client.Subscribe or Subscription.Subscribe",
		"use Client.PSubscribe or Subscription.PSubscribe", "use Subscription.Unsubscribe or Subscription.Close",
		"use Subscription.PUnsubscribe or Subscription.Close", "use WithDB or Client.WithConn",
		"use WithPassword or WithUsername or Client.WithConn", "use WithPassword or WithUsername or WithClientName or Client.WithConn",
		"use WithClientName or Client.WithConn", "use Client.WithConn or Client.Pipeline", "use Client.WithConn",
		"use Dial or NewConn",
	)
	add(hintLeaveItOut, "leave it out")
	add(hintNotSupported, "not supported")
	add(hintImperative,
		"give a function", "give Cmd a command name, or use Script.Cmd or Script.CmdSHA", "name the command",
		"give Cmd the command name and each argument separately",
		"give a ctx from context.WithTimeout or context.WithCancel",
		"name the keys to watch", "give a count of 0 or more", "give at least one destination",
		"name at least one",
		"name the channels, or call Subscription.Close to end every subscription",
		"name the patterns, or call Subscription.Close to end every subscription", "point it at a variable",
		"give one destination per queued command, nil to skip one", "end the transaction once, after the last Send",
		"give all the keys to one Watch", "call Watch again for each Tx", "send it outside Pipeline", "send it outside the Tx",
		"send it outside Watch",
		"give a whole-second time.Duration, as Seconds(60*time.Second)",
		"give a whole-millisecond time.Duration, as Milliseconds(60*time.Millisecond)",
		"put its keys and values in a []any, in the order that the command takes them", "flatten it into one []any",
		"return a net.Conn or an error", "return a *Conn or an error", "return a fresh *Conn from Dial or NewConn",
		"return a Conn with nothing buffered from the DialFunc",
		`give its host and port alone, as "localhost:6379"`, "give one host and port, and the settings as options, as WithPassword",
		`put the host in brackets, as "[::1]:6379"`, `give a host and a port, as "localhost:6379"`,
		`begin it with "redis://", "rediss://", or "unix://"`, "write it as url.Parse takes it",
		`put the host in brackets, as "redis://[::1]:6379"`, `give a host, as "redis://localhost:6379"`,
		`write the path of the socket after "unix://", as "unix:///run/redis.sock"`, `write "%23" for a "#" in a path, a user, or a password`,
		"set the others with options", "leave one out",
		"send values of at most 512MB", "split it into smaller commands",
	)
	return out
}()

var dynamicHints = []string{"passFor", "scanFor"}

func TestRefusalHints(t *testing.T) {
	src := loadSource(t)
	var batch [][2]string
	for _, h := range refusalHints {
		for _, alt := range refusalAlts(h.text) {
			if alt.form == hintPass && h.vType != "" {
				batch = append(batch, [2]string{h.vType, alt.text})
			}
		}
	}
	src.precheck(batch)
	seen := map[string]bool{}
	for _, h := range refusalHints {
		if seen[h.text] {
			t.Errorf("hint %q is held twice", h.text)
		}
		seen[h.text] = true
		checkHint(t, src, h)
	}
	used, problems := refusalHintsOf(src)
	for _, p := range problems {
		t.Error(p)
	}
	for text, pos := range used {
		if !seen[text] {
			t.Errorf("%s: hint %q has no entry in refusalHints", pos, text)
		}
	}
	for text := range seen {
		if _, ok := used[text]; !ok {
			t.Errorf("hint %q of refusalHints is made by no refusal", text)
		}
	}
}

func checkHint(t *testing.T, src *source, h hint) {
	t.Helper()
	if got := refusalForm(h.text); got != h.form {
		t.Errorf("hint %q is of the form %q, not %q", h.text, got, h.form)
		return
	}
	if !refusalPlain(h.text) {
		t.Errorf("hint %q is not one plain line", h.text)
	}
	for _, alt := range refusalAlts(h.text) {
		switch alt.form {
		case hintPass:
			if h.vType == "" {
				t.Errorf("pass hint %q has no type for v", h.text)
				return
			}
			if err := src.check(h.vType, alt.text); err != nil {
				t.Errorf("hint %q: %s with v of type %s: %v", h.text, alt.text, h.vType, err)
			}
		case hintUse:
			if !src.resolves(alt.text) {
				t.Errorf("hint %q: %s is no exported name of the package", h.text, alt.text)
			}
		}
	}
}

type cachedImporter struct {
	mu   sync.Mutex
	base types.Importer
	pkgs map[string]*types.Package
}

func (c *cachedImporter) Import(path string) (*types.Package, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if pkg, ok := c.pkgs[path]; ok {
		return pkg, nil
	}
	// Type-check stdlib packages (such as net) from pure Go source without
	// shelling out to `go tool cgo`, which is slow and requires a C toolchain.
	prev := build.Default.CgoEnabled
	build.Default.CgoEnabled = false
	pkg, err := c.base.Import(path)
	build.Default.CgoEnabled = prev
	if err != nil {
		return nil, err
	}
	c.pkgs[path] = pkg
	return pkg, nil
}

type source struct {
	fset         *token.FileSet
	files, types []*ast.File
	pkg          *types.Package
	info         *types.Info
	imp          types.Importer
	mu           sync.Mutex
	cache        map[[2]string]types.Type
}

var (
	sourceOnce sync.Once
	sourceVal  *source
	sourceErr  error
)

func loadSource(t *testing.T) *source {
	t.Helper()
	sourceOnce.Do(func() { sourceVal, sourceErr = parseSource() })
	if sourceErr != nil {
		t.Fatal(sourceErr)
	}
	return sourceVal
}

func parseSource() (*source, error) {
	s := &source{fset: token.NewFileSet()}
	names, err := filepath.Glob("*.go")
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") && name != "hinttypes_test.go" {
			continue
		}
		f, err := parser.ParseFile(s.fset, name, nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		if name == "hinttypes_test.go" {
			s.types = append(s.types, f)
		} else {
			s.files = append(s.files, f)
		}
	}
	s.imp = &cachedImporter{base: importer.ForCompiler(s.fset, "source", nil), pkgs: map[string]*types.Package{}}
	s.cache = map[[2]string]types.Type{}
	s.info = &types.Info{
		Types: map[ast.Expr]types.TypeAndValue{},
		Defs:  map[*ast.Ident]types.Object{},
		Uses:  map[*ast.Ident]types.Object{},
	}
	s.pkg, err = (&types.Config{Importer: s.imp}).Check("github.com/xiaost/redisgo", s.fset, append(slices.Clone(s.files), s.types...), s.info)
	return s, err
}

func (s *source) precheck(items [][2]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var todo [][2]string
	seen := map[[2]string]bool{}
	for _, it := range items {
		if _, ok := s.cache[it]; ok || seen[it] {
			continue
		}
		seen[it] = true
		todo = append(todo, it)
	}
	if len(todo) == 0 {
		return
	}
	var sb strings.Builder
	sb.WriteString(`package redisgo
import ("context"; "crypto/tls"; "encoding/json"; "net"; "strconv"; "strings"; "time")
var (_ = context.Background; _ tls.Config; _ json.Number; _ net.IP; _ = strconv.Itoa; _ strings.Builder; _ time.Duration)
`)
	for i, it := range todo {
		fmt.Fprintf(&sb, "func _() { var v %s; x%d := %s; _ = v; _ = x%d }\n", it[0], i, it[1], i)
	}
	f, err := parser.ParseFile(s.fset, "hintbatch.go", sb.String(), 0)
	if err != nil {
		return
	}
	info := &types.Info{Defs: map[*ast.Ident]types.Object{}}
	var errs []error
	(&types.Config{Importer: s.imp, Error: func(err error) { errs = append(errs, err) }}).
		Check("github.com/xiaost/redisgo", s.fset, append(append(slices.Clone(s.files), s.types...), f), info)
	if len(errs) != 0 {
		return
	}
	for id, obj := range info.Defs {
		if obj == nil || !strings.HasPrefix(id.Name, "x") || s.fset.File(id.Pos()).Name() != "hintbatch.go" {
			continue
		}
		var idx int
		if _, err := fmt.Sscanf(id.Name, "x%d", &idx); err == nil && idx >= 0 && idx < len(todo) {
			s.cache[todo[idx]] = obj.Type()
		}
	}
}

func (s *source) checkExpr(vType, expr string) (types.Type, error) {
	s.mu.Lock()
	if typ, ok := s.cache[[2]string{vType, expr}]; ok {
		s.mu.Unlock()
		return typ, nil
	}
	defer s.mu.Unlock()
	code := `package redisgo
import ("context"; "crypto/tls"; "encoding/json"; "net"; "strconv"; "strings"; "time")
var (_ = context.Background; _ tls.Config; _ json.Number; _ net.IP; _ = strconv.Itoa; _ strings.Builder; _ time.Duration)
func _() { var v ` + vType + `; x := ` + expr + `; _ = v; _ = x }`
	f, err := parser.ParseFile(s.fset, "hint.go", code, 0)
	if err != nil {
		return nil, err
	}
	info := &types.Info{Defs: map[*ast.Ident]types.Object{}}
	var errs []error
	(&types.Config{Importer: s.imp, Error: func(err error) { errs = append(errs, err) }}).
		Check("github.com/xiaost/redisgo", s.fset, append(append(slices.Clone(s.files), s.types...), f), info)
	if len(errs) != 0 {
		return nil, errors.Join(errs...)
	}
	for id, obj := range info.Defs {
		if id.Name == "x" && obj != nil && s.fset.File(id.Pos()).Name() == "hint.go" {
			s.cache[[2]string{vType, expr}] = obj.Type()
			return obj.Type(), nil
		}
	}
	return nil, errors.New("no x")
}

func (s *source) check(vType, expr string) error {
	_, err := s.checkExpr(vType, expr)
	return err
}

func (s *source) resolves(name string) bool {
	typeName, member, ok := strings.Cut(name, ".")
	obj := s.pkg.Scope().Lookup(typeName)
	if obj == nil || !obj.Exported() {
		return false
	}
	if !ok {
		return true
	}
	tn, isType := obj.(*types.TypeName)
	if !isType || !token.IsExported(member) {
		return false
	}
	found, _, _ := types.LookupFieldOrMethod(types.NewPointer(tn.Type()), true, s.pkg, member)
	return found != nil
}

func refusalHintsOf(s *source) (used map[string]token.Position, problems []string) {
	used = map[string]token.Position{}
	scope := s.pkg.Scope()
	refuse := scope.Lookup("refuse").(*types.Func)
	dynamic := map[types.Object]bool{}
	for _, name := range dynamicHints {
		dynamic[scope.Lookup(name)] = true
	}
	invalid, closed, detail := scope.Lookup("ErrInvalidArgument"), scope.Lookup("ErrClosed"), scope.Lookup("detailError")
	makers := map[types.Object]int{refuse: 1}
	type call struct {
		fn   *ast.FuncDecl
		expr *ast.CallExpr
	}
	var calls []call
	for _, f := range s.files {
		for _, decl := range f.Decls {
			fd, _ := decl.(*ast.FuncDecl)
			ast.Inspect(decl, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					calls = append(calls, call{fd, n})
				case *ast.Ident:
					if s.info.Uses[n] == invalid && (fd == nil || s.info.Defs[fd.Name] != refuse) {
						problems = append(problems, fmt.Sprintf("%s: ErrInvalidArgument outside refuse", s.fset.Position(n.Pos())))
					}
				case *ast.CompositeLit:
					if tn, ok := s.info.Types[n].Type.(*types.Named); ok && tn.Obj() == detail &&
						(fd == nil || fd.Name.Name != "refuse" && fd.Name.Name != "typeMismatch") &&
						!slices.ContainsFunc(n.Elts, func(elt ast.Expr) bool {
							if kv, ok := elt.(*ast.KeyValueExpr); ok {
								k, _ := kv.Key.(*ast.Ident)
								v, _ := kv.Value.(*ast.Ident)
								return k != nil && k.Name == "base" && v != nil && s.info.Uses[v] == closed
							}
							return false
						}) {
						problems = append(problems, fmt.Sprintf("%s: detailError made outside refuse and typeMismatch", s.fset.Position(n.Pos())))
					}
				}
				return true
			})
		}
	}
	calleeOf := func(c *ast.CallExpr) types.Object {
		switch fun := c.Fun.(type) {
		case *ast.Ident:
			return s.info.Uses[fun]
		case *ast.SelectorExpr:
			return s.info.Uses[fun.Sel]
		}
		return nil
	}
	for changed := true; changed; {
		changed = false
		for _, c := range calls {
			at, ok := makers[calleeOf(c.expr)]
			if !ok || at >= len(c.expr.Args) {
				continue
			}
			arg, pos := c.expr.Args[at], s.fset.Position(c.expr.Pos())
			if tv := s.info.Types[arg]; tv.Value != nil && tv.Value.Kind() == constant.String {
				used[constant.StringVal(tv.Value)] = pos
				continue
			}
			if inner, ok := arg.(*ast.CallExpr); ok && dynamic[calleeOf(inner)] {
				continue
			}
			if id, ok := arg.(*ast.Ident); ok && c.fn != nil {
				i := 0
				for _, field := range c.fn.Type.Params.List {
					for _, name := range field.Names {
						if s.info.Defs[name] == s.info.Uses[id] {
							if fn := s.info.Defs[c.fn.Name]; makers[fn] == 0 {
								makers[fn], changed = i, true
							}
							goto nextCall
						}
						i++
					}
				}
			}
			problems = append(problems, fmt.Sprintf("%s: the hint of a refusal is no constant, no call of %v, and no parameter", pos, dynamicHints))
		nextCall:
		}
	}
	slices.Sort(problems)
	return used, slices.Compact(problems)
}

type dynHintCase struct {
	val              any
	vType, why, hint string
}

func checkDynHint(t *testing.T, src *source, tc dynHintCase, at string, got error) {
	t.Helper()
	checkHint(t, src, hint{form: refusalForm(tc.hint), text: tc.hint, vType: tc.vType})
	want := "redisgo: invalid argument: " + at + " (" + typeName(tc.val) + "): " + tc.why + ": " + tc.hint
	if !errors.Is(got, ErrInvalidArgument) || got.Error() != want {
		t.Errorf("%T:\n got %v\nwant %s", tc.val, got, want)
	}
}

func TestArgumentHints(t *testing.T) {
	src := loadSource(t)
	ip, ttl := net.ParseIP("192.0.2.1"), time.Minute
	rawMsgHint := "pass []byte(v)"
	if _, ok := any(json.RawMessage(nil)).(interface{ String() string }); ok {
		// Under jsonv2 (Go 1.27+), json.RawMessage aliases jsontext.Value, which implements fmt.Stringer.
		rawMsgHint = "pass []byte(v) or v.String()"
	}
	cases := []dynHintCase{
		{time.Minute, "time.Duration", "no unit", "pass Seconds(v) or Milliseconds(v) or v.Seconds()"},
		{&ttl, "*time.Duration", "no unit", "pass Seconds(*v) or Milliseconds(*v) or (*v).Seconds()"},
		{Seconds(1500 * time.Millisecond), "Seconds", "1.5s is not a whole number of seconds", "pass Seconds(time.Duration(v).Truncate(time.Second)) or Seconds(time.Duration(v).Round(time.Second)) or time.Duration(v).Seconds()"},
		{Seconds(4999871042), "Seconds", "4.999871042s is not a whole number of seconds", "pass Seconds(time.Duration(v).Truncate(time.Second)) or Seconds(time.Duration(v).Round(time.Second)) or time.Duration(v).Seconds()"},
		{Seconds(60), "Seconds", "60ns is not a whole number of seconds (untyped numbers are nanoseconds)", "give a whole-second time.Duration, as Seconds(60*time.Second)"},
		{Milliseconds(4999871042), "Milliseconds", "4.999871042s is not a whole number of milliseconds", "pass Milliseconds(time.Duration(v).Truncate(time.Millisecond)) or Milliseconds(time.Duration(v).Round(time.Millisecond))"},
		{Milliseconds(1500 * time.Microsecond), "Milliseconds", "1.5ms is not a whole number of milliseconds", "pass Milliseconds(time.Duration(v).Truncate(time.Millisecond)) or Milliseconds(time.Duration(v).Round(time.Millisecond))"},
		{Milliseconds(60), "Milliseconds", "60ns is not a whole number of milliseconds (untyped numbers are nanoseconds)", "give a whole-millisecond time.Duration, as Milliseconds(60*time.Millisecond)"},
		{Milliseconds(500 * time.Microsecond), "Milliseconds", "500µs is not a whole number of milliseconds (untyped numbers are nanoseconds)", "give a whole-millisecond time.Duration, as Milliseconds(60*time.Millisecond)"},
		{ip, "net.IP", "text or bytes", "pass v.String() or []byte(v)"},
		{&ip, "*net.IP", "text or bytes", "pass (*v).String() or []byte(*v)"},
		{time.Unix(0, 0), "time.Time", "a Unix time or text", "pass v.Unix() or v.UnixMilli() or v.Format(time.RFC3339Nano)"},
		{testTTL(time.Second), "testTTL", "unsupported type", "pass int64(v)"},
		{testID(1), "testID", "unsupported type", "pass int64(v)"},
		{testStatus("on"), "testStatus", "unsupported type", "pass string(v)"},
		{testRaw("raw"), "testRaw", "unsupported type", "pass []byte(v)"},
		{testLevel(7), "testLevel", "unsupported type", "pass int64(v) or v.String()"},
		{testFlag(true), "testFlag", "unsupported type", "pass bool(v)"},
		{testRatio(0.1), "testRatio", "unsupported type", "pass float32(v)"},
		{testNames{"a"}, "testNames", "unsupported type", "pass []string(v) or v.String()"},
		{time.March, "time.Month", "unsupported type", "pass int64(v) or v.String()"},
		{json.Number("1.50"), "json.Number", "unsupported type", "pass string(v)"},
		{json.RawMessage(`{}`), "json.RawMessage", "unsupported type", rawMsgHint},
		{net.HardwareAddr{1, 2}, "net.HardwareAddr", "unsupported type", "pass []byte(v) or v.String()"},
		{[4]byte{1}, "[4]byte", "unsupported type", "pass v[:]"},
		{errors.New("e"), "error", "unsupported type", "pass v.Error()"},
		{new(strings.Builder), "*strings.Builder", "unsupported type", "pass v.String()"},
		{new(int), "*int", "unsupported type", "pass *v"},
		{new(any), "*any", "unsupported type", "pass *v"},
		{new(Seconds), "*Seconds", "unsupported type", "pass *v"},
		{new(Milliseconds), "*Milliseconds", "unsupported type", "pass *v"},
		{new(*int), "**int", "unsupported type", "pass **v"},
		{new(testID), "*testID", "unsupported type", "pass int64(*v)"},
		{new(testStatus), "*testStatus", "unsupported type", "pass string(*v)"},
		{new(testRaw), "*testRaw", "unsupported type", "pass []byte(*v)"},
		{new([4]byte), "*[4]byte", "unsupported type", "pass v[:]"},
		{new(*[4]byte), "**[4]byte", "unsupported type", "pass (*v)[:]"},
		{new(testLevel), "*testLevel", "unsupported type", "pass v.String()"},
		{new(*testLevel), "**testLevel", "unsupported type", "pass (*v).String()"},
		{new(error), "*error", "unsupported type", "pass (*v).Error()"},
		{Optional[string]{}, "Optional[string]", "unsupported type", "pass v.Value"},
		{Optional[testID]{}, "Optional[testID]", "unsupported type", "pass int64(v.Value)"},
		{Optional[time.Duration]{}, "Optional[time.Duration]", "unsupported type", "pass Seconds(v.Value) or Milliseconds(v.Value) or v.Value.Seconds()"},
		{Optional[*string]{}, "Optional[*string]", "unsupported type", "pass *v.Value"},
		{new(Optional[int64]), "*Optional[int64]", "unsupported type", "pass (*v).Value"},
		{struct{ A int }{}, "", "unsupported type", "encode it as a string or []byte, as json.Marshal does"},
		{Optional[testPoint]{}, "", "unsupported type", "encode it as a string or []byte, as json.Marshal does"},
		{complex(1, 1), "", "unsupported type", "convert it to a string, []byte, or number"},
		{testLoop(new(testLoop)), "", "unsupported type", "convert it to a string, []byte, or number"},
		{[]uint16{1}, "", "unsupported type", "put its elements in a []any"},
		{[2]int{}, "", "unsupported type", "put its elements in a []any"},
		{[]testID{1}, "", "unsupported type", "convert each element to a string, []byte, or number, in a []any"},
		{[]time.Duration{time.Second}, "", "unsupported type", "convert each element to a string, []byte, or number, in a []any"},
		{FieldValue{Field: "f", Value: "v"}, "", "unsupported type", "put Field and Value in a []any, in order"},
		{[]FieldValue{{Field: "f", Value: "v"}}, "", "unsupported type", "put Field and Value in a []any, in order"},
		{ZMember{Member: "m", Score: 1}, "", "unsupported type", "put Score and Member in a []any, in the order that the command takes them"},
		{[]ZMember{{Member: "m", Score: 1}}, "", "unsupported type", "put Score and Member in a []any, in the order that the command takes them"},
		{map[string]string{"k": "v"}, "", "a map has no order", "put its keys and values in a []any, in the order that the command takes them"},
		{new(map[string]int), "", "unsupported type", "put its keys and values in a []any, in the order that the command takes them"},
		{(*int)(nil), "", "nil pointer", "leave it out"},
	}
	var batch [][2]string
	for _, tc := range cases {
		for _, alt := range refusalAlts(tc.hint) {
			if alt.form == hintPass && tc.vType != "" {
				batch = append(batch, [2]string{tc.vType, alt.text})
			}
		}
	}
	src.precheck(batch)
	for _, tc := range cases {
		for at, args := range map[string][]any{"args[1]": {"k", tc.val}, "args[1][1]": {"k", []any{"v", tc.val}}} {
			_, _, err := argsInfo(args)
			checkDynHint(t, src, tc, at, err)
		}
	}
	if _, _, err := argsInfo([]any{"k", nil}); err == nil || err.Error() != "redisgo: invalid argument: args[1] is nil: leave it out" {
		t.Errorf("nil: got %v", err)
	}
}

func TestScanHints(t *testing.T) {
	src := loadSource(t)
	var s string
	cases := []dynHintCase{
		{0, "int", "not a pointer", "pass &v"}, {"", "string", "not a pointer", "pass &v"},
		{Optional[string]{}, "Optional[string]", "not a pointer", "pass &v"}, {[]string{}, "[]string", "not a pointer", "pass &v"},
		{new(int32), "", "unsupported type", "scan into int64 and convert"},
		{new(uint), "", "unsupported type", "scan into uint64 and convert"},
		{new(float32), "", "unsupported type", "scan into float64 and convert"},
		{new(testStatus), "", "unsupported type", "scan into string and convert"},
		{new(testRaw), "", "unsupported type", "scan into []byte and convert"},
		{new(time.Duration), "", "no unit", "scan into int64 and convert"},
		{new(time.Time), "", "a Unix time or text", "scan into int64 or string and convert"},
		{new(net.IP), "", "text or bytes", "scan into string or []byte and convert"},
		{new([]int32), "", "unsupported type", "scan into []int64 and convert"},
		{new([]*string), "", "unsupported type", "scan into []Optional[string] and convert"},
		{new([]Optional[int32]), "", "unsupported type", "scan into []Optional[int64] and convert"},
		{new(*string), "", "unsupported type", "scan into Optional[string] and convert"},
		{new(Optional[int32]), "", "unsupported type", "scan into Optional[int64] and convert"},
		{new(map[string]int), "", "unsupported type", "scan into map[string]int64 and convert"},
		{new(map[string]bool), "", "unsupported type", "scan into a type that Reply.Scan lists and convert"},
		{new(FieldValue), "", "unsupported type", "scan into []FieldValue, or &v.Field, &v.Value"},
		{new(ZMember), "", "unsupported type", "scan into []ZMember, or &v.Member, &v.Score"},
		{int32(0), "", "unsupported type", "scan into int64 and convert"},
		{time.Duration(0), "", "no unit", "scan into int64 and convert"},
		{testPoint{}, "", "unsupported type", "scan into a type that Reply.Scan lists and convert"},
		{ZMember{}, "", "unsupported type", "scan into []ZMember, or &v.Member, &v.Score"},
		{new(testPoint), "", "unsupported type", "scan into a type that Reply.Scan lists and convert"},
		{(*string)(nil), "", "nil pointer", "point it at a variable"},
	}
	var batch [][2]string
	for _, tc := range cases {
		for _, alt := range refusalAlts(tc.hint) {
			if alt.form == hintPass && tc.vType != "" {
				batch = append(batch, [2]string{tc.vType, alt.text})
			}
		}
	}
	src.precheck(batch)
	for _, tc := range cases {
		checkDynHint(t, src, tc, "dest[1]", checkDest([]any{&s, tc.val}))
		for _, alt := range refusalAlts(tc.hint) {
			if alt.form != hintPass {
				continue
			}
			typ, err := src.checkExpr(tc.vType, alt.text)
			if err != nil {
				t.Errorf("%T: %s: %v", tc.val, alt.text, err)
				continue
			}
			if _, ok := typ.(*types.Pointer); !ok || !isDest(reflect.PointerTo(reflect.TypeOf(tc.val))) {
				t.Errorf("%T: %s evaluates to %s, which is not a valid Scan destination", tc.val, alt.text, typ)
			}
		}
	}
}
