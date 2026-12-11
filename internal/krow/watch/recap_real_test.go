package watch

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"krow/internal/krow/catalog"
	"krow/internal/krow/model"
)

// A real ansible-playbook ending (ansible-core 2.21, default callback, as the shipped runtime runs it),
// with the host names replaced. Read through the shipped descriptor's pattern, so an edit to the YAML is
// what is under test.
func shippedRecapHint(t *testing.T) model.HostResultHint {
	t.Helper()
	dir, err := filepath.Abs(filepath.Join("..", "..", "..", "catalog"))
	if err != nil {
		t.Fatal(err)
	}
	l := catalog.NewLoader(dir)
	if _, err := l.Reload(); err != nil {
		t.Fatalf("load the shipped catalog: %v", err)
	}
	rt, ok := l.Get("ansible-2.21")
	if !ok || rt.Spec.Logs.HostResults == nil {
		t.Fatal("ansible-2.21 declares no hostResults")
	}
	return *rt.Spec.Logs.HostResults
}

// colourised is the same output as Ansible prints it with colour on (ANSIBLE_FORCE_COLOR, or a play's
// ansible.cfg): the host and every non-zero count wrapped in escape codes, the padding counted with them.
func colourised(plain string) string {
	count := regexp.MustCompile(`\b(ok|changed|skipped|rescued|ignored|unreachable|failed)=([1-9]\d*)(\s*)`)
	host := regexp.MustCompile(`(?m)^(\S+)(\s+:)`)
	var out []string
	recap := false
	for _, line := range strings.Split(plain, "\n") {
		if strings.HasPrefix(line, "PLAY RECAP") {
			recap = true
		} else if recap && line != "" {
			line = host.ReplaceAllString(line, "\x1b[0;33m$1\x1b[0m$2")
			line = count.ReplaceAllString(line, "\x1b[0;32m$1=$2$3\x1b[0m")
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func TestTheShippedRecapPatternReadsARealPlay(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "recap-ansible-2.21.txt"))
	if err != nil {
		t.Fatal(err)
	}
	plain := string(raw)
	for name, out := range map[string]string{
		"plain":  plain,
		"colour": colourised(plain),
		// A pod's log as a Windows-built tool or a pty can write it.
		"crlf": strings.ReplaceAll(plain, "\n", "\r\n"),
	} {
		t.Run(name, func(t *testing.T) {
			p, err := model.NewRecapParser(shippedRecapHint(t))
			if err != nil {
				t.Fatal(err)
			}
			tap := &lineTap{inner: io.NopCloser(strings.NewReader(out)), feed: p.Feed}
			if _, err := io.Copy(io.Discard, tap); err != nil {
				t.Fatal(err)
			}
			got := p.Results()
			if len(got) != 10 {
				t.Fatalf("read %d hosts, want 10", len(got))
			}
			if got[1].Host != "dl.fleet.example" || got[1].OK != 20 || got[1].Changed != 3 || got[1].Skipped != 12 {
				t.Errorf("second host = %+v, want dl.fleet.example ok=20 changed=3 skipped=12", got[1])
			}
		})
	}
}
