# Git hooks — pre-commit chain and the push-time guard gate

The repo ships **tracked** git hooks under `githooks/` and an installer for the
heavy Tier-1 chain in `scripts/install-hooks.sh`. Together they make the
referee (gitreins guard + lint + board rules) hard to skip silently.

| Hook | Path | Covers | Installed by |
|------|------|--------|--------------|
| `pre-commit` (tracked) | `githooks/pre-commit` | board-commit guard (fail-closed), then chains the common-dir Tier-1 hook when present | `git config --local core.hooksPath githooks` |
| `pre-commit` (Tier-1) | `<git-common-dir>/hooks/pre-commit` | gitreins guard, lint-guard, policy deploy-hash | `./scripts/install-hooks.sh` |
| `pre-push` (tracked) | `githooks/pre-push` → `scripts/pre-push-guard.sh` | refuses a push whose range contains a non-board commit with no guard evidence | `git config --local core.hooksPath githooks` |

## Why a push-time gate

Commit `837005ef` (2026-11-15) reached `main` through
`git commit --no-verify` with zero guard logs. The pre-commit chain is the
fleet's audit trail, but it is skippable — and nothing downstream noticed.
The push-time gate closes the ordinary `git push` path: the exact commits a
push would upload are classified **before** they leave the clone, using the
same classifier CI runs (`scripts/guard-log-enforce.sh`), so the local gate
and the CI backstop cannot drift.

Classification (delegated to `scripts/guard-log-enforce.sh`):

- merge commits, empty diffs and empty push ranges are skipped;
- commits whose changed paths are only `.coding-hermes/`, `.gitreins/`,
  `docs/` or `*.md` are **exempt** (board/`[ci skip]` bookkeeping);
- every other commit needs either
  - a `Guard-Run: <run-id>` / `Evidence-Run: <run-id>` trailer in its **final
    paragraph** (the same marker CI checks), or
  - an in-tree `.gitreins/history/<date>/<run-id>/verdict.json` whose
    `"commit"` field binds the commit's full sha.

The gate is offline and cheap: it runs `git rev-list`/`git log`/`git
diff-tree` over the proposed range and nothing else. It never runs Go tests
or the lint suite (measured ~0.3 s for a one-commit push).

## Enable per clone (opt-in)

```bash
git config --local core.hooksPath githooks
git config --get core.hooksPath        # verify: githooks
```

`core.hooksPath` is clone-local config, so this affects the clone and its
linked worktrees (all worktrees share the config). It is deliberately **not**
activated by cloning or building: a contributor who has not opted in keeps
the default git behaviour, and the CI `guard-log` job remains the
authoritative backstop.

For the full Tier-1 pre-commit chain (gitreins guard, lint, policy hash), also
install the common-dir hook once per clone:

```bash
./scripts/install-hooks.sh          # writes <git-common-dir>/hooks/pre-commit
./scripts/install-hooks.sh --check  # verify without writing
```

`make hooks` performs the `core.hooksPath` step only and prints both
instructions.

Disable (temporarily, e.g. while bisecting unrelated history):

```bash
git config --local --unset core.hooksPath
```

If the git common dir already has a `hooks/pre-push` (for example the tatara
`ci-prepush` hook), `githooks/pre-push` chains it after a passing gate — opting
into this gate does not silently disable an existing hook.

## Recovery when the gate refuses

The refusal names every offending commit and prints the exact recovery:

```bash
# 1. Run the guard on the commit's tree and capture its run id.
gitreins guard

# 2. Amend the commit so its FINAL paragraph carries the run id
#    (the .gitreins/history/<date>/<run-id> dir name, or the guard log id):
git commit --amend   # add a final paragraph:  Guard-Run: <run-id>

# ...or commit the run's verdict file whose "commit" field binds the sha:
# .gitreins/history/<date>/<run-id>/verdict.json
```

Never work around a refusal with `git commit --no-verify` or
`git push --no-verify`; report the refusal as the tick outcome instead.

## Deliberate override (named, logged)

Board-only commits never need this — they are exempt by path. For the rare
non-board bookkeeping push that legitimately cannot carry a guard run:

```bash
CODING_HERMES_SKIP_PUSH_GUARD="<reason>" git push ...
```

- An **empty or whitespace-only** reason is refused.
- A named reason lets the push through, echoes it, and appends one audit line
  — UTC timestamp, ref, offending commit(s), reason — to
  `.gitreins/logs/push-guard-override.log` (gitignored). Override the path
  with `CODING_HERMES_PUSH_GUARD_LOG`.

## Tests

```bash
bash tests/test_pre_push_guard.sh
```

The battery builds a throwaway clone plus a bare `origin`, enables the hook
exactly as above, and drives real `git push` invocations: RED (unguarded
product commit refused, sha named, remote branch absent), GREEN (guarded
commit allowed), an unguarded update to an already-pushed branch (refused,
remote tip unchanged), board-only exemption, empty override (refused), named
override (allowed, logged), ref deletion (skipped), and chaining of an
installed common-dir pre-push hook. It is also stage 4 of
`scripts/check-invariants.sh`.

## What this does NOT cover

- **`git push --no-verify`** (and `git commit --no-verify`) skips local hooks
  entirely. No client-side hook can prevent that. The CI `guard-log` job
  (`.github/workflows/ci.yaml`) is the non-skippable backstop for pushes to
  `main`; this local gate is defense-in-depth so the ordinary path cannot
  silently skip the referee.
- **Force-push / history rewrite**: the gate classifies commits in the range
  the local ref proposes to upload. It does not re-audit commits already on
  the remote, and it cannot see a server-side ref update. CI classifies the
  pushed range on every `main` push.
- **Forged evidence**: a fabricated `Guard-Run:` value that parses as an id
  passes locally (the authoritative form is marker-based, exactly like CI —
  `GUARD_LOG_REQUIRE_LOCAL=1` exists for checkouts that hold the run
  artifacts). A `verdict.json` binding is sha-exact and is not forge-proof
  either; trust in the marker is unchanged from the pre-existing CI gate.
- **Non-push transports**: commits landed by a process that does not invoke
  the pre-push protocol (e.g. a forge-side merge) are covered only by CI.
