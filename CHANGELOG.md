# Changelog

All notable changes to the Coding Hermes Scheduler.

## How to read this file

Each release heading carries its **tag** and the **commit range** its body was
derived from, so any line here can be checked against the repository:

```sh
git log --oneline v1.2.0..v1.3.0        # the range cited under the heading
git rev-parse v1.3.0^{commit}           # every cited tag resolves to a commit
```

Every tag in this file is an **annotated** tag object (`git cat-file -t v1.3.0`
→ `tag`).

**Level of detail.** The `v1.0.0..v1.1.0` range carries **1117 commits** (427
board rows, 349 chore/bookkeeping, 57 foreman ticks — the fleet's own
operational traffic). That range is summarised *by category with the row ids
named* and the range cited, rather than listing every commit; the smaller ranges
(1/167/36 commits) are listed at commit-subject level. Routine bookkeeping
(`board:` rows, `foreman tick`, `chore(gitreins)`, `Merge`) is never itemised —
only counted.

**Scope note.** The entries for v1.1.0, v1.1.1, v1.2.0, and v1.3.0 were
reconstructed on 2026-09-20 from real commits and real tags. This file had been
frozen at 2026-08-04 (`167cc99d`) while those four releases shipped; their
GitHub Release notes existed only on the Release objects, off-repo and outside
review. Nothing below is invented — every line traces to a commit subject or a
range cited under its heading. The rollover itself is done by
`make release-prep VERSION=vX.Y.Z`; see `docs/releases.md`.

## [Unreleased] — 2026-11-28

### Features
- scheduler: the tick-deadline ceiling and the base tick timeout default are raised 4h -> 6h and 2h -> 6h (flag default, `SCHEDULER_TICK_TIMEOUT` documented default, `WaveTickTimeoutCeiling` config validation, the runtime `waveTickTimeoutCeiling` clamp, and the S12 §4.3 contract) by owner directive 2026-11-30: the 3h wall was measured killing spawns with landings complete and judges pending, and the goal is more work per tick. Values above 6h are still rejected at config validation and clamped at the resolver, so the tick-immortality property is unchanged.
- scheduler: an APPROVED deploy-group `destination_policy` is now authoritative for tick delivery instead of stored-and-ignored. On every tick report and timeout alert the daemon resolves the project's owning group and either delivers to the approved destination, INHERITS it when the lane has no target of its own (lane inheritance), or refuses with a sanitized `DEST-DRIFT` / `DEST-CONFLICT` / `DEST-UNAPPROVED` / `DEST-INVALID` line (one per project per UTC day). No approved policy — or an unreadable groups file — leaves delivery byte-identical to before, so existing lanes are unaffected. Addresses SCHED-GAP-17084.
- cmd: add `destaudit`, a read-only fleet audit that classifies every lane against its group's approved destination (the same decision the daemon applies), printing each distinct destination as a `T<n>/<sha256:8>` reference rather than a chat id, and exiting 1 when any lane would be refused. Addresses SCHED-GAP-17084.
- scheduler: the destination preview is now actionable — `POST /api/v1/groups/{name}/deploy` accepts `destination_apply` (apply an ALREADY-APPROVED migration to the affected lanes, all-or-nothing, re-validated against the current store, no write at all when there is nothing to move) and `destination_rollback` (restore the captured prior targets, refusing when nothing is captured, when the digest names another migration, or when a lane changed since). Both go through the existing writers — `database.UpdateProject` for the lane target and the deploy-block store for the change ledger in groups.jsonl — and each appends an auditable record (actor, RFC3339 time, plan digest, prior→new references) that renders destinations only as `<sha256:8>`. Stale plans are refused rather than applied, mid-batch write failures are compensated, and `schedulerd`/`destaudit` now print a sanitized `policy_fingerprint` so two nodes with different groups files are comparable (there is no sync path — the file is the source of truth). Addresses SCHED-GAP-17084.

### Fixes
- api: replacing, withdrawing or redefining an existing destination approval now logs `DEST-OVERWRITE` naming which part of the approval moved (without quoting a destination), because rewriting an approval re-routes every lane the group owns. Addresses SCHED-GAP-17084.

## [1.17.0] — 2026-11-11

### Features
- ops: add `retention-deferrals`, a copy-only cleanup tool for the `deferrals` audit table. It uses a conservative 14-day retention window, accepts `--retention 0` to keep rows forever, deletes in bounded batches with an optional pause, and runs `VACUUM` only on the new copy so the live scheduler database is not modified. The report includes rows and payload sizes before and after pruning, plus a silent-regrowth check for rows older than twice the configured window. Addresses PERF-007 — `05253993f4ebc4003274eb7d8b40994d2dc84fbe`, `a86b16bf99a54aa3ab86375e6e188de803f55b10`.
- scheduler: an operator-approved restart now preserves the tasks waiver by recording `operator_restart` on the project while retaining a failed terminal tick row for lifecycle accounting. Graceful shutdown, drain timeout, crash/startup reap, and systemd restart effects are documented so operators can distinguish a restart from a lane-attributable failure. Addresses SCHED-SHUTDOWN-001 — `97d0b82205b26837ef0848fe5bc844ce032608ef`, `405ba9c4754799fb73d5172cb89e4ab1dfcc6312`, `4018dbd2dab859d0fd16e0375bec50d13a783dba`.
- dispatcher: `scheduler-dispatch` can now take its send configuration from a TOML config file (`--config <path>`, env `SCHEDULER_CONFIG`) — the Crier relay URL and the reply inbox id (`[crier].url` / `[crier].reply_to`, also `CRIER_URL` / `CRIER_REPLY_TO`; flags still override). The reply inbox id is now required, and the reply target and rendered directive text travel on the dispatched work item as named `reply_to` / `text` fields, so downstream consumers correlate replies and lane/board/workdir in work-item terms instead of parsing them out of the directive prose. Addresses SCHED-GAP-16983-A — `b8fd3c42c32dd6e46b5e9ca2ce1195bd43a35f49`.
- scheduler: tasks-mode lanes whose board has no dispatchable work are now cheap-skipped at admission instead of paying a full spawn evaluation, and the skip fires only on positive proof that nothing is actionable — a row counts as non-actionable only when it is blocked by an unmet `depends_on`, owner-gated, in-flight/claimed, terminal, or a perpetual fixture. Missing acceptance criteria, an unknown status or row shape, an unreadable or absent board, and parse errors stay actionable (deliberate fail-open), so an evidence gap can never starve a lane, and a legitimate elapsed-cooldown wake still admits. Addresses SCHED-GAP-17007-M1 — `0197ef25aa92a9f6f7d8286b42e635685fcf39e0`, `80e8361abf5e67793399a93497b8bf26425f4bd8`.

### Fixes
- scheduler: a gateway HTTP 429 self-saturation is now deferred as a rate-limited tick rather than counted as a lane failure, its visibility is preserved in availability events, and the production concurrency gate that triggers it is exposed in `/api/v1/status` so operators can see whether an admission is being held back by the limiter instead of by the lane. 503, 500, and 401 behavior is unchanged. Addresses SCHED-429-001 — `8d3be7f6945705e3c030d3c642877a5c041001eb`.
- scheduler: a readable board wake with no workable rows now emits its wake event but skips forced evaluation; unreadable or unknown board state remains fail-open and still evaluates, while actionable rows retain the existing wake behavior. Addresses SCHED-BOARDWAKE-001 — `233fcf28bd6de80fa2178d0e8a5bd42ab3649175`.
- scheduler + ops: gateway "too many concurrent runs" refusals (the admission limiter rejecting a session before a lane session exists) no longer move a lane's consecutive-failure counter — the exact refusal phrase is classified as `gateway_transport` on both the raw and later-wrapped error surfaces, and `ops/repair-consecutive-failures.py` repairs counters already inflated by the old classification on live scheduler databases. Addresses SCHED-FAILCNT-001 — `384fafec03cff6cee78f8322a841554c5a1de4e6`.

### Performance
- scheduler: restate the `/api/v1/status` warm-read performance bar at current scale as p99 <= 400 ms, calibrated at 104,233 ticks and 204 enabled projects, with recalibration required after 25% tick growth or 10% enabled-project growth. The historical 100 ms bar remains recorded rather than silently re-labelled. Addresses PERF-001-R3-R4 — `00430d6bf7b9f5abba96e31145267ec2957139c9`.
- dashboard: migration 89 adds `idx_ticks_created` so the Observatory's time-window query can seek by `ticks.created_at` instead of revisiting the full tick history. Addresses PERF-008 — `b01954ad612b4a740bf8db184691fbac1109880`, `c8fac45c367e10927801ade41134791863028819`.
- API: migration 89 adds `idx_ticks_spawned`, and the tick-list query orders by `ticks.spawned_at` rather than the `COALESCE` projection alias, allowing SQLite to use the index without changing the response rows or ordering. Addresses PERF-009 — `45a1b4cfd4558fdc0d74530c1a22ba90bcc88a2f`, `ffff71752ba00fbe90a355b232487c6173e7bfb0`, `4854241ef186e57ff38dc1d4218472e4d5f302e5`.

### Landed after the 1.17.0 boundary (coverage backfill)

The material commits below landed on `main` after the RELEASE-060 reconcile drew the [1.17.0] boundary and were not cited when this section was written. Each is named here by full SHA so the section accounts for every `feat`/`fix`/`perf` commit in `v1.16.0..22e9b26f`; user-visible feats among them are the born-tag memory-fabric lane wake-ups (`0faaccc2`), the gateway hang diagnostics capture (`e88588d6`), and the destination policy inventory/apply/rollback trio (`736a3a27`, `4f74d276`, `ced29be6`).

- fix(scheduler): stamp operator shutdown ticks aborted — `837005ef50ca3b8db72b3064bd22fbc31d7774f9`
- perf: recalibrate status latency bar at current scale. Addresses PERF-001-R3-R4. — `4923aa960e4bf3f95331a04d7062742135d9274a`
- fix(scheduler): preserve aborted shutdown semantics — `a3ff734c323fcb8107f30a31240a5528cb071e48`
- fix: complete PERF-007 retention acceptance — `75a680402c3b6ab9763aba0491fbbc67063617b3`
- fix(scheduler): surface aborted resume failures — `062be060f1e7b883f3cc405dbec0f749c9efbc22`
- fix(scheduler): closed failure_reason vocabulary for dry ticks (SCHED-430) — `308829d500675ed8f832fa2f2a5c152b8fdb7582`
- feat(lanehook): {session} placeholder for the tick's Hermes session id (SCHED-431) — `90465a9a737e2b673ad32b99d22d97f91442f81d`
- fix(scheduler-query): accept flags interspersed with positionals — `--all <op> --daemon-url URL` and the reverse order both parse as documented. Addresses SCHED-GAP-16932. — `60a300519b87815a5e6a8898a2daf7086e9b70c8`
- fix(scheduler-query): missing flag value fails with the message alone, no help dump — `d2d8eef017e0970b88531966bf870f042777ddc9`
- feat: wake coalescing — dry_run/no_changes lanes skip board-wake re-ticks for a coalesce window (default 1x cooldown_s, config-overridable) — `d359397196a93777d8b8f2cd9f5236cab52ad4c8`
- feat: smaller default family template — onboarding mints foreman+qa+sync+docs by default, other satellites on demand. Addresses SCHED-GAP-1765. — `1069a11a72f8d70fda597304157a01c970d43574`
- feat: dry_run reason-code vocabulary on every concluded tick — closed vocabulary with raw-signal unknown, deadline liveness rule, explicit tokens_out, annotated Oct 10-12 repair pass. Addresses SCHED-GAP-16947. — `95d60adc567b83fa84ce9b1d0a6f80dc9e7ba0c6`
- fix(ci): drop orphaned usageExit from scheduler-query — CI lint red since 11-18 — `a02c786fdb165eb9e4349e19f3bb0b2a74452b31`
- fix(api): validate wake body shape before the disabled-project 409 (REV-006) — `80efee33227981303395f310e3ab1ef527eea7db`
- fix(scheduler): busy-lane wake retry backs off 5m and throttles skip/fired events (REV-003) — `87cc593f439bd0115ff1cc53abd4b097e3a9a03c`
- fix(wakes): observe the spawned tick before settling - a deferred/failed verdict keeps the occurrence (REV-004) — `c622c7073b03b89cb472c6d3c62b7a7eac39cc1f`
- fix: route fallback-hop completions through the instant-one-shot gate — `8664cf904447e74b2d178c52e5698b8a0f3fc3b3`
- fix(scheduler): resolve gateway-completed measurement workdir via repo_url (SCHED-GAP-17044) — `b2baadda3d83003ab300ff628e54ef94323839e6`
- fix(scheduler): resolve push + code/board split workdir via repo_url (SCHED-GAP-17045) — `153304f2db4116d8db604b85a79b11f523f0e9d3`
- fix(api): DOGFOOD-031 bound negative cooldown_s on project create/update (400 naming the field); document cooldown_s:0 — `aea8ec3defd14f502af155e39d5f1cd639fe35a1`
- fix(scheduler): SCHED-GAP-1762 tool-active turns count as progress in the per-turn idle gate — `806ac4567b2d114d9f52191c63b9870b16ea941f`
- feat: add read-only destination inventory. Addresses SCHED-GAP-17083. — `ced29be6f33d7a4fbfb8b50262b48d425449d6fb`
- feat: persist group destination policy and preview. Addresses SCHED-GAP-17083. — `4f74d276bfeac91ffa5d5fcfac4f13f8fa52390c`
- feat(scheduler): apply/rollback an approved destination migration, and prove the applied state survives a fresh process. Addresses SCHED-GAP-17084. — `736a3a2763bf691aaf7c7dc251517a32929f090e`
- perf(db): PERF-010 expression index for metricsEscalations — `8f438dfe8030c4ca5208d9f1ec77a9504f52eb12`
- fix: make queueprobe visible to default lint — `df8ca8e74141e14f5fce89cbc099e544e559b3a3`
- fix: align fleet_status description with payload — `73398aa9f0e5c3d5c6fc2a5aa841b1ba4e424fb7`
- fix: satisfy contract test lint — `338d0e4c7285bc5f4788ea85516fb431044acd5d`
- fix: exclude lanehook PRE-hook vetoes from per-project failure rates. Addresses SCHED-GAP-17088. — `872a2a9942834633bf73b10609f79e7320597ac4`
- fix: correct nil gateway deferral logging. Addresses DOGFOOD-038. — `803c158497cffff7be6019ccc0a1b17bb08289dc`
- fix: sanitize MCP destination policies. Addresses SCHED-GAP-17087. — `c279d804860561440d742dad2a8a899be0cf960f`
- fix: persist selected rows across abort resume — Addresses SCHED-GAP-17022 — `6c078a7ccf85e6247e6e67e58e5787b0be2ae971`
- fix: wake-table admission pre-checks >=1 ready row before spending a spawn. Addresses SCHED-GAP-17039. — `25162255a7441a7ab48105efd890e7879811a79c`
- fix: discriminate failure cause in tasks post-failure pacing — host-caused failures park on the short floor, not the full cooldown. Addresses SCHED-GAP-17036. — `441cc194f481d0604bba402ef98e60d61908c8ee`
- fix: harvest stranded board rows at tick finalization. Addresses SCHED-GAP-17041. — `5668558fbb772a90e1ef2ffab7c98df9eb236186`
- feat(admission): cheap-skip tasks-mode lanes at admission; event watermark stasis; window-based dry-run suspension (SCHED-GAP-17007) — `29a2edd114c193eb61ccc97b78159c5efd72117b`
- fix(scheduler): parse string-error gateway envelopes and cap raw-body error detail (DOGFOOD-036) — `5da59fa6b73a3057b56b31679437de124e2e4b36`
- fix(scheduler): never respawn a delivered tick on gateway retry exhaustion (SCHED-GAP-17038) — `480555010fccc74358d4b728e5de54ad3d5d2640`
- feat(scheduler): capture gateway hang diagnostics — `e88588d6898a8d466c3a0b5b7368e9b9791076a0`
- fix(spawn): routing outcomes open ZERO circuit pairs — no-hops storm (SCHED-GAP-17091) — `7d8a62e4737098e89d3a446d07df476c369546dc`
- fix(sync): boot with no DuckBrain credential logs one line and disables sync (SCHED-GAP-17014) — `fbdc760fef72734725276364bb13b3a61c5923a0`
- feat: born-tag scheduler lanes with memory-fabric bindings — mount project memory at initialize. Addresses SCHED-TAG-001. — `0faaccc2a8bc31667cf4866a5b051f9974a99089`
- fix(guard): accept in-tree verdict evidence files for unguarded product commits. Addresses SCHED-GAP-17098. — `d6c81980e9d2ff802ce82c41ec990204ebdebcfa`
- fix(circuit): never record router no-hops 503s as provider-health evidence (SCHED-GAP-17091) — `bd85017142dae26300d25d865ef9879142d82a2b`
- fix(drain): stamp never-dispatched queued ticks terminal on shutdown (SCHED-GAP-17012) — `a03385f85fe2be6f2d83d175f427177379e679aa`

Bookkeeping-only material commits in the same range ship no product behaviour and are declared here by SHA per the boundary rule: `66473bbd` (fix(scheduler): file SCHED-GAP-17088 — pre-hook veto failures count as project failures), `f991e389` (perf(scheduler): file PERF-010 metrics escalation index finding), `dff5a1b5` (perf(scheduler): record PERF-010 re-fire 2 landing proof).

### Release surfaces in this candidate

The [1.17.0] candidate also ships the shared QA infrastructure filing helper (`6f3bd68b`), the conservative host disk maintenance helper (`e372de12`), the experimental bunker agent execution scaffolding and runner (`1773e788`), the fail-closed remote-runner SSH transport (`fce59f9f`), the deploy-loop idle deploy timer (`9659b457`), pre-push guard evidence (`8ae7f554`), the wave budget/wave-enablement admission path (`2ab001ce`), and the two-tier load gate (`1f881c4a`).

### 12-05/12-06 wave (coverage backfill)

- fix(qa): self-build schedulerd for the errorpath probe in clean checkouts (QA-CHS-187-R2) — `f387f4e4`
- test: add an isolated SQLite corruption probe (QA-CHS-192) — `c9573004`
- fix(qa): make the corruption probe self-provision and exit 0 on observed refusal (QA-CHS-192) — `67e4e797`
- test: align the corruption probe Go test with the exit-0-on-refusal contract (QA-CHS-192) — `af470e91`
- feat: probe DB integrity at boot and expose it in health (QA-CHS-195) — `d30db182`
- fix(migrate): accept the documented space-form `workdir /path` prompt (README-20) — `eb3cbcb3`
- fix(dashboard): preserve the lane filter on degraded renders (DOGFOOD-035) — `fd523978`
- fix(scheduler): distinguish and alert on lost terminal state for restart-adopted ticks (SCHED-GAP-16985) — `8706c705`
- fix(scheduler): rate-limit the FAIRNESS starvation boost for zero-completion lanes (SCHED-GAP-17023) — `a96cfbc2`
- fix(scheduler): classify ops lanes as satellites (SCHED-GAP-1763) — `7e7bea76`
- fix(scheduler): join in-flight spawns and settle the lease before freeing the slot (QA-CHS-209) — `057964b8`
- fix(api): pin loopback-only proxy settings for the freshness-guard test child (QA-CHS-210) — `3532d3b1`

### Landed after the RELEASE-063 boundary (coverage backfill)

The material commits below landed on `main` after RELEASE-063 closed at `63e94423` and were not cited by the pass-7 changelog sweep. Each is named here by full SHA so this section accounts for every `feat`/`fix`/`perf` commit in `63e94423..21f875f4`, plus the three product fixes that landed after that candidate (`1f881c4a`, `9eac7f33`, `39b76ba4`).

- fix(SCHED-GAP-16931): distinguish `op_not_allowed` 403 from credential 401 — `39b76ba48f461969fa99ce53c401ecf535edd499`
- fix(SCHED-GAP-17015): name the resolved config path in the federation boot diagnostic — `9eac7f33d61753d5a58e0af791deb2bd09536f29`
- feat(SCHED-GAP-17035): two-tier load gate admits batch lanes at nice 19 — `1f881c4ade8879c97d4c074b21d810887135ab0a`
- fix(scheduler): delete dead `measureTerminalWindow` after the tick-aware cutover — `21f875f48ea84aa3972ad364b03bd2ce303d8066`
- fix(SCHED-GAP-17037): resolve the session-reported repo for tick probes — `0148a85f4a3664cf540fb7c568504ad0036d3fd8`
- fix(SCHED-GAP-16982): classify relay dispatch refusals as harness-class — `79b3ca5fb4ccb96d9643630c43cee945e1b3f80f`
- fix(SCHED-GAP-17121): credit verified DuckBrain writes as a sync-lane artifact — `9d7af533e4c859dd83419090e73c9058549102fc`
- fix(DOGFOOD-040): report the captured migration digest on an idempotent `destination_apply` retry — `70f011636f964d5ee9cb674ca13174022bec35dd`
- fix(DOGFOOD-045): reject cross-origin MCP transport requests (DNS rebinding) — `d351d05ac6d828e9cc3afc043e7771aa9fe8c29c`
- fix(scheduler): never conclude IDLE from a truncated board read (SCHED-GAP-17001) — `bc83207ef9efc9b0dec753cdbdd1e00ab75406dd`
- fix(scheduler): make a missing gateway client a loud, named, windowed outage (SCHED-GAP-17097) — `16b7d5e9fe67f366518e07b23f0c78a2cfd6cd11`
- fix(unitcheck): a vanished env binary is a finding (SCHED-GAP-17010) — `b895868745532026da3b3d495a42ac9a8f129d05`
- fix(unitcheck): check every `ExecStart` command, not just the last (SCHED-GAP-17010) — `d258ca950ca8115b25564e5f3aeb1d81ec535e30`
- fix(SCHED-GAP-16978): actionable gateway-drop text and permanent `--no-exec-fallback` documentation — `07d8df6cb00491637c46d6250e1d8617e61831a4`
- fix(SCHED-GAP-17093): infra-class TIMEOUT lanes requeue through the infra gate — `d9bea8d303880700d1cf7b6138839a30006d304b`
- fix(api-tests): migrate one schema template per test binary so the `-race` package run finishes inside the CI budget (INT-CI-4201) — `5c15bc0109198c445bf31be978367298ff054356`
- feat(guard): refuse pushes whose commits carry no guard evidence (SCHED-GAP-17021) — `8ae7f5546bbd5427a2885550c5fc124984b06152`
- fix(tests): replace TestCTL002's 4x-control time ratio with a test-held stall and happens-before writer progress (SCHED-GAP-1702-R3) — `7e5c589856fead237cd9fe477e5e4e2c7f101318`
- fix(scheduler): served hop attempts carry an explicit terminal reason; ledger identity is `tick_id` (SCHED-GAP-16954) — `3543740db5c6c58cb1d1415a4dfa55774ef9e22d`
- fix(scheduler): resolve the measurement workdir at every spawn-path completion site — `4112f218a8134f91816e1dac0546f1d8870875f0`
- fix(dashboard): render overview `GeneratedAt` in UTC so positive-UTC-offset hosts do not emit an escaped `+01:00` that breaks RFC3339 parsing (QA-CHS-206) — `fce94a8cd91aba5e60c79af1a35d70bec9598ed8`
- fix(SCHED-GAP-17095): consult `namespaces.wave_enabled` in the wave-injection path — `2ab001ce7fea055351b4b4fd6459e9612fde9e0c`
- fix(DOGFOOD-039): serve the destination-policy surface and `prior_ref` in the OpenAPI — `0a51cbec243ef90a0ab3fc05281604f8c49e63f4`
- fix(DOGFOOD-041): `--verify-board` refuses torn and malformed JSONL — `c4eb52b5133f57adee184b8bbab5192f854a4513`
- fix(INT-CI-4202): floor the status A/B median bound and drain federation audits before `db.Close` — `6fc57ca42d0232981f93dfd774d5e0d8a83a12cf`

### Not in this release
- The `b37a1f69..origin/main` material list contains twelve `feat`/`fix`/`perf` commits. The entries above collapse the duplicate retention-tool subject (`05253993`/`a86b16bf`) and the three restart-waiver subject commits (`97d0b822`/`405ba9c4`/`4018dbd2`) into their unique user-visible changes; the PERF-008 and PERF-009 filing/remeasurement commits are cited with their corresponding shipped behavior. The five material commits inside the declared `v1.16.0..04ec8f88` span are likewise itemised above, named by the SCHED-429-001, SCHED-GAP-17007-M1, SCHED-GAP-16983-A, and SCHED-FAILCNT-001 rows (with the SCHED-GAP-17007-M1 feature/classification pair collapsed to one entry), and this RELEASE-060 reconcile is the corresponding CHANGELOG work item. This section now cites every material commit in `v1.16.0..22e9b26f`: the "Landed after the 1.17.0 boundary" subsection above accounts for the 45 product-path commits that landed after the original boundary, and the three bookkeeping-only commits are declared by SHA there.

<!-- ch:trace row=RELEASE-056 spec=board:RELEASE-056 wave=coding-hermes-scheduler-foreman-2026-11-11-10-13-04#RELEASE-056 test=bash -n scripts/release-prep.sh scripts/check-version-authority.sh; python3 -m pytest tests/test_release_prep_draft.py tests/test_check_version_authority.py -q doc=CHANGELOG.md prompt=/home/kara/.hermes/cache/scratch/coding-hermes-scheduler-foreman-2026-11-11-10-13-04/brief-RELEASE-056.txt evidence=CHANGELOG.md witness=CHANGELOG.md#1.17.0 verdict=none:foreman-will-run-post-merge commit=worker-sha-not-written-in-body memory=none:foreman-closeout STATUS: complete TIER: T1 EVIDENCE: CHANGELOG.md plus release-prep/version-authority output -->

## [1.16.0] — 2026-11-09

### Features
- ops: the hop-liveness alerts have a consumer — `ops/hop-liveness-watch.sh` wrote its `event=down` records to a JSONL that no automated reader consumed (the same "green but did nothing" class the watchdog exists to catch, one layer down). `ops/hop-alert-consume.py` tail-reads that file with an offset + processed-id ledger in a state file and files each record as **one** pending row in the checkout's foreman board, naming the hop, the exit status and how long the hop has been down; identity is `hop|event|at`, so the row id derives from the record (`HOPDOWN-<hop>-<at>`) and a replay finds its row and no-ops. The board scan alone survives loss of the state file and ledger eviction (`--ledger`, default 5000 FIFO). A replay of `event=recovered` closes the row it opened in the exact closed-with-evidence shape `schedulerd --verify-board` audits (status/worker_status `complete`, `completed_at`, a worker summary naming the recovery), a second down while an incident row is open opens nothing, rotation is safe (offset past EOF or an inode change resets the read and the board scan re-dedupes), and closures rewrite only their target lines so sibling board lines stay byte-identical. `deploy/hop-alert-consume.{service,timer}` mirrors the watcher's install pattern as a one-minute user timer so the effect runs in production; the falsifier is section 6 of `ops/hop-liveness-watch-selftest.sh` (consumer stopped ⇒ no board; running ⇒ exactly one pending row; replay dedupes; recovery closes; rotated replay neither re-opens nor un-closes — 55 checks, was 32) plus 16 in-process tests including a cross-gate arm that runs the consumer's rows through `ops/check-fleet-invariants.py --board-only` — `aeecd796`.
- board-stale: a board-driven lane whose checkout board disagrees with `origin/main` now says so at pick time instead of silently working stale — after both packer paths return and before the ADMIT pass, every packed tasks-mode lane whose board bytes differ from `origin/main`'s copy emits one grep-stable `BOARD-STALE (SCHED-GAP-16981)` line naming the lane, `workdir_sha`, `origin_main_sha`, the disagreeing ids in `id:workdir->origin` form (capped at 8 + "+N more", origin-only ids rendered `id:absent->status`) and the board path. The trigger is the bytes, not the status map: a dirty uncommitted board on top of a HEAD equal to `origin/main` is still drift, and a byte drift with identical statuses is labelled `disagreeing=none-status-identical` rather than an empty list. Not a git repo, unresolvable `origin/main`, a board outside the checkout's repo (satellite symlink) or an unreadable board each emit one reason-coded `BOARD-STALE-SKIP` line deduped per workdir+reason — the pick is never failed or vetoed, and cooldown or boardless lanes never pay the cost. This is the evidence line for the 2026-11-03 code-factory measurement (checkout two commits behind `origin/main` while five lanes ticked against it); every admission gate and the canonical-board question are untouched — `fb65a9a3`.
- wakes: persisted wake tables — a lane can be scheduled to run at a set time, daily, or on an external trigger, via API. Migration 88 adds the `wakes` table (id, project, kind `at|daily|external`, `at_time`, `daily_hhmm`, payload, state `pending|firing|fired|cancelled|skipped`, created/fired metadata, `fired_tick_id`, note) with `wakes_state_idx` on `(state, at_time)`; rows are never deleted, the table is the audit. `POST/GET/DELETE /api/v1/wakes` plus `POST /api/v1/wakes/{id}/fire` (external wakes only) and five MCP tools for CTL-003 parity (`wakes_list/get/create/cancel/fire`, README 76 → 81 tools). `WakeTableRunner` claims a due wake with a conditional `pending -> firing` UPDATE, so a concurrent or double poller cannot fire one twice; daily entries re-arm to their next occurrence; a fired wake spawns through the operator manual-bypass path with a distinct `wake_table` nudge stamp on the tick row so a wake-driven admission can never hide behind an on-schedule ok, a lane already mid-tick records the wake `skipped` rather than erroring, and a wake inside a blackout window stays pending and is retried afterwards — operator time-of-day intent is not a blackout override. Documented in `docs/wake-tables.md` — `dc7388c5`.

### Fixes
- scheduler: both automatic spawn paths now carry the lane routing policy. `multipool_packer.go`'s `PackedProject` literal (packer ticks) and `packedProjectFrom()` in `session_resume.go` (wave-recovery ticks) dropped `RoutingMode`, so `routingMode()` fell through to the process default and the router re-picked the seat by task class — a lane pinned `routing_mode=fixed` with a model/provider was silently routed anyway. Observed live on 2026-11-09: `duckbrain-foreman` pinned `deepseek/deepseek-v4.1-flash@xkiro` fixed in the DB, `fleet.toml` and the API (all read back) still spawned `openai/gpt-6-luna` on both a packer tick and a wave-recovery tick, with the scheduler's own SPAWN line naming the substitution. The manual path (`loop.go`) already carried it since 2026-11-03 — `dc5dfc00`.
- ops: the lane-instructions check exempts enabled COMMAND lanes. `spawn.go` takes the `if project.Command != ""` branch and never calls `buildForemanPrompt`, so a command lane's empty prompt pair is its design, not an instructions gap — the class was reporting phantoms (the live gate's only two fleet-wide "violations" were `lane-repair` and `lane-cadence-check`, both enabled `bash …` lanes) and inflating the FAIL count. Check 12 now skips them and counts them on their own INFO line while the scanned meter counts only the PROMPT lanes the class judges; measured live 2026-11-08, fleet 40 → 38 violations and lane-instructions 2 → 0 — `c475e951`.
- lanehook: `{repo}` resolves to a local path instead of the remote URL. `repo-fetch` expanded `{repo}` from `repo_url` verbatim, so https-shaped lanes exec'd `git -C https://…` and recorded `state=failed` without ever fetching. `{repo}` now falls back to the lane's workdir when the repo is remote-shaped, and with no local path the step records `state=skipped reason=repo-not-local` — `ead9d113`.
- ops: the scheduler watchdog probes the gateway before any scheduler restart, and the both-down branch recovers gateway-first — gateway up and verified, scheduler restarted only afterwards, exit 0 only when both answer 200 and a named blocker otherwise; the scheduler-dead (one restart) and gateway-dead (zero restart) branches are unchanged. Fault-injection evidence (stub endpoints, fake restart commands, four primary runs plus a pre-fix red control) in `tests/scheduler-watchdog-evidence.md` — `14e5a9bf`.
- ops: `check-fleet-invariants.py` strips the `-foreman` stem when resolving a family base — it resolved satellites against the raw `<base>-foreman` name and missed every real `<base>-<suffix>` satellite (49 live hits); an all-satellites-disabled family (`warpfs-foreman`, `hermes-dagger-foreman`) is now a parked INFO rather than four violations, while any absent satellite still fires family-shaped. Live run: coverage 44 → 0, targets 5 → 0; the six-arm fixture `tests/test_check_fleet_invariants_foreman_primary.py` was verified red against the pre-fix gate — `a98c03b9`.
- lanehook: PRE steps run in an existing cwd and a missing one is named. A PRE hook receipt was not `state=ok` when the workdir was absent, and `worktree-ensure` now creates a registered git worktree in that case; start failures record a named reason in the receipt output/state and return it through the error used for `ticks.error` — `f308f716`.
- policy-guard: one drift verdict per run. `policy-script-deploy-hash-guard.sh` printed three mutually inconsistent verdicts and exited 0 on real drift — its own "PIN drift (deploy hash clean)" banner, the inner `--verify` parity/pin lines, and the inner "N pin mismatch(es) - drift detected" summary (live as "**0** pin mismatch(es) - drift detected"), surfaced on every Go-staged landing until operators learned to ignore it. Under the ONE VERDICT LAW it now prints a single "DRIFT detected" verdict naming the drifted lanes and exits 2, fails closed with exit 5 when `--verify` crashes or its output is unrecognizable (was 0 — an unverifiable live read as clean), prints "deploy hash OK … no drift" and exits 0 when clean, and parity verdicts carry a units note (db lanes = paginated `/api/v1/projects` rows; file blocks = `[[projects]]` in `fleet.toml`; measured 880/880 name-level exact). The wrapper's mechanics are unchanged (any guard refusal aborts 4). Drift arms moved to a stub policy script whose `--verify` emits the documented shapes, since live fleet pin state cannot be seeded hermetically; the falsifier was proven both ways in one driver (pre-fix guard fails every seeded arm) — `39976e27`.
- policy-guard: the inner `--verify` summary is suppressed on every forwarding path. The guard's own ONE VERDICT LAW header says that line is never forwarded, but two paths still echoed the whole `VERIFY_OUT` verbatim — the verifier-contradiction branch (a DEPLOY HASH MISMATCH the sidecar does not show) and the direct deploy-hash-mismatch branch — so a reader saw both the guard's verdict and the inner summary's differently derived, miscounted one. A single `emit_verify_out` helper now drops exactly that line and forwards everything else (MISMATCH evidence, tracebacks, informational lines) on all three paths including the fail-closed case; falsifier arms for CONTRADICTION and DIRECT-HASH-MISMATCH were added to `tests/test_policy_script_deploy_hash_guard.sh` (11/11 arms) — `ed05e7c7`.

### Not in this release
- Board/harness bookkeeping commits (`board:`, `qa:`, `pm:`, `dogfood:`, `chore(releng):`, `chore(gitreins):`, `foreman tick`) since `v1.15.2` are part of the tagged tree — 64 non-merge commits in the tagged range (70 with merges), 42 of them bookkeeping — but are not itemised in these notes. (Corrected after the tag: this line first read 63 and 27; `v1.16.0`'s tree keeps that original wording.)

## [1.15.2] — 2026-11-07

### Fixes
- accounting: a tick whose gateway turn was torn down without a terminal event is no longer booked with fabricated zero work. `lifecycle.Complete` now measures the git window for failed/timeout outcomes (the completed path already measured in `Wait()`; the drop path had no `SpawnedTick` and wrote the struct-default `commits=0`), writing the real figures or the explicit `-1/-1` unmeasured marker for an unmeasurable repo — never a measured-looking 0. Deferred rows are untouched — `internal/scheduler/lifecycle.go`.
- accounting: a reconciliation pass walks recently failed/timeout ticks whose `commits` are still 0, re-measures their window extended by at most one extra tick-wall of grace, and annotates the row (`commits`, `files_changed`, the SCHED-GAP-104 `code_commits`/`board_commits` split) when the work actually landed — the gateway-side session keeps committing past its row's `completed_at` because the scheduler never signals the server-side session on any terminal path. Status is never rewritten; `completed_at` advances to the newest commit in the window (never backward) and the project's `last_tick_completed` follows while it still points at the reconciled tick. Idempotent by the `commits=0` candidate filter plus the `ticks.reconciled_at` watermark (migration 87); cadence-gated on the daemon's eval path and available one-shot as `cmd/reconcile-ticks` (dry-run default, `--apply` to write). Measured driver: `coding-hermes-scheduler-releng-2026-11-07-15-25-21` was stamped failed 13:25:22 while its session's release commits landed 15:38:11–15:42:38 — `internal/scheduler/tick_reconcile.go`.

### Release tooling
- release: the single-writer claim (`scripts/release-claim.sh claim/status/release`) guards board-releasing actions — `make tag` claims `tag:$(VERSION)` before tagging and releases after a successful push, and a board-closing lane claims the `RELEASE-*` row id the same way. A second writer is refused with exit 3 (the double-writer refusal) instead of double-publishing; the marker `.coding-hermes/board/release-claim.json` is runtime state (gitignored) and claims never auto-expire. Documented in `docs/releases.md` §9.

## [1.15.1] — 2026-11-07

### Fixes
- board: the pre-commit board guard now refuses a **stale-base** board commit — one whose staged blob of a board path would drop any row id still present on `origin/main` — instead of letting it delete every row appended since the branch (the class behind REMOTE-006's 550-row rewrite, REMOTE-008 deleting SCHED-GAP-1695/1696, and the canonical checkout that sat 6 commits behind carrying a row on 2026-11-07). The guard reads the index blob (`git show :<path>`), never the working-tree file, so status edits and row appends still pass and only a disappearing id is refused; id extraction lives in `scripts/board_stale_base_check.py`, `scripts/install-hooks.sh` keeps the guard first and unconditional (fail-closed when the script is missing), and the heavy tier-1 battery now runs only for changesets that are not board-only so board-truthkeeping commits are not stalled behind its 900 s timeout. `BOARD_GUARD_ALLOW_ROW_DROP=<comma-separated ids>` admits a drop only when every dropped id is named and prints a NOTICE per admission; documented in `docs/releases.md` §2 — `d2b961a0`.
- board: `.gitreins/tasks.yaml` is bookkeeping, not code, in the board-mixing rule — `boardctl` writes the board and gitreins writes the task record in the same tick, so classifying the task file as code refused the fleet's normal bookkeeping commits the moment the guard was installed as the shared hook. Board + `tasks.yaml` is now accepted; board + `tasks.yaml` + a Go file is still refused, pinned by a test asserting both directions — `266cebe9`.

### Dependencies
- go: 16 modules refreshed, all minor/patch, no majors; the only direct bump is `modernc.org/sqlite v1.60.1 → v1.62.0` (indirect: `golang.org/x/net`, `x/sys`, `x/tools`, `x/mod`, `modernc.org/libc`, `ccgo/v4`, `cc/v4`, `gc/v3`, `goldmark`, `regexp2`, `go-cmp`, plus pprof/telemetry/exp/demangle pseudo-versions). `govulncheck ./...` is clean, so this is hygiene rather than a security driver. The refresh was deliberately excluded from v1.15.0 (§Not in this release there) and lands here as its own lockfile-only commit so it reverts alone — `81b146b8`.

### Not in this release
- Board/harness bookkeeping commits (`board:`, `chore(releng):`, `docs(release):`) since `v1.15.0` are part of the tagged tree but are not itemised in these notes.

## [1.15.0] — 2026-11-07

### Features
- scheduler: dry-run throttle — a lane that keeps being spawned and keeps producing nothing is warned once at five consecutive dry ticks and suspended at ten by pinning its cooldown to the ceiling (8× the floor when the lane has no ceiling), so it stops being admitted without being disabled and the pin is lifted by the lane's own next real work. The measurement now covers every non-deferred tick rather than only `admission_mode = "tasks"` lanes, which is what made satellite lanes — whose no-ops are allowed by class — invisible to it. `dry_run_throttle` (migration 86, NULL/0 = default 10, values below 5 refused) is wired through `fleet.toml`, the config loader and `PUT /api/v1/projects/<name>`; an operator's own pin is never raised or cleared by the feature, and a lane with no cooldown policy at all is recorded as `dry_run_suspend_unavailable` instead of being given an invented number — `76264ed9`.

### Fixes
- board: the writer vocabulary admits `status=blocked` in Go and Python in lockstep, so the owner-gated rows the fleet's parking doctrine requires are no longer counted as vocabulary violations by `boardctl`, the invariant battery or the CI board check. The reader classes and the writer now agree on the spelling that `board_freshness.go` has treated as first-class since ADV-R06, and the vocabulary-parity pin keeps the two lists equal — `4632fe79`.
- clock: the dry-run throttle's attempt timestamp routes through the clock seam instead of a direct stdlib `time.Now()` call, restoring the single-choke-point invariant that `TestNoDirectStdlibClockCallsOutsideClock` enforces — `95cc9b8c`.

### QA
- gateway: the health-gate recovery test polls the recovery tick's dry-run charge instead of reading it once, removing the read-once race that failed the hosted unit job while passing locally — `9ee4cc70`.

### Not in this release
- Dependency refresh (RELEASE-045) is deliberately not part of this cut: 16 modules are behind, all minor/patch (`modernc.org/sqlite v1.60.1 → v1.62.0` the only direct bump), `govulncheck` is clean, and a 16-module lockfile move belongs in its own commit and its own gate rather than inside a feature release.

## [1.14.1] — 2026-11-07

### Fixes
- release: build artifacts in the runner temporary directory and reject dirty VCS stamps, preventing released binaries from reporting `vcs.modified=true` — `e47820d9`.

### Tooling
- release-prep: add `--draft-from-range` to derive editable `[Unreleased]` entries from the commit range — `54595bf2`.

### QA
- qa: add the real schedulerd error-path probe and pin its executable-bit carrier — `8f38f82e`, `972f11c8`.

## [1.14.0] — 2026-11-06

### Performance
- lanehook: the quiesce scan is constant-exec and can now distinguish a busy tree (PERF-006) — one in-process `/proc` cwd/fd scan with shell prefix matching replaces one `readlink` fork per entry, keeping paths with whitespace or glob characters literal and excluding the scanner itself. Warm runs at 891 pids / 14,097 fd entries measured 1.16s and 0.95s with 4 `execve` calls; `scripts/hooks/test-hooks.sh` now asserts wall time against the shipped `timeout_s`, which stays 60. Exit `11` is reserved for a busy tree and records `state=busy`, exit `10` stays the non-fatal skip contract, and migration v85 widens `hook_runs.state` while preserving existing receipts and indexes — `72bd5758`.

### Fixes
- lanehook: the exit-code verdict uses a tagged switch (golangci-lint QF1003), naming the two reserved exit codes explicitly; behaviour unchanged (PERF-006 follow-up) — `a7b6c7cf`.

### Carried forward (open artifact gaps, not fixed by this cut)
- RELEASE-037: `release.yaml` builds `dist/` inside the checkout and `dist/` is absent from `.gitignore`, so every asset built after the first reports `+dirty` / `vcs.modified=true`. Carried forward again here; the fix row stays open for the foreman.
- RELEASE-038: `go.mod` pins `toolchain go1.26.6`, which carries reachable stdlib advisories. Shipped binaries are built by CI's `go-version: '1.26'`, which resolves to the newest patch, so this is a local-build floor problem; the row stays open.

## [1.13.0] — 2026-11-06

### Features
- scheduler: **dispatch from the tick path** (SCHED-GAP-1710) — a tick now HANDS ITS WORK to a named agent over the Crier bus instead of only announcing that it ran. A lane declares its execution target in `dispatch-targets.jsonl` (`SCHEDULER_DISPATCH_TARGETS`); the leg hands over one unit carrying the lane + a board/workdir reference + a correlation id (never a task id), records the receipt against the tick (`tick_dispatch`, migration 62), and correlates the agent's answer back to the originating tick through the scheduler's own relay inbox (`CRIER_AGENT_ID` + `CRIER_AGENT_KEY_FILE`). An unreachable or refusing target fails the tick loudly with NO fallback to the shared gateway, and a lane with no declared target behaves exactly as before.
- bus: the agent-scoped inbox receive leg (`internal/bus/inbox.go`) — signed retrieve/ack implemented in Go, so the scheduler can read and acknowledge its own mailbox without a second runtime.
- scheduler: per-lane and per-namespace gateway endpoints — the tick path resolves its endpoint at dispatch time through lane > namespace > global (independently for URL and key), records the RESOLVED endpoint and the tier that supplied it on the tick row (`gateway_url` / `gateway_source` / `gateway_key_source`, migration v61), and derives one `GatewayClient` per non-global endpoint so an unreachable lane fails alone instead of degrading the fleet (SCHED-GAP-1712) — `da2143df`.
- scheduler: **gateway admission is per endpoint** (t_cadba34c) — the daemon-wide gateway HEALTH GATE now judges the endpoint a lane RESOLVES to, not the daemon's own gateway: verdicts are cached per endpoint (one probe per 30 s window per endpoint, bounded at 64, each with its own outage episode and event), a lane addressed at a remote gateway is admitted while the daemon's gateway is down, and an unreachable lane endpoint defers only the lanes behind it. The fleet-wide `gatewayDead` latch and the reconnect/orphan-nudge stay GLOBAL-only, and a deferral event now carries `gateway_url`/`gateway_source`/`gateway_key_source` + `gateway_health_endpoint`. Decision measured against the live store: 6 global-outage episodes 09-21→09-27 (one idling 121 spawns in 15 min) while 0 lanes were addressed — so the harm is real and the isolation law settles it.

- scheduler: pick-time admission gates — heads blocked by an open dependency or a held sibling wave are refused at PICK time, not dispatched into a stuck tick (SCHED-GAP-1658) — `82a6fabe`.
- cooldown: scheduled cooldown-residue detector (`cmd/cooldown-residue`, `internal/cooldownaudit`, `internal/api/cooldown_residue.go`) — finds lanes whose live cooldown diverges from the ratified policy matrix (SCHED-GAP-1670) — `2937f10f`.
- api: SSE stream honors severity/component query filters on all paths (tail, replay, catch-up, live); OpenAPI + endpoint docs updated (SCHED-GAP-1737) — `42bfaf61`.
- dashboard: live event toasts with bounded throttling + opt-in browser notifications (SCHED-GAP-1599) — `1368e252`.
- scheduler: sync lanes route to cheap models with a scope-budget prompt append (SCHED-GAP-1651) — `fb350ca5`.
- scheduler: stale-premise pick gate — a pending row already satisfied in the tree defers its lane instead of dispatching redundant work — `8d07e198`.
- scheduler: no-op by lane class — per-lane `noop_allowed` + pre/post commit trigger + foreman re-entry (SCHED-GAP-1682) — `d6465070`.
- scheduler: per-namespace cadence ceiling + a ceiling-crossed event naming the boost (SCHED-GAP-1686) — `a989d35f`.
- scheduler: board-aware admission for tasks BUILDER lanes (SCHED-GAP-1656) — `0e97b0b1`.
- scheduler: per-namespace tick deadline decoupled from waves (SCHED-GAP-1691) — `6fcd57e7`.
- scheduler: configurable transient-gateway retry with session continuation (SCHED-GAP-1681) — `265707b3`.
- perf: simulator flags connected to `SCHEDULER_TIME_*` + bulk-sim window derived from `--sim-count` (SCHED-GAP-1629) — `4178b9b7`.
- dashboard: observatory page with live graphs (SCHED-GAP-1592) — `13a75d72`.
- api: lane tree view replaces the flat topology (deprecated) (SCHED-GAP-1587) — `f3531e40`.
- dashboard: per-tick push behind a flag, web-primary (SCHED-GAP-1594) — `fb832ca4`.
- gate: namespace-membership invariant — satellites must live in their family namespace (SCHED-GAP-1604) — `61d37b3b`.
- scheduler: one shared effective-cooldown admission gate for every slot-pool entry point — `76e4d1a1`.
- scheduler: durable composable usage pools with lease recovery and observability (t_686fea73) — `2b5ba342`.
- scheduler: partial telemetry on timeout + heartbeat-silence watchdog (SCHED-GAP-1707) — `bea0155f`.
- scheduler: board-touching commit guard — pre-merge refusal for commits that edit the board with no corresponding work (SCHED-GAP-1699) — `9f705f9c`.
- scheduler: board-stasis spawn gate + non-commit tick artifacts (SCHED-GAP-1678/1680) — `776ffff0`.

### Fixes
- scheduler: a tick killed by its own deadline books timeout as a lane failure for backoff (SCHED-GAP-1705) — `200f8ed0`.
- scheduler: classify and expose gateway availability errors (SCHED-GAP-1654) — `3432b2ed`.
- scheduler: idempotent restart handoff claims — `30bbddfe`.
- scheduler: sync scope-budget prompt append made idempotent (SCHED-GAP-1651) — `cf84a4ff`.
- scheduler: unsynchronized price-as-of global racing concurrent completions removed (SCHED-GAP-1651-R3) — `aeda8e81`.
- config: SCHEDULER_* env overrides now apply on the daemon boot path (TR-162) — `391bdd25`.
- scheduler: git-verify stale-premise reachability so fabricated hashes cannot defer lanes — `307b00dd`.
- scheduler: serve LastEvalTime from an atomic mirror so /api/v1/status stops convoying behind evaluate() — `791a981d`.
- scheduler: poll-loop idle guard — sleep-poll sessions past the idle deadline are cancelled (SCHED-GAP-1698) — `b484a38f`.
- scheduler: defer nil-gateway ticks instead of failing lanes (SCHED-GAP-1664) — `28b58c74`.
- scheduler: provisioning order — rows born disarmed + namespace-agnostic admission classification (SCHED-GAP-1729) — `391dab32`.
- scheduler: self-wall tick kills classified as TickTimeout regardless of ctx.Err() flag order (SCHED-GAP-1693) — `29b6fedc`.
- ops: satellite cap policy reconciled with the R3.3 ruling (SCHED-GAP-1732 residue) — `4b25296b`.
- api: onboarding qa family pin 6h → 12h — parity with the ratified matrix — `ba599721`.
- board: legacy status=done normalized to complete (QA-CHS-182, INT-CI-182) — `796bd2b0`.
- board: SCHED-GAP-1632 wave-dispatch event renumbered below the 19-digit id floor — `a12161b1`.
- lint: gofmt alignment in the /health clock-mode map (SCHED-GAP-1632 follow-up) — `006dfa92`.
- scheduler: deferred:true board rows excluded from open-work admission counting (SCHED-GAP-1727) — `252e971c`.
- api: satellite-family pins aligned with the ratified qa=12h ruling (SCHED-GAP-1732 residue, INT-CI-181) — `5a0626cb`.
- api: releng accepted in the lane onboarding gate (SCHED-GAP-1733) — `fc63bd08`.
- scheduler: tick_workers rows stuck in state=running are reaped (SCHED-GAP-1706) — `3ce5b45d`.
- scheduler: enforce dispatch deadlines and drain lifecycle — `27cf5357`.
- sync: skipped duplicate snapshots counted in sync health (SCHED-GAP-1572) — `dbbce223`.
- sync: empty DuckBrain payloads rejected before write (SCHED-GAP-1573) — `dd71ece9` (dup `f7384116`).
- dashboard: responsive tables, no horizontal scroll (SCHED-GAP-1588) — `6d13a5f4` (dup `b3f9770c`).
- wave: stale-base guard added to harvest merge (SCHED-GAP-1609) — `93b7ab14`.
- api: expired dead-owner usage leases recovered (t_686fea73) — `246d9409` (recovery-completion leg `0c554e39`).
- perf: 60s snapshot cache for the fleet-overview collect (SCHED-GAP-1730) — `60d13025`.
- scripts: regenerate_fleet.py paginates /api/v1/projects so docs/fleet.md reflects the whole fleet — `5f14cb63`.
- gitreins: hook_timeout aligned with test_timeout (900s) — `1a867b90`.
- tests: TestGatewayHealthGate_Recovery synced with the async failure-counter reset (INT-CI-186) — `62b2fff5`.
- tests: clock-sim E2E cooldown read synced with the async persist (INT-CI-185) — `e400ad82`.
- tests: TestUsagePoolLeaseReleasedWhenStartFails no longer leaks live CLI sessions (SCHED-GAP-1734) — `f28ee925`.
- tests: evalDrain lifecycle pinned + suite-exit goroutine census added (SCHED-GAP-1726) — `6d6281f6`.
- tests: TestSCHEDGAP1660_WakeOnLiveTasksLaneIsNotAFlip race-detector flake deflaked (INT-CI-179F) — `b84041a8`.
- docs: clock-modes.md — SCHEDULER_TIME_SCALE/AUTOADVANCE marked ignored unless TIME_MODE=sim (SCHED-GAP-1735) — `244772d6`.
- docs: dashboard project links resolved via ResolveProjectDetailName; /healthz alias added (SCHED-GAP-1731) — `4e02f7b3`.
- docs: README MCP tool count unified at 60; caution box de-staled; make test vs test-full distinguished (README-9/10/12/13/14/15/16) — `4727012b`.
- docs: docs/fleet.md regenerated from the live daemon; traceability doctrine added (DOC-13) — `2908ee3f`.

## [1.12.0] — 2026-10-01

### Features
- scheduler: no-work policy — board gate for cooldown builders + no_work outcome (SCHED-GAP-1655) — `957045d4`.

### Fixes
- scheduler: a tick killed by its own tick-timeout is booked status=timeout, not a deferred gateway blip (SCHED-GAP-1684) — `8b6713e8`.
- scheduler: skip sends to unconfigured platform targets with once-per-day warn (SCHED-GAP-1679) — `6fbb2595`.
- verify first-cycle window computed with truncated layout, not RFC3339 (INT-CI-169) — `15d342c0`.

## [1.11.7] — 2026-09-30

### Performance
- scheduler: cut dashboard render 3.9s and /health 1.58s hot-path cost (DOGFOOD-024) — `61e21d9c`.

## [1.11.6] — 2026-09-30

### Fixed
- scheduler: cadence-target ordering (rebased onto main) — admission now sorts by cadence-target urgency so a lane's next-due tick is ordered against the packer correctly (SCHED-GAP-1668, SOL-CADENCE) — `a6c00862`.

## [1.11.5] — 2026-09-30

### Fixed
- config: overnight blackout windows now match on their early-morning side — a configured 23:00-02:00 window never matched when evaluated after midnight UTC, silently skipping peak pricing/skip-mode enforcement (INT-CI-169) — `0bc0e329`.

## [1.11.4] — 2026-09-29

### Fixed
- ops: mirror the canonical satellite cadence matrix into the invariant checker, so cadence drift between fleet.toml and the checker fails the fixture battery instead of surfacing silently (SCHED-GAP-1675) — `c4c5fc46`.

## [1.11.3] — 2026-09-29

### Fixed
- scheduler: pin-first effective cooldown — `cooldown_pin_s` outranks `cooldown_s` (`344bbfdc`, SCHED-GAP-1661)

## [1.11.2] — 2026-09-29

### Fixed
- metrics: count commits where they landed — all-refs window commit count (`dc94c8be`, SCHED-GAP-1659)

### Board
- INT-CI-168 fix: git identity passed via env in SCHED-GAP-1659 test helpers — CI runners have none (`b001c38d`)

## [1.11.1] — 2026-09-29

### Fixed
- deliver: never auto-resend an ambiguous (timed-out) send — duplicate-suppression on Hermes-delivered ticks (`31cc5d73`)

### Board
- INT-CI-168 filed: CI Pipeline flake `TestLoop_ForceEvaluate_Drain_BoundsEvaluates` on `31cc5d73` (green locally x3, race-detector timeout on rerun)

## [1.11.0] — 2026-09-29

### Added — scheduling engine

- **Builder no-artifact guard** — BUILDER-class workers with many recon calls and zero writes are nudged at the first observation window and aborted with an honest `no_artifact` verdict at the second; signals (`no_artifact_window`, `no_artifact_recon_floor`, `reporter_class`) are fleet.toml config, not name heuristics (`f1f5f5da`, SCHED-GAP-1674)

## [1.10.2] — 2026-09-29

- Permalink targets on the dashboard now resolve against the `/ticks/<id>` route — `3194c424`.

## [1.10.1] — 2026-09-29

### Bug Fixes

- Park-empty tasks-admission lanes; board writes can no longer wake cooldown lanes (SCHED-GAP-1660) — `af6c8d3d`, merged via `d6cfab4d`.
- SCHED-GAP-1660 follow-up — tighten park-empty flip + board-write isolation — `466ab138`.
- Validate DuckBrain domain at the source — remap "metrics" (SCHED-GAP-1669) — `90063193`.

## [1.10.0] — 2026-09-28

### New Features

- Feature-usage surface + dead-feature reaper (SCHED-GAP-131) — `ae477ccf`, merged via `7032adc6`.

## [1.9.0] — 2026-09-28
- Refuse lane shapes that arrived with the trouble onboarding (SCHED-GAP-138) — `f7aac278`.

## [1.8.0] — 2026-09-28

### New Features

- Tick dispatch accountability (SCHED-GAP-1653) — `b764c5dd`.

## [1.7.1] — 2026-09-28

> Tag `v1.7.1` → commit `c27afe8a86ee6fac39362efb18e8a2d1e50114e5` (annotated).
> Range `v1.7.0..v1.7.1` — **24 commits**: 15 board rows, 5 fix, 2 merge,
> 1 test, 1 qa.
> **Note:** hand-cut without `make release-prep` and superseded by v1.8.0 about
> 35 minutes later, so it never had binaries; a retro release object with zero
> assets was published 2026-10-20 (RELEASE-032).

### Fixed

- outcome: derive the tick outcome from observed artifacts, not from status — a failed git-delta measurement is not a measured zero, the `-1` sentinel replaces the stub, `ExportSession` removed (SCHED-GAP-1652, parts 1+2) — `4beeb7b5`, `2f928912`, merged via `675c9be6`.
- schedulerd: emit the instance-identity line into the log file (rework; SCHED-GAP-1647) — `51ab6155`, merged via `27ecda59`, with the subprocess test made deterministic (`6c8f5c0e`).
- schedulerd: tolerance window for the first-cycle check (INT-CI-167 CI flake) — `98162732`.
- tests: drop the hardcoded `latestMigration=47` pin in the SCHED-GAP-177 fixture vs ladder 48 (QA-CHS-177B) — `ee84631c`.

## [1.7.0] — 2026-09-27

> Tag `v1.7.0` → commit `9b494e03a69fbc63463e3adb6fcf766f47e11980` (annotated).
> Range `v1.6.2..v1.7.0` — **36 commits**: 10 board rows, 8 chore, 6 fix,
> 5 docs, 4 merge, 1 feat.
> **Note:** hand-cut without `make release-prep`; its Release workflow run
> failed version authority with `REASON=CHANGELOG_DOES_NOT_NAME_VERSION`
> (RELEASE-019), but a release object with 9 binary assets was published
> 2026-09-27.

### New Features

- ops: lane-instructions invariant check — no enabled lane may lack instructions (SCHED-GAP-1650) — `0a254435`, merged via `20d41b85`.

### Fixed

- scheduler: fairness rotation, hold-event dedupe, budget-hold escalation (SCHED-GAP-1614) — `fbee0678`.
- schedulerd: instance identity stamp + log path derived from `--db` — scratch instances were writing the production log path, so 9 shutdown lines looked like 9 restarts when only 2 were real (SCHED-GAP-1647) — `d4fd81cd`, merged via `f1b92f45`.
- board: real-newline atomic ledger write + glued-tail validator detector (SCHED-GAP-1645) — `395f14e5`.
- database: deterministic namespace tick ordering (INT-CI-165 CI flake) — `83629b9c`.
- config: tune the auto-disable tripwire — window 100→30, min_ticks 50→20, failure_window 100→30 (SCHED-GAP-130) — `975e8099`.

### Documentation

- reference: env-var layer reference, linked from the README run section (DOC-5) — `fe78d1de`, `5fa519f1`.
- readme: document the operator credential for mutating API examples (README-3) — `608525b6`.
- ci: second workflow badge + the canonical CI workflow split named (README-4) — `4a49c167`, `25907c44`.
- flags: pin the flag reference to `main.go`, add 10 missing rows (DOC-4) — `02f04a0b`, merged via `5e049bf6`.

## [1.6.1] — 2026-09-27

> Tag `v1.6.1` → commit `0edb3c8360018f1732af24f9344a10f0aaff44de` (annotated).
> Range `v1.6.0..v1.6.1` — **3 commits**, bookkeeping-only.
> **Note:** hand-cut without `make release-prep` and superseded by v1.6.2 about
> 13 minutes later, so it never had binaries; a retro release object with zero
> assets was published 2026-10-20 (RELEASE-016).

### Other Changes

- Recorded the completed SCHED-GAP-1623 gitreins judge lifecycle (PASS verdict `87afa742`) and closed the row after live dashboard re-verification — `/dashboard/partial` measured 1.21–1.42s against the <3s criterion (`3e0cb4f7`, `3773b16c`); the release commit itself is `0edb3c83`.

## [1.6.2] — 2026-09-27

### Other Changes

- Recorded the completed SCHED-GAP-1623 gitreins judge lifecycle and PASS verdict (`3e0cb4f7`).
- Closed the SCHED-GAP-1623 board row after live dashboard re-verification; `/dashboard/partial` measured 1.21–1.42s against the <3s criterion (`3773b16c`).

## [1.6.0] — 2026-09-27

### Gateway zero-assistant completion gate (SCHED-GAP-205-A)

- **`internal/scheduler/spawn.go`** — gateway completion gate gains a
  `zeroAssistant` arm: a 2xx with `status=completed`, non-zero
  output-token usage, and NO `role:"assistant"` output item now fails
  the gate with the sentinel "zero assistant output with non-zero
  token usage (provider produced no real response)". The
  `OutputTokens>0` guard keeps this arm a strict superset of the
  102 instant-death case: `0/0` tokens stays instant-death
  (`NonZeroTokens`, the 102 arm), `205` catches the billed-but-empty
  shape. 73 ticks across 31 projects had committed with this shape
  since 2026-09-21T18:00 — same zero-assistant surface as the 102
  instant-death class, only with real billing behind it.
- **`internal/scheduler/gateway_client.go`** — `Response` gains
  `HasAssistantMessage()` next to `ExtractText` so the new arm reads
  the same wire shape the assistant-message consumers already use.
  Tool-only ticks keep their tool calls INSIDE an assistant item,
  so `ExtractText` stays empty and the tool-only INFO event still
  fires — the 079 regression guard (`ToolOnlyStillCompletes`) is
  preserved.
- **`/api/v1/status`** — informational 24h counter
  `zero_output_committed_24h` (completed ticks with
  `tokens_out > 0`, no commits, empty error) for the tightened
  gate's near-miss class. Operators watch it drain to 0 to verify
  the live fix; it is the counterpart of `gateway_errors` for the
  102/205 zero-output class.
- **Test fixtures** updated to speak the real wire shape:
  successful completions now carry `role:"assistant"`. 14 sites
  asserted the old shape — `gateway_spawn`, `gateway_key_guard`,
  `chainGatewayServer`, `sgap003`, `sgap074`, `sgap077`, `gap021`,
  `gap029 x2`, `gap103`, `gap117`, `gap119 x3`, `wave_timeout x2`,
  plus the SCHED-GAP-079/102/103/117/119/`schedgap205_test.go` new
  coverage. RED/GREEN proof: `TestNonZeroTokenZeroAssistantFails`,
  `TestToolOnlyStillCompletes` (079 regression), and
  `TestZeroTokenStillInstantDeath` (102 arm not displaced) — all
  pass.

### Wave verdict normalizers widened (SCHED-GAP-218)

- **`internal/scheduler/wave_manifest.go`** — `normalizeWaveJudge` and
  `normalizeWaveMerge` now accept the case-insensitive leading-token
  shape that manifests in the wild actually write: `PASS <sha>`,
  `already merged as <sha>`, `withdrawn <reason>`, etc. The old code
  was an exact-match switch on the raw string, so any value carrying
  trailing evidence (or a connector word before the canonical token)
  was silently degraded to `unknown` / `pending` and the worker row
  landed as `state='running'` — 81 completed ticks were stuck with
  workers in `state='running'` for that reason. Widening to
  case-insensitive leading-token match closes the live noise. A new
  `detectWaveVocabDrift` helper flags any raw value the widened
  grammar still cannot map onto the canonical vocab (so a future
  writer/consumer drift is queryable, never silent) and the ingest
  path emits exactly one MEDIUM-severity event per manifest naming
  the drifted worker ids and the offending raw values. The drift
  event is emitted before `BeginTx` so it does not contend with the
  single-SQLite-connection budget. `WaveWorker` gains two
  `json:"-"` fields (`RawJudge`, `RawMerge`) that retain the
  pre-normalization values for the drift detector; they never
  land in the database and the wire format is unchanged. RED/GREEN
  proof: `TestNormalizeWaveJudge` (9 cases), `TestNormalizeWaveMerge`
  (10 cases), `TestDetectWaveVocabDrift` (drift + clean), and
  `TestIngestWaveManifestVocabularyDrift` (end-to-end with the
  crier-2026-09-19-19-37-43 verbatim strings) — all pass; the
  pre-existing `TestParseWaveManifest_Valid` was updated for the
  new struct fields, `waveSeedTick` gained a parameterized
  `waveSeedTickProject` helper for tests that need two distinct
  projects under one workdir path.

### Build + Lint Convergence (SCHED-GAP-221)

- **`scripts/lint-guard.sh`** — additive golangci-lint safety net invoked
  from the pre-commit hook AFTER the gitreins Tier-1 guard. The gitreins
  `go_lint` lane is a scaffold check and cannot see real findings; the
  divergence bit d775344a (prealloc finding only caught by CI, fixed
  foreman-direct in 86da1e92). lint-guard.sh runs
  `golangci-lint run --new-from-rev=HEAD --timeout=3m` (full mode via
  `--full`) on staged Go files, with a 4-minute budget, and prints an
  explicit DEGRADED block on tool absence or timeout. Set
  `LINT_GUARD_SKIP=1` to bypass for board-only / docs-only commits;
  `LINT_GUARD_REQUIRE=1` makes absence of the tool a hard failure
  (CI shape). RED/GREEN proof: `tests/test_lint_guard.sh` — exits 1 on
  a prealloc/staticcheck finding, 0 on the fix, 0 on no-Go-files staged,
  0 on `LINT_GUARD_SKIP=1`, 1 on `--full` with a prealloc in tree.
- **`scripts/install-hooks.sh`** — idempotent installer that writes the
  new gitreins + lint-guard pre-commit hook to
  `--git-common-dir/hooks/pre-commit` (works from a worktree too).
  `--check` verifies presence without writing.
- **`scripts/check-invariants.sh`** — runner now invokes the lint-guard
  battery as step 2 of 3 (between the board-only check and the pytest
  fixture battery); CI green requires all three to pass.

### Deploy auto-initializes a missing JSONL board (SCHED-GAP-223)

- **`internal/blocks/board.go`** — `AppendTasks` now auto-initializes an
  empty `<workdir>/.coding-hermes/board/tasks.jsonl` (creating parent
  dirs as needed) on a live deploy, so the canonical onboarding flow
  `POST /projects` (empty workdir) → `POST /groups/{n}/deploy` succeeds
  without the operator having to mkdir+touch the JSONL by hand. The
  helper `ensureEmptyBoard` is idempotent and does NOT clobber an
  existing board. **Dry runs still surface `ErrNoBoard`** so a `dry_run`
  report tells the operator the pre-init state — only the live append
  path auto-inits. Real failure modes (workdir missing, read errors)
  propagate unchanged. RED/GREEN proof: `TestAppendTasksAutoInitsBoard`
  + `TestPlanAppendIsReadOnly` + `TestEnsureEmptyBoard` (3 new tests
  in `internal/blocks/`); `TestDeployBatchContinuesPastErrors` and
  `TestBlocksAPI_*` updated to reflect the new appended count on the
  previously-errored `noboard` member.

### Policy-script clobber guard (SCHED-PERF-006)

- **`scripts/policy-script-deploy-hash-guard.sh`** — deploy-hash tripwire
  for the live `~/.hermes/scripts/fleet-cooldown-policy.py`: runs the
  policy script's own `--verify` (SCHED-PERF-003 deploy-hash path) AND
  re-checks the hash directly against the sidecar next to the deployed
  file, because the sync-time guard in task-router's `sync_runtime.sh`
  only refuses when live MATCHES the sidecar but the repo copy differs —
  an operator fix that diverged live away from the sidecar was silently
  clobbered by the next sync. Exit codes: 0 clean, 1 loud HASH MISMATCH
  refusal, 3 missing live, 4 bootstrap refusal (missing sidecar on an
  existing live — the policy script's own `--verify` would launder the
  corruption by writing a fresh sidecar from it), 5 python3 missing or
  verify crash (fail-closed). Pin-drift (hash clean, pins disagree) is
  reported and passes — the pins tripwire owns that alert.
- **`scripts/verify-policy-script-deploy-hash.sh`** — restart-shaped
  wrapper for the deploy-drain-restart verify block (between the caps
  check and FIX PRESENCE): invokes the guard, logs in the restart
  script's style, ABORTs with exit 4 on any refusal so a corrupt live halts
  the deploy before the systemd restart / binary swap. Drop-in line for
  `~/.hermes/scripts/scheduler-deploy-drain-restart.sh` is in the script
  header; the installed hook at
  `.git/hooks/pre-commit` (via `scripts/install-hooks.sh`) gained the
  same guard as step 3, after the gitreins guard and lint-guard.sh,
  skipping on `LINT_GUARD_SKIP=1` or a no-Go-files staged set, exit
  non-zero blocking the commit.
- **`tests/test_policy_script_deploy_hash_guard.sh`** — hermetic RED/GREEN
  proof (fixture deploy copy at a temp path, the real live file is only
  ever READ): clean fixture → 0; mutated fixture (`print("STALE...")
  appended`) → 1 with the `[SCHED-PERF-006]` marker on stderr + the
  DEPLOY HASH MISMATCH block echoed; corrupt-live-with-no-sidecar → 4
  with NO sidecar written (no laundering); missing live → 3; python3
  stripped from PATH (coreutils-only) → 5.
- **`tests/test_verify_policy_script_deploy_hash.sh`** (follow-up,
  SCHED-PERF-006 rework) — restart-shape INTEGRATION proof that the
  verify-deploy-restart wiring actually executes the guard rather than
  only promising it in a header: drives `verify-policy-script-deploy-hash.sh`
  exactly as the restart script's verify block would, against a hermetic
  fixture "live". Clean fixture → wrapper exits 0 with `deploy hash OK` on
  stdout; corrupted fixture → wrapper exits 4 (documented ABORT) with the
  `VERIFY ABORT` AND the guard's `[SCHED-PERF-006]` markers on STDERR and
  nothing abort-shaped leaking onto stdout, and the fixture sidecar
  unmodified after the ABORT (no laundering); a relocated wrapper with its
  guard missing → exit 4 with `guard not found` on stderr (fail-closed).
  The header's INSTALL block is now a marked DEPLOY FRAGMENT
  (operator-applied, not automatic) with a `test -x` guard so the wiring
  snippet survives wrapper absence, and the wrapper's stream contract
  (stdout = info, stderr = aborts) is documented and enforced.
  `~/.hermes/scripts/scheduler-deploy-drain-restart.sh` itself remains an
  operator file — untouched by design.

## [1.4.0] — 2026-09-22

Entries accumulated here after `1.0.0`. **This section shipped as part of
v1.1.0** — it was written by `167cc99d`, which is inside the `v1.0.0..v1.1.0`
range — but it was never given a release heading of its own.

### API Conformance (DOGFOOD-001/003/004)

- **snake_case wire format** — `Project`, `Tick`, `Event`, `ProjectUpdates` now carry S02/S06 `json` tags; responses emit `name`, `repo_url`, `cooldown_s`, `active_projects`, etc. per the OpenAPI contract
- **Backward-compatible request decoding** — custom `UnmarshalJSON` on `Project` and `ProjectUpdates` accepts snake_case AND legacy PascalCase keys (`Name`, `CooldownS`, `Enabled`, …); live fleet automation (fleet-auto-heal, stand-in gap-pusher) is unaffected
- **Create defaults** — `POST /api/v1/projects` fills `weight=10`, `priority=5`, `cooldown_s=900`, `decay_rate=1.0` when omitted; the documented minimal body `{name, repo_url, workdir}` now works; new projects stay disabled
- **Error mapping** — SQLite CHECK-constraint violations return `400` with an actionable range message (previously `500`); duplicate name/workdir still return `409`
- **Conformance tests** — `internal/api/conformance_test.go`: 11 tests covering both request spellings, 400/409 mapping, and exact response field names for `/projects`, `/status`, `/ticks`, `/events`
- **Spec S06 approved** — §1.1 conformance section rewritten to match verified behavior; status flipped Draft → Approved
- **README** — fixed `jq '.project_count'` → `jq '.active_projects'`; added "API wire format" note

### Verification Harness (DOGFOOD-002)

- **Fixed `--test-verify` red streak (50+ runs since 2026-07-31)** — fixture projects now get unique workdirs (`tmpDir/<name>`, created via `os.MkdirAll`) so the case-insensitive dup-workdir guard no longer rejects "beta"
- **Priority-ordering check fixed** — the per-eval spawn-order assertion was unsatisfiable: slot-pool goroutines start concurrently, so sub-second `spawned_at` order is scheduler-shuffled, not pack order. The check now asserts first-cycle set membership against the expected greedy-knapsack pack (urgency/priority ordering is still enforced)
- **CI gate** — `.github/workflows/ci.yml` build job now runs `./bin/schedulerd --test-verify 3` after "Build binaries" so the end-to-end verify can't silently rot again

### Observability — commit anatomy (SCHED-PERF-001-B)

- **`cmd/backfill-commit-signals`** — reconstructs the code/board commit split for ticks whose `code_commits`/`board_commits` were never stamped (dry-run by default, `--apply` to write; unmeasurable ticks get the explicit `-1/-1` marker plus a `review_notes` census naming each cause). It re-runs the daemon's own `classifyGitCommits` rather than a second implementation, and differences two canonical measurements (since tick start, since tick end) so a historical row reflects its own tick window instead of every commit the workdir landed afterwards

## [1.1.0] — 2026-09-03

> Tag `v1.1.0` → commit `ca9919574bf235cdbf2f32eeedfdb4c580b3c9e6` (annotated).
> Range `v1.0.0..v1.1.0` — **1117 commits** (~7.5 weeks of fleet operations).
> Composition: 427 board rows, 349 chore/bookkeeping, 106 fix, 57 foreman ticks,
> 52 feat, 39 docs, 16 gitreins, 10 test, 5 perf, 4 ci, 3 spec, 3 dogfood,
> 2 deps, 2 refactor, 2 security, 2 style. **0 breaking-change commits.**
> 169 distinct fleet row ids appear in the range.
>
> Summarised by category with row ids named — see the scope note above.
> The `[Unreleased]` section above (`167cc99d`, API conformance + verification
> harness) also landed in this release.

### Added — scheduling engine

- **Adaptive cooldown** — auto slow-down/speed-up by board progress (`c23963f9`); floor/ceiling/threshold as fleet.toml policy
- **Session resume after restart** — orphan detection + continuation nudges; `X-Hermes-Session-Key: <tick id>` on every spawn for durable tick↔session linkage (`98e8522c`, `6e31e7b3`, SCHED-GAP-074/091)
- **Idle-tick model routing** via `idle_model`/`idle_provider` (`0690b097`, SCHED-GAP-065)
- **Per-project daily/weekly/final budget enforcement** (`fe47d93d`, SCHED-GAP-066)
- **Board-aware pending-task urgency boost** in EVAL selection (`a47075f9`, SCHED-GAP-019)
- **Fleet.toml model/provider fallback chains** (`3e2c487e`, SCHED-GAP-064); ordered model chain (`1f53f44d`, SCHED-GAP-075) with a final-fallback rule when the chain is exhausted or empty (`80ad4c9e`, SCHED-GAP-076)
- **Task-router spawn resolution** — `router_spawn.py` head model/provider with fail-open chain fallback (`9f3cd4aa`, TASK-ROUTER-001)
- **Circuit breaker + retry/backoff** in the spawn failure path — 401/403 records a failure and advances to the next chain hop (`557b8292`, TASK-ROUTER-002)
- **Configurable foreman prompts** — namespace `default_prompt` + per-project append/replace (`374ffe51`)
- **Blackout windows** with `weekdays_only` for DeepSeek off-peak weekends (`92178bc1`); earlier blackout/slowdown hours for peak-pricing control (`49d4478e`)
- **Lazy skill loading** — tick prompt loads `coding-hermes-map` + `foreman` only (`d3cc6df5`)

### Added — namespaces, API, and control plane

- **Namespace-level `model_chain`** — a workspace tier between project and router (`5ad059c3`)
- **Per-namespace `max_concurrent` cap** — serializes duckbrain-sync ticks (`2d3b622a`)
- **Project groups + task templates** — JSONL blocks store wired into the daemon via `--groups-file`/`--templates-file`, with `/api/v1/groups|templates` and an idempotent deploy API (`80184ac7`, `8c5c5c4c`)
- **DELETE `/api/v1/namespaces/{id}`** with the full guard pattern — confirm gate, enabled-member 409, purge hard delete (`053ea50f`, `66f4cd96`, SCHED-GAP-097)
- **DELETE `/api/v1/projects/{name}`** soft delete with confirm + enabled guard, plus purge and failure-rate ghost filtering (`097eab2b`, `b0f34dc2`, DOGFOOD-005/009)
- **Disable provenance** — projects gain `disabled_at`/`disabled_by`/`disabled_reason` (migration v12), stamped on every disable path; resume clears them (`67fdccc3`, GAP-044), with a migration v13 backfill for pre-existing disabled rows (`af485947`, DOGFOOD-010)
- **Failure-rate auto-disable escalator** — `--failure-window`/`--auto-disable-*` flags with TOML and env equivalents, per-project breakdown in `/api/v1/status` (`4da16199`, `261410b2`, SCHED-GAP-018); armed-state visibility in status (`c613d3e4`, GAP-047)
- **Eval-stall watchdog** — forced re-evaluation + HIGH event when `lastEval` is frozen (`fb65daf6`, GAP-042), with one-cycle recoveries demoted to WARN (`57c7e2a3`, `d196cef9`)
- **Zero-select monitoring** — distinct `EVAL-ZERO-SELECT` log + HIGH event when 2 consecutive evals pick 0 while eligible projects exist (`9164a6e1`, GAP-043)
- **GET `/api/v1/config`** resolved-config introspection (`edf845f7`, SCHED-GAP-034)
- **Complete OpenAPI machine spec** — 19 paths at the time, per-operation request bodies, plus the 2 namespace sub-routes that had been missing (`7baa87a8`, GAP-057)

### Added — real tick telemetry

- **Real tick outcome metrics** (tokens, cost, commits) populated from gateway usage and git (`f965b617`, SCHED-GAP-029)
- **Tick cost from the router's PUBLIC per-hop price**, not a hardcoded map (`d2363a65`, SCHED-GAP-078)

### Added — DuckBrain sync

- **Interval flag + 429 backpressure** (`6e256f0a`); 429 treated as retryable with spool-and-replay, health tracking, and alerts (`e30e1b3b`, `b45b5267`)
- **Change detection** — skip unchanged writes per cycle (`790ad2f5`)
- **`X-API-Key` header support** via `DUCKBRAIN_API_KEY`, backwards-compatible when unset (`2a505529`, DB-GAP-039)
- **Startup key validation** — fail fast with a HIGH event on 401 (`8b5f076a`, SCHED-GAP-072)

### Changed

- **`go.mod` module path aligned** to `github.com/coding-hermes/scheduler` (`44a6d552`, GAP-059)
- **Cooldown-authority model reconciled** across `integration.md`, `system-plan-v2.md`, and the config docs — `fleet.toml` re-pins existing projects at every startup, and `fleet-cooldown-policy.py` is the only writer (`c840b4ae`, SCHED-GAP-025)
- **`--schema`/`--show-config` honesty** — effective env values shown, root TOML marked not-loaded until FEAT-005 (`024db0ea`)
- **Operator-set cooldowns are sacred** — `autoSlowdown` no longer escalates pinned tiers (`7cfddca4`)
- **Default foreman model** → `deepseek-v4-flash` on its GA release (`de63bda0`, `e814db63`); foreman provider now passed on gateway spawns so fleet ticks stop riding the main key (`f3919a70`)
- **Exec fallback disabled by default** (`--no-exec-fallback`) — reconnection re-engages HTTP after a fallback start (`b99e0ec3`, GAP-048)
- **Dependency bumps** — `modernc.org/sqlite` v1.54.0→v1.57.0 dropping the retracted libc v1.74.3 (`36ae6bd8`, DEP-001); 16 Go packages updated (`2ed4193e`)

### Fixed

- **Gateway-spawned ticks leaked as zombies** — placeholder session ID + heartbeat + 15-minute stale reaper (`ccea3f97`, S-GAP-003); startup cleanup now only reaps dead-PID ticks so live gateway ticks survive (`043a2b60`, INFRA-012)
- **Starvation boost made monotonic in starvation age** — most-starved p5 projects win slots over p10 ties (`2ff82c6a`, S-GAP-001)
- **Selection starvation + spawn-failure backoff** — every enabled project gets a tick attempt within its starvation window; consecutive failures back off exponentially to a 7200s cap (`9823acb3`)
- **Duplicate concurrent ticks** — running projects excluded from namespace packing (`66fef097`, INFRA-003); project-aware slot release so out-of-order completions stop evicting still-running markers (`1625c3d7`, SCHED-GAP-021)
- **Fallback packer re-spawned in-flight projects after restart** (`3fe90cb9`, SCHED-GAP-030)
- **Cooldown bypass for projects with only failed ticks** — `last_tick_completed` now updates for ALL terminal outcomes (`f05eddee`, `b64c3943`, CRITICAL-EDUOS-COOLDOWN)
- **Permanent exec-fallback loop** closed (`b99e0ec3`, GAP-048); custom-command spawns counted as exec spawns (they were undercounted since INFRA-004) (`79d76638`, GAP-049)
- **Bounded retry for transient gateway spawn failures** (`0ae94ed1`, SCHED-GAP-080)
- **Tick completion gated on session persistence + non-zero output** (`4c6b3a5c`, SCHED-GAP-079)
- **Early stdout pipe-close treated as clean end-of-output** (`32df989c`, SCHED-GAP-081)
- **Board closure-evidence gate** in the tick completion path (`ee78b451`, SCHED-GAP-085); dry-run board writer now commits its row (`563f8600`, SCHED-GAP-084)
- **Dry-run tick writer appended uncommitted rows** to a tracked file (`36c1e531`)
- **Dropped ticks emitted a HIGH spawn event** with an alert at ≥2 consecutive drops (`c6b36047`, GAP-050)
- **Shutdown drain** waits for / aborts in-flight gateway ticks and marks stuck rows failed (`db59b6a0`, SCHED-GAP-077)
- **PAYG foreman key defaulted at EVERY layer**, plus auth-vs-pair 401 discrimination (`a89162b6`)
- **Gateway spawns passed the foreman provider** instead of the main DeepSeek key (`f3919a70`)
- **`last_tick_started` stamped at spawn** in the gateway path — it had been written at session completion (`47afbb4d`, SCHED-GAP-060); exposed in `/api/v1/projects` so `standin-pick.py` stops reading "never" (`6baf946a`, SCHED-GAP-006)
- **Ghost projects prevented** — case-insensitive duplicate project names rejected at registration (`b0200d61`, SCHED-GAP-005); duplicate workdirs blocked at the API level with a decay-zero starvation guard (`863fafff`)
- **`fleet.toml` pins now actually pin existing projects** (`fd532c9d`); unassigned/dangling-namespace projects no longer silently dropped (`075fa993`)
- **Evaluation-cycle fixes** — real urgency in `GET /api/v1/queue` (`ade245fb`, GAP-054); hex colors from `urgencyColor`/`utilColor` (`6eac7f90`, GAP-055); packer cooldown predicate mirrored in zero-select eligibility (`c4b7dd1d`, GAP-050)
- **Migration `--help` and skip diagnostics** — eligibility filters documented and silent skips made visible (`0b9024c7`, `e16befc6`, DOGFOOD-017)
- **Simulation mode actually simulates** — `evaluate()` routes through the sim spawner with unique sim tick IDs (`85884ac1`); `--test-verify` no longer opens the production DB (`0a1a13f9`, DOGFOOD-002); `--test-verify` lazy slot-pool init for test environments (`d161f063`); state mutation guarded against unset env
- **MCP/API conformance** — `fleet_ticks` snake_case wire conformance (`f64ae7f5`, DOGFOOD-016); `fleet_add` defaults `Priority` and validates weight (`593bbf5d`, DOGFOOD-014); `fleet_add` accepts a `repo_url` alias (`ce248519`, DOGFOOD-019); canonical UTC tick id from the spawn endpoint (`7e99fb09`, DOGFOOD-015)
- **Dashboard** — namespace route returns 404 for an unknown namespace instead of 500 (`b563d863`, E2E-001); restart closes the liveness crash (`dbe22840`); SQL `MAX` misuse + int→bool scan bug (`38f4a09b`); a checkout move or typo'd symlink can no longer silently kill every `/fleet` slash command (`b0ad8d01`, DOGFOOD-008)
- **Schema default `cooldown_s` 7200 aligned with the loader** (`0ed3f5ac`, SCHED-GAP-033)
- **Integration test reads snake_case wire fields** (`03ec8ec5`, DOGFOOD-003 follow-up)
- **WAL checkpoints bounded** with a performance audit added to `--test-verify` (`176ad8d7`, DOGFOOD-006)

### Performance

- **Partial covering index** on `ticks(status, completed_at)` — `/api/v1/status` p99 under 100ms at production row counts (`6c34ae1b`, S-GAP-007)
- **Single-pass failure-rate aggregation** — kills a 44-query N+1 down to 1 (`5c40117c`, PERF-001), and the windowed CTE was reverted in favour of an indexed loop plus in-memory `last_evaluation` (`28f745e5`)
- **Dashboard per-project stats batched** (`93f7004c`, DASH-PERF-003); dashboard CI conclusions TTL-cached so the fleet overview renders under 3s (`c63779c2`, DASH-PERF-001); namespace panel N+1 fixed (`36255186`, AUDIT-014); queue tick lookup batched (`eb06ae15`); hot-path benchmarks added (`4577f648`, PERF-BENCH)

### Security

- **Live gateway API key and personal paths scrubbed from the systemd deploy unit** (`eebffe21`)
- **gitleaks allowlist narrowed** (`11dbdca5`)

### Documentation

- **`docs/api.md`** — standalone API reference covering every `/api/v1` route with params, bodies, and error semantics (`a430ec45`, GAP-056)
- **`docs/integration.md`** — operator integration guide (`fa6bbe4a`, SCHED-GAP-010/011/012)
- **`docs/scheduling-strategies.md`** — pluggable `SelectStrategy` design: current / EDF / cost-aware / lottery (`395c64c6`); plus the scheduling doctrine that cost never drives work selection (`ff41b08b`)
- **`docs/fleet-cost-governance.md`** — fleet cost governance spec (`7158e113`, SCHED-GAP-064..068)
- **`docs/skill-size-policy.md`** + fat-skill audit (`fdc1f0e9`, SCHED-GAP-067)
- **`docs/fleet.md`** regenerated repeatedly from the live API (`dc115447`, `6b98be8c`, `525a1c79`, `f2eb1ebb`, and others)
- **README** — stale operator numbers corrected (Go 1.26+, event-driven eval, 16 REST + 14 MCP endpoints) (`378a6511`, GAP-046); a fictional MCP tool table removed (`4946e775`, DOGFOOD-011)
- **`AGENTS.md`** — architecture guide added (`33044d52`), and the board-task selection model (`ecc2f9fc`, GAP-036)
- **Deployment docs** — gateway key out of argv, the local double-nesting layout note, and the `deploy/gateway.env.example` template (`6c3156bc`, GAP-038/039/040)
- **Queue eligibility semantics clarified** — the queue lists ALL enabled projects and `cooldown_s` is seconds-to-dispatchable (`98824379`, SCHED-GAP-063)

### Tests & tooling

- **Coverage build-out** — namespace CRUD (`220e95ac`, AUDIT-009), loop setters + packer helpers (`49a3f6d7`, AUDIT-010), gateway client (`efa71f86`, AUDIT-006), autoSlowdown (`322f9a99`, AUDIT-007), deliver + trimToolNoise (`1a08f80c`), DuckBrain sync (`0ea3e341`), `cmd/` packages (`e921c517`, AUDIT-016), regression tests for worker model defaults (`545effd4`)
- **Spawn-level gateway key regression guard** (`81748d85`, GAP-001)
- **Packer blackout integration tests** (`23acd120`)
- **CI hardened** against the `SA5011` `t.Fatal`-only nil-guard class across 7 files (`481709b7`, `0b30b977`, `990e0fd1`, `7176fa5f`)
- **Go toolchain pinned to go1.26.5** for 17 stdlib vulns (`2591fd40`, S-GAP-002)

## [1.1.1] — 2026-09-03

> Tag `v1.1.1` → commit `3ef83638493df01308165f1d12b439d0c5d4f3b2` (annotated).
> Range `v1.1.0..v1.1.1` — **1 commit**. Patch release.

### Fixed

- **Single-source build version — kill the stale `"1.0.0"` hardcode** (`3ef83638`). The v1.1.0 release shipped a broken version chain: the release workflow injected `-X main.Version` while `main` declared no such variable (a silent linker no-op), so every served identity was hardcoded — `/api/v1/health` and the MCP `serverInfo.version` both reported the stale literal `1.0.0` from a v1.1.0 binary, and no `--version` flag existed at all. Fixed by introducing the `internal/version` package (ldflags value wins; bare builds fall back to Go's native vcs buildinfo as `dev-<shorthash>`; `dev` last), adding `--version` to both `schedulerd` and `migrate`, pointing health/OpenAPI/`serverInfo` at the single `version.Current()` source, and correcting the `-X` import paths in the Makefile and `release.yaml` — plus the release-time version smoke that now fails the workflow when a binary does not report its tag.

## [1.2.0] — 2026-09-13

> Tag `v1.2.0` → commit `b6f7d4ef19251959fc6d031d7232a5e1aefe5712` (annotated).
> Range `v1.1.1..v1.2.0` — **167 commits**: 41 board rows, 74 foreman ticks,
> 13 feat, 10 fix, 7 chore, 5 docs, 5 test, 4 gitreins, 2 spec, 1 dogfood.
> **0 breaking-change commits.**

### Added — concurrent wave scheduling (SCHED-GAP-108..115)

- **Wave manifest ingest** (`a4973b28`, SCHED-GAP-110) — bounded, tolerant, attribution-only
- **Effective tick deadline** (`eea45194`, SCHED-GAP-111) — per-namespace `wave_tick_timeout` with a 4h ceiling and env override
- **Namespace `wave_workers_cap`** (`819e0476`, SCHED-GAP-113) — `WAVE_BUDGET` injection plus tick-boundary shed
- **Wave reaper** (`e5d227aa`, SCHED-GAP-114) — abandonment detection, capped recovery, recover-before-dispatch preamble
- **Wave cost attribution** (`e1ecdd25`, SCHED-GAP-115) — per-worker cost tracking, recovery-safe
- **`/api/v1/status` wave surface** (`a2c5fbc2`, SCHED-GAP-112) — `waves[]`, `wave_depth_total`, `tick_workers[]`
- **Migration v27 + wave model plumbing** (`0d3fc32a`, SCHED-GAP-109) — `worker_count`, wave config, `tick_workers`
- **Design doc** — `specs/S12-concurrent-wave-scheduling.md` (`29186dbf`, cost paths cited in §5.1 by `95fa5062`)

### Added — adaptive cooldown correctness

- **Adaptive cooldown measures commit anatomy, not commit counts** (`37c3a44f`, SCHED-GAP-104)
- **Board progress = net open-row decrease**, not row growth (`db7efd17`, SCHED-GAP-105)
- **Perpetual fixtures invisible to adaptive speed control** (`e861ec38`, SCHED-GAP-106)
- **Task bump** — temporary speed-up with auto-revert and API surface (`19b8ed7b`, SCHED-GAP-107), with `ApplyFleetConfig` skipping the cooldown re-pin while a bump is active (`fd430ef5`, SCHED-GAP-107)
- **Verification report** — zero-output tick count drops 89.7% (`e185e516`, revised metric `01897816`, SCHED-GAP-100)

### Added — zombie session reaper

- **Zombie session reaper for the coding-hermes scheduler** (`a9dad738`) — orphaned sessions are reaped instead of holding slots

### Added — projects API

- **`deliver` and `model_chain` exposed on `PUT /api/v1/projects/{name}`** (`d235e42a`, SCHED-GAP-095)

### Changed

- **Dead-knob sweep** — 4 unused config fields removed (`b2b5e884`, ADV-R02)
- **PM stand-in live scripts versioned** with a ledger-reconciliation helper (`c4faa352`, `3c5307cd`, GAP-048)

### Fixed

- **Zero-token gateway responses classified as failed** (`db4a01db`, SCHED-GAP-102) — previously recorded as completed
- **Same-project double-spawn TOCTOU** closed by reserving the project name at spawn (`e16f9718`, SCHED-GAP-103)
- **Redundant `/api/v1/resume` no longer wedges the eval loop** (`b4e52d09`, GAP-101)
- **Sim-setup actually exercises adaptive cooldown** and survives long runs (`00c2d69d`); dry-runs now exercise adaptive cooldown with dummy boards (`bf1b1b07`)
- **OpenAPI `Project` + `ProjectUpdates` schemas aligned** with the Go source of truth (`17682053`, SCHED-GAP-096)
- **CI-005** — flaky v27 migration wall-clock bound raised to a 2s smoke guard (`914ed95a`)

### Tests

- **INT-001** — adaptive cooldown isolation, config parse, and API roundtrip tests (`3ae010b5`)
- **INT-002** — handler-level integration tests for the blocks API: groups/templates/deploy CRUD, `dry_run`, torn JSONL, `-race` (`36e1b780`)
- **Adaptive cooldown full-cycle verification** (`955baf16`, Bane dry-run request), plus a bump verification suite with RED-check proofs (`38aa7dcc`)
- **SCHED-GAP-103 test wait condition** fixed — `RunningSet` now includes reserved names (`2204a65c`)

### Documentation

- **README** — `BROKEN/STALE` warning + release-check template (`265f961b`, GAP-042)
- **`AGENTS.md`** — the `--version` flag table row (`3d80ed71`, DOC-VERSION-1)
- **`docs/fleet.md`** regenerated from the live API (`90b1cdf3`)

### Ops

- **`fleet.toml`** — adaptive-cooldown keys added to the repo copy (`388b9131`, SCHED-GAP-100)
- **PM ledger drift split from open work** (`1efacf74`, MYPROJECT-GAP-049)
- **Dogfood** — `PROMISING-BUT-ROUGH` verdict; GAP-101 re-proven at HEAD and a sim-setup boot race filed as DOGFOOD-020..023 (`e914566f`)

## [1.3.0] — 2026-09-16

> Tag `v1.3.0` → commit `2c806dac2508d86d6c81ec19bbe72d942d52ec76` (annotated).
> Range `v1.2.0..v1.3.0` — **36 commits**: 20 board rows, 5 fix, 4 feat, 4 chore,
> 1 refactor, 1 test, 1 docs. **0 breaking-change commits.**
> **Note:** the tag push produced no release-workflow run (see `docs/releases.md` §5);
> the published artifacts were verified by re-running the workflow's version smoke
> against the downloaded binaries, and both report `v1.3.0`.

### Added — scheduler advancement (ADV-R03..R08)

- **Clock seam at the evaluate decision point** (`16514e13`, ADV-R04, G6) — deterministic time injection for evaluation, replacing scattered `time.Now()` reads
- **Git-verified board freshness reader** (`9d05dcfa`, ADV-R06, G11) — board state validated against git before trust decisions
- **Board-driven wake + ordering boost** (`7d6aa0b7`, ADV-R07, Option C) — newly filed board work wakes the scheduler early and boosts ordering
- **Observable slot-drop event + configurable slot patience** (`114161e8`, ADV-R08, G3) — dropped scheduling slots emit an event instead of vanishing silently

### Changed

- **Eligibility predicate single-sourced** (`bfb63ca1`, ADV-R03, G5), with a test pinning the `cooldown_s=0` semantics and documenting the intentional alignment (`32b6b28b`)

### Fixed

- **Per-turn deadline distinguishes active long turns from idle hangs** (`f09877d6`, SCHED-GAP-119)
- **Shorter per-turn deadline on the gateway POST** (`16c166d8`, SCHED-GAP-117) — gateway-unreachable ticks fail fast instead of burning the full tick timeout
- **Single canonical fixture registry read by `CountPending`** (`d58b49bc`, ADV-R05, G10)
- **pm-standin ops** — DuckBrain key passed via `DAGGER_ENV` with archive-then-truncate scratch accumulators (`36c257bb`), and `DAGGER_TOOL_MODEL` exported so the launcher honours the DAGGER-130 fail-closed route (`651560d2`)

### Security

- **SEC-001 closed** — leaked-credential scrub verified (tier2 PASS); scan noise 48→34, all documented false positives; rotation tracked as SEC-002 (`3292e244`)

### Documentation

- **`AGENTS.md`** — durable cooldown pins must exist in both stores: the DB ruling plus the `fleet.toml` pin (`dd977e67`, SCHED-GAP-121)

## [1.0.0] — 2026-07-18

### Core Scheduler

- **Dynamic priority-weighted fleet scheduler** — single Go binary replaces 33+ static cron jobs
- **Urgency-based packing** — greedy knapsack fill with configurable weight budget and max concurrency
- **Geometric priority curve** — priority 1-10 maps to intervals from 20 minutes to 24 hours
- **Dynamic cooldown** — derived from priority when explicit cooldown is 0, preventing starvation
- **Auto-slowdown for idle projects** — doubles cooldown after consecutive idle ticks (capped at 4h), resets on first non-idle tick
- **Process-liveness zombie detection** — `/proc/pid/stat` instead of blind timeouts (30min cap rejected)

### HTTP API Spawn (FEAT-003)

- **Zero subprocess overhead** — `POST /v1/responses` to Hermes gateway instead of `exec.Command`
- **No MCP duplication** — duckbrain + gitreins loaded once by gateway, shared across ticks
- **~500MB → 0MB per tick** process overhead eliminated
- **Graceful fallback** — exec.Command when gateway is unreachable
- **Per-foreman MCP optimization** — HERMES_HOME with minimal config (duckbrain+gitreins only, no browser/chimera/flights)

### Dedicated Gateway (FEAT-004)

- **Cgroup isolation** — separate Hermes instance on :8643 with MemoryMax=16G
- **Independent restart cycle** — scheduler OOM doesn't kill main chat
- **Scheduler profile** — minimal MCPs, auto-approve mode, PAYG foreman provider

### API & Control Plane

- **REST API** — 15 endpoints (health, projects CRUD, ticks, events, evaluate)
- **MCP server** — 14 fleet_* tools at `/mcp` endpoint (status, projects, weight, priority, pause/resume, ticks, evaluate)
- **Dark theme dashboard** — HTML at `/` showing fleet status, project cards, tick history
- **Hermes plugin** — `/fleet` slash commands (status, weight, priority, pause, resume, ticks, evaluate)

### Configuration & Infrastructure

- **TOML fleet config** — `--config fleet.toml` for declarative project/namespace seeding
- **Cron migration tool** — `cmd/migrate/` imports Hermes cron jobs.json into SQLite
- **Multi-namespace DuckBrain** — separate namespaces per project with read-replica sync
- **Systemd deployment** — user units with MemoryMax, Restart=always, journal logging
- **Built-in verification** — `--test-verify N` with temp DB, 7-project fleet, 6 invariant checks

### Quality & Reliability

- **Goroutine leak fix** — context-cancellable stdout scanner, explicit pipe closure, tick timeout
- **Memory optimization** — per-chat MCP reduction (500MB → 175MB), MemoryMax=32G for 8 concurrent
- **pprof debugging** — net/http/pprof endpoint for production diagnostics
- **Alert escalation** — configurable thresholds with event emission
- **SQLite schema migrations** — versioned with automatic upgrade path
- **Built-in simulation** — `SimSpawner` for testing without real subprocesses

### Developer Experience

- **Makefile** — build, test, test-full, lint, fmt, migrate, deploy
- **Go 1.26** — latest stable toolchain
- **Vulnerability scanning** — govulncheck integration
- **Conventional commits** — feat/fix/docs/chore with co-author template
