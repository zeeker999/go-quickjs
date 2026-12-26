package quickjs_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strings"
	"testing"
)

// TestHeapAuditedHostEntries verifies docs/engine-heap-design.md's entry-guard
// rule for package quickjs: every exported Runtime/Value/Realm/Promise entry
// that invokes script-executing or heap-allocating VM operations must enter an
// EntryGuard (enterHost / EnterEntry) and defer Exit().
func TestHeapAuditedHostEntries(t *testing.T) {
	t.Parallel()

	requiredAudited := map[string]bool{
		"Runtime.runCode":           true,
		"Runtime.EvalModuleContext": true,
		"Runtime.RequireModule":     true,
		"Runtime.RunJobs":           true,
		"Value.CallWithThis":        true,
		"Value.New":                 true,
	}
	requiredGuarded := map[string]bool{
		"Runtime.Get":               true,
		"Runtime.Set":               true,
		"Runtime.Encode":            true,
		"Runtime.Serialize":         true,
		"Runtime.Deserialize":       true,
		"Runtime.SetModule":         true,
		"Runtime.SetModuleValues":   true,
		"Runtime.NewObject":         true,
		"Runtime.NewHTMLDDA":        true,
		"Runtime.NewArray":          true,
		"Runtime.NewBytes":          true,
		"Runtime.NewArrayBuffer":    true,
		"Runtime.NewPromise":        true,
		"Runtime.NewError":          true,
		"Runtime.NewRealm":          true,
		"Runtime.DetachArrayBuffer": true,
		"Value.Get":                 true,
		"Value.Set":                 true,
		"Value.Index":               true,
		"Value.Len":                 true,
		"Value.Keys":                true,
		"Value.String":              true,
		"Value.Float":               true,
		"Value.Equal":               true,
		"Value.Decode":              true,
		"Value.Bytes":               true,
		"Value.SetCloneBrand":       true,
		"Realm.Set":                 true,
		"Promise.Resolve":           true,
		"Promise.Reject":            true,
		"Promise.RejectError":       true,
		"NewTypedArray":             true,
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("os.ReadDir: %v", err)
	}
	fset := token.NewFileSet()
	seen := make(map[string]bool)

	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("ParseFile(%s): %v", name, err)
		}
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			key := fd.Name.Name
			if fd.Recv != nil && len(fd.Recv.List) > 0 {
				tname := ""
				switch rt := fd.Recv.List[0].Type.(type) {
				case *ast.Ident:
					tname = rt.Name
				case *ast.StarExpr:
					if id, ok := rt.X.(*ast.Ident); ok {
						tname = id.Name
					}
				}
				if tname != "" {
					key = tname + "." + fd.Name.Name
				}
			}
			wantAudited := requiredAudited[key]
			wantGuarded := requiredGuarded[key]
			if !wantAudited && !wantGuarded {
				continue
			}
			seen[key] = true
			hasEnter := false
			hasAuditedTrue := false
			hasDeferExit := false
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.CallExpr:
					if sel, ok := node.Fun.(*ast.SelectorExpr); ok {
						if sel.Sel.Name == "enterHost" || sel.Sel.Name == "EnterEntry" {
							hasEnter = true
							if len(node.Args) > 0 {
								if id, ok := node.Args[0].(*ast.Ident); ok && id.Name == "true" {
									hasAuditedTrue = true
								}
							}
						}
					}
				case *ast.DeferStmt:
					if sel, ok := node.Call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Exit" {
						hasDeferExit = true
					}
				}
				return true
			})
			if !hasEnter || !hasDeferExit {
				t.Errorf("%s (%s): missing enterHost/EnterEntry (%v) or deferred Exit (%v)", key, name, hasEnter, hasDeferExit)
			}
			if wantAudited && !hasAuditedTrue {
				t.Errorf("%s (%s): script-executing entry must call enterHost(true)", key, name)
			}
		}
	}

	var missing []string
	for key := range requiredAudited {
		if !seen[key] {
			missing = append(missing, key)
		}
	}
	for key := range requiredGuarded {
		if !seen[key] {
			missing = append(missing, key)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("audit list references missing host entries: %v", missing)
	}
}
