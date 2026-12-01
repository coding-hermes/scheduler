# Release readiness — coding-hermes/scheduler — 2026-12-01 (pass 6)

**Decision: NO-CUT.** The next release remains **v1.17.0 (minor)**, and the release-surface red has
changed class since pass 5: every product gate (build, lint, tests, race x2, govulncheck, multiarch
x9) is green at the exact product commit — the only failed job is the Guard-log Evidence
evidence-discipline gate (row **INT-CI-4202**, foreman-owned), whose remediation already exists on
disk. A second mechanical precondition re-opened: CHANGELOG coverage for `[1.17.0]` lapsed after the
RELEASE-060 close and is filed as **RELEASE-063**. No tag was created, no GitHub Release published,
no artifact built for publication, nothing deployed or restarted, no version surface modified.

- Tick: `coding-hermes-scheduler-releng-2026-12-01-19-43-38` (pass 6 of the rolling readiness chain)
- Ready-at: 2026-12-01T20:18Z (UTC measures below)
- Previous pass: `coding-hermes-scheduler-releng-2026-11-19-00-58-11` (pass 5, NO-CUT)
- Fire ordinal: ledger carries no pass/refire key for this tick id (the `/fleet/projects/...` key is
  schedulerd's own spawn event, written 19:44:44Z); no commit or carrier on origin/main names this
  tick id; no release published since v1.16.0 (2026-11-09). First fire; pass number = 6 by the
  `docs/release-evidence` lineage.

## Identity

| Item | Value |
|---|---|
| Repository | `coding-hermes/scheduler` (GitHub; client is `gh`) |
| Canonical checkout | `/home/kara/coding-hermes-scheduler/coding-herms-scheduler` (brief path exists as named) |
| Remote | `https://github.com/coding-hermes/scheduler.git` (single origin) |
| Baseline tag | `v1.16.0` → peeled commit `28a676686e1f93db901c53b3e1408729574ea7e1` |
| Current tip | `origin/main` `22e9b26f36686df45499ba55197496f36c235e17` (tree `14322e9ec9726aba9996fa1a2b62584caa1928d9`) |
| Product candidate | `5545919ce888c11482cf5d37d80fa3ffdd85e646` — `22e9b26f..5545919c` is a bookkeeping-only advance (`.coding-hermes/board/*`, `.coding-hermes/waves/*`, `.gitreins/tasks.yaml` only; 5 paths) |
| `v1.17.*` tag | absent from local and remote (`git ls-remote --tags`: 33 tags, newest v1.16.0) |
| Latest Release | `v1.16.0`, published 2026-11-09 — unchanged since |
| Prior certified candidate | `d2d8eef017e0970b88531966bf870f042777ddc9` (pass-5 structured field, confirmed by its committed artifact) |

The pass-5 structured candidate read matched its own append-only note, so no binding repair beyond
today's update is owed. All repository-owned commands ran in a clean detached worktree at
`22e9b26f` (`/home/kara/.hermes/cache/scratch/releng-v117-tip`), not the shared checkout (which
carries one foreign uncommitted edit to `.gitreins/tasks.yaml`; left untouched).

## Delta since pass 5 (d2d8eef0..22e9b26f)

Product paths changed materially (344 commits later; 201 non-bookkeeping paths, 183 compiled-build
surface files under `cmd/`, `internal/`, `scripts/`, `tests/`, `.github/workflows/`, Makefile, plus
CHANGELOG). The pass-5 receipts are therefore NOT carried; the census, version gates, per-SHA CI
query, gitreins scan, dogfood recency and deployment check were all re-measured at today's candidate. Three
pass-5 blockers closed since: RELEASE-062 (usageExit dropped, `a02c786f` 11-20, complete 11-20),
RELEASE-060 (changelog reconcile `86db92ce` 11-22, complete 11-22), RELEASE-061 (pinned govulncheck
gate `08c72d39` → merged `ba34862a` 11-22, complete 11-22); RELEASE-058/059/051 closed 11-20..11-22.

## Commit census and semver

Command: `python3 scripts/conventional-commit-census.py <repo> v1.16.0 22e9b26f`

| Bucket | Count |
|---|---|
| non-merge commits in range | **545** |
| `feat` | 12 |
| `fix` | 42 |
| `perf` | 11 |
| `docs` / `chore` / `ci` / `build` / `test` etc. | 184 |
| fleet bookkeeping (unrecognized types) | `board` 222, `dogfood` 39, `foreman` 30, `ops` 23, `qa` 9, `sched` 5, `evidence` 4, `gitreins` 4 |
| non-conventional | 14 (all board/evidence/PM receipts, named by the script) |
| breaking subjects / footers | 0 / 0 |

Sum check 545 = 545. Rule outcome: **MINOR → v1.17.0** (same conclusion as pass 5; no major, no
owner confirmation trigger). Subject-vs-path caveat: 3 of the 65 material-subject commits touch only
board/gitreins paths (`f991e389`, `dff5a1b5` — PERF-010 finding/landing-proof; `66473bbd` —
SCHED-GAP-17088 filing), leaving 45 material subjects that change product paths; 17 of the 65 are
SHA-cited somewhere in CHANGELOG today (see coverage section). Both checks leave the MINOR
conclusion unchanged.

## Gates at the candidate

| Gate | Evidence | Result |
|---|---|---|
| Version authority | `bash scripts/check-version-authority.sh v1.17.0` (worktree at 22e9b26f) | **PASS** rc0 |
| Release prep (check) | `bash scripts/release-prep.sh --check v1.17.0` | **PASS** rc0 — "already names 1.17.0 — nothing to do" |
| Product CI at 5545919c | Actions runs `46658378138` (CI) + `46658377086` (CI Pipeline), head_sha 5545919c | job level: `build`, `lint`, `Test (Go 1.26.11)`, `race-scheduler`, `race-blocks`, `govulncheck`, `CI All Clear`'s product legs, and 9 multiarch jobs all **success** |
| Guard-log Evidence at 5545919c | jobs 142680914182 / 142700066462 family | **FAIL** x2 — `guard-log-enforce: FAIL 5545919c ... non-board commit without guard-log evidence` → **INT-CI-4202** |
| CI All Clear at 5545919c | check-run 142700066462 | **FAIL** — meta gate consuming the Guard-log result |
| Push-CI at 22e9b26f | — | **ABSENT BY DESIGN** — board commits carried `[ci skip]` |
| Exact-SHA conclusion | per-SHA check-runs | **RED** at the product commit (policy gate only; product legs green) → cut blocked |
| Gitreins | `.gitreins/history` verdicts binding 5545919c | **BOUND but UNCOMMITTED** — runs `2a02bf9c` (gitreins task-complete re-grade of DOGFOOD-046 at 5545919c, `passed: true`, `pass_class: degraded`) and `9ec4f934` (tier-2 PASS minted pre-terminal) sit under the gitignored `.gitreins/history/2026-12-01/`; the Guard-log gate's evidence-file fallback greps only COMMITTED verdicts, so it cannot see them. 2a02bf9c's tier1 arm is a DEGRADED PASS guard with build/lint/tests skipped (board-only staging), so product verification rests on hosted CI at the same SHA — which is green on every product leg |
| Changelog coverage | v1.16.0..tip: 65 material commits; 17 SHA-cited in CHANGELOG; **48 uncited (45 touching product paths)** | **GAP** → **RELEASE-063** (recurrence of the closed RELEASE-060; the `[1.17.0]` section's own boundary note declares coverage only for the 17 cited commits) |
| Dogfood / QA | newest battery `dogfood-20261130T212624` + destination-policy pass (11-30) | **NOT CERTIFYING** — measured trees predate the 12-01 product commits; product-path delta vs 5545919c is nonzero, so the battery cites older heads, not the candidate |
| Deployment | live `GET /api/v1/health` (:9090) | **STALE** — `build_sha 536fcaeb` (built 2026-11-30T17:24:40Z, `v1.16.0-525-g536fcaeb`); product-path diff 536fcaeb..5545919c = 15 paths / 13 Go files (MCP base-protocol MUSTs, gateway_rate_limited retry window, queued-drain terminal stamping, no-hops 503 exclusion, guard-log gate). Posture note for the scheduler's own redeploy cadence; not a release blocker |
| Rel-GUARD-001 | forge tag-protection (unresolved since pass 4) | not gating this cut |

## No-cut decision and blocker order

Authorization: no owner gate applies (minor version, no breaking change; the prior ownership posture
in the rolling row stands). The cut is held by two mechanical preconditions, in release-driver order:

1. **Exact-SHA CI red — INT-CI-4202 (pending P1, foreman-owned).** Both push-CI workflows conclude
   failure at 5545919c purely on the Guard-log Evidence job introduced 11-29 (SCHED-GAP-17021 ARM1);
   INT-CI-4202's foreman_note already records this 13:37Z recurrence and says no duplicate row was
   filed — this lane corroborates, dispatches nothing, and did not develop. The in-scope remediation
   is evidence commit `git add -f .gitreins/history/2026-12-01/9ec4f934
   .gitreins/history/2026-12-01/2a02bf9c` so the gate's verdict-file fallback binds 5545919c (the
   script's own remedy line, SCHED-GAP-17098 contract (b)). The row's second arm (build flake
   `sql: database is closed` at 4f36b85b) is a documented teardown-race class the same tree passes
   locally (env-clean full suite, pre-merge 2026-12-01) and the run at the bookkeeping commit
   b888d5fe is green on the same legs.
2. **Changelog coverage — RELEASE-063 (new, P2).** 48 material commits landed after the RELEASE-060
   reconcile boundary and are uncited in `[1.17.0]`, including three genuinely user-visible feats
   (`0faaccc2` born-tag memory-fabric lane wake-ups; `e88588d6` gateway hang diagnostics capture;
   `736a3a27` destination migration apply/rollback + `4f74d276`/`ced29be6` group destination policy
   surface). Per RELEASE-060's precedent either the reconcile is closed before the cut or the gap is
   accepted explicitly in the release notes as the section's boundary note already does — that
   acceptance is an owner decision.

Everything else passes or is explicitly non-blocking. When INT-CI-4202's Guard-log arm is cleared by
an evidence commit (the next push-CI at the then-tip will run), the cut is
`make release-prep VERSION=v1.17.0` (already a no-op) + release-claim + `git push origin v1.17.0`,
with release.yaml building the 8 CGO-disabled binaries + SHA256SUMS.

## Mutation record

- Created **RELEASE-063** (P2) — the `[1.17.0]` coverage gap measured at 48/65 uncited.
- Appended an audit event to **INT-CI-4202** — the candidate-bound verdicts exist as files and need
  one `add -f` commit to clear the gate arm.
- Updated rolling row **RELEASE-057**: candidate `22e9b26f` (product `5545919c`), census, CI ids,
  gates, decision NO_CUT, blocker premises, pass-6 note appended.
- Committed this evidence document.
- **Not** done: no tag, no release, no `git push` of any release ref, no force-move, no version
  bump, no deploy or restart, no CHANGELOG edit, no code change.

## What unblocks the cut

INT-CI-4202's Guard-log arm cleared by a committed verdict binding 5545919c (one `add -f` commit,
verifying push), plus RELEASE-063 reconcile-or-explicit-accept. Then the cut is mechanical and fully
gated: version gates PASS now, all product legs green at the current product commit, release tooling
proven across v1.14.1..v1.16.0.
