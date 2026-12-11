package watch

import (
	"os"
	"strings"
	"testing"
)

func feedAll(t *testing.T, text string) *forgeRunParser {
	t.Helper()
	p := &forgeRunParser{}
	for _, line := range strings.Split(text, "\n") {
		p.Feed(line)
	}
	return p
}

// The shape ARC's runner 2.338 prints, cut down from a real organisation-scoped run. The repository is
// the first one in the github context; the nested one in the event payload and the line a step
// printed afterwards are both ignored.
func TestARunnersOutputNamesItsRepositoryAndRun(t *testing.T) {
	b, err := os.ReadFile("testdata/arc-runner-2.338.txt")
	if err != nil {
		t.Fatal(err)
	}
	run, ok := feedAll(t, string(b)).Run()
	if !ok {
		t.Fatal("no run read from a runner's output that names one")
	}
	if want := "cairncloud/cairn-helm-chart · ci #22 · helm"; run.Name != want {
		t.Errorf("name = %q, want %q", run.Name, want)
	}
	if want := "https://github.com/cairncloud/cairn-helm-chart/actions/runs/45801604487"; run.URL != want {
		t.Errorf("url = %q, want %q", run.URL, want)
	}
}

func TestAnOutputWithoutTheContextNamesNothing(t *testing.T) {
	_, ok := feedAll(t, "√ Connected to GitHub\n2026-11-26 10:29:37Z: Running job: helm\n").Run()
	if ok {
		t.Error("a name was made up from an output that carries no repository")
	}
}

// Every value ends up as text or an href on krow's pages, so each is checked.
func TestValuesThatCannotBeALinkAreDropped(t *testing.T) {
	ctx := func(repo, server, id string) string {
		w := "[WORKER 2026-11-26 10:29:38Z INFO Worker]"
		entry := func(k, v string) string {
			return w + "         {\n" + w + `           "k": "` + k + `",` + "\n" + w + `           "v": "` + v + `"` + "\n" + w + "         },\n"
		}
		return w + " Job message:\n" + w + "  {\n" + w + `     "github": {` + "\n" + w + `       "d": [` + "\n" +
			entry("repository", repo) + entry("server_url", server) + entry("run_id", id) +
			w + "       ]\n" + w + "     }\n" + w + "  }.\n"
	}
	if _, ok := feedAll(t, ctx("not a repo", "https://github.com", "1")).Run(); ok {
		t.Error("a repository that is not owner/name was accepted")
	}
	run, ok := feedAll(t, ctx("o/r", "javascript:alert(1)", "1")).Run()
	if !ok || run.URL != "" || run.Name != "o/r" {
		t.Errorf("a non-https server became a link: %+v", run)
	}
	run, _ = feedAll(t, ctx("o/r", "https://ghe.example.com/", "12x")).Run()
	if run.URL != "https://ghe.example.com/o/r/actions" {
		t.Errorf("a run id that is not digits reached the link: %q", run.URL)
	}
}

// Through the archiver: an observed runner's row is named by its output, which beats the configured
// repository link; a krow-authored job printing the same lines is not renamed by them.
func TestTheArchiverNamesAnObservedRunFromItsOutput(t *testing.T) {
	b, err := os.ReadFile("testdata/arc-runner-2.338.txt")
	if err != nil {
		t.Fatal(err)
	}
	arc := newFakeArchive()
	a := newTestArchiver(t, arc)
	a.Links = ForgeLinks{"arc-runners": "https://github.com/cairncloud"}

	ev := observedEventFor(t, arcRunnerPod(nil), staticLogs{body: string(b)})
	if err := a.OnTerminated(t.Context(), ev); err != nil {
		t.Fatal(err)
	}
	row, _ := arc.row(ev.Execution.PodUID)
	if row.ExternalRunName != "cairncloud/cairn-helm-chart · ci #22 · helm" ||
		row.ExternalRunURL != "https://github.com/cairncloud/cairn-helm-chart/actions/runs/45801604487" {
		t.Errorf("observed row = %q %q", row.ExternalRunName, row.ExternalRunURL)
	}

	own := eventFor(t, terminatedPod(nil), staticLogs{body: string(b)})
	if err := a.OnTerminated(t.Context(), own); err != nil {
		t.Fatal(err)
	}
	if row, _ := arc.row(own.Execution.PodUID); row.ExternalRunName != "" || row.ExternalRunURL != "" {
		t.Errorf("a krow job's output renamed its row: %q %q", row.ExternalRunName, row.ExternalRunURL)
	}
}

// A step shares the runner's stdout and can print lines shaped like the dump. Outside the worker's job
// message they are never read: an output with no job message names nothing, whatever it prints.
func TestLinesOutsideTheJobMessageAreNeverRead(t *testing.T) {
	w := "[WORKER 2026-11-26 10:29:40Z INFO Worker]           "
	spoof := "2026-11-26 10:29:37Z: Running job: helm\n" +
		w + `"k": "repository",` + "\n" + w + `"v": "evil/repo"` + "\n" +
		w + `"k": "server_url",` + "\n" + w + `"v": "https://evil.example"` + "\n"
	if run, ok := feedAll(t, spoof).Run(); ok {
		t.Errorf("lines outside a job message named the run: %+v", run)
	}
}

// The context's key order is the runner's, not ours: an `event` object before `repository` must not
// move the depth the keys are read at.
func TestANestedObjectBeforeTheRepositoryDoesNotMoveTheDepth(t *testing.T) {
	w := "[WORKER 2026-11-26 10:29:38Z INFO Worker]"
	lines := []string{
		w + " Job message:", w + "  {", w + `     "github": {`, w + `       "d": [`, w + "         {",
		w + `           "k": "ref",`, w + `           "v": "refs/heads/main"`, w + "         },", w + "         {",
		w + `           "k": "event",`, w + `           "v": {`,
		w + `                 "k": "repository",`, w + `                 "v": {`,
		w + `                 "k": "workflow",`, w + `                 "v": ".github/workflows/ci.yml"`,
		w + "           }", w + "         },", w + "         {",
		w + `           "k": "repository",`, w + `           "v": "o/r"`, w + "         }",
		w + "       ]", w + "     }", w + "  }.",
	}
	run, ok := feedAll(t, strings.Join(lines, "\n")).Run()
	if !ok || run.Name != "o/r" {
		t.Errorf("run = %+v, %v; want o/r with no workflow", run, ok)
	}
}
