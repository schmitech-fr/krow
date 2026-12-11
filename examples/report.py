#!/usr/bin/env python3
"""A job you can paste into krow and actually watch run.

Written to exercise the parts of the product that are easy to get wrong rather than to do anything
useful: it reads a parameter, an environment variable and a mounted secret, writes log lines at
several levels so the log viewer has something to colour, and exits non-zero on request so you can
see a failure recorded rather than only a success.

How it reaches its inputs, which is the thing worth knowing:

  * **Parameters** arrive as environment variables with the runtime's prefix — `KROW_PARAM_` for the
    Python runtime, declared in `catalog/python-3.12.yaml`. A parameter named REPORT_DATE is
    `KROW_PARAM_REPORT_DATE` here. They are *not* secret: they land in a ConfigMap and in an
    annotation on the Job, readable by anyone with access to the namespace.
  * **Environment variables** you set on the job arrive under their own names, unprefixed.
  * **Secrets** arrive as whatever you chose on the form: an environment variable with the name you
    gave, or a file at the path you gave. Nothing here prints one, and that is the point — a job
    that echoes its own credential puts it in the archive, where it is kept and rendered on a screen.

To try it: paste this into "Paste a script" with the filename `report.py`, pick the Python runtime,
and declare a parameter called REPORT_DATE (type string, default today's date). Add MODE as a choice
of `report, fail` if you want to see the failure path.
"""

import datetime as dt
import json
import os
import sys
import time

PREFIX = "KROW_PARAM_"


def parameters() -> dict[str, str]:
    """Every declared parameter, with the prefix removed.

    Read from the environment rather than from a file, because that is where the runtime puts them and
    because it means this script has no idea krow exists — which is the property that makes a job
    portable back out of the product.
    """
    return {k[len(PREFIX):]: v for k, v in os.environ.items() if k.startswith(PREFIX)}


def log(level: str, message: str, **fields: object) -> None:
    """One line per event, structured.

    The catalog's Python descriptor declares `logs.levelPattern` matching a leading level word, so
    lines shaped like this are the ones krow can classify. Flushed on every call because a killed pod
    loses whatever is still buffered — which is why the runtime also sets PYTHONUNBUFFERED.
    """
    payload = " ".join(f"{k}={v!r}" for k, v in fields.items())
    print(f"{level} {message}{' ' + payload if payload else ''}", flush=True)


def main() -> int:
    params = parameters()
    log("INFO", "starting", parameters=sorted(params), python=sys.version.split()[0])

    # A parameter with a default the form supplies, so a scheduled run has an answer too.
    day = params.get("REPORT_DATE") or dt.date.today().isoformat()
    try:
        dt.date.fromisoformat(day)
    except ValueError:
        # Refused rather than guessed. The form validates an `int`, but a date is a string as far as
        # krow is concerned, so this is the job's own business.
        log("ERROR", "REPORT_DATE is not a date", value=day)
        return 2

    # An ordinary environment variable, set on the job rather than asked at launch.
    level = os.environ.get("LOG_LEVEL", "info")
    log("DEBUG", "configuration", day=day, log_level=level)

    # A secret, if one is attached. Its *presence* is reported and its value never is: this line is
    # what you want in an archive, and `os.environ["DB_PASSWORD"]` is not.
    for name in ("DB_PASSWORD", "API_TOKEN"):
        if name in os.environ:
            log("INFO", "a secret is available", variable=name, length=len(os.environ[name]))
    for path in ("/krow/secrets/api-token",):
        if os.path.exists(path):
            log("INFO", "a secret file is mounted", path=path, bytes=os.path.getsize(path))

    # Something that takes long enough to be visible in the duration column.
    rows = 0
    for step in range(1, 6):
        time.sleep(0.4)
        rows += step * 137
        log("INFO", "processed a batch", step=step, rows=rows)

    if params.get("MODE") == "fail":
        # A deliberate failure, so you can see a non-zero exit recorded as Failed with its exit code
        # rather than only ever seeing green.
        log("ERROR", "MODE=fail was requested; exiting non-zero on purpose", rows=rows)
        return 1

    log("INFO", "done", json=json.dumps({"day": day, "rows": rows}))
    return 0


if __name__ == "__main__":
    sys.exit(main())
