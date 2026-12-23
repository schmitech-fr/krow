package apply

import (
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"krow/internal/krow/port"
)

// The chart grants krow list and watch on pods in the runners' namespace and no `get`, so the read of one
// runner is a LIST. And only a runner is answered: another pod of that namespace is not found.
func TestARunnerIsReadWithoutAGetAndOnlyARunner(t *testing.T) {
	pod := func(name string, labels map[string]string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "arc-runners", Labels: labels},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "runner"}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	}
	client := fake.NewClientset(pod("ci-runner-a", map[string]string{labelScaleSetName: "ci"}), pod("other", nil))
	c := &Cluster{Client: client}

	got, err := c.Runner(t.Context(), "arc-runners", "ci-runner-a")
	if err != nil || got.ScaleSet != "ci" || len(got.Steps) != 1 {
		t.Fatalf("got %+v, %v", got, err)
	}
	for _, name := range []string{"other", "absent"} {
		if _, err := c.Runner(t.Context(), "arc-runners", name); !errors.Is(err, port.ErrNotFound) {
			t.Errorf("%s: %v, want not found", name, err)
		}
	}
	for _, a := range client.Actions() {
		if a.GetVerb() != "list" {
			t.Errorf("used %s on %s", a.GetVerb(), a.GetResource().Resource)
		}
	}
}
