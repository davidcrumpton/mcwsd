#!/usr/bin/env python3
"""Run the live mcwsd full-test using the wsd_* options from your LLMCF config.

The two test entry points in this repo are configured entirely through
environment variables:

    tools/openwebui/mcwsd/test_mcwsd_cli.py     MCWSD_BASE_URL / MCWSD_TOKEN /
                                                MCWSD_TIMEOUT / MCWSD_PROVISION_TIMEOUT
    tests/test_live.py                          MCWSD_LIVE_BASE_URL / MCWSD_LIVE_TOKEN /
                                                MCWSD_LIVE_TIMEOUT / MCWSD_LIVE_REPO

Those are the same four values you already maintain in the LLMCF plugin config,
under different names. This script reads them from there, so there is nothing to
copy by hand and no second place for the token to drift:

    LLMCF option                     exported as
    -----------------------------    ------------------------------------------
    wsd_base_url                     MCWSD_BASE_URL, MCWSD_LIVE_BASE_URL
    wsd_token                        MCWSD_TOKEN,    MCWSD_LIVE_TOKEN
    wsd_timeout_seconds              MCWSD_TIMEOUT
    wsd_provision_timeout_seconds    MCWSD_PROVISION_TIMEOUT, MCWSD_LIVE_TIMEOUT

Values are layered the same way LLMCF layers them, lowest precedence first:

    1. <plugins dir>/<plugin>.json    options.<key>.default
                                      (LLMCF_PLUGINS_DIR, then ~/.llmcf/plugins,
                                      then the XDG data dir)
    2. ~/.config/llmcf/config.json      plugin_options.<key>     (global)
    3. ~/.config/llmcf/plugins.json     plugins.<p>.instances.<i>.options.<key>

A value of the form ``env:NAME`` is resolved from the environment, so a token
kept out of the config file works here too.

Usage
-----
    tests/run_live_full_test.py                 # CLI full-test against your daemon
    tests/run_live_full_test.py --check         # just probe the daemon
    tests/run_live_full_test.py --print         # just show the resolved values
    tests/run_live_full_test.py --all           # offline suite + full-test + live suite
    tests/run_live_full_test.py --suite         # full-test, then tests.test_live
    tests/run_live_full_test.py --keep          # leave the workspace running
    tests/run_live_full_test.py --repo URL REF  # full-test against a real repo

    eval "$(tests/run_live_full_test.py --print)"    # export into this shell

The repository is taken from --repo/--ref, or from MCWSD_LIVE_REPO/MCWSD_LIVE_REF
when those flags are omitted, so this wrapper accepts the same environment
interface as ``tests/test_live.py``. With neither set the full-test provisions a
blank workspace.

Exit codes
----------
    0  everything that ran passed
    1  a test stage failed
    2  the configuration could not be resolved (missing file, bad value, ambiguity)
    3  the daemon is not reachable or rejected the token
"""

import argparse
import json
import os
import shlex
import subprocess
import sys
import urllib.error
import urllib.request
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent
CLI_SCRIPT = REPO_ROOT / "tools" / "openwebui" / "mcwsd" / "test_mcwsd_cli.py"

# The four LLMCF option names this script knows how to map.
WSD_KEYS = (
    "wsd_base_url",
    "wsd_token",
    "wsd_timeout_seconds",
    "wsd_provision_timeout_seconds",
)

# The plugin these options belong to, used when no manifest is available to say
# so authoritatively.
WSD_PLUGIN_NAME = "wsd"

# (config key) -> (env vars it feeds, kind)
ENV_MAP = {
    "wsd_base_url": (("MCWSD_BASE_URL", "MCWSD_LIVE_BASE_URL"), "str"),
    "wsd_token": (("MCWSD_TOKEN", "MCWSD_LIVE_TOKEN"), "secret"),
    "wsd_timeout_seconds": (("MCWSD_TIMEOUT",), "int"),
    "wsd_provision_timeout_seconds": (("MCWSD_PROVISION_TIMEOUT", "MCWSD_LIVE_TIMEOUT"), "int"),
}

SECRET_KEYS = {"wsd_token"}

EXIT_OK, EXIT_FAILED, EXIT_CONFIG, EXIT_DAEMON = 0, 1, 2, 3


class ConfigError(Exception):
    """The configuration on disk cannot be turned into a test environment."""


# ---------------------------------------------------------------------------
# Config discovery
# ---------------------------------------------------------------------------


def config_dirs():
    """Directories that may hold llmcf's config, most specific first."""
    override = os.environ.get("LLMCF_CONFIG_DIR")
    if override:
        yield Path(override).expanduser()
    xdg = os.environ.get("XDG_CONFIG_HOME")
    if xdg:
        yield Path(xdg).expanduser() / "llmcf"
    yield Path.home() / ".config" / "llmcf"


def load_json(path):
    """Return the parsed object, or None when the file is absent."""
    try:
        with open(path, encoding="utf-8") as handle:
            return json.load(handle)
    except FileNotFoundError:
        return None
    except json.JSONDecodeError as exc:
        raise ConfigError(f"{path} is not valid JSON: {exc}") from exc


class Candidate:
    """One place in the config that carries wsd_* options."""

    def __init__(self, plugin, instance, options, origin):
        self.plugin = plugin
        self.instance = instance
        self.options = options
        self.origin = origin

    @property
    def label(self):
        return f"{self.plugin}.{self.instance}"

    def __str__(self):
        return self.label


def declares_wsd(plugin_name):
    """True when this plugin's own manifest lists the wsd options it reads."""
    options = (find_manifest(plugin_name) or {}).get("options") or {}
    return any(key in options for key in WSD_KEYS)


def find_candidates(plugins_doc):
    """Instances of the plugins that actually consume the wsd_* options.

    Carrying the keys is not the same as using them. LLMCF's consolidation
    migration copied the old global ``plugin_options`` map into every instance
    — it was genuinely global, so that preserved behaviour — which leaves
    ``wsd_token`` sitting in weather, git and web. Treating every instance that
    mentions a wsd key as a candidate would list all six and could resolve this
    script's daemon from ``containers``.

    The manifest is the statement of which plugin reads these options, so it
    decides; the plugin literally named ``wsd`` is accepted as a fallback for
    installs with no manifest on disk. Only if neither identifies anything do
    we fall back to every instance that carries the keys.
    """
    carrying, declared = [], []
    for plugin_name, plugin in sorted((plugins_doc.get("plugins") or {}).items()):
        if not isinstance(plugin, dict):
            continue
        for instance_name, instance in sorted((plugin.get("instances") or {}).items()):
            if not isinstance(instance, dict):
                continue
            options = instance.get("options") or {}
            if not any(key in options for key in WSD_KEYS):
                continue
            candidate = Candidate(
                plugin_name,
                instance_name,
                options,
                f"plugins.json plugins.{plugin_name}.instances.{instance_name}.options",
            )
            carrying.append(candidate)
            if plugin_name == WSD_PLUGIN_NAME or declares_wsd(plugin_name):
                declared.append(candidate)

    return declared or carrying


def resolve_env_reference(value, where):
    """Turn ``env:NAME`` into NAME's value; leave anything else alone."""
    if isinstance(value, str) and value.startswith("env:"):
        name = value[len("env:") :].strip()
        if not name:
            raise ConfigError(f"{where} is 'env:' with no variable name")
        resolved = os.environ.get(name, "")
        if resolved == "":
            raise ConfigError(
                f"{where} points at ${name}, which is not set in this shell.\n"
                f"       Export it first, or put the literal value in the config."
            )
        return resolved
    return value


def resolve_values(candidate, manifest, global_options):
    """Layer manifest default < global plugin_options < instance options."""
    values, provenance = {}, {}

    for key in WSD_KEYS:
        spec = ((manifest or {}).get("options") or {}).get(key) or {}
        if isinstance(spec, dict) and "default" in spec:
            values[key] = spec["default"]
            provenance[key] = "plugin manifest default"

    for key in WSD_KEYS:
        if key in global_options and global_options[key] not in (None, ""):
            values[key] = global_options[key]
            provenance[key] = "config.json plugin_options"

    for key in WSD_KEYS:
        if key in candidate.options and candidate.options[key] not in (None, ""):
            values[key] = candidate.options[key]
            provenance[key] = candidate.origin

    for key in list(values):
        values[key] = resolve_env_reference(values[key], provenance[key])
    return values, provenance


def as_int(values, key):
    raw = values.get(key)
    if raw is None:
        return None
    try:
        return int(str(raw).strip())
    except (TypeError, ValueError):
        raise ConfigError(f"{key} must be a whole number of seconds, got {raw!r}") from None


def redact(value):
    """Enough of a secret to recognise it, never enough to use it."""
    if not value:
        return "(empty)"
    text = str(value)
    if len(text) <= 12:
        return "*" * len(text)
    return f"{text[:8]}…{text[-4:]} ({len(text)} chars)"


def describe(candidate, values, provenance):
    """A resolved environment: what to export and where each value came from."""
    base_url = str(values.get("wsd_base_url", "")).rstrip("/")
    token = str(values.get("wsd_token", ""))
    timeout = as_int(values, "wsd_timeout_seconds")
    provision = as_int(values, "wsd_provision_timeout_seconds")
    return {
        "candidate": candidate,
        "base_url": base_url,
        "token": token,
        "timeout": timeout,
        "provision": provision,
        "provenance": provenance,
    }


def manifest_dirs():
    """Directories that may hold installed plugin manifests.

    The manifest only supplies option *defaults*; every value this script cares
    about normally comes from the instance or global options. So a miss here is
    survivable, which is why the search is broad and quiet rather than strict.
    """
    override = os.environ.get("LLMCF_PLUGINS_DIR")
    if override:
        yield Path(override).expanduser()
    yield Path.home() / ".llmcf" / "plugins"
    data_home = os.environ.get("XDG_DATA_HOME")
    if data_home:
        yield Path(data_home).expanduser() / "llmcf" / "plugins"
    yield Path.home() / ".local" / "share" / "llmcf" / "plugins"


def find_manifest(plugin):
    """The first manifest for `plugin` that exists, or None."""
    for directory in manifest_dirs():
        path = directory / f"{plugin}.json"
        if path.exists():
            return load_json(path) or {}
    return None


def load_environment(instance_filter=None):
    """Find the config, pick one instance, and resolve it into an environment."""
    # Both files belong to one installation, so the first directory that holds
    # either of them wins outright. Mixing plugins.json from one place with
    # config.json from another would quietly combine two machines' settings —
    # an override dir that has only config.json would inherit the real
    # instance list, and the run would target the wrong daemon.
    config_dir = None
    for directory in config_dirs():
        if (directory / "plugins.json").exists() or (directory / "config.json").exists():
            config_dir = directory
            break

    plugins_path = global_path = None
    plugins_doc = global_doc = None
    if config_dir is not None:
        if (config_dir / "plugins.json").exists():
            plugins_path = config_dir / "plugins.json"
            plugins_doc = load_json(plugins_path)
        if (config_dir / "config.json").exists():
            global_path = config_dir / "config.json"
            global_doc = load_json(global_path)

    if plugins_doc is None and global_doc is None:
        searched = ", ".join(str(d) for d in config_dirs())
        raise ConfigError(
            "no llmcf config found (looked for plugins.json and config.json in "
            f"{searched}).\n"
            "       Set LLMCF_CONFIG_DIR, or pass --base-url/--token explicitly."
        )

    global_options = (global_doc or {}).get("plugin_options") or {}
    candidates = find_candidates(plugins_doc or {})

    if not candidates:
        if not any(key in global_options for key in WSD_KEYS):
            raise ConfigError(
                f"no wsd_* options found in {plugins_path or global_path}.\n"
                f"       Expected one of: {', '.join(WSD_KEYS)}."
            )
        candidates = [
            Candidate("(global)", "plugin_options", {}, "config.json plugin_options")
        ]

    if instance_filter:
        wanted = instance_filter.strip()
        matches = [
            c
            for c in candidates
            if wanted in (c.label, c.plugin, c.instance)
        ]
        if not matches:
            available = ", ".join(c.label for c in candidates)
            raise ConfigError(
                f"--instance {wanted!r} matched nothing. Available: {available}"
            )
        candidates = matches

    resolved = []
    for candidate in candidates:
        manifest = find_manifest(candidate.plugin) or {}
        values, provenance = resolve_values(candidate, manifest, global_options)
        resolved.append(describe(candidate, values, provenance))

    # Several instances that disagree would silently pick one, so make the
    # operator choose instead of guessing which daemon to provision against.
    signatures = {
        (r["base_url"], r["token"], r["timeout"], r["provision"]) for r in resolved
    }
    if len(signatures) > 1:
        lines = [
            f"  {r['candidate'].label:<24} {r['base_url']}  token {redact(r['token'])}"
            for r in resolved
        ]
        raise ConfigError(
            "the configured plugin instances disagree about which daemon to use:\n"
            + "\n".join(lines)
            + "\n       Pick one with --instance <plugin> or --instance <plugin>.<instance>."
        )

    # They agree, so any of them describes the same daemon. Prefer the wsd
    # plugin itself over the others that merely inherited the same options.
    resolved.sort(key=lambda r: (r["candidate"].plugin != "wsd", r["candidate"].label))
    chosen = resolved[0]
    chosen["config_path"] = plugins_path or global_path
    chosen["global_path"] = global_path
    return chosen


def build_env(env, repo="", ref="", workspace_token="", extra=None):
    """The subprocess environment: os.environ minus stale MCWSD_*, plus ours."""
    clean = {
        key: value
        for key, value in os.environ.items()
        if not key.startswith("MCWSD_")
    }
    clean["PYTHONUNBUFFERED"] = "1"

    if env["base_url"]:
        clean["MCWSD_BASE_URL"] = env["base_url"]
        clean["MCWSD_LIVE_BASE_URL"] = env["base_url"]
    if env["token"]:
        clean["MCWSD_TOKEN"] = env["token"]
        clean["MCWSD_LIVE_TOKEN"] = env["token"]
    if env["timeout"] is not None:
        clean["MCWSD_TIMEOUT"] = str(env["timeout"])
    if env["provision"] is not None:
        clean["MCWSD_PROVISION_TIMEOUT"] = str(env["provision"])
        clean["MCWSD_LIVE_TIMEOUT"] = str(env["provision"])
    if repo:
        clean["MCWSD_LIVE_REPO"] = repo
    if ref:
        clean["MCWSD_LIVE_REF"] = ref
    if workspace_token:
        clean["MCWSD_WORKSPACE_TOKEN"] = workspace_token

    clean.update(extra or {})
    return clean


# ---------------------------------------------------------------------------
# Interpreter
# ---------------------------------------------------------------------------


def pick_python(explicit=""):
    """Prefer an interpreter that can import the tools' dependencies.

    A repo checked out on one machine and run on another can carry a venv whose
    ``bin/python`` is a symlink into a prefix that does not exist here, or a
    binary for the wrong OS. Both raise OSError on exec rather than returning a
    non-zero status, so each candidate is tried defensively: a venv that cannot
    start is a reason to fall through, not a crash.
    """
    candidates = []
    if explicit:
        candidates.append(explicit)
    if os.environ.get("MCWSD_PYTHON"):
        candidates.append(os.environ["MCWSD_PYTHON"])
    for venv in (
        REPO_ROOT / "venv" / "bin" / "python",
        REPO_ROOT / ".venv" / "bin" / "python",
    ):
        if venv.exists():
            candidates.append(str(venv))
    candidates.append(sys.executable)

    # The same interpreter can arrive by more than one route (MCWSD_PYTHON and
    # sys.executable are often identical); try each distinct one once.
    candidates = list(dict.fromkeys(candidates))

    probe = "import requests, pydantic"
    tried = []
    for python in candidates:
        try:
            result = subprocess.run(
                [python, "-c", probe], capture_output=True, text=True
            )
        except OSError as exc:
            tried.append(f"{python} ({exc.strerror or exc})")
            continue
        if result.returncode == 0:
            return python
        tried.append(python)

    detail = "\n".join(f"       tried {entry}" for entry in tried)
    raise ConfigError(
        "no interpreter could import requests and pydantic.\n"
        f"{detail}\n"
        "       Install tools/openwebui/mcwsd/requirements.txt, or point at one\n"
        "       with --python / MCWSD_PYTHON."
    )


# ---------------------------------------------------------------------------
# Daemon probe
# ---------------------------------------------------------------------------

# Admin-auth, read-only, and answers in both workspace-auth modes. See
# probe_daemon() for why a /workspaces/{id}/... route cannot be used here.
ADMIN_PROBE_PATH = "/admin/leftovers"


def probe_daemon(env, timeout=5):
    """Return (ok, message). Any HTTP answer means something is listening.

    The probe must use an *admin* route, because ``wsd_token`` is the admin
    token. ``/workspaces/{id}/...`` is the wrong surface to check it on:

    * in ``strict`` mode those routes refuse the admin token by design -- the
      daemon's own contract tests pin exactly that (auth.strict-admin-rejected);
    * a made-up id such as ``ws-probe`` has no minted workspace token, so no
      credential could ever match it.

    Probing a workspace route therefore reports 401 for a perfectly healthy
    daemon and blames the token. ``GET /admin/leftovers`` is admin-auth, a GET,
    and read-only, so it distinguishes "wrong token" from "fine" in both modes.
    """
    base_url = (env["base_url"] or "").rstrip("/")
    if not base_url:
        return False, "no base URL configured"
    url = base_url + ADMIN_PROBE_PATH
    request = urllib.request.Request(url, method="GET")
    if env["token"]:
        request.add_header("Authorization", f"Bearer {env['token']}")
    try:
        with urllib.request.urlopen(request, timeout=timeout) as response:
            return True, f"reachable, admin token accepted ({response.status} from {url})"
    except urllib.error.HTTPError as exc:
        if exc.code == 401:
            if not env["token"]:
                return False, f"reachable, but the request carried no token (401 from {url})"
            return False, f"reachable, but the admin token was rejected (401 from {url})"
        if exc.code == 404:
            # An older daemon without the admin route: reachable, but the token
            # was never actually checked, so say so instead of claiming success.
            return True, (
                f"reachable ({exc.code} from {url}), but this daemon has no "
                f"{ADMIN_PROBE_PATH}, so the token could not be verified"
            )
        return True, f"reachable ({exc.code} from {url})"
    except urllib.error.URLError as exc:
        return False, f"not reachable at {base_url} ({exc.reason})"
    except OSError as exc:
        return False, f"not reachable at {base_url} ({exc})"


# ---------------------------------------------------------------------------
# Stages
# ---------------------------------------------------------------------------


def stage(label, command, env):
    print(f"\n--- {label} ---")
    print("$ " + " ".join(shlex.quote(part) for part in command))
    result = subprocess.run(command, cwd=str(REPO_ROOT), env=env)
    return result.returncode == 0


def print_environment(env, repo="", ref="", workspace_token="", redacted=False):
    """Shell-eval-able exports, in a stable order."""
    exports = build_env(env, repo, ref, workspace_token)
    secrets = {"MCWSD_TOKEN", "MCWSD_LIVE_TOKEN", "MCWSD_WORKSPACE_TOKEN"}
    for key in sorted(exports):
        if not key.startswith("MCWSD_"):
            continue
        value = exports[key]
        if redacted and key in secrets:
            value = redact(value)
        print(f"export {key}={shlex.quote(value)}")


def list_instances():
    """Every instance that carries wsd_* options, whether or not they agree."""
    for directory in config_dirs():
        path = directory / "plugins.json"
        doc = load_json(path) if path.exists() else None
        if doc is None:
            continue
        found = find_candidates(doc)
        if not found:
            print(f"no wsd_* instances in {path}")
            return EXIT_CONFIG
        width = max(len(candidate.label) for candidate in found)
        for candidate in found:
            url = candidate.options.get("wsd_base_url", "(no url)")
            print(f"{candidate.label:<{width}}  {url}")
        return EXIT_OK
    print("no llmcf plugins.json found", file=sys.stderr)
    return EXIT_CONFIG


def summarise(env):
    print("llmcf wsd configuration")
    print(f"  config:    {env['config_path']}")
    print(f"  instance:  {env['candidate'].label}")
    print(f"  base_url:  {env['base_url'] or '(unset)'}")
    print(f"  token:     {redact(env['token'])}")
    print(f"  timeout:   {env['timeout'] if env['timeout'] is not None else '(unset)'}s")
    print(
        "  provision: "
        f"{env['provision'] if env['provision'] is not None else '(unset)'}s"
    )
    for key in WSD_KEYS:
        if key in env["provenance"]:
            print(f"    {key:<30} <- {env['provenance'][key]}")


def main(argv=None):
    parser = argparse.ArgumentParser(
        description="Run the mcwsd full-test with the wsd_* values from your LLMCF config.",
        formatter_class=argparse.RawDescriptionHelpFormatter,
        epilog="""
examples:
  %(prog)s --check                     probe the daemon, export nothing
  %(prog)s --print                     show the resolved values
  %(prog)s                             CLI full-test (prepare..destroy)
  %(prog)s --all                       offline suite + full-test + live suite
  %(prog)s --repo https://github.com/me/demo.git main
  eval "$(%(prog)s --print)"           export them into this shell
""",
    )
    parser.add_argument("--instance", default="", help="Pick a plugin instance by name or plugin.instance")
    parser.add_argument("--list", action="store_true", help="List every configured instance and exit")
    parser.add_argument("--print", "--export", dest="print_only", action="store_true",
                        help="Print export lines for this shell and exit")
    parser.add_argument("--redact", action="store_true", help="Mask secrets in --print output")
    parser.add_argument("--check", action="store_true", help="Probe the daemon and exit")
    parser.add_argument("--suite", action="store_true", help="Also run tests.test_live")
    parser.add_argument("--offline", action="store_true", help="Also run the offline suite (python -m tests)")
    parser.add_argument("--all", action="store_true", help="--offline --suite")
    parser.add_argument("--repo", default=None, help="Repository URL for full-test (blank = blank workspace; default: $MCWSD_LIVE_REPO)")
    parser.add_argument("--ref", default=None, help="Branch/tag/commit (default: $MCWSD_LIVE_REF, else main)")
    parser.add_argument("--keep", action="store_true", help="Leave the workspace running")
    parser.add_argument("--provisioner", default="", help="Label passed to the CLI (docker, podman, ...)")
    parser.add_argument("--workspace-token", default="", help="Workspace token for strict-mode daemons")
    parser.add_argument("--timeout", type=int, default=None, help="Override MCWSD_TIMEOUT")
    parser.add_argument("--python", default="", help="Interpreter to run the tests with")
    args = parser.parse_args(argv)

    if args.all:
        args.offline = args.suite = True

    # The repository comes from the flags or, failing that, from the environment
    # that tests/test_live.py already uses. build_env() drops every inherited
    # MCWSD_* variable so a stale one cannot leak into a run, which means the
    # caller's intent has to be read here, before that filter applies.
    repo = args.repo if args.repo is not None else os.environ.get("MCWSD_LIVE_REPO", "")
    ref = args.ref if args.ref is not None else os.environ.get("MCWSD_LIVE_REF", "")
    repo, ref = repo.strip(), ref.strip() or "main"

    if args.list:
        return list_instances()

    try:
        env = load_environment(args.instance or None)
    except ConfigError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return EXIT_CONFIG

    if args.timeout is not None:
        env["timeout"] = args.timeout

    if args.print_only:
        print_environment(env, repo, ref, args.workspace_token, args.redact)
        return EXIT_OK

    summarise(env)

    if not env["base_url"]:
        print("\nerror: no wsd_base_url configured; nothing to test against.", file=sys.stderr)
        return EXIT_CONFIG
    if not env["token"]:
        print(
            "\nwarning: no wsd_token configured — requests will be unauthenticated.\n"
            "         A strict or scoped daemon will answer 401.",
            file=sys.stderr,
        )

    try:
        python = pick_python(args.python)
    except ConfigError as exc:
        print(f"\nerror: {exc}", file=sys.stderr)
        return EXIT_CONFIG
    print(f"  python:    {python}")

    test_env = build_env(env, repo, ref, args.workspace_token)
    results = []

    if args.offline:
        # tests/test_live.py opts in on MCWSD_LIVE_*, and build_env() exports
        # those for every stage. Left in place, the "offline" run provisions real
        # workspaces (a minute of live traffic labelled offline) and --all then
        # runs the live suite twice. Strip them so the label is true.
        offline_env = {
            key: value
            for key, value in test_env.items()
            if not key.startswith("MCWSD_LIVE_")
        }
        results.append(
            ("offline suite", stage("offline suite", [python, "-m", "tests"], offline_env))
        )

    ok, message = probe_daemon(env)
    print(f"\n--- daemon probe ---\n{'ok  ' if ok else 'FAIL'} {message}")
    results.append(("daemon probe", ok))
    if not ok:
        _report(results)
        return EXIT_DAEMON

    if args.check:
        _report(results)
        return EXIT_OK

    full_test = [python, str(CLI_SCRIPT)]
    if args.provisioner:
        full_test += ["--provisioner", args.provisioner]
    if args.workspace_token:
        full_test += ["--workspace-token", args.workspace_token]
    full_test.append("full-test")
    # The CLI takes [repo_url] [ref] positionally, so a ref without a repo would
    # land in the repo_url slot and the daemon would reject "main" as a URL.
    # Omit both for a blank workspace and let the CLI apply its own default ref.
    if repo:
        full_test.append(repo)
        full_test.append(ref)
    if args.keep:
        full_test.append("--keep")

    results.append(("cli full-test", stage("cli full-test", full_test, test_env)))

    if args.suite:
        results.append(
            (
                "live suite",
                stage(
                    "live suite",
                    [python, "-m", "unittest", "tests.test_live", "-v"],
                    test_env,
                ),
            )
        )

    return _report(results)


def _report(results):
    print("\n" + "=" * 60)
    for name, ok in results:
        print(f"  {'PASS' if ok else 'FAIL'}  {name}".rstrip())
    failed = [name for name, ok in results if not ok]
    print("=" * 60)
    if failed:
        print(f"FAILED: {', '.join(failed)}")
        return EXIT_FAILED
    print(f"PASSED: {len(results)} stage(s)")
    return EXIT_OK


if __name__ == "__main__":
    sys.exit(main())
