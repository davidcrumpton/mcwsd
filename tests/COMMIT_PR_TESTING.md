# Commit + PR across forges — the commit tier

This is the operator guide for the harness's **commit** tier (`tests/run_all.py
--tiers commit`). It exercises `commit_and_pr` (provision a workspace from a
real repo → write a file → commit → push a branch → open a PR/MR) against four
forge families, one daemon per forge.

The tier runs in two modes:

| mode | command | what it does |
|------|---------|--------------|
| **collect** (default) | `run_all.py --tiers commit` | Probes each target: is the forge API reachable, does the ssh key authenticate (and can it write), and which API token is still missing. Prints provisioning steps. **Pushes nothing.** |
| **live** | `run_all.py --tiers commit --commit-live` | For every target that is READY, actually pushes a branch and opens a PR/MR. NEEDS targets are skipped with the reason. |

## What a healthy collect run looks like

All four targets provisioned, as they are now:

```
### tier: commit (collect-only: no pushes)
  [PASS] commit/github/freebsd :: readiness
        vm daemon (credentials live on the VM); api 200; https read ok (public); https→ssh convert; write ok
  [PASS] commit/forgejo/forge.crumpton.org :: readiness
        api 200; clone+push via token (https)
  [PASS] commit/gitea/git.crumpton.org :: readiness
        api 200; ssh read ok; write ok
  [PASS] commit/gitlab/gitlab.crumpton.org :: readiness
        api 401; ssh read ok; write ok

  All commit/PR targets have their credentials; nothing to provision.
```

Anything else is a regression to chase, not a setup step. Two rows are worth
reading carefully when they change:

- **gitlab `api 401`** is expected and harmless. The probe reaches the API but
  presents no GitLab PAT; the **push is ssh and works**, and a live run's merge
  request uses `MCWSD_GITLAB_TOKEN` from `forge.env`, which the probe does not
  consult. A `NEEDS MCWSD_GITLAB_TOKEN` row *is* a problem.
- **github `https read ok (public)`** — if this flips to a read failure, the
  test repo has been made private again and the clone will fail before the
  convert-on-push is ever reached. See the convert node below.

## Targets

| forge | repo | git auth | API token env | runs on |
|-------|------|----------|---------------|---------|
| GitHub  | `https://github.com/davidcrumpton/mcwsd-test-commit.git` **— must be public** | ssh, **https→ssh convert** | `MCWSD_GITHUB_TOKEN` | the **freebsd** VM daemon (already wired) |
| Forgejo | `https://forge.crumpton.org/bear/mcwsd-test-commit.git` | **token only — no ssh** | `MCWSD_FORGEJO_TOKEN` | a throwaway daemon on **bbgamer** (`plugins/podman.js`, port 8070) |
| Gitea   | `git@git.crumpton.org:bear/shapes.git` | ssh | `MCWSD_GITEA_TOKEN` | throwaway daemon on **bbgamer** (port 8071) |
| GitLab  | `git@gitlab.crumpton.org:crumptonorg/node.git` | ssh | `MCWSD_GITLAB_TOKEN` | throwaway daemon on **bbgamer** (port 8072) |

### The convert node (GitHub / freebsd) — read this

`freebsd` is the **one** daemon configured with `--git-push-url-policy=convert`.
That policy rewrites the push URL to the transport implied by the auth mode:
with `--git-auth-mode=ssh`, an **https** provision URL is rewritten to
`git@host:path` **for the push** (`internal/gitpush` `ResolvePushRepoURL` →
`httpURLToSSH`). The harness therefore feeds this target the **HTTPS** URL on
purpose, so the https→ssh rewrite is exercised on every run — **do not change it
back to an ssh URL**, or the convert path stops being tested.

Important consequence: **conversion is push-only.** The provisioning *clone*
always uses the URL as given (`provision.go` `cloneRepo` does not convert), and
in ssh mode an https clone is **anonymous**. So the GitHub repo must be
**publicly readable over https** for the clone to succeed; the push then
converts to ssh and authenticates with freebsd's `id_ed25519`. This is the
classic "public read over https, authenticated write over ssh" setup the convert
policy exists for.

### Why it runs this way

Both the provisioning **clone** and the **push** run **host-side in the daemon
process** (`internal/backend`: `provision.go` `cloneRepo`, `backend.go`
`PushAndOpenMR`) — the container/jail is only used to build/execute; the git
operations use the daemon host's own `~/.ssh` keys and network. A daemon
launched on **bbgamer** therefore uses bbgamer's keys and LAN reachability for
both clone and push. That is why the three non-GitHub forges need no VM
reconfiguration and no new VM ssh keys: bbgamer already has working read+write
SSH to gitea and gitlab, and reaches forgejo.

**Forgejo is token-only.** It has no ssh endpoint for this test. Its push rides
the API token over https (`gitpush.GitAuthEnv` → `http.extraHeader`), so it
needs a token and no key.

**Every forge still needs an API token**, even the ssh ones: opening the PR/MR
is an API call, not a git operation.

## Provisioning a new target (setup history)

All three non-GitHub tokens go in **one file on bbgamer**:

```
bbgamer:~/.config/mcwsd/forge.env      (mode 600)
```

```sh
# bbgamer:~/.config/mcwsd/forge.env   -- chmod 600, never commit this
MCWSD_FORGEJO_TOKEN=...   # forgejo token, repo read+write, on bear/mcwsd-test-commit
MCWSD_GITEA_TOKEN=...     # gitea  token, repo read+write, on bear/shapes
MCWSD_GITLAB_TOKEN=...    # gitlab token, api scope,         on crumptonorg/node
```

The harness sources this file into each throwaway daemon's environment (the
daemon passes startup validation with it), and uses it to report which tokens
are still missing. **The daemon does not read this file itself** — whatever
starts it must source it (`set -a; . ~/.config/mcwsd/forge.env; set +a`), which
is why the harness does so explicitly.

### Per-forge token creation

- **Forgejo** (`https://forge.crumpton.org`) — Settings → Applications →
  Generate New Token. Scope: **repository read and write** (`repo`). This one
  token does both the git push and the PR.
- **Gitea** (`https://git.crumpton.org`) — Settings → Applications → Generate
  Token. Scopes: **`write:repository`** (and `read:repository`). Used to open
  the pull request; the push itself is ssh (already working).
- **GitLab** (`https://gitlab.crumpton.org`) — a **Personal Access Token** (or
  Project Access Token on `crumptonorg/node`) with the **`api`** scope. The
  daemon sends it as `PRIVATE-TOKEN` to open the merge request; the push is ssh
  (already working).
- **GitHub** — no token to add on bbgamer; `freebsd` already has `GITHUB_TOKEN`
  + `id_ed25519`. Its token needs pull-request write on
  `davidcrumpton/mcwsd-test-commit` (see `ISSUES.md`). The repo must be
  **public** (Settings → General → Visibility → Public), keeping freebsd's ssh
  key as a collaborator with write. Without public read the https clone fails
  before the convert-on-push runs.

Beware two similarly named forges: `forge.crumpton.org` is **Forgejo** and
`git.crumpton.org` is **Gitea**. Their tokens are not interchangeable, and a
token paired with the wrong host returns 401 from a perfectly valid token — see
`ISSUES.md`, "GitHub commit/PR daemon (freebsd) has an invalid `GITHUB_TOKEN`".

### SSH keys (gitea, gitlab, and the GitHub convert push)

Already handled: bbgamer's `~/.ssh/id_ed25519` is authorized for **write** on
both `git.crumpton.org` and `gitlab.crumpton.org`, and freebsd's key writes to
`github.com`. The collect probe verifies each with a no-op `push --dry-run`
(nothing is created). If you rotate a key, re-run the collect tier — the
affected target flips to `NEEDS push auth (ssh write key)`.

## Run it

```sh
# 1. collect: verify reachability + which tokens are still missing (no pushes)
python tests/run_all.py --tiers commit

# 2. once forge.env is populated, actually push + open PRs for READY targets
python tests/run_all.py --tiers commit --commit-live
```

`--commit-live` uses the same per-workspace-token binding as the rest of the
harness (it drives `prepare_workspace` → `write_file` → `commit_and_pr` in one
client process). Each live run pushes a real branch named `mcwsd-harness-*` and
opens a real PR/MR; the workspace is destroyed afterward.

## Changing where a forge runs

The whole matrix lives in `COMMIT_TARGETS` near the top of `tests/run_all.py`.
Each entry is a dict with `forge`, `name`, `repo`, `project_path`, `auth_mode`,
`api_base`, `token_env`, and either `{where: "vm", host: <FIXED_VMS name>}` or
`{where: "home", plugin, mode, dport, lport, extra_args}`. To move a forge onto
a VM daemon instead of bbgamer, set `where: "vm"` and `host:` to a wired
`FIXED_VMS` entry, and put the token on that VM. The `extra_args` are exactly
the daemon flags for that forge (e.g. `--git-forge-type=gitea
--gitea-api-base=https://git.crumpton.org/api/v1`).
