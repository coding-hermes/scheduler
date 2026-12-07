# RELEASE-057 pass 8 — daily release readiness, 2026-12-07

Tick: coding-hermes-scheduler-releng-2026-12-07-15-45-48 (releng lane, foreman-direct evidence sweep, no worker dispatched).
Board read source: boardctl next/ready -C canonical checkout (board_read.py and scripts/ownership.py absent; canonical-owner-census staged instead). Local == origin/main (rev-list 0/0) at tick start.

## Re-anchored binding (changed since pass 7)

- Board tip: 1094400e40c966d609cc34f6b0782ffc28a39981 (origin/main, board-only above the candidate).
- New product candidate: af470e911508e6f5049b484da8ef9e1066894064 (tree a61bcfb7f42af55691e407fdce46123050e9f426) — 17 product commits since the pass-7 candidate 21f875f4 (16 non-merge + merge be27abf5), all in internal/ cmd/ .qa/ specs/ between 2026-12-05 and 2026-12-06. af470e91..1094400e is bookkeeping-only (verified by path diff: .coding-hermes/ and .gitreins/ only).
- Candidate composition: 16 new non-merge commits — 13 fix / 2 feat (two-tier load gate 1f881c4a; boot DB-integrity probe d30db182) / 1 test (af470e91); no breaking markers in subjects or bodies (fix + feat only) → proposed semver stays **v1.17.0 MINOR**.

## Gates at the new candidate (pass 8 measurements)

| Gate | Verdict | Evidence |
|---|---|---|
| version_authority | PASS rc0 | `scripts/check-version-authority.sh v1.17.0` — CHANGELOG names v1.17.0, [Unreleased] once |
| release_prep_check | PASS rc0 | `scripts/release-prep.sh --check v1.17.0` — "already names 1.17.0 — nothing to do" |
| candidate_ci | RED (evidence-trailer class) | 24 check-runs at af470e91: 19 success, 2 skipped (tag-gated), 3 FAILED = Guard-log Evidence x2 + CI All Clear. All product legs (build/lint/race/cross-builds/govulncheck legs) green. Failures are missing Guard-Run/Evidence-Run trailers on the merged wave commits — the INT-CI-4202 class, not a product defect. Candidate-bound verdicts exist on disk: QA-CHS-192 9382ed356de2 tier1-only, QA-CHS-187-R2 2eb01272 tier1-only, QA-CHS-198 81e425a3 degraded — none were force-added in-tree at the graded tip. |
| head_ci | GREEN (resolved pass-7 blocker) | CI + CI Pipeline both success at 1094400e 2026-12-07T15:43:39Z (run at gh headSha 1094400e); RELEASE-065 closed, QA-CHS-209/210 settled pending→complete via bc71da83/320e29c0. |
| changelog_coverage | RELAPSED after RELEASE-064 close | RELEASE-064 closed at 396d15c4 (22 of the pass-7 relapse cited). New uncited material commits since 396d15c4 through af470e91 (~11 of 16; grep of CHANGELOG for QA-CHS-187-R2/192/195, README-20, DOGFOOD-035, SCHED-GAP-16985/17023/1763, QA-CHS-209/210 all return 0; SCHED-GAP-16931/17015/17035/1706 cited) → successor row RELEASE-066 filed. |
| gitreins | UNMET at candidate | Verdicts binding af470e91 are tier1-only (QA-CHS-192 ed356de2, QA-CHS-187-R2 2eb01272) or degraded (QA-CHS-198 81e425a3); one stale FALSE verdict for QA-CHS-187-R2 (5fcd9056, graded e1174d79) is superseded by 2eb01272. No non-degraded verdict names af470e91. |
| dogfood_qa | NOT CERTIFYING | Newest full battery predates the 12-05/12-06 product wave; no candidate-exact receipt exists (same classification basis as pass 7, candidate moved again). |
| govulncheck | PASS at candidate (via hosted legs) | govulncheck job included in the 19 successful product legs at af470e91 (no separate failure). |
| deployment | STALE RESOLVED — FRESH | Daemon rebuilt+restarted 2026-12-07T15:40:44Z: /api/v1/health build_sha=6ae31fb8 version=v1.16.0-799-g6ae31fb8. `git diff --name-only af470e91..6ae31fb8` = bookkeeping-only, so the running binary hosts the candidate product tree. The pass-7 "132 paths behind" posture is resolved as of this fire. |

## Blockers (each filed as its own row)

1. **INT-CI-4207** (new): Guard-log Evidence x2 + CI All Clear RED at candidate af470e91 — the merged product commits (12-05/12-06 wave + QA fixes) carry no Guard-Run/Evidence-Run trailers, while tier-1 verdicts graded at af470e91 already persist in .gitreins/history/ (ed356de2, 2eb01272, 81e425a3). Same remediation class as closed INT-CI-4202: force-add the verdict bundles in a board-only commit or re-land the product tips with trailers.
2. **RELEASE-066** (new): changelog coverage successor to RELEASE-064 — ~11 material commits from the 12-05/12-06 product wave (QA-CHS-209/210/192/187-R2/195, SCHED-GAP-16985/17023/1763, DOGFOOD-035, README-20) are citable in [1.17.0] but uncited at sha or description.

## Resolved since pass 7 (verified in-tree / live this pass)

- HEAD CI red (board-vocab QA-CHS-209/210): RESOLVED (green CI at tip; rows settled; RELEASE-065 + INT-CI-4206 closed).
- Deployed binary stale (132 product paths behind): RESOLVED (fresh 15:40Z build on the candidate tree).
- RELEASE-064 changelog relapse of the pass-7 22: RESOLVED by 396d15c4 (closed); a NEW relapse window opened after its close.

## Decision

**NO-CUT for v1.17.0.** Candidate is product-green (19/19 product legs, govulncheck clean) but carries two mechanical preconditions (INT-CI-4207 evidence trailers; RELEASE-066 changelog backfill) plus standing gitreins/dogfood arms that bind no non-degraded verdict to af470e91. No tag, GitHub Release, version surface, changelog edit, deploy, restart, or product code change was performed by this pass; the only mutations are this evidence artifact and the two blocker rows. Census substitution disclosed as in pass 7: repo scripts/conventional-commit-census.py absent; commit-type identity derived directly from the subject prefix set of the 16-commit product range.

Sweep probes all executed with individual exit codes captured: version-authority rcB=0, release-prep rcC=0, changelog grep rcA=0, gitreins walk rcD=0, proofs listing rcE=0.
