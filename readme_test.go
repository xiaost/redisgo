package redisgo_test

import (
	"go/ast"
	"go/doc"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestReadmeCode(t *testing.T) {
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	var bodies, outputs strings.Builder
	names := map[string]bool{}
	for _, dir := range []string{".", "redistest"} {
		files := parseDir(t, dir, true, parser.ParseComments, func(src []byte, fset *token.FileSet, f *ast.File) {
			for _, d := range f.Decls {
				if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil && strings.HasPrefix(fn.Name.Name, "Example") && fn.Body != nil {
					bodies.WriteString(oneSpace(string(src[fset.Position(fn.Body.Lbrace).Offset+1:fset.Position(fn.Body.Rbrace).Offset])) + "\n")
				}
			}
		})
		for _, ex := range doc.Examples(files...) {
			outputs.WriteString(oneSpace(ex.Output) + "\n")
		}
		readNames(t, dir, names)
	}
	inBody := func(s string) bool { return strings.Contains(bodies.String(), oneSpace(s)) }

	blocks, spans := markdown(t, string(readme))
	for _, b := range blocks {
		switch b.lang {
		case "go":
			if !inBody(b.text) {
				t.Errorf("README.md:%d: the go block is not part of the body of an Example", b.line)
			}
		case "text":
			if !strings.Contains(outputs.String(), oneSpace(b.text)) {
				t.Errorf("README.md:%d: the text block is not part of the Output of an Example", b.line)
			}
		case "sh":
		default:
			t.Errorf("README.md:%d: a block of language %q: mark it go, text, or sh", b.line, b.lang)
		}
	}
	for _, s := range spans {
		switch {
		case strings.Contains(s.text, "(") || strings.Contains(s.text, "redisgo.") || strings.Contains(s.text, "redistest."):
			if !inBody(s.text) {
				t.Errorf("README.md:%d: `%s` is not part of the body of an Example", s.line, s.text)
			}
		case goName.MatchString(s.text) && strings.ToUpper(s.text) != s.text && !names[s.text]:
			t.Errorf("README.md:%d: `%s` is no exported name of package redisgo or redistest", s.line, s.text)
		}
	}
}

var (
	goName   = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*(\.[A-Z][A-Za-z0-9]*)?$`)
	codeSpan = regexp.MustCompile("`([^`]+)`")
)

// oneSpace returns s with each run of white space made one space.
func oneSpace(s string) string { return strings.Join(strings.Fields(s), " ") }

type mdText struct {
	line       int
	lang, text string
}

func markdown(t *testing.T, src string) (blocks, spans []mdText) {
	t.Helper()
	var block *mdText
	n := 0
	for line := range strings.Lines(src) {
		n++
		line = strings.TrimRight(line, "\r\n")
		trim := strings.TrimSpace(line)
		fence := strings.HasPrefix(trim, "```")
		switch {
		case block == nil && fence:
			block = &mdText{line: n, lang: strings.TrimPrefix(trim, "```")}
		case block != nil && fence:
			blocks, block = append(blocks, *block), nil
		case block != nil:
			block.text += line + "\n"
		default:
			for _, m := range codeSpan.FindAllStringSubmatch(line, -1) {
				spans = append(spans, mdText{line: n, text: m[1]})
			}
		}
	}
	if block != nil {
		t.Fatalf("README.md:%d: a block is not closed", block.line)
	}
	return blocks, spans
}

func parseDir(t *testing.T, dir string, tests bool, mode parser.Mode, onFile func([]byte, *token.FileSet, *ast.File)) (out []*ast.File) {
	t.Helper()
	pat := "*.go"
	if tests {
		pat = "*_test.go"
	}
	paths, err := filepath.Glob(filepath.Join(dir, pat))
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, path := range paths {
		if !tests && strings.HasSuffix(path, "_test.go") {
			continue
		}
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, path, src, mode)
		if err != nil {
			t.Fatal(err)
		}
		if onFile != nil {
			onFile(src, fset, f)
		}
		out = append(out, f)
	}
	return out
}

func readNames(t *testing.T, dir string, names map[string]bool) {
	t.Helper()
	add := func(typ, name string) {
		if ast.IsExported(name) {
			names[name] = true
			if typ != "" {
				names[typ+"."+name] = true
			}
		}
	}
	for _, f := range parseDir(t, dir, false, parser.SkipObjectResolution, nil) {
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				typ := ""
				if d.Recv != nil {
					e := d.Recv.List[0].Type
					if s, ok := e.(*ast.StarExpr); ok {
						e = s.X
					}
					if idx, ok := e.(*ast.IndexExpr); ok {
						e = idx.X
					}
					if id, ok := e.(*ast.Ident); ok {
						typ = id.Name
					}
				}
				add(typ, d.Name.Name)
			case *ast.GenDecl:
				for _, s := range d.Specs {
					if ts, ok := s.(*ast.TypeSpec); ok {
						add("", ts.Name.Name)
						if st, ok := ts.Type.(*ast.StructType); ok {
							for _, fld := range st.Fields.List {
								for _, n := range fld.Names {
									add(ts.Name.Name, n.Name)
								}
							}
						}
					} else if vs, ok := s.(*ast.ValueSpec); ok {
						for _, n := range vs.Names {
							add("", n.Name)
						}
					}
				}
			}
		}
	}
}
