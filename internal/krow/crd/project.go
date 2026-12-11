package crd

import (
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"

	"krow/internal/krow/model"
)

// The Project CR: the git repositories, declarable in git.
//
// It closes the loop the other three left open. A `Definition` has been declarable since this
// package existed and an `Inventory` since 2026-08-10, but the repository a definition clones from
// could only ever be registered on a screen — so a GitOps installation could express the job and the
// fleet it runs against, and not the code it runs. Worse than incomplete: since 2026-08-03 the
// authoring form has offered **no free-text clone URL at all**, because the URL a job clones must
// come from a library row and not from a request body. That rule is right and it is what made the
// gap total — a `Definition` CR naming `projectRef: infra` was refused, in a cluster where nothing
// could create `infra`, with the remedy being "open the web UI".
//
// ## What is safe to put here
//
// Everything in the spec, and it is worth being explicit because the object next door could not be
// one. `credentialRef` is a **name**, exactly as it is on a Definition: the resolved Secret name is
// derived by ui.LibraryResolver and has no property in any schema krow ships. `knownHosts` is a host
// key, public by construction — every client is handed one on connect. There is no field here that
// could carry material krow never stores, which is what a `Credential` CR would have needed and is
// why that one stays closed.
//
// ## What it deliberately cannot say
//
// Its organisation, like every other CR here: the instance decides once, with --crd-organisation.
// A CR naming its own owner would turn write access to one namespace into write access to every
// team's library, and the object a pipeline applies is not reviewed by the team that would receive
// it.

// Project identifiers. They match deploy/helm/krow/crds/krow.dev_projects.yaml.
const (
	ProjectKind     = "Project"
	ProjectResource = "projects"
)

// ProjectGVR is the dynamic client's coordinate for a Project.
var ProjectGVR = schema.GroupVersionResource{
	Group: Group, Version: Version, Resource: ProjectResource,
}

// Project is the CR as krow reads it: model.ProjectSpec unchanged, plus the metadata to key on.
//
// The model type verbatim rather than a parallel struct — the payoff of the model's stdlib-only
// rule, which keeps its JSON tags metav1-shaped, so this is a decode and not a translation.
type Project struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec model.ProjectSpec `json:"spec"`
}

// ProjectFromUnstructured decodes a watched object.
func ProjectFromUnstructured(u *unstructured.Unstructured) (Project, error) {
	raw, err := u.MarshalJSON()
	if err != nil {
		return Project{}, fmt.Errorf("read Project %s/%s: %w", u.GetNamespace(), u.GetName(), err)
	}
	var p Project
	// Not UnmarshalStrict, for the reason FromUnstructured records: a cluster may hold a CR written
	// against a newer krow, and refusing one unknown field would take out every repository on a
	// rollback. The apiserver has already pruned what the schema does not declare — which is both
	// the check that matters and, as the Inventory CR exists to remember, a silent one.
	if err := yaml.Unmarshal(raw, &p); err != nil {
		return Project{}, fmt.Errorf("decode Project %s/%s: %w", u.GetNamespace(), u.GetName(), err)
	}
	return p, nil
}

// ToModel converts the CR into the library object.
//
// Nothing is cleared on the way through, unlike Definition.ToModel, and the absence of that step is
// worth a sentence because its presence there is a security property. A Definition CR has four
// fields it must not be able to set, all of them resolved Secret names. A Project has none: its
// `credentialRef` is the name a person picks from the library, the same input the form takes, and
// the Secret behind it is resolved later by the one component allowed to do so.
func (p Project) ToModel(namespace, organisation string) model.Project {
	return model.Project{
		ObjectMeta: model.ObjectMeta{
			Name: p.Name,
			// The *jobs* namespace and not the CR's. They are usually the same and need not be: the
			// library is keyed on the namespace krow emits into, so a CR applied elsewhere must not
			// be able to register a repository outside that choice.
			Namespace: namespace,
			// Owned by the organisation the reconciler is configured for, like every CR-managed
			// object. '' is not a possible value here: since migration 0007 no scope admits it, so
			// a row carrying it is in the database and on nobody's screen.
			Organisation: organisation,
			ManagedBy:    p.Namespace + "/" + p.Name,
		},
		Spec: p.Spec,
		// HostKeysScannedAt is deliberately absent. A host key committed to git was not fetched by
		// krow, and a scan date over something somebody pasted by hand is worse than no date at all
		// — the whole purpose of the field is to say how old krow's own observation is.
	}
}
