// Package jobtemplate holds the ready-to-use starting points the authoring form can open with.
//
// A template is data, one YAML file per template, for the same reason a runtime is: adding one must
// never be a code change. It is not *in* catalog/ for two reasons that were both checked before this
// directory was chosen. The chart's catalog.runtimes value mounts a ConfigMap over /etc/krow/catalog,
// which replaces that directory rather than merging with it, so anything shipped there vanishes the
// moment an operator customises a runtime. And catalog.Loader walks that directory recursively and
// refuses any YAML document that is not a Runtime, so catalog/templates/ would have taken the whole
// catalogue down with "kind must be Runtime". Embedding sidesteps both, at the cost that a template
// cannot be changed without a new image, which is acceptable for something that is only a default in
// a form: an operator who wants a different one edits the form, or saves a job and copies it.
//
// **What a template is not.** It is not a stored object and not a parent: nothing about it is recorded
// on the definition it helped write, so there is no column, no migration and no link back, and editing
// a template later reaches no existing job. The emitter does not know templates exist, and neither does
// the save path, which sees an ordinary submission of the ordinary form. Anything else would be a second
// source of truth about what a job is.
//
// **What a template cannot hold.** Nothing site-specific and nothing the library owns: the types below
// have no field for a repository, an inventory, a credential name or a Secret name, and the decode is
// strict, so a file naming one fails the build instead of being pruned. A template says *what kind* of
// credential a slot wants; picking one is the author's, because krow cannot invent one.
package jobtemplate

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"sync"

	"sigs.k8s.io/yaml"

	"krow/internal/krow/model"
)

// APIVersion and Kind every template file declares. Checked for the reason catalog checks its own:
// a stray YAML file fails loudly instead of being half-parsed into a template with empty fields. It is
// a file header and not a custom resource; no CRD declares it and nothing in a cluster ever holds one.
const (
	APIVersion = "krow.dev/v1alpha1"
	Kind       = "JobTemplate"
)

// ErrUnknown is what Get answers for a name no shipped template carries.
var ErrUnknown = errors.New("no such job template")

//go:embed templates/*.yaml
var files embed.FS

// Template is one starting point.
//
// Its fields mirror what the authoring form can carry and nothing more. model.ScheduleSpec and
// model.ExecutionPolicy are deliberately not reused: both hold fields the form does not offer, and a
// template setting one would lose it silently on the first save, so what looks like a working default
// would be a value that never reached a job.
type Template struct {
	Name string
	Spec
}

// Spec is the body of a template file.
type Spec struct {
	DisplayName string `json:"displayName"`
	Description string `json:"description"`
	// Notes is what the author has to know that no field can say, shown above the form when it opens.
	Notes string `json:"notes,omitempty"`

	// Runtime is a catalog entry. A test holds it to the shipped catalog, so retiring a runtime that a
	// template names fails the build rather than leaving a button that cannot work.
	Runtime string `json:"runtime"`
	// Entrypoint is the path inside whichever repository the author picks. An editable default: it is
	// what the playbook is conventionally called, and the form says nothing is checked until a run.
	Entrypoint string `json:"entrypoint"`

	// Credentials names the runtime's credential contributions this job needs. A name out of the
	// descriptor and never a credential: the type comes from the descriptor too, so a template cannot
	// disagree with the runtime about what a slot accepts.
	Credentials []string `json:"credentials,omitempty"`
	// Secrets are the secret references the code reads for itself.
	Secrets []SecretSlot `json:"secrets,omitempty"`

	// Options are values for the runtime's own operating flags. Whether one can be changed for a single
	// run is the descriptor's promptOnLaunch and not the template's: a template that could widen that
	// would be a second place deciding what a launch may override.
	Options []model.OptionValue `json:"options,omitempty"`
	// Parameters are the launch-time questions. Every parameter is prompted on a manual launch and frozen
	// for a scheduled one, which is the model's rule, so there is no per-parameter switch to carry.
	Parameters []model.ParameterSpec `json:"parameters,omitempty"`
	// Requirements are the dependencies, in the runtime manager's own spelling. For ansible-galaxy that
	// is one exact version each, which model.Validate holds them to.
	Requirements []string `json:"requirements,omitempty"`

	// Schedule is a suggestion. There is no field saying whether it starts active, because it never
	// does: see the comment on ui.formFromTemplate.
	Schedule *Schedule `json:"schedule,omitempty"`

	Execution Execution                  `json:"execution"`
	Resources model.ResourceRequirements `json:"resources"`
	Network   Network                    `json:"network"`
}

// SecretSlot is one secret reference with the credential left out.
//
// The absence is the point: no field here can name a credential or a Secret, so the strict decode
// refuses a file that tries. CredentialType only decides what the form may preselect.
type SecretSlot struct {
	Name           string                 `json:"name"`
	CredentialType model.CredentialType   `json:"credentialType"`
	Key            string                 `json:"key"`
	Target         model.SecretTargetKind `json:"target"`
	// Destination is the variable name or the file path, per Target — the form's one column for both.
	Destination string `json:"destination"`
}

// Schedule is the part of model.ScheduleSpec the form offers.
type Schedule struct {
	Cron                    string                  `json:"cron"`
	TimeZone                string                  `json:"timeZone,omitempty"`
	ConcurrencyPolicy       model.ConcurrencyPolicy `json:"concurrencyPolicy,omitempty"`
	StartingDeadlineSeconds int64                   `json:"startingDeadlineSeconds,omitempty"`
}

// Execution is the part of model.ExecutionPolicy the form offers.
type Execution struct {
	BackoffLimit            int32 `json:"backoffLimit"`
	ActiveDeadlineSeconds   int64 `json:"activeDeadlineSeconds"`
	TTLSecondsAfterFinished int32 `json:"ttlSecondsAfterFinished"`
}

// Network is the part of model.NetworkPolicySpec a template may suggest.
//
// The egress mode and nothing else. allowCIDRs is a statement about somebody's network, which is
// site-specific by construction, and allowPorts has no control on the form to survive a save.
type Network struct {
	EgressMode model.EgressMode `json:"egressMode"`
}

// file is the on-disk shape.
type file struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec Spec `json:"spec"`
}

// parse decodes one file. Strict, unlike a structural schema's silent pruning — which this repository
// has already paid for once: a field the type does not declare is a template that does not do what its
// file says, and the place to find that out is the build.
func parse(filename string, data []byte) (Template, error) {
	var f file
	if err := yaml.UnmarshalStrict(data, &f); err != nil {
		return Template{}, fmt.Errorf("job template %s: %w", filename, err)
	}
	if f.APIVersion != APIVersion || f.Kind != Kind {
		return Template{}, fmt.Errorf("job template %s: apiVersion/kind is %s/%s, want %s/%s",
			filename, f.APIVersion, f.Kind, APIVersion, Kind)
	}
	// The name is what the URL carries and the filename is what a reader greps for, so the two agreeing
	// is what keeps "open the file for that button" a one-step job.
	if want := strings.TrimSuffix(path.Base(filename), path.Ext(filename)); f.Metadata.Name != want {
		return Template{}, fmt.Errorf("job template %s: metadata.name is %q, want %q to match the file",
			filename, f.Metadata.Name, want)
	}
	s := f.Spec
	switch {
	case s.DisplayName == "":
		return Template{}, fmt.Errorf("job template %s: spec.displayName is required", filename)
	case s.Runtime == "":
		return Template{}, fmt.Errorf("job template %s: spec.runtime is required", filename)
	case s.Entrypoint == "":
		return Template{}, fmt.Errorf("job template %s: spec.entrypoint is required", filename)
	case s.Schedule != nil && s.Schedule.Cron == "":
		return Template{}, fmt.Errorf("job template %s: spec.schedule needs a cron, or no schedule at all", filename)
	}
	return Template{Name: f.Metadata.Name, Spec: s}, nil
}

// load reads every embedded file once. The files cannot change while the process runs, and the whole
// set either parses or does not, so one error covers every caller.
var load = sync.OnceValues(func() ([]Template, error) {
	entries, err := fs.ReadDir(files, "templates")
	if err != nil {
		return nil, fmt.Errorf("list job templates: %w", err)
	}
	out := make([]Template, 0, len(entries))
	for _, e := range entries {
		name := path.Join("templates", e.Name())
		data, err := files.ReadFile(name)
		if err != nil {
			return nil, fmt.Errorf("read job template %s: %w", name, err)
		}
		t, err := parse(name, data)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
})

// All returns every shipped template, ordered by name. The slice is shared and must not be modified.
func All() ([]Template, error) { return load() }

// Get returns the template called name, or an error wrapping ErrUnknown.
func Get(name string) (Template, error) {
	all, err := load()
	if err != nil {
		return Template{}, err
	}
	for _, t := range all {
		if t.Name == name {
			return t, nil
		}
	}
	return Template{}, fmt.Errorf("%q: %w", name, ErrUnknown)
}

// Sources returns each template's raw bytes by file name, for the test that reads what a template file
// says rather than what the decoder kept. A comment naming a customer is still a site-specific string.
func Sources() (map[string][]byte, error) {
	entries, err := fs.ReadDir(files, "templates")
	if err != nil {
		return nil, fmt.Errorf("list job templates: %w", err)
	}
	out := make(map[string][]byte, len(entries))
	for _, e := range entries {
		data, err := files.ReadFile(path.Join("templates", e.Name()))
		if err != nil {
			return nil, fmt.Errorf("read job template %s: %w", e.Name(), err)
		}
		out[e.Name()] = data
	}
	return out, nil
}
