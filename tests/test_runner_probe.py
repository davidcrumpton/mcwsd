"""Contract tests for the live runner's daemon probe.

``probe_daemon`` is the runner's only contact with the daemon before it hands
over to the CLI, and it fails *closed*: a wrong probe stops the run before any
test executes and reports a cause that the operator will believe. That makes a
misdiagnosis expensive -- the reported cause is "your token is bad", so the
search goes to the config file and not to the probe.

The bug this module pins: ``wsd_token`` is the *admin* token, but the probe
asked a workspace route (``/workspaces/{id}/status``) about it. In ``strict``
mode the daemon refuses the admin token on workspace routes by design -- the
contract suite asserts exactly that as ``auth.strict-admin-rejected`` -- and a
synthetic id like ``ws-probe`` has no minted workspace token, so no credential
could match. A healthy strict daemon therefore answered 401 and the runner
called it a rejected token.

These tests drive the real probe against ``tests/support/fake_daemon`` in both
workspace-auth modes, so the mode the operator actually runs is covered.
"""

import unittest

from tests import run_live_full_test as runner
from tests.support.fake_daemon import DEFAULT_ADMIN_TOKEN, FakeDaemon


def environment(base_url, token=DEFAULT_ADMIN_TOKEN):
    """The subset of the resolved environment probe_daemon() reads."""
    return {"base_url": base_url, "token": token}


class DaemonProbeTests(unittest.TestCase):
    def test_strict_mode_accepts_the_admin_token(self):
        """Regression: a strict daemon must probe as healthy, not as 401."""
        with FakeDaemon(auth_mode="strict") as daemon:
            ok, message = runner.probe_daemon(environment(daemon.base_url))
        self.assertTrue(ok, message)
        self.assertIn("accepted", message)

    def test_scoped_mode_accepts_the_admin_token(self):
        """Scoped mode worked before the fix and must keep working."""
        with FakeDaemon(auth_mode="scoped") as daemon:
            ok, message = runner.probe_daemon(environment(daemon.base_url))
        self.assertTrue(ok, message)
        self.assertIn("accepted", message)

    def test_wrong_token_is_reported_as_rejected(self):
        """A genuinely bad token is still caught, and named as the cause."""
        with FakeDaemon(auth_mode="strict") as daemon:
            ok, message = runner.probe_daemon(
                environment(daemon.base_url, "not-the-admin-token")
            )
        self.assertFalse(ok)
        self.assertIn("401", message)
        self.assertIn("admin token was rejected", message)

    def test_missing_token_is_reported_as_missing(self):
        """No token is distinguished from a wrong token."""
        with FakeDaemon() as daemon:
            ok, message = runner.probe_daemon(environment(daemon.base_url, ""))
        self.assertFalse(ok)
        self.assertIn("no token", message)

    def test_probe_needs_no_workspace_to_exist(self):
        """The probe must not depend on a workspace id that cannot exist."""
        with FakeDaemon(auth_mode="strict") as daemon:
            ok, message = runner.probe_daemon(environment(daemon.base_url))
            paths = [request["path"] for request in daemon.requests]
        self.assertTrue(ok, message)
        self.assertTrue(paths, "the probe sent no request")
        for path in paths:
            self.assertFalse(
                path.startswith("/workspaces"),
                f"probe hit a workspace route ({path}); strict mode refuses the "
                f"admin token there",
            )

    def test_unreachable_daemon_is_reported(self):
        """Nothing listening is a reachability failure, not a token failure."""
        ok, message = runner.probe_daemon(
            {"base_url": "http://127.0.0.1:1", "token": DEFAULT_ADMIN_TOKEN}, timeout=2
        )
        self.assertFalse(ok)
        self.assertIn("not reachable", message)

    def test_missing_base_url_is_reported(self):
        ok, message = runner.probe_daemon({"base_url": "", "token": "x"})
        self.assertFalse(ok)
        self.assertIn("no base URL", message)

    def test_trailing_slash_on_the_base_url_is_tolerated(self):
        """Config values are hand-written; a trailing slash must not 404."""
        with FakeDaemon(auth_mode="strict") as daemon:
            ok, message = runner.probe_daemon(environment(daemon.base_url + "/"))
        self.assertTrue(ok, message)


CASES = {
    "DaemonProbeTests.test_strict_mode_accepts_the_admin_token": "runner.probe-strict",
    "DaemonProbeTests.test_scoped_mode_accepts_the_admin_token": "runner.probe-scoped",
    "DaemonProbeTests.test_wrong_token_is_reported_as_rejected": "runner.probe-bad-token",
    "DaemonProbeTests.test_missing_token_is_reported_as_missing": "runner.probe-no-token",
    "DaemonProbeTests.test_probe_needs_no_workspace_to_exist": "runner.probe-no-workspace",
    "DaemonProbeTests.test_unreachable_daemon_is_reported": "runner.probe-unreachable",
    "DaemonProbeTests.test_missing_base_url_is_reported": "runner.probe-no-base-url",
    "DaemonProbeTests.test_trailing_slash_on_the_base_url_is_tolerated": "runner.probe-trailing-slash",
}
