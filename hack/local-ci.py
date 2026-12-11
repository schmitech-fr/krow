#!/usr/bin/env python3
"""Run .github/workflows/ci.yml on this machine, before every pull request.

krow consumes no GitHub Actions minutes: the workflows run only when someone starts one by hand, and
the check that a change is ready is this script, run locally. It reads ci.yml rather than restating
it, so the local run and the workflow cannot drift: every `run:` step of the chosen jobs executes in
order, under the shell Actions uses (`bash -eo pipefail`), from the repository root.

The `uses:` steps are what Actions provides and a workstation already has, so each is replaced by its
local equivalent or by a check that it is present:

    actions/checkout, actions/setup-go     the working tree and the go on PATH
    azure/setup-helm (v3.19.0)             helm on PATH must be v3.19 — set KROW_HELM to a v3.19
                                           binary's directory when the default helm is another version
    docker/build-push-action               docker build -t krow:ci .
    aquasecurity/trivy-action              trivy if installed, else the aquasec/trivy image
    helm/kind-action                       kind create cluster, deleted afterwards

Usage:

    hack/local-ci.py                 every job: go, docker-build, kind, e2e
    hack/local-ci.py go e2e          only those jobs
    hack/local-ci.py --force         even when the load average is above KROW_CI_MAX_LOAD (6)

Go runs two packages at a time (KROW_CI_GO_PROCS) so the pipeline shares the machine.

Exit status is non-zero when any job failed. The last lines say which job and which step.
"""

import fcntl
import os
import shutil
import subprocess
import sys
import time

import yaml

ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
WORKFLOW = os.path.join(ROOT, ".github", "workflows", "ci.yml")
TRIVY_IMAGE = "aquasec/trivy:0.69.3"
KIND_CLUSTER = "krow-local-ci"
# The cluster name above and the image tag krow:ci are the same for every checkout on the machine, so
# two runs at once delete each other's cluster, and one run's e2e can test the other's image. Every
# job but go takes this lock; go alone stays parallel, since it shares nothing.
LOCK = "/tmp/krow-local-ci.lock"  # a fixed path: XDG_RUNTIME_DIR is not set in every shell


def sh(cmd, env=None):
    return subprocess.run(["bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", cmd],
                          cwd=ROOT, env=env).returncode


def need(tool, hint):
    if shutil.which(tool) is None:
        sys.exit(f"local-ci: `{tool}` is not on PATH. {hint}")


def environment():
    env = dict(os.environ)
    # Two packages at a time, not one per core: the race-instrumented SQLite tests are memory-hungry,
    # and a shared machine is better served by a slower run than by a swapping one. KROW_CI_GO_PROCS
    # changes it.
    procs = env.get("KROW_CI_GO_PROCS", "2")
    env["GOFLAGS"] = (env.get("GOFLAGS", "") + f" -p={procs}").strip()
    if env.get("KROW_HELM"):
        env["PATH"] = env["KROW_HELM"] + os.pathsep + env["PATH"]
    # The toolchain go.mod names, which is what setup-go installs from go-version-file. A newer local
    # go is not the same check: staticcheck panics on a standard library newer than it understands.
    if not env.get("GOTOOLCHAIN"):
        with open(os.path.join(ROOT, "go.mod")) as f:
            for line in f:
                if line.startswith("toolchain "):
                    env["GOTOOLCHAIN"] = line.split()[1]
                    print(f"local-ci: GOTOOLCHAIN={env['GOTOOLCHAIN']}, from go.mod", flush=True)
    docker = shutil.which("docker")
    # /snap/bin/docker is a symlink to /usr/bin/snap, so the path itself is what says "snap".
    if docker and docker.startswith("/snap/") and not env.get("COMPOSE_FILE"):
        env["COMPOSE_FILE"] = os.pathsep.join(["docker-compose.yml", "hack/compose.snap-docker.yml"])
        print("local-ci: docker is the snap package, which cannot exec under no-new-privileges; "
              "the e2e stack runs without that one option (hack/compose.snap-docker.yml)", flush=True)
    return env


def check_helm(env):
    out = subprocess.run(["helm", "version", "--short"], capture_output=True, text=True, env=env)
    if not out.stdout.startswith("v3.19."):
        sys.exit("local-ci: ci.yml pins Helm v3.19.0 and helm on PATH is "
                 f"{out.stdout.strip() or 'missing'}. The chart goldens differ under Helm v4. "
                 "Set KROW_HELM to the directory of a v3.19 binary.")


def replace_uses(step, env):
    """The local stand-in for an action, or None when the working tree already is it."""
    uses = step["uses"].split("@")[0]
    if uses in ("actions/checkout", "actions/setup-go", "docker/setup-buildx-action"):
        return None
    if uses == "azure/setup-helm":
        check_helm(env)
        return None
    if uses == "docker/build-push-action":
        tag = step.get("with", {}).get("tags", "krow:ci")
        return f"docker build -f Dockerfile -t {tag} ."
    if uses == "aquasecurity/trivy-action":
        w = step.get("with", {})
        args = (f"image --exit-code {w.get('exit-code', '1')} --severity {w.get('severity', 'CRITICAL,HIGH')}"
                + (" --ignore-unfixed" if w.get("ignore-unfixed") else "") + f" {w['image-ref']}")
        if shutil.which("trivy"):
            return "trivy " + args
        return f"docker run --rm -v /var/run/docker.sock:/var/run/docker.sock {TRIVY_IMAGE} " + args
    if uses == "helm/kind-action":
        need("kind", "Install kind to run the kind job.")
        return (f"kind delete cluster --name {KIND_CLUSTER} >/dev/null 2>&1 || true; "
                f"kind create cluster --name {KIND_CLUSTER} --wait 120s")
    sys.exit(f"local-ci: no local equivalent for the action {step['uses']}; add one to hack/local-ci.py")


def run_job(name, job, env):
    print(f"\n=== {name}: {job.get('name', name)}", flush=True)
    failed = None
    for step in job["steps"]:
        label = step.get("name") or step.get("uses")
        cond = str(step.get("if", ""))
        # Steps guarded by failure() run only after a failure, and always() steps run regardless —
        # the teardown of the compose stack and the kind cluster's dump are both of those.
        if "failure()" in cond and failed is None:
            continue
        if failed is not None and "always()" not in cond and "failure()" not in cond:
            continue
        cmd = replace_uses(step, env) if "uses" in step else step["run"]
        # A runner has no PyYAML and installs it; a workstation may have it and no pip. What the step
        # is for is that the contract script can import it, so that is what is checked.
        if cmd and cmd.strip().startswith("python3 -m pip install") and "pyyaml" in cmd:
            cmd = "python3 -c 'import yaml'"
        if cmd is None:
            continue
        print(f"--- {label}", flush=True)
        start = time.time()
        code = sh(cmd, env)
        print(f"    {'ok' if code == 0 else f'FAILED (exit {code})'} in {time.time() - start:.0f}s", flush=True)
        if code != 0 and failed is None and "failure()" not in cond:
            failed = label
    return failed


def check_load(force):
    """Refuse to start on a machine that is already busy.

    The pipeline is several CPU-heavy jobs back to back — go test -race, an image build, a kind
    cluster, the compose stack — and on a shared workstation two of these at once, or one beside
    somebody else's test suite, is a machine that swaps for an hour. KROW_CI_MAX_LOAD (default 6) is
    the one-minute load average above which it does not start; --force starts anyway.
    """
    limit = float(os.environ.get("KROW_CI_MAX_LOAD", "6"))
    load = os.getloadavg()[0]
    if load > limit and not force:
        sys.exit(f"local-ci: the load average is {load:.1f}, above {limit:g}. Wait for it to fall, "
                 "or set KROW_CI_MAX_LOAD / pass --force.")


def main():
    force = "--force" in sys.argv
    sys.argv = [a for a in sys.argv if a != "--force"]
    check_load(force)
    with open(WORKFLOW) as f:
        jobs = yaml.safe_load(f)["jobs"]
    wanted = sys.argv[1:] or list(jobs)
    unknown = [j for j in wanted if j not in jobs]
    if unknown:
        sys.exit(f"local-ci: no job {unknown} in ci.yml; the jobs are {list(jobs)}")
    env = environment()
    need("go", "")
    if set(wanted) - {"go"}:
        lock = open(LOCK, "w")
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            print(f"local-ci: another run holds {LOCK} (the kind cluster and krow:ci are shared); waiting",
                  flush=True)
            fcntl.flock(lock, fcntl.LOCK_EX)
    results = {}
    try:
        for name in wanted:
            results[name] = run_job(name, jobs[name], env)
    finally:
        if "kind" in wanted:
            sh(f"kind delete cluster --name {KIND_CLUSTER} >/dev/null 2>&1 || true", env)
    print("\n=== summary")
    for name, failed in results.items():
        print(f"  {name}: {'ok' if failed is None else 'FAILED at: ' + failed}")
    sys.exit(1 if any(results.values()) else 0)


if __name__ == "__main__":
    main()
