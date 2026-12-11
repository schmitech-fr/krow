package ui

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"krow/internal/krow/catalog"
)

// familyDescriptor is the smallest descriptor the loader accepts, parameterised on the three fields
// this file is about. Written out rather than reusing the shipped catalog so the test states its own
// premises: two versions of one technology, and one entry whose language is not its name's prefix.
func familyDescriptor(name, language, display string) string {
	return fmt.Sprintf(`apiVersion: krow.dev/v1alpha1
kind: Runtime
metadata:
  name: %s
  displayName: %s
  language: %s
  version: "1"
  icon: "X"
  color: "#777bb4"
spec:
  image:
    repository: docker.io/library/busybox
    tag: "1"
    digest: sha256:3a70cc45c4b03b691f04ea3c032030613a5ff6ee61053127aadb8a93b39cc7c3
  workingDir: /workspace
  codeMountPath: /krow/code
  fileExtension: .sh
  command: ["sh"]
  argsTemplate: ["{{ .CodePath }}"]
  logs:
    format: plain
  security:
    runAsUser: 65532
    runAsGroup: 65532
    fsGroup: 65532
`, name, display, language)
}

func familyServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	for _, rt := range []struct{ name, language, display string }{
		{"python-3.12", "python", "Python 3.12"},
		{"python-3.14", "python", "Python 3.14"},
		{"node-22", "javascript", "Node.js 22 (LTS)"},
		// No language at all, which only a Runtime CR can produce. It must stay filterable.
		{"inhouse-tool", "", "In-house tool"},
	} {
		f := filepath.Join(dir, rt.name+".yaml")
		if err := os.WriteFile(f, []byte(familyDescriptor(rt.name, rt.language, rt.display)), 0o600); err != nil {
			t.Fatalf("write %s: %v", f, err)
		}
	}
	loader := catalog.NewLoader(dir)
	if _, err := loader.Reload(); err != nil {
		t.Fatalf("load the test catalog: %v", err)
	}
	return &Server{Logger: slog.New(slog.DiscardHandler), Catalog: loader}
}

// TestOneRuntimeChoiceCoversEveryVersionOfIt.
//
// The defect this fixes: the control offered python-3.12 and python-3.14 as separate choices, so
// "show me the Python jobs" was two questions with two partial answers and no way to ask the one
// that was meant. The unit of the filter is the technology.
func TestOneRuntimeChoiceCoversEveryVersionOfIt(t *testing.T) {
	idx := familyServer(t).runtimeFamilyIndex()

	// Three families over four entries: the two Pythons collapse, and nothing else does.
	var got []string
	for _, opt := range idx.Options {
		got = append(got, opt.Value+"="+opt.Label)
	}
	want := []string{"inhouse-tool=Inhouse-tool", "javascript=Node.js", "python=Python"}
	if len(got) != len(want) {
		t.Fatalf("options = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			// Order is asserted too: the list is alphabetical by label because that is how it is read.
			t.Errorf("option %d = %q, want %q", i, got[i], want[i])
		}
	}

	// The mapping is the descriptor's language and not the runtime name's prefix — node-22 is the
	// entry that would have been mislabelled by any prefix rule.
	for name, family := range map[string]string{
		"python-3.12":  "python",
		"python-3.14":  "python",
		"node-22":      "javascript",
		"inhouse-tool": "inhouse-tool",
	} {
		if got := idx.Of[name]; got != family {
			t.Errorf("family of %s = %q, want %q", name, got, family)
		}
	}
}

// TestAVersionedBookmarkStillAnswersItsQuestion.
//
// Every link shared while the filter was per-version names a version. Dropping those values would
// have been the existing rule — the select cannot display them — but it would answer "the Python
// 3.14 jobs" with every job in the archive, under a filter bar claiming no filter. Folding them up
// to the technology answers the question that was asked, slightly widened, and the control says so.
func TestAVersionedBookmarkStillAnswersItsQuestion(t *testing.T) {
	s := familyServer(t)

	for _, c := range []struct{ want, got string }{
		{"python", s.displayableRuntime("python-3.14")},
		{"javascript", s.displayableRuntime("node-22")},
		// A family value passes through untouched.
		{"python", s.displayableRuntime("python")},
		// The pinned-image choice is not a catalog entry and must survive.
		{customImageRuntime, s.displayableRuntime(customImageRuntime)},
		// And a value that is neither is still dropped, so the bar never claims a filter it did
		// not apply.
		{"", s.displayableRuntime("python-9.99")},
		{"", s.displayableRuntime("cobol")},
		{"", s.displayableRuntime("")},
	} {
		if c.got != c.want {
			t.Errorf("displayableRuntime = %q, want %q", c.got, c.want)
		}
	}
}
