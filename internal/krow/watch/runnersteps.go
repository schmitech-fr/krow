package watch

import (
	"encoding/json"
	"strings"
	"time"

	"krow/internal/archive"
)

// RunnerContainer is the container an ARC runner pod runs the workflow job in. ARC requires the name.
const RunnerContainer = "runner"

// RunnerStep is one step of the workflow job a runner served, as GitHub names it.
type RunnerStep struct {
	Name  string
	State archive.StepState
	// Reason is the runner's word for an end that is neither success nor failure: "cancelled".
	Reason     string
	StartedAt  *time.Time
	FinishedAt *time.Time
}

// RunnerStepsParser reads the steps of a workflow job out of the runner's own output.
//
// The runner image prints its diagnostic log to stdout (ACTIONS_RUNNER_PRINT_LOG_TO_STDOUT, set in
// GitHub's Dockerfile), and that log says what the job is made of and how far it got:
//
//	[WORKER 2026-11-26 10:29:38Z INFO Worker] Job message:          the plan: "steps": [ … ]
//	[WORKER 2026-11-26 10:29:41Z INFO StepsRunner] Processing step: DisplayName='Run actions/checkout@v4'
//	[WORKER 2026-11-26 10:29:43Z INFO StepsRunner] No need for updating job result with current step result 'Succeeded'.
//	2026-11-26 10:30:58Z: Job helm completed with result: Succeeded
//
// So the steps cost no token, no webhook and no request to the forge, live as well as archived. What a
// step *printed* is not here: that goes to GitHub alone.
//
// It is the runner's log format, not an API. A version that words it otherwise yields no steps, and the
// page is then the pod's containers, as it was. Dates have one-second precision, and so do durations.
//
// Read for display and nothing else. The container's stdout is reachable by the code a workflow runs,
// which could therefore draw a false step — on its own run's page, where it already chose every name.
type RunnerStepsParser struct {
	// phase: 0 before the job message, 1 inside it, 2 inside its steps array, 3 after it.
	phase   int
	indent  int
	buf     strings.Builder
	planned []plannedStep

	run      forgeRunParser
	steps    []RunnerStep
	last     time.Time
	result   string
	finished *time.Time
}

// plannedStep is a step of the job message, before it runs. exact is false when its name holds an
// expression, which the runner evaluates only on the way: the name it prints then differs.
type plannedStep struct {
	name  string
	exact bool
}

const (
	maxRunnerSteps = 200
	// maxPlanBytes bounds the one part of the output held in memory: the job message's steps.
	maxPlanBytes = 1 << 20

	setUpJob    = "Set up job"
	completeJob = "Complete job"
)

// Feed takes one line of the runner container's output, without its newline.
func (p *RunnerStepsParser) Feed(line string) {
	line = strings.TrimRight(line, "\r")
	p.run.Feed(line)
	rest, worker := strings.CutPrefix(line, workerPrefix)
	if !worker {
		p.feedListener(line)
		return
	}
	head, body, ok := strings.Cut(rest, "]")
	if !ok {
		return
	}
	// "2026-11-26 10:29:38Z INFO Worker"
	stamp, source, ok := strings.Cut(head, "Z ")
	if !ok {
		return
	}
	at, err := time.Parse(time.DateTime, stamp)
	if err != nil {
		return
	}
	p.last = at
	switch {
	case strings.HasSuffix(source, " Worker") && p.phase < 3:
		p.feedMessage(body, at)
	case strings.HasSuffix(source, " StepsRunner") && p.phase > 0:
		p.feedStep(strings.TrimSpace(body), at)
	}
}

// feedMessage reads the steps array out of the job message, an indented JSON document over many lines.
func (p *RunnerStepsParser) feedMessage(body string, at time.Time) {
	trimmed := strings.TrimSpace(body)
	indent := len(body) - len(strings.TrimLeft(body, " "))
	switch p.phase {
	case 0:
		if trimmed == "Job message:" {
			p.phase = 1
			p.steps = append(p.steps, RunnerStep{Name: setUpJob, State: archive.StepRunning, StartedAt: &at})
		}
	case 1:
		if trimmed == "{" {
			return
		}
		if p.indent == 0 {
			p.indent = indent // the document's own keys: a nested "steps" is deeper
		}
		switch {
		case trimmed == "}.":
			p.phase = 3
		case indent == p.indent && trimmed == `"steps": [`:
			p.phase = 2
			p.buf.WriteString("[")
		}
	case 2:
		if indent == p.indent && strings.HasPrefix(trimmed, "]") {
			p.buf.WriteString("]")
			p.planned = parsePlan(p.buf.String())
			p.buf.Reset()
			p.phase = 3
			return
		}
		if p.buf.Len()+len(trimmed) > maxPlanBytes {
			p.buf.Reset()
			p.phase = 3
			return
		}
		p.buf.WriteString(trimmed)
	}
}

func (p *RunnerStepsParser) feedStep(body string, at time.Time) {
	p.phase = 3
	if name, ok := strings.CutPrefix(body, "Processing step: DisplayName='"); ok {
		p.close(archive.StepSucceeded, "", at)
		name = cleanLabel(strings.TrimSuffix(name, "'"))
		p.reach(name)
		if len(p.steps) < maxRunnerSteps {
			p.steps = append(p.steps, RunnerStep{Name: name, State: archive.StepRunning, StartedAt: &at})
		}
		return
	}
	_, result, ok := strings.Cut(body, "job result with current step result '")
	if !ok {
		return
	}
	result, _, _ = strings.Cut(result, "'")
	state, reason := runnerResult(result)
	p.close(state, reason, at)
}

// feedListener reads the listener's plain line ending the job.
func (p *RunnerStepsParser) feedListener(line string) {
	if p.phase == 0 || p.finished != nil || strings.HasPrefix(line, "[") {
		return
	}
	stamp, rest, ok := strings.Cut(line, "Z: Job ")
	if !ok {
		return
	}
	at, err := time.Parse(time.DateTime, stamp)
	if err != nil {
		return
	}
	if _, result, ok := strings.Cut(rest, " completed with result: "); ok {
		p.result, p.finished = strings.TrimSpace(result), &at
	}
}

// Run is the workflow run the job belongs to, as the archive will name it, or false when the output has
// not said.
func (p *RunnerStepsParser) Run() (ExternalRun, bool) { return p.run.Run() }

// close ends the step in progress, if there is one.
func (p *RunnerStepsParser) close(state archive.StepState, reason string, at time.Time) {
	if n := len(p.steps); n > 0 && p.steps[n-1].State == archive.StepRunning {
		st := &p.steps[n-1]
		st.State, st.Reason, st.FinishedAt = state, reason, &at
	}
}

// reach drops from the plan the step now running and everything before it. A step the plan does not
// name — containers to start, an action's pre or post half — leaves the plan alone, unless the next
// planned name is an expression this one may be the value of.
func (p *RunnerStepsParser) reach(name string) {
	for i, st := range p.planned {
		if st.name == name {
			p.planned = p.planned[i+1:]
			return
		}
	}
	if len(p.planned) > 0 && !p.planned[0].exact && !strings.HasPrefix(name, "Pre ") &&
		!strings.HasPrefix(name, "Post ") && name != "Initialize containers" && name != "Stop containers" {
		p.planned = p.planned[1:]
	}
}

// Steps is the job so far, in the order GitHub shows it: what ran, what is running, what is planned.
// Nil when the output names no step. over says the pod has ended, and failed how: a step left without a
// result is then the one it ended in, and what was planned never ran.
func (p *RunnerStepsParser) Steps(over, failed bool) []RunnerStep {
	if len(p.steps) == 0 {
		return nil
	}
	out := make([]RunnerStep, len(p.steps), len(p.steps)+len(p.planned)+1)
	copy(out, p.steps)

	end := p.last
	if p.finished != nil {
		end = *p.finished
		over = true
		state, _ := runnerResult(p.result)
		failed = state == archive.StepFailed
	}
	rest := archive.StepWaiting
	if over {
		rest = archive.StepSkipped
		if last := &out[len(out)-1]; last.State == archive.StepRunning {
			last.State = archive.StepSucceeded
			if failed {
				last.State = archive.StepFailed
			}
			last.FinishedAt = &end
		}
	}
	for _, st := range p.planned {
		if len(out) < maxRunnerSteps {
			out = append(out, RunnerStep{Name: st.name, State: rest})
		}
	}
	// The runner's own last step, which GitHub lists and the log does not name: from the last step's end
	// to the listener's closing line. Only when the job got past its set-up.
	if prev := p.steps[len(p.steps)-1]; p.finished != nil && prev.FinishedAt != nil && len(p.steps) > 1 {
		out = append(out, RunnerStep{Name: completeJob, State: archive.StepSucceeded,
			StartedAt: prev.FinishedAt, FinishedAt: p.finished})
	}
	return out
}

// runnerResult maps the runner's TaskResult onto a step state.
func runnerResult(result string) (archive.StepState, string) {
	switch result {
	case "Failed":
		return archive.StepFailed, ""
	case "Canceled", "Abandoned":
		return archive.StepFailed, "cancelled"
	case "Skipped":
		return archive.StepSkipped, ""
	}
	return archive.StepSucceeded, ""
}

// templateToken is a string of the workflow file in the job message: a bare JSON string, or an object
// holding a literal or an expression with its position in the file.
type templateToken struct {
	Lit  string `json:"lit"`
	Expr string `json:"expr"`
}

func (t *templateToken) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		return json.Unmarshal(b, &t.Lit)
	}
	type plain templateToken
	if len(b) > 0 && b[0] == '{' {
		return json.Unmarshal(b, (*plain)(t))
	}
	return nil // a number, a list: nothing a name is read from
}

func parsePlan(doc string) []plannedStep {
	var raw []struct {
		Type        string         `json:"type"`
		DisplayName string         `json:"displayName"`
		Token       *templateToken `json:"displayNameToken"`
		Reference   struct {
			Type  string `json:"type"`
			Name  string `json:"name"`
			Ref   string `json:"ref"`
			Path  string `json:"path"`
			Image string `json:"image"`
		} `json:"reference"`
		Inputs struct {
			Map []struct {
				Key   templateToken `json:"key"`
				Value templateToken `json:"value"`
			} `json:"map"`
		} `json:"inputs"`
	}
	if json.Unmarshal([]byte(doc), &raw) != nil {
		return nil // the steps still appear as they run, without the ones to come
	}
	var out []plannedStep
	for _, st := range raw {
		if len(out) == maxRunnerSteps {
			break
		}
		if !strings.EqualFold(st.Type, "action") {
			continue
		}
		// The names GitHub gives: the step's own, else "Run " and what it runs.
		name, exact := st.DisplayName, true
		switch ref := st.Reference; {
		case name != "":
		case st.Token != nil:
			name, exact = st.Token.Lit, st.Token.Expr == ""
			if !exact {
				name = "${{ " + st.Token.Expr + " }}"
			}
		case ref.Type == "script":
			for _, in := range st.Inputs.Map {
				if in.Key.Lit != "script" {
					continue
				}
				name, exact = in.Value.Lit, in.Value.Expr == ""
				if !exact {
					name = "${{ " + in.Value.Expr + " }}"
				}
			}
			name, _, _ = strings.Cut(strings.TrimLeft(name, " \t\r\n"), "\n")
			name = "Run " + name
		case ref.Name != "":
			name = "Run " + ref.Name
			if ref.Path != "" {
				name += "/" + ref.Path
			}
			if ref.Ref != "" {
				name += "@" + ref.Ref
			}
		default:
			name = "Run " + ref.Path + ref.Image
		}
		if name = cleanLabel(name); name == "" {
			name, exact = "Run", false
		}
		out = append(out, plannedStep{name: name, exact: exact})
	}
	return out
}
