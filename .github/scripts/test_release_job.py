import contextlib
import copy
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

import release_job


SHA = "0123456789abcdef0123456789abcdef01234567"
DETAIL = "example-detail-not-for-output"
EXECUTION_ID = (
    "/subscriptions/00000000-0000-0000-0000-000000000000"
    "/resourceGroups/example-group/providers/Microsoft.App/jobs/example-job"
    "/executions/example-job-once"
)

FAKE_AZ = r'''
import json
from pathlib import Path
import stat
import sys

path = Path(__file__).with_name("state.json")
state = json.loads(path.read_text())
args = sys.argv[1:]
state["calls"].append(args)
scenario = state.get("scenario", "")
result = None

if args[:3] == ["containerapp", "job", "show"]:
    result = state["template"]
elif args[:3] == ["containerapp", "job", "start"]:
    template = Path(args[args.index("--yaml") + 1])
    state["submitted"] = json.loads(template.read_text())
    state["path"] = str(template)
    state["mode"] = stat.S_IMODE(template.stat().st_mode)
    state["directory_mode"] = stat.S_IMODE(template.parent.stat().st_mode)
    result = {"id": state["execution_id"], "name": "example-job-once"}
    if scenario == "start-unidentified":
        result = {}
elif args[:4] == ["containerapp", "job", "execution", "show"]:
    statuses = state["statuses"]
    status = statuses.pop(0) if len(statuses) > 1 else statuses[0]
    result = {"id": state["execution_id"], "status": status}
    if scenario == "wrong-execution":
        result["id"] += "-other"
    if scenario == "missing-execution":
        result["id"] = None
else:
    raise SystemExit("unexpected fake command")

path.write_text(json.dumps(state))
print(state["detail"], file=sys.stderr)
stage = "poll" if args[:4] == ["containerapp", "job", "execution", "show"] else args[2]
if scenario == stage + "-error":
    print(state["detail"])
    raise SystemExit(1)
if scenario == stage + "-malformed":
    print(state["detail"])
else:
    print(json.dumps(result))
'''


class ReleaseJobTests(unittest.TestCase):
    def setUp(self):
        self.directory = Path(self.enterContext(tempfile.TemporaryDirectory()))
        fake = self.directory / "az"
        fake.write_text(f"#!{sys.executable}\n" + FAKE_AZ)
        fake.chmod(0o700)
        self.state_path = self.directory / "state.json"
        self.template = {
            "containers": [
                {"name": "sidecar", "image": "example.invalid/sidecar:1",
                 "env": [{"name": "PUBLIC_SHA", "value": "unchanged"}]},
                {
                    "name": "release",
                    "image": "example.invalid/release:1",
                    "command": ["/bin/sh"],
                    "args": ["/work/release.sh"],
                    "resources": {"cpu": 1.0, "memory": "2Gi"},
                    "env": [
                        {"name": "EXAMPLE_VALUE", "value": DETAIL},
                        {"name": "EXAMPLE_TOKEN", "secretRef": "example-token"},
                        {"name": "PUBLIC_SHA", "secretRef": "previous-sha"},
                    ],
                    "volumeMounts": [{"volumeName": "workspace", "mountPath": "/work"}],
                },
            ],
            "initContainers": [{"name": "init", "image": "example.invalid/init:1"}],
            "volumes": [{"name": "workspace", "storageType": "EmptyDir"}],
        }
        self.state_path.write_text(json.dumps({
            "template": self.template,
            "execution_id": EXECUTION_ID,
            "statuses": ["Pending", "Running", "Succeeded"],
            "calls": [],
            "detail": DETAIL,
        }))
        self.enterContext(mock.patch.dict(os.environ, {
            "PATH": str(self.directory) + os.pathsep + os.environ.get("PATH", ""),
            "ACA_RELEASE_JOB": "example-job",
            "ACA_RESOURCE_GROUP": "example-group",
            "GITHUB_SHA": SHA,
        }))
        self.enterContext(mock.patch.object(release_job, "POLL_SECONDS", 0))

    def state(self):
        return json.loads(self.state_path.read_text())

    def configure(self, **changes):
        state = self.state()
        state.update(changes)
        self.state_path.write_text(json.dumps(state))

    def run_helper(self):
        stdout, stderr = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            code = release_job.main()
        output = stdout.getvalue() + stderr.getvalue()
        for value in (DETAIL, "example.invalid", "EXAMPLE_VALUE", "EXAMPLE_TOKEN", EXECUTION_ID, "example-job-once"):
            self.assertNotIn(value, output)
        return code, output

    def starts(self):
        return [args for args in self.state()["calls"] if args[:3] == ["containerapp", "job", "start"]]

    def test_exact_sha_and_entire_template_are_preserved(self):
        code, output = self.run_helper()
        self.assertEqual(code, 0)
        self.assertIn("status: Succeeded", output)
        state = self.state()
        expected = copy.deepcopy(self.template)
        expected["containers"][1]["env"][-1] = {"name": "PUBLIC_SHA", "value": SHA}
        self.assertEqual(state["submitted"], expected)
        self.assertEqual(state["template"], self.template)
        self.assertEqual(state["mode"], 0o600)
        self.assertEqual(state["directory_mode"], 0o700)
        self.assertFalse(Path(state["path"]).exists())
        self.assertEqual(len(self.starts()), 1)
        self.assertIn("--yaml", self.starts()[0])
        self.assertNotIn("--env-vars", self.starts()[0])
        self.assertEqual(len(state["calls"]), 5)
        for args in state["calls"]:
            self.assertEqual(args[args.index("--name") + 1], "example-job")
            self.assertEqual(args[args.index("--resource-group") + 1], "example-group")
            self.assertIn("--only-show-errors", args)
            self.assertEqual(args[args.index("--output") + 1], "json")
        self.assertEqual(state["calls"][0][state["calls"][0].index("--query") + 1], "properties.template")
        for args in state["calls"][2:]:
            self.assertEqual(args[:4], ["containerapp", "job", "execution", "show"])
            self.assertEqual(args[args.index("--job-execution-name") + 1], "example-job-once")

    def test_absent_public_sha_is_added_only_to_release_container(self):
        template = copy.deepcopy(self.template)
        template["containers"][1].pop("env")
        self.configure(template=template)
        os.environ["GITHUB_SHA"] = "A" * 64
        code, _ = self.run_helper()
        self.assertEqual(code, 0)
        expected = copy.deepcopy(template)
        expected["containers"][1]["env"] = [{"name": "PUBLIC_SHA", "value": "A" * 64}]
        self.assertEqual(self.state()["submitted"], expected)

    def test_unset_job_leaves_standard_path_available_without_azure_calls(self):
        os.environ["ACA_RELEASE_JOB"] = ""
        os.environ["GITHUB_SHA"] = ""
        code, output = self.run_helper()
        self.assertEqual(code, 0)
        self.assertIn("standard deployment", output)
        self.assertEqual(self.state()["calls"], [])

    def test_invalid_sha_does_not_start(self):
        os.environ["GITHUB_SHA"] = "main"
        code, output = self.run_helper()
        self.assertEqual(code, 1)
        self.assertIn("full GITHUB_SHA", output)
        self.assertEqual(self.state()["calls"], [])

    def test_missing_or_duplicate_release_container_does_not_start(self):
        for containers in ([], [self.template["containers"][1]] * 2):
            with self.subTest(containers=containers):
                self.configure(template={"containers": containers}, calls=[])
                self.assertEqual(self.run_helper()[0], 1)
                self.assertEqual(self.starts(), [])

    def test_duplicate_sha_does_not_start(self):
        template = copy.deepcopy(self.template)
        template["containers"][1]["env"].append({"name": "PUBLIC_SHA", "value": "old"})
        self.configure(template=template)
        self.assertEqual(self.run_helper()[0], 1)
        self.assertEqual(self.starts(), [])

    def test_terminal_failure_and_cancellation_never_restart(self):
        for status in ("Failed", "Stopped", "Degraded", "Canceled", "Cancelled"):
            with self.subTest(status=status):
                self.configure(statuses=[status], calls=[])
                code, output = self.run_helper()
                self.assertEqual(code, 1)
                self.assertIn("status: " + status, output)
                self.assertIn("Azure", output)
                self.assertEqual(len(self.starts()), 1)
                self.assertFalse(Path(self.state()["path"]).exists())

    def test_cli_errors_and_unparseable_responses_are_sanitized(self):
        for scenario in (
            "show-error", "show-malformed", "start-error", "start-malformed",
            "start-unidentified", "poll-error", "poll-malformed",
            "wrong-execution", "missing-execution",
        ):
            with self.subTest(scenario=scenario):
                self.configure(scenario=scenario, calls=[], statuses=["Running"])
                code, output = self.run_helper()
                self.assertEqual(code, 1)
                self.assertIn("Azure", output)
                self.assertEqual(len(self.starts()), 0 if scenario.startswith("show-") else 1)
                if scenario.startswith("start-"):
                    self.assertIn("before retrying", output)
                    self.assertEqual(len(self.state()["calls"]), 2)

    def test_untrusted_status_is_not_printed(self):
        for status in (DETAIL, None, {"detail": DETAIL}):
            with self.subTest(status=status):
                self.configure(statuses=[status], calls=[])
                code, output = self.run_helper()
                self.assertEqual(code, 1)
                self.assertIn("status is unavailable", output)
                self.assertEqual(len(self.starts()), 1)

    def test_wait_is_bounded_and_does_not_restart(self):
        clock = [0]
        self.configure(statuses=["Running"])
        with (
            mock.patch.object(release_job, "WAIT_SECONDS", 2),
            mock.patch.object(release_job, "POLL_SECONDS", 1),
            mock.patch.object(release_job.time, "monotonic", side_effect=lambda: clock[0]),
            mock.patch.object(release_job.time, "sleep", side_effect=lambda seconds: clock.__setitem__(0, clock[0] + seconds)),
        ):
            code, output = self.run_helper()
        self.assertEqual(code, 1)
        self.assertIn("TimedOut", output)
        self.assertEqual(clock[0], 2)
        self.assertEqual(len(self.starts()), 1)
        self.assertEqual(len(self.state()["calls"]), 4)

    def test_unconfirmed_start_is_not_repeated(self):
        run = subprocess.run

        def lose_response(command, **kwargs):
            result = run(command, **kwargs)
            if command[1:4] == ["containerapp", "job", "start"]:
                raise subprocess.TimeoutExpired(command, kwargs["timeout"], output=DETAIL, stderr=DETAIL)
            return result

        with mock.patch.object(release_job.subprocess, "run", side_effect=lose_response):
            code, output = self.run_helper()
        self.assertEqual(code, 1)
        self.assertIn("before retrying", output)
        self.assertEqual(len(self.starts()), 1)
        self.assertEqual(len(self.state()["calls"]), 2)
        self.assertFalse(Path(self.state()["path"]).exists())

    def test_monitoring_timeout_or_interruption_does_not_restart(self):
        run = subprocess.run
        for interrupted in (False, True):
            with self.subTest(interrupted=interrupted):
                self.configure(calls=[], statuses=["Running"])

                def stop_monitoring(command, **kwargs):
                    result = run(command, **kwargs)
                    if command[1:5] == ["containerapp", "job", "execution", "show"]:
                        if interrupted:
                            raise KeyboardInterrupt
                        raise subprocess.TimeoutExpired(command, kwargs["timeout"], output=DETAIL, stderr=DETAIL)
                    return result

                with mock.patch.object(release_job.subprocess, "run", side_effect=stop_monitoring):
                    code, output = self.run_helper()
                self.assertEqual(code, 1)
                self.assertIn("monitoring canceled" if interrupted else "Unable to observe", output)
                self.assertEqual(len(self.starts()), 1)
                self.assertEqual(len(self.state()["calls"]), 3)


if __name__ == "__main__":
    unittest.main()
