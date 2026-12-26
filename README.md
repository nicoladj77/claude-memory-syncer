# memsync

Keeps Claude Code memory in sync across machines. Built for one person working on a Mac, on Windows, and inside WSL on the same Windows box.

It handles two different things in two different ways:

| Memory | Where Claude Code keeps it | How memsync syncs it |
| --- | --- | --- |
| Global instructions | `~/.claude/CLAUDE.md`, `~/.claude/rules/*.md` | Two-way file mirror between `~/.claude/` and `global/` in the repo |
| Per-project auto memory | `~/.claude/projects/<slug>/memory/` | Redirect: each project's `autoMemoryDirectory` points into the repo, so Claude reads and writes there directly |

The repo is a private git repository cloned to `~/.claude-memory-sync` on every machine. Projects are identified by their git remote (`github.com/owner/repo`), not by their path, so the same repository shares one memory set wherever it is checked out.

## The hard part: merging histories that diverged

If machines were used separately for months, each has its own version of every project's memory. memsync does **not** guess. The one-time reconciliation is three explicit steps:

1. `memsync import --all` on every machine. Snapshots each machine's memory into `staging/<key>/<host>/`. Lossless, cannot conflict, stamps every file with the time it was last written.
2. `memsync reconcile <key>` (or `--all`) on any machine. A mechanical pass collapses identical files; then Claude (`claude -p`, your subscription) proposes decisions per file: keep, merge, supersede, drop, or needs-review. Every drop must quote the newer evidence. A large project is split over several calls, with files that share a topic word kept in the same call so they still get compared. A decision that does not hold up — a file claimed twice, a merge with no content, a drop with nothing quoted — is repaired to the safest reading and reported as a warning rather than throwing the answer away; files no decision covered are kept unchanged. The result is a report plus a proposed tree; nothing goes live.
3. Read `reconcile/<key>/REPORT.md`, edit `reconcile/<key>/proposed/` if you disagree, then `memsync reconcile <key> --apply`. Warnings block `--all --apply`, so anything that was repaired waits for you.

After that, `memsync adopt --all` switches Claude to the shared directories and hooks keep everything in sync.

## Install

Requires `git` on every machine. `claude` is needed only for the reconcile step.

```sh
brew install go          # Mac, once
make dist                # builds dist/memsync-<os>-<arch>
```

Copy the right binary to each machine:

- Mac and WSL: `~/.local/bin/memsync` (make sure `~/.local/bin` is on `PATH`)
- Windows: `%LOCALAPPDATA%\memsync\memsync.exe` (add that folder to `PATH`)

## Rollout

Create an empty private repo on GitHub first, e.g. `claude-memory`.

```sh
# 1. every machine (Mac, Windows, WSL)
memsync init --repo git@github.com:you/claude-memory.git
memsync import --all

# 2. any one machine, after all imports are pushed
memsync reconcile --all          # writes reconcile/<key>/REPORT.md for each project
memsync reconcile global         # same for CLAUDE.md + rules
#    ... read the reports, fix anything under "Needs your attention" ...
memsync reconcile --all --apply
memsync reconcile global --apply

# 3. every machine
memsync adopt --all
memsync doctor
```

If `import` reports a project as `_unresolved/<slug>` its folder no longer exists on that machine. Re-run with `--map <slug>=github.com/owner/repo` so it joins the right project.

## Day to day

`init` installs four hooks in `~/.claude/settings.json`:

| Hook | What runs |
| --- | --- |
| `SessionStart` | foreground sync, then auto-adopt the current project if it has a git remote |
| `UserPromptSubmit` | background sync, at most every 5 minutes |
| `Stop` | background sync, at most every minute |
| `SessionEnd` | background sync |

Sync is: commit, fetch, merge, push. Offline is a no-op. Merge conflicts never reach Claude: `MEMORY.md` indexes are unioned and deduplicated, topic files keep the newer `modified` timestamp, and the losing version is saved under `conflicts/<time>-<host>/` in the repo.

Useful commands:

```sh
memsync status            # what is live, staged, or not adopted yet
memsync doctor            # git, claude, remote, hooks, conflict markers, index limits
memsync sync              # manual sync
memsync staging prune     # delete snapshots whose project has been applied
memsync hooks uninstall   # remove the hooks
```

The reconcile step runs `claude -p` with the same `CLAUDE_CONFIG_DIR` memsync sees. Set `MEMSYNC_CLAUDE_CONFIG_DIR` to point the model call at a different config dir (empty value = the default `~/.claude`), for instance when memsync itself runs under a test config dir.

Logs: `~/.claude/memsync/memsync.log`. Backups of every memory directory moved by `adopt`: `~/.claude/memsync/backup/`.

## Layout of the memory repo

```
global/CLAUDE.md, global/rules/**      mirrored to ~/.claude/
projects/<host>/<owner>/<repo>/        live memory dirs Claude writes to
staging/<key>/<host>/                  per-machine snapshots awaiting reconcile
reconcile/<key>/REPORT.md, proposed/   pending proposals
conflicts/<time>-<host>/               losing sides of sync conflicts
```

## Notes

- The clone must be at the same `~`-relative path on every machine, because the path is written into each project's `.claude/settings.local.json`, which Windows and WSL share when a checkout lives under `/mnt/c`.
- `adopt` adds `.claude/settings.local.json` to the repo's `.git/info/exclude` so it is never committed.
- Windows and WSL are separate Claude Code installs with separate `~/.claude`; each needs its own `init`.
- Claude Code loads only the first 200 lines or 25 KB of `MEMORY.md`. `status` and `doctor` flag indexes over that limit.
