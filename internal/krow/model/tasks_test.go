package model

import (
	"strings"
	"testing"
)

// The hint the shipped Ansible descriptor declares, repeated here so the parser is tested against the
// patterns that run, not against a simplified copy. catalog's own test loads the file itself.
var ansibleTasks = TaskHint{
	StartPattern: `^(?:TASK|RUNNING HANDLER) \[(?P<name>.*)\]`,
	HostPattern:  `^(?P<status>ok|changed|skipping|failed|fatal): \[(?P<host>[^\]]+)\](?:: (?P<qualifier>UNREACHABLE)!)?`,
	EndPattern:   `^PLAY RECAP`,
	GroupPattern: `^PLAY \[(?P<name>.*)\]`,
	Statuses: map[string]string{"ok": "ok", "changed": "changed", "skipping": "skipped",
		"failed": "failed", "fatal": "failed", "UNREACHABLE": "unreachable"},
}

const playOutput = `PLAY [Converge] ****
TASK [Gathering Facts] ****
ok: [a]
ok: [b]

TASK [loop] ****
ok: [a] => (item=1)
changed: [a] => (item=2)
skipping: [b] => (item=1)

TASK [connect] ****
fatal: [a]: FAILED! => {"msg": "no"}
fatal: [b]: UNREACHABLE! => {"msg": "timeout"}
...ignoring
RUNNING HANDLER [restart] ****
changed: [a]

PLAY RECAP ****
a : ok=3 changed=2 unreachable=0 failed=1
`

func parsePlay(t *testing.T, out string) []Task {
	t.Helper()
	p, err := NewTaskParser(ansibleTasks)
	if err != nil {
		t.Fatalf("the shipped hint does not compile: %v", err)
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(out, "\n"), "\n") {
		p.Feed(line)
	}
	tasks, cut := p.Tasks()
	if cut {
		t.Fatal("four tasks were reported as past the cap")
	}
	return tasks
}

func TestAPlayIsCutIntoTasksWithEachHostsWorstOutcome(t *testing.T) {
	tasks := parsePlay(t, playOutput)
	var names []string
	for _, tk := range tasks {
		names = append(names, tk.Name)
	}
	if got := strings.Join(names, "|"); got != "Gathering Facts|loop|connect|restart" {
		t.Fatalf("tasks = %q", got)
	}

	// A loop prints a line per item; the host keeps the worst of them, and is counted once.
	loop := tasks[1]
	if loop.Status() != TaskChanged || loop.Counts[TaskChanged] != 1 || loop.Counts[TaskOK] != 0 || loop.Counts[TaskSkipped] != 1 {
		t.Errorf("loop: status %q counts %v, want changed with a: changed once, b: skipped", loop.Status(), loop.Counts)
	}
	// "fatal: … UNREACHABLE!" is not "fatal: … FAILED!": the qualifier wins over the status word.
	connect := tasks[2]
	if connect.Counts[TaskFailed] != 1 || connect.Counts[TaskUnreachable] != 1 || connect.Status() != TaskUnreachable {
		t.Errorf("connect: status %q counts %v, want one failed, one unreachable", connect.Status(), connect.Counts)
	}
	// The RECAP closes the handler: its lines are not the last task's.
	lines := strings.Split(playOutput, "\n")
	last := tasks[3]
	if !strings.HasPrefix(lines[last.StartLine], "RUNNING HANDLER") || strings.Contains(strings.Join(lines[last.StartLine:last.EndLine], "\n"), "RECAP") {
		t.Errorf("handler covers lines %d-%d: %q", last.StartLine, last.EndLine, lines[last.StartLine:last.EndLine])
	}
	// The first task's range is exactly its header and host lines, so the panel shows that task alone.
	if got := lines[tasks[0].StartLine:tasks[0].EndLine]; got[0] != "TASK [Gathering Facts] ****" || len(got) != 4 {
		t.Errorf("first task lines = %q", got)
	}
}

// A play still running has a last task with a header and no host line yet: no outcome, not "ok".
// A `serial` play prints its header once per batch: each is a group, and the tasks name the one they
// are in. The RECAP closes the last group, so its table is in neither the group nor a task.
func TestEachPlayHeaderOpensAGroup(t *testing.T) {
	p, err := NewTaskParser(ansibleTasks)
	if err != nil {
		t.Fatal(err)
	}
	out := "TASK [orphan] ****\nok: [x]\nPLAY [Nodes] ****\nTASK [apt] ****\nok: [a]\n" +
		"PLAY [Nodes] ****\nTASK [apt] ****\nok: [b]\nPLAY RECAP ****\na : ok=1\n"
	for line := range strings.SplitSeq(strings.TrimSuffix(out, "\n"), "\n") {
		p.Feed(line)
	}
	tasks, _ := p.Tasks()
	groups := p.Groups()
	if len(groups) != 2 || groups[0] != (TaskGroup{"Nodes", 2, 5}) || groups[1] != (TaskGroup{"Nodes", 5, 8}) {
		t.Fatalf("groups = %+v", groups)
	}
	if len(tasks) != 3 || tasks[0].Group != -1 || tasks[1].Group != 0 || tasks[2].Group != 1 || tasks[2].EndLine != 8 {
		t.Fatalf("tasks = %+v", tasks)
	}
	// Reading the result twice changes nothing: the page and the slice route each parse once.
	if again, _ := p.Tasks(); len(again) != 3 || len(p.Groups()) != 2 {
		t.Error("a second read differs")
	}
}

func TestATaskWithNoHostLineHasNoStatus(t *testing.T) {
	tasks := parsePlay(t, "TASK [slow] ****\n")
	if len(tasks) != 1 || tasks[0].Status() != "" || tasks[0].EndLine != 1 {
		t.Fatalf("tasks = %+v, want one open task with no status", tasks)
	}
}

func TestTheTaskCapStopsAddingTiles(t *testing.T) {
	p, _ := NewTaskParser(ansibleTasks)
	for i := range MaxTasks + 5 {
		p.Feed("TASK [t" + strings.Repeat("x", i%3) + "] ****")
		p.Feed("ok: [a]")
	}
	tasks, cut := p.Tasks()
	if len(tasks) != MaxTasks || !cut {
		t.Fatalf("%d tasks, cut=%v; want %d and cut", len(tasks), cut, MaxTasks)
	}
}

// A bad descriptor fails at load, with the field named, rather than drawing no tiles for ever.
func TestABadTaskHintIsRefusedWithTheFieldNamed(t *testing.T) {
	for name, h := range map[string]TaskHint{
		"no name group":        {StartPattern: `^TASK`, HostPattern: ansibleTasks.HostPattern, Statuses: ansibleTasks.Statuses},
		"unknown status":       {StartPattern: ansibleTasks.StartPattern, HostPattern: ansibleTasks.HostPattern, Statuses: map[string]string{"ok": "great"}},
		"no status group":      {StartPattern: ansibleTasks.StartPattern, HostPattern: `^(?P<host>x)`, Statuses: ansibleTasks.Statuses},
		"bad regexp":           {StartPattern: `(`, HostPattern: ansibleTasks.HostPattern, Statuses: ansibleTasks.Statuses},
		"group without a name": {StartPattern: ansibleTasks.StartPattern, HostPattern: ansibleTasks.HostPattern, Statuses: ansibleTasks.Statuses, GroupPattern: `^PLAY`},
		"nothing declared":     {},
	} {
		if _, err := NewTaskParser(h); err == nil || !strings.Contains(err.Error(), "tasks") {
			t.Errorf("%s: err = %v, want a refusal naming tasks", name, err)
		}
	}
}

func TestHostOfReadsTheHostPatternAlone(t *testing.T) {
	p, err := NewTaskParser(ansibleTasks)
	if err != nil {
		t.Fatal(err)
	}
	if h, ok := p.HostOf("fatal: [node-2]: UNREACHABLE! => {}"); !ok || h != "node-2" {
		t.Errorf("HostOf = %q, %v; want node-2", h, ok)
	}
	// Outside any task, and before any line was fed: stateless.
	if _, ok := p.HostOf("TASK [apt] ****"); ok {
		t.Error("a task header was read as a host line")
	}
}
