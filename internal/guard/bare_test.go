package guard

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// unguarded is the background work that may run without a guard, by file and
// function: the listeners, whose requests the router and net/http recover, and
// this package.
var unguarded = map[string]string{
	"engine/engine.go Serve":         "each listener is its own http.Server",
	"engine/engine.go ServeHTTP":     "http.Server recovers its own requests",
	"internal/guard/guard.go report": "recovers for itself",
}

// One goroutine started bare is enough to end the process, so none is: a new
// one fails here until it is run through Guard, or listed above with why not.
func TestNoBackgroundWorkIsStartedBare(t *testing.T) {
	root := filepath.Join("..", "..")
	seen := map[string]bool{}
	for _, dir := range []string{"engine", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					var started ast.Node
					switch n := n.(type) {
					case *ast.GoStmt:
						started = n.Call
					case *ast.CallExpr:
						// WaitGroup.Go, which takes only the function; Guard.Go
						// is told what the work is as well.
						if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Go" && len(n.Args) == 1 {
							started = n
						}
					}
					if started == nil || guarded(started) {
						return true
					}
					where := filepath.ToSlash(rel) + " " + fn.Name.Name
					seen[where] = true
					if unguarded[where] == "" {
						t.Errorf("%s: a panic here ends the process — start it with guard.Guard's Loop, Go or Once",
							fset.Position(started.Pos()))
					}
					return true
				})
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for where := range unguarded {
		if !seen[where] {
			t.Errorf("%s starts nothing bare any more: take it off the list", where)
		}
	}
}

// guarded is whether what was started runs its work through a guard.
func guarded(n ast.Node) (yes bool) {
	ast.Inspect(n, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "Loop" || sel.Sel.Name == "Once") && len(call.Args) >= 2 {
				yes = true
			}
		}
		return !yes
	})
	return yes
}
