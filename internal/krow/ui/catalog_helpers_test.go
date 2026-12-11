package ui

import (
	"testing"

	"krow/internal/krow/catalog"
)

// emptyCatalog is a loader over an empty directory.
//
// Server.Catalog is a concrete *catalog.Loader and several render paths call List on it, so a nil one
// would panic long before the assertion. Empty rather than populated because these tests pin a job to
// an image of its own: a descriptor here would be a second thing that could fail.
func emptyCatalog(t *testing.T) *catalog.Loader {
	t.Helper()
	loader := catalog.NewLoader(t.TempDir())
	if _, err := loader.Reload(); err != nil {
		t.Fatalf("load an empty catalog: %v", err)
	}
	return loader
}
