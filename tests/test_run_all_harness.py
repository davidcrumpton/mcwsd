"""The harness's own reporting: the two things that made a failure unreadable.

Both cases here come from the openwsd run on 2026-12-06, where the matrix
reported

    [FAIL] fixed/openwsd :: full-test (blank)  -- ✗ FULL TEST FAILED — 10/11 steps passed

and nothing else. Two independent defects produced that line:

* the client's per-request timeout was 60s while the daemon's destroy grace is
  90s, so a healthy but slow teardown was scored as a failure;
* the harness kept only the last line matching ✗/FAIL/Error, which is the tally,
  so the step that actually broke ("destroy") never reached the report and the
  full output was discarded.

These tests pin the fix for each: the timeout the harness hands its client, and
the one-liner it reports (plus the file it now keeps).
"""

import tempfile
import unittest
from pathlib import Path

from tests import run_all

# Destroy waits for an in-flight provision to unwind, bounded by
# --destroy-provision-grace, whose default is 90s (provisionRollbackBudget 60s
# plus a 30s margin; internal/backend/provision.go). The client timeout has to
# outlast that, or the client abandons a teardown the daemon still considers
# healthy.
DAEMON_DESTROY_GRACE_SECONDS = 90


class ClientTimeoutTests(unittest.TestCase):
    def test_client_timeout_outlasts_the_daemon_destroy_grace(self):
        env = run_all.env_for("python", "http://127.0.0.1:1", "wsd-token")
        timeout = int(env["MCWSD_TIMEOUT"])
        self.assertGreater(
            timeout,
            DAEMON_DESTROY_GRACE_SECONDS,
            "the client would give up on a destroy the daemon is still within "
            "its grace window for, and report a healthy teardown as a failure",
        )

    def test_client_timeout_matches_the_module_constant(self):
        env = run_all.env_for("python", "http://127.0.0.1:1", "wsd-token")
        self.assertEqual(int(env["MCWSD_TIMEOUT"]), run_all.CLIENT_TIMEOUT_SECONDS)

    def test_env_for_does_not_inherit_the_callers_mcwsd_environment(self):
        """A stage's client must see the harness's target, not the caller's."""
        import os
        from unittest import mock

        with mock.patch.dict(os.environ, {"MCWSD_TIMEOUT": "1", "MCWSD_TOKEN": "leak"}):
            env = run_all.env_for("python", "http://127.0.0.1:2", "wsd-real")
        self.assertEqual(env["MCWSD_TOKEN"], "wsd-real")
        self.assertEqual(int(env["MCWSD_TIMEOUT"]), run_all.CLIENT_TIMEOUT_SECONDS)


class FailureDetailTests(unittest.TestCase):
    # What the CLI prints on a failed full-test, in order. The tally comes last
    # and is the least useful line in the block.
    FAILED_OUTPUT = (
        "[Step 8/8] Destroying workspace...\n"
        "Response: Error destroying workspace: HTTPConnectionPool(host='127.0.0.1', "
        "port=19181): Read timed out. (read timeout=60)\n"
        "✗ destroy failed: Error destroying workspace: Read timed out.\n"
        "============================================================\n"
        "✗ FULL TEST FAILED — 10/11 steps passed\n"
        "  failed: destroy\n"
        "SUMMARY: 10/11 steps passed\n"
        "============================================================\n"
    )

    def test_reports_the_failed_step_not_the_tally(self):
        self.assertEqual(run_all.failure_detail(self.FAILED_OUTPUT), "failed: destroy")

    def test_falls_back_to_the_marker_line_when_no_failed_list_exists(self):
        out = "✗ prepare failed: boom\n✗ FULL TEST FAILED — 1/2 steps passed\n"
        self.assertEqual(run_all.failure_detail(out), "✗ FULL TEST FAILED — 1/2 steps passed")

    def test_empty_output_has_a_verdict_of_its_own(self):
        self.assertEqual(run_all.failure_detail(""), "no output")
        self.assertEqual(run_all.failure_detail("\n \n"), "no output")


class StageLogTests(unittest.TestCase):
    def test_log_name_is_filesystem_safe_and_keeps_the_label_readable(self):
        path = run_all.stage_log_path("/tmp/logs", "fixed", "openwsd", "full-test (blank)")
        self.assertEqual(Path(path).name, "fixed-openwsd-full-test-blank.log")

    def test_logging_disabled_returns_no_path(self):
        self.assertIsNone(run_all.stage_log_path("", "fixed", "openwsd", "full-test (blank)"))

    def test_written_log_carries_the_header_and_the_whole_output(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = run_all.stage_log_path(tmp, "fixed", "openwsd", "full-test (blank)")
            out = "line one\n✗ FULL TEST FAILED — 10/11 steps passed\n  failed: destroy\n"
            run_all.write_stage_log(
                path, cmd=["python", "cli.py", "full-test"], base_url="http://127.0.0.1:19181",
                rc=1, seconds=42.5, out=out,
            )
            body = Path(path).read_text()
        self.assertIn("# command: python cli.py full-test", body)
        self.assertIn("# exit: 1", body)
        self.assertIn("# duration: 42.5s", body)
        self.assertIn("failed: destroy", body)

    def test_written_log_never_contains_a_token(self):
        """The token rides in the subprocess env only; the file must stay clean."""
        secret = "wsd-0123456789abcdef0123456789abcdef"
        with tempfile.TemporaryDirectory() as tmp:
            path = run_all.stage_log_path(tmp, "fixed", "openwsd", "full-test (blank)")
            run_all.write_stage_log(
                path, cmd=["python", "cli.py", "full-test"],
                base_url="http://127.0.0.1:19181", rc=1, seconds=1.0, out="nothing here\n",
            )
            body = Path(path).read_text()
        self.assertNotIn(secret, body)
        self.assertNotIn("Bearer", body)

    def test_unwritable_log_path_does_not_raise(self):
        """A logging problem must never turn into a stage verdict."""
        run_all.write_stage_log(
            Path("/proc/definitely/not/writable/x.log"), cmd=["true"],
            base_url="(local)", rc=0, seconds=0.1, out="out\n",
        )


if __name__ == "__main__":
    unittest.main()
