package ui

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"krow/internal/archive"
	"krow/internal/krow/catalog"
	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// The pipeline view, through the mux: the routes, the guard in front of them and the run page that
// carries the block. A fragment tested by calling its handler has untested middleware.

// pipelineArchive holds one run, found by id or by its Job's name — what executionByRef asks.
type pipelineArchive struct {
	oneRunArchive
}

func (a pipelineArchive) Get(_ context.Context, id string) (archive.Execution, error) {
	if id != a.run.ID {
		return archive.Execution{}, archive.ErrNotFound
	}
	return a.run, nil
}

func (a pipelineArchive) List(_ context.Context, q archive.ExecutionQuery) (archive.ExecutionPage, error) {
	if q.JobName == a.run.JobName {
		// Shallow, like the real store's List: no child rows. A page resolved by Job name that drew its
		// tiles from this would have no steps — the bug this fake is shaped to catch.
		shallow := a.run
		shallow.Steps = nil
		return archive.ExecutionPage{Items: []archive.Execution{shallow}}, nil
	}
	return archive.ExecutionPage{}, nil
}

// sectionLogs is a bundle of several sections, in run order.
type sectionLogs struct {
	order  []string
	bodies map[string]string
}

func (l sectionLogs) Bundle(context.Context, string) (archive.LogBundle, error) {
	b := archive.LogBundle{}
	for _, c := range l.order {
		b.Sections = append(b.Sections, archive.LogSection{Container: c, IsInit: c != "main", Length: int64(len(l.bodies[c]))})
	}
	return b, nil
}

func (l sectionLogs) Open(_ context.Context, _, container string) (io.ReadCloser, error) {
	body, ok := l.bodies[container]
	if !ok {
		return nil, archive.ErrNotFound
	}
	return io.NopCloser(strings.NewReader(body)), nil
}

// A fleet update as the default callback prints it with colour forced: a play for the bastion, then a
// `serial: 1` play that prints its header and its tasks again for each node. "Upgrade" is an
// include_role — a header and no host line. One line of output must never reach the page as markup.
const pipelinePlay = "PLAY [Outside] ****\n" + // 0
	"TASK [Gathering Facts] ****\n" + // 1
	"\x1b[0;32mok: [bastion]\x1b[0m\n" +
	"TASK [Upgrade] ****\n" + // 3
	"included: /work/roles/upgrade/tasks/main.yml for bastion\n" +
	"TASK [apt] ****\n" + // 5
	"\x1b[0;33mchanged: [bastion]\x1b[0m\n" +
	"PLAY [Nodes] ****\n" + // 7
	"TASK [Upgrade] ****\n" +
	"TASK [apt] ****\n" + // 9
	"\x1b[0;32mok: [node-1]\x1b[0m\n" +
	"TASK [reboot] ****\n" +
	"skipping: [node-1]\n" +
	"PLAY [Nodes] ****\n" + // 13
	"TASK [Upgrade] ****\n" +
	"TASK [apt] ****\n" + // 15
	"\x1b[0;31mfatal: [node-2]: UNREACHABLE! => {\"msg\": \"<script>alert(1)</script>\"}\x1b[0m\n" +
	"TASK [reboot] ****\n" +
	"skipping: [node-2]\n" +
	"PLAY RECAP ****\n" +
	"bastion : ok=2 changed=1 unreachable=0 failed=0\n"

func pipelineServer(t *testing.T, runtime string, run archive.Execution, logs sectionLogs) (*Server, http.Handler, string) {
	t.Helper()
	s, st, _ := templateServer(t)
	d := model.Definition{Spec: minimalSpec()}
	d.Spec.Runtime.Ref = runtime
	d.Name, d.Namespace, d.Organisation = "converge", testNamespace, "acme"
	created, err := st.Create(t.Context(), d)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	run.SourceKind, run.SourceKey, run.SourceName = archive.SourceKindDefinition, created.UID, "converge"
	s.Arc = pipelineArchive{oneRunArchive{run: run}}
	s.Logs = logs
	return s, s.Guard(s.Routes()), created.UID
}

func playbookRun() archive.Execution {
	t0 := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { v := t0.Add(d); return &v }
	zero, two := int32(0), int32(2)
	return archive.Execution{
		ID: "e1", JobName: "krow-converge-1", PodName: "krow-converge-1-abcde", Namespace: testNamespace,
		CreatedAt: t0, Phase: archive.PhaseFailed, ExitCode: &two, FailedContainer: "main",
		LogState: archive.LogStateStored,
		Steps: []archive.Step{
			{Container: "git-clone", IsInit: true, State: archive.StepSucceeded, ExitCode: &zero, StartedAt: at(0), FinishedAt: at(4 * time.Second)},
			{Container: "main", State: archive.StepFailed, ExitCode: &two, StartedAt: at(5 * time.Second), FinishedAt: at(65 * time.Second)},
		},
	}
}

func TestAPlaybookIsDrawnAsItsPlaysWithTheBatchesMerged(t *testing.T) {
	_, h, _ := pipelineServer(t, "ansible-2.21", playbookRun(), sectionLogs{
		order:  []string{"git-clone", "main"},
		bodies: map[string]string{"git-clone": "Cloning into '/krow/code'...\n", "main": pipelinePlay},
	})

	w := get(h, "/executions/krow-converge-1")
	if w.Code != http.StatusOK {
		t.Fatalf("run page: %d %s", w.Code, w.Body.String())
	}
	page := w.Body.String()
	for _, want := range []string{
		`id="pipeline"`, ">Clone<", ">Playbook<", "4.0s", "1m 0s",
		// Two plays, the second's two batches one tile.
		">Outside<", ">Nodes<", ">×2<",
		// apt ran in both batches: one line, the worst host first.
		">apt<", ">1 unreachable<", ">1 ok<", ">Gathering Facts<",
		// reboot was skipped everywhere: folded under a count.
		">reboot<", "1 skipped",
		// A step's tile filters the sections; a stage's and a task's fetch their lines.
		`data-filter="git-clone"`, `data-section="git-clone"`, `id="pipeline-log"`,
		`/executions/e1/steps/main?stage=1&amp;task=0`, `/executions/e1/steps/main?stage=1"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the run page lacks %q", want)
		}
	}
	// The include has no tile, nor a line in the list: it would wait forever.
	if strings.Contains(page, ">Upgrade<") {
		t.Error("the include_role was drawn as a task")
	}
	if strings.Count(page, ">Nodes<") != 1 || strings.Count(page, ">apt<") != 2 {
		t.Errorf("the batches were not merged: %d Nodes, %d apt", strings.Count(page, ">Nodes<"), strings.Count(page, ">apt<"))
	}
	// The sections are still on the page: nothing selected is the whole output.
	if !strings.Contains(page, "Cloning into") {
		t.Error("the clone's section is gone from the run page")
	}

	// One merged task's lines: both batches' apt, nothing else — colours rendered, markup escaped.
	w = get(h, "/executions/e1/steps/main?stage=1&task=0")
	if w.Code != http.StatusOK {
		t.Fatalf("task log: %d %s", w.Code, w.Body.String())
	}
	panel := w.Body.String()
	if !strings.Contains(panel, "node-1") || !strings.Contains(panel, "UNREACHABLE") ||
		strings.Contains(panel, "reboot") || strings.Contains(panel, "bastion") || strings.Contains(panel, "PLAY RECAP") {
		t.Errorf("the task's lines are not exactly both batches' apt:\n%s", panel)
	}
	if !strings.Contains(panel, "term-fg31") {
		t.Error("the ANSI red was not rendered")
	}
	if strings.Contains(panel, "<script>") {
		t.Fatal("a job's output reached the page as markup")
	}

	// A stage's lines: both batches, not the other play, not the recap.
	panel = get(h, "/executions/e1/steps/main?stage=1").Body.String()
	if strings.Count(panel, "PLAY [Nodes]") != 2 || strings.Contains(panel, "Outside") || strings.Contains(panel, "PLAY RECAP") {
		t.Errorf("the stage's lines are not exactly its two batches:\n%s", panel)
	}

	for _, q := range []string{"stage=9", "stage=1&task=9", "stage=x"} {
		if w := get(h, "/executions/e1/steps/main?"+q); w.Code != http.StatusNotFound {
			t.Errorf("%s answered %d, want 404", q, w.Code)
		}
	}
}

// A script is one tile however many commands it runs — unless it says where its stages are, with the
// ::group:: markers GitHub Actions reads. The last group is where a failed script stopped.
func TestAScriptsGroupsAreItsStages(t *testing.T) {
	run := playbookRun()
	_, h, _ := pipelineServer(t, "python-3.12", run, sectionLogs{
		order: []string{"git-clone", "main"},
		bodies: map[string]string{"git-clone": "Cloning\n", "main": "start\n::group::Extract\nrows=10\n::endgroup::\n" +
			"::group::Load\n::group::nested\n::endgroup::\nboom\n"},
	})
	page := get(h, "/executions/krow-converge-1").Body.String()
	for _, want := range []string{">Run<", ">Extract<", ">Load<", `/executions/e1/steps/main?stage=1"`} {
		if !strings.Contains(page, want) {
			t.Errorf("the run page lacks %q", want)
		}
	}
	if strings.Contains(page, ">nested<") {
		t.Error("a nested group became a stage")
	}
	panel := get(h, "/executions/e1/steps/main?stage=0").Body.String()
	if !strings.Contains(panel, "rows=10") || strings.Contains(panel, "boom") || strings.Contains(panel, "start") ||
		strings.Contains(panel, "<details") {
		t.Errorf("the group's lines are not exactly Extract's:\n%s", panel)
	}

	// Without markers, one tile: no stage row at all.
	_, h, _ = pipelineServer(t, "python-3.12", run, sectionLogs{
		order: []string{"git-clone", "main"}, bodies: map[string]string{"git-clone": "Cloning\n", "main": "a\nb\nc\n"},
	})
	if page := get(h, "/executions/krow-converge-1").Body.String(); strings.Contains(page, "?stage=") {
		t.Error("a script without groups was cut in stages")
	}
}

// A run with one step gets no block: a row of one tile says nothing the phase badge has not.
func TestASingleStepRunHasNoPipelineBlock(t *testing.T) {
	run := playbookRun()
	run.Steps = run.Steps[1:]
	_, h, _ := pipelineServer(t, "python-3.12", run, sectionLogs{
		order: []string{"main"}, bodies: map[string]string{"main": "hello\n"},
	})
	w := get(h, "/executions/krow-converge-1")
	if w.Code != http.StatusOK {
		t.Fatalf("run page: %d", w.Code)
	}
	if strings.Contains(w.Body.String(), `id="pipeline"`) {
		t.Error("a single-step run drew the pipeline block")
	}
}

// Logs we lost are not "no logs": the tiles still show what each step did, say the output is gone, and
// the panel says why in one line.
func TestStepsWhoseLogsWereLostSaySo(t *testing.T) {
	run := playbookRun()
	run.LogState = archive.LogStateMissing
	_, h, _ := pipelineServer(t, "python-3.12", run, sectionLogs{})
	page := get(h, "/executions/krow-converge-1").Body.String()
	if strings.Count(page, "no logs") != 2 {
		t.Errorf("want both steps marked as having lost their output:\n%s", page)
	}
	w := get(h, "/executions/e1/steps/main")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Logs lost") {
		t.Errorf("panel: %d %s", w.Code, w.Body.String())
	}
}

// The panel shows what a job printed, and a job can print its own mounted credential: another
// organisation's run is not found, exactly as on the run page and the download route.
func TestTheStepLogRouteRefusesAnotherOrganisationsRun(t *testing.T) {
	st := scopedStore(t)
	d := model.Definition{Spec: minimalSpec()}
	d.Name, d.Namespace, d.Organisation = "theirs", testNamespace, "org-b"
	created, err := st.Create(t.Context(), d)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	s, r := requestAs(t, member("org-a"))
	s.Defs = st
	s.Arc = pipelineArchive{oneRunArchive{run: archive.Execution{
		ID: "e1", SourceKind: archive.SourceKindDefinition, SourceKey: created.UID, LogState: archive.LogStateStored,
	}}}
	s.Logs = sectionLogs{order: []string{"main"}, bodies: map[string]string{"main": "the token is hunter2\n"}}

	req := httptest.NewRequestWithContext(r.Context(), http.MethodGet, "/executions/e1/steps/main", nil)
	req.SetPathValue("ref", "e1")
	req.SetPathValue("container", "main")
	w := httptest.NewRecorder()
	s.stepLog(w, req)
	if w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "hunter2") {
		t.Fatalf("another organisation's step log answered %d: %s", w.Code, w.Body.String())
	}
}

// liveStepsFake is a run in progress: a LiveLogs that also reads steps.
type liveStepsFake struct {
	refusingLive
	stream port.LiveStream
}

func (l liveStepsFake) Steps(context.Context, string, string) (port.LiveStream, error) {
	return l.stream, nil
}

func (l liveStepsFake) StepLog(context.Context, string, string, string, int64) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("pip install -r requirements.txt\n")), nil
}

// While a run is in progress the tiles poll; the answer that finds it over carries no trigger, so the
// polling stops by itself.
func TestTheLiveTilesPollUntilTheRunIsOver(t *testing.T) {
	s, h, uid := pipelineServer(t, "python-3.12", archive.Execution{ID: "archived-elsewhere"}, sectionLogs{})
	zero := int32(0)
	stream := port.LiveStream{Pod: "krow-converge-2-xyz", DefinitionID: uid, Steps: []archive.Step{
		{Container: "git-clone", IsInit: true, State: archive.StepSucceeded, ExitCode: &zero},
		{Container: "deps", IsInit: true, State: archive.StepRunning},
		{Container: "main", State: archive.StepWaiting},
	}}
	s.Live = liveStepsFake{stream: stream}

	w := get(h, "/executions/krow-converge-2/pipeline")
	if w.Code != http.StatusOK {
		t.Fatalf("tiles: %d %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, `hx-trigger="every 3s"`) || !strings.Contains(body, "animate-spin") {
		t.Errorf("a run in progress: no poll, or no running tile:\n%s", body)
	}
	// htmx hands hx-select down to descendants. Without hx-disinherit a request from inside the poll
	// inherited "#pipeline-tiles" and swapped nothing: the live tiles were drawn and could not be read.
	// The dots in the title are refreshed by the same poll.
	if !strings.Contains(body, `hx-disinherit="*"`) || !strings.Contains(body, `id="pipeline-dots"`) {
		t.Errorf("the poll would leak its hx-select into the tiles, or leave the title's dots stale:\n%s", body)
	}
	// The step not started yet is the output the page follows; the running init step opens a snapshot.
	if strings.Contains(body, "/steps/main") || !strings.Contains(body, `data-filter="live"`) ||
		!strings.Contains(body, "/executions/krow-converge-2/steps/deps") {
		t.Errorf("log links on the wrong tiles:\n%s", body)
	}
	if w := get(h, "/executions/krow-converge-2/steps/deps"); !strings.Contains(w.Body.String(), "pip install") {
		t.Errorf("live step panel: %d %s", w.Code, w.Body.String())
	}

	stream.Done = true
	s.Live = liveStepsFake{stream: stream}
	if body := get(h, "/executions/krow-converge-2/pipeline").Body.String(); strings.Contains(body, "hx-trigger") {
		t.Error("the tiles of a finished run still poll")
	}

	// Not the reader's run: not found, like the live stream.
	stream.DefinitionID = "someone-elses"
	s.Live = liveStepsFake{stream: stream}
	if w := get(h, "/executions/krow-converge-2/steps/deps"); w.Code != http.StatusNotFound {
		t.Errorf("a run of an unknown definition answered %d, want 404", w.Code)
	}
}

func TestRenderLogFoldsGroupsAndEscapesEverything(t *testing.T) {
	out := renderLog([]byte("before\n::group::Install <b>deps</b>\n\x1b[32mok\x1b[0m\n::endgroup::\n" +
		"::endgroup::\n##[group]Open\n<img src=x onerror=alert(1)>\n"))
	for _, want := range []string{
		`<details class="log-group"><summary>Install &lt;b&gt;deps&lt;/b&gt;</summary>`,
		`term-fg32`, "<summary>Open</summary>",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered log lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "<img") || strings.Contains(out, "::endgroup::") {
		t.Errorf("markup or a stray marker got through:\n%s", out)
	}
	// Two groups opened, both closed — the second one by the end of the output.
	if strings.Count(out, "<details") != 2 || strings.Count(out, "</details>") != 2 {
		t.Errorf("unbalanced groups:\n%s", out)
	}
}

// A failed run opens on where it stopped, whatever cut the main step: the last task a host failed in
// for a playbook, the last ::group:: for a script, the failing container for a pod with neither — an
// observed runner's, which has no definition and so no task hint. A run that succeeded opens on all of it.
func TestAFailedRunOpensOnWhereItStopped(t *testing.T) {
	play := sectionLogs{
		order:  []string{"git-clone", "main"},
		bodies: map[string]string{"git-clone": "Cloning\n", "main": pipelinePlay},
	}
	// apt, in the Nodes play: node-2 was unreachable there, after bastion's earlier tasks went fine.
	if page := get(pipelineHandler(t, "ansible-2.21", playbookRun(), play), "/executions/krow-converge-1").Body.String(); !strings.Contains(page, `data-focus="stage:1:0"`) {
		t.Error("a failed playbook did not open on the task that failed")
	}

	script := sectionLogs{order: []string{"git-clone", "main"}, bodies: map[string]string{
		"git-clone": "Cloning\n", "main": "::group::Extract\nrows=10\n::endgroup::\n::group::Load\nboom\n",
	}}
	if page := get(pipelineHandler(t, "python-3.12", playbookRun(), script), "/executions/krow-converge-1").Body.String(); !strings.Contains(page, `data-focus="stage:1"`) {
		t.Error("a failed script did not open on its last group")
	}

	ok := playbookRun()
	ok.Phase, ok.FailedContainer = archive.PhaseSucceeded, ""
	ok.Steps[1].State = archive.StepSucceeded
	if page := get(pipelineHandler(t, "python-3.12", ok, script), "/executions/krow-converge-1").Body.String(); strings.Contains(page, "data-focus") {
		t.Error("a run that succeeded opened on a tile")
	}

	// An ARC runner's pod, as the watcher archives it: no definition, containers krow did not name.
	zero, one := int32(0), int32(1)
	runner := archive.Execution{
		ID: "e1", JobName: "krow-converge-1", PodName: "arc-runner-x7k2p", Namespace: testNamespace,
		CreatedAt: time.Now(), Phase: archive.PhaseFailed, ExitCode: &one, FailedContainer: "runner",
		LogState: archive.LogStateStored,
		Steps: []archive.Step{
			{Container: "init-dind-externals", IsInit: true, State: archive.StepSucceeded, ExitCode: &zero},
			{Container: "runner", State: archive.StepFailed, ExitCode: &one},
		},
	}
	s, _, _ := pipelineServer(t, "python-3.12", runner, sectionLogs{
		order:  []string{"init-dind-externals", "runner"},
		bodies: map[string]string{"init-dind-externals": "copied\n", "runner": "Running job: build\n##[group]Run make\n##[endgroup]\n"},
	})
	runner.SourceKind, runner.SourceKey, runner.SourceName = archive.SourceKindObserved, "", ""
	s.Arc = pipelineArchive{oneRunArchive{run: runner}}
	page := get(s.Guard(s.Routes()), "/executions/krow-converge-1").Body.String()
	if !strings.Contains(page, `data-focus="step:runner"`) || !strings.Contains(page, `data-filter="runner"`) {
		t.Error("an observed runner's failed run did not open on its failing container")
	}
	if strings.Contains(page, "data-hosts") || strings.Contains(page, "?stage=") {
		t.Error("an observed runner's run grew stages or hosts it has no hint for")
	}
}

func pipelineHandler(t *testing.T, runtime string, run archive.Execution, logs sectionLogs) http.Handler {
	t.Helper()
	_, h, _ := pipelineServer(t, runtime, run, logs)
	return h
}

// One host's view: in every task that named it, the header and its own lines — a multi-line failure
// whole, another host's lines between them dropped — and nothing of a batch it was not in.
func TestAHostsTileShowsItsLinesAcrossEveryTask(t *testing.T) {
	h := pipelineHandler(t, "ansible-2.21", playbookRun(), sectionLogs{
		order:  []string{"git-clone", "main"},
		bodies: map[string]string{"git-clone": "Cloning\n", "main": pipelinePlay},
	})
	page := get(h, "/executions/krow-converge-1").Body.String()
	for _, want := range []string{"data-hosts", ">bastion<", ">node-1<", ">node-2<", `/executions/e1/steps/main?host=node-2"`} {
		if !strings.Contains(page, want) {
			t.Errorf("the run page lacks %q", want)
		}
	}

	panel := get(h, "/executions/e1/steps/main?host=node-1").Body.String()
	for _, want := range []string{"TASK [apt]", "node-1", "TASK [reboot]", "skipping: [node-1]", ">2 tasks<"} {
		if !strings.Contains(panel, want) {
			t.Errorf("node-1's lines lack %q:\n%s", want, panel)
		}
	}
	for _, not := range []string{"node-2", "bastion", "PLAY", "Gathering Facts"} {
		if strings.Contains(panel, not) {
			t.Errorf("node-1's lines hold %q:\n%s", not, panel)
		}
	}
	panel = get(h, "/executions/e1/steps/main?host=node-2").Body.String()
	if !strings.Contains(panel, "UNREACHABLE") || strings.Contains(panel, "<script>") {
		t.Errorf("node-2's failure is missing or reached the page as markup:\n%s", panel)
	}
	for _, q := range []string{"host=nobody", "host="} {
		if w := get(h, "/executions/e1/steps/main?"+q); w.Code != http.StatusNotFound {
			t.Errorf("%s answered %d, want 404", q, w.Code)
		}
	}
}

// Nothing in the pipeline knows Ansible: a runtime whose descriptor calls its units of work and their
// targets something else entirely — a Terraform-shaped apply, one unit per module, one line per resource
// — is cut, opened on its failure and viewed per target by the same code.
func TestAnyRuntimesTaskHintGetsTheSameView(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "..", "catalog", "python-3.12.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	desc := strings.Replace(string(src), "name: python-3.12", "name: apply-test", 1)
	desc = strings.Replace(desc, "  logs:\n", `  logs:
    tasks:
      startPattern: '^== module\.(?P<name>\S+) =='
      hostPattern: '^(?P<host>[a-z_]+\.[a-z_]+): (?P<status>Unchanged|Modified|Created|Error)'
      statuses: {Unchanged: ok, Modified: changed, Created: changed, Error: failed}
`, 1)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "apply-test.yaml"), []byte(desc), 0o600); err != nil {
		t.Fatal(err)
	}
	loader := catalog.NewLoader(dir)
	if _, err := loader.Reload(); err != nil {
		t.Fatalf("load the test descriptor: %v", err)
	}
	s, _, _ := pipelineServer(t, "apply-test", playbookRun(), sectionLogs{
		order: []string{"git-clone", "main"},
		bodies: map[string]string{"git-clone": "Cloning\n", "main": "== module.network ==\n" +
			"aws_vpc.main: Unchanged\naws_subnet.a: Modified\n== module.compute ==\n" +
			"aws_instance.web: Error\n  creating instance: quota exceeded\naws_subnet.a: Unchanged\n"},
	})
	s.Catalog = loader
	h := s.Guard(s.Routes())
	page := get(h, "/executions/krow-converge-1").Body.String()
	for _, want := range []string{">network<", ">compute<", `data-focus="stage:0:1"`, ">aws_instance.web<", "data-hosts"} {
		if !strings.Contains(page, want) {
			t.Errorf("the run page lacks %q", want)
		}
	}
	panel := get(h, "/executions/e1/steps/main?host=aws_instance.web").Body.String()
	if !strings.Contains(panel, "quota exceeded") || strings.Contains(panel, "aws_subnet") {
		t.Errorf("the resource's lines are not exactly its own:\n%s", panel)
	}
}
