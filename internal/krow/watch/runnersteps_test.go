package watch

import (
	"os"
	"strings"
	"testing"
	"time"

	"krow/internal/archive"
)

func runnerSteps(t *testing.T, over, failed bool, lines int) []RunnerStep {
	t.Helper()
	b, err := os.ReadFile("testdata/arc-runner-steps.txt")
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Split(strings.TrimSpace(string(b)), "\n")
	if lines > 0 {
		all = all[:lines]
	}
	p := &RunnerStepsParser{}
	for _, l := range all {
		p.Feed(l)
	}
	return p.Steps(over, failed)
}

func render(steps []RunnerStep) string {
	var b strings.Builder
	for _, s := range steps {
		b.WriteString(s.Name + "|" + string(s.State))
		if s.StartedAt != nil && s.FinishedAt != nil {
			b.WriteString("|" + s.FinishedAt.Sub(*s.StartedAt).String())
		}
		b.WriteString("\n")
	}
	return b.String()
}

// lineOf is how many lines the fixture has up to and including the nth holding s.
func lineOf(t *testing.T, s string) int {
	t.Helper()
	b, _ := os.ReadFile("testdata/arc-runner-steps.txt")
	for i, l := range strings.Split(string(b), "\n") {
		if strings.Contains(l, s) {
			return i + 1
		}
	}
	t.Fatalf("no line %q", s)
	return 0
}

func TestAFailedJobNamesItsStepsAndWhereItStopped(t *testing.T) {
	want := strings.Join([]string{
		"Set up job|succeeded|3s",
		"Initialize containers|succeeded|2s",
		"Run actions/checkout@v4|succeeded|4s",
		"Test 1.27|failed|41s",
		"Run make image|skipped|0s",
		"Publish|skipped|0s",
		"Post Run actions/checkout@v4|succeeded|1s",
		"Complete job|succeeded|1s",
	}, "\n") + "\n"
	if got := render(runnerSteps(t, true, true, 0)); got != want {
		t.Errorf("got\n%swant\n%s", got, want)
	}
}

func TestAJobInProgressShowsTheStepsToCome(t *testing.T) {
	want := strings.Join([]string{
		"Set up job|succeeded|3s",
		"Initialize containers|succeeded|2s",
		"Run actions/checkout@v4|succeeded|4s",
		// Its name is an expression in the workflow: the evaluated one takes its place in the plan.
		"Test 1.27|running",
		"Run make image|waiting",
		"Publish|waiting",
	}, "\n") + "\n"
	n := lineOf(t, "Processing step: DisplayName='Test 1.27'")
	if got := render(runnerSteps(t, false, false, n)); got != want {
		t.Errorf("got\n%swant\n%s", got, want)
	}
	// The pod went away there: the step in progress is where it ended, and the rest never ran.
	got := runnerSteps(t, true, true, n)
	if got[3].State != archive.StepFailed || got[4].State != archive.StepSkipped {
		t.Errorf("after the pod ended: %s", render(got))
	}
}

// A step can write to the container's stdout, and before the job message nothing is a step: the output
// of a pod that is not a runner draws nothing.
func TestOutputWithNoJobMessageHasNoSteps(t *testing.T) {
	p := &RunnerStepsParser{}
	p.Feed("[WORKER 2026-12-01 10:00:00Z INFO StepsRunner] Processing step: DisplayName='x'")
	p.Feed("2026-12-01 10:00:01Z: Job x completed with result: Succeeded")
	if got := p.Steps(true, false); got != nil {
		t.Errorf("got %v", got)
	}
}

func TestAPlanThatDoesNotParseStillShowsWhatRan(t *testing.T) {
	p := &RunnerStepsParser{}
	w := "[WORKER 2026-12-01 10:00:00Z INFO "
	for _, l := range []string{w + "Worker] Job message:", w + "Worker]  {", w + `Worker]   "steps": [`,
		w + "Worker]     {,", w + "Worker]   ],", w + "Worker]  }.",
		w + "StepsRunner] Processing step: DisplayName='Lint'"} {
		p.Feed(l)
	}
	got := p.Steps(false, false)
	if len(got) != 2 || got[1].Name != "Lint" || !got[1].StartedAt.Equal(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("got %s", render(got))
	}
}
