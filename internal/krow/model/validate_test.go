package model

import (
	"errors"
	"strings"
	"testing"
)

// valid returns a spec that passes, so each case below can break exactly one thing.
// Every test that mutates it is therefore a statement about a single rule.
func valid() DefinitionSpec {
	s := DefinitionSpec{
		Code: CodeSource{
			Kind:    CodeSourceSnippet,
			Snippet: &SnippetSource{Filename: "main.py", Content: "print(1)\n"},
		},
		Runtime: RuntimeSelector{Kind: RuntimeCatalog, Ref: "python-3.12"},
	}
	s.Defaults()
	return s
}

func TestValidAcceptsTheBaseline(t *testing.T) {
	s := valid()
	if err := s.Validate(); err != nil {
		t.Fatalf("baseline spec must validate, got: %v", err)
	}
}

// TestDefaultsSatisfyValidate is the guard that keeps the two from drifting: every
// value Defaults fills in is one Validate would otherwise reject, so a default that
// stops being acceptable fails here rather than at a user's first save.
func TestDefaultsSatisfyValidate(t *testing.T) {
	for name, mutate := range map[string]func(*DefinitionSpec){
		"snippet": func(s *DefinitionSpec) {},
		"git": func(s *DefinitionSpec) {
			s.Code = CodeSource{Kind: CodeSourceGit, Git: &GitSource{
				URL:      "https://example.com/repo.git",
				Revision: strings.Repeat("a", 40),
			}}
		},
		"in-image": func(s *DefinitionSpec) {
			s.Code = CodeSource{Kind: CodeSourceInImage}
			s.Command = []string{"/app/run"}
		},
		"custom-image": func(s *DefinitionSpec) {
			s.Runtime = RuntimeSelector{
				Kind:  RuntimeCustomImage,
				Image: "registry.example.com/tool@sha256:" + strings.Repeat("b", 64),
			}
		},
		"scheduled": func(s *DefinitionSpec) {
			s.Schedule = &ScheduleSpec{Cron: "0 3 * * *"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			var s DefinitionSpec
			s.Code = CodeSource{Kind: CodeSourceSnippet, Snippet: &SnippetSource{
				Filename: "main.py", Content: "print(1)",
			}}
			s.Runtime = RuntimeSelector{Kind: RuntimeCatalog, Ref: "python-3.12"}
			mutate(&s)
			s.Defaults()
			if err := s.Validate(); err != nil {
				t.Fatalf("defaults must produce a valid spec, got: %v", err)
			}
		})
	}
}

func TestValidateRejects(t *testing.T) {
	cases := []struct {
		name  string
		field string
		// contains asserts the message says something actionable, not just "invalid".
		contains string
		mutate   func(*DefinitionSpec)
	}{{
		name: "a floating branch instead of a pinned revision",
		// The whole reason SpecHash means anything: with a branch, one hash runs
		// different code on different days.
		field:    "code.git.revision",
		contains: "branch",
		mutate: func(s *DefinitionSpec) {
			s.Code = CodeSource{Kind: CodeSourceGit, Git: &GitSource{
				URL: "https://example.com/r.git", Revision: "main",
			}}
		},
	}, {
		name:     "an abbreviated SHA",
		field:    "code.git.revision",
		contains: "full 40",
		mutate: func(s *DefinitionSpec) {
			s.Code = CodeSource{Kind: CodeSourceGit, Git: &GitSource{
				URL: "https://example.com/r.git", Revision: "a1b2c3d",
			}}
		},
	}, {
		name:     "a snippet over the ConfigMap budget",
		field:    "code.snippet.content",
		contains: "git source",
		mutate: func(s *DefinitionSpec) {
			s.Code.Snippet.Content = strings.Repeat("x", MaxSnippetBytes+1)
		},
	}, {
		name:     "an image pinned by tag",
		field:    "runtime.image",
		contains: "digest",
		mutate: func(s *DefinitionSpec) {
			s.Runtime = RuntimeSelector{Kind: RuntimeCustomImage, Image: "python:3.12"}
		},
	}, {
		name:     "in-image code with no command",
		field:    "command",
		contains: "no file to point",
		mutate: func(s *DefinitionSpec) {
			s.Code = CodeSource{Kind: CodeSourceInImage}
		},
	}, {
		name:     "a TTL under the archiving floor",
		field:    "execution.ttlSecondsAfterFinished",
		contains: "before its output is archived",
		mutate: func(s *DefinitionSpec) {
			s.Execution.TTLSecondsAfterFinished = new(int32(30))
		},
	}, {
		name:     "the product's own ServiceAccount",
		field:    "serviceAccountName",
		contains: "create more jobs",
		mutate: func(s *DefinitionSpec) {
			s.ServiceAccountName = ProductServiceAccountName
		},
	}, {
		name:     "a missing memory limit",
		field:    "resources.memoryLimit",
		contains: "required",
		mutate: func(s *DefinitionSpec) {
			s.Resources.MemoryLimit = ""
		},
	}, {
		name:     "a quantity with a space in it",
		field:    "resources.memoryLimit",
		contains: "not a Kubernetes quantity",
		mutate: func(s *DefinitionSpec) {
			s.Resources.MemoryLimit = "1 GB"
		},
	}, {
		name: "a six-field cron expression",
		// robfig/cron accepts it; the CronJob controller does not.
		field:    "schedule.cron",
		contains: "no seconds field",
		mutate: func(s *DefinitionSpec) {
			s.Schedule = &ScheduleSpec{Cron: "*/30 * * * * *"}
		},
	}, {
		name:     "a parameter colliding with an env var",
		field:    "env[0].name",
		contains: "collides",
		mutate: func(s *DefinitionSpec) {
			s.Parameters = []ParameterSpec{{Name: "TARGET", Type: ParameterTypeString}}
			s.Env = []EnvVar{{Name: "TARGET", Value: "x"}}
		},
	}, {
		name:     "a secret-backed env var colliding with a parameter",
		field:    "secretRefs[0].envName",
		contains: "collides",
		mutate: func(s *DefinitionSpec) {
			s.Parameters = []ParameterSpec{{Name: "TOKEN", Type: ParameterTypeString}}
			s.SecretRefs = []SecretRef{{
				Name: "t", SecretName: "api", Key: "token",
				Target: SecretTargetEnv, EnvName: "TOKEN",
			}}
		},
	}, {
		name:     "a secret mounted over the code",
		field:    "secretRefs[0].mountPath",
		contains: CodeMountPath,
		mutate: func(s *DefinitionSpec) {
			s.SecretRefs = []SecretRef{{
				Name: "t", SecretName: "api", Key: "token",
				Target: SecretTargetFile, MountPath: CodeMountPath + "/token",
			}}
		},
	}, {
		name:     "two secrets at the same path",
		field:    "secretRefs[1].mountPath",
		contains: "same path",
		mutate: func(s *DefinitionSpec) {
			s.SecretRefs = []SecretRef{
				{Name: "a", SecretName: "s1", Key: "k", Target: SecretTargetFile, MountPath: "/creds/x"},
				{Name: "b", SecretName: "s2", Key: "k", Target: SecretTargetFile, MountPath: "/creds/x"},
			}
		},
	}, {
		name:     "a requirement that is really a flag",
		field:    "dependencies.requirements[0]",
		contains: "not flags",
		mutate: func(s *DefinitionSpec) {
			s.Dependencies = DependencySpec{
				Manager:      DependencyManagerPip,
				Requirements: []string{"--index-url=http://evil.example"},
			}
		},
	}, {
		name:     "requirements with no package manager",
		field:    "dependencies.manager",
		contains: "pick a package manager",
		mutate: func(s *DefinitionSpec) {
			s.Dependencies = DependencySpec{Requirements: []string{"requests"}}
		},
	}, {
		name:     "a choice parameter whose default is not an option",
		field:    "parameters[0].default",
		contains: "not one of the options",
		mutate: func(s *DefinitionSpec) {
			s.Parameters = []ParameterSpec{{
				Name: "MODE", Type: ParameterTypeChoice,
				Options: []string{"fast", "slow"}, Default: "medium",
			}}
		},
	}, {
		name:     "a hostname where a CIDR belongs",
		field:    "network.allowCIDRs[0]",
		contains: "cannot express hostnames",
		mutate: func(s *DefinitionSpec) {
			s.Network.AllowCIDRs = []string{"github.com"}
		},
	}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := valid()
			tc.mutate(&s)

			err := s.Validate()
			if err == nil {
				t.Fatalf("expected rejection, got none")
			}
			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("expected a *ValidationError, got %T", err)
			}
			msg := ve.For(tc.field)
			if msg == "" {
				t.Fatalf("expected an error on %q, got: %v", tc.field, ve.Errors)
			}
			if !strings.Contains(msg, tc.contains) {
				t.Errorf("message on %s should mention %q, got %q", tc.field, tc.contains, msg)
			}
		})
	}
}

// TestValidateReportsEveryProblemAtOnce is a usability property with teeth: a form
// that surfaces one error per submit is a form people abandon.
func TestValidateReportsEveryProblemAtOnce(t *testing.T) {
	s := valid()
	s.Resources = ResourceRequirements{}
	s.ServiceAccountName = ""
	s.Code.Snippet.Filename = "sub/dir/main.py"

	err := s.Validate()
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("expected a *ValidationError, got %T", err)
	}
	if len(ve.Errors) < 6 {
		t.Fatalf("expected all six problems reported together, got %d: %v", len(ve.Errors), ve.Errors)
	}
}

func TestValidateName(t *testing.T) {
	for _, tc := range []struct {
		name, ns string
		ok       bool
	}{
		{"nightly-report", "krow-jobs", true},
		{"Nightly", "krow-jobs", false},
		{"nightly_report", "krow-jobs", false},
		{"-leading", "krow-jobs", false},
		{strings.Repeat("a", MaxDefinitionNameLength+1), "krow-jobs", false},
		{"ok", "", false},
	} {
		err := ValidateName(tc.name, tc.ns)
		if tc.ok && err != nil {
			t.Errorf("%q/%q should be accepted: %v", tc.ns, tc.name, err)
		}
		if !tc.ok && err == nil {
			t.Errorf("%q/%q should be refused", tc.ns, tc.name)
		}
	}
}

// TestGitURLRefusesTransportHelpers is audit SEC-6.
//
// git's remote-helper syntax executes the rest of the string as a command — `ext::sh -c ...` runs
// sh in the clone container — and the old check ("contains an @") accepted exactly that shape.
// The scp form stays accepted, strictly: one user, one host, one path, no spaces, no helpers.
func TestGitURLRefusesTransportHelpers(t *testing.T) {
	base := func(url string) DefinitionSpec {
		sp := DefinitionSpec{}
		sp.Code = CodeSource{Kind: CodeSourceGit, Git: &GitSource{
			URL: url, Revision: "9f1c0a7b6d4e2f8a3b5c7d9e1f0a2b4c6d8e0f13",
		}}
		sp.Runtime = RuntimeSelector{Kind: RuntimeCatalog, Ref: "python-3.12"}
		sp.Defaults()
		return sp
	}
	for _, url := range []string{
		"ext::sh -c whoami x@y",
		"fd::17 user@host:repo.git",
		"user@host:path with spaces",
		"user@host:path::still-not-ok",
	} {
		sp := base(url)
		if err := sp.Validate(); err == nil || !strings.Contains(err.Error(), "code.git.url") {
			t.Errorf("%q was accepted; a transport helper executes a command in the clone container", url)
		}
	}
	for _, url := range []string{
		"https://github.com/example/repo.git",
		"ssh://git@github.com/example/repo.git",
		"git@github.com:example/repo.git",
	} {
		sp := base(url)
		if err := sp.Validate(); err != nil && strings.Contains(err.Error(), "code.git.url") {
			t.Errorf("%q was refused: %v", url, err)
		}
	}
}

// TestBothCloneURLDoorsRefuseTheSameThings.
//
// Two findings in one place, both from the 2026-08-03 audit pass, and the shared checker is the fix for
// both.
//
// The first is that there were two doors and only one had audit SEC-6's allowlist. A definition's
// `code.git.url` was anchored; a *library repository's* URL kept the pre-SEC-6 test — "contains an @" —
// which accepts `ext::sh -c 'anything' x@y`. That was survivable while the definition side was checked
// after the copy, and it stopped being survivable when the repository became the authoritative source
// of the clone URL: the weaker check had become the one that mattered.
//
// The second is that neither door refused a token. `https://<token>@host/repo` is what a forge prints
// beside "clone with a personal access token", and krow keeps that string in SQLite, mirrors it into a
// ConfigMap and hands it to the clone container as a plain environment variable — so a value the
// product promises never to store in the clear was stored in the clear, five times over, through a
// text field. Over ssh the same shape is a *login* and is fine, which is why the rule is not "no
// userinfo".
func TestBothCloneURLDoorsRefuseTheSameThings(t *testing.T) {
	refused := []string{
		// SEC-6's shapes, now refused at the repository door too.
		"ext::sh -c whoami x@y",
		"fd::17 user@host:repo.git",
		"user@host:path with spaces",
		// A token in the URL, in both the forms a forge actually prints.
		"https://ghp_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA@github.com/example/repo.git",
		"https://oauth2:ghp_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA@gitlab.com/example/repo.git",
		// A password over ssh is a secret even though a bare login is not.
		"ssh://git:hunter2@github.com/example/repo.git",
	}
	// Deliberately *not* refused: `https://github.com` with no path is not a repository, and it fails at
	// clone time with git's own message. Tightening that here would be a usability rule wearing a
	// security fix's clothes, and this checker's whole value is that both doors agree on one short rule.
	accepted := []string{
		"https://github.com/example/repo.git",
		"ssh://git@github.com/example/repo.git",
		"git@github.com:example/repo.git",
	}

	for _, raw := range refused {
		if problem := CheckCloneURL(raw); problem == "" {
			t.Errorf("CheckCloneURL(%q) accepted it", raw)
		}
		p := ProjectSpec{URL: raw}
		if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "url") {
			t.Errorf("a repository with URL %q was accepted: %v", raw, err)
		}
	}
	for _, raw := range accepted {
		if problem := CheckCloneURL(raw); problem != "" {
			t.Errorf("CheckCloneURL(%q) refused it: %s", raw, problem)
		}
		p := ProjectSpec{URL: raw}
		if err := p.Validate(); err != nil && strings.Contains(err.Error(), "url") {
			t.Errorf("a repository with URL %q was refused: %v", raw, err)
		}
	}
	// And the refusal has to name the answer, not just the problem: somebody pasting the URL their
	// forge gave them needs to be told where the token goes instead.
	problem := CheckCloneURL("https://tok@github.com/example/repo.git")
	for _, want := range []string{"git-token", "credential"} {
		if !strings.Contains(problem, want) {
			t.Errorf("the refusal does not mention %q: %s", want, problem)
		}
	}
}

func TestLabelsAreNormalisedAndRefusedByShape(t *testing.T) {
	got, bad := NormaliseTags("Nightly, finance  nightly\nETL-v2")
	if bad != "" || strings.Join(got, ",") != "etl-v2,finance,nightly" {
		t.Errorf("NormaliseTags = %v, bad %q", got, bad)
	}
	if _, bad := NormaliseTags("ok, not_a_label"); bad != "not_a_label" {
		t.Errorf("an invalid label was not reported: %q", bad)
	}
}

// ParameterJSON gives a declared type back to a value the launch form carried as a string: the AWX
// survey parity a migrated playbook depends on.
func TestParameterJSONIsTypedByTheDeclaration(t *testing.T) {
	for _, tc := range []struct {
		t          ParameterType
		value, out string
	}{
		{ParameterTypeBool, "false", `{"p":false}`},
		{ParameterTypeBool, "True", `{"p":true}`},
		{ParameterTypeInt, "5", `{"p":5}`},
		{ParameterTypeInt, "-3", `{"p":-3}`},
		{ParameterTypeString, "false", `{"p":"false"}`},
		{ParameterTypeChoice, "5", `{"p":"5"}`},
		{"", "a \"quoted\" value", `{"p":"a \"quoted\" value"}`},
		// Older than validation: falls back to the string rather than failing the emit.
		{ParameterTypeBool, "maybe", `{"p":"maybe"}`},
	} {
		if got := ParameterJSON(tc.t, "p", tc.value); got != tc.out {
			t.Errorf("ParameterJSON(%s, %q) = %s, want %s", tc.t, tc.value, got, tc.out)
		}
	}
}
