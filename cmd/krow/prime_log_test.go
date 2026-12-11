package main

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Audit OBS-6: an unknown kind — the CRD never applied, the ordinary state after a helm upgrade — is
// Info and names the file; any other LIST failure is a Warn that carries the error.
func TestAMissingCRDIsInfoAndAFailedListIsAWarning(t *testing.T) {
	gr := schema.GroupResource{Group: "krow.dev", Resource: "projects"}
	for _, tc := range []struct {
		name, level, want string
		err               error
	}{
		{"kind unknown", "INFO", "krow.dev_projects.yaml", fmt.Errorf("list: %w", apierrors.NewNotFound(gr, ""))},
		{"forbidden", "WARN", "forbidden", fmt.Errorf("list: %w", apierrors.NewForbidden(gr, "", errors.New("no list")))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			logPrimeFailure(slog.New(slog.NewTextHandler(&buf, nil)), "Project", "krow.dev_projects.yaml",
				"consequence", tc.err)
			out := buf.String()
			if !strings.Contains(out, "level="+tc.level) || !strings.Contains(out, tc.want) {
				t.Errorf("logged %q, want level %s mentioning %q", out, tc.level, tc.want)
			}
		})
	}
}
