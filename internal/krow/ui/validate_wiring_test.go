package ui

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"
)

// Every save-time check must actually be reached by validate.
//
// A check nobody calls is the failure this test exists for, and it is not hypothetical: the
// rule that a runtime's env and a secret's variable cannot collide was *stated* in a comment
// in emit.go — "names cannot collide, because Validate rejects that" — and enforced by
// nothing. The claim read as an invariant for as long as anyone cared to believe it, while
// the emitter produced an object the apiserver refused.
//
// Unit tests do not close that gap. They call the check directly, so they keep passing when
// the one line wiring it into validate is deleted or lost in a merge — the check still works
// perfectly and is simply never consulted.
//
// The set is derived rather than listed: any function in write.go returning []model.FieldError
// is a save-time field check by construction, because that is the type validate accumulates.
// A listed set would need updating by the same person who forgot the call. checkOwnership is
// excluded for free by its signature — it returns *model.ValidationError and answers an
// authorisation question, not a field one.
func TestEverySaveCheckIsReachedByValidate(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "write.go", nil, 0)
	if err != nil {
		t.Fatalf("parse write.go: %v", err)
	}

	checks := map[string]bool{}
	bodies := map[string]*ast.BlockStmt{}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		if fn.Name.Name == "validate" || fn.Name.Name == "ValidateSpec" {
			bodies[fn.Name.Name] = fn.Body
			continue
		}
		if returnsFieldErrors(fn) {
			checks[fn.Name.Name] = true
		}
	}

	for _, name := range []string{"validate", "ValidateSpec"} {
		if bodies[name] == nil {
			t.Fatalf("no %s function in write.go; this test is looking at the wrong thing", name)
		}
	}
	if len(checks) == 0 {
		t.Fatal("no save-time checks found; the signature this test keys on must have changed")
	}

	// The four the GitOps path legitimately does not run, and why. Anything else appearing here is
	// the divergence this half of the test exists to prevent: a check added to validate() alone is
	// a CR that applies with `status.applied: true` and quietly does less than the screen would.
	formOnly := map[string]string{
		"checkNameFree":   "takes a Form and an id to exclude; a CR's name is its own identity",
		"checkGitProject": "the repository library is not expressible as a CR yet — see ValidateSpec",
		"pinGitRevision":  "resolves what an author typed into a form field",
		// Not a check at all: it filters messages about fields the form does not render, and it is
		// reached only through checkGitProject.
		"withoutField": "a filter over checkGitProject's output, not a rule",
	}

	for _, entry := range []struct{ fn, why string }{
		{"validate", "a save skips them silently"},
		{"ValidateSpec", "a definition applied as a custom resource skips them silently"},
	} {
		called := calledIn(bodies[entry.fn])
		var missing []string
		for name := range checks {
			if called[name] {
				continue
			}
			if _, excused := formOnly[name]; excused && entry.fn == "ValidateSpec" {
				continue
			}
			missing = append(missing, name)
		}
		slices.Sort(missing)
		if len(missing) > 0 {
			t.Errorf("these checks return field errors but %s never calls them, so %s: %s",
				entry.fn, entry.why, strings.Join(missing, ", "))
		}
	}
}

// calledIn collects the function names called anywhere in a body, by either spelling.
func calledIn(body *ast.BlockStmt) map[string]bool {
	called := map[string]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fn := call.Fun.(type) {
		case *ast.Ident: // checkCron(spec)
			called[fn.Name] = true
		case *ast.SelectorExpr: // s.checkRuntime(spec)
			called[fn.Sel.Name] = true
		}
		return true
	})
	return called
}

// returnsFieldErrors reports whether fn's only result is []model.FieldError — the signature
// that makes a function a save-time check. Matched on the printed type rather than resolved
// through go/types: this package is the only caller, model is not aliased anywhere in it, and
// a type checker here would be a dependency earning nothing.
func returnsFieldErrors(fn *ast.FuncDecl) bool {
	if fn.Type.Results == nil || len(fn.Type.Results.List) != 1 {
		return false
	}
	arr, ok := fn.Type.Results.List[0].Type.(*ast.ArrayType)
	if !ok {
		return false
	}
	sel, ok := arr.Elt.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "model" && sel.Sel.Name == "FieldError"
}
