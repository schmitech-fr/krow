package demo

import (
	"context"
	"fmt"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
	"krow/internal/krow/store"
)

// The seeded library: the credentials and repositories the generated definitions were
// authored from.
//
// It is not decoration, and it is not optional. A definition may only reference a credential
// that exists in the library — that is the product's central secrets rule — so a demo that
// seeded ten definitions and an empty library would be a demo where every seeded job is
// unopenable in the editor and unsaveable, because the credential it names is not there.
// Seeding both keeps the generated data internally consistent, which is the same standard
// the rest of the seeder holds itself to.
//
// It also makes the flow the product is built around available with nothing installed:
// register a credential, use it to register a repository, author a job against that
// repository. The seeded rows are the worked example of each step.
//
// Every credential here is created the way the product creates one: krow writes the Secret,
// names it after the credential, and records Managed. Adopting a Secret by name is not a
// thing krow does any more — a credential exists only if krow made the material behind it —
// so seeding one that way would be generating data the UI could not have produced, which is
// the one thing the seeder is not allowed to do. SeedClusterSecrets writes the Secrets
// themselves, through the same secretwrite path the credential form uses.

// libraryCredential is one seeded credential, plus the fake keys to materialise for it.
type libraryCredential struct {
	name        string
	displayName string
	description string
	kind        model.CredentialType
	keys        []string
}

// seededCredentials are exactly the credentials the blueprints reference.
//
// Kept as one list next to the blueprints rather than derived from them, because the
// relationship has to be checkable in both directions: TestSeededLibraryCoversEveryBlueprintReference
// fails if a blueprint references something absent here, and that test is the reason the
// seeded data cannot quietly drift out of agreement with itself.
func seededCredentials() []libraryCredential {
	return []libraryCredential{
		{
			name: "git-data-pipelines", displayName: "data-pipelines deploy token",
			description: "Read-only HTTPS token for the data-pipelines repository.",
			kind:        model.CredentialGitToken,
			keys:        []string{"username", "password"},
		},
		{
			name: "git-docs-site", displayName: "docs-site deploy key",
			description: "SSH key for the docs repository, cloned over ssh://.",
			kind:        model.CredentialSSH,
			keys:        []string{"ssh-privatekey"},
		},
		{
			name: "git-fleet-playbooks", displayName: "fleet-playbooks deploy key",
			description: "SSH key for the Ansible playbook repository, cloned over ssh://.",
			kind:        model.CredentialSSH,
			keys:        []string{"ssh-privatekey"},
		},
		{
			name: "ansible-vault", displayName: "Ansible vault password",
			description: "Decrypts the vaulted variables in the fleet playbooks.",
			// A typed credential and no longer a generic one. As a generic secret the author had to
			// invent a mount path and set ANSIBLE_VAULT_PASSWORD_FILE to match; the type is what lets
			// the runtime descriptor own both ends.
			kind: model.CredentialVaultPassword,
			keys: []string{model.VaultPasswordKey},
		},
		{
			name: "fleet-hosts", displayName: "Fleet machine login",
			description: "The SSH identity the fleet playbooks log in with. No known_hosts: host " +
				"keys belong to the inventory, which is the only object that knows what a play " +
				"connects to.",
			kind: model.CredentialSSH,
			keys: []string{"username", "ssh-privatekey", "become-password"},
		},
		{
			name: "reporting-db", displayName: "Reporting database",
			description: "Read-only role on the reporting replica.",
			kind:        model.CredentialGeneric,
			keys:        []string{"password"},
		},
		{
			name: "reports-api", displayName: "Reports API token",
			description: "Bearer token for the internal reporting API.",
			kind:        model.CredentialGeneric,
			keys:        []string{"token"},
		},
		{
			name: "warehouse-dsn", displayName: "Warehouse DSN",
			description: "Connection string for the analytics warehouse.",
			kind:        model.CredentialGeneric,
			keys:        []string{"dsn"},
		},
		{
			name: "cdn-credentials", displayName: "CDN publishing keys",
			description: "S3-compatible credentials for the docs bucket.",
			kind:        model.CredentialGeneric,
			keys:        []string{"aws-access-key-id", "aws-secret-access-key"},
		},
		{
			name: "finance-ledger", displayName: "Ledger database",
			description: "Write role on the finance ledger. Used by the quarterly close only.",
			kind:        model.CredentialGeneric,
			keys:        []string{"dsn"},
		},
		{
			name: "finance-signing", displayName: "Ledger signing key",
			description: "Ed25519 key the close signs its output with.",
			kind:        model.CredentialGeneric,
			keys:        []string{"ed25519.key"},
		},
	}
}

// demoForgeHostKey is the host key the two ssh repositories verify against.
//
// Keyed on `github.com`, which is what model.CloneHost derives from their URLs and therefore what
// ssh would look up — the one property of a host key file that matters and the one that used to be
// got wrong. Nonsense in content: nothing verifies it, the demo dials nothing, and a real key here
// would be a fingerprint somebody might come to trust from a fixture.
const demoForgeHostKey = "github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDemoNotARealForgeHostKey01\n"

// seededProjects are the repositories the git-sourced blueprints were authored from.
func seededProjects() []model.Project {
	return []model.Project{
		{
			ObjectMeta: model.ObjectMeta{Name: "data-pipelines", Namespace: jobsNamespace},
			Spec: model.ProjectSpec{
				DisplayName:       "Data pipelines",
				Description:       "ETL jobs for the warehouse and the search index.",
				URL:               "https://github.com/example/data-pipelines.git",
				DefaultRefKind:    model.GitRefBranch,
				DefaultRevision:   "main",
				DefaultPath:       "etl/customers",
				DefaultEntrypoint: "run.py",
				CredentialRef:     "git-data-pipelines",
			},
		},
		{
			ObjectMeta: model.ObjectMeta{Name: "docs-site", Namespace: jobsNamespace},
			Spec: model.ProjectSpec{
				DisplayName:       "Documentation site",
				Description:       "Static docs, built and published on a schedule.",
				URL:               "ssh://git@github.com/example/docs-site.git",
				KnownHosts:        demoForgeHostKey,
				DefaultRefKind:    model.GitRefBranch,
				DefaultRevision:   "main",
				DefaultEntrypoint: "build.sh",
				CredentialRef:     "git-docs-site",
			},
		},
		{
			ObjectMeta: model.ObjectMeta{Name: "fleet-playbooks", Namespace: jobsNamespace},
			Spec: model.ProjectSpec{
				DisplayName:       "Fleet playbooks",
				Description:       "Ansible playbooks and the edge inventory. Cloned over ssh://.",
				URL:               "ssh://git@github.com/example/fleet-playbooks.git",
				KnownHosts:        demoForgeHostKey,
				DefaultRefKind:    model.GitRefBranch,
				DefaultRevision:   "main",
				DefaultEntrypoint: "site.yml",
				CredentialRef:     "git-fleet-playbooks",
			},
		},
		{
			ObjectMeta: model.ObjectMeta{Name: "warehouse-tools", Namespace: jobsNamespace},
			Spec: model.ProjectSpec{
				DisplayName:     "Warehouse tooling",
				Description:     "Maintenance jobs. Public, so it needs no credential — which is worth having in the list.",
				URL:             "https://github.com/example/warehouse-tools.git",
				DefaultRefKind:  model.GitRefBranch,
				DefaultRevision: "main",
			},
		},
	}
}

// seedLibrary writes the credentials and projects.
//
// Credentials first: a project may point at one, and CreateProject is called through the
// same store the UI uses, so an ordering that produced a dangling reference here would be
// producing data the UI would refuse to create.
// organisation owns every seeded row, for the reason in Seed: an unowned credential is one no scope
// admits and one the real forms will not create, so seeding them that way would demonstrate a state the
// product has closed.
func seedLibrary(ctx context.Context, defs *store.Store, organisation string) error {
	for _, c := range seededCredentials() {
		cred := model.Credential{
			ObjectMeta: model.ObjectMeta{
				Name: c.name, Namespace: jobsNamespace, Organisation: organisation,
			},
			Spec: model.CredentialSpec{
				DisplayName: c.displayName,
				Description: c.description,
				Type:        c.kind,
				SecretName:  model.CredentialSecretName(c.name),
				Keys:        c.keys,
				// Created, like every credential: SeedClusterSecrets writes the Secret
				// this names into the fake cluster through the real secretwrite path.
				Managed: true,
			},
		}
		// Validated before insert even though the store does not require it, because these
		// rows have to be indistinguishable from ones a user created — including in the
		// respects the UI enforces and the store does not.
		if err := cred.Spec.Validate(); err != nil {
			return fmt.Errorf("seeded credential %s is invalid: %w", c.name, err)
		}
		if _, err := defs.CreateCredential(ctx, cred); err != nil {
			return fmt.Errorf("seed credential %s: %w", c.name, err)
		}
	}

	for _, p := range seededProjects() {
		p.Organisation = organisation
		if err := p.Spec.Validate(); err != nil {
			return fmt.Errorf("seeded project %s is invalid: %w", p.Name, err)
		}
		if _, err := defs.CreateProject(ctx, p); err != nil {
			return fmt.Errorf("seed project %s: %w", p.Name, err)
		}
	}

	for _, inv := range seededInventories() {
		inv.Organisation = organisation
		if err := inv.Spec.Validate(); err != nil {
			return fmt.Errorf("seeded inventory %s is invalid: %w", inv.Name, err)
		}
		if _, err := defs.CreateInventory(ctx, inv); err != nil {
			return fmt.Errorf("seed inventory %s: %w", inv.Name, err)
		}
	}
	return nil
}

// DemoInventoryName is the fleet the seeded Ansible definition runs against. Named, because the
// blueprint references it and a string spelled in two places is a string that drifts.
const DemoInventoryName = "edge-fleet"

// seededInventories is the one fleet the demo needs, complete with host keys.
//
// Complete on purpose, and it is the more interesting half of the seed. An inventory with no host
// keys is the state a converted install arrives in and the state the screens shout about, so a demo
// that shipped one would teach the warning rather than the product. The keys below are real
// ssh-keyscan lines in shape and nonsense in content — nothing verifies them, and the demo dials
// nothing — but they are *keyed on the addresses in the inventory*, which is the one property the
// whole object exists to guarantee: `ansible_host=10.42.7.11` means the entry has to say
// 10.42.7.11 and not edge-01.
func seededInventories() []model.Inventory {
	return []model.Inventory{{
		ObjectMeta: model.ObjectMeta{Name: DemoInventoryName, Namespace: jobsNamespace},
		Spec: model.InventorySpec{
			DisplayName: "Edge fleet",
			Description: "The three edge nodes the fleet playbooks run against. Addresses rather " +
				"than names: the demo does no DNS.",
			Content: "[edge]\n" +
				"edge-01 ansible_host=10.42.7.11\n" +
				"edge-02 ansible_host=10.42.7.12\n" +
				"edge-03 ansible_host=10.42.7.13\n",
			KnownHosts: "10.42.7.11 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDemoNotARealHostKey000000000000000001\n" +
				"10.42.7.12 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDemoNotARealHostKey000000000000000002\n" +
				"10.42.7.13 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDemoNotARealHostKey000000000000000003\n",
		},
	}}
}

// SecretMaterialiser is the write-only secret path, narrowed to what this package needs.
//
// It is port.SecretWriter, restated here so the seeder cannot be handed anything wider. The
// values below are not secrets and are not pretending to be: they are the strings a demo
// needs so that a reference resolves rather than dangles.
type SecretMaterialiser interface {
	Create(ctx context.Context, req port.SecretRequest) error
}

// SeedClusterSecrets creates, in the attached (fake) cluster, the Secrets the seeded
// credentials point at.
//
// Without them the demo has a library full of credentials whose Secrets do not exist, which
// is a real and interesting state — it is failure mode 6 — but a poor default: every
// definition would show a missing-secret warning and every launch would produce a pod stuck
// in CreateContainerConfigError. So the happy path is seeded, and the failure is something a
// user can produce themselves by forgetting a credential.
//
// It is exported and separate from seedLibrary because it needs a cluster and seedLibrary
// does not: with no cluster attached, the library is still seeded and this is skipped.
//
// The values are obvious placeholders, deliberately. Anyone who finds "demo-not-a-real-
// secret" in a cluster knows immediately what it is and that it grants nothing.
func SeedClusterSecrets(ctx context.Context, secrets SecretMaterialiser, namespace string) error {
	for _, c := range seededCredentials() {
		values := model.SecretValues{}
		for _, key := range c.keys {
			values[key] = []byte(placeholderValue(key))
		}
		err := secrets.Create(ctx, port.SecretRequest{
			Name:      model.CredentialSecretName(c.name),
			Namespace: namespace,
			Type:      secretTypeFor(c.kind),
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "krow",
				"krow.dev/credential":          c.name,
				// The one label that matters here: it says this object is generated, in the
				// object itself, so a demo cluster is self-describing.
				"krow.dev/demo": "true",
			},
			Values: values,
		})
		if err != nil {
			return fmt.Errorf("seed secret for credential %s: %w", c.name, err)
		}
	}
	return nil
}

// placeholderValue is what goes in a seeded Secret.
//
// Shaped per key so that anything reading the file gets something of the right form — an SSH
// key that is not a key at all would make the git-clone container fail in a way that teaches
// the reader about the placeholder rather than about the product.
func placeholderValue(key string) string {
	switch key {
	case "ssh-privatekey":
		return "-----BEGIN OPENSSH PRIVATE KEY-----\n" + // gitleaks:allow (a placeholder, shaped like a key)
			"demo-not-a-real-secret\n" +
			"-----END OPENSSH PRIVATE KEY-----\n"
	case "known_hosts":
		return "github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDemoNotARealHostKey\n"
	case "username":
		return "demo"
	case "dsn":
		return "postgres://demo:demo-not-a-real-secret@localhost:5432/demo"
	default:
		return "demo-not-a-real-secret"
	}
}

// secretTypeFor duplicates secretwrite.SecretTypeFor's mapping for the three types the
// seeder uses.
//
// Duplicated rather than imported so that package demo does not depend on the one package in
// the codebase allowed to construct a corev1.Secret. That package's test walks the
// repository and fails the build if typed Secret handling appears anywhere else, and the
// value of that test comes from its import graph being narrow.
func secretTypeFor(kind model.CredentialType) string {
	switch kind {
	case model.CredentialSSH:
		return "kubernetes.io/ssh-auth"
	case model.CredentialGitToken:
		return "kubernetes.io/basic-auth"
	default:
		return "Opaque"
	}
}
