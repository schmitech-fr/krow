#!/usr/bin/env python3
"""A job with third-party dependencies, to test the packages field.

Paste this with the filename `deps-report.py`, pick the Python runtime, and put these two lines in
**Packages** (step 3, "Dependencies"):

    requests==2.32.3
    tabulate==0.9.0

That is the whole setup: no network field to change. Declaring packages is itself the opt-in — the
install is a network call to a public index, so krow opens HTTPS (443) to public addresses in the
job's NetworkPolicy when, and only when, the definition declares dependencies. Worth knowing while
you read the emitted policy: the opening is pod-wide and lasts the pod's lifetime, because a
NetworkPolicy selects pods and cannot give the installer a different network than the job beside
it. A job that must run sealed bakes its dependencies into a custom image and declares none.

What this exercises that `report.py` does not:

  * **The init container.** krow does not install into the runtime image — it installs into `/deps`
    with a separate container, then puts that directory on PYTHONPATH. So an import here proves the
    whole chain: the packages field reached a manifest, the init container ran, the volume was
    shared, and the environment injection worked.
  * **The version pin.** `requests==2.32.3` rather than `requests`, because krow does not resolve
    versions for you and never reads a requirements.txt. What you type is what is installed, which
    is the only way a definition means the same thing next month.
  * **A dependency that is not there.** Add `this-package-does-not-exist` to the list and the init
    container fails; the run is recorded with that as the reason. Worth doing once, so you recognise
    it later.

It deliberately makes no outbound request of its own. `requests` is imported and its version
reported, and nothing is fetched: a job that needs the internet to prove its dependencies installed
confuses two failures — a missing package and an unreachable host — which are the two things you are
most likely to be debugging.
"""

import os
import sys


def log(level: str, message: str, **fields: object) -> None:
    payload = " ".join(f"{k}={v!r}" for k, v in fields.items())
    print(f"{level} {message}{' ' + payload if payload else ''}", flush=True)


def main() -> int:
    # Reported before the imports, because if an import is about to fail this is the line that tells
    # you whether the init container put anything on the path at all.
    log("INFO", "python path", entries=[p for p in sys.path if p])
    log("INFO", "deps directory", pythonpath=os.environ.get("PYTHONPATH", "(unset)"))

    try:
        import requests
        from tabulate import tabulate
    except ImportError as err:
        # Named, with the two causes worth checking. An ImportError here is almost never the script:
        # it is a package missing from the list, or an install that could not reach the index.
        log("ERROR", "a dependency is missing", error=str(err))
        log("ERROR", "check the package is in the job's Packages field — declaring it there is "
                     "also what opens the network route the install needs")
        return 3

    log("INFO", "dependencies imported",
        requests=requests.__version__, tabulate_available=True)

    # Something that uses both, so the imports are not merely present but working.
    rows = [
        ["requests", requests.__version__, "HTTP client"],
        ["tabulate", "imported", "table formatting"],
        ["python", sys.version.split()[0], "the runtime"],
    ]
    table = tabulate(rows, headers=["package", "version", "why"], tablefmt="github")
    for line in table.splitlines():
        # One log line per row rather than one blob, so the log viewer can show it and the archive
        # stores something searchable.
        log("INFO", line)

    # A session is built and never used: this proves the library is functional without turning a
    # dependency test into a connectivity test.
    with requests.Session() as session:
        session.headers.update({"User-Agent": "krow-example"})
        log("INFO", "a requests session was constructed", headers=len(session.headers))

    log("INFO", "done")
    return 0


if __name__ == "__main__":
    sys.exit(main())
