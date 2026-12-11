package ui

import (
	"net/http"

	"krow/internal/krow/port"
)

// activeRuns is the runs in progress the reader may see.
//
// The cluster knows no organisations, so the scope is applied here, on the definition id every emitted
// Job carries — the same key visibleSources restricts the archive by. A reader entitled to no
// definitions sees no runs. Nil Active (no cluster) is an empty list, not an error: there is nothing
// running anywhere krow can see. The screens read this and never the port, so no screen can forget
// the scope.
func (s *Server) activeRuns(r *http.Request) ([]port.ActiveRun, error) {
	if s.Active == nil {
		return nil, nil
	}
	runs, err := s.Active.Active(r.Context(), s.DefaultNamespace)
	if err != nil {
		return nil, err
	}
	scope := s.scope(r)
	if scope.Unrestricted() {
		return runs, nil
	}
	defs, err := s.Defs.List(r.Context(), "", scope)
	if err != nil {
		return nil, err
	}
	visible := make(map[string]bool, len(defs))
	for _, d := range defs {
		visible[d.UID] = true
	}
	out := runs[:0:0]
	for _, run := range runs {
		if visible[run.DefinitionID] {
			out = append(out, run)
		}
	}
	return out, nil
}
