package ui

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"
)

// Every path that creates an owned resource must resolve its owner through Server.ownerOf.
//
// This is the same argument as validate_wiring_test.go, applied to ownership. Three handlers create the
// three things that carry an organisation — a definition, a repository and a credential — and each one
// had to be found and fixed separately when the requirement arrived. A fourth will be written by somebody
// who has read one of them, and the failure mode of forgetting is silent: the row is stored, the screen
// says saved, and it is visible to nobody but an administrator because no scope admits "".
//
// Unit tests do not close that gap. They call ownerOf directly, so they keep passing when the line that
// wires it into a handler is deleted or lost in a merge — the resolution still works perfectly and is
// simply never consulted.
//
// The set is listed rather than derived, and that is the one place this differs from the validate wiring
// test: "creates something that has an owner" is not visible in a signature. Listed *with* the sentence
// above, so that the person adding the fourth handler finds out here rather than from a user.
func TestEveryCreatePathResolvesTheOwner(t *testing.T) {
	// file → handler → the helper that must appear in its body. checkOwnership is ownerOf plus the two
	// entitlement checks, so it counts; nothing else does.
	want := map[string][]string{
		"write.go":    {"createDefinition"},
		"library.go":  {"createProject", "createCredential"},
		"quickrun.go": {"quickRun"},
	}
	resolvers := map[string]bool{"ownerOf": true, "checkOwnership": true}

	var missing []string
	for file, handlers := range want {
		fset := token.NewFileSet()
		parsed, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		found := map[string]bool{}
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			for _, handler := range handlers {
				if fn.Name.Name != handler {
					continue
				}
				found[handler] = true
				if !callsAnyOf(fn.Body, resolvers) {
					missing = append(missing, file+":"+handler)
				}
			}
		}
		for _, handler := range handlers {
			if !found[handler] {
				t.Fatalf("no %s in %s; this test is looking at the wrong thing", handler, file)
			}
		}
	}
	slices.Sort(missing)
	if len(missing) > 0 {
		t.Errorf("these create paths never resolve an owner, so a save on an install with no identity "+
			"model writes a row belonging to nobody — present in the database and on no screen: %s",
			strings.Join(missing, ", "))
	}
}

// callsAnyOf reports whether body calls one of the named methods or functions.
func callsAnyOf(body *ast.BlockStmt, names map[string]bool) bool {
	hit := false
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fn := call.Fun.(type) {
		case *ast.Ident:
			hit = hit || names[fn.Name]
		case *ast.SelectorExpr: // s.ownerOf(...)
			hit = hit || names[fn.Sel.Name]
		}
		return true
	})
	return hit
}
