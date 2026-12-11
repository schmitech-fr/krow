package catalog

import (
	"fmt"
	"regexp"
	"strings"

	"krow/internal/krow/model"
)

// Validation of spec.contributions, split out of validate() because it is the largest single thing
// a descriptor can get wrong and it is worth reading on its own.
//
// The standard is the one the rest of this file holds to: refuse anything the emitter would have to
// guess about, and refuse anything that would render as configuration doing nothing. A contribution
// that contributes no argv and no environment is the second kind — it would show up in the
// authoring form as a control the author fills in and the pod never sees.
var (
	contributionName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	// What the apiserver accepts as a Secret data key, mirrored from model's own rule so a
	// descriptor cannot name a key a Secret could never carry.
	secretKeyName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	envVarName    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// maxContributionNameLength keeps "cred-<name>" inside Kubernetes' 63-character volume-name budget
// with room to spare. Every shipped contribution is well under it; the limit exists so a long one
// fails at load rather than at apply.
const maxContributionNameLength = 40

func validateContributions(d model.RuntimeDescriptor) error {
	// Both forms of the inventory declaration. Rejected rather than merged: merging would put two
	// -i flags on one command line, and picking one silently would make the file disagree with the
	// manifest. See RuntimeDescriptor.Normalise for the desugaring this protects.
	if len(d.Spec.InventoryArgs) > 0 {
		if _, ok := d.Spec.InventoryContribution(); ok {
			return fmt.Errorf("spec.inventoryArgs and a contribution with when: inventory are both " +
				"declared. inventoryArgs is shorthand for exactly that contribution — keep one")
		}
	}

	seen := map[string]bool{}
	inventories := 0
	hostKeys := 0
	// Every environment variable the main container will carry, so a contribution cannot introduce
	// a second entry for a name already taken. Kubernetes merges an env list by name: a repeat is
	// not last-wins, it is an object the apiserver refuses whole, and the failure surfaces naming a
	// container rather than this file.
	envOwner := map[string]string{}
	for _, e := range d.Spec.Env {
		envOwner[e.Name] = "spec.env"
	}
	if d.Spec.Dependencies.Manager != model.DependencyManagerNone {
		for _, e := range d.Spec.Dependencies.InjectEnv {
			envOwner[e.Name] = "spec.dependencies.injectEnv"
		}
	}

	for i, c := range d.Spec.Contributions {
		field := fmt.Sprintf("spec.contributions[%d]", i)
		switch {
		case c.Name == "":
			return fmt.Errorf("%s.name is empty: a definition references a contribution by name", field)
		case !contributionName.MatchString(c.Name):
			return fmt.Errorf("%s.name %q must be a lowercase DNS label", field, c.Name)
		case len(c.Name) > maxContributionNameLength:
			// The name becomes a volume name ("cred-<name>") and a path element. Capped here so a
			// long one is a legible refusal rather than a pod the apiserver rejects for a
			// 63-character limit nobody typed.
			return fmt.Errorf("%s.name is %d characters; at most %d, because it becomes a volume "+
				"name and a directory under %s", field, len(c.Name), maxContributionNameLength,
				model.CredentialMountDir)
		case seen[c.Name]:
			return fmt.Errorf("%s: duplicate contribution name %q", field, c.Name)
		}
		seen[c.Name] = true
		field = fmt.Sprintf("spec.contributions[%s]", c.Name)

		if err := checkTemplates(field, c.Args, c.Env); err != nil {
			return err
		}
		if err := claimEnv(field, envOwner, c.Env); err != nil {
			return err
		}

		switch c.When {
		case model.ContributionInventory:
			inventories++
			if inventories > 1 {
				return fmt.Errorf("%s: a second contribution with when: inventory. A definition "+
					"carries one host list, so a runtime declares one way of passing it", field)
			}
			if !strings.Contains(strings.Join(c.Args, " "), "{{ .InventoryPath }}") {
				return fmt.Errorf("%s.args never references {{ .InventoryPath }}, so the mounted "+
					"inventory would not reach %s — the play would run against its implicit "+
					"localhost with every host silently skipped", field, d.Spec.Command[0])
			}
			if len(c.Keys) > 0 || c.CredentialType != "" || c.Type != "" {
				return fmt.Errorf("%s: an inventory contribution takes only args and env", field)
			}

		case model.ContributionInventoryKeys:
			hostKeys++
			if hostKeys > 1 {
				return fmt.Errorf("%s: a second contribution with when: inventory-host-keys. An "+
					"inventory carries one known_hosts, so a runtime declares one way of using it", field)
			}
			// It must actually reference the file, or the condition is decoration: a contribution
			// that renders only when there are host keys and then never names them is a runtime
			// that verifies nothing while looking as though it does.
			if !strings.Contains(strings.Join(append(append([]string{}, c.Args...), envValues(c.Env)...), " "),
				"{{ .KnownHostsPath }}") {
				return fmt.Errorf("%s never references {{ .KnownHostsPath }}, so the mounted host "+
					"keys would not reach %s — every host would fail verification against a file "+
					"nothing points at", field, d.Spec.Command[0])
			}
			if len(c.Keys) > 0 || c.CredentialType != "" || c.Type != "" {
				return fmt.Errorf("%s: an inventory-host-keys contribution takes only args and env", field)
			}

		case model.ContributionCredential:
			if err := checkCredentialContribution(field, c); err != nil {
				return err
			}
			for _, k := range c.Keys {
				if err := checkTemplates(field+".keys["+k.Key+"]", k.Args, k.Env); err != nil {
					return err
				}
				if err := claimEnv(field+".keys["+k.Key+"]", envOwner, k.Env); err != nil {
					return err
				}
				if k.As == model.ContributionKeyEnv {
					if err := claimEnvName(field+".keys["+k.Key+"]", envOwner, k.EnvName); err != nil {
						return err
					}
				}
			}

		case model.ContributionOption:
			if err := checkOptionContribution(field, c); err != nil {
				return err
			}

		case model.ContributionAlways:
			if len(c.Args) == 0 && len(c.Env) == 0 {
				return fmt.Errorf("%s contributes neither args nor env, so it does nothing", field)
			}
			if len(c.Keys) > 0 || c.CredentialType != "" || c.Type != "" {
				// Notably no keys: an unconditional contribution wires no credential, so naming a key
				// here would be a descriptor asking for a Secret nothing bound to it.
				return fmt.Errorf("%s: this contribution takes only args and env", field)
			}

		case "":
			return fmt.Errorf("%s.when is empty: say when this applies — always, inventory, "+
				"credential or option", field)
		default:
			return fmt.Errorf("%s.when %q is not a known condition (always, inventory, "+
				"inventory-host-keys, credential, option)", field, c.When)
		}
	}
	return nil
}

// checkCredentialContribution refuses a credential wiring the emitter could not project.
func checkCredentialContribution(field string, c model.Contribution) error {
	switch {
	case c.CredentialType == "":
		return fmt.Errorf("%s.credentialType is empty: which kind of credential fills this", field)
	case !c.CredentialType.Valid():
		return fmt.Errorf("%s.credentialType %q is not a known credential type", field, c.CredentialType)
	case len(c.Keys) == 0:
		return fmt.Errorf("%s declares no keys, so binding a credential to it would mount nothing", field)
	case c.Type != "":
		return fmt.Errorf("%s: type belongs to an option contribution, not to a credential", field)
	}

	seen := map[string]bool{}
	for _, k := range c.Keys {
		at := fmt.Sprintf("%s.keys[%s]", field, k.Key)
		switch {
		case k.Key == "":
			return fmt.Errorf("%s.keys: a key with no name", field)
		case !secretKeyName.MatchString(k.Key):
			return fmt.Errorf("%s: %q is not a valid Secret key", at, k.Key)
		case seen[k.Key]:
			return fmt.Errorf("%s: duplicate key %q", at, k.Key)
		}
		seen[k.Key] = true

		switch k.As {
		case model.ContributionKeyFile:
			if k.EnvName != "" {
				return fmt.Errorf("%s: envName is for a key projected as an environment variable; "+
					"this one is a file. Point a variable at it with env instead", at)
			}
			if len(k.Args) == 0 && len(k.Env) == 0 {
				// A file nothing references is a file the runtime never reads. ssh is the exception
				// people reach for — it finds ~/.ssh by itself — but the pod's HOME is /tmp and
				// nothing links the two, so silence here really does mean nothing happens.
				return fmt.Errorf("%s is projected as a file that no args and no env reference, so "+
					"the runtime would never read it", at)
			}
		case model.ContributionKeyEnv:
			if k.EnvName == "" {
				return fmt.Errorf("%s.envName is empty: a key projected into the environment needs "+
					"a variable name", at)
			}
			if !envVarName.MatchString(k.EnvName) {
				return fmt.Errorf("%s.envName %q is not a valid environment variable name", at, k.EnvName)
			}
			// There is no file, so there is no path to interpolate. A template reaching for one
			// would render an empty string and produce a flag pointing at nothing.
			for _, tmpl := range append(append([]string{}, k.Args...), envValues(k.Env)...) {
				if strings.Contains(tmpl, ".CredentialFile") {
					return fmt.Errorf("%s references {{ .CredentialFile }} but is projected into the "+
						"environment, not as a file — there is no path to point at", at)
				}
			}
		case "":
			return fmt.Errorf("%s.as is empty: say file or env", at)
		default:
			return fmt.Errorf("%s.as %q is not a known target (file, env)", at, k.As)
		}
	}
	return nil
}

// checkOptionContribution refuses an option the form could not render or the emitter could not use.
func checkOptionContribution(field string, c model.Contribution) error {
	if len(c.Args) == 0 && len(c.Env) == 0 {
		return fmt.Errorf("%s contributes neither args nor env: the form would ask for a value the "+
			"job never receives", field)
	}
	if len(c.Keys) > 0 || c.CredentialType != "" {
		return fmt.Errorf("%s: keys and credentialType belong to a credential contribution", field)
	}
	switch c.Type {
	case model.ParameterTypeString, model.ParameterTypeInt:
	case model.ParameterTypeBool:
		// A boolean is a flag that is either present or absent, so there is no value to interpolate.
		// Allowing one would produce `--check=1`, which ansible-playbook rejects.
		for _, tmpl := range append(append([]string{}, c.Args...), envValues(c.Env)...) {
			if strings.Contains(tmpl, ".Value") {
				return fmt.Errorf("%s is a bool and references {{ .Value }}. A boolean option "+
					"contributes its args or not at all — there is no value to render", field)
			}
		}
	case model.ParameterTypeChoice:
		if len(c.Options) == 0 {
			return fmt.Errorf("%s is a choice with no options", field)
		}
	case "":
		return fmt.Errorf("%s.type is empty: string, int, bool or choice", field)
	default:
		return fmt.Errorf("%s.type %q is not a known type", field, c.Type)
	}
	if c.Type != model.ParameterTypeChoice && len(c.Options) > 0 {
		return fmt.Errorf("%s: options are only meaningful for a choice", field)
	}
	if c.Type != model.ParameterTypeBool &&
		!strings.Contains(strings.Join(append(append([]string{}, c.Args...), envValues(c.Env)...), " "), ".Value") {
		// A valued option whose templates never mention the value renders the same flag whatever
		// was typed — a control that looks like it does something.
		return fmt.Errorf("%s takes a value but no template references {{ .Value }}, so what the "+
			"author types would be discarded", field)
	}
	return nil
}

func checkTemplates(field string, args []string, env []model.EnvVar) error {
	for i, a := range args {
		if err := model.CheckTemplate(a); err != nil {
			return fmt.Errorf("%s.args[%d]: %w", field, i, err)
		}
	}
	for _, e := range env {
		if e.Name == "" {
			return fmt.Errorf("%s.env: a variable with no name", field)
		}
		if !envVarName.MatchString(e.Name) {
			return fmt.Errorf("%s.env: %q is not a valid environment variable name", field, e.Name)
		}
		if err := model.CheckTemplate(e.Value); err != nil {
			return fmt.Errorf("%s.env[%s]: %w", field, e.Name, err)
		}
	}
	return nil
}

func claimEnv(field string, owner map[string]string, env []model.EnvVar) error {
	for _, e := range env {
		if err := claimEnvName(field, owner, e.Name); err != nil {
			return err
		}
	}
	return nil
}

// claimEnvName records one variable name, refusing a second claim on it.
//
// The refusal message names both claimants, because the fix depends on which one is wrong and the
// apiserver's version of this error names neither.
func claimEnvName(field string, owner map[string]string, name string) error {
	if name == "" {
		return nil
	}
	if prev, taken := owner[name]; taken {
		return fmt.Errorf("%s and %s both set %s. Kubernetes merges an env list by name, so two "+
			"entries for one variable make the apiserver refuse the whole pod", field, prev, name)
	}
	owner[name] = field
	return nil
}

func envValues(env []model.EnvVar) []string {
	out := make([]string, 0, len(env))
	for _, e := range env {
		out = append(out, e.Value)
	}
	return out
}
