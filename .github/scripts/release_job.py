#!/usr/bin/env python3
"""Start and observe an optional Azure Container Apps release job."""

import json
import os
from pathlib import Path
import re
import signal
import subprocess
import sys
import tempfile
import time


WAIT_SECONDS = 40 * 60
POLL_SECONDS = 10
COMMAND_SECONDS = 120
AZURE_LOGS = "Check Azure Container Apps job execution history and logs."
START_UNCONFIRMED = (
    "Release job start could not be confirmed. "
    "Check Azure execution history before retrying."
)


class ReleaseError(Exception):
    pass


def azure_json(arguments, deadline, failure):
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise ReleaseError("Release job status: TimedOut.")
    try:
        result = subprocess.run(
            ["az", *arguments, "--only-show-errors", "--output", "json"],
            capture_output=True,
            text=True,
            timeout=min(COMMAND_SECONDS, remaining),
            check=False,
        )
        if result.returncode != 0:
            raise ReleaseError(failure)
        return json.loads(result.stdout)
    except (OSError, UnicodeError, subprocess.TimeoutExpired, json.JSONDecodeError):
        raise ReleaseError(failure) from None


def set_public_sha(template, sha):
    if not isinstance(template, dict):
        raise ReleaseError("Release job template is invalid.")
    containers = template.get("containers")
    if not isinstance(containers, list) or not all(isinstance(c, dict) for c in containers):
        raise ReleaseError("Release job template is invalid.")
    targets = [container for container in containers if container.get("name") == "release"]
    if len(targets) != 1 or not isinstance(targets[0].get("image"), str) or not targets[0]["image"]:
        raise ReleaseError("Release job template must contain one release container.")
    container = targets[0]
    env = container.get("env")
    if env is None:
        env = []
    if not isinstance(env, list) or not all(isinstance(e, dict) for e in env):
        raise ReleaseError("Release job environment is invalid.")
    matches = [n for n, value in enumerate(env) if value.get("name") == "PUBLIC_SHA"]
    if len(matches) > 1:
        raise ReleaseError("Release job environment has duplicate PUBLIC_SHA entries.")
    value = {"name": "PUBLIC_SHA", "value": sha}
    if matches:
        env[matches[0]] = value
    else:
        env.append(value)
    container["env"] = env


def run_release():
    job = os.environ.get("ACA_RELEASE_JOB", "")
    if not job:
        print("External release job not configured; use the standard deployment.")
        return
    group = os.environ.get("ACA_RESOURCE_GROUP", "")
    sha = os.environ.get("GITHUB_SHA", "")
    if not group or not re.fullmatch(r"(?:[0-9a-fA-F]{40}|[0-9a-fA-F]{64})", sha):
        raise ReleaseError("Release job requires ACA_RESOURCE_GROUP and a full GITHUB_SHA.")

    deadline = time.monotonic() + WAIT_SECONDS
    target = ["--name", job, "--resource-group", group]
    template = azure_json(
        ["containerapp", "job", "show", *target, "--query", "properties.template"],
        deadline,
        "Unable to read the release job template.",
    )
    set_public_sha(template, sha)

    with tempfile.TemporaryDirectory(prefix="aca-release-") as directory:
        path = Path(directory) / "execution.json"
        with open(
            path, "x", encoding="utf-8",
            opener=lambda name, flags: os.open(name, flags, 0o600),
        ) as file:
            json.dump(template, file)
        # A start may have reached Azure even when the response is lost. Never retry it here.
        execution = azure_json(
            ["containerapp", "job", "start", *target, "--yaml", str(path),
             "--query", "{id:id,name:name}"],
            deadline,
            START_UNCONFIRMED,
        )

    if not isinstance(execution, dict):
        raise ReleaseError(START_UNCONFIRMED)
    execution_id, name = execution.get("id"), execution.get("name")
    if (
        not isinstance(execution_id, str)
        or not isinstance(name, str)
        or not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9._-]*", name)
        or not execution_id.lower().endswith(
            f"/resourcegroups/{group}/providers/microsoft.app/jobs/{job}/executions/{name}".lower()
        )
    ):
        raise ReleaseError(START_UNCONFIRMED)

    previous = None
    while True:
        execution = azure_json(
            ["containerapp", "job", "execution", "show", *target,
             "--job-execution-name", name, "--query", "{id:id,status:properties.status}"],
            deadline,
            "Unable to observe the release job execution.",
        )
        if (
            not isinstance(execution, dict)
            or not isinstance(execution.get("id"), str)
            or execution["id"].lower() != execution_id.lower()
        ):
            raise ReleaseError("Release job execution could not be verified.")
        status = execution.get("status")
        if not isinstance(status, str) or status not in {
            "Pending", "Processing", "Running", "Unknown", "Succeeded",
            "Failed", "Stopped", "Degraded", "Canceled", "Cancelled",
        }:
            raise ReleaseError("Release job status is unavailable.")
        if status != previous:
            print(f"Release job status: {status}.", flush=True)
            previous = status
        if status == "Succeeded":
            return
        if status in {"Failed", "Stopped", "Degraded", "Canceled", "Cancelled"}:
            raise ReleaseError("Release job did not succeed.")
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise ReleaseError("Release job status: TimedOut.")
        time.sleep(min(POLL_SECONDS, remaining))


def main():
    try:
        run_release()
        return 0
    except ReleaseError as error:
        print(f"{error} {AZURE_LOGS}", file=sys.stderr)
    except OSError:
        print(f"Release job runner could not complete. {AZURE_LOGS}", file=sys.stderr)
    except KeyboardInterrupt:
        print(f"Release job monitoring canceled. {AZURE_LOGS}", file=sys.stderr)
    return 1


if __name__ == "__main__":
    def cancel(_signum, _frame):
        raise KeyboardInterrupt

    signal.signal(signal.SIGTERM, cancel)
    sys.exit(main())
