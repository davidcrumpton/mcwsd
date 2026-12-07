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

import argparse
import contextlib
import io
import tempfile
import unittest
from pathlib import Path
from unittest import mock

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


class KeepWiringTests(unittest.TestCase):
    """--keep has to be honest in both directions: it must keep, and it must say
    how to undo what it kept.

    It used to be neither. The flag was parsed and then reported "kept ..." from
    a ``finally`` that ran *after* ``__exit__`` had already closed the tunnel
    and killed the daemon, and the client was never handed --keep at all, so the
    workspace was destroyed too. The one line an operator would trust said the
    opposite of what had happened.
    """

    @staticmethod
    def _recorder(calls, rc=0, out=""):
        def fake(cmd, **kw):
            calls.append(list(cmd))
            return rc, out
        return fake

    # -- the client ---------------------------------------------------------

    def test_stage_full_test_hands_keep_to_the_client(self):
        calls = []
        with mock.patch.object(run_all, "sh", self._recorder(calls, out="✓ FULL TEST PASSED")):
            run_all.stage_full_test(run_all.Report(), "home", "d1", "python",
                                    "http://127.0.0.1:1", "tok", keep=True)
        self.assertIn("--keep", calls[0])

    def test_stage_full_test_omits_keep_by_default(self):
        calls = []
        with mock.patch.object(run_all, "sh", self._recorder(calls, out="✓ FULL TEST PASSED")):
            run_all.stage_full_test(run_all.Report(), "home", "d1", "python",
                                    "http://127.0.0.1:1", "tok")
        self.assertNotIn("--keep", calls[0])

    def test_commit_stage_hands_keep_to_its_driver(self):
        seen = {}

        def fake(cmd, env=None, **kw):
            seen.update(env or {})
            return 0, "COMMIT_RESULT PASS https://example.invalid/pr/1"

        with mock.patch.object(run_all, "sh", fake):
            run_all.stage_commit_pr(run_all.Report(), "commit", "gh", "python",
                                    "http://127.0.0.1:1", "tok", "repo", keep=True)
        self.assertEqual(seen.get("COMMIT_KEEP"), "1")

    # -- the tunnel ---------------------------------------------------------

    def test_tunnel_closes_through_its_own_control_socket(self):
        calls = []
        tunnel = run_all.Tunnel("bbgamer", 18060, "127.0.0.1", 8060)
        tunnel._opened = True
        with mock.patch.object(run_all, "sh", self._recorder(calls)):
            tunnel.close()
        self.assertEqual(len(calls), 1)
        self.assertEqual(calls[0][:2], ["ssh", "-S"])
        self.assertIn(tunnel.ctl, calls[0])
        self.assertIn("-O", calls[0])
        self.assertIn("exit", calls[0])
        for cmd in calls:
            self.assertNotIn("pkill", cmd)

    def test_tunnel_never_closes_by_matching_a_pattern(self):
        """`pkill -f <spec>` also matches the shell that typed the spec."""
        calls = []
        tunnel = run_all.Tunnel("bbgamer", 18060, "127.0.0.1", 8060)
        with mock.patch.object(run_all, "sh", self._recorder(calls)):
            tunnel.open()
        for cmd in calls:
            self.assertNotIn("pkill", cmd)
        self.assertIn(f"ControlPath={tunnel.ctl}", calls[-1])

    def test_tunnel_exit_honours_keep_and_says_how_to_close(self):
        tunnel = run_all.Tunnel("bbgamer", 18060, "127.0.0.1", 8060, keep=True)
        tunnel._opened = True
        calls = []
        buf = io.StringIO()
        with mock.patch.object(run_all, "sh", self._recorder(calls)), \
                contextlib.redirect_stdout(buf):
            tunnel.__exit__(None, None, None)
        self.assertEqual(calls, [], "a kept tunnel must not be torn down")
        self.assertTrue(tunnel._opened)
        self.assertIn(f"ssh -S {tunnel.ctl} -O exit bbgamer", buf.getvalue())

    # -- the daemon ---------------------------------------------------------

    @staticmethod
    def _daemon(keep):
        with mock.patch.object(run_all, "reclaim_forward"), \
                mock.patch.object(run_all, "free_local_port", lambda port: port):
            return run_all.HomeDaemon(
                {"name": "home-strict-docker", "plugin": "plugins/docker.js",
                 "mode": "strict", "dport": 8061, "lport": 18061},
                "bbgamer", "/remote/repo", "tok", keep=keep,
            )

    def test_home_daemon_exit_keeps_the_daemon_and_the_tunnel(self):
        daemon = self._daemon(keep=True)
        daemon.stop = mock.Mock()
        daemon.tunnel.close = mock.Mock()
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            daemon.__exit__(None, None, None)
        daemon.stop.assert_not_called()
        daemon.tunnel.close.assert_not_called()
        out = buf.getvalue()
        self.assertIn(daemon.pidfile, out, "the kept daemon must be stoppable")
        self.assertIn(daemon.tunnel.ctl, out, "the kept tunnel must be closable")

    def test_home_daemon_exit_tears_down_by_default(self):
        daemon = self._daemon(keep=False)
        daemon.stop = mock.Mock()
        daemon.tunnel.close = mock.Mock()
        daemon.__exit__(None, None, None)
        daemon.stop.assert_called_once()
        daemon.tunnel.close.assert_called_once()

    def test_infra_error_cleans_up_unless_keep_was_asked_for(self):
        """__enter__ can raise before __exit__ runs; --keep still decides."""
        for keep in (False, True):
            with self.subTest(keep=keep):
                daemon = mock.MagicMock()
                daemon.name = "d1"
                daemon.__enter__.side_effect = run_all.InfraError("tunnel refused")
                args = argparse.Namespace(jump="bbgamer", remote_repo="/r", keep=keep,
                                          no_forge=True, forge="", deep=False, log_dir=None)
                buf = io.StringIO()
                with mock.patch.object(run_all, "HomeDaemon", return_value=daemon), \
                        mock.patch.object(run_all, "HOME_DAEMONS",
                                          [{"name": "d1", "dport": 8061}]), \
                        contextlib.redirect_stdout(buf):
                    run_all.run_home(run_all.Report(), args, "python")
                if keep:
                    daemon.stop.assert_not_called()
                else:
                    daemon.stop.assert_called_once()
                    daemon.tunnel.close.assert_called_once()
                    self.assertNotIn("kept", buf.getvalue(),
                                     "a daemon that was killed must not be reported as kept")


class StopGuardTests(unittest.TestCase):
    """The stop command must not kill a stranger.

    A pidfile can outlive the process it named, and pids are recycled, so
    `kill $(cat pidfile)` can land on an unrelated process. The guard checks the
    pid's command line for the plugin and port before signalling anything.
    """

    @staticmethod
    def _daemon():
        with mock.patch.object(run_all, "reclaim_forward"), \
                mock.patch.object(run_all, "free_local_port", lambda port: port):
            return run_all.HomeDaemon(
                {"name": "home-strict-docker", "plugin": "plugins/docker.js",
                 "mode": "strict", "dport": 8061, "lport": 18061},
                "bbgamer", "/remote/repo", "tok", keep=True,
            )

    def test_guard_checks_plugin_and_port_before_killing(self):
        cmd = self._daemon().stop_command()
        self.assertIn("ps -p \"$p\" -o args=", cmd)
        self.assertIn("mcwsd daemon --plugin plugins/docker.js", cmd)
        self.assertIn("--port 8061", cmd)
        # The kill must sit inside the verified branch, not before it.
        self.assertLess(cmd.index("ps -p"), cmd.index("kill $p"))
        self.assertIn("not killing it", cmd)

    def test_printed_command_is_exactly_what_stop_runs(self):
        """--keep hands the operator a line; it must not drift from the code."""
        daemon = self._daemon()
        sent = []
        buf = io.StringIO()
        with mock.patch.object(run_all, "ssh", lambda jump, cmd, **kw: sent.append(cmd) or (0, "")), \
                contextlib.redirect_stdout(buf):
            daemon.stop()
            daemon.__exit__(None, None, None)
        printed = [ln for ln in buf.getvalue().splitlines() if "stop it with:" in ln][0]
        printed = printed.split("stop it with:", 1)[1].strip().rstrip(")").strip()
        self.assertEqual(printed, f"ssh bbgamer '{sent[0]}'")

    def test_printed_command_has_no_quotes_that_would_break_the_wrapping(self):
        """It is pasted inside single quotes; a stray one would truncate it."""
        self.assertNotIn("'", self._daemon().stop_command())

    def test_pidfile_is_always_removed_even_when_nothing_is_killed(self):
        cmd = self._daemon().stop_command()
        self.assertTrue(cmd.rstrip().endswith("rm -f /tmp/mcwsd-home-strict-docker.pid"),
                        "a stale pidfile must not survive the guard refusing to kill")


if __name__ == "__main__":
    unittest.main()
