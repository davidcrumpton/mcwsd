"""Contract tests for the live full-test runner.

``tests/run_live_full_test.py`` is the glue between an LLMCF plugin config and
the two test entry points, so what it owns is a translation: resolved daemon
settings in, ``MCWSD_*`` environment and an argv out. Both halves fail
*silently* when they are wrong, which is why they are pinned here rather than
left to the live suites:

* The CLI takes ``full-test [repo_url] [ref]`` positionally. A ref emitted
  without a repo occupies the repo slot, and the daemon rejects ``"main"`` as a
  repository URL — the run fails at provisioning with a message that names
  neither the runner nor the ref.
* The runner strips every inherited ``MCWSD_*`` variable before starting a
  subprocess so a stale value cannot redirect a run at the wrong daemon. That
  filter is right, but it also discards a caller's ``MCWSD_LIVE_REPO`` unless
  the runner reads it first.

These tests therefore assert the argv and the exported environment, and never
contact a daemon: the CLI, function and live suites already own the behaviour
on the other side of the subprocess boundary.
"""

import contextlib
import io
import os
import sys
import types
import unittest
from unittest import mock

from tests import run_live_full_test as runner

REPO_URL = "https://git.crumpton.org/bear/shapes.git"


def stub_environment():
    """The shape load_environment() returns, without reading any config file."""
    return {
        "candidate": types.SimpleNamespace(label="wsd.test"),
        "base_url": "http://daemon.test:8080",
        "token": "config-token",
        "timeout": 180,
        "provision": 1800,
        "provenance": {},
        "config_path": "/dev/null",
        "global_path": None,
    }


class RunnerHarness(unittest.TestCase):
    """Runs main() with the daemon, the interpreter and the stages stubbed."""

    def run_runner(self, argv, environ=None):
        """Return (stdout, [(label, argv, env)]) for one main() invocation."""
        stages = []

        def fake_stage(label, command, env):
            stages.append((label, list(command), dict(env)))
            return True

        saved = {
            key: value
            for key, value in os.environ.items()
            if key.startswith("MCWSD_")
        }
        for key in saved:
            del os.environ[key]
        os.environ.update(environ or {})

        buffer = io.StringIO()
        try:
            with mock.patch.multiple(
                runner,
                stage=fake_stage,
                probe_daemon=lambda env, timeout=5: (True, "stubbed"),
                pick_python=lambda explicit="": sys.executable,
                load_environment=lambda instance_filter=None: stub_environment(),
            ), contextlib.redirect_stdout(buffer):
                code = runner.main(argv)
        finally:
            for key in [k for k in os.environ if k.startswith("MCWSD_")]:
                del os.environ[key]
            os.environ.update(saved)

        self.assertEqual(code, runner.EXIT_OK, buffer.getvalue())
        return buffer.getvalue(), stages

    def full_test_argv(self, argv, environ=None):
        """The CLI argv from the cli full-test stage, without interpreter/script."""
        _stdout, stages = self.run_runner(argv, environ)
        commands = [command for label, command, _env in stages if label == "cli full-test"]
        self.assertEqual(len(commands), 1, f"expected one cli full-test stage: {stages}")
        # [python, <cli script>, "full-test", ...positionals]
        self.assertEqual(commands[0][2], "full-test")
        return commands[0][3:]

    def full_test_env(self, argv, environ=None):
        _stdout, stages = self.run_runner(argv, environ)
        envs = [env for label, _command, env in stages if label == "cli full-test"]
        self.assertEqual(len(envs), 1, f"expected one cli full-test stage: {stages}")
        return envs[0]


class RepositorySelectionTests(RunnerHarness):
    def test_repo_from_the_environment_becomes_the_repo_url(self):
        """MCWSD_LIVE_REPO is honoured, not filtered away as a stale variable."""
        self.assertEqual(
            self.full_test_argv([], {"MCWSD_LIVE_REPO": REPO_URL}),
            [REPO_URL, "main"],
        )

    def test_flags_win_over_the_environment(self):
        """An explicit --repo/--ref pair is not overridden by the caller's shell."""
        self.assertEqual(
            self.full_test_argv(
                ["--repo", "https://example.test/other.git", "--ref", "dev"],
                {"MCWSD_LIVE_REPO": REPO_URL, "MCWSD_LIVE_REF": "from-env"},
            ),
            ["https://example.test/other.git", "dev"],
        )

    def test_ref_alone_does_not_land_in_the_repo_slot(self):
        """A ref with no repo must not be emitted: it would be read as the URL.

        The CLI's positionals are [repo_url] [ref], so `full-test main` asks the
        daemon to clone a repository called "main" and provisioning fails with
        'unsupported repository URL "main"'.
        """
        self.assertEqual(self.full_test_argv([], {}), [])
        self.assertEqual(self.full_test_argv([], {"MCWSD_LIVE_REF": "dev"}), [])

    def test_repo_and_ref_are_exported_for_the_live_suite(self):
        """tests/test_live.py reads the same variables the CLI was given."""
        env = self.full_test_env(["--repo", REPO_URL, "--ref", "dev"])
        self.assertEqual(env["MCWSD_LIVE_REPO"], REPO_URL)
        self.assertEqual(env["MCWSD_LIVE_REF"], "dev")

    def test_a_stale_daemon_variable_is_discarded(self):
        """The config decides the daemon; an inherited value must not redirect it."""
        env = self.full_test_env(
            [],
            {
                "MCWSD_BASE_URL": "http://stale.invalid:9999",
                "MCWSD_TOKEN": "stale-token",
            },
        )
        self.assertEqual(env["MCWSD_BASE_URL"], "http://daemon.test:8080")
        self.assertEqual(env["MCWSD_LIVE_BASE_URL"], "http://daemon.test:8080")
        self.assertEqual(env["MCWSD_TOKEN"], "config-token")


class StageEnvironmentTests(RunnerHarness):
    def test_the_offline_suite_does_not_export_live_variables(self):
        """'offline' must mean offline.

        tests/test_live.py opts in on MCWSD_LIVE_*, so exporting those into the
        offline stage provisions real workspaces under an offline label -- and
        makes --all run the live suite twice.
        """
        _stdout, stages = self.run_runner(["--offline", "--all"])
        offline = [env for label, _command, env in stages if label == "offline suite"]
        live = [env for label, _command, env in stages if label == "live suite"]
        self.assertEqual(len(offline), 1, stages)
        self.assertEqual(len(live), 1, stages)
        leaked = [key for key in offline[0] if key.startswith("MCWSD_LIVE_")]
        self.assertEqual(leaked, [], f"offline stage exported {leaked}")
        # The live stage still gets them: that is the whole point of the split.
        self.assertIn("MCWSD_LIVE_BASE_URL", live[0])


class PrintTests(RunnerHarness):
    def test_print_exports_the_resolved_repository(self):
        """--print is the documented way to export a run into a shell."""
        stdout, _stages = self.run_runner(["--print"], {"MCWSD_LIVE_REPO": REPO_URL})
        self.assertIn(f"export MCWSD_LIVE_REPO={REPO_URL}", stdout)
        self.assertIn("export MCWSD_LIVE_REF=main", stdout)

    def test_print_redacts_the_token_on_request(self):
        """--redact masks secrets, and only secrets."""
        stdout, _stages = self.run_runner(["--print", "--redact"], {})
        self.assertNotIn("config-token", stdout)
        self.assertIn("export MCWSD_LIVE_REF=main", stdout)


CASES = {
    "RepositorySelectionTests.test_repo_from_the_environment_becomes_the_repo_url": "runner.repo-env",
    "RepositorySelectionTests.test_flags_win_over_the_environment": "runner.flags-win",
    "RepositorySelectionTests.test_ref_alone_does_not_land_in_the_repo_slot": "runner.ref-without-repo",
    "RepositorySelectionTests.test_repo_and_ref_are_exported_for_the_live_suite": "runner.live-exports",
    "RepositorySelectionTests.test_a_stale_daemon_variable_is_discarded": "runner.stale-discarded",
    "StageEnvironmentTests.test_the_offline_suite_does_not_export_live_variables": "runner.offline-stays-offline",
    "PrintTests.test_print_exports_the_resolved_repository": "runner.print",
    "PrintTests.test_print_redacts_the_token_on_request": "runner.print-redact",
}

UNMAPPED = {"RunnerHarness"}
