package jobtemplate

import (
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"
)

const minimal = `
apiVersion: krow.dev/v1alpha1
kind: JobTemplate
metadata:
  name: one
spec:
  displayName: One
  runtime: ansible-2.21
  entrypoint: one.yml
`

// TestEveryShippedFileLoads: the embed pattern is a glob, so a file that does not parse would otherwise
// be discovered by the first person to open the screen.
func TestEveryShippedFileLoads(t *testing.T) {
	all, err := All()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) < 8 {
		t.Fatalf("loaded %d templates, want the eight this package shipped with", len(all))
	}
}

func TestParseAcceptsTheSmallestTemplate(t *testing.T) {
	if _, err := parse("templates/one.yaml", []byte(minimal)); err != nil {
		t.Fatal(err)
	}
}

// TestATemplateCannotNameWhatTheLibraryOwns is the structural half of "a template holds nothing
// site-specific". There is no field for any of these, and a strict decode turns that absence into a
// refusal. With a lenient one the file would load, look as if it said something, and the value would
// vanish without a word, which is how this repository once lost twelve hosts.
func TestATemplateCannotNameWhatTheLibraryOwns(t *testing.T) {
	for _, line := range []string{
		"  secretName: krow-cred-x",
		"  inventoryRef: fleet",
		"  repository: https://example.invalid/x.git",
		"  gitURL: https://example.invalid/x.git",
		"  credentialRef: somebody",
		"  allowCIDRs: [192.0.2.0/24]",
	} {
		if _, err := parse("templates/one.yaml", []byte(minimal+line+"\n")); err == nil {
			t.Errorf("a template carrying %q was accepted", strings.TrimSpace(line))
		}
	}
	slot := minimal + `  secrets:
    - name: s
      credentialType: generic
      key: value
      target: env
      destination: S
      credentialRef: somebody
`
	if _, err := parse("templates/one.yaml", []byte(slot)); err == nil {
		t.Error("a secret slot naming a credential was accepted")
	}
}

func TestParseRefusesWhatIsNotATemplate(t *testing.T) {
	cases := map[string]string{
		"a runtime":         strings.Replace(minimal, "kind: JobTemplate", "kind: Runtime", 1),
		"a mismatched name": strings.Replace(minimal, "name: one", "name: two", 1),
		"no entrypoint":     strings.Replace(minimal, "  entrypoint: one.yml\n", "", 1),
		"no runtime":        strings.Replace(minimal, "  runtime: ansible-2.21\n", "", 1),
		"a schedule without a cron": minimal + `  schedule:
    concurrencyPolicy: Forbid
`,
	}
	for name, body := range cases {
		if _, err := parse("templates/one.yaml", []byte(body)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestGetSaysWhenThereIsNoSuchTemplate(t *testing.T) {
	if _, err := Get("no-such-template"); !errors.Is(err, ErrUnknown) {
		t.Fatalf("Get = %v, want ErrUnknown", err)
	}
	if got, err := Get("update-fleet"); err != nil || got.Name != "update-fleet" {
		t.Fatalf("Get(update-fleet) = %+v, %v", got, err)
	}
}

// TestNoTemplateCarriesASiteSpecificString reads the raw files rather than the decoded values, because a
// comment is shipped in the repository too. The generic shape of what must never be here (an address, a
// mail address, a URL, a Secret name) is checked as well as the known names, since the next site to
// contribute a template will not be on any list.
func TestNoTemplateCarriesASiteSpecificString(t *testing.T) {
	sources, err := Sources()
	if err != nil {
		t.Fatal(err)
	}
	forbidden := map[string]*regexp.Regexp{
		"an IPv4 address":    regexp.MustCompile(`\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b`),
		"a mail address":     regexp.MustCompile(`[A-Za-z0-9._-]+@[A-Za-z0-9-]+\.[A-Za-z]`),
		"a URL":              regexp.MustCompile(`(?i)\b(https?|ssh|git)://`),
		"a scp-style remote": regexp.MustCompile(`\bgit@`),
		"a resolved Secret":  regexp.MustCompile(`krow-cred-|secretName|credentialRef|inventoryRef|projectRef`),
		"a time zone":        regexp.MustCompile(`\b(Europe|America|Asia|Africa|Australia)/[A-Z]`),
	}
	// The names of a real site are not written here: a list of them in a public repository is the leak
	// this test exists to prevent. A maintainer exports KROW_PRIVATE_NAMES (a regular expression, kept
	// outside the repository) and the test refuses those too; without it, the generic shapes above still run.
	if names := os.Getenv("KROW_PRIVATE_NAMES"); names != "" {
		re, err := regexp.Compile("(?i)" + names)
		if err != nil {
			t.Fatalf("KROW_PRIVATE_NAMES is not a regular expression: %v", err)
		}
		forbidden["a private name"] = re
	}
	for name, data := range sources {
		for what, re := range forbidden {
			if m := re.Find(data); m != nil {
				t.Errorf("%s carries %s: %q", name, what, m)
			}
		}
	}
}
