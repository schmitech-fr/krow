package demo

import (
	"context"
	"fmt"
	"io"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"krow/internal/krow/emit"
	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// LogSource generates the output a container would have written.
//
// It exists because of one detail of client-go's fake clientset: every GetLogs answers with the
// literal string "fake logs". The watcher would capture it correctly, the archive would compress
// and store it correctly, and the execution page would show three words — an archive that is
// mechanically right and tells a reader nothing about whether reading logs in this product works.
//
// So this is the same trade demo.Kubelet makes. What is faked is the *cluster's* output; the
// watcher's sectioning, ordering, size cap, truncation and log-state handling all run for real
// against it. A bug in any of those shows up on a laptop.
//
// It reads the pod to decide what to write, rather than emitting one fixed paragraph: an init
// container gets clone or install output, the main container gets output shaped by the command it
// was going to run, and a container that failed gets a failure that agrees with its exit code. A
// demo where every log is identical teaches nothing about reading the screen it appears on.
type LogSource struct {
	Client    kubernetes.Interface
	Namespace string
}

// NewLogSource returns a generator over the fake cluster.
func NewLogSource(client kubernetes.Interface, namespace string) *LogSource {
	return &LogSource{Client: client, Namespace: namespace}
}

// Open returns generated output for one container.
//
// The pod is fetched rather than remembered, because the watcher may ask long after the kubelet
// created it — and because a pod that has been deleted must produce the same NotFound a real
// apiserver would, so the TTL race is reachable in demo mode instead of being a code path only
// production ever takes.
func (l *LogSource) Open(ctx context.Context, namespace, pod, container string) (io.ReadCloser, error) {
	live, err := l.Client.CoreV1().Pods(namespace).Get(ctx, pod, metav1.GetOptions{})
	if err != nil {
		// Passed through unchanged: watch.IsGone reads it to decide between "missing" and
		// "failed", and wrapping it would break that distinction.
		return nil, err
	}
	if runnerReaped(live) {
		// A runner pod the fake ARC has "already deleted". The same NotFound the apiserver would
		// answer with, constructed rather than wrapped so watch.IsGone recognises it exactly as it
		// recognises the real one — which is what turns this into archive.LogStateMissing and the
		// sentence the Runners screen prints about it. The pod is still in the tracker on purpose;
		// the reasoning is at demo.annotationReaped.
		return nil, apierrors.NewNotFound(corev1.Resource("pods"), pod)
	}
	body := strings.Join(l.lines(live, container), "\n") + "\n"
	return io.NopCloser(strings.NewReader(body)), nil
}

// LiveRunners is the cluster's read of a runner in progress with generated output, for the reason LogSource
// gives: the fake clientset has only one log to answer with.
type LiveRunners struct {
	port.LiveRunners
	Logs *LogSource
}

// RunnerLog implements port.LiveRunners. All of the output whatever tailLines asks: there is little of it.
func (l LiveRunners) RunnerLog(ctx context.Context, namespace, pod, container string, _ int64) (io.ReadCloser, error) {
	return l.Logs.Open(ctx, namespace, pod, container)
}

// lines picks the shape of output for this container.
func (l *LogSource) lines(pod *corev1.Pod, container string) []string {
	failed := containerFailed(pod, container)
	if isRunnerPod(pod) {
		// Asked before the container switch, not inside it. ARC's container is called "runner",
		// which would otherwise fall to the default branch and print a krow job's output over an
		// ARC runner's pod — the one thing the Runners screen exists to keep separate.
		return runnerLines(pod, container, failed)
	}
	switch container {
	case emit.ContainerClone:
		return cloneLines(pod, failed)
	case emit.ContainerDeps:
		return installLines(pod, failed)
	default:
		return mainLines(pod, failed)
	}
}

// containerFailed reports whether this container is the one that ended badly, so the generated
// output agrees with the exit code the archive records. Output that says "done" on a row marked
// failed is the kind of inconsistency that makes a reader distrust the whole screen.
func containerFailed(pod *corev1.Pod, container string) bool {
	for _, cs := range append(append([]corev1.ContainerStatus{},
		pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...) {
		if cs.Name != container {
			continue
		}
		return cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0
	}
	return false
}

func cloneLines(pod *corev1.Pod, failed bool) []string {
	url := envOf(pod, emit.ContainerClone, "KROW_GIT_URL")
	revision := envOf(pod, emit.ContainerClone, "KROW_GIT_REVISION")
	if failed {
		return []string{
			"Cloning into '" + model.CodeMountPath + "'...",
			"remote: Repository not found or access denied.",
			"fatal: Authentication failed for '" + url + "'",
		}
	}
	short := revision
	if len(short) > 7 {
		short = short[:7]
	}
	return []string{
		"Cloning into '" + model.CodeMountPath + "'...",
		"remote: Enumerating objects: 412, done.",
		"remote: Counting objects: 100% (412/412), done.",
		"Receiving objects: 100% (412/412), 1.21 MiB | 6.04 MiB/s, done.",
		"HEAD is now at " + short + " (detached)",
		"checked out " + revision,
	}
}

func installLines(pod *corev1.Pod, failed bool) []string {
	requirements := argsOf(pod, emit.ContainerDeps)
	if failed {
		out := []string{"Collecting dependencies"}
		if len(requirements) > 0 {
			out = append(out, "ERROR: Could not find a version that satisfies the requirement "+
				requirements[0])
		}
		return append(out, "ERROR: No matching distribution found")
	}
	// ansible-galaxy's own wording, because the archive parses it.
	//
	// The descriptor declares a resolvedPattern over these lines, and the watcher reads them into the
	// execution's dependency list — so a demo that printed pip-shaped output for a galaxy install
	// would show an empty list on the run page and teach the reader that the feature does not work.
	// Faking the *cluster* is the rule; faking it in a shape the product cannot read is not.
	if isGalaxy(pod) {
		out := []string{
			"Starting galaxy collection install process",
			"Process install dependency map",
		}
		for _, r := range requirements {
			name, version, _ := strings.Cut(r, ":==")
			out = append(out, fmt.Sprintf("Installing '%s:%s' to '/collections/ansible_collections/%s'",
				name, version, strings.ReplaceAll(name, ".", "/")))
		}
		// One transitive dependency, which is the whole reason the list is read from the output
		// rather than copied from the definition: this one appears in no definition anywhere.
		return append(out,
			"Installing 'ansible.utils:5.1.2' to '/collections/ansible_collections/ansible/utils'")
	}
	out := []string{}
	for _, r := range requirements {
		out = append(out, "  Downloading "+r)
	}
	return append(out, fmt.Sprintf("Successfully installed %d package(s)", len(requirements)))
}

// isGalaxy reports whether the install container was going to run ansible-galaxy.
func isGalaxy(pod *corev1.Pod) bool {
	for _, c := range pod.Spec.InitContainers {
		if c.Name != emit.ContainerDeps {
			continue
		}
		for _, token := range c.Command {
			if strings.Contains(token, "galaxy") {
				return true
			}
		}
	}
	return false
}

// mainLines is shaped by what the container was actually going to run, so an Ansible playbook
// reads like a playbook and a Python script like a script.
//
// Keyed on the command rather than on a runtime annotation, because the emitter does not put one
// on the pod — it stamps krow.dev/runtime on the CronJob and the Job, not on the template. Adding
// it there for the sake of prettier demo output would be changing what reaches a cluster to suit a
// fake, which is the wrong way round. The command is already in the pod spec and says the same
// thing.
func mainLines(pod *corev1.Pod, failed bool) []string {
	header := []string{
		"krow demo: this output was generated, and no container ran. The in-process fake cluster",
		"has no kubelet, so a fake one produced this pod and the real watcher archived it.",
		"",
	}

	var body []string
	switch {
	case isAnsible(pod):
		// Three hosts, matching the seeded inventory, and the recap below is why.
		//
		// One host would have made the per-host table on the execution page a table with one row —
		// technically correct and useless as a demonstration of the thing it exists for. Three, with
		// a different outcome each in the failing case, is what shows a reader that unreachable and
		// failed are different problems and that the table is the answer for a run over a fleet.
		body = []string{
			"PLAY [Converge] " + strings.Repeat("*", 50),
			"",
			"TASK [Gathering Facts] " + strings.Repeat("*", 43),
			"ok: [edge-01.fleet.internal]",
			"ok: [edge-02.fleet.internal]",
			"",
			"TASK [common : install base packages] " + strings.Repeat("*", 28),
			"changed: [edge-01.fleet.internal]",
			"ok: [edge-02.fleet.internal]",
			"",
		}
		if failed {
			body = append(body,
				`fatal: [edge-03.fleet.internal]: UNREACHABLE! => {"changed": false, `+
					`"msg": "Failed to connect to the host via ssh: Connection timed out"}`,
				"",
				"TASK [telemetry : template agent config] "+strings.Repeat("*", 25),
				`fatal: [edge-01.fleet.internal]: FAILED! => {"changed": false, `+
					`"msg": "Destination directory /etc/telemetry does not exist"}`,
				"",
				// The recap is the whole point of the failing case: the pod exits non-zero, and the
				// table is what says *which* hosts and *how* — one refused a connection, one failed a
				// task, one converged. The archive keeps the exit code as the outcome and this as the
				// detail; neither overrules the other.
				"PLAY RECAP "+strings.Repeat("*", 55),
				"edge-01.fleet.internal     : ok=2    changed=1    unreachable=0    failed=1    skipped=1",
				"edge-02.fleet.internal     : ok=3    changed=0    unreachable=0    failed=0    skipped=1",
				"edge-03.fleet.internal     : ok=0    changed=0    unreachable=1    failed=0    skipped=0")
		} else {
			body = append(body,
				"PLAY RECAP "+strings.Repeat("*", 55),
				"edge-01.fleet.internal     : ok=7    changed=2    unreachable=0    failed=0",
				"edge-02.fleet.internal     : ok=7    changed=0    unreachable=0    failed=0",
				"edge-03.fleet.internal     : ok=7    changed=1    unreachable=0    failed=0")
		}
	default:
		for _, p := range parametersOf(pod) {
			body = append(body, "parameter "+p)
		}
		body = append(body,
			"starting work",
			"processed 1 of 3",
			"processed 2 of 3",
			"processed 3 of 3")
		if failed {
			body = append(body,
				"Traceback (most recent call last):",
				`  File "`+model.CodeMountPath+`/main.py", line 14, in <module>`,
				"    raise RuntimeError(\"upstream returned 502\")",
				"RuntimeError: upstream returned 502")
		} else {
			body = append(body, "done")
		}
	}
	return append(header, body...)
}

// isAnsible reports whether the main container was going to run a playbook.
func isAnsible(pod *corev1.Pod) bool {
	for _, c := range pod.Spec.Containers {
		if c.Name != emit.ContainerMain {
			continue
		}
		for _, token := range c.Command {
			if strings.Contains(token, "ansible") {
				return true
			}
		}
	}
	return false
}

// envOf reads one environment variable off a container in the pod spec, which is where the
// emitter put the values this output quotes.
func envOf(pod *corev1.Pod, container, name string) string {
	for _, c := range allContainers(pod) {
		if c.Name != container {
			continue
		}
		for _, env := range c.Env {
			if env.Name == name {
				return env.Value
			}
		}
	}
	return ""
}

func argsOf(pod *corev1.Pod, container string) []string {
	for _, c := range allContainers(pod) {
		if c.Name == container {
			return c.Args
		}
	}
	return nil
}

// parametersOf reads the values this occurrence ran with, from the same annotation the watcher
// reads them from.
func parametersOf(pod *corev1.Pod) []string {
	raw := pod.Annotations[emit.AnnotationParameters]
	if raw == "" {
		return nil
	}
	// Printed as the annotation has them rather than re-parsed: this is illustrative output, and a
	// second JSON decode here would be a second place for the format to be wrong.
	trimmed := strings.Trim(raw, "{}")
	if trimmed == "" {
		return nil
	}
	var out []string
	for pair := range strings.SplitSeq(trimmed, ",") {
		out = append(out, strings.ReplaceAll(strings.ReplaceAll(pair, `"`, ""), ":", "="))
	}
	return out
}

func allContainers(pod *corev1.Pod) []corev1.Container {
	return append(append([]corev1.Container{}, pod.Spec.InitContainers...), pod.Spec.Containers...)
}
