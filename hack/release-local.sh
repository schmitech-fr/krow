#!/usr/bin/env bash
#
# Build a release image on this machine, scan it, and — only with --push — publish it.
#
# docker.yml does this on a tag when GitHub Actions can run. When it cannot (the account has no
# Actions budget), this is the same build by hand: the same Dockerfile, the same tags the workflow
# would push, the same trivy gate, and the same refusal when Chart.yaml or the CHANGELOG do not name
# the version.
#
#   hack/release-local.sh v0.2.0            build and scan; publishes nothing
#   hack/release-local.sh v0.2.0 --push     build, scan, then push to ghcr.io
#
# Pushing needs `docker login ghcr.io` with an account that may write packages to schmitech-fr. The
# git tag is a separate step and a person's: `git tag v0.2.0 && git push origin v0.2.0` — which, while
# Actions cannot run, triggers nothing.
set -euo pipefail

tag=${1:?usage: hack/release-local.sh vX.Y.Z [--push]}
push=${2:-}
case "$tag" in
	v[0-9]*.[0-9]*.[0-9]*) ;;
	*) echo "release-local: '$tag' is not vX.Y.Z" >&2; exit 1 ;;
esac
cd "$(dirname "$0")/.."

# The guard docker.yml applies before it publishes, word for word in effect: the chart's image tag
# defaults to appVersion, so a mismatch is a chart that pulls an image that does not exist.
app=$(grep -oP '^appVersion:\s*"?\K[^"\s]+' deploy/helm/krow/Chart.yaml)
if [ "$app" != "$tag" ] && [ "$app" != "${tag#v}" ]; then
	echo "release-local: Chart.yaml appVersion is '$app', not '$tag'." >&2; exit 1
fi
heading=$(grep -m1 '^## ' CHANGELOG.md)
case "$heading" in
	*"${tag#v}"*) ;;
	*) echo "release-local: the top CHANGELOG section is '$heading', which does not name $tag." >&2; exit 1 ;;
esac
if [ -n "$(git status --porcelain)" ]; then
	echo "release-local: the working tree is not clean; a release is built from a commit." >&2; exit 1
fi

image=ghcr.io/schmitech-fr/krow
version=${tag#v}
rev=$(git rev-parse HEAD)
# The tags docker/metadata-action derives for a semver tag in docker.yml: the tag itself, the bare
# version, major.minor, major, and latest.
tags=("$tag" "$version" "${version%.*}" "${version%%.*}" latest)
args=()
for t in "${tags[@]}"; do args+=(-t "$image:$t"); done

echo "== build $image:$tag from $rev"
docker build -f Dockerfile "${args[@]}" \
	--label org.opencontainers.image.source=https://github.com/schmitech-fr/krow \
	--label org.opencontainers.image.version="$tag" \
	--label org.opencontainers.image.revision="$rev" \
	.

echo "== trivy (CRITICAL,HIGH, fixed only) — the gate ci.yml applies"
scan=(image --exit-code 1 --severity CRITICAL,HIGH --ignore-unfixed "$image:$tag")
# The exit code is read rather than left to `set -e`, because two different failures share it and
# call for different fixes: trivy's own 1 is a finding (bump the base image or a dependency), and
# anything else — docker's 125, a missing daemon — means no scan happened at all. Both refuse the
# push; only the message differs, so a scan that never started is never read as a finding, or the
# reverse.
rc=0
if command -v trivy >/dev/null; then
	trivy "${scan[@]}" || rc=$?
else
	# MSYS_NO_PATHCONV: Git Bash on Windows rewrites any argument that looks like a POSIX path, so
	# the socket mount became "C:\Program Files\Git\var\run\docker.sock" and docker refused it with
	# "mkdir C:\Program Files\Git\var: Access is denied". Ignored everywhere but MSYS.
	MSYS_NO_PATHCONV=1 docker run --rm -v /var/run/docker.sock:/var/run/docker.sock \
		aquasec/trivy:0.69.3 "${scan[@]}" || rc=$?
fi
case $rc in
	0) ;;
	1) echo "release-local: trivy found CRITICAL/HIGH vulnerabilities with a fix in $image:$tag; nothing pushed." >&2; exit 1 ;;
	*) echo "release-local: the scan did not run (exit $rc), so $image:$tag is unchecked; nothing pushed." >&2; exit 1 ;;
esac

if [ "$push" != "--push" ]; then
	echo "== built and scanned; nothing pushed. Re-run with --push to publish."
	exit 0
fi
echo "== push"
for t in "${tags[@]}"; do docker push "$image:$t"; done
echo "== pushed $image:$tag ($(docker inspect --format '{{index .RepoDigests 0}}' "$image:$tag"))"
