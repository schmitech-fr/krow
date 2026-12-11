package ui

import (
	"context"

	"krow/internal/krow/model"
)

// The job page's tabs. Each one is an address (?tab=), rendered by the server, so a tab can be
// bookmarked and sent, works without JavaScript, and the page reads only what the open tab shows —
// the Manifest tab builds the manifests, and nothing else does.

const (
	tabDetails       = "details"
	tabSurvey        = "survey"
	tabSchedule      = "schedule"
	tabExecutions    = "executions"
	tabNotifications = "notifications"
	tabManifest      = "manifest"
)

// JobTab is one entry of the tab bar.
type JobTab struct{ Key, Label string }

var jobTabs = []JobTab{
	{tabDetails, "Details"},
	{tabSurvey, "Survey"},
	{tabSchedule, "Schedule & triggers"},
	{tabExecutions, "Jobs"},
	{tabNotifications, "Notifications"},
	{tabManifest, "Manifest"},
}

// jobTab is the tab a query asks for, Details when it names none or one that does not exist.
func jobTab(q string) string {
	for _, t := range jobTabs {
		if t.Key == q {
			return q
		}
	}
	return tabDetails
}

// manifestRenderer is the part of the cluster applier that can say what an apply would send without
// sending it. An interface of its own rather than a method on port.Applier: an instance with no cluster
// has nothing to render with, and the refusing applier is then simply not one of these.
type manifestRenderer interface {
	Render(ctx context.Context, d model.Definition) ([]byte, error)
}

// renderManifest is the Manifest tab: the YAML, or the sentence saying why there is none.
func (s *Server) renderManifest(ctx context.Context, d model.Definition) (string, string) {
	r, ok := s.Applier.(manifestRenderer)
	if !ok {
		return "", "No cluster is attached, so there is nothing to render the manifests against."
	}
	out, err := r.Render(ctx, d)
	if err != nil {
		return "", "The manifests could not be rendered: " + err.Error()
	}
	return string(out), ""
}
