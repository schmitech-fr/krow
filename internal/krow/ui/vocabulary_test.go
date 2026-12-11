package ui

import (
	"regexp"
	"testing"

	"krow/internal/krow/model"
)

// The screens say AWX's words: Template for what runs, Job for a run of it, Preset for a pre-filled form,
// and Launch, Delete, Disable and Enable. The words they replaced are still the
// code's — model.Definition, the archive's occurrences — which is exactly why a rename drifts back: a
// sentence written next to the code reaches for the code's word. Every screen a reader reaches, rendered
// through the real mux. The custom resource keeps its kind, Definition, which is a name in the cluster
// and not a word on the screen; its tooltip is the one place it appears.
func TestTheScreensUseTheConsoleVocabulary(t *testing.T) {
	f := newRoleFixture(t)
	// The navigation, which is where the words are learned.
	nav := f.page(t, model.RoleAuthor, "/")
	// The link's text, after the icon the modern sidebar puts in front of it.
	for href, word := range map[string]string{"/executions": "Jobs", "/jobs": "Templates", "/templates": "Presets"} {
		link := regexp.MustCompile(`(?s)href="` + href + `"[^>]*>\s*(?:<svg[^>]*>.*?</svg>)?\s*` + word + `\s*<`)
		if !link.MatchString(nav) {
			t.Errorf("the sidebar lacks a link to %s saying %s", href, word)
		}
	}
	retired := regexp.MustCompile(`\bDefinitions?\b(?: custom resource)?|\b[Oo]ccurrences?\b|\bForget|\bforgotten\b|>(?:Suspend|Resume)<|>Executions?<|>Run now|>Job templates|>Create job`)
	for _, path := range []string{
		"/", "/jobs", "/executions", "/schedules", "/credentials", "/inventories", "/repositories", "/runtimes",
		"/jobs/nightly", "/jobs/nightly?tab=survey", "/jobs/nightly?tab=schedule", "/jobs/nightly?tab=executions",
		"/jobs/nightly?tab=notifications", "/jobs/nightly?tab=manifest", "/jobs/nightly/edit", "/jobs/nightly/launch",
		"/jobs/new",
	} {
		page := f.page(t, model.RoleAuthor, path)
		for _, m := range retired.FindAllString(page, -1) {
			if m == "Definition custom resource" {
				continue
			}
			t.Errorf("%s says %q", path, m)
		}
	}
}
