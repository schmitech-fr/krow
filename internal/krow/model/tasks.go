package model

import (
	"fmt"
	"regexp"
	"slices"
)

// TaskHint is how a runtime says "my output is a sequence of tasks, each reporting per host".
//
// The pipeline view's Ansible tiles come from here, and from the default human-readable output —
// not from a JSON stdout callback. Switching the callback would have made the archived log JSON, which
// is the one thing a person reads when a play fails; a callback of krow's own would have meant shipping
// Python into a digest-pinned image. The text is already captured, already parsed once for the PLAY
// RECAP (HostResultHint), and a header-and-host-lines format is what this hint reads.
//
// Data, for the catalog's usual reason: the UI must not know that Ansible exists. And a hint, like
// every log hint: a pattern that stops matching makes the view poorer — one tile for the playbook
// instead of one per task — and never makes the archive or the outcome wrong. The outcome is the exit
// code; a task tile informs.
type TaskHint struct {
	// StartPattern begins a task and names it in a (?P<name>…) group, e.g.
	// '^(?:TASK|RUNNING HANDLER) \[(?P<name>.*)\]'.
	StartPattern string `json:"startPattern"`
	// HostPattern reads one host's outcome inside a task, with (?P<host>…) and (?P<status>…) groups
	// and an optional (?P<qualifier>…): when the qualifier matched, it is the key looked up in
	// Statuses instead of the status — how "fatal: [h]: UNREACHABLE!" is told from "fatal: [h]: FAILED!".
	HostPattern string `json:"hostPattern"`
	// Statuses maps a word as printed to one of TaskStatuses. A word missing from the map is ignored,
	// rather than guessed at.
	Statuses map[string]string `json:"statuses"`
	// EndPattern closes the current task, and the current group, without starting another — the RECAP —
	// so the lines that follow are counted as neither's. Optional.
	EndPattern string `json:"endPattern,omitempty"`
	// GroupPattern begins a group of tasks and names it in a (?P<name>…) group — an Ansible play,
	// '^PLAY \[(?P<name>.*)\]'. Optional: without it the tasks are one flat list. The pipeline view draws
	// one tile per group and the tasks under the one opened, because a fleet's run is hundreds of tasks
	// and a row of hundreds of tiles reads as nothing.
	GroupPattern string `json:"groupPattern,omitempty"`
}

// The closed set of per-host task outcomes, worst last: a host reported twice in one task (a loop
// prints a line per item) keeps the worst of its lines.
const (
	TaskSkipped     = "skipped"
	TaskOK          = "ok"
	TaskChanged     = "changed"
	TaskFailed      = "failed"
	TaskUnreachable = "unreachable"
)

// TaskStatuses is the order of severity, and the set Statuses may map onto.
var TaskStatuses = []string{TaskSkipped, TaskOK, TaskChanged, TaskFailed, TaskUnreachable}

// Caps on what one parse may hold, because the input is a job's output and a job can print anything:
// a loop over ten thousand items is ten thousand host lines. Beyond MaxTasks the rest of the output is
// one more task's worth of lines nobody gets a tile for; beyond MaxTaskHosts a task keeps its counts
// and drops the names.
const (
	MaxTasks     = 400
	MaxTaskHosts = 200
)

// TaskHost is one host's outcome in one task.
type TaskHost struct {
	Host   string
	Status string
}

// TaskGroup is one group of the output — a play — and the line range it covers (0-based, end
// exclusive), its header included.
type TaskGroup struct {
	Name      string
	StartLine int
	EndLine   int
}

// Task is one task of the output: its name, the line range it covers in the section (0-based, end
// exclusive), and what each host did.
type Task struct {
	Name string
	// Group is the index of the group the task is in, or -1 before any group header (and always without
	// a GroupPattern).
	Group     int
	StartLine int
	EndLine   int
	Hosts     []TaskHost
	// Counts is per status, including the hosts beyond MaxTaskHosts — which, having no name kept, are
	// counted per line: a loop past the cap counts items rather than hosts.
	Counts map[string]int
}

// Status is the task's worst host outcome, or "" when no host line was read — a task that printed a
// header and nothing else, which is what one still running looks like.
func (t Task) Status() string {
	worst := -1
	for st, n := range t.Counts {
		if i := slices.Index(TaskStatuses, st); n > 0 && i > worst {
			worst = i
		}
	}
	if worst < 0 {
		return ""
	}
	return TaskStatuses[worst]
}

// TaskParser reads tasks out of a section, one line at a time and in one pass, holding only the
// task list — never the output.
type TaskParser struct {
	start, host, end *regexp.Regexp
	group            *regexp.Regexp
	name, groupName  int
	hostG, statusG   int
	qualifierG       int
	statuses         map[string]string
	line             int
	tasks            []Task
	groups           []TaskGroup
	open, groupOpen  bool
	full             bool
}

// NewTaskParser compiles a hint; the catalog loader calls it so a bad pattern fails at load with the
// file name.
func NewTaskParser(h TaskHint) (*TaskParser, error) {
	if h.StartPattern == "" || h.HostPattern == "" || len(h.Statuses) == 0 {
		return nil, fmt.Errorf("tasks needs startPattern, hostPattern and statuses")
	}
	start, err := regexp.Compile(h.StartPattern)
	if err != nil {
		return nil, fmt.Errorf("tasks.startPattern: %w", err)
	}
	host, err := regexp.Compile(h.HostPattern)
	if err != nil {
		return nil, fmt.Errorf("tasks.hostPattern: %w", err)
	}
	p := &TaskParser{start: start, host: host, statuses: map[string]string{}}
	if p.name = start.SubexpIndex("name"); p.name < 0 {
		return nil, fmt.Errorf("tasks.startPattern has no (?P<name>…) group, so a tile would have no label")
	}
	p.hostG, p.statusG, p.qualifierG = host.SubexpIndex("host"), host.SubexpIndex("status"), host.SubexpIndex("qualifier")
	if p.hostG < 0 || p.statusG < 0 {
		return nil, fmt.Errorf("tasks.hostPattern needs (?P<host>…) and (?P<status>…) groups")
	}
	if h.EndPattern != "" {
		if p.end, err = regexp.Compile(h.EndPattern); err != nil {
			return nil, fmt.Errorf("tasks.endPattern: %w", err)
		}
	}
	if h.GroupPattern != "" {
		if p.group, err = regexp.Compile(h.GroupPattern); err != nil {
			return nil, fmt.Errorf("tasks.groupPattern: %w", err)
		}
		if p.groupName = p.group.SubexpIndex("name"); p.groupName < 0 {
			return nil, fmt.Errorf("tasks.groupPattern has no (?P<name>…) group, so a group tile would have no label")
		}
	}
	for word, st := range h.Statuses {
		if !slices.Contains(TaskStatuses, st) {
			return nil, fmt.Errorf("tasks.statuses maps %q to %q, which is not one of %v", word, st, TaskStatuses)
		}
		p.statuses[word] = st
	}
	return p, nil
}

// HostOf says which host a line reports on, by the hint's hostPattern alone: what the pipeline's view
// of one host keys on, the lines up to the next host line being that host's (a failure's message runs
// over several). Stateless, so a line outside any task reads the same as one inside.
func (p *TaskParser) HostOf(text string) (string, bool) {
	m := p.host.FindStringSubmatch(text)
	if m == nil {
		return "", false
	}
	return m[p.hostG], true
}

// Feed offers the next line, without its newline.
func (p *TaskParser) Feed(text string) {
	defer func() { p.line++ }()
	// The group header first: a descriptor whose endPattern also matches it (Ansible's used to name
	// "PLAY [") still gets a group.
	if p.group != nil {
		if m := p.group.FindStringSubmatch(text); m != nil {
			p.close()
			p.closeGroup()
			if len(p.groups) < MaxTasks {
				p.groups = append(p.groups, TaskGroup{Name: m[p.groupName], StartLine: p.line})
				p.groupOpen = true
			}
			return
		}
	}
	if m := p.start.FindStringSubmatch(text); m != nil {
		p.close()
		if len(p.tasks) >= MaxTasks {
			p.full = true
			return
		}
		g := -1
		if p.groupOpen {
			g = len(p.groups) - 1
		}
		p.tasks = append(p.tasks, Task{Name: m[p.name], Group: g, StartLine: p.line, Counts: map[string]int{}})
		p.open = true
		return
	}
	if p.end != nil && p.end.MatchString(text) {
		p.close()
		p.closeGroup()
		return
	}
	if !p.open {
		return
	}
	m := p.host.FindStringSubmatch(text)
	if m == nil {
		return
	}
	word := m[p.statusG]
	if p.qualifierG >= 0 && m[p.qualifierG] != "" {
		word = m[p.qualifierG]
	}
	st, ok := p.statuses[word]
	if !ok {
		return
	}
	t := &p.tasks[len(p.tasks)-1]
	host := m[p.hostG]
	for i := range t.Hosts {
		if t.Hosts[i].Host != host {
			continue
		}
		if slices.Index(TaskStatuses, st) > slices.Index(TaskStatuses, t.Hosts[i].Status) {
			t.Counts[t.Hosts[i].Status]--
			t.Counts[st]++
			t.Hosts[i].Status = st
		}
		return
	}
	t.Counts[st]++
	if len(t.Hosts) < MaxTaskHosts {
		t.Hosts = append(t.Hosts, TaskHost{Host: host, Status: st})
	}
}

func (p *TaskParser) close() {
	if p.open {
		p.tasks[len(p.tasks)-1].EndLine = p.line
		p.open = false
	}
}

func (p *TaskParser) closeGroup() {
	if p.groupOpen {
		p.groups[len(p.groups)-1].EndLine = p.line
		p.groupOpen = false
	}
}

// Groups returns the groups read, a group still open at the end of the input running to its last line.
// Call after Tasks, or alone; neither changes what the other returns.
func (p *TaskParser) Groups() []TaskGroup {
	if p == nil {
		return nil
	}
	out := slices.Clone(p.groups)
	if p.groupOpen {
		out[len(out)-1].EndLine = p.line
	}
	return out
}

// Tasks returns what was read. A task still open at the end of the input runs to its last line.
// Truncated reports that MaxTasks was reached and later tasks have no tile.
func (p *TaskParser) Tasks() (tasks []Task, truncated bool) {
	if p == nil {
		return nil, false
	}
	out := slices.Clone(p.tasks)
	if p.open {
		out[len(out)-1].EndLine = p.line
	}
	return out, p.full
}
