{{/*
Fully qualified app name — the prefix of every resource name (same pattern as
the notes chart). With the ArgoCD release "krow" this renders "krow", giving
krow, krow-data, krow-catalog, ...
*/}}
{{- define "krow.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Common labels (metadata.labels).
*/}}
{{- define "krow.labels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version }}
{{- end -}}

{{/*
Selector labels (immutable — kept minimal on purpose).
*/}}
{{- define "krow.selectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "krow.image" -}}
{{- printf "%s:%s" .Values.image.repository (.Values.image.tag | default .Chart.AppVersion) -}}
{{- end -}}

{{/*
The namespace emitted workloads land in.

It is deliberately NOT the release namespace. krow's Role is scoped to this
namespace, so the blast radius of the product's own credentials is exactly one
namespace that holds nothing but generated Jobs — and the product cannot touch
its own Deployment, its own PVC, or anything else in the release namespace.
*/}}
{{- define "krow.jobsNamespace" -}}
{{- .Values.jobs.namespace | default (printf "%s-jobs" (include "krow.fullname" .)) -}}
{{- end -}}

{{/*
The ServiceAccount emitted workloads run as. Never krow's own: a job holding
krow's identity could create more jobs, which turns a sandbox escape into
cluster-wide job execution. model.Validate refuses the product's SA name, and
this is the other half of that pair.
*/}}
{{- define "krow.jobServiceAccount" -}}
{{- .Values.jobs.serviceAccountName | default (printf "%s-job-default" (include "krow.fullname" .)) -}}
{{- end -}}

{{/*
Probes. Readiness is dependency-aware (/readyz turns 503 when the database, the
schema, the catalog, the apiserver or the archiving watcher is unusable) so the
pod leaves the Service.

Liveness stays on /healthz, which reports one thing only: whether a component
that cannot restart itself has stopped. Today that is the archiving watcher.
Dependencies are deliberately absent — restarting cannot fix an unreachable
apiserver, and a liveness probe wired to someone else's outage turns it into a
crash loop. The test is "can a new process fix this", not "is something wrong".

The startupProbe is the same reasoning applied to the seconds before the listener
exists. krow waits up to kube.APIServerProbeTimeout (60s) for the apiserver at
startup, because a bound service account token whose issuing clock is ahead of the
validating apiserver by more than a minute is refused as unauthenticated until it
is old enough — read that constant, it has the whole story. Without a startupProbe
the liveness probe would kill the container
at roughly 10 + 3x15 = 55 seconds of it, i.e. just before the wait it exists to
allow could finish, and the crash loop would be back with a different cause. While
a startupProbe is running the liveness probe is suppressed, so 30 x 5s gives the
wait room and hands over the moment the listener answers. Raising the constant
without raising the failureThreshold puts the race back.
*/}}
{{- define "krow.probes" -}}
startupProbe:
  httpGet: { path: /healthz, port: http }
  periodSeconds: 5
  failureThreshold: 30
readinessProbe:
  httpGet: { path: /readyz, port: http }
  initialDelaySeconds: 3
  periodSeconds: 10
livenessProbe:
  httpGet: { path: /healthz, port: http }
  initialDelaySeconds: 10
  periodSeconds: 15
{{- end -}}

{{/*
krow.arcRepositories — the value of -arc-repositories, or the empty string.

An archived runner run links to the Actions page of the repository it ran for, which needs the scale
set's name (what a workflow puts in `runs-on:`) and the forge URL it registered with. The scale sets
are installed with GitHub's own chart, outside this one, so krow cannot derive the pairs: they come
from `arc.repositories`. (They used to be derived from the arcRunnerSet subcharts, removed 2026-11.)

ORDER IS BY SCALE SET NAME, and that is load-bearing rather than incidental. `range` over a dict
walks its keys sorted, so the flag's value is a pure function of the pairs and not of which alias
was read first or which key an operator typed first. A flag whose value reorders between two
renders of the same values is a Deployment that differs from the cluster on every Argo CD sync —
a permanent diff on a field nobody changed, which is how people learn to ignore the diff.

The separators are checked rather than escaped: see krow.arcRepositoryPair.
*/}}
{{- define "krow.arcRepositories" -}}
{{- $pairs := dict -}}
{{- range $name, $url := (($.Values.arc | default dict).repositories | default dict) -}}
{{- $_ := set $pairs (toString $name) (toString $url) -}}
{{- end -}}
{{- $out := list -}}
{{- range $name, $url := $pairs -}}
{{- $out = append $out (include "krow.arcRepositoryPair" (dict "name" $name "url" $url)) -}}
{{- end -}}
{{- join "," $out -}}
{{- end -}}

{{/*
krow.arcRepositoryPair — one `name=url`, refused if either half would break the flag apart.

The flag is a comma-separated list of `name=url`, so a comma or an `=` inside either half does not
produce a bad link, it produces a DIFFERENT NUMBER OF PAIRS than were written: the binary splits on
those two characters and cannot know it was handed one value rather than two. A URL carrying a comma
would silently register a second repository under a truncated name, and every run of the real scale
set would link somewhere else.

Refused at render and not escaped, because there is nothing to escape *to*. The flag's grammar has
no quoting, and inventing one here would need the binary to agree with a Helm template about it —
two implementations of a grammar with no test that can see both. A githubConfigUrl is
`https://github.com/OWNER/REPO` and a scale set name is a Kubernetes-ish label a workflow types in
`runs-on:`; neither has any business containing either character, so refusing costs nothing real and
is the only answer that cannot be silently wrong.

The message prints the value, because the operator has to find it among several blocks that all look
alike, and a message naming only the character sends them to read three of them.
*/}}
{{- define "krow.arcRepositoryPair" -}}
{{- $name := .name -}}
{{- $url := .url -}}
{{- range $bad := list "," "=" -}}
{{- if contains $bad $name -}}
{{- fail (printf "the runner scale set name %q contains %q, which is one of the two separators of -arc-repositories (pairs are comma-separated, each written name=url). krow would parse it as a different set of pairs than you wrote and link runs to the wrong repository, so it is refused here rather than mis-parsed there. Rename the scale set, or set arc.repositories explicitly." $name $bad) -}}
{{- end -}}
{{- if contains $bad $url -}}
{{- fail (printf "the repository URL %q (for the runner scale set %q) contains %q, which is one of the two separators of -arc-repositories (pairs are comma-separated, each written name=url). krow would parse it as a different set of pairs than you wrote and link runs to the wrong repository, so it is refused here rather than mis-parsed there. A githubConfigUrl is https://github.com/OWNER/REPO and needs neither character." $url $name $bad) -}}
{{- end -}}
{{- end -}}
{{- printf "%s=%s" $name $url -}}
{{- end -}}

{{/*
krow.archiveAffinity — the scheduling of a pod that opens the archive from
outside the server process: the retention pass and the backup.

Always a required podAffinity onto the node running krow, and then whatever the
operator put in `affinity` merged around it: their nodeAffinity and
podAntiAffinity as given, their own podAffinity terms kept beside this one.

The pin is unconditional, and the condition it used to have is the reason it
is now a helper with a comment. Until 2026-09-22 it was dropped when
storage.acknowledgeNetworkFilesystem was set, on the reading that the flag
means "the volume is shared, so the ReadWriteOnce reason for co-location is
gone". That reason is gone. The other one is not: meta.db is in WAL mode, and a
WAL database coordinates its readers and writers through meta.db-shm, an mmap
that NFS does not keep coherent between two clients. The server on one node
and the pass on another each ran on their own picture of the wal-index, and the
file tore — twice on one install, both times on the page holding log_shard,
which is the table retention writes. A single NFS client is the one situation
the kernel's lock and page caches can actually serialise, so the pin is worth
more on a network filesystem than on a block one, not less.

The operator's affinity is merged in rather than replaced because it is what
carries their nodeAffinity, and on a shared volume a node pin is exactly the
kind of thing they have — the non-NFS branch used to discard it.
*/}}
{{- define "krow.archiveAffinity" -}}
{{- $aff := deepCopy (.Values.affinity | default dict) -}}
{{- $labels := fromYaml (include "krow.selectorLabels" .) -}}
{{- $_ := set $labels "app.kubernetes.io/component" "krow" -}}
{{- $pin := dict "topologyKey" "kubernetes.io/hostname" "labelSelector" (dict "matchLabels" $labels) -}}
{{- $pa := (get $aff "podAffinity") | default dict -}}
{{- $req := (get $pa "requiredDuringSchedulingIgnoredDuringExecution") | default list -}}
{{- $_ = set $pa "requiredDuringSchedulingIgnoredDuringExecution" (prepend $req $pin) -}}
{{- $_ = set $aff "podAffinity" $pa -}}
{{- toYaml $aff -}}
{{- end -}}

{{/*
The Secret holding the OIDC issuer's CA, or "" when none applies. One helper for the env entry, the
mount and the volume, so the three cannot disagree. Every level through `default dict`: a release
upgraded with --reuse-values has no auth.oidc.caSecret at all, and a field access through a nil map
fails the whole template rather than rendering nothing. Needs auth.enabled and an issuer, like every
other SSO value: without them nothing would read the file.
*/}}
{{- define "krow.oidcCASecret" -}}
{{- $auth := default dict .Values.auth -}}
{{- $oidc := default dict $auth.oidc -}}
{{- $ca := default dict $oidc.caSecret -}}
{{- if and $auth.enabled $oidc.issuer $ca.name -}}
{{- $ca.name -}}
{{- end -}}
{{- end -}}

{{- define "krow.oidcCAKey" -}}
{{- $auth := default dict .Values.auth -}}
{{- $oidc := default dict $auth.oidc -}}
{{- $ca := default dict $oidc.caSecret -}}
{{- $ca.key | default "ca.crt" -}}
{{- end -}}
