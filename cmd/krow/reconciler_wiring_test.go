package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// Every reconciler the composition root constructs must actually be started.
//
// This is audit finding TEST-10, and the gap it closes is one a green suite reports as health.
// Deleting the line `go comps.run(ctx, "project reconciler", …)` left the whole test tree passing:
// `TestEveryConfigFieldIsActuallyRead` asserts that config *fields* are read, not that components
// start, and nothing in `cmd/krow` had ever asserted the second. A reconciler that is constructed
// and never run is the most expensive shape of dead code this product can hold — the CRD is
// installed, `kubectl apply` says `configured`, the object sits there with no status, and the
// screen shows nothing. Exactly the class of failure this repository keeps paying for: no error
// anywhere.
//
// It became cheap to write only after OBS-5. `comps.run` is now the single named method that starts
// anything — a component cannot be started without being registered — so "was this started" is a
// question an AST walk can ask. Before that, `runComponent` was a free function and a second call
// path would have been invisible to a check like this one.
//
// The Definition and Runtime reconcilers were removed on 2026-11-17 (job templates are authored on
// the screen only), which leaves the two library ones.
func TestEveryReconcilerTheRootBuildsIsStarted(t *testing.T) {
	sources, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}

	// constructed maps a local variable name to the crd constructor that produced it, for the
	// constructors that return something with a Run method. The writers — NewWriter,
	// NewProjectWriter and the rest — are *not* components: they are handed to the UI and have no
	// goroutine, so they must not be required to reach comps.run.
	reconcilers := map[string]bool{
		"NewInventory": true, "NewProject": true,
	}
	constructed := map[string]string{} // variable -> constructor
	started := map[string]bool{}       // variable whose .Run reached comps.run

	fset := token.NewFileSet()
	for _, name := range sources {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.AssignStmt:
				// x := crd.NewProject(...)
				if len(node.Lhs) != 1 || len(node.Rhs) != 1 {
					return true
				}
				lhs, ok := node.Lhs[0].(*ast.Ident)
				if !ok {
					return true
				}
				call, ok := node.Rhs[0].(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				pkg, ok := sel.X.(*ast.Ident)
				if !ok || pkg.Name != "crd" || !reconcilers[sel.Sel.Name] {
					return true
				}
				constructed[lhs.Name] = "crd." + sel.Sel.Name
			case *ast.CallExpr:
				// comps.run(ctx, "name", logger, x.Run)
				sel, ok := node.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "run" {
					return true
				}
				if recv, ok := sel.X.(*ast.Ident); !ok || recv.Name != "comps" {
					return true
				}
				for _, arg := range node.Args {
					// The run function is passed as a method value, x.Run.
					fn, ok := arg.(*ast.SelectorExpr)
					if !ok || fn.Sel.Name != "Run" {
						continue
					}
					if owner, ok := fn.X.(*ast.Ident); ok {
						started[owner.Name] = true
					}
				}
			}
			return true
		})
	}

	if len(constructed) == 0 {
		t.Fatal("no crd reconciler constructor was found in the composition root; this test " +
			"asserts nothing. If the constructors were renamed, rename them here too")
	}
	// Both, named, so that a reconciler added without a line here is a failure rather than a
	// silently smaller check.
	for _, want := range []string{"crd.NewInventory", "crd.NewProject"} {
		found := false
		for _, ctor := range constructed {
			if ctor == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("%s is not called in the composition root. If the kind was removed, remove it "+
				"from this test's list; if it was renamed, rename it here", want)
		}
	}
	for variable, ctor := range constructed {
		if !started[variable] {
			t.Errorf("%s builds %q and nothing passes %s.Run to comps.run.\n"+
				"  A reconciler that is constructed and never started applies nothing, reports no\n"+
				"  status, and shows nothing on any screen — with no error anywhere. Start it with\n"+
				"  `go comps.run(ctx, \"<name> reconciler\", logger, %s.Run)`.",
				ctor, variable, variable, variable)
		}
	}
}
