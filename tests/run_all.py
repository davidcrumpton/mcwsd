#!/usr/bin/env python3
"""run_all.py -- one push-button run of the whole mcwsd test matrix.

Why this exists
---------------
The live testing used to be manual: start a daemon by hand on a host, export a
couple of variables, remember whether you wanted a forge URL or a blank
workspace, and repeat for each OS. This file is the single entry point that
does all of it in one command.

The shape of the problem (validated on the real hosts, 2026-12)
---------------------------------------------------------------
* The **client** is the Python in ``tools/openwebui/mcwsd`` plus ``tests/``. It
  needs ``requests`` and ``pydantic``, so it runs HERE on this Mac with the
  repo's ``venv/`` interpreter.
* The **daemons** run elsewhere: the "home directory" daemons run on the jump
  host ``bbgamer`` out of ``~/Workspace/mcwsd`` (podman/docker plugin, port
  8060+), and the "fixed" daemons run on the five OS VMs.
* This Mac can reach only ``bbgamer`` directly. So every remote daemon is
  reached through an ``ssh -L`` tunnel opened here and forwarded by bbgamer:

      Mac:localhost:<lport>  --ssh-->  bbgamer  -->  <daemon host>:<dport>

  For a home daemon the far end is ``127.0.0.1:<dport>`` on bbgamer; for a fixed
  VM it is ``<vm>:<dport>`` (bbgamer sits on the 192.168.122.0/24 VM network).

Tiers
-----
offline   ``venv/bin/python -m tests`` -- the fast, hermetic suite. No daemon.
home      start scoped (podman) and strict (docker) daemons on bbgamer, tunnel
          to each, and run the CLI ``full-test`` (and optionally ``tests.test_live``)
          against BOTH a blank workspace and a forge-repo workspace.
fixed     the five OS VMs: tunnel to each daemon and run ``full-test``. Only the
          daemons that are actually reachable are exercised; the rest SKIP with a
          reason instead of failing the run.
commit    commit+PR across forge families (GitHub, Forgejo, Gitea, GitLab), one
          daemon per forge (see COMMIT_TARGETS). By default it COLLECTS
          readiness -- reachability, ssh auth, and which API token is still
          missing -- and prints provisioning steps; pass --commit-live to
          actually push a branch and open a real PR/MR for each READY target.
          Runs in one client process so the strict-mode workspace token binds.

"With a forge URL" vs "without" is the blank-vs-repo axis of the home tier: a
blank workspace needs no forge at all, and the repo workspace clones a public
forgejo repository anonymously.

Exit codes
----------
    0  every stage that ran passed (skips allowed)
    1  at least one stage failed
    2  local configuration/preflight problem (no venv deps, bad flags)
    3  infrastructure problem (ssh to the jump host or a tunnel failed)
"""

from __future__ import annotations

import argparse
import base64
import json
import os
import re
import secrets
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
from urllib.parse import urlparse
from dataclasses import dataclass, field
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent
CLI_SCRIPT = REPO_ROOT / "tools" / "openwebui" / "mcwsd" / "test_mcwsd_cli.py"

# Client-side HTTP timeout for every daemon request a stage makes. It must stay
# comfortably ABOVE the daemon's destroy budget, because Destroy deliberately
# waits for an in-flight provision to unwind: --destroy-provision-grace defaults
# to 90s (provisionRollbackBudget 60s + a 30s margin, see
# internal/backend/provision.go). The client's own default is 60s, which is
# shorter than the grace it is waiting on, so a healthy but slow teardown on a
# loaded host was scored as a failure while the daemon was still inside its
# window -- exactly what happened on openwsd (2026-12-06): the CLI gave up with
# "Read timed out (read timeout=60)" and the step was marked failed, though a
# rerun on the same host destroyed the workspace in 11.5s. 180s leaves room for
# the grace plus the plugin's own teardown polls (openbsd-vmd polls up to 30s).
# The cost is that a genuinely hung daemon takes longer to surface; that is the
# right trade for a harness whose job is to report real defects, not timing.
CLIENT_TIMEOUT_SECONDS = 180

# Where each stage's full client output is kept. A stage's verdict is reported
# as one line (see failure_detail), and that line cannot distinguish a teardown
# timeout from a provisioning error -- the file can. Each run gets its own
# subdirectory so a second run never overwrites the evidence from the first,
# which is what makes "the matrix failed overnight" answerable after the fact.
DEFAULT_LOG_DIR = REPO_ROOT / "test-logs"

# The public forgejo repo used for the "with a forge URL" runs: bear/
# prime-finder-lite, migrated to the current Forgejo (forge.crumpton.org; the
# old docker-vm:3000 is retired). Public and readable anonymously, so a
# forgeless home daemon can clone it over https (verified: the workspace comes
# back with .git and prime_finder.c present). Deliberately separate from the
# commit-probe repo (bear/mcwsd-test-commit), which accumulates probe branches.
DEFAULT_FORGE = "https://forge.crumpton.org/bear/prime-finder-lite"
DEFAULT_REF = "main"

# The GitHub repo for the commit+PR test, as an HTTPS url ON PURPOSE: freebsd is
# the ONE daemon with --git-push-url-policy=convert, so provisioning from an
# https url exercises the https->ssh rewrite on push (the whole point -- see
# tests/COMMIT_PR_TESTING.md). The clone reads anonymously over https, so this repo
# MUST be public; push/PR then use freebsd's id_ed25519 + GITHUB_TOKEN (token
# needs pull-request write; see ISSUES.md). Do not change this to an ssh url.
DEFAULT_COMMIT_REPO = "https://github.com/davidcrumpton/mcwsd-test-commit.git"

# The daemon wired to GitHub (forge=github, ssh auth). Everything else in
# FIXED_VMS is forgejo/forgeless, so only this host can run commit-and-pr.
COMMIT_HOST = "freebsd"

# ---------------------------------------------------------------------------
# Commit/PR targets -- one per forge family. See tests/COMMIT_PR_TESTING.md.
#
# Both the provisioning *clone* and the *push* run host-side in the daemon
# process (internal/backend: provision.go cloneRepo, backend.go PushAndOpenMR),
# so a daemon launched on bbgamer uses bbgamer's own ~/.ssh keys and LAN
# reachability for the clone AND the push. bbgamer already has working
# read+write SSH keys on git.crumpton.org (gitea) and gitlab.crumpton.org
# (gitlab); the only per-forge secret still missing is the *API token* each
# forge needs to open the PR/MR -- all four forges require one even in ssh mode,
# because opening the PR is an API call, not a git operation.
#
# Forgejo is TOKEN-ONLY -- no SSH. Its push rides the API token over http
# (gitpush.GitAuthEnv -> http.extraHeader), so it needs no key. The REAL
# instance is docker-vm.crumpton.org:3000: the mcwsd token authenticates there,
# while forge.crumpton.org is a DIFFERENT server that rejects this token at its
# OAuth layer and does not even host the repo. Do not point this back at
# forge.crumpton.org.
#
# `where` selects how a target is exercised:
#   "vm"   -> an already-wired FIXED_VMS daemon (its token/keys live on the VM)
#   "home" -> a throwaway forge daemon launched on the jump host with
#             `extra_args`, sourcing FORGE_ENV_FILE so the token reaches the
#             daemon's environment. A target whose token is absent is reported
#             as NEEDS (with the exact line to add), never as a failure.
#
# FORGE_ENV_FILE is a mode-600 shell file on the jump host the operator
# populates once, e.g.:
#   MCWSD_FORGEJO_TOKEN=...
#   MCWSD_GITEA_TOKEN=...
#   MCWSD_GITLAB_TOKEN=...
FORGE_ENV_FILE = "~/.config/mcwsd/forge.env"

COMMIT_TARGETS = [
    {
        # freebsd is the ONE daemon with --git-push-url-policy=convert. It is fed
        # the HTTPS url on purpose: the ssh-mode push then rewrites it to
        # git@github.com:... (the convert path), while the clone reads over https
        # anonymously -- so this repo MUST be public for the clone to succeed.
        # Keeping it https here is what guarantees the convert function is always
        # exercised. Do not "fix" this to an ssh url; that would stop testing convert.
        "forge": "github", "name": "github/freebsd", "where": "vm", "host": COMMIT_HOST,
        "repo": DEFAULT_COMMIT_REPO,
        "project_path": "davidcrumpton/mcwsd-test-commit",
        "auth_mode": "ssh", "api_base": "https://api.github.com",
        "url_rewrite": "https→ssh (convert)",
        "token_env": "MCWSD_GITHUB_TOKEN",   # already present on freebsd
        "extra_args": [],
    },
    {
        # Forgejo at forge.crumpton.org. The OLD docker-vm.crumpton.org:3000 is
        # being decommissioned -- do not point here. This forge is HTTPS, so the
        # token rides as an http.extraHeader over TLS (gitpush.GitAuthEnv) and the
        # cleartext-http guard is not in play. Token-only -- no SSH: the public
        # repo is cloned anonymously over https, the push rides the token, and the
        # PR is opened via the REST API. The repo already carries an mcwsd-patch-1
        # branch + pull/1 -- it is the commit+PR playground.
        "forge": "forgejo", "name": "forgejo/forge.crumpton.org",
        "where": "home", "plugin": "plugins/podman.js", "mode": "scoped",
        "dport": 8070, "lport": 18070,
        "repo": "https://forge.crumpton.org/bear/mcwsd-test-commit.git",
        "project_path": "bear/mcwsd-test-commit",
        "auth_mode": "token", "api_base": "https://forge.crumpton.org/api/v1",
        "token_env": "MCWSD_FORGEJO_TOKEN",
        "extra_args": ["--forge-type=forgejo", "--git-auth-mode=token",
                       "--forgejo-api-base=https://forge.crumpton.org/api/v1",
                       "--forgejo-project-path=bear/mcwsd-test-commit"],
    },
    {
        "forge": "gitea", "name": "gitea/git.crumpton.org",
        "where": "home", "plugin": "plugins/podman.js", "mode": "scoped",
        "dport": 8071, "lport": 18071,
        "repo": "git@git.crumpton.org:bear/shapes.git",
        "project_path": "bear/shapes",
        "auth_mode": "ssh", "api_base": "https://git.crumpton.org/api/v1",
        "token_env": "MCWSD_GITEA_TOKEN",
        "extra_args": ["--forge-type=gitea", "--git-auth-mode=ssh",
                       "--gitea-api-base=https://git.crumpton.org/api/v1",
                       "--gitea-project-path=bear/shapes"],
    },
    {
        "forge": "gitlab", "name": "gitlab/gitlab.crumpton.org",
        "where": "home", "plugin": "plugins/podman.js", "mode": "scoped",
        "dport": 8072, "lport": 18072,
        "repo": "git@gitlab.crumpton.org:crumptonorg/node.git",
        "project_path": "crumptonorg/node",
        "auth_mode": "ssh", "api_base": "https://gitlab.crumpton.org/api/v4",
        "token_env": "MCWSD_GITLAB_TOKEN",
        "extra_args": ["--forge-type=gitlab", "--git-auth-mode=ssh",
                       "--gitlab-api-base=https://gitlab.crumpton.org/api/v4",
                       "--gitlab-project-path=crumptonorg/node"],
    },
]

# Where the home-dir daemons live on the jump host, and the binary to launch.
DEFAULT_JUMP = "bbgamer"
DEFAULT_REMOTE_REPO = "~/Workspace/mcwsd"

# The two home-dir daemons: one per auth mode. Ports are the documented 8060
# base; the tunnel local ports are chosen just above them so the two never
# collide and are easy to read in `ps`.
HOME_DAEMONS = [
    {"name": "home-scoped-podman", "plugin": "plugins/podman.js", "mode": "scoped", "dport": 8060, "lport": 18060},
    {"name": "home-strict-docker", "plugin": "plugins/docker.js", "mode": "strict", "dport": 8061, "lport": 18061},
]

# The fixed VMs. `dport` is the port the daemon listens on (observed from the
# running process / listening socket). `token_cmd` is a shell command run on the
# VM (through the escalator) that prints the admin token; an empty one means the
# token is not in a readable config and the host is reported SKIP rather than
# guessed at. `esc` reads config and restarts the service. This table is the one
# place to teach the harness a new host.
FIXED_VMS = [
    # name,     ssh host,   dport, esc,    token_cmd (run on the VM, prints the token)
    # netbsd's /etc/rc.d/mcwsd passes no --port, so the daemon uses its own
    # default (8080). It is NOT 8060: that is the *home* daemon convention on
    # bbgamer, and a hand-started console daemon with `--port 8060` was the only
    # thing that ever listened there. Observed 2026-12-05 on a fresh start.
    ("netbsd",  "netbsd",   8080,  "sudo", "cat /etc/mcwsd.token"),
    # openwsd binds 0.0.0.0:8080 and keeps its admin token in an OpenBSD login
    # class, /etc/login.conf.d/mcwsd (`setenv=MCWSD_TOKEN=...`), which rc.subr's
    # `daemon -u _wsd` applies to the process environment -- that is where
    # `auth_token_set=true` comes from. It is not in rc.conf.local.
    ("openwsd", "openwsd",  8080,  "doas",
     "sed -n 's/.*setenv=MCWSD_TOKEN=\\([^:]*\\).*/\\1/p' /etc/login.conf.d/mcwsd"),
    ("illumos", "illumos",  9080,  "sudo", "sed -n 's/^MCWSD_TOKEN=//p' /etc/mcwsd/env"),
    # vnetbsd runs freebsd-jail on the port its rc.d default names
    # (`mcwsd_port:=9080`), not 8060. Verified on the listening socket
    # 2026-12-05: 8060 refused, 9080 answered. Its admin token is the
    # `mcwsd_token` rc.conf variable (rc.d exports it as MCWSD_TOKEN); it is
    # not in /usr/local/etc/wsd/env, which only carries the forge tokens.
    ("vnetbsd", "vnetbsd",  9080,  "doas",
     "sed -n 's/^mcwsd_token=\"\\(.*\\)\"/\\1/p' /etc/rc.conf"),
    ("freebsd", "freebsd",  9080,  "sudo", "sed -n 's/.*MCWSD_TOKEN=//p' /etc/wsd/env"),
]

EXIT_OK, EXIT_FAILED, EXIT_CONFIG, EXIT_INFRA = 0, 1, 2, 3

PASS, FAIL, SKIP = "PASS", "FAIL", "SKIP"


# ---------------------------------------------------------------------------
# Small process helpers
# ---------------------------------------------------------------------------


def sh(cmd, *, timeout=120, env=None, cwd=None, check=False):
    """Run a local command, returning (returncode, combined output)."""
    try:
        proc = subprocess.run(
            cmd,
            capture_output=True,
            text=True,
            timeout=timeout,
            env=env,
            cwd=cwd,
        )
    except subprocess.TimeoutExpired:
        return 124, f"timed out after {timeout}s: {' '.join(cmd)}"
    except OSError as exc:
        return 127, f"could not run {' '.join(cmd)}: {exc}"
    out = (proc.stdout or "") + (proc.stderr or "")
    if check and proc.returncode != 0:
        raise RuntimeError(f"command failed ({proc.returncode}): {' '.join(cmd)}\n{out}")
    return proc.returncode, out


def ssh(jump, remote_cmd, *, timeout=60):
    """Run a shell command on the jump host, returning (rc, output)."""
    return sh(
        [
            "ssh",
            "-x",  # no X11 forwarding (avoids "X11 forwarding request failed" noise)
            "-o", "BatchMode=yes",
            "-o", "ConnectTimeout=10",
            "-o", "StrictHostKeyChecking=accept-new",
            jump,
            remote_cmd,
        ],
        timeout=timeout,
    )


def free_local_port(preferred):
    """Return `preferred` if bindable, else an ephemeral free port."""
    for port in (preferred, 0):
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
            sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            try:
                sock.bind(("127.0.0.1", port))
            except OSError:
                continue
            return sock.getsockname()[1]
    raise RuntimeError("no free local port")  # pragma: no cover


def pick_python(explicit=""):
    """An interpreter that can import requests and pydantic (the client deps)."""
    candidates = []
    if explicit:
        candidates.append(explicit)
    if os.environ.get("MCWSD_PYTHON"):
        candidates.append(os.environ["MCWSD_PYTHON"])
    for venv in (REPO_ROOT / "venv" / "bin" / "python", REPO_ROOT / ".venv" / "bin" / "python"):
        if venv.exists():
            candidates.append(str(venv))
    candidates.append(sys.executable)
    candidates = list(dict.fromkeys(candidates))

    tried = []
    for python in candidates:
        try:
            rc, _ = sh([python, "-c", "import requests, pydantic"], timeout=30)
        except OSError as exc:  # pragma: no cover
            tried.append(f"{python} ({exc})")
            continue
        if rc == 0:
            return python
        tried.append(python)
    detail = "\n".join(f"       tried {t}" for t in tried)
    raise PreflightError(
        "no interpreter could import requests and pydantic (the mcwsd client deps).\n"
        f"{detail}\n"
        "       Create the venv: python3 -m venv venv && venv/bin/pip install -r "
        "tools/openwebui/mcwsd/requirements.txt"
    )


# ---------------------------------------------------------------------------
# Result collection
# ---------------------------------------------------------------------------


@dataclass
class Result:
    tier: str
    target: str
    stage: str
    status: str
    detail: str = ""
    seconds: float = 0.0
    # Path to this stage's full output, so a failure recorded in the JSON can
    # be traced back to the evidence rather than only to its one-line verdict.
    log: str = ""


@dataclass
class Report:
    results: list = field(default_factory=list)

    def add(self, tier, target, stage, status, detail="", seconds=0.0, log=""):
        self.results.append(Result(tier, target, stage, status, detail, seconds, log))
        icon = {PASS: "PASS", FAIL: "FAIL", SKIP: "skip"}[status]
        line = f"  [{icon}] {tier}/{target} :: {stage}"
        if detail and status != PASS:
            line += f"  -- {detail}"
        print(line, flush=True)

    def failed(self):
        return [r for r in self.results if r.status == FAIL]

    def summary(self):
        print("\n" + "=" * 68)
        by = {PASS: 0, FAIL: 0, SKIP: 0}
        for r in self.results:
            by[r.status] += 1
        print(f"  {by[PASS]} passed, {by[FAIL]} failed, {by[SKIP]} skipped "
              f"({len(self.results)} stages)")
        for r in self.failed():
            print(f"    FAIL {r.tier}/{r.target} :: {r.stage}  {r.detail}".rstrip())
            if r.log:
                print(f"         full output: {r.log}")
        print("=" * 68)
        return EXIT_OK if not self.failed() else EXIT_FAILED


class PreflightError(Exception):
    """The local side is not ready to run (missing deps, bad flags)."""


class InfraError(Exception):
    """The jump host or a tunnel could not be established."""


# ---------------------------------------------------------------------------
# Tunnels
# ---------------------------------------------------------------------------


def ctl_path(lport):
    """Control socket for the forward on `lport`. One forward, one socket."""
    return f"/tmp/mcwsd-ctl-{lport}"


def reclaim_forward(jump, lport):
    """Close a forward we own on `lport`, if one is still there.

    Used both to make room for a new forward and to leave one behind on
    --keep. ``-O exit`` talks to the master through its own socket, so it
    cannot reach a process that is not ours. A missing socket is the normal
    case and is not an error.
    """
    sh(["ssh", "-S", ctl_path(lport), "-O", "exit", jump], timeout=10)
    try:
        os.unlink(ctl_path(lport))
    except OSError:
        pass


class Tunnel:
    """An `ssh -L` forward through the jump host, torn down on exit.

    The far end is whatever the *jump host* can reach: ``127.0.0.1:<dport>`` for
    a home daemon, ``<vm>:<dport>`` for a fixed VM.

    The forward is held by an ssh master with its own control socket, so it is
    closed by naming *that socket* -- ``ssh -S <socket> -O exit`` -- and never
    by matching a pattern against every process on the box. ``pkill -f <spec>``
    is the wrong tool here twice over: the spec also appears in the command line
    of whatever shell typed it, so it kills the caller, and it cannot tell this
    forward from an identical one someone else opened.
    """

    def __init__(self, jump, lport, remote_host, dport, *, keep=False):
        self.jump = jump
        self.lport = lport
        self.remote_host = remote_host
        self.dport = dport
        self.keep = keep
        self._opened = False

    @property
    def url(self):
        return f"http://127.0.0.1:{self.lport}"

    @property
    def ctl(self):
        """Our control socket. Short: a unix socket path is capped near 104 bytes."""
        return ctl_path(self.lport)

    def open(self):
        # Reclaim our own socket from a crashed or --keep'd prior run, so the
        # forward we are about to make cannot collide with a dead one.
        reclaim_forward(self.jump, self.lport)
        rc, out = sh(
            [
                "ssh", "-f", "-N",
                "-o", "BatchMode=yes",
                "-o", "ExitOnForwardFailure=yes",
                "-o", "ConnectTimeout=10",
                "-o", "ControlMaster=yes",
                "-o", f"ControlPath={self.ctl}",
                "-L", f"127.0.0.1:{self.lport}:{self.remote_host}:{self.dport}",
                self.jump,
            ],
            timeout=30,
        )
        if rc != 0:
            raise InfraError(f"could not open tunnel {self.url} -> {self.remote_host}:{self.dport}: {out.strip()}")
        self._opened = True
        return self

    def close(self):
        if self._opened:
            reclaim_forward(self.jump, self.lport)
            self._opened = False

    def __enter__(self):
        return self.open()

    def __exit__(self, *exc):
        if self.keep:
            print(f"  (kept tunnel {self.url} -> {self.remote_host}:{self.dport})", flush=True)
            print(f"  (close it with: ssh -S {self.ctl} -O exit {self.jump})", flush=True)
            return False
        self.close()
        return False


def wait_ready(url, token, *, timeout=40):
    """Poll the admin route until the daemon answers, or give up."""
    deadline = time.time() + timeout
    last = "no response"
    while time.time() < deadline:
        try:
            req = urllib.request.Request(url.rstrip("/") + "/admin/leftovers", method="GET")
            if token:
                req.add_header("Authorization", f"Bearer {token}")
            with urllib.request.urlopen(req, timeout=4) as resp:
                if resp.status == 200:
                    return True, f"{resp.status} from /admin/leftovers"
                last = f"HTTP {resp.status}"
        except urllib.error.HTTPError as exc:
            last = f"HTTP {exc.code}"
            if exc.code in (401, 403):
                # Something is listening; the token is simply wrong. That is a
                # real answer, not a "not ready yet" -- surface it now.
                return False, f"daemon up but rejected the admin token ({exc.code})"
        except (urllib.error.URLError, OSError) as exc:
            last = str(getattr(exc, "reason", exc))
        time.sleep(1)
    return False, f"daemon did not become ready in {timeout}s ({last})"


# ---------------------------------------------------------------------------
# Daemons
# ---------------------------------------------------------------------------


class HomeDaemon:
    """A daemon launched out of the repo on the jump host, reached by tunnel."""

    def __init__(self, spec, jump, remote_repo, token, *, keep=False):
        self.spec = spec
        self.jump = jump
        self.remote_repo = remote_repo
        self.token = token
        self.name = spec["name"]
        self.keep = keep
        # Target names carry a forge/host slash (e.g. "forgejo/docker-vm"); a raw
        # slash would turn the pid/log path into a nonexistent subdirectory.
        safe = self.name.replace("/", "-")
        self.pidfile = f"/tmp/mcwsd-{safe}.pid"
        self.logfile = f"/tmp/mcwsd-{safe}.log"
        # A forward kept by an earlier --keep run still holds the port, and
        # free_local_port would quietly hand us an ephemeral one instead. Drop
        # ours first so the port we pick is the port in the table.
        reclaim_forward(jump, spec["lport"])
        self.lport = free_local_port(spec["lport"])
        self.tunnel = Tunnel(jump, self.lport, "127.0.0.1", spec["dport"], keep=keep)

    def start(self):
        # Idempotent: stop a stale instance from a previous run first.
        self.stop()
        extra = " ".join(self.spec.get("extra_args", []))
        env_file = self.spec.get("env_file", "")
        # Source the operator's forge token file into the daemon env so a forge
        # daemon can pass startup validation (it needs its token to even start).
        source = f"set -a; . {env_file} 2>/dev/null; set +a; " if env_file else ""
        launch = (
            f"cd {self.remote_repo} || exit 1; "
            f"{source}"
            f"export MCWSD_TOKEN={self.token}; "
            f"nohup mcwsd daemon --plugin {self.spec['plugin']} "
            f"--workspace-auth-mode={self.spec['mode']} --port {self.spec['dport']} {extra} "
            f"</dev/null >{self.logfile} 2>&1 & "
            f"echo $! > {self.pidfile}"
        )
        rc, out = ssh(self.jump, launch)
        if rc != 0:
            raise InfraError(f"could not launch {self.name} on {self.jump}: {out.strip()}")

    def stop_command(self):
        """Shell that stops this daemon -- but only if the pid is still its own.

        The pidfile can outlive the process it named, and the kernel recycles
        pids, so a bare ``kill $(cat pidfile)`` can land on an unrelated
        process. This checks the pid's command line for both the plugin and the
        port it was launched with before signalling anything.

        One definition, used by stop() *and* by the line printed for --keep, so
        what an operator pastes is exactly what the harness would have run.
        If the check cannot be made (no ps, no args) nothing is killed: the
        failure direction is a daemon left running, not a stray kill.
        """
        return (
            f'p=$(cat {self.pidfile} 2>/dev/null); '
            f'if [ -n "$p" ]; then '
            f'args=$(ps -p "$p" -o args= 2>/dev/null); '
            f'if echo "$args" | grep -qF -- "mcwsd daemon --plugin {self.spec["plugin"]}" '
            f'&& echo "$args" | grep -qF -- "--port {self.spec["dport"]}"; then '
            f'kill $p 2>/dev/null; sleep 1; kill -9 $p 2>/dev/null; '
            f'else echo "pid $p is no longer {self.name}; not killing it"; fi; '
            f'fi; rm -f {self.pidfile}'
        )

    def stop(self):
        ssh(self.jump, self.stop_command(), timeout=20)

    def log_tail(self, lines=25):
        _, out = ssh(self.jump, f"tail -n {lines} {self.logfile} 2>/dev/null")
        return out.strip()

    def __enter__(self):
        self.start()
        self.tunnel.open()
        return self

    def __exit__(self, *exc):
        if self.keep:
            print(f"  (kept {self.name} on {self.jump}:{self.spec['dport']} -> {self.tunnel.url})", flush=True)
            print(f"  (stop it with: ssh {self.jump} '{self.stop_command()}')", flush=True)
            print(f"  (close the tunnel with: ssh -S {self.tunnel.ctl} -O exit {self.jump})", flush=True)
            return False
        self.tunnel.close()
        self.stop()
        return False


# ---------------------------------------------------------------------------
# Stages
# ---------------------------------------------------------------------------


def env_for(python, base_url, token, *, repo="", ref="", provision_timeout=1800):
    """A clean environment for a client subprocess (no inherited MCWSD_*)."""
    env = {k: v for k, v in os.environ.items() if not k.startswith("MCWSD_")}
    env["PYTHONUNBUFFERED"] = "1"
    env["MCWSD_BASE_URL"] = base_url
    env["MCWSD_LIVE_BASE_URL"] = base_url
    env["MCWSD_TOKEN"] = token
    env["MCWSD_LIVE_TOKEN"] = token
    # Per-request HTTP timeout. Without this the client falls back to its own
    # 60s default, which is shorter than the daemon's 90s destroy grace -- see
    # CLIENT_TIMEOUT_SECONDS. This is the knob that decides whether a slow
    # teardown is reported as a defect or as the success it is.
    env["MCWSD_TIMEOUT"] = str(CLIENT_TIMEOUT_SECONDS)
    env["MCWSD_PROVISION_TIMEOUT"] = str(provision_timeout)
    env["MCWSD_LIVE_TIMEOUT"] = str(provision_timeout)
    if repo:
        env["MCWSD_LIVE_REPO"] = repo
        env["MCWSD_LIVE_REF"] = ref or DEFAULT_REF
    return env


def failure_detail(out):
    """The most informative one-liner from a failed stage's output.

    The CLI's _summarise prints "  failed: <step>, <step>", which names the
    steps that actually broke. That line matches none of the ✗/FAIL/Error
    markers the old filter looked for, so it was dropped and a run that failed
    at destroy was reported as the bare tally "10/11 steps passed" -- the one
    fact that does not help. Prefer it, then the ✗ marker lines, then the tail.
    """
    lines = [ln.strip() for ln in out.splitlines() if ln.strip()]
    for line in reversed(lines):
        if line.startswith("failed:"):
            return line
    for line in reversed(lines):
        if "✗" in line or "FAIL" in line or "Error" in line:
            return line
    return lines[-1] if lines else "no output"


def stage_log_path(log_dir, tier, target, label):
    """Where one stage's full output goes, or None when logging is disabled."""
    if not log_dir:
        return None
    name = re.sub(r"[^A-Za-z0-9_.-]+", "-", f"{tier}-{target}-{label}").strip("-")
    return Path(log_dir) / f"{name}.log"


def write_stage_log(path, *, cmd, base_url, rc, seconds, out):
    """Keep a stage's full output so a failure stays diagnosable afterwards.

    The token is deliberately not recorded: it lives only in the subprocess
    environment, and the header carries what an operator needs -- the command,
    the target, the exit code and the duration -- without it.
    """
    if path is None:
        return
    try:
        path.parent.mkdir(parents=True, exist_ok=True)
        header = (
            f"# command: {' '.join(str(part) for part in cmd)}\n"
            f"# base_url: {base_url}\n"
            f"# exit: {rc}\n"
            f"# duration: {seconds:.1f}s\n"
            f"{'-' * 68}\n"
        )
        path.write_text(header + out, encoding="utf-8")
    except OSError as exc:  # never let a logging problem change a verdict
        print(f"    (could not write stage log {path}: {exc})", flush=True)


def stage_offline(report, python, *, log_dir=None):
    print("\n### tier: offline (python -m tests)")
    t0 = time.time()
    cmd = [python, "-m", "tests"]
    rc, out = sh(cmd, cwd=str(REPO_ROOT), timeout=600)
    took = time.time() - t0
    log = stage_log_path(log_dir, "offline", "suite", "python -m tests")
    write_stage_log(log, cmd=cmd, base_url="(local)", rc=rc, seconds=took, out=out)
    tail = out.strip().splitlines()[-1] if out.strip() else ""
    report.add("offline", "suite", "python -m tests", PASS if rc == 0 else FAIL,
               "" if rc == 0 else tail, took, log=str(log or ""))


def stage_full_test(report, tier, target, python, base_url, token, *, repo="", ref="",
                    keep=False, log_dir=None):
    label = "full-test (forge)" if repo else "full-test (blank)"
    t0 = time.time()
    cmd = [python, str(CLI_SCRIPT), "full-test"]
    if repo:
        cmd += [repo, ref or DEFAULT_REF]
    if keep:
        cmd.append("--keep")
    rc, out = sh(cmd, env=env_for(python, base_url, token, repo=repo, ref=ref),
                 cwd=str(REPO_ROOT), timeout=1800)
    took = time.time() - t0
    log = stage_log_path(log_dir, tier, target, label)
    write_stage_log(log, cmd=cmd, base_url=base_url, rc=rc, seconds=took, out=out)
    passed = rc == 0 and "FULL TEST PASSED" in out
    detail = "" if passed else failure_detail(out)
    if not passed and log is not None:
        print(f"    full output: {log}", flush=True)
    report.add(tier, target, label, PASS if passed else FAIL, detail, took,
               log=str(log or ""))


def stage_live_suite(report, tier, target, python, base_url, token, *, repo="", ref="",
                     log_dir=None):
    label = "tests.test_live (forge)" if repo else "tests.test_live (blank)"
    t0 = time.time()
    cmd = [python, "-m", "unittest", "tests.test_live", "-v"]
    rc, out = sh(cmd, env=env_for(python, base_url, token, repo=repo, ref=ref),
                 cwd=str(REPO_ROOT), timeout=1800)
    took = time.time() - t0
    log = stage_log_path(log_dir, tier, target, label)
    write_stage_log(log, cmd=cmd, base_url=base_url, rc=rc, seconds=took, out=out)
    if "skipped" in out and rc == 0 and "ok" not in out.split("\n")[-2:]:
        # setUpModule skipped: something is not right, report it plainly.
        report.add(tier, target, label, SKIP, "module skipped (see output)", took,
                   log=str(log or ""))
        return
    ok = rc == 0
    tail = out.strip().splitlines()[-1] if out.strip() else ""
    report.add(tier, target, label, PASS if ok else FAIL, "" if ok else tail, took,
               log=str(log or ""))


# ---------------------------------------------------------------------------
# Tiers
# ---------------------------------------------------------------------------


def run_offline(report, args, python):
    stage_offline(report, python, log_dir=args.log_dir)


def run_home(report, args, python):
    print("\n### tier: home (bbgamer daemons, via ssh tunnel)")
    repos = [""] if args.no_forge else ["", args.forge]

    for spec in HOME_DAEMONS:
        token = "wsd-" + secrets.token_hex(16)
        daemon = HomeDaemon(spec, args.jump, args.remote_repo, token, keep=args.keep)
        try:
            with daemon:
                ok, msg = wait_ready(daemon.tunnel.url, token)
                if not ok:
                    report.add("home", daemon.name, "daemon ready", FAIL, msg)
                    tail = daemon.log_tail()
                    if tail:
                        print("    --- daemon log tail ---")
                        for ln in tail.splitlines()[-12:]:
                            print("    " + ln)
                    continue
                report.add("home", daemon.name, "daemon ready", PASS, msg)
                for repo in repos:
                    stage_full_test(report, "home", daemon.name, python,
                                    daemon.tunnel.url, token, repo=repo,
                                    keep=args.keep, log_dir=args.log_dir)
                    if args.deep:
                        stage_live_suite(report, "home", daemon.name, python,
                                         daemon.tunnel.url, token, repo=repo,
                                         log_dir=args.log_dir)
        except InfraError as exc:
            # __enter__ may have raised after start() but before the tunnel came
            # up, in which case __exit__ never ran; make sure nothing is left --
            # unless --keep asked for exactly that, in which case the daemon is
            # the only thing worth looking at.
            if not args.keep:
                daemon.stop()
                daemon.tunnel.close()
            report.add("home", daemon.name, "infra", FAIL, str(exc))


def read_vm_token(jump, host, esc, token_cmd, *, timeout=30):
    """Read a VM's admin token by running `token_cmd` there through the escalator.

    The command is shipped base64-encoded so nested ssh -> escalator -> shell
    quoting on five different shells (ksh, sh, zsh, bash) cannot mangle it.
    """
    if not token_cmd:
        return ""
    encoded = base64.b64encode(token_cmd.encode()).decode()
    # OpenBSD has no base64(1); it carries the same decoder in openssl(1). Try
    # the portable name first so a failure there falls through to openssl
    # instead of silently feeding `sh` an empty script.
    remote = (
        f"ssh -o BatchMode=yes -o ConnectTimeout=6 -o StrictHostKeyChecking=accept-new {host} "
        f"\"{esc} -n sh -c 'echo {encoded} | {{ base64 -d 2>/dev/null || openssl base64 -d -A; }} | sh'\""
    )
    rc, out = ssh(jump, remote, timeout=timeout)
    if rc != 0:
        return ""
    first = out.strip().splitlines()[0].strip() if out.strip() else ""
    return first


def run_fixed(report, args, python):
    print("\n### tier: fixed (OS VMs, via ssh tunnel)")
    for name, host, dport, esc, token_cmd in FIXED_VMS:
        token = read_vm_token(args.jump, host, esc, token_cmd)
        if not token:
            reason = ("admin token is not in a readable config file" if not token_cmd
                      else f"could not read the admin token ({token_cmd})")
            report.add("fixed", name, "admin token", SKIP, reason)
            continue

        preferred = 19000 + dport % 1000
        reclaim_forward(args.jump, preferred)
        lport = free_local_port(preferred)
        tunnel = Tunnel(args.jump, lport, host, dport, keep=args.keep)
        try:
            with tunnel:
                ok, msg = wait_ready(tunnel.url, token, timeout=20)
                if not ok:
                    report.add("fixed", name, "daemon ready", SKIP, msg)
                    continue
                report.add("fixed", name, "daemon ready", PASS, msg)
                stage_full_test(report, "fixed", name, python, tunnel.url, token,
                                keep=args.keep, log_dir=args.log_dir)
        except InfraError as exc:
            report.add("fixed", name, "infra", SKIP, str(exc))


# The commit+PR flow must run in ONE client process: prepare binds the
# per-workspace token into the Tools instance, and on a strict-mode daemon the
# admin token is rejected on the workspace routes. Splitting prepare/write/commit
# into separate CLI invocations loses that binding (401s), so drive it in-process.
COMMIT_DRIVER = '''\
import json, os, sys
sys.path.insert(0, os.environ["MCWSD_TOOLS_DIR"])
from mcwsd import Tools

repo = os.environ["COMMIT_REPO"]
ref = os.environ.get("COMMIT_REF", "main")
t = Tools()
t.valves.base_url = os.environ["MCWSD_BASE_URL"]
t.valves.token = os.environ["MCWSD_TOKEN"]
t.valves.timeout_seconds = 120
t.valves.provision_timeout_seconds = int(os.environ.get("MCWSD_PROVISION_TIMEOUT", "1800"))

raw = t.prepare_workspace(repo, ref)
try:
    d = json.loads(raw)
except Exception:
    print("COMMIT_RESULT FAIL prepare non-JSON: " + raw[:300]); sys.exit(0)
if "workspace_id" not in d:
    print("COMMIT_RESULT FAIL prepare: " + raw[:300]); sys.exit(0)
ws = d["workspace_id"]
print("workspace: " + ws)
try:
    w = t.write_file(ws, "commit_probe.txt", "harness probe " + os.urandom(4).hex() + "\\n")
    print("write: " + w.strip()[:120])
    res = t.commit_and_pr(
        workspace_id=ws,
        commit_message="harness commit probe",
        pr_title="Harness commit probe " + os.urandom(2).hex(),
        pr_description="automated commit/PR test",
    )
    try:
        rd = json.loads(res)
    except Exception:
        print("COMMIT_RESULT FAIL non-JSON commit result: " + res.strip()[:300]); sys.exit(0)
    if rd.get("mr_url"):
        print("COMMIT_RESULT PASS " + str(rd["mr_url"]))
    elif rd.get("error"):
        print("COMMIT_RESULT FAIL " + str(rd["error"])[:300])
    else:
        print("COMMIT_RESULT FAIL unexpected keys " + str(list(rd))[:200])
except Exception as exc:
    print("COMMIT_RESULT FAIL exception: " + str(exc)[:300])
finally:
    if os.environ.get("COMMIT_KEEP"):
        print("kept workspace: " + ws)
    else:
        try:
            t.destroy_workspace(ws)
        except Exception:
            pass
'''


def stage_commit_pr(report, tier, target, python, base_url, token, repo, *, ref=DEFAULT_REF,
                    keep=False):
    label = "commit-and-pr"
    t0 = time.time()
    tmp = Path(tempfile.mkdtemp(prefix="wsd-commit-"))
    try:
        driver = tmp / "commit_driver.py"
        driver.write_text(COMMIT_DRIVER, encoding="utf-8")
        env = env_for(python, base_url, token, repo=repo, ref=ref)
        env["MCWSD_TOOLS_DIR"] = str(CLI_SCRIPT.parent)
        env["COMMIT_REPO"] = repo
        env["COMMIT_REF"] = ref
        if keep:
            env["COMMIT_KEEP"] = "1"
        rc, out = sh([python, str(driver)], env=env, cwd=str(REPO_ROOT), timeout=1800)
    finally:
        shutil.rmtree(tmp, ignore_errors=True)
    took = time.time() - t0
    result = None
    for ln in out.splitlines():
        if ln.startswith("COMMIT_RESULT "):
            result = ln[len("COMMIT_RESULT "):].strip()
    if result is None:
        tail = out.strip().splitlines()[-1] if out.strip() else "no output"
        report.add(tier, target, label, FAIL, "no RESULT line: " + tail, took)
        return
    status, _, detail = result.partition(" ")
    if status == "PASS":
        report.add(tier, target, label, PASS, detail, took)
    else:
        report.add(tier, target, label, FAIL, detail or "commit/PR failed", took)


def ssh_cmd(jump, host, remote_cmd, *, timeout=60):
    """Run `remote_cmd` on `host`, reaching it through `jump` when it is a VM.

    The command is base64-encoded before crossing the jump host so the nested
    ssh -> shell quoting on the VM (ksh/sh/zsh) cannot mangle it.
    """
    if host == jump:
        return ssh(jump, remote_cmd, timeout=timeout)
    encoded = base64.b64encode(remote_cmd.encode()).decode()
    remote = (
        f"ssh -x -o BatchMode=yes -o ConnectTimeout=8 -o StrictHostKeyChecking=accept-new {host} "
        f"'echo {encoded} | base64 -d | sh'"
    )
    return ssh(jump, remote, timeout=timeout)


def forge_env_has(jump, var, env_file=FORGE_ENV_FILE, *, timeout=30):
    """True if `var` is set to a non-empty value in the jump host's env file."""
    rc, out = ssh(
        jump,
        f"set -a; . {env_file} 2>/dev/null; set +a; "
        f"[ -n \"${var}\" ] && echo yes || echo no",
        timeout=timeout,
    )
    return rc == 0 and out.strip().endswith("yes")


def probe_api(jump, runner, api_base, forge, *, timeout=20):
    """HTTP status of an unauthenticated GET that proves the forge API is reachable.

    Forgejo/Gitea/GitLab expose a canonical ``<api>/version``; GitHub has no such
    endpoint, so probe its API root instead (still an unauthenticated GET).
    """
    url = api_base.rstrip("/") + ("" if forge == "github" else "/version")
    rc, out = ssh_cmd(jump, runner,
                      f"curl -s -o /dev/null -m 8 -w '%{{http_code}}' {url}", timeout=timeout)
    code = out.strip().splitlines()[-1].strip() if out.strip() else "?"
    return code if rc == 0 else "?"


def _git_remote_ok(jump, runner, url, *, timeout=120):
    """(ok, note) -- anonymous `git ls-remote` from `runner` (no prompts)."""
    rc, out = ssh_cmd(
        jump, runner,
        "GIT_TERMINAL_PROMPT=0 "
        "GIT_SSH_COMMAND='ssh -o BatchMode=yes -o StrictHostKeyChecking=accept-new' "
        f"git ls-remote {url} 2>&1 | head -3",
        timeout=timeout,
    )
    ok = rc == 0 and "HEAD" in out
    first = out.strip().splitlines()[0] if out.strip() else "no output"
    return ok, first


def _push_dryrun_ok(jump, runner, url, *, timeout=180):
    """(ok, note) -- clone, empty-commit, and `push --dry-run` (creates nothing)."""
    _rc, out = ssh_cmd(
        jump, runner,
        "W=$(mktemp -d) && cd \"$W\" && "
        f"git clone -q --depth 1 {url} r 2>e && cd r && "
        "git -c user.email=probe@x -c user.name=probe commit -q --allow-empty -m probe 2>/dev/null && "
        "GIT_SSH_COMMAND='ssh -o BatchMode=yes -o StrictHostKeyChecking=accept-new' "
        "git push --dry-run origin HEAD:refs/heads/harness-auth-probe 2>&1 | tail -1; "
        "cd /; rm -rf \"$W\"",
        timeout=timeout,
    )
    ok = ("harness-auth-probe" in out or "new branch" in out
          or "Everything up-to-date" in out)
    return ok, out.strip()[:120]


def https_to_ssh(url):
    """https://host/owner/repo.git -> git@host:owner/repo.git (mirrors Go httpURLToSSH)."""
    u = urlparse(url)
    return f"git@{u.hostname}:{u.path.lstrip('/')}"


def probe_repo(jump, runner, repo, auth_mode, token_present, *, timeout=180):
    """(readable, writable, note) for a target repo, judged per auth mode.

    * **token** auth: both clone and push ride the forge token over https, so we
      cannot verify anonymously -- "present" means the token exists (the live run
      verifies it). No ssh probing (e.g. Forgejo has no ssh here).
    * **ssh** auth with an **https** repo: the clone reads anonymously over https
      (so the repo must be public), and the push is probed against the ssh form
      the daemon converts to (--git-push-url-policy=convert). Read and write are
      judged independently.
    * **ssh** auth with an **ssh** repo: read and write directly over ssh.

    Nothing is created on the server (``push --dry-run``).
    """
    is_http = repo.startswith(("http://", "https://"))
    if auth_mode == "token":
        if token_present:
            return True, True, "clone+push via token (https)"
        return False, False, "needs token for clone+push (https)"
    # ssh auth
    if is_http:
        read_ok, rnote = _git_remote_ok(jump, runner, repo, timeout=timeout)
        read_note = ("https read ok (public)"
                     if read_ok else f"https read failed (make public): {rnote}")
        write_ok, wnote = _push_dryrun_ok(jump, runner, https_to_ssh(repo), timeout=timeout)
        write_note = ("https→ssh convert; write ok" if write_ok
                      else f"https→ssh convert; write unproven: {wnote}")
        return read_ok, write_ok, f"{read_note}; {write_note}"
    read_ok, rnote = _git_remote_ok(jump, runner, repo, timeout=timeout)
    read_note = "ssh read ok" if read_ok else f"ls-remote failed: {rnote}"
    write_ok, wnote = _push_dryrun_ok(jump, runner, repo, timeout=timeout)
    write_note = "write ok" if write_ok else f"write unproven: {wnote}"
    return read_ok, write_ok, f"{read_note}; {write_note}"


def collect_target(jump, t):
    """Return (status, missing_list, notes) for one COMMIT_TARGETS entry."""
    runner = jump if t["where"] == "home" else t["host"]
    missing, notes = [], []
    token_ok = True
    if t["where"] == "home":
        token_ok = forge_env_has(jump, t["token_env"])
        if not token_ok:
            missing.append(f"{t['token_env']} (in {FORGE_ENV_FILE})")
    else:
        notes.append("vm daemon (credentials live on the VM)")
    api = probe_api(jump, runner, t["api_base"], t["forge"])
    notes.append(f"api {api}")
    readable, writable, note = probe_repo(jump, runner, t["repo"], t["auth_mode"], token_ok)
    notes.append(note)
    if not readable and t["auth_mode"] == "ssh" and t["repo"].startswith("http"):
        missing.append("repo readable over https (make it public)")
    if not writable:
        missing.append("push auth (" + ("ssh write key" if t["auth_mode"] == "ssh" else "token write") + ")")
    status = "READY" if (token_ok and readable and writable) else "NEEDS"
    return status, missing, notes


def print_provisioning_instructions(needing):
    """Print exactly what the operator must add to FORGE_ENV_FILE / ssh keys / repo visibility."""
    if not needing:
        print("\n  All commit/PR targets have their credentials; nothing to provision.")
        return
    print("\n  --- TO PROVISION (operator) ---")
    tokens = []
    for t in needing:
        if any(m.startswith(t["token_env"]) for m in t["_missing"]):
            host = t["api_base"].split("/api")[0]
            tokens.append((t["token_env"], t["forge"], host, t["project_path"]))
    if tokens:
        print(f"  Create {FORGE_ENV_FILE} on the jump host (chmod 600) with:")
        for var, forge, host, proj in tokens:
            print(f"    {var}=<{forge} API token with push/PR rights on {proj} @ {host}>")
    public_needed = [t for t in needing if any("make it public" in m for m in t["_missing"])]
    if public_needed:
        print("  PUBLIC REPO: these are read anonymously over https for the clone")
        print("  (and, for the convert node, the push rewrites https->ssh):")
        for t in public_needed:
            print(f"    {t['forge']}: make {t['repo']} publicly readable "
                  f"(keep the ssh key as a writer)")
    ssh_needed = [t for t in needing if any("ssh write key" in m for m in t["_missing"])]
    if ssh_needed:
        print("  SSH: ensure a key for these repos is loaded where the daemon runs:")
        for t in ssh_needed:
            print(f"    {t['forge']}: {t['repo']}")
    print("\n  Then run:  python tests/run_all.py --tiers commit --commit-live")


def run_commit_vm(report, args, python, t):
    """Commit+PR against an already-wired FIXED_VMS daemon (e.g. github/freebsd)."""
    entry = next((v for v in FIXED_VMS if v[0] == t["host"]), None)
    if entry is None:
        report.add("commit", t["name"], "config", SKIP, f"no {t['host']!r} in FIXED_VMS")
        return
    _name, host, dport, esc, token_cmd = entry
    token = read_vm_token(args.jump, host, esc, token_cmd)
    if not token:
        report.add("commit", t["name"], "admin token", SKIP, "could not read the admin token")
        return
    preferred = 19000 + dport % 1000
    reclaim_forward(args.jump, preferred)
    lport = free_local_port(preferred)
    with Tunnel(args.jump, lport, host, dport, keep=args.keep) as tunnel:
        ok, msg = wait_ready(tunnel.url, token, timeout=20)
        if not ok:
            report.add("commit", t["name"], "daemon ready", SKIP, msg)
            return
        stage_commit_pr(report, "commit", t["name"], python, tunnel.url, token,
                        t["repo"], ref=args.ref, keep=args.keep)


def run_commit_home(report, args, python, t):
    """Launch a throwaway forge daemon on the jump host and drive commit+PR."""
    spec = {k: t[k] for k in ("name", "plugin", "mode", "dport", "lport")}
    spec["extra_args"] = t["extra_args"]
    spec["env_file"] = FORGE_ENV_FILE
    token = "wsd-" + secrets.token_hex(16)
    daemon = HomeDaemon(spec, args.jump, args.remote_repo, token, keep=args.keep)
    try:
        with daemon:
            ok, msg = wait_ready(daemon.tunnel.url, token, timeout=40)
            if not ok:
                report.add("commit", t["name"], "daemon ready", SKIP, msg)
                for ln in daemon.log_tail().splitlines()[-10:]:
                    print("    " + ln)
                return
            report.add("commit", t["name"], "daemon ready", PASS, msg)
            stage_commit_pr(report, "commit", t["name"], python, daemon.tunnel.url, token,
                            t["repo"], ref=args.ref, keep=args.keep)
    except InfraError as exc:
        if not args.keep:
            daemon.stop()
            daemon.tunnel.close()
        report.add("commit", t["name"], "infra", SKIP, str(exc))


def run_commit(report, args, python):
    live = getattr(args, "commit_live", False)
    only = getattr(args, "commit_target", "") or ""
    mode = "live: pushes real branches + opens PRs" if live else "collect-only: no pushes"
    print(f"\n### tier: commit ({mode})")
    needing = []
    for t in COMMIT_TARGETS:
        if only and only not in t["name"]:
            continue
        status, missing, notes = collect_target(args.jump, t)
        t["_missing"] = missing
        detail = "; ".join(notes + ([f"NEEDS {', '.join(missing)}"] if missing else []))
        if status == "NEEDS":
            needing.append(t)
            report.add("commit", t["name"], "readiness", SKIP, detail)
            continue
        report.add("commit", t["name"], "readiness", PASS, detail)
        if detail:
            print(f"        {detail}")
        if not live:
            continue
        if t["where"] == "vm":
            run_commit_vm(report, args, python, t)
        else:
            run_commit_home(report, args, python, t)
    print_provisioning_instructions(needing)


# ---------------------------------------------------------------------------
# Preflight & CLI
# ---------------------------------------------------------------------------


def preflight(args):
    rc, out = ssh(args.jump, "true", timeout=20)
    if rc != 0:
        raise InfraError(f"cannot reach the jump host {args.jump!r} over ssh: {out.strip()}")
    rc, out = ssh(args.jump, f"test -d {args.remote_repo} && command -v mcwsd", timeout=20)
    if rc != 0:
        raise InfraError(
            f"on {args.jump}: {args.remote_repo} missing or no mcwsd binary ({out.strip()})"
        )


def describe_plan(args):
    tiers = args.tiers
    print("run_all plan")
    print(f"  jump host : {args.jump}  (repo {args.remote_repo})")
    print(f"  python    : (resolved at runtime)")
    print(f"  tiers     : {', '.join(tiers)}")
    if "home" in tiers:
        for spec in HOME_DAEMONS:
            print(f"  home      : {spec['name']:<20} {spec['plugin']:<18} {spec['mode']:<7} "
                  f"bbgamer:{spec['dport']} -> localhost:{spec['lport']}")
    if "fixed" in tiers:
        for name, host, dport, esc, _ in FIXED_VMS:
            print(f"  fixed     : {name:<10} {host}:{dport} via {esc}")
    if "commit" in tiers:
        print("  commit    : (one daemon per forge)")
        for t in COMMIT_TARGETS:
            where = (f"{t['host']} (vm)" if t["where"] == "vm"
                     else f"{t['plugin']} on {DEFAULT_JUMP}:{t['dport']}")
            print(f"    {t['name']:<28} {t['auth_mode']:<5} {t['repo']}")
            extra = f"   [{t['url_rewrite']}]" if t.get("url_rewrite") else ""
            print(f"      -> {where}   token {t['token_env']}{extra}")
    if "home" in tiers:
        print(f"  forge URL : {'(disabled)' if args.no_forge else args.forge}")


def parse_tiers(value):
    tiers = [t.strip() for t in value.split(",") if t.strip()]
    valid = {"offline", "home", "fixed", "commit"}
    if "all" in tiers:
        return ["offline", "home", "fixed", "commit"]
    bad = [t for t in tiers if t not in valid]
    if bad:
        raise PreflightError(f"unknown tier(s): {bad}; choose from {sorted(valid)} or 'all'")
    # Keep a stable order regardless of how the user listed them.
    return [t for t in ("offline", "home", "fixed", "commit") if t in tiers]


def main(argv=None):
    parser = argparse.ArgumentParser(
        description="One push-button run of the mcwsd test matrix.",
        formatter_class=argparse.RawDescriptionHelpFormatter,
        epilog="""
examples:
  %(prog)s                       # offline + home tiers (the usual run)
  %(prog)s --tiers all           # + fixed OS VMs + commit/PR readiness
  %(prog)s --tiers offline       # just the fast hermetic suite
  %(prog)s --tiers commit        # collect commit/PR readiness + provisioning steps
  %(prog)s --tiers commit --commit-live   # actually push + open PRs for READY targets
  %(prog)s --tiers home --no-forge   # blank workspaces only
  %(prog)s --tiers home --deep   # also run tests.test_live per daemon
  %(prog)s --list                # show the plan and exit
""",
    )
    parser.add_argument("--tiers", default="offline,home",
                        help="Comma list of offline,home,fixed,commit or 'all' (default: offline,home)")
    parser.add_argument("--forge", default=DEFAULT_FORGE, help=f"Forge repo URL (default: {DEFAULT_FORGE})")
    parser.add_argument("--ref", default=DEFAULT_REF, help=f"Repo ref (default: {DEFAULT_REF})")
    parser.add_argument("--no-forge", action="store_true", help="Only run blank-workspace combos")
    parser.add_argument("--deep", action="store_true", help="Also run tests.test_live per daemon")
    parser.add_argument("--keep", action="store_true",
                        help="Leave daemons, tunnels and client workspaces running (debug); "
                             "the next run reclaims the ports")
    parser.add_argument("--jump", default=DEFAULT_JUMP, help=f"SSH jump host (default: {DEFAULT_JUMP})")
    parser.add_argument("--remote-repo", default=DEFAULT_REMOTE_REPO,
                        help=f"Repo dir on the jump host (default: {DEFAULT_REMOTE_REPO})")
    parser.add_argument("--commit-repo", default=DEFAULT_COMMIT_REPO,
                        help="reference GitHub repo (COMMIT_TARGETS define their own; default: %(default)s)")
    parser.add_argument("--commit-live", action="store_true",
                        help="commit tier: actually push branches + open PRs for READY targets "
                             "(default: collect credentials/reachability only, no pushes)")
    parser.add_argument("--commit-target", default="",
                        help="commit tier: only exercise targets whose name contains this "
                             "substring (e.g. 'forgejo'); empty runs them all")
    parser.add_argument("--python", default="", help="Client interpreter (default: repo venv)")
    parser.add_argument("--log-dir", default="",
                        help="Keep each stage's full client output here, in a "
                             f"per-run subdirectory (default: {DEFAULT_LOG_DIR})")
    parser.add_argument("--list", action="store_true", help="Show the plan and exit")
    parser.add_argument("--json", default="", help="Write a machine-readable results file")
    args = parser.parse_args(argv)

    try:
        args.tiers = parse_tiers(args.tiers)
    except PreflightError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return EXIT_CONFIG

    # One directory per run: a stage's output is overwritten by the next run
    # that exercises it, and the run that failed is the one worth keeping.
    base = Path(args.log_dir) if args.log_dir else DEFAULT_LOG_DIR
    args.log_dir = str(base / time.strftime("%Y%m%d-%H%M%S"))

    if args.list:
        describe_plan(args)
        return EXIT_OK

    try:
        python = pick_python(args.python)
    except PreflightError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return EXIT_CONFIG

    report = Report()
    print("run_all: mcwsd unified test harness")
    print(f"  jump host: {args.jump}   python: {python}")
    print(f"  tiers: {', '.join(args.tiers)}")
    print(f"  logs: {args.log_dir}")

    # Preflight only matters when we actually touch the remote side.
    if {"home", "fixed", "commit"} & set(args.tiers):
        try:
            preflight(args)
        except InfraError as exc:
            print(f"error: {exc}", file=sys.stderr)
            return EXIT_INFRA

    try:
        if "offline" in args.tiers:
            run_offline(report, args, python)
        if "home" in args.tiers:
            run_home(report, args, python)
        if "fixed" in args.tiers:
            run_fixed(report, args, python)
        if "commit" in args.tiers:
            run_commit(report, args, python)
    except KeyboardInterrupt:
        print("\ninterrupted", file=sys.stderr)
        return EXIT_FAILED

    code = report.summary()

    if args.json:
        Path(args.json).write_text(json.dumps(
            [r.__dict__ for r in report.results], indent=2), encoding="utf-8")
        print(f"results written to {args.json}")

    return code


if __name__ == "__main__":
    sys.exit(main())
