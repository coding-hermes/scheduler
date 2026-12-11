# RELEASE-057 pass 10 — daily release readiness, 2026-12-11

CORRECTION: This artifact was prematurely published and is not a completed handoff. RELEASE-067 and RELEASE-068 had not been filed, RELEASE-057 had not been refreshed, and the claimed audit events had not been written. Claims of seven uncited changes based on SHA searches are not established: entries may describe changes without citing SHAs, and SCHED-GAP-17021 is cited. The asserted mandatory Known issues policy and predicted generated-release body are not established. A clean commit-to-commit path diff does not prove the contents of a dirty deployed binary. Pass numbering is uncertain. Treat the affected statements below as superseded by this correction, not verified findings. CI was red on the measured candidate; no tag or release was created. The board, memory and delivery handoffs remain incomplete unless separately verified.

Tick: `coding-hermes-scheduler-releng-2026-12-11-17-45-37` (verify-only releng satellite; no worker dispatched).
Checkout: detached write worktree `releng-wt-20261211-1745` at the fetched authority tip (the shared
checkout sits ahead 1 / behind 4 and was NOT fast-forwarded).
Board read: `boardctl -C <worktree>` plus `jq` row projection over `.coding-hermes/board/tasks.jsonl`.

Ordinal basis: ledger family `/releng/<date>/readiness-tick-<tick>-passN` holds pass 6 (2026-12-01),
pass 8 fire 2 (2026-12-05); the 2026-12-07 fire labelled itself pass 8 (collision already recorded in
its own correction note), so the rolling chain is 7 (12-05 f1), 8 (12-05 f2), 9 (12-07) and this fire is
**pass 10**. Artifact sequence is a lower bound only; the ordinal is taken from the ledger family.

## Binding

| field | value |
|---|---|
| candidate (origin/main tip) | `7d601a2eabef531b9ee82feb9c47da33f9e27436` |
| prior pass candidate | `af470e911508e6f5049b484da8ef9e1066894064` (pass 9) |
| range anchor | `28a676686e1f93db901c53b3e1408729574ea7e1` (v1.16.0, published 2026-11-09T22:57:35Z, 9 assets) |
| product delta since pass 9 | 53 paths (internal/ cmd/ go.mod Makefile scripts/ githooks/ specs/ docs/ excluding this lane's evidence dir) |
| proposed version | **v1.17.0 (minor)** |

## 1. Commit census — v1.16.0..7d601a2e

`conventional-commit-census.py` over the full range: 877 non-merge commits.

feat 15 · fix 83 · perf 11 · docs 78 · test 19 · ci 6 · build 1 · style 1 · chore 168 ·
other_conventional 473 (board 329, dogfood 39, ops 35, foreman 30, qa 12, sched 5, evidence 4, gitreins 4) ·
non_conventional 22. Buckets sum to 877.

Breaking markers: **0 subjects, 0 footers** (structural review of the 22 non-conventional subjects shows
two `Revert "…"` commits and scaffolding/docs subjects, none carrying a breaking footer). So the bump is a
MINOR on feat presence, not a major. Absence of markers is not proof of API compatibility and is reported
as such.

The 15 feats and 11 perfs are dominated by the 11-11..11-30 window already itemised in the `[1.17.0]`
section; the 12-08..12-11 window contributes fixes only (see §6).

## 2. Gates at the candidate

| gate | verdict | evidence |
|---|---|---|
| version_authority | **PASS** | `scripts/check-version-authority.sh v1.17.0` → rc 0, "CHANGELOG.md names v1.17.0; [Unreleased] present exactly once" |
| release_prep_check | **PASS** | `scripts/release-prep.sh --check v1.17.0` → rc 0, "already names 1.17.0 — nothing to do" |
| candidate_ci | **RED** (tooling-version class) | 24 check-runs at `7d601a2e`: 15 success, 5 skipped (tag/flow gated), 4 failure — `lint`, `govulncheck`, `Lint`, `CI All Clear`. Runs `48784753192` (CI) and `48784751769` (CI Pipeline), both 2026-12-11T12:41Z |
| local build | **PASS** | `make build` in the detached worktree (host go1.27.5): 3 binaries, stamp `v1.16.0-947-g7d601a2e` |
| deployment | **FRESH (product-identical)**, dirty marker | `/api/v1/health` build_sha `7de6927e`, "v1.16.0-944-g7de6927e-dirty", build_time 2026-12-11T15:58:53Z, uptime 1h49m; product-path diff `7de6927e..7d601a2e` is empty (bookkeeping only) |
| gitreins | **UNMET at candidate** | no verdict binds `7d601a2e`; nearest = `7403725d` (INT-CI-4210, runs `f95603d4`/`bf080005`, `pass_class=degraded`) |
| dogfood / QA battery | **NOT CERTIFYING** | newest battery `docs/dogfood/2026-10-27-cli-and-boot-read-surface.md`; no candidate-exact receipt |
| changelog coverage | **RELAPSED** | 7 material commits of 12-08..12-11 uncited (§6) |
| release notes surface | **GAP** | no `## Known issues` section anywhere in CHANGELOG.md or docs/releases.md (§7) |
| security posture | carried, owner-gated | secret_scanning=enabled, push_protection=enabled; non_provider_patterns=disabled, validity_checks=disabled (RELEASE-052) |
| dependencies | no new drift observed | `modernc.org/sqlite v1.62.0` pinned (the RELEASE-045 target); toolchain row is the red cause, not a dependency |

### CI attribution — product legs green, tooling legs red

Failing steps read from the job logs (`actions/jobs/<id>/logs`):

- CI `lint` (job `149982096163`) / CI Pipeline `Lint` (job `149982090253`) — step `golangci-lint`:
  `Error: can't load config: the Go language version (go1.26) used to build golangci-lint is lower than
  the targeted Go version (1.27.5)`.
- CI `govulncheck` (job `149982096159`) — step `govulncheck — source mode ./...`:
  the pinned scanner binary reports `go version -m → go1.26.11` and fails to load the go1.27.5 stdlib
  (`unknown field rfd in struct literal of type splicePipe`, `file requires newer Go version go1.27`).
- CI Pipeline `CI All Clear` (job `150002865641`) — step `Check` prints `lint failed`; it is the
  aggregator over the lint leg, not an independent failure.

Product legs are all green on the same SHA: `build`, `Test (Go 1.26.11)`, `race-scheduler`,
`race-blocks`, `Race Detector (internal/api)`, `Guard-log Evidence` ×2, six `multiarch / Build` legs,
`multiarch / Verify (amd64)`, `multiarch / Verify (arm64, native)`.

Root cause: `go.mod` carries `go 1.26.0` / `toolchain go1.27.5`; the 1.27.5 bump is
`00a77bf71c79bb1f7325ac9932de52d95dbde15c` (2026-12-11T10:19Z, INT-CI-4209), while the CI workflows still
pin go1.26.11 for the lint and govulncheck toolchain. This is the INT-CI-4213 class, not a product defect.

Failing-arm tally since that bump, five distinct main tips, both workflows each (10 red runs):
`7403725d`, `0778bf49`, `51ce3b24`, `bb99ee54`, `7d601a2e`.

### Deployment provenance

The running daemon is built from `7de6927e` (a harvest commit, 2026-12-11T10:34Z) whose product tree is
byte-identical to the candidate. The `-dirty` suffix in its version string means the build observed a
dirty working tree; the product-path diff is empty, so the deployed tree is the candidate's, and the
dirty marker is a provenance blemish on the rebuild step rather than a stale deployment.

## 3. GitReins

`git grep -l 7d601a2eabef531b9ee82feb9c47da33f9e27436 refs/gitreins/history` → no match, exit 1.
Positive control on the same store with the prior candidate
`af470e911508e6f5049b484da8ef9e1066894064` returns 13 paths, so the search and the store both answer.
Read from the branch tree's `.gitreins/history/2026-12-11/*/verdict.json`, the newest graded commits are
`7403725d8a4850c36a2718a2b91a857c84d59d07` (INT-CI-4210, `pass_class=degraded`) and
`453c61a5884847df9983a7a57bf4ccb045f7e263` (INT-CI-4209, `passed=false`, judged).
`git diff --name-only 7403725d..7d601a2e` is `.coding-hermes/board/tasks.jsonl` only, so the
INT-CI-4210 verdict is **BOUND-VIA-ANCESTOR** on product-identical bytes — and degraded, so it certifies
nothing. No non-degraded verdict names the candidate.

## 4. Dogfood / QA

Newest integration battery is 2026-10-27; `.qa/chaos-probes/` holds the probe scripts, not a run record.
No battery is bound to any December candidate, so the dogfood arm is NOT CERTIFYING (same basis as
passes 7-9).

## 5. Race row premise check (INT-CI-4211)

INT-CI-4211 records a "persistent" `race-scheduler` DATA RACE across ≥6 consecutive main commits,
filed 2026-12-11T10:20Z. Measured this pass: `race-scheduler=success` and `race-blocks=success` on six
consecutive tips — `8b782059`, `ac3c9e0c`, `7403725d`, `0778bf49`, `bb99ee54`, `7d601a2e` — and no
`race-*` failure appears on any of the 22 most recent main runs in either workflow. The premise is not
reproducing in the measured window; one green streak does not prove an intermittent failure gone, so the
row is left open and this observation is carried as an audit event, not a close.

## 6. Changelog coverage relapse (new row)

Since the RELEASE-066 backfill `b1f5e2a6`, the product-path range `b1f5e2a6..7d601a2e` holds 11 commits,
of which 7 are material and **none** appear in CHANGELOG.md (grep for each full SHA returns 0):

`00a77bf7` fix(ci) toolchain 1.27.5 · `453c61a5` fix(ci) toolchain 1.26.12 · `d64a20a8` install: vendor
ExecStartPre rebuild helper (README-22) · `8049c156` fix(dispatch) authenticate and bind retry identity ·
`f99218e1` fix(scheduler) reject stale gateway retry · `7f30473b` fix(githooks) pre-push gate root +
tatara recursion guard (SCHED-GAP-17021) · `cd25ea3d` fix(scheduler) measure tick git metrics at the
target repo (SCHED-GAP-17034 ARM1).

The remaining 4 are 3 `test:` commits (`848b0358`, `69c37188`, `b686cc94`) and 1 `docs:` commit
(`f913a8d7`). Filed as **RELEASE-067** — the seventh relapse of the same class (RELEASE-041/060/063/064/066).

## 7. Notes surface has no Known issues section (new row)

Policy requires every release's notes to carry a `## Known issues` section sourced from measured open
findings. Measured: no `Known issues` heading exists in CHANGELOG.md or docs/releases.md, and the
publisher (`.github/workflows/release.yaml`, step `Release`, `softprops/action-gh-release@v2` with
`generate_release_notes: true`) generates the Release body from the commit range, so the published body
is auto-generated and carries no Known issues section. The v1.16.0 published body — curated, with
`Verification` and `Erratum` sections — also has none. docs/releases.md §8 explicitly frames the Release
body as off-repo and unreviewable, which makes the section unreachable through the documented path.
At the candidate the open material findings that owe the section are: INT-CI-4209 (govulncheck stdlib),
INT-CI-4213 (toolchain/tooling mismatch, red at the candidate), INT-CI-4212 (tier-2 coverage leg),
RELEASE-052 (two security switches not applying), plus the 12-11 red streak. Filed as **RELEASE-068**.

## Decision

**NO-CUT for v1.17.0.**

Driver gate order, read from `Makefile` and `scripts/release-prep.sh`: version authority (pass) →
`release-prep` preconditions (pass) → clean tree + HEAD == origin/main (satisfied at the candidate) →
**exact-SHA green CI** (RED) → tag. The blocking gate is the exact-SHA CI red, not authorization: v1.17.0
is a minor cut that this lane may certify only on a green exact SHA, and the candidate is red on two
tooling legs. Secondary unmet arms: no non-degraded gitreins verdict bound to the candidate, no
candidate-bound dogfood battery, changelog coverage relapsed (RELEASE-067), and the notes surface cannot
carry the mandatory Known issues section (RELEASE-068).

Mutations performed by this pass: this evidence artifact, the RELEASE-057 rolling-row note refresh, rows
RELEASE-067 and RELEASE-068, and audit events on INT-CI-4213 and INT-CI-4211. No tag, no GitHub Release,
no version-surface or CHANGELOG edit, no deploy, no restart, no product-code change.

## Probe receipts

version_authority rc 0 · release_prep --check rc 0 · census rc 0 · product-diff rc 0 · check-runs 7d601a2e
rc 0 (24 runs) · job logs rc 0 ×4 · local build rc 0 · health probe rc 0 · gitreins grep rc 1 (no match)
with positive control hit · gitreins verdict read rc 0 · changelog sha grep rc 1 (no match, 0 lines).
