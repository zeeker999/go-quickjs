package apitest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"testing"
)

// TestHostCode finds every place in a small source where a host can hand
// over code, each way a place can be written on its own.
func TestHostCode(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, src string
		want      map[string]string
	}{
		{"two parameters of a call", `func F(a func(), n int, b error) {}`,
			map[string]string{"F(a)": "func()", "F(b)": "error"}},
		{"two parameters of one type", `func F(a, b any) {}`, map[string]string{"F(a)": "any", "F(b)": "any"}},
		{"a parameter with no name", `func F(func()) {}`, map[string]string{"F(_)": "func()"}},
		{"a method, and one of an unexported type", "type T struct{}\nfunc (t *T) M(f ...func()) {}\ntype u struct{}\nfunc (u) M(f func()) {}",
			map[string]string{"T.M(f)": "...func()"}},
		{"an embedded foreign type", `type T struct{ io.Reader; N int }`, map[string]string{"T.Reader": "io.Reader"}},
		{"an embedded pointer to one", `type T struct{ *http.Client }`, map[string]string{"T.Client": "*http.Client"}},
		{"an embedded interface", "type I interface{ M() }\ntype T struct{ I }", map[string]string{"T.I": "I"}},
		{"an embedded function", "type F func()\ntype T struct{ F }", map[string]string{"T.F": "F"}},
		{"an embedded struct's fields", "type in struct{ Hook, hook func() }\ntype T struct{ in }",
			map[string]string{"T.Hook": "func()"}},
		{"an embedded plain type", `type T struct{ time.Time }`, map[string]string{}},
		{"a sequence", `func F(s iter.Seq[int]) {}`, map[string]string{"F(s)": "iter.Seq[int]"}},
		{"a struct with no name", `func F(o struct{ Hook func() }) {}`, map[string]string{"F(o)": "struct{Hook func()}"}},
		{"a variable", "var Hook func()\nvar hook func()\nvar N int", map[string]string{"Hook": "func()"}},
		{"a list, a map and a channel", `func F(l []func(), m map[string]error, c chan any) {}`,
			map[string]string{"F(l)": "[]func()", "F(m)": "map[string]error", "F(c)": "chan any"}},
		{"what the host cannot write", "type config struct{ hook func() }\ntype Option func(*config)\nfunc New(opts ...Option) {}",
			map[string]string{}},
		{"a struct of the package's, its field apart", "type O struct{ Hook func(); hook func() }\nfunc F(o *O) {}",
			map[string]string{"O.Hook": "func()"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f, err := parser.ParseFile(token.NewFileSet(), "p.go", "package p\n"+c.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			if got := hostCode([]*ast.File{f}, []string{"time.Time"}); !maps.Equal(got, c.want) {
				t.Errorf("got %v; want %v", got, c.want)
			}
		})
	}
}
