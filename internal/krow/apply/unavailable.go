// Package apply holds the cluster write path.
//
// Two implementations, and both are load-bearing. Cluster resolves images, compiles the
// definition through the emitter and server-side applies the result; Unavailable refuses and
// names the reason. The UI is wired against port.Applier and never learns which it got, which
// is what makes "what happens when there is no cluster" answerable in one place.
//
// Unavailable is deliberately loud rather than silently inert. A "Run" button that returns 200
// and does nothing is worse than no button: the operator concludes the job ran.
package apply

import (
	"context"
	"fmt"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// Unavailable refuses every write and explains why in the refusal.
//
// Reason is shown to the user verbatim, so it has to name the actual situation:
// "demo mode" and "the emitter is not implemented" send someone to very different
// places.
type Unavailable struct {
	Reason string
}

var _ port.Applier = Unavailable{}

func (u Unavailable) Apply(_ context.Context, d model.Definition) (port.Applied, error) {
	return port.Applied{}, fmt.Errorf("apply %s/%s: %s: %w",
		d.Namespace, d.Name, u.reason(), port.ErrClusterUnavailable)
}

func (u Unavailable) Launch(_ context.Context, d model.Definition, _ port.LaunchRequest) (port.Launched, error) {
	return port.Launched{}, fmt.Errorf("launch %s/%s: %s: %w",
		d.Namespace, d.Name, u.reason(), port.ErrClusterUnavailable)
}

func (u Unavailable) Cancel(_ context.Context, d model.Definition, jobName string) (port.Cancelled, error) {
	return port.Cancelled{Namespace: d.Namespace, JobName: jobName},
		fmt.Errorf("cancel %s/%s: %s: %w", d.Namespace, jobName, u.reason(), port.ErrClusterUnavailable)
}

func (u Unavailable) Remove(_ context.Context, d model.Definition) error {
	return fmt.Errorf("remove %s/%s: %s: %w", d.Namespace, d.Name, u.reason(), port.ErrClusterUnavailable)
}

func (u Unavailable) reason() string {
	if u.Reason == "" {
		return "no cluster is attached"
	}
	return u.Reason
}
