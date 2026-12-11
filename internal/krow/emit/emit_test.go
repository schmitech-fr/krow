package emit

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"sigs.k8s.io/yaml"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

var update = flag.Bool("update", false, "regenerate the golden manifests")

// The emitter is the product. Its output goes to a cluster, so "it compiles" is not
// evidence of anything — these tests assert three separate things:
//
//  1. the bytes, against committed goldens, so any change to what would be applied
//     has to be reviewed as a diff;
//  2. that the bytes strict-decode into real k8s.io/api types, so a misspelled field
//     fails here rather than being silently ignored by the apiserver;
//  3. the invariants, by value, so no future refactor can quietly drop one.

const testDigest = "sha256:57cd7c3a7a273101a6485ba99423ee568157882804b1124b4dd04266317710de"

func pythonRuntime() model.RuntimeDescriptor {
	return model.RuntimeDescriptor{
		APIVersion: "krow.dev/v1alpha1",
		Kind:       "Runtime",
		Metadata: model.RuntimeMetadata{
			Name: "python-3.12", DisplayName: "Python 3.12",
			Language: "python", Version: "3.12",
		},
		Spec: model.RuntimeSpec{
			Image:         model.ImageRef{Repository: "docker.io/library/python", Tag: "3.12-slim", Digest: testDigest},
			WorkingDir:    "/workspace",
			CodeMountPath: "/krow/code",
			FileExtension: ".py",
			Command:       []string{"python"},
			ArgsTemplate:  []string{"{{ .CodePath }}"},
			Env: []model.EnvVar{
				{Name: "PYTHONDONTWRITEBYTECODE", Value: "1"},
				{Name: "PYTHONUNBUFFERED", Value: "1"},
			},
			Parameters: model.ParameterMapping{Style: model.ParameterStyleEnv, EnvPrefix: "KROW_PARAM_"},
			Dependencies: model.DependencySupport{
				Manager: model.DependencyManagerPip,
				Image:   model.ImageRef{Repository: "docker.io/library/python", Digest: testDigest},
				InstallCommand: []string{
					"python", "-m", "pip", "install", "--no-input",
					"--disable-pip-version-check", "--target", "{{ .DepsDir }}",
				},
				TargetDir: "/deps",
				CacheDir:  "/cache/pip",
				InjectEnv: []model.EnvVar{{Name: "PYTHONPATH", Value: "/deps"}},
			},
			Security: model.SecurityDefaults{
				RunAsUser: new(int64(65532)), RunAsGroup: new(int64(65532)),
				FSGroup: new(int64(65532)), WritableDirs: []string{"/tmp"},
			},
		},
	}
}

func resolved() port.ResolvedImage {
	return port.ResolvedImage{
		Reference: "docker.io/library/python@" + testDigest,
		Digest:    testDigest,
		Source:    "catalog",
		Verified:  true,
	}
}

func baseDefinition() model.Definition {
	d := model.Definition{
		ObjectMeta: model.ObjectMeta{
			Name: "nightly-report", Namespace: "krow-jobs",
			UID: "01K1V8QW3RXG7Y2M4N6P8T0AB2", Generation: 7,
			// Owned, because since migration 0007 every definition is: ui.Server.ownerOf substitutes
			// the default organisation where nobody could have chosen, and an unowned row is the
			// invisible state that migration exists to have ended. The fixture was unowned, so the
			// organisation label appeared in no golden at all — and the goldens are the review surface
			// for what reaches a cluster.
			Organisation: "01K1V8QW3RXG7Y2M4N6P8T0ORG",
		},
		Spec: model.DefinitionSpec{
			DisplayName: "Nightly revenue report",
			Code: model.CodeSource{
				Kind: model.CodeSourceSnippet,
				Snippet: &model.SnippetSource{
					Filename: "main.py",
					Content:  "import os\nprint(os.environ[\"KROW_PARAM_REPORT_DATE\"])\n",
				},
			},
			Runtime: model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "python-3.12"},
			Parameters: []model.ParameterSpec{
				{Name: "report_date", Type: model.ParameterTypeString, Required: true},
				{Name: "dry_run", Type: model.ParameterTypeBool, Default: "false"},
			},
			Env: []model.EnvVar{{Name: "REPORT_TZ", Value: "Europe/Paris"}},
			// CredentialRef alongside SecretName, as a saved definition carries both: the
			// credential is what was picked from the library, the Secret is what it resolved
			// to. The emitter uses the Secret and records neither, but a fixture missing the
			// credential would not be a definition the product can produce.
			SecretRefs: []model.SecretRef{
				{Name: "db-password", CredentialRef: "reporting-db",
					SecretName: "reporting-db", Key: "password",
					Target: model.SecretTargetEnv, EnvName: "REPORTS_DB_PASSWORD"},
				{Name: "api-token", CredentialRef: "reports-api",
					SecretName: "reports-api", Key: "token",
					Target: model.SecretTargetFile, MountPath: "/krow/secrets/reports-api-token"},
			},
			Dependencies: model.DependencySpec{
				Manager:      model.DependencyManagerPip,
				Requirements: []string{"requests==2.32.3", "python-dateutil==2.9.0.post0"},
			},
			Schedule: &model.ScheduleSpec{
				Cron: "17 2 * * *", TimeZone: "Europe/Paris",
				ConcurrencyPolicy:       model.ForbidConcurrent,
				StartingDeadlineSeconds: new(int64(300)),
			},
			Execution: model.ExecutionPolicy{
				ActiveDeadlineSeconds: new(int64(1800)),
			},
			Resources: model.ResourceRequirements{
				CPURequest: "250m", CPULimit: "2", MemoryRequest: "256Mi", MemoryLimit: "1Gi",
			},
			ServiceAccountName: "krow-job-nightly-report",
			Network:            model.NetworkPolicySpec{EgressMode: model.EgressDNSOnly},
		},
	}
	d.Spec.Defaults()
	return d
}

func buildInput() port.BuildInput {
	return port.BuildInput{
		Definition: baseDefinition(),
		Runtime:    pythonRuntime(),
		MainImage:  resolved(),
		DepsImage:  resolved(),
		Parameters: map[string]string{"report_date": "yesterday", "dry_run": "false"},
	}
}

// ---------------------------------------------------------------------------
// goldens
// ---------------------------------------------------------------------------

type scenario struct {
	name   string
	golden string
	// onDemand switches which Build method runs.
	onDemand bool
	mutate   func(*port.BuildInput)
}

func scenarios() []scenario {
	return []scenario{{
		name:   "snippet-catalog-scheduled",
		golden: "snippet-catalog-scheduled.yaml",
	}, {
		name:     "snippet-catalog-ondemand",
		golden:   "snippet-catalog-ondemand.yaml",
		onDemand: true,
		mutate: func(in *port.BuildInput) {
			in.RunID = "01KYCE0000000000000000"
			in.Parameters = map[string]string{"report_date": "2026-07-01", "dry_run": "true"}
		},
	}, {
		name:   "git-catalog-with-credentials",
		golden: "git-catalog-credentials.yaml",
		mutate: func(in *port.BuildInput) {
			in.Definition.Name = "etl-customers"
			in.Definition.Spec.Code = model.CodeSource{
				Kind: model.CodeSourceGit,
				Git: &model.GitSource{
					ProjectRef:        "data-pipelines",
					URL:               "https://github.com/example/data-pipelines.git",
					Revision:          "9f1c0a7b6d4e2f8a3b5c7d9e1f0a2b4c6d8e0f13",
					Path:              "etl/customers",
					Entrypoint:        "run.py",
					CredentialRef:     "git-data-pipelines",
					CredentialsSecret: "git-data-pipelines",
					Depth:             1,
				},
			}
			in.Definition.Spec.Dependencies.CacheClaim = "krow-pip-cache"
			in.Definition.Spec.ServiceAccountName = "krow-job-etl-customers"
		},
	}, {
		name:   "in-image-custom-image",
		golden: "in-image-custom.yaml",
		mutate: func(in *port.BuildInput) {
			in.Definition.Name = "image-scan"
			in.Definition.Spec.Code = model.CodeSource{Kind: model.CodeSourceInImage}
			in.Definition.Spec.Runtime = model.RuntimeSelector{
				Kind:  model.RuntimeCustomImage,
				Image: "registry.internal.example/security/scanner@" + testDigest,
			}
			in.Definition.Spec.Command = []string{"/usr/bin/scanner"}
			in.Definition.Spec.Args = []string{"--severity", "HIGH,CRITICAL"}
			in.Definition.Spec.Dependencies = model.DependencySpec{}
			in.Definition.Spec.SecretRefs = nil
			in.Definition.Spec.Parameters = nil
			in.Definition.Spec.ServiceAccountName = "krow-job-image-scan"
			in.MainImage.Reference = "registry.internal.example/security/scanner@" + testDigest
			in.Parameters = nil
		},
	}, {
		// The legacy value on purpose: stored definitions still carry deny-all, and this golden is
		// the proof of what they get now — the DNS floor, nothing else. See model.EgressMode.
		name:   "deny-all-egress",
		golden: "deny-all-egress.yaml",
		mutate: func(in *port.BuildInput) {
			in.Definition.Name = "airgapped"
			in.Definition.Spec.Network = model.NetworkPolicySpec{EgressMode: model.EgressDenyAll}
			in.Definition.Spec.Dependencies = model.DependencySpec{}
			in.Definition.Spec.SecretRefs = nil
			in.Definition.Spec.ServiceAccountName = "krow-job-airgapped"
		},
	}, {
		name:   "allow-all-egress-with-cidrs",
		golden: "allow-all-egress.yaml",
		mutate: func(in *port.BuildInput) {
			in.Definition.Name = "docs-publish"
			in.Definition.Spec.Network = model.NetworkPolicySpec{
				EgressMode: model.EgressAllow,
				AllowCIDRs: []string{"10.42.7.0/24"},
				AllowPorts: []model.PortRange{{Protocol: "TCP", Port: 5432}},
			}
			in.Definition.Spec.ServiceAccountName = "krow-job-docs-publish"
		},
	}, {
		// The Ansible shape: an inventory mounted as a ConfigMap, -i in argv, and SSH (22) to the
		// resolved addresses in the policy. The golden is the review surface for all three at once.
		name:   "ansible-inventory",
		golden: "ansible-inventory.yaml",
		mutate: func(in *port.BuildInput) {
			in.Definition.Name = "configure-fleet"
			in.Runtime = ansibleRuntime()
			in.Definition.Spec.Code = model.CodeSource{
				Kind: model.CodeSourceSnippet,
				Snippet: &model.SnippetSource{
					Filename: "site.yml",
					Content:  "- hosts: all\n  tasks: []\n",
				},
			}
			in.Definition.Spec.Runtime = model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "ansible-2.21"}
			in.Definition.Spec.InventoryRef = "edge-fleet"
			in.Inventory = &model.InventorySpec{
				Content: "[edge]\nedge-01 ansible_host=10.42.7.11\nedge-02 ansible_host=10.42.7.12\n",
				// Keyed on the addresses, which is what ssh looks up. The golden is where that
				// becomes visible: the mounted file and the -o UserKnownHostsFile it is read
				// through are both in the manifest.
				KnownHosts: "10.42.7.11 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGolden000000000000000000000001\n" +
					"10.42.7.12 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGolden000000000000000000000002\n",
			}
			in.Definition.Spec.Dependencies = model.DependencySpec{}
			in.Definition.Spec.SecretRefs = nil
			in.Definition.Spec.Parameters = nil
			in.Parameters = nil
			in.Definition.Spec.ServiceAccountName = "krow-job-configure-fleet"
			// What the applier resolves from the content above; the emitter never does the resolving.
			in.InventoryAddrs = []string{"10.42.7.11/32", "10.42.7.12/32"}
		},
	}, {
		// The whole of §2, §3 and §4 of READY_2_PROD in one manifest: a machine credential and a
		// vault password bound to the runtime's declared wirings, and two operating options frozen
		// into the definition.
		//
		// This golden is the review surface for the thing that was previously impossible to review,
		// because it did not exist: what actually reaches the pod when somebody says "this is the
		// SSH identity". Read it for four things — the private key and known_hosts arrive as 0400
		// files under a path nobody typed, the login user arrives as a secretKeyRef and not as a
		// value, the flags name those paths, and --limit/--check are in argv before the playbook.
		name:   "ansible-machine-credential",
		golden: "ansible-machine-credential.yaml",
		mutate: func(in *port.BuildInput) {
			in.Definition.Name = "patch-fleet"
			in.Runtime = ansibleRuntime()
			in.MainImage = port.ResolvedImage{
				Reference: "docker.io/alpine/ansible@" + testDigest, Digest: testDigest, Source: "catalog",
			}
			in.Definition.Spec.Code = model.CodeSource{
				Kind: model.CodeSourceSnippet,
				Snippet: &model.SnippetSource{
					Filename: "site.yml",
					Content:  "- hosts: all\n  become: true\n  tasks: []\n",
				},
			}
			in.Definition.Spec.Runtime = model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "ansible-2.21"}
			in.Definition.Spec.InventoryRef = "edge-fleet"
			in.Inventory = &model.InventorySpec{
				Content:    "[edge]\nedge-01 ansible_host=10.42.7.11\n",
				KnownHosts: "10.42.7.11 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGolden000000000000000000000001\n",
			}
			in.InventoryAddrs = []string{"10.42.7.11/32"}
			in.Definition.Spec.Dependencies = model.DependencySpec{}
			in.Definition.Spec.SecretRefs = nil
			in.Definition.Spec.Parameters = nil
			in.Parameters = nil
			// Keys are what the resolver copied from the library at save time. The machine credential
			// carries a become password; the vault credential carries the one key it can.
			in.Definition.Spec.Credentials = []model.CredentialBinding{
				{Contribution: "machine-identity", CredentialRef: "fleet-ssh",
					SecretName: "krow-cred-fleet-ssh",
					Keys:       []string{"username", "ssh-privatekey", "known_hosts", "become-password"}},
				{Contribution: "vault-password", CredentialRef: "fleet-vault",
					SecretName: "krow-cred-fleet-vault",
					Keys:       []string{model.VaultPasswordKey}},
			}
			in.Definition.Spec.Options = []model.OptionValue{
				{Name: "check", Value: "1"},
				{Name: "limit", Value: "edge-01"},
			}
			// The effective options, as the applier computes them with model.EffectiveOptions.
			in.Options = map[string]string{"check": "1", "limit": "edge-01"}
			in.Definition.Spec.ServiceAccountName = "krow-job-patch-fleet"
		},
	}, {
		// The dependency-install mode: DNS plus 443 to public addresses, nothing else. The golden
		// is what makes "nothing else" checkable — a port added here shows up as a diff in review.
		name:   "https-egress",
		golden: "https-egress.yaml",
		mutate: func(in *port.BuildInput) {
			in.Definition.Name = "pip-install"
			in.Definition.Spec.Network = model.NetworkPolicySpec{EgressMode: model.EgressHTTPS}
			in.Definition.Spec.SecretRefs = nil
			in.Definition.Spec.ServiceAccountName = "krow-job-pip-install"
		},
	}, {
		// The same placement through both Build methods: the CronJob's jobTemplate and a launched Job
		// are built from one pod spec, and these two goldens are what shows it.
		name:   "placement-scheduled",
		golden: "placement-scheduled.yaml",
		mutate: withPlacement,
	}, {
		name:     "placement-ondemand",
		golden:   "placement-ondemand.yaml",
		onDemand: true,
		mutate: func(in *port.BuildInput) {
			withPlacement(in)
			in.RunID = "01KYCE0000000000000000"
			in.Parameters = map[string]string{"report_date": "2026-07-01", "dry_run": "true"}
		},
	}}
}

// withPlacement is a reboot playbook's case: keep off the node being rebooted, run on Linux, and ride
// out the node becoming unreachable for a minute.
func withPlacement(in *port.BuildInput) {
	in.Definition.Name = "reboot-nodes"
	in.Definition.Spec.Placement = model.PlacementSpec{
		NodeSelector: []model.NodeLabel{{Key: "kubernetes.io/os", Value: "linux"}},
		Tolerations: []model.Toleration{
			{Key: "dedicated", Operator: model.TolerationEqual, Value: "ops", Effect: model.TaintNoSchedule},
			{Key: "node.kubernetes.io/unreachable", Operator: model.TolerationExists,
				Effect: model.TaintNoExecute, TolerationSeconds: new(int64(60))},
		},
		NodeAffinity: []model.NodeSelectorRequirement{
			{Key: "kubernetes.io/hostname", Operator: model.NodeNotIn, Values: []string{"node-1"}},
		},
	}
}

// scenarioByName ends the index arithmetic: inserting a scenario used to renumber every
// test that said scenarios()[6], silently pointing it at a different fixture.
func scenarioByName(t *testing.T, name string) scenario {
	t.Helper()
	for _, sc := range scenarios() {
		if sc.name == name {
			return sc
		}
	}
	t.Fatalf("no scenario named %q", name)
	return scenario{}
}

func build(t *testing.T, sc scenario) port.Manifests {
	t.Helper()
	in := buildInput()
	if sc.mutate != nil {
		sc.mutate(&in)
	}
	// Re-apply defaults and re-validate: a scenario that produces an invalid
	// definition is testing the emitter against input the product would refuse.
	in.Definition.Spec.Defaults()
	if err := in.Definition.Spec.Validate(); err != nil {
		t.Fatalf("scenario %s produced an invalid definition: %v", sc.name, err)
	}

	b := New("docker.io/alpine/git@" + testDigest)
	// Policies on, stated here rather than inherited, because the goldens are the review surface for
	// what reaches a cluster and the policy is the most security-bearing object in them. The default
	// is off (see Builder.NetworkPolicies); an instance that has turned them on gets exactly what is
	// committed under testdata, and TestNoPolicyIsEmittedWhenTheOperatorHasNotAskedForOne covers the
	// other state.
	b.NetworkPolicies = true
	var m port.Manifests
	var err error
	if sc.onDemand {
		m, err = b.BuildOnDemand(t.Context(), in)
	} else {
		m, err = b.BuildScheduled(t.Context(), in)
	}
	if err != nil {
		t.Fatalf("build %s: %v", sc.name, err)
	}
	return m
}

func TestGoldenManifests(t *testing.T) {
	for _, sc := range scenarios() {
		t.Run(sc.name, func(t *testing.T) {
			m := build(t, sc)
			path := filepath.Join("testdata", sc.golden)
			if *update {
				if err := os.MkdirAll("testdata", 0o755); err != nil {
					t.Fatalf("mkdir testdata: %v", err)
				}
				if err := os.WriteFile(path, m.YAML, 0o644); err != nil {
					t.Fatalf("write golden: %v", err)
				}
				t.Logf("updated %s", path)
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read golden (run: go test ./internal/krow/emit -update): %v", err)
			}
			if !bytes.Equal(norm(m.YAML), norm(want)) {
				t.Errorf("emitted manifests differ from %s.\n"+
					"If intended: go test ./internal/krow/emit -update\n\n--- got ---\n%s",
					path, m.YAML)
			}
		})
	}
}

// TestEmittedObjectsStrictDecode is the check that catches a misspelled field. A
// Deployment with `readOnlyRootFileSystem` (wrong case) marshals fine and is silently
// ignored by the apiserver, so the pod runs with a writable root filesystem and
// nothing ever says so.
func TestEmittedObjectsStrictDecode(t *testing.T) {
	for _, sc := range scenarios() {
		t.Run(sc.name, func(t *testing.T) {
			m := build(t, sc)
			for i, doc := range documents(m.YAML) {
				var head struct {
					Kind string `json:"kind"`
				}
				if err := yaml.Unmarshal(doc, &head); err != nil {
					t.Fatalf("doc %d: read kind: %v", i, err)
				}
				var target any
				switch head.Kind {
				case "ConfigMap":
					target = &corev1.ConfigMap{}
				case "ServiceAccount":
					target = &corev1.ServiceAccount{}
				case "NetworkPolicy":
					target = &networkingv1.NetworkPolicy{}
				case "CronJob":
					target = &batchv1.CronJob{}
				case "Job":
					target = &batchv1.Job{}
				default:
					t.Fatalf("doc %d: unexpected kind %q", i, head.Kind)
				}
				if err := yaml.UnmarshalStrict(doc, target); err != nil {
					t.Errorf("doc %d (%s) does not strict-decode: %v", i, head.Kind, err)
				}
			}
		})
	}
}

// TestDeterministic: byte-identical output for identical input is what makes the
// spec hash a valid drift signal. Map iteration order is the usual way this breaks,
// and it breaks intermittently, which is the worst way to find out.
func TestDeterministic(t *testing.T) {
	for _, sc := range scenarios() {
		t.Run(sc.name, func(t *testing.T) {
			first := build(t, sc)
			for range 8 {
				again := build(t, sc)
				if !bytes.Equal(first.YAML, again.YAML) {
					t.Fatal("two builds of the same input produced different manifests")
				}
				if first.SpecHash != again.SpecHash {
					t.Fatal("two builds of the same input produced different spec hashes")
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// invariants
// ---------------------------------------------------------------------------

// TestSecurityInvariants asserts by value the properties the package comment says are
// constants. They are the difference between a sandbox and a shell, and every one of
// them is a field a future refactor could drop without any test noticing.
func TestSecurityInvariants(t *testing.T) {
	for _, sc := range scenarios() {
		t.Run(sc.name, func(t *testing.T) {
			m := build(t, sc)
			pod := podSpecOf(t, m)

			if pod.RestartPolicy != corev1.RestartPolicyNever {
				t.Errorf("restartPolicy = %q, want Never: OnFailure restarts in place and "+
					"the earlier attempts' logs become unreachable", pod.RestartPolicy)
			}
			if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
				t.Error("automountServiceAccountToken must be false: a batch job needs no API access")
			}
			if pod.SecurityContext == nil ||
				pod.SecurityContext.RunAsNonRoot == nil || !*pod.SecurityContext.RunAsNonRoot {
				t.Error("pod must set runAsNonRoot: true")
			}
			if pod.SecurityContext.SeccompProfile == nil ||
				pod.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
				t.Error("pod must set seccompProfile RuntimeDefault")
			}

			all := append(append([]corev1.Container{}, pod.InitContainers...), pod.Containers...)
			if len(all) == 0 {
				t.Fatal("no containers")
			}
			for _, c := range all {
				sc := c.SecurityContext
				switch {
				case sc == nil:
					t.Errorf("container %s has no securityContext", c.Name)
					continue
				case sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem:
					t.Errorf("container %s must set readOnlyRootFilesystem: true", c.Name)
				case sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation:
					t.Errorf("container %s must set allowPrivilegeEscalation: false", c.Name)
				case sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot:
					t.Errorf("container %s must set runAsNonRoot: true", c.Name)
				case sc.Capabilities == nil || len(sc.Capabilities.Drop) != 1 ||
					sc.Capabilities.Drop[0] != "ALL":
					t.Errorf("container %s must drop ALL capabilities", c.Name)
				}
				if sc != nil && sc.Privileged != nil && *sc.Privileged {
					t.Errorf("container %s is privileged", c.Name)
				}
				// All four resource values, on every container including the init ones:
				// an unlimited init container can take a node down just as well as an
				// unlimited main one.
				for name, set := range map[string]bool{
					"requests.cpu":    !c.Resources.Requests.Cpu().IsZero(),
					"requests.memory": !c.Resources.Requests.Memory().IsZero(),
					"limits.cpu":      !c.Resources.Limits.Cpu().IsZero(),
					"limits.memory":   !c.Resources.Limits.Memory().IsZero(),
				} {
					if !set {
						t.Errorf("container %s is missing %s", c.Name, name)
					}
				}
			}
		})
	}
}

// TestImagesAreDigestPinned: the emitter writes repository@digest or nothing. A tag
// would mean the archive records a digest nobody chose and a rollback is not
// reproducible.
func TestImagesAreDigestPinned(t *testing.T) {
	for _, sc := range scenarios() {
		t.Run(sc.name, func(t *testing.T) {
			m := build(t, sc)
			pod := podSpecOf(t, m)
			for _, c := range append(append([]corev1.Container{}, pod.InitContainers...), pod.Containers...) {
				if !strings.Contains(c.Image, "@sha256:") {
					t.Errorf("container %s image %q is not digest-pinned", c.Name, c.Image)
				}
			}
		})
	}
}

// TestNoSecretValueIsEverEmitted is the enforcement half of the README's guarantee.
// Secrets reach the pod as secretKeyRef and secret volumes; a value appearing
// anywhere in the rendered YAML would mean the emitter had read one.
func TestNoSecretValueIsEverEmitted(t *testing.T) {
	m := build(t, scenario{name: "base"})
	body := string(m.YAML)

	// The pointers must be there...
	//
	// `name: reports-api` rather than `secretName:`: a file-target reference is projected
	// through a projected volume, whose SecretProjection carries a LocalObjectReference. The
	// env-target reference is still a secretKeyRef.
	for _, want := range []string{"secretKeyRef", "name: reports-api", "key: password"} {
		if !strings.Contains(body, want) {
			t.Errorf("expected the manifest to contain %q", want)
		}
	}
	// ...and no ConfigMap may carry a key that came from a Secret.
	for _, cm := range m.ConfigMaps {
		for k, v := range cm.Data {
			if strings.Contains(strings.ToLower(k), "password") ||
				strings.Contains(strings.ToLower(k), "token") {
				t.Errorf("ConfigMap %s carries key %q, which looks like secret material", cm.Name, k)
			}
			_ = v
		}
	}
	// A file-target secret must project exactly one key at exactly one path. Without
	// Items the whole Secret lands in the directory, leaking every other key in it.
	//
	// The volume is a projected one, with one Secret source per reference mounting into that
	// directory. That shape is what makes two references sharing a directory expressible at
	// all: a Secret volume can project from one Secret, so the per-reference shape produced
	// two volumeMounts on the same path, which the apiserver rejects.
	pod := podSpecOf(t, m)
	var sources int
	for _, v := range pod.Volumes {
		if v.Projected == nil {
			continue
		}
		if v.Projected.DefaultMode == nil || *v.Projected.DefaultMode != modeSecret {
			t.Errorf("secret volume %s must be mode %#o", v.Name, modeSecret)
		}
		for _, src := range v.Projected.Sources {
			if src.Secret == nil {
				t.Errorf("volume %s has a projected source that is not a Secret: %+v", v.Name, src)
				continue
			}
			sources++
			if len(src.Secret.Items) != 1 {
				t.Errorf("secret source %s in volume %s projects %d items; it must project exactly the one key",
					src.Secret.Name, v.Name, len(src.Secret.Items))
			}
		}
	}
	if sources == 0 {
		t.Error("expected a secret volume for the file-target reference")
	}

	// No two mounts may claim the same path, whatever the references were. This is the
	// invariant the grouping exists for, asserted directly rather than inferred from the
	// volume shape.
	seen := map[string]string{}
	for _, c := range append(append([]corev1.Container{}, pod.InitContainers...), pod.Containers...) {
		for _, mnt := range c.VolumeMounts {
			key := c.Name + " " + mnt.MountPath
			if prev, dup := seen[key]; dup {
				t.Errorf("container %s mounts %s twice (%s and %s); the apiserver refuses that",
					c.Name, mnt.MountPath, prev, mnt.Name)
			}
			seen[key] = mnt.Name
		}
	}
}

// TestSecretsSharingADirectoryProduceOneMount is the regression test for a manifest the
// apiserver refused.
//
// Two file-target references whose paths share a directory used to emit one Secret volume
// each and therefore two volumeMounts on the same mountPath. The form accepted it and the
// definition stored; the failure arrived at apply time, naming a duplicate mount path the
// author never typed.
func TestSecretsSharingADirectoryProduceOneMount(t *testing.T) {
	m := build(t, scenario{
		name: "two-secrets-one-directory",
		mutate: func(in *port.BuildInput) {
			in.Definition.Spec.SecretRefs = []model.SecretRef{
				{Name: "token", CredentialRef: "reports-api", SecretName: "reports-api", Key: "token",
					Target: model.SecretTargetFile, MountPath: "/krow/secrets/token"},
				{Name: "password", CredentialRef: "reporting-db", SecretName: "reporting-db", Key: "password",
					Target: model.SecretTargetFile, MountPath: "/krow/secrets/password"},
			}
		},
	})
	pod := podSpecOf(t, m)

	var mounts []corev1.VolumeMount
	for _, c := range pod.Containers {
		if c.Name == ContainerMain {
			mounts = c.VolumeMounts
		}
	}
	var atSecrets []string
	for _, mnt := range mounts {
		if mnt.MountPath == "/krow/secrets" {
			atSecrets = append(atSecrets, mnt.Name)
		}
	}
	if len(atSecrets) != 1 {
		t.Fatalf("expected exactly one mount at /krow/secrets, got %v", atSecrets)
	}

	// And that single volume must carry both keys, from both Secrets — one mount is only
	// correct if nothing was dropped to achieve it.
	var projected *corev1.ProjectedVolumeSource
	for _, v := range pod.Volumes {
		if v.Name == atSecrets[0] {
			projected = v.Projected
		}
	}
	if projected == nil {
		t.Fatalf("volume %s is not a projected volume", atSecrets[0])
	}
	if len(projected.Sources) != 2 {
		t.Fatalf("expected both Secrets projected into it, got %d sources", len(projected.Sources))
	}
	got := map[string]string{}
	for _, src := range projected.Sources {
		for _, item := range src.Secret.Items {
			got[src.Secret.Name] = item.Path
		}
	}
	if got["reports-api"] != "token" || got["reporting-db"] != "password" {
		t.Errorf("projected keys = %v, want reports-api->token and reporting-db->password", got)
	}
}

// TestParametersAreOnThePodAndInAConfigMap: the duplication is deliberate. The
// archive watcher is independent and must be able to record what an occurrence ran
// with by reading the pod alone — the ConfigMap may already have been collected.
func TestParametersAreOnThePodAndInAConfigMap(t *testing.T) {
	m := build(t, scenario{name: "base"})
	tmpl := m.CronJob.Spec.JobTemplate.Spec.Template

	got := tmpl.Annotations[AnnotationParameters]
	if got == "" {
		t.Fatal("the pod template carries no parameter annotation")
	}
	// JSON with sorted keys, so the annotation does not change between builds.
	if want := `{"dry_run":"false","report_date":"yesterday"}`; got != want {
		t.Errorf("parameter annotation = %s, want %s", got, want)
	}

	var params *port.ConfigMapObject
	for i := range m.ConfigMaps {
		if strings.HasPrefix(m.ConfigMaps[i].Name, "krow-params-") {
			params = &m.ConfigMaps[i]
		}
	}
	if params == nil {
		t.Fatal("no parameter ConfigMap was emitted")
	}
	if params.Data["KROW_PARAM_REPORT_DATE"] != "yesterday" {
		t.Errorf("parameter ConfigMap = %v", params.Data)
	}
	if params.Data["REPORT_TZ"] != "Europe/Paris" {
		t.Error("non-secret env should be in the same ConfigMap")
	}
	if params.Immutable != true {
		t.Error("the parameter ConfigMap must be immutable: a frozen value that can change is not frozen")
	}
}

// TestContentAddressedConfigMapsChangeWithContent: editing a snippet must produce a
// NEW ConfigMap, so a running occurrence cannot have its file swapped underneath it.
func TestContentAddressedConfigMapsChangeWithContent(t *testing.T) {
	first := build(t, scenario{name: "base"})
	second := build(t, scenario{name: "edited", mutate: func(in *port.BuildInput) {
		in.Definition.Spec.Code.Snippet.Content += "print('one more line')\n"
	}})

	nameOf := func(m port.Manifests, prefix string) string {
		for _, cm := range m.ConfigMaps {
			if strings.HasPrefix(cm.Name, prefix) {
				return cm.Name
			}
		}
		return ""
	}
	a, b := nameOf(first, "krow-code-"), nameOf(second, "krow-code-")
	if a == "" || b == "" {
		t.Fatal("expected a code ConfigMap in both builds")
	}
	if a == b {
		t.Errorf("editing the snippet did not change the ConfigMap name (%s): a running "+
			"occurrence could have its code swapped underneath it", a)
	}
	// And the same content must produce the same name, or every apply would churn.
	if again := nameOf(build(t, scenario{name: "base"}), "krow-code-"); again != a {
		t.Errorf("identical content produced two names, %s and %s", a, again)
	}
}

// TestTwoTemplatesWithTheSameSnippetShareNoConfigMap is BUG-37: a copied template emitted the same
// code ConfigMap as its original, so deleting the copy pruned what the original still mounted.
func TestTwoTemplatesWithTheSameSnippetShareNoConfigMap(t *testing.T) {
	codeMap := func(m port.Manifests) string {
		for _, cm := range m.ConfigMaps {
			if strings.HasPrefix(cm.Name, "krow-code-") {
				return cm.Name
			}
		}
		t.Fatal("no code ConfigMap")
		return ""
	}
	original := codeMap(build(t, scenario{name: "original"}))
	copied := codeMap(build(t, scenario{name: "copy", mutate: func(in *port.BuildInput) {
		in.Definition.Name += "-copy"
	}}))
	if original == copied {
		t.Errorf("two templates with one snippet both mount %s", original)
	}
}

// TestGitCloneNeverInterpolatesIntoTheScript: the URL and revision are user input. If
// they were spliced into the shell script, a repository name could become a command.
func TestGitCloneNeverInterpolatesIntoTheScript(t *testing.T) {
	hostile := "https://example.com/repo.git\"; touch /tmp/pwned; echo \""
	m := build(t, scenario{name: "hostile-url", mutate: func(in *port.BuildInput) {
		in.Definition.Spec.Code = model.CodeSource{
			Kind: model.CodeSourceGit,
			Git: &model.GitSource{
				URL:      hostile,
				Revision: "9f1c0a7b6d4e2f8a3b5c7d9e1f0a2b4c6d8e0f13",
			},
		}
		in.Definition.Spec.Dependencies = model.DependencySpec{}
		in.Definition.Spec.SecretRefs = nil
	}})

	pod := podSpecOf(t, m)
	var clone *corev1.Container
	for i := range pod.InitContainers {
		if pod.InitContainers[i].Name == ContainerClone {
			clone = &pod.InitContainers[i]
		}
	}
	if clone == nil {
		t.Fatal("no clone init container")
	}
	script := strings.Join(clone.Command, " ")
	if strings.Contains(script, "pwned") || strings.Contains(script, hostile) {
		t.Errorf("the hostile URL was interpolated into the clone script:\n%s", script)
	}
	// It must arrive as an environment variable instead.
	var viaEnv bool
	for _, e := range clone.Env {
		if e.Name == "KROW_GIT_URL" && e.Value == hostile {
			viaEnv = true
		}
	}
	if !viaEnv {
		t.Error("the URL should reach git as an environment variable, not as script text")
	}
}

// TestTheCloneDeclaresItsWorktreeSafe, with and without a credential, and the indices agree.
//
// The failure this pins is total rather than partial: every git-sourced job on every real
// cluster died in the init container with
//
//	fatal: detected dubious ownership in repository at '/krow/code'
//
// The code volume is an emptyDir, which the kubelet creates owned by root; fsGroup sets the
// group and never the owner, so the worktree is root's while the container is 65532's, and
// git checks the worktree and not only .git. Nothing here could catch it before: the goldens
// assert manifest text, the fake cluster runs no containers, and CI runs no pods — it took a
// cluster to see, which is the argument for the kind job in docs/DESIGN.md.
//
// The second half is the arithmetic. GIT_CONFIG_* is indexed and a credential adds an entry,
// so a COUNT that disagrees with the keys present silently drops whichever one it excludes —
// and dropping credential.helper is a private clone that fails, while dropping safe.directory
// is every clone that fails.
func TestTheCloneDeclaresItsWorktreeSafe(t *testing.T) {
	for _, tc := range []struct {
		name       string
		credential string
		wantCount  string
	}{
		{name: "no credential", wantCount: "1"},
		{name: "with a credential", credential: "git-data-pipelines", wantCount: "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := build(t, scenario{name: "safe-dir", mutate: func(in *port.BuildInput) {
				in.Definition.Spec.Code = model.CodeSource{
					Kind: model.CodeSourceGit,
					Git: &model.GitSource{
						URL:               "https://github.com/example/repo.git",
						Revision:          "9f1c0a7b6d4e2f8a3b5c7d9e1f0a2b4c6d8e0f13",
						CredentialRef:     tc.credential,
						CredentialsSecret: tc.credential,
					},
				}
				in.Definition.Spec.Dependencies = model.DependencySpec{}
				in.Definition.Spec.SecretRefs = nil
			}})

			pod := podSpecOf(t, m)
			var clone *corev1.Container
			for i := range pod.InitContainers {
				if pod.InitContainers[i].Name == ContainerClone {
					clone = &pod.InitContainers[i]
				}
			}
			if clone == nil {
				t.Fatal("no clone init container")
			}
			env := map[string]string{}
			for _, e := range clone.Env {
				if _, dup := env[e.Name]; dup {
					// Two GIT_CONFIG_COUNTs would leave the apiserver to pick, and the
					// loser would be absent with nothing saying so.
					t.Errorf("%s is set twice", e.Name)
				}
				env[e.Name] = e.Value
			}

			// The mount, because that is the path git names and the one it refuses.
			var declared bool
			for i := 0; ; i++ {
				key, ok := env[fmt.Sprintf("GIT_CONFIG_KEY_%d", i)]
				if !ok {
					break
				}
				if key == "safe.directory" && env[fmt.Sprintf("GIT_CONFIG_VALUE_%d", i)] == "/krow/code" {
					declared = true
				}
			}
			if !declared {
				t.Errorf("the clone does not declare /krow/code safe, so git refuses the "+
					"root-owned emptyDir it was told to work in; env was %v", env)
			}
			if got := env["GIT_CONFIG_COUNT"]; got != tc.wantCount {
				t.Errorf("GIT_CONFIG_COUNT = %q, want %q — a count that does not match the "+
					"keys present drops one of them silently", got, tc.wantCount)
			}
			// The count is what git reads, so an entry beyond it is one git never sees.
			if _, over := env[fmt.Sprintf("GIT_CONFIG_KEY_%s", tc.wantCount)]; over {
				t.Errorf("GIT_CONFIG_KEY_%s exists but the count is %s, so git ignores it",
					tc.wantCount, tc.wantCount)
			}
		})
	}
}

// TestDependenciesAreSeparateArgvElements: joining requirements into a string is how
// a version specifier becomes a shell token.
func TestDependenciesAreSeparateArgvElements(t *testing.T) {
	m := build(t, scenario{name: "base"})
	pod := podSpecOf(t, m)
	var deps *corev1.Container
	for i := range pod.InitContainers {
		if pod.InitContainers[i].Name == ContainerDeps {
			deps = &pod.InitContainers[i]
		}
	}
	if deps == nil {
		t.Fatal("no deps init container")
	}
	if len(deps.Args) != 2 {
		t.Fatalf("args = %v, want one element per requirement", deps.Args)
	}
	if deps.Args[0] != "requests==2.32.3" {
		t.Errorf("args[0] = %q", deps.Args[0])
	}
	// The template must have been rendered, not passed through.
	for _, tok := range deps.Command {
		if strings.Contains(tok, "{{") {
			t.Errorf("unrendered template in the install command: %q", tok)
		}
	}
	if !contains(deps.Command, "/deps") {
		t.Errorf("install command = %v, expected the rendered target dir", deps.Command)
	}
}

// TestTheEgressFloorIsDNSAndNothingElse replaces TestDenyAllMeansDenyAll, deliberately.
//
// deny-all used to mean an empty egress list — not even DNS — and this test guarded that. The
// product decision reversed: a pod that cannot resolve names fails with errors that blame
// everything except the policy, so DNS to the cluster resolver is now the floor under every mode,
// and the strictest thing a definition can ask for is "resolve names, reach nothing". What this
// test now guards is both halves of that sentence: the DNS rule is present, and it is the *only*
// rule — a second one slipped in for convenience would make the floor a door.
func TestTheEgressFloorIsDNSAndNothingElse(t *testing.T) {
	// The legacy stored value and the current default must emit identically: a definition saved
	// under the old default keeps working without a re-save.
	for _, sc := range []scenario{scenarioByName(t, "deny-all-egress"), {
		name: "dns-only",
		mutate: func(in *port.BuildInput) {
			in.Definition.Spec.Network = model.NetworkPolicySpec{EgressMode: model.EgressDNSOnly}
			in.Definition.Spec.Dependencies = model.DependencySpec{}
			in.Definition.Spec.SecretRefs = nil
		},
	}} {
		m := build(t, sc)
		np := m.NetworkPolicy
		if np == nil {
			t.Fatal("no NetworkPolicy")
		}
		if len(np.Spec.Egress) != 1 {
			t.Fatalf("%s emitted %d egress rules; want exactly the DNS rule", sc.name, len(np.Spec.Egress))
		}
		dns := np.Spec.Egress[0]
		if len(dns.To) != 1 || dns.To[0].IPBlock != nil {
			t.Errorf("%s: the DNS rule must target the resolver pods, not an IP range: %+v", sc.name, dns.To)
		}
		for _, p := range dns.Ports {
			if p.Port == nil || p.Port.IntValue() != 53 {
				t.Errorf("%s: the floor admits port %v; only 53 belongs in it", sc.name, p.Port)
			}
		}
		if len(np.Spec.Ingress) != 0 {
			t.Error("nothing should ever connect to a batch job")
		}
		var hasEgress, hasIngress bool
		for _, pt := range np.Spec.PolicyTypes {
			hasEgress = hasEgress || pt == networkingv1.PolicyTypeEgress
			hasIngress = hasIngress || pt == networkingv1.PolicyTypeIngress
		}
		if !hasEgress || !hasIngress {
			t.Errorf("policyTypes = %v, want both", np.Spec.PolicyTypes)
		}
	}
}

// TestDeclaredPackagesOpenTheIndexPort: the declaration is the network opt-in.
//
// A definition that declares requirements has already asked for a route to a public index, so the
// emitter adds the 443 rule whatever the mode says — the alternative is a pod that cannot start,
// failing five retries deep in the installer's output with the index taking the blame. Both edges
// matter: without packages the mode alone decides, and under allow-all no narrow rule is added,
// because a second rule inside a wider one is noise a reviewer has to disprove.
func TestDeclaredPackagesOpenTheIndexPort(t *testing.T) {
	// The base definition declares two pip requirements and dns-only egress.
	m := build(t, scenario{name: "deps-dns-only"})
	rules := m.NetworkPolicy.Spec.Egress
	if len(rules) != 2 {
		t.Fatalf("dns-only with declared packages emitted %d egress rules; want DNS plus the "+
			"443 rule the install needs", len(rules))
	}
	if len(rules[1].Ports) != 1 || rules[1].Ports[0].Port.IntValue() != 443 {
		t.Errorf("the package rule admits %+v; only TCP 443 belongs in it", rules[1].Ports)
	}

	sealed := build(t, scenario{name: "no-deps-dns-only", mutate: func(in *port.BuildInput) {
		in.Definition.Spec.Dependencies = model.DependencySpec{}
	}})
	if n := len(sealed.NetworkPolicy.Spec.Egress); n != 1 {
		t.Errorf("no packages, dns-only: %d egress rules; nothing was declared, so nothing beyond "+
			"DNS may open", n)
	}

	wide := build(t, scenario{name: "deps-allow-all", mutate: func(in *port.BuildInput) {
		in.Definition.Spec.Network = model.NetworkPolicySpec{EgressMode: model.EgressAllow}
	}})
	for _, r := range wide.NetworkPolicy.Spec.Egress[1:] {
		if len(r.Ports) != 0 {
			t.Errorf("allow-all with packages added a port-scoped rule %+v; 443 is already "+
				"inside the wide rule", r.Ports)
		}
	}
}

// TestTheInventoryReachesArgvTheMountAndThePolicy: the three halves of one declaration, asserted
// together because each is useless without the others — a mounted file nothing reads, a flag
// pointing at nothing, or a play whose pod cannot reach its own hosts.
func TestTheInventoryReachesArgvTheMountAndThePolicy(t *testing.T) {
	m := build(t, scenarioByName(t, "ansible-inventory"))
	pod := m.CronJob.Spec.JobTemplate.Spec.Template.Spec
	main := pod.Containers[0]

	// argv: -i before the playbook.
	joined := strings.Join(main.Args, " ")
	if !strings.Contains(joined, "-i "+InventoryMountDir+"/"+InventoryFile) {
		t.Errorf("args = %v; the inventory flag never made it to ansible-playbook", main.Args)
	}

	// The mount, read-only, fed by an immutable ConfigMap that carries the content.
	var mounted bool
	for _, vm := range main.VolumeMounts {
		if vm.MountPath == InventoryMountDir {
			mounted = true
			if !vm.ReadOnly {
				t.Error("the inventory mount is writable; a play must not edit its own inventory")
			}
		}
	}
	if !mounted {
		t.Errorf("no mount at %s; the flag points at nothing", InventoryMountDir)
	}
	var cm bool
	for _, c := range m.ConfigMaps {
		if strings.HasPrefix(c.Name, "krow-inventory-") {
			cm = true
			if !c.Immutable {
				t.Error("the inventory ConfigMap is mutable; a scheduled play's hosts must be " +
					"frozen at save time like its code")
			}
			if !strings.Contains(c.Data[InventoryFile], "edge-01") {
				t.Errorf("the ConfigMap does not carry the pasted content: %q", c.Data)
			}
		}
	}
	if !cm {
		t.Fatal("no inventory ConfigMap was emitted")
	}

	// The policy: SSH to exactly the resolved addresses, nothing wider.
	var ssh *networkingv1.NetworkPolicyEgressRule
	for i, rule := range m.NetworkPolicy.Spec.Egress {
		if len(rule.Ports) == 1 && rule.Ports[0].Port.IntValue() == 22 {
			ssh = &m.NetworkPolicy.Spec.Egress[i]
		}
	}
	if ssh == nil {
		t.Fatal("no port-22 egress rule: the play's pod cannot reach its own hosts")
	}
	if len(ssh.To) != 2 {
		t.Fatalf("the SSH rule admits %d peers, want the two resolved hosts", len(ssh.To))
	}
	for _, to := range ssh.To {
		if to.IPBlock == nil || !strings.HasSuffix(to.IPBlock.CIDR, "/32") {
			t.Errorf("the SSH rule admits %+v; each host is one address, so each block is /32", to)
		}
	}
}

// TestHTTPSEgressOpensOnly443ToPublicAddresses: the mode exists so that "my install needs the
// internet" stops being answered with allow-everything, so the thing to pin is its narrowness —
// one port, public ranges only, the SSRF exclusions intact.
func TestHTTPSEgressOpensOnly443ToPublicAddresses(t *testing.T) {
	m := build(t, scenarioByName(t, "https-egress"))
	np := m.NetworkPolicy
	if np == nil {
		t.Fatal("no NetworkPolicy")
	}
	if len(np.Spec.Egress) != 2 {
		t.Fatalf("https emitted %d egress rules; want DNS plus one 443 rule", len(np.Spec.Egress))
	}
	web := np.Spec.Egress[1]
	if len(web.Ports) != 1 || web.Ports[0].Port.IntValue() != 443 {
		t.Errorf("the https rule admits %+v; only TCP 443 belongs in it", web.Ports)
	}
	ip := web.To[0].IPBlock
	if ip == nil || ip.CIDR != "0.0.0.0/0" {
		t.Fatalf("the https rule must target public addresses, got %+v", web.To)
	}
	for _, want := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16"} {
		if !contains(ip.Except, want) {
			t.Errorf("the https rule does not exclude %s; 443 to the cluster and the metadata "+
				"endpoint is the SSRF the exclusion list exists to prevent", want)
		}
	}
}

// TestAllowAllExcludesPrivateRanges: "allow the internet" must not also mean "reach
// every service in the cluster and the cloud metadata endpoint" — the SSRF that turns
// a batch job into cluster credentials.
func TestAllowAllExcludesPrivateRanges(t *testing.T) {
	m := build(t, scenarioByName(t, "allow-all-egress-with-cidrs"))
	var wide *networkingv1.IPBlock
	for _, rule := range m.NetworkPolicy.Spec.Egress {
		for _, to := range rule.To {
			if to.IPBlock != nil && to.IPBlock.CIDR == "0.0.0.0/0" {
				wide = to.IPBlock
			}
		}
	}
	if wide == nil {
		t.Fatal("allow-all emitted no 0.0.0.0/0 rule")
	}
	for _, want := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16"} {
		if !contains(wide.Except, want) {
			t.Errorf("0.0.0.0/0 must exclude %s; except = %v", want, wide.Except)
		}
	}
}

// TestScheduledEmitsOneCronJobAndNoJob is the boundary test made executable: krow
// applies a CronJob once and never creates a Job per occurrence.
func TestScheduledEmitsOneCronJobAndNoJob(t *testing.T) {
	m := build(t, scenario{name: "base"})
	if m.CronJob == nil {
		t.Fatal("no CronJob")
	}
	if m.Job != nil {
		t.Fatal("a scheduled definition must not emit a Job: that would make krow the scheduler")
	}
	cj := m.CronJob
	if cj.Spec.Schedule != "17 2 * * *" {
		t.Errorf("schedule = %q", cj.Spec.Schedule)
	}
	// spec.timeZone is the authority. Without it the schedule follows the
	// controller-manager's zone, which is usually UTC and not what the user typed.
	if cj.Spec.TimeZone == nil || *cj.Spec.TimeZone != "Europe/Paris" {
		t.Errorf("timeZone = %v, want Europe/Paris", cj.Spec.TimeZone)
	}
	if cj.Spec.Suspend == nil {
		t.Error("suspend must be set explicitly: it is the only off switch")
	}
	if cj.Annotations[AnnotationSpecHash] != m.SpecHash {
		t.Error("the CronJob must carry the spec hash: it is the drift signal")
	}
}

func TestOnDemandEmitsOneJobAndNoCronJob(t *testing.T) {
	m := build(t, scenarioByName(t, "snippet-catalog-ondemand"))
	if m.Job == nil {
		t.Fatal("no Job")
	}
	if m.CronJob != nil {
		t.Fatal("an on-demand run must not emit a CronJob")
	}
	if !strings.HasSuffix(m.Job.Name, strings.ToLower("01KYCE0000000000000000")) {
		t.Errorf("Job name %q should carry the run ID", m.Job.Name)
	}
	if len(m.Job.Name) > 63 {
		t.Errorf("Job name is %d characters; a DNS label is 63", len(m.Job.Name))
	}
	// A manual run carries the values the user just typed, not the frozen defaults.
	if got := m.Job.Spec.Template.Annotations[AnnotationParameters]; !strings.Contains(got, "2026-07-01") {
		t.Errorf("parameter annotation = %s, expected the on-demand values", got)
	}
	if got := m.Job.Spec.Template.Annotations[AnnotationTrigger]; got != "manual" {
		t.Errorf("trigger = %q, want manual", got)
	}
}

// TestBuildRejectsUnrenderableInput: the emitter runs after Validate, so anything it
// catches is a caller bug. A clear error beats a manifest that fails at apply time.
func TestBuildRejectsUnrenderableInput(t *testing.T) {
	for _, tc := range []struct {
		name     string
		contains string
		mutate   func(*port.BuildInput)
	}{{
		name:     "a scheduled build with no schedule",
		contains: "no schedule",
		mutate:   func(in *port.BuildInput) { in.Definition.Spec.Schedule = nil },
	}, {
		name:     "an image that is not digest-pinned",
		contains: "not digest-pinned",
		mutate:   func(in *port.BuildInput) { in.MainImage.Reference = "python:3.12" },
	}, {
		name:     "dependencies on a runtime with no package manager",
		contains: "no package manager",
		mutate: func(in *port.BuildInput) {
			in.Runtime.Spec.Dependencies = model.DependencySupport{}
		},
	}, {
		name:     "an unresolved image",
		contains: "was not resolved",
		mutate:   func(in *port.BuildInput) { in.MainImage = port.ResolvedImage{} },
	}} {
		t.Run(tc.name, func(t *testing.T) {
			in := buildInput()
			tc.mutate(&in)
			_, err := New("").BuildScheduled(t.Context(), in)
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), tc.contains) {
				t.Errorf("error should mention %q, got: %v", tc.contains, err)
			}
		})
	}
}

// ---------------------------------------------------------------------------

func podSpecOf(t *testing.T, m port.Manifests) corev1.PodSpec {
	t.Helper()
	switch {
	case m.CronJob != nil:
		return m.CronJob.Spec.JobTemplate.Spec.Template.Spec
	case m.Job != nil:
		return m.Job.Spec.Template.Spec
	default:
		t.Fatal("no workload was emitted")
		return corev1.PodSpec{}
	}
}

func documents(out []byte) [][]byte {
	var docs [][]byte
	for raw := range bytes.SplitSeq(out, []byte("\n---\n")) {
		if hasContent(raw) {
			docs = append(docs, raw)
		}
	}
	return docs
}

func hasContent(doc []byte) bool {
	for line := range strings.SplitSeq(string(doc), "\n") {
		t := strings.TrimSpace(line)
		if t != "" && !strings.HasPrefix(t, "#") && t != "---" {
			return true
		}
	}
	return false
}

func norm(b []byte) []byte {
	return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
}

// TestAMirrorReplacesTheHostAndNeverTheDigest is the property that makes a registry mirror safe.
//
// Rewriting where an image comes from is only acceptable because the digest travels unchanged: a mirror
// serving different bytes fails the pull rather than running something else. The digest is the trust
// anchor, not the host — so this test is really about what a mirror *cannot* do.
func TestAMirrorReplacesTheHostAndNeverTheDigest(t *testing.T) {
	const digest = "@sha256:729da2347ce652f30476b064198577fe12e1147e58499be9f343039343ef2cee"
	b := &Builder{RegistryMirror: "123456.dkr.ecr.eu-west-1.amazonaws.com"}

	cases := map[string]string{
		// A full reference: the host goes, the path and digest stay.
		"docker.io/library/python" + digest: "123456.dkr.ecr.eu-west-1.amazonaws.com/library/python" + digest,
		"ghcr.io/acme/tool" + digest:        "123456.dkr.ecr.eu-west-1.amazonaws.com/acme/tool" + digest,
		// A registry with a port must still be recognised as one.
		"registry.internal:5000/team/tool" + digest: "123456.dkr.ecr.eu-west-1.amazonaws.com/team/tool" + digest,
		"localhost:5000/tool" + digest:              "123456.dkr.ecr.eu-west-1.amazonaws.com/tool" + digest,
		// The Docker Hub short forms, where the first element is *not* a host. Taking "library" for a
		// registry and dropping it is the mistake this case exists to prevent.
		"library/python" + digest: "123456.dkr.ecr.eu-west-1.amazonaws.com/library/python" + digest,
		"python" + digest:         "123456.dkr.ecr.eu-west-1.amazonaws.com/python" + digest,
	}
	for in, want := range cases {
		if got := b.mirrored(in); got != want {
			t.Errorf("mirrored(%q)\n  = %q\n  want %q", in, got, want)
		}
		if !strings.Contains(b.mirrored(in), digest) {
			t.Errorf("mirrored(%q) lost the digest", in)
		}
	}

	// A trailing slash on the mirror must not double up.
	slashed := &Builder{RegistryMirror: "mirror.example.com/"}
	if got := slashed.mirrored("docker.io/library/python" + digest); strings.Contains(got, "//") {
		t.Errorf("a trailing slash produced %q", got)
	}
}

// TestNoMirrorChangesNothing: the default has to be byte-identical, or every existing install's next
// apply would rewrite images it never asked to move.
func TestNoMirrorChangesNothing(t *testing.T) {
	b := &Builder{}
	for _, ref := range []string{
		"docker.io/library/python@sha256:abc",
		"library/python@sha256:abc",
		"",
	} {
		if got := b.mirrored(ref); got != ref {
			t.Errorf("mirrored(%q) = %q with no mirror configured", ref, got)
		}
	}
}

// TestPullSecretsGoOnTheServiceAccountAndAreAbsentByDefault.
//
// On the ServiceAccount rather than on each pod: that is where Kubernetes looks them up, and it keeps the
// pod template about the job. Absent by default and *nil* rather than empty, because the goldens are the
// review surface and `imagePullSecrets: []` reads as a decision somebody made rather than as a feature
// nobody switched on.
func TestPullSecretsGoOnTheServiceAccountAndAreAbsentByDefault(t *testing.T) {
	if got := (&Builder{}).pullSecretRefs(); got != nil {
		t.Errorf("refs with none configured = %v, want nil", got)
	}
	// Whitespace-only names are dropped rather than emitted: a values file with a trailing comma or a
	// blank list item would otherwise produce a reference to a Secret called "".
	if got := (&Builder{ImagePullSecrets: []string{"  ", ""}}).pullSecretRefs(); got != nil {
		t.Errorf("refs from blank names = %v, want nil", got)
	}

	b := &Builder{ImagePullSecrets: []string{"ecr-pull", " gcr-pull "}}
	got := b.pullSecretRefs()
	if len(got) != 2 || got[0].Name != "ecr-pull" || got[1].Name != "gcr-pull" {
		t.Errorf("refs = %+v", got)
	}
}

// Off is the default, and off must mean *no object* rather than a permissive one.
//
// The switch exists because a NetworkPolicy is inert unless the cluster's CNI implements one —
// plain Flannel ignores them — so emitting one everywhere produced an object that looked like an
// egress control and on many clusters was decoration. A control that is sometimes theatre is worse
// than none, because it is the one people stop checking.
//
// The failure this guards against is the tempting one: emitting an empty policy, or one with an
// allow-all egress rule, so that "the shape stays consistent". Either would be a *stricter* posture
// than none — an empty policy denies everything — and would silently break every job on an
// instance that turned the feature off expecting nothing to change.
func TestNoPolicyIsEmittedWhenTheOperatorHasNotAskedForOne(t *testing.T) {
	in := buildInput()
	in.Definition.Spec.Defaults()

	b := New("docker.io/alpine/git@" + testDigest)
	if b.NetworkPolicies {
		t.Fatal("emit.New enables network policies; the default is off and the flag is what turns " +
			"them on, so a caller that forgot the flag must not get them silently")
	}
	m, err := b.BuildScheduled(t.Context(), in)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if m.NetworkPolicy != nil {
		t.Errorf("a NetworkPolicy was emitted with the feature off: %+v", m.NetworkPolicy.Spec)
	}
	// Nothing else may move. The switch is about one object, and a job whose command or mounts
	// changed with it would be a switch that does something other than what it says.
	if m.CronJob == nil {
		t.Fatal("no CronJob was emitted")
	}

	b.NetworkPolicies = true
	with, err := b.BuildScheduled(t.Context(), in)
	if err != nil {
		t.Fatalf("build with policies: %v", err)
	}
	if with.NetworkPolicy == nil {
		t.Fatal("no NetworkPolicy was emitted with the feature on")
	}
	// Compared as rendered YAML rather than with reflect.DeepEqual: the manifests are the product,
	// the renderer is what produces them, and a difference nobody would see in a cluster is not one
	// worth failing on. It also keeps a failure readable — two structs printed with %+v are not.
	if a, bb := renderOne(t, m.CronJob), renderOne(t, with.CronJob); a != bb {
		t.Errorf("turning network policies on changed the workload itself:\nwithout:\n%s\nwith:\n%s", a, bb)
	}
	if len(m.ConfigMaps) != len(with.ConfigMaps) {
		t.Errorf("the ConfigMaps differ: %d without, %d with", len(m.ConfigMaps), len(with.ConfigMaps))
	}

}

// renderOne marshals one object the way the goldens are written, so a comparison failure reads as
// a manifest rather than as a Go struct.
func renderOne(t *testing.T, obj any) string {
	t.Helper()
	out, err := yaml.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(out)
}

// A repository-sourced YAML inventory is mounted as its synced file, under a .yml name Ansible's yaml
// plugin takes, and -i names that file. The INI view stays krow's: it never reaches the pod.
func TestASyncedYAMLInventoryIsMountedAsYAML(t *testing.T) {
	sc := scenarioByName(t, "ansible-inventory")
	inner := sc.mutate
	sc.mutate = func(in *port.BuildInput) {
		inner(in)
		in.Inventory.Source = &model.InventorySource{Project: "infra", Path: "inventory/docker.yml"}
		in.Inventory.Content = "[docker_hosts]\ndl.example.com\n"
		in.Inventory.Synced = &model.SyncedInventory{Commit: "abc", YAML: true,
			File: "all:\n  children:\n    docker_hosts:\n      hosts:\n        dl.example.com: {}\n"}
	}
	m := build(t, sc)
	main := m.CronJob.Spec.JobTemplate.Spec.Template.Spec.Containers[0]
	if joined := strings.Join(main.Args, " "); !strings.Contains(joined, "-i "+InventoryMountDir+"/hosts.yml") {
		t.Errorf("args = %v, want -i %s/hosts.yml", main.Args, InventoryMountDir)
	}
	for _, c := range m.ConfigMaps {
		if strings.HasPrefix(c.Name, "krow-inventory-") {
			if _, ok := c.Data[InventoryFile]; ok || !strings.HasPrefix(c.Data["hosts.yml"], "all:") {
				t.Errorf("inventory ConfigMap data = %v, want the YAML file under hosts.yml alone", c.Data)
			}
			return
		}
	}
	t.Fatal("no inventory ConfigMap was emitted")
}
