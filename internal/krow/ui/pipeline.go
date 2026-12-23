package ui

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	terminal "github.com/buildkite/terminal-to-html/v3"

	"krow/internal/archive"
	"krow/internal/krow/emit"
	"krow/internal/krow/model"
	"krow/internal/krow/port"
	"krow/internal/krow/watch"
)

// The pipeline view: one tile per step of a run, then the main step cut in stages — an Ansible play, a
// ::group:: of a script — and the tasks of the stage that is opened.
//
// **Two levels, never a tile per line of work.** A fleet update is hundreds of tasks — every task again
// for each batch of a `serial` play — and a grid of hundreds of tiles reads as nothing. So the second row
// is the stages, a batch of the same play merged into its first, and a stage's tasks are a list under it,
// shown when the stage is opened, a task repeated by the batches merged into one line. A script is one
// tile however many commands it runs, unless it says where its stages are with ::group::.
//
// **A filter on the output below, not a second copy of it.** A step's tile shows that step's section
// and hides the others; a stage's or a task's shows its lines in place of the sections. Nothing selected
// is the whole output, as the page always was. The block is not drawn at all for a run with a single
// step, where a row of one tile says nothing the phase badge has not.
//
// **It orchestrates nothing.** A step is a container and Kubernetes runs init containers one after
// another; the tiles read the order Kubernetes used, from the pod status (archive.Step), and a task is
// a header in the output the runtime printed (model.TaskHint). Switched off, every job runs the same.
// While a run is in progress the tiles poll the pod — a window, like the live log, that keeps nothing.

// PipelineView is the block.
type PipelineView struct {
	Steps []PipelineTile
	// Stages cut the main step, for a runtime that declares model.TaskHint or output with ::group::
	// markers. Archived runs only: a stage's line range is only final once the output is. A single stage
	// is drawn as its task list alone, a row of one tile saying nothing.
	Stages []PipelineStage
	// Hosts are what the task hint's hostPattern names — Ansible's hosts — each across every task, for a
	// run that reached at least two: one host's view of a fleet run is the question "what happened on
	// node-3", and with one host it is the whole output again.
	Hosts []PipelineTile
	// TasksCut is set when the output had more than model.MaxTasks tasks.
	TasksCut bool
	// Focus is the key of the tile the page opens with: where a run that did not succeed stopped. Empty
	// for a run that succeeded or is in progress — those open on the whole output.
	Focus string
	// Job is the workflow job an ARC runner served, step by step: the block is then the job, and Steps,
	// the pod's containers, are one line under it. Nil for every other run, and for a runner whose output
	// does not say.
	Job *RunnerJobView
	// PollURL is set while the run is in progress: the tiles fetch themselves again.
	PollURL string
}

// Worth says whether the block is drawn at all: more than one step, or stages to show.
func (p PipelineView) Worth() bool { return len(p.Steps) > 1 || len(p.Stages) > 0 || p.Job != nil }

// TaskCount is every task under the stages, for the block's title.
func (p PipelineView) TaskCount() int {
	n := 0
	for _, st := range p.Stages {
		n += len(st.Tasks) + len(st.Skipped)
	}
	return n
}

// PipelineStage is one tile of the second row and the task list it opens.
type PipelineStage struct {
	PipelineTile
	// Tasks are the tasks that did something; Skipped those every host skipped, folded under a count.
	Tasks   []PipelineTile
	Skipped []PipelineTile
}

// PipelineTile is one step, stage or task.
type PipelineTile struct {
	// Key names the tile for pipeline.js, which keeps the selection across the live poll's swaps.
	Key string
	// Stage is the key of the stage whose task list stays open while this tile is selected.
	Stage string
	Label string
	// Detail is the container's name for a step, the hosts for a task: the tooltip.
	Detail   string
	State    string
	Duration string
	Badges   []TileBadge
	// Filter is the section a step's tile narrows the output to, on a page that has the sections.
	Filter string
	// LogURL fetches the tile's lines, shown in place of the sections. Empty when Filter does it, or
	// when there is nothing to open.
	LogURL string
	// NoLogs marks a step that ran and whose output is not in the archive — lost, expired, never
	// captured. Drawn differently from a step that never ran: the two are different facts.
	NoLogs bool
}

// TileBadge is a count on a task tile: "3 ok", "1 failed".
type TileBadge struct {
	Label string
	Tone  string
}

// The tile states. Steps use archive.StepState; tasks add the per-host words of model.TaskStatuses.
const (
	tileSucceeded = string(archive.StepSucceeded)
	tileFailed    = string(archive.StepFailed)
	tileRunning   = string(archive.StepRunning)
	tileWaiting   = string(archive.StepWaiting)
	tileSkipped   = string(archive.StepSkipped)
)

// stepLabel names a container the way a person would name the step. A container this does not know —
// an observed runner pod's, a future one — keeps its own name, which is still the truth.
func stepLabel(container string, playbook bool) string {
	switch container {
	case emit.ContainerClone:
		return "Clone"
	case emit.ContainerDeps:
		return "Dependencies"
	case emit.ContainerRepoVars:
		return "Variables"
	case emit.ContainerMain:
		if playbook {
			return "Playbook"
		}
		return "Run"
	}
	return container
}

func stepDuration(st archive.Step, now time.Time) string {
	if st.StartedAt == nil {
		return ""
	}
	end := now
	if st.FinishedAt != nil {
		end = *st.FinishedAt
	}
	return shortDuration(end.Sub(*st.StartedAt))
}

// stepsFromSections is the fallback for a row archived before steps were: the sections say which
// containers wrote output and FailedContainer which one failed. No durations — the row never had them.
func stepsFromSections(e archive.Execution, sections []archive.LogSection) []archive.Step {
	var out []archive.Step
	seen := false
	for _, sec := range sections {
		st := archive.Step{Container: sec.Container, IsInit: sec.IsInit, State: archive.StepSucceeded}
		if sec.Container == e.FailedContainer {
			st.State, seen = archive.StepFailed, true
		}
		out = append(out, st)
	}
	if e.FailedContainer != "" && !seen {
		out = append(out, archive.Step{Container: e.FailedContainer, State: archive.StepFailed, Reason: e.Reason})
	}
	if e.Phase != archive.PhaseSucceeded && e.FailedContainer == "" && len(out) > 0 {
		// Failed or unknown with no container named: the last one that wrote is the best the row knows.
		out[len(out)-1].State = archive.StepFailed
	}
	return out
}

// stepTile is a step as a tile; the caller says what clicking it shows.
func stepTile(st archive.Step, playbook bool, now time.Time) PipelineTile {
	t := PipelineTile{
		Key:      "step:" + st.Container,
		Label:    stepLabel(st.Container, playbook),
		Detail:   st.Container,
		State:    string(st.State),
		Duration: stepDuration(st, now),
	}
	if st.State == "" {
		t.State = tileWaiting
	}
	switch {
	case st.ExitCode != nil && *st.ExitCode != 0:
		t.Detail += " · exit " + strconv.Itoa(int(*st.ExitCode))
		if st.Reason != "" && st.Reason != "Error" {
			t.Detail += " · " + st.Reason
		}
	case st.Reason != "" && st.Reason != "Completed":
		t.Detail += " · " + st.Reason
	}
	return t
}

// lineRange is lines [from, to) of a section, 0-based.
type lineRange struct{ from, to int }

// stagePart is a stage before it is a tile: what it is called, how many times it ran (a `serial` play
// prints its header once per batch), the lines it covers, and its tasks merged by name.
type stagePart struct {
	name   string
	runs   int
	ranges []lineRange
	tasks  []taskPart
	// state is set for a ::group:: stage, which has no tasks to take a state from.
	state string
}

// taskPart is a task merged across the batches of its play: the counts summed, a host keeping its worst
// outcome, and every range it printed.
type taskPart struct {
	model.Task
	ranges []lineRange
}

// taskStages folds the parser's output into stages. Groups of the same name one after another are the
// batches of one play and become one stage; a task before any group joins the first. A task no host
// line was read for is dropped: in an archived run that is an include_role or include_tasks, whose own
// tasks follow it, and a tile for it would wait forever.
func taskStages(tasks []model.Task, groups []model.TaskGroup) []stagePart {
	var stages []stagePart
	of := make([]int, len(groups))
	for i, g := range groups {
		if n := len(stages); n > 0 && stages[n-1].name == g.Name && i > 0 && of[i-1] == n-1 {
			stages[n-1].runs++
			stages[n-1].ranges = append(stages[n-1].ranges, lineRange{g.StartLine, g.EndLine})
			of[i] = n - 1
			continue
		}
		stages = append(stages, stagePart{name: g.Name, runs: 1, ranges: []lineRange{{g.StartLine, g.EndLine}}})
		of[i] = len(stages) - 1
	}
	if len(stages) == 0 {
		stages = []stagePart{{runs: 1}}
	}
	index := make([]map[string]int, len(stages))
	for _, t := range tasks {
		if len(t.Counts) == 0 || total(t.Counts) == 0 {
			continue
		}
		si := 0
		if t.Group >= 0 && t.Group < len(of) {
			si = of[t.Group]
		}
		st := &stages[si]
		if index[si] == nil {
			index[si] = map[string]int{}
		}
		r := lineRange{t.StartLine, t.EndLine}
		if i, ok := index[si][t.Name]; ok {
			st.tasks[i].merge(t)
			st.tasks[i].ranges = append(st.tasks[i].ranges, r)
			continue
		}
		index[si][t.Name] = len(st.tasks)
		st.tasks = append(st.tasks, taskPart{Task: model.Task{Name: t.Name, Hosts: slices.Clone(t.Hosts), Counts: maps.Clone(t.Counts)}, ranges: []lineRange{r}})
	}
	return stages
}

func total(counts map[string]int) int {
	n := 0
	for _, c := range counts {
		n += c
	}
	return n
}

// merge adds another run of the same task: a host seen again keeps its worst outcome and is counted once.
func (t *taskPart) merge(o model.Task) {
	for st, n := range o.Counts {
		t.Counts[st] += n
	}
	for _, h := range o.Hosts {
		i := slices.IndexFunc(t.Hosts, func(x model.TaskHost) bool { return x.Host == h.Host })
		switch {
		case i < 0 && len(t.Hosts) < model.MaxTaskHosts:
			t.Hosts = append(t.Hosts, h)
		case i >= 0:
			worse, lesser := h.Status, t.Hosts[i].Status
			if slices.Index(model.TaskStatuses, lesser) > slices.Index(model.TaskStatuses, worse) {
				worse, lesser = lesser, worse
			}
			t.Hosts[i].Status = worse
			t.Counts[lesser]--
		}
	}
}

// groupStages cuts output into its top-level ::group:: sections, for a runtime with no task hint. The
// last one takes the step's state when the step did not succeed — it is where the script stopped — and
// the others succeeded, having been left. Fewer than two groups is no stages: one says nothing.
func groupStages(r io.Reader, stepState string) ([]stagePart, error) {
	var stages []stagePart
	depth, n := 0, 0
	err := eachLine(r, func(line []byte) {
		defer func() { n++ }()
		text := strings.TrimRight(stripANSI(line), "\r")
		if title, ok := groupStart(text); ok {
			// The lines inside the markers, not the markers: a stage's lines rendered with its own
			// ::group:: around them would be one folded title and nothing else.
			if depth == 0 && len(stages) < model.MaxTasks {
				stages = append(stages, stagePart{name: title, runs: 1, ranges: []lineRange{{n + 1, -1}}})
			}
			depth++
			return
		}
		if (text == "::endgroup::" || text == "##[endgroup]") && depth > 0 {
			if depth--; depth == 0 && len(stages) > 0 {
				stages[len(stages)-1].ranges[0].to = n
			}
		}
	})
	if err != nil || len(stages) < 2 {
		return nil, err
	}
	for i := range stages {
		if stages[i].ranges[0].to < 0 {
			stages[i].ranges[0].to = n
		}
		stages[i].state = tileSucceeded
	}
	if stepState != tileSucceeded {
		stages[len(stages)-1].state = stepState
	}
	return stages, nil
}

// stageTiles turns the stages into tiles, with logURL the main section's and the stage and task
// indexes as its query.
func stageTiles(stages []stagePart, logURL string) []PipelineStage {
	var out []PipelineStage
	for si, sp := range stages {
		key := "stage:" + strconv.Itoa(si)
		st := PipelineStage{PipelineTile: PipelineTile{
			Key: key, Stage: key, Label: sp.name, State: sp.state,
			LogURL: logURL + "?stage=" + strconv.Itoa(si),
		}}
		worst := -1
		count := map[string]int{}
		for ti, tp := range sp.tasks {
			tile := taskTile(tp.Task, key, logURL+"?stage="+strconv.Itoa(si)+"&task="+strconv.Itoa(ti))
			tile.Key = key + ":" + strconv.Itoa(ti)
			count[tile.State]++
			if i := slices.Index(model.TaskStatuses, tile.State); i > worst {
				worst = i
			}
			if tile.State == model.TaskSkipped {
				st.Skipped = append(st.Skipped, tile)
			} else {
				st.Tasks = append(st.Tasks, tile)
			}
		}
		if st.State == "" {
			st.State = model.TaskSkipped
			if worst >= 0 {
				st.State = model.TaskStatuses[worst]
			}
		}
		if sp.runs > 1 {
			st.Badges = append(st.Badges, TileBadge{Label: "×" + strconv.Itoa(sp.runs), Tone: "muted"})
		}
		for _, s := range []string{model.TaskFailed, model.TaskUnreachable, model.TaskChanged} {
			if n := count[s]; n > 0 {
				st.Badges = append(st.Badges, TileBadge{Label: strconv.Itoa(n) + " " + s, Tone: taskTone(s)})
			}
		}
		if n := len(sp.tasks); n > 0 {
			st.Badges = append(st.Badges, TileBadge{Label: strconv.Itoa(n) + " " + plural(n, "task", "tasks"), Tone: "muted"})
		}
		if st.Label == "" {
			st.Label = "Tasks"
		}
		out = append(out, st)
	}
	return out
}

// taskTile is a task as a tile: its worst host outcome, a badge per non-zero count, the hosts in the
// tooltip.
func taskTile(t model.Task, stage, logURL string) PipelineTile {
	tile := PipelineTile{Label: t.Name, Stage: stage, State: t.Status(), LogURL: logURL}
	if tile.State == "" {
		tile.State = tileWaiting
	}
	for _, st := range []string{model.TaskFailed, model.TaskUnreachable, model.TaskChanged, model.TaskOK, model.TaskSkipped} {
		if n := t.Counts[st]; n > 0 {
			tile.Badges = append(tile.Badges, TileBadge{Label: strconv.Itoa(n) + " " + st, Tone: taskTone(st)})
		}
	}
	var hosts []string
	for _, h := range t.Hosts {
		hosts = append(hosts, h.Host+": "+h.Status)
	}
	tile.Detail = strings.Join(hosts, "\n")
	return tile
}

func taskTone(status string) string {
	switch status {
	case model.TaskFailed, model.TaskUnreachable:
		return "fail"
	case model.TaskChanged:
		return "warn"
	case model.TaskOK:
		return "ok"
	}
	return "muted"
}

// runtimeOf is the catalog runtime a run's definition names, when there still is one. Scoped like
// every other definition read; false for a deleted definition, a custom image or a runtime that left
// the catalog — and the view then has steps and no tasks, which is still true.
func (s *Server) runtimeOf(r *http.Request, e archive.Execution) (model.RuntimeDescriptor, bool) {
	if e.SourceKind != archive.SourceKindDefinition || e.SourceKey == "" || s.Catalog == nil {
		return model.RuntimeDescriptor{}, false
	}
	d, err := s.Defs.Get(r.Context(), e.SourceKey, s.scope(r))
	if err != nil || d.Spec.Runtime.Kind != model.RuntimeCatalog {
		return model.RuntimeDescriptor{}, false
	}
	return s.Catalog.Get(d.Spec.Runtime.Ref)
}

// stepLogURL is where a tile's output is fetched from: by execution id for an archived run, so an
// attempt is never confused with another of the same Job, and by Job name for a run in progress, which
// has no id yet.
func stepLogURL(ref, container string) string {
	return "/executions/" + url.PathEscape(ref) + "/steps/" + url.PathEscape(container)
}

// archivedPipeline builds the block for an archived run.
func (s *Server) archivedPipeline(r *http.Request, e archive.Execution) PipelineView {
	var sections []archive.LogSection
	stored := e.LogState == archive.LogStateStored || e.LogState == archive.LogStateTruncated
	if stored {
		if b, err := s.Logs.Bundle(r.Context(), e.ID); err == nil {
			sections = b.Sections
		}
	}
	// e is whole: executionByRef reads the chosen attempt with Get, since List carries no child rows. No
	// steps therefore means a row archived before they were.
	steps := e.Steps
	if len(steps) == 0 {
		steps = stepsFromSections(e, sections)
	}
	written := map[string]bool{}
	for _, sec := range sections {
		written[sec.Container] = true
	}

	var p PipelineView
	var stages []stagePart
	playbook := false
	if written[emit.ContainerMain] {
		stages, p.TasksCut, playbook = s.archivedStages(r, e, mainState(steps))
	}

	now := time.Now()
	for _, st := range steps {
		t := stepTile(st, playbook && st.Container == emit.ContainerMain, now)
		ran := st.ExitCode != nil || st.State == archive.StepRunning || written[st.Container]
		switch {
		case written[st.Container]:
			t.Filter = st.Container
		case ran:
			// It ran and the archive has nothing of it: the run's log state says why, and the tile
			// opens that one line rather than an empty pane.
			t.LogURL, t.NoLogs = stepLogURL(e.ID, st.Container), !stored
		}
		p.Steps = append(p.Steps, t)
	}
	p.Stages = stageTiles(stages, stepLogURL(e.ID, emit.ContainerMain))
	p.Hosts = hostTiles(stages, stepLogURL(e.ID, emit.ContainerMain))
	if e.SourceKind == archive.SourceKindObserved && written[watch.RunnerContainer] {
		if rc, err := s.Logs.Open(r.Context(), e.ID, watch.RunnerContainer); err == nil {
			p.Job = runnerJob(rc, true, e.Phase != archive.PhaseSucceeded, now)
			rc.Close()
		}
	}
	if e.Phase != archive.PhaseSucceeded {
		p.Focus = failureFocus(p)
	}
	return p
}

// failureFocus is the deepest tile that says where a run stopped: the last task a host failed in — the
// one that ended the play, where an earlier failure may have been ignored or rescued — else a stage
// that failed (a script's last ::group::), else a step that failed and has something to show. Nothing
// when no tile failed: a run killed from outside, whose answer is in the phase, not in a tile.
//
// Read from the tiles, so whatever cut the main step — a runtime's task hint, ::group:: markers or
// nothing — and whatever ran it, a definition's pod or an observed runner's, gets the same answer.
func failureFocus(p PipelineView) string {
	failed := func(state string) bool {
		return state == tileFailed || state == model.TaskUnreachable
	}
	for i := len(p.Stages) - 1; i >= 0; i-- {
		for j := len(p.Stages[i].Tasks) - 1; j >= 0; j-- {
			if failed(p.Stages[i].Tasks[j].State) {
				return p.Stages[i].Tasks[j].Key
			}
		}
	}
	for i := len(p.Stages) - 1; i >= 0; i-- {
		if failed(p.Stages[i].State) {
			return p.Stages[i].Key
		}
	}
	for _, t := range p.Steps {
		if failed(t.State) && (t.Filter != "" || t.LogURL != "") {
			return t.Key
		}
	}
	return ""
}

// hostPart is one host across the run: its worst outcome and how many tasks ended in each.
type hostPart struct {
	name   string
	worst  int
	counts map[string]int
}

// hostTiles is every host the stages' tasks name, in the order they first appear — the inventory's,
// as the runtime walks it — with its worst outcome and a badge per failed, unreachable or changed
// count. Fewer than two hosts is no row.
func hostTiles(stages []stagePart, logURL string) []PipelineTile {
	var hosts []hostPart
	at := map[string]int{}
	for _, sp := range stages {
		for _, tp := range sp.tasks {
			for _, h := range tp.Hosts {
				i, ok := at[h.Host]
				if !ok {
					if len(hosts) >= model.MaxTaskHosts {
						continue
					}
					i = len(hosts)
					at[h.Host] = i
					hosts = append(hosts, hostPart{name: h.Host, worst: -1, counts: map[string]int{}})
				}
				hosts[i].counts[h.Status]++
				hosts[i].worst = max(hosts[i].worst, slices.Index(model.TaskStatuses, h.Status))
			}
		}
	}
	if len(hosts) < 2 {
		return nil
	}
	out := make([]PipelineTile, 0, len(hosts))
	for _, h := range hosts {
		t := PipelineTile{
			Key: "host:" + h.name, Label: h.name, State: model.TaskSkipped,
			LogURL: logURL + "?host=" + url.QueryEscape(h.name),
		}
		if h.worst >= 0 {
			t.State = model.TaskStatuses[h.worst]
		}
		var detail []string
		for _, st := range []string{model.TaskFailed, model.TaskUnreachable, model.TaskChanged, model.TaskOK, model.TaskSkipped} {
			n := h.counts[st]
			if n == 0 {
				continue
			}
			detail = append(detail, strconv.Itoa(n)+" "+st)
			if st == model.TaskFailed || st == model.TaskUnreachable || st == model.TaskChanged {
				t.Badges = append(t.Badges, TileBadge{Label: strconv.Itoa(n), Tone: taskTone(st)})
			}
		}
		t.Detail = strings.Join(detail, " · ")
		out = append(out, t)
	}
	return out
}

// stageHeads is the stages' own tiles, for the row.
func stageHeads(stages []PipelineStage) []PipelineTile {
	out := make([]PipelineTile, len(stages))
	for i, st := range stages {
		out[i] = st.PipelineTile
	}
	return out
}

// mainState is the main step's state, which a ::group:: stage's last one takes.
func mainState(steps []archive.Step) string {
	for _, st := range steps {
		if st.Container == emit.ContainerMain && st.State != "" {
			return string(st.State)
		}
	}
	return tileSucceeded
}

// archivedStages cuts the main section: by the runtime's task hint when it declares one, by ::group::
// markers otherwise. One streamed read either way; the parsers hold the task list, never the output.
// playbook reports that the task hint was used, which names the main tile.
func (s *Server) archivedStages(r *http.Request, e archive.Execution, state string) (stages []stagePart, cut, playbook bool) {
	rc, err := s.Logs.Open(r.Context(), e.ID, emit.ContainerMain)
	if err != nil {
		return nil, false, false
	}
	defer rc.Close()
	parser, ok := s.taskParser(r, e)
	if !ok {
		stages, _ = groupStages(rc, state)
		return stages, false, false
	}
	// Colour codes off first: a runtime with colour forced (ANSIBLE_FORCE_COLOR) starts every host
	// line with one, and a descriptor's "^ok:" would then match nothing. Only for matching — the line
	// numbers are the same, and the output renders the colours.
	if err := eachLine(rc, func(line []byte) { parser.Feed(stripANSI(line)) }); err != nil {
		return nil, false, false
	}
	tasks, cut := parser.Tasks()
	if len(tasks) == 0 {
		return nil, false, false
	}
	return taskStages(tasks, parser.Groups()), cut, true
}

// taskParser is a fresh parser for the run's runtime, when its descriptor declares a task hint.
// Nothing about a runtime is special-cased here: Ansible, or any later runtime whose output has a
// header per unit of work and a line per target — what its hint calls tasks and hosts — is read alike.
func (s *Server) taskParser(r *http.Request, e archive.Execution) (*model.TaskParser, bool) {
	rt, ok := s.runtimeOf(r, e)
	if !ok || rt.Spec.Logs.Tasks == nil {
		return nil, false
	}
	parser, err := model.NewTaskParser(*rt.Spec.Logs.Tasks)
	return parser, err == nil
}

// maxLogLine is the longest line kept whole when output is read line by line here. Longer ones are
// cut, not split, so the line numbers the task parser counts and the ones the extractor counts agree.
const maxLogLine = 64 << 10

// eachLine calls fn for every line of r without its newline, and never holds more than one line.
// bufio.Reader rather than a Scanner, for the reason live.go gives: a Scanner fails on a long line, and
// a log is exactly where one turns up.
func eachLine(r io.Reader, fn func(line []byte)) error {
	rd := bufio.NewReaderSize(r, 64<<10)
	var acc []byte
	for {
		chunk, isPrefix, err := rd.ReadLine()
		if room := maxLogLine - len(acc); room > 0 && len(chunk) > 0 {
			acc = append(acc, chunk[:min(room, len(chunk))]...)
		}
		if err != nil {
			if len(acc) > 0 {
				fn(acc)
			}
			if err == io.EOF {
				return nil
			}
			return err
		}
		if !isPrefix {
			fn(acc)
			acc = acc[:0]
		}
	}
}

// linesIn keeps the lines of r inside the ranges (ascending, as a parse produces them), and of those
// at most the last max bytes — the end of a task is where it failed. clipped reports that the head was
// dropped.
func linesIn(r io.Reader, ranges []lineRange, max int) (body []byte, clipped bool, err error) {
	n, ri := 0, 0
	err = eachLine(r, func(line []byte) {
		defer func() { n++ }()
		for ri < len(ranges) && n >= ranges[ri].to {
			ri++
		}
		if ri == len(ranges) || n < ranges[ri].from {
			return
		}
		body = append(body, line...)
		body = append(body, '\n')
		if len(body) > 2*max {
			body = append(body[:0:0], body[len(body)-max:]...)
			clipped = true
		}
	})
	if len(body) > max {
		body, clipped = body[len(body)-max:], true
	}
	return body, clipped, err
}

// StepLogView is the panel a tile opens.
type StepLogView struct {
	Label   string
	Detail  string
	HTML    string
	Clipped bool
	Shown   string
	// RawURL downloads the whole section; empty for a run in progress, whose output is not archived yet.
	RawURL string
	// Note is the one line said instead of output: lost, expired, not started.
	Note string
}

// stepLog serves the lines of one tile: GET /executions/{ref}/steps/{container}[?stage=S[&task=T]].
//
// The archive when the run is archived, the pod while it runs. Both are read checks: executionByRef
// applies mayReadExecution to the archived run, and a run in progress is admitted by the definition
// its Job's own label names, as the live stream is — a job can print its own mounted credential, and
// this shows what it printed.
func (s *Server) stepLog(w http.ResponseWriter, r *http.Request) {
	ref, container := r.PathValue("ref"), r.PathValue("container")
	e, _, _, err := s.executionByRef(r, ref)
	if errors.Is(err, port.ErrNotFound) && s.liveRunnerLog(w, r, ref, container) {
		return
	}
	if errors.Is(err, port.ErrNotFound) && s.Live != nil {
		s.liveStepLog(w, r, ref, container)
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	v := StepLogView{Label: stepLabel(container, false), Detail: container}
	switch e.LogState {
	case archive.LogStateStored, archive.LogStateTruncated:
	default:
		v.Note = logStateNote(e)
		s.render(w, r, nextStepLog(v))
		return
	}
	bundle, err := s.Logs.Bundle(r.Context(), e.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	known := false
	for _, sec := range bundle.Sections {
		known = known || sec.Container == container
	}
	if !known {
		// A step that never ran, or ran and printed nothing: the archive keeps no section for either,
		// and the step's own state on the tile already says which.
		v.Note = "No output"
		s.render(w, r, nextStepLog(v))
		return
	}

	var body []byte
	var clipped bool
	if q := r.URL.Query(); q.Has("host") && container == emit.ContainerMain {
		body, clipped, v, err = s.hostLog(r, e, q.Get("host"), v)
	} else if q.Has("stage") && container == emit.ContainerMain {
		body, clipped, v, err = s.stageLog(r, e, q.Get("stage"), q.Get("task"), v)
	} else {
		var rc io.ReadCloser
		if rc, err = s.Logs.Open(r.Context(), e.ID, container); err == nil {
			body, clipped, err = tailOf(rc, maxRenderedLogBytes)
			rc.Close()
		}
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	v.HTML, v.Clipped, v.Shown = renderLog(body), clipped, humanBytes(int64(len(body)))
	v.RawURL = "/executions/" + url.PathEscape(e.ID) + "/logs/" + url.PathEscape(container)
	s.render(w, r, nextStepLog(v))
}

// stageLog is one stage's lines of the main section, or one task's of that stage, re-found by parsing
// again: nothing about a stage is stored, so the indexes in the URL are resolved against the same output
// they were computed from.
func (s *Server) stageLog(r *http.Request, e archive.Execution, rawStage, rawTask string, v StepLogView) ([]byte, bool, StepLogView, error) {
	notFound := fmt.Errorf("stage %q task %q of execution %s: %w", rawStage, rawTask, e.ID, port.ErrNotFound)
	stages, _, _ := s.archivedStages(r, e, mainState(e.Steps))
	si, err := strconv.Atoi(rawStage)
	if err != nil || si < 0 || si >= len(stages) {
		return nil, false, v, notFound
	}
	sp := stages[si]
	ranges := sp.ranges
	v.Label, v.Detail = sp.name, strconv.Itoa(si+1)+" / "+strconv.Itoa(len(stages))
	if v.Label == "" {
		v.Label = "Tasks"
	}
	if rawTask != "" {
		ti, err := strconv.Atoi(rawTask)
		if err != nil || ti < 0 || ti >= len(sp.tasks) {
			return nil, false, v, notFound
		}
		ranges = sp.tasks[ti].ranges
		v.Label, v.Detail = sp.tasks[ti].Name, v.Label
	}
	if len(ranges) == 0 {
		// A stage with no header of its own — the tasks of a playbook with no PLAY lines — is the
		// tasks' lines.
		for _, tp := range sp.tasks {
			ranges = append(ranges, tp.ranges...)
		}
		slices.SortFunc(ranges, func(a, b lineRange) int { return a.from - b.from })
	}
	rc, err := s.Logs.Open(r.Context(), e.ID, emit.ContainerMain)
	if err != nil {
		return nil, false, v, err
	}
	defer rc.Close()
	body, clipped, err := linesIn(rc, ranges, maxRenderedLogBytes)
	return body, clipped, v, err
}

// hostLog is one host's lines of the main section: in every task that named it, the task's header and
// the lines from each of its host lines to the next host line — a failure's message runs over several,
// and with forks the hosts' lines interleave. A task the host never appeared in is left out whole, so a
// `serial` play's other batches are not in its view. Nothing is stored: the tasks are parsed again, and
// a host that is not among them is not found.
func (s *Server) hostLog(r *http.Request, e archive.Execution, host string, v StepLogView) ([]byte, bool, StepLogView, error) {
	notFound := fmt.Errorf("host %q of execution %s: %w", host, e.ID, port.ErrNotFound)
	stages, _, _ := s.archivedStages(r, e, mainState(e.Steps))
	parser, ok := s.taskParser(r, e)
	if !ok {
		return nil, false, v, notFound
	}
	// Every task's ranges, not only the host's tasks': the tasks are merged across batches, and a
	// batch the host was not in is dropped by the header rule below anyway.
	var ranges []lineRange
	tasks := 0
	for _, sp := range stages {
		for _, tp := range sp.tasks {
			if slices.ContainsFunc(tp.Hosts, func(h model.TaskHost) bool { return h.Host == host }) {
				tasks++
			}
			ranges = append(ranges, tp.ranges...)
		}
	}
	if tasks == 0 {
		return nil, false, v, notFound
	}
	slices.SortFunc(ranges, func(a, b lineRange) int { return a.from - b.from })
	v.Label, v.Detail = host, strconv.Itoa(tasks)+" "+plural(tasks, "task", "tasks")

	rc, err := s.Logs.Open(r.Context(), e.ID, emit.ContainerMain)
	if err != nil {
		return nil, false, v, err
	}
	defer rc.Close()
	var body, header []byte
	var clipped bool
	n, ri, current := 0, 0, ""
	err = eachLine(rc, func(line []byte) {
		defer func() { n++ }()
		for ri < len(ranges) && n >= ranges[ri].to {
			ri++
		}
		if ri == len(ranges) || n < ranges[ri].from {
			return
		}
		if n == ranges[ri].from {
			// A task's header: held until the host turns up in it.
			header, current = append(header[:0], line...), ""
			return
		}
		if h, ok := parser.HostOf(stripANSI(line)); ok {
			current = h
		}
		if current != host {
			return
		}
		if header != nil {
			body = append(append(body, header...), '\n')
			header = nil
		}
		body = append(append(body, line...), '\n')
		if len(body) > 2*maxRenderedLogBytes {
			body, clipped = append(body[:0:0], body[len(body)-maxRenderedLogBytes:]...), true
		}
	})
	if len(body) > maxRenderedLogBytes {
		body, clipped = body[len(body)-maxRenderedLogBytes:], true
	}
	return body, clipped, v, err
}

// logStateNote is the one line a tile says when the run's output is not in the archive.
func logStateNote(e archive.Execution) string {
	switch e.LogState {
	case archive.LogStateMissing:
		return "Logs lost: the pod was collected before capture"
	case archive.LogStateExpired:
		return "Logs expired"
	case archive.LogStateFailed:
		return "Log capture failed"
	}
	return "No output captured"
}

// liveSteps is the optional half of the live wiring that reads step states. Nil when the wiring has
// none, and the live page is then drawn without tiles.
func (s *Server) liveSteps() port.LiveSteps {
	ls, _ := s.Live.(port.LiveSteps)
	return ls
}

// liveStepRead reads a run in progress and checks the reader may see it, answering not found otherwise.
func (s *Server) liveStepRead(w http.ResponseWriter, r *http.Request, job string) (port.LiveStream, port.LiveSteps, bool) {
	ls := s.liveSteps()
	if ls == nil {
		http.Error(w, "No such run.", http.StatusNotFound)
		return port.LiveStream{}, nil, false
	}
	stream, err := ls.Steps(r.Context(), s.DefaultNamespace, job)
	if err != nil {
		s.fail(w, r, err)
		return port.LiveStream{}, nil, false
	}
	if stream.DefinitionID == "" || !s.mayReadDefinition(r, stream.DefinitionID) {
		http.Error(w, "No such run.", http.StatusNotFound)
		return port.LiveStream{}, nil, false
	}
	return stream, ls, true
}

// liveStepTail is how many lines of a step in progress the panel shows. The archive keeps all of it
// once the pod ends; this is a look while it runs.
const liveStepTail = 2000

func (s *Server) liveStepLog(w http.ResponseWriter, r *http.Request, job, container string) {
	stream, ls, ok := s.liveStepRead(w, r, job)
	if !ok {
		return
	}
	v := StepLogView{Label: stepLabel(container, false), Detail: container}
	known := false
	for _, st := range stream.Steps {
		known = known || st.Container == container
	}
	if !known {
		http.Error(w, "No such step in this run.", http.StatusNotFound)
		return
	}
	rc, err := ls.StepLog(r.Context(), s.DefaultNamespace, job, container, liveStepTail)
	if errors.Is(err, port.ErrNotFound) {
		v.Note = "Not started"
		s.render(w, r, nextStepLog(v))
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	body, clipped, err := tailOf(rc, maxRenderedLogBytes)
	rc.Close()
	if err != nil {
		s.fail(w, r, err)
		return
	}
	v.HTML, v.Clipped, v.Shown = renderLog(body), clipped, humanBytes(int64(len(body)))
	s.render(w, r, nextStepLog(v))
}

// livePipeline builds the tiles of a run in progress from one read of its pod.
func livePipeline(job string, stream port.LiveStream) PipelineView {
	p := PipelineView{}
	if !stream.Done {
		p.PollURL = "/executions/" + url.PathEscape(job) + "/pipeline"
	}
	now := time.Now()
	for _, st := range stream.Steps {
		t := stepTile(st, false, now)
		switch {
		case st.Container == emit.ContainerMain:
			// The output the page follows is this step's: its tile shows that, not a snapshot of it.
			t.Filter = "live"
		case st.State == archive.StepRunning || st.ExitCode != nil:
			t.LogURL = stepLogURL(job, st.Container)
		}
		p.Steps = append(p.Steps, t)
	}
	return p
}

// pipelineTiles serves the tiles alone, for the live page's poll: GET /executions/{ref}/pipeline.
//
// Once the run is archived the answer is the archived tiles with no poll on them, so the polling stops
// by itself — the same pattern as the Running blocks, and the live page reloads into the archived one
// anyway when the stream says done.
func (s *Server) pipelineTiles(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("ref")
	e, _, _, err := s.executionByRef(r, ref)
	if err == nil {
		if r.URL.Query().Has("runner") {
			// The page of a runner in progress has no stream to tell it the run ended: its poll does, and
			// the archived run's page takes its place.
			w.Header().Set("HX-Refresh", "true")
			return
		}
		s.render(w, r, nextPipelineFragment(s.archivedPipeline(r, e)))
		return
	}
	if errors.Is(err, port.ErrNotFound) && s.liveRunnerTiles(w, r, ref) {
		return
	}
	if !errors.Is(err, port.ErrNotFound) || s.Live == nil {
		s.fail(w, r, err)
		return
	}
	stream, _, ok := s.liveStepRead(w, r, ref)
	if !ok {
		return
	}
	s.render(w, r, nextPipelineFragment(livePipeline(ref, stream)))
}

// renderLog turns captured output into HTML: ANSI colours, cursor movement and progress bars through
// terminal-to-html, and GitHub's ::group:: / ::endgroup:: markers into foldable sections.
//
// The input is already bounded (tailOf, linesIn), so rendering it whole is bounded too. Every byte
// of the output goes through the renderer's escaping or html.EscapeString — a job's output is the most
// untrusted text in the product, and a group title is part of it.
//
// A group opened and never closed runs to the end of the shown output; an ::endgroup:: with no group
// open is dropped. Both happen when the head of a section was clipped, and neither is worth an error.
func renderLog(body []byte) string {
	var out strings.Builder
	var chunk []byte
	depth := 0
	flush := func() {
		if len(chunk) > 0 {
			out.WriteString(terminal.Render(chunk))
			out.WriteByte('\n')
			chunk = chunk[:0]
		}
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(string(body), "\n"), "\n") {
		trimmed := strings.TrimRight(line, "\r")
		if title, ok := groupStart(trimmed); ok {
			flush()
			out.WriteString(`<details class="log-group"><summary>`)
			out.WriteString(html.EscapeString(title))
			out.WriteString("</summary>")
			depth++
			continue
		}
		if trimmed == "::endgroup::" || trimmed == "##[endgroup]" {
			flush()
			if depth > 0 {
				out.WriteString("</details>")
				depth--
			}
			continue
		}
		chunk = append(chunk, line...)
		chunk = append(chunk, '\n')
	}
	flush()
	for ; depth > 0; depth-- {
		out.WriteString("</details>")
	}
	return out.String()
}

// groupStart reads a group marker: "::group::Title" (GitHub's workflow command) or "##[group]Title"
// (the form the Actions log itself writes). Only at the start of a line, as GitHub requires.
func groupStart(line string) (string, bool) {
	for _, prefix := range []string{"::group::", "##[group]"} {
		if title, ok := strings.CutPrefix(line, prefix); ok {
			if title = strings.TrimSpace(title); title == "" {
				title = "group"
			}
			return title, true
		}
	}
	return "", false
}

// The tile styles. Written out in full, for Tailwind's scan: a class assembled at runtime is a class
// that is never generated.

func tileBox(state string, small bool) string {
	base := "flex w-full items-center gap-2 rounded-lg border text-left "
	if small {
		base += "px-2 py-1 "
	} else {
		base += "w-48 px-3 py-2 "
	}
	switch state {
	case tileFailed, model.TaskUnreachable:
		return base + "border-fail/40 bg-fail/5"
	case tileRunning:
		return base + "border-accent/50 bg-accent/5"
	case tileSkipped, tileWaiting:
		return base + "border-dashed border-line bg-canvas text-ink-2"
	}
	return base + "border-line bg-surface"
}

func tileIconSize(small bool) string {
	if small {
		return "size-4"
	}
	return "size-5"
}

func tileDot(state string) string {
	switch state {
	case tileSucceeded:
		return "bg-ok"
	case tileFailed:
		return "bg-fail"
	case tileRunning:
		return "bg-accent animate-pulse"
	}
	return "bg-line-strong"
}

func connectorTone(next string) string {
	switch next {
	case tileWaiting, tileSkipped:
		return "text-line-strong"
	case tileFailed:
		return "text-fail/60"
	case tileRunning:
		return "text-accent"
	}
	return "text-ok/60"
}

func badgeTone(t string) string {
	switch t {
	case "fail":
		return "bg-fail/10 text-fail"
	case "warn":
		return "bg-warn/10 text-warn"
	case "ok":
		return "bg-ok/10 text-ok"
	}
	return "bg-sunken text-ink-3"
}

// tileTitle is the tooltip: the state, then the detail (the container and its exit, or the hosts).
func tileTitle(t PipelineTile) string {
	head := t.Label + " · " + t.State
	if t.Duration != "" {
		head += " · " + t.Duration
	}
	if t.Detail == "" {
		return head
	}
	return head + "\n" + t.Detail
}

// ansiEscape matches the CSI sequences a terminal reads as colour or cursor movement.
var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

func stripANSI(line []byte) string {
	if bytes.IndexByte(line, 0x1b) < 0 {
		return string(line)
	}
	return string(ansiEscape.ReplaceAll(line, nil))
}
