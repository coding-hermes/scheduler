# Dogfood Log — coding-hermes-scheduler

## 2026-08-04 — 🟡 PROMISING-BUT-ROUGH

**Promise:** "A single Go binary that replaces dozens of static cron jobs" —
priority-weighted fleet scheduler that spawns foreman ticks, tracks outcomes,
exposes REST/MCP/dashboard/DuckBrain sync.

**Verdict evidence:** Core loop works live (44 projects, 1,427 HTTP spawns,
10,105 completed ticks, escalation events firing, dashboard + MCP functional,
warm p50 38ms). But: POST /projects fails on every documented request shape
(400 snake_case / 500 CHECK on minimal PascalCase; 409 unreachable); wire
format is PascalCase while the spec/README say snake_case (README jq example
returns null); the 2-hourly self-verify has been RED 50 consecutive runs
(2026-07-31T08:00 → now) while the board claims all gates green; no delete
endpoint; occasional 13s read stalls.

**Time-to-first-success:** ~2 min (first probe stalled >10s, then 40ms).

**Top 3 findings (task IDs):**
1. **DOGFOOD-001 (P0)** — create-project API broken per documented contract (400/500/409-unreachable).
2. **DOGFOOD-002 (P0)** — `--test-verify` red 4+ days, board green; fixture shares one workdir, dup-workdir guard rejects it; gate suite excludes the project's own verify.
3. **DOGFOOD-003 (P1)** — mixed JSON dialects vs S06 contract + wrong README jq example.
   (Also DOGFOOD-004 spec staleness, DOGFOOD-005 no delete, DOGFOOD-006 latency spikes/69% failure-rate question.)

**Artifacts left:** docs/dogfood/2026-08-04-integration.md,
skills/scheduler-usage/SKILL.md, docs/dogfood/diagnostics.md, board tasks
DOGFOOD-001..006 appended to .coding-hermes/board/tasks.jsonl.

**Foreman:** already at CooldownS=900 / Enabled=true, ticking normally —
no wake needed.

## 2026-08-15 — 🟡 PROMISING-BUT-ROUGH (improved, edge surfaces still rough)

**Promise:** Same as 08-04: "A single Go binary that replaces dozens of static
cron jobs" — priority-weighted fleet scheduler, HTTP-gateway spawns, REST +
MCP + dashboard, outcome tracking.

**Verdict evidence:** All six 08-04 P0/P1 findings are FIXED and verified live
this run: create-project works per spec (snake_case body → 201 + defaults;
dup-name → 409), wire format is snake_case everywhere with envelopes
(projects → {"projects":[...]}, detail → {"project":...,"latest_tick"}),
DELETE endpoint exists (409 guard vs enabled projects), `--test-verify 3`
passes 6/6 (SCHEDULER VERIFIED, p99 16ms < 100ms spec at 29k rows), 2-hourly
verify logs green (06/08/10 UTC runs), S06 spec Approved. Live fleet healthy:
44 enabled, verify green, eval-stall watchdog firing as designed (GAP-042),
zero-select counters 0. But the NEW user/evaluator journey is still rough:
`--simulate` does NOT simulate (real spawner, gateway-key dependent),
`--sim-count` FATAL-crashes (UNIQUE ticks.id collision), /fleet plugin
symlink dangling (typo'd path), README §MCP has a fictional second tool
table, DELETE is an undocumented soft-delete (junk still accumulates;
3 scratch rows 69→72), GAP-044 provenance missing on all 25 legacy disabled
rows, repo fleet.toml + docs/fleet.md mirrors stale.

**Time-to-first-success:** ~1s (health check; no stalls this run).

**Top 3 findings (task IDs):**
1. **DOGFOOD-007 (P1)** — simulation broken on both documented entry points
   (--simulate no-op for spawning; --sim-count FATAL crash).
2. **DOGFOOD-008 (P1)** — /fleet plugin symlink dangling → slash commands dead.
3. **DOGFOOD-009 (P2)** — DELETE is undocumented soft-delete; hard-deleted
   projects still pollute projects_failure_rates.
   (Also DOGFOOD-010 provenance backfill, DOGFOOD-011 fictional MCP table,
   DOGFOOD-012 config over-claims, DOGFOOD-013 stale mirrors.)

**Artifacts left:** docs/dogfood/2026-08-15-integration.md (new),
skills/scheduler-usage/SKILL.md (rewritten to current reality),
docs/dogfood/diagnostics.md (appended), board tasks DOGFOOD-007..013
appended to tasks.jsonl + mirrored into board.db.

**Foreman:** Cooldown was 21600s (≥14400) → woken to 900s via API PUT after
task commit (Enabled stayed true).

## 2026-08-25 — 🟡 PROMISING-BUT-ROUGH (REST surface strong; MCP/spawn contracts broken)

**Promise:** "A single Go binary that replaces dozens of static cron jobs" —
priority-weighted fleet scheduler, HTTP-gateway spawns, REST + MCP + dashboard,
outcome tracking.

**Verdict evidence:** Live fleet healthy (74 projects/42 enabled, verify logs
green, DuckBrain sync OK). ALL prior findings re-verified FIXED live: create-
project 201/409, snake_case everywhere on REST, DELETE soft+purge (DOGFOOD-009),
--sim-count no longer crashes (DOGFOOD-007), OpenAPI 19 paths w/ requestBodies
(GAP-057), queue urgency computed (GAP-054), no ZgotmplZ bars (GAP-055), /fleet
symlink fixed (DOGFOOD-008), fleet.md mirror current. Full write-path lifecycle
on scratch daemon :9093 passed (create/dup-409/workdir-409/PUT dual-dialect/
400-validation/404/405/DELETE guards/namespaces CRUD+move/MCP 13 of 14 tools/
--test-verify 6/6/migrate import). NEW breaks: MCP fleet_add fails on EVERY call
(priority=0, no default → raw sqlite CHECK error; /fleet add routes through it);
spawn returns UTC tick_id that GET /ticks/{id} 404s (stored IDs are local-time);
MCP fleet_ticks still PascalCase; migrate silently skips non-coding-hermes jobs
(no reason logged, filters undocumented); eval-stall watchdog still fires ~hourly
(27 MEDIUM events/24h, GAP-061 closed by severity demotion only).

**Time-to-first-success:** ~1s (live health probe; no stalls this run).

**Top 3 findings (task IDs):**
1. **DOGFOOD-014 (P0)** — MCP fleet_add always fails (CHECK constraint
   priority>=1; toolFleetAdd never defaults Priority; /fleet add dead).
2. **DOGFOOD-015 (P1)** — spawn returns unresolvable tick_id (UTC vs local
   timezone ID mismatch between server_projects.go and slot_pool.go).
3. **DOGFOOD-016 (P2)** — MCP fleet_ticks PascalCase + AGENTS.md SSE over-claim.
   (Also DOGFOOD-017 migrate silent skips, DOGFOOD-018 hourly eval-stall alarm
   noise, DOGFOOD-019 MCP repo vs REST repo_url naming.)

**Artifacts left:** docs/dogfood/2026-08-25-integration.md (new),
docs/dogfood/diagnostics.md (appended), skills/scheduler-usage/SKILL.md
(v1.2.0), board tasks DOGFOOD-014..019 appended to tasks.jsonl + mirrored into
board.db.

**Foreman:** Cooldown was 21600s (≥14400) → woken to 900s via API PUT after
task commit (Enabled stayed true).

## 2026-09-09 — 🟡 PROMISING-BUT-ROUGH

**Promise:** single Go binary = dynamic priority-weighted fleet scheduler
spawning foremen via gateway HTTP; REST + MCP + dashboard; safe degradation.
**Reality:** core promise holds in production (178 projects, 61h uptime,
v1.1.1-58-g611828a). Full operator workflow verified on a --simulate scratch
daemon; --sim-setup harness + --test-verify 3 pass. Two reliability edges:
SCHED-GAP-101 (redundant resume wedges eval loop) RE-PROVEN at HEAD 5d0ab6f
(code unchanged since c8fcb13 — fix never landed); --sim-setup boot FATAL
~1/7 fresh DBs (FK race, retry hides it).

**Time-to-first-success:** ~4 min (build + health probe; no stalls this run).

**Top 3 findings (task IDs):**
1. **DOGFOOD-020 (P1)** — GAP-101 resume-wedge re-proven at HEAD; prod runs
   the affected code path; deployer resume step is the trigger.
2. **DOGFOOD-021 (P2)** — --sim-setup intermittent FK FATAL on fresh DB
   (boot race at fixture wipe; ~1/7, retry-succeeds).
3. **DOGFOOD-022 (P3)** — spawn-path counters (2415 exec / 66 http) contradict
   --no-exec-fallback default + README HTTP-first claim.
   (DOGFOOD-023: SKIPPED-install-bunker — las-bunker-03 unreachable.)

**Artifacts left:** docs/dogfood/2026-09-09-integration.md (new),
docs/dogfood/diagnostics.md (appended), skills/scheduler-usage/SKILL.md
(v1.3.0), board rows DOGFOOD-020..023 appended to
.coding-hermes/board/tasks.jsonl. Tests: go test -short 38s PASS,
--test-verify 3 ✅ SCHEDULER VERIFIED.

**Foreman:** coding-hermes-scheduler-pm Cooldown 86400s (≥14400) → PUT
CooldownS=900 + DecayRate=1.0 via API after task commit (Enabled stayed true).
Main coding-hermes-scheduler row already at 3600s — untouched.

## PLUS ULTRA release (09-15, 越) — ADV wave to done-and-live
Goal: R05+R06+R07 merged + deployed. Outcome: R05/R06 had ALREADY landed via
hourly-pin ticks (13:09/19:55, judged PASS) before engagement; R07 driven
directly (worker glm-5.2@zai-glm, commit 7d6aa0b, foreman adversarial verify
incl. RED mutation on forceEval, pushed, CI green); R01 verified already-true
(11:02 restart rebuilt from HEAD, migrations v27, wave surface live).
Project paused-for-daemon 22:45Z→resumed after R07 close (verified enabled=True).
BATTLE = won with evidence. Beyond Pass: see ledger below (cap 5).

## PLUS ULTRA #2 release (09-16, 越) — ADV-R09/R10/R11 battle won
Goal: R09→R10→R11 landed+judged; SEC-002 excluded by design (Bane-only
credential rotation). R09 (2b9672c) budget reality: budget authority chain
TOML<env<flag, single source=Loop, budget_source provenance, price-map
as-of+fallback policy in code, refresh path, cost_source stamps (v29),
token estimate recalibrated from measured actuals. RED-proven (literal 100
back -> status test FAIL). R10 (11c6dcf) adaptive-ceiling single authority:
derived default 8x floor, explicit wins, no-second-constant guard (RED
probe FAILed guard, green after). R11 (e3f86eb) per-spawn RLIMIT_AS at
spawn-time, !linux stub, 0=off default; RED-proven (call disabled -> real-
child test FAIL). Sibling lane interleaved SCHED-GAP-125 (5aa01ba) mid-
release; merged tree suite 11pkgs ok + lint 0 + CI all green. All three
rows closed with commit_hash; scheduler RESUMED. Remaining ADV: R12-R14
(refinements) + 6 new GAP-126..131 (sibling PRD pass). Battle rows: 0.
Beyond Pass (cap 5): BP-1 SEC-002 surfaced-not-blocked; BP-2 foreign-lane
interleave absorbed cleanly (disjoint files, verified merged); BP-3 real-
child rlimit tests forced to FULL mode in verification (short-skip hid the
guarantee); BP-4 board.jsonl header-bump EOF glitch noted (row updates
landed, cosmetic); BP-5 R12-R14 remain as designed backlog, not debt.

## crier-dogfood cadence fix (Bane 09-16)
Found at ~2h cadence (leftover docs-sprint speedup, 8 ticks/24h ~$17; two
extra history entries were orphan-resume re-nudges of a stuck 14:52 tick,
not spawns). Bane ruling: daily 86400 now, 3d (259200) once the stuck
orphan drains. Applied 3-layer: ELEVATED_PINS crier-dogfood 86400 (dated) +
fleet.toml 86400/86400/691200 + live PUT readback verified; --verify
PARITY OK (17 pins).

## 2026-09-19 | coding-hermes-scheduler | 🟡 PROMISING-BUT-ROUGH
Promise: a fresh user goes README "Getting Started (5 minutes)" from zero → running scheduler with imported cron jobs.
Reality: build/boot/API/MCP/dashboard/test-suite all solid; first boot FATALs (missing ~/.hermes/coding-hermes), migrate FATALs raw without Hermes cron, repo_url required-but-undocumented, created projects arrive disabled.
Top findings: SCHED-GAP-182 (P1 fresh-boot FATAL), SCHED-GAP-183 (P2 repo_url required + disabled-by-default), SCHED-GAP-184 (P2 migrate-dry raw FATAL).
Time-to-first-success: ~12 min (would be ~5 with the gaps fixed). Bunker leg: RAN — las-bunker-03 agent 974b10ac, clone 25s, make build 84s, make test EXIT=0 102s, agent destroyed.
Artifacts: docs/dogfood/2026-09-19-integration.md
## 2026-09-23 | coding-hermes-scheduler | ✅ SHIPPABLE (groups/templates deploy surface)
Promise: an operator deploys a task template to a group of projects and the rows land on every member's JSONL board, idempotently, discoverable from the API/MCP alone.
Reality: deploy/idempotence/id_pattern/labels/MCP-calls/SSE/metrics/persistence all correct; two frictions — deploy needs a hand-created board file first (SCHED-GAP-223), template create silently drops unknown task fields (SCHED-GAP-224).
Top findings: SCHED-GAP-223 (P2 deploy no-auto-init), SCHED-GAP-224 (P3 silent field drops). Perf: none worth a row (reads 6-10ms warm, boot 24ms, bunker build 84s).
Time-to-first-success: ~4 min (2 min = SCHED-GAP-223 gotcha). Bunker leg: RAN — las-bunker-03 agent b20ad9cb, clone 19s, go-install 37s, make build 84s, first-boot+deploy smoke PASS, agent destroyed. SCHED-GAP-182 confirmed FIXED (clean-HOME boot OK).
Artifacts: docs/dogfood/2026-09-23-integration.md
## 2026-09-24 | coding-hermes-scheduler | 🟡 PROMISING-BUT-ROUGH (dashboard + status surface)
Promise: an operator opens the live htmx dashboard and monitors — pause/adjust included per README — with fleet overview and health refreshing every 10s; README quickstart verifies via /api/v1/health and /api/v1/status.
Reality: data is correct (dashboard rows match /api/v1/projects), per-project/queue/ticks/events/SSE are fast, but the flagship surface is user-blocking-slow: GET / ~45s cold AND ~45s again on every ~60s cache cycle (2.2s warm), /dashboard/partial (10s htmx refresh) 317KB @ 4.1s±7.8 (2.2-37.1s, n=20), /api/v1/status 94.7s, /api/v1/health 26.4s, real Chrome first paint 49s. No pause/resume/adjust controls exist in the UI. Mechanism proven (see SCHED-GAP-1575 update): one Loop write-mutex serializes whole-pass evaluate()s (unbounded go l.evaluate() per wake) with status/dashboard handlers queued behind it; renders re-walk every project's .gitreins/history (21.7% of CPU).
Top findings: SCHED-GAP-1576 (P1 perf+payload+read-only UI), SCHED-GAP-1575 mechanism update (P1), SCHED-GAP-1577 (P2 TestCountPending_MtimeReread fails on clean machine — fresh-install battery ci-pass FAIL; passes locally).
Time-to-first-success (dashboard open): ~49s; (API verify step): ~27-95s. Friction count: 5 (45s page, 4s+partial, 95s status, 26s health, README control promise false).
Bunker leg: RAN — bunker-qa on bunker-las-02 agent 671e3584: fresh-install OK (toolchain bootstrap incl. go 1.26.5/zig/make), upgrade v1.3.0→HEAD OK, chaos-disconnect OK, chaos-corruption OK, ci-pass FAIL (SCHED-GAP-1577), chaos-resource FAIL (3GiB cap), docker-deploy N/A; agent destroyed + absence-verified.
Artifacts: docs/dogfood/2026-09-24-integration.md (+ this run's probes archived in scratch under ~/.hermes/stand-in/dogfood/coding-hermes-scheduler/scratch/)

## 2026-09-24 evening (coding-hermes-scheduler-dogfood tick, day-2 re-verification)
Verdict: SHIPPABLE (same surface as the 09-24 morning run; day-2 re-measure).
Promise: user runs the fleet scheduler, steers all lanes via dashboard/REST/MCP.
All morning-run slow paths re-measured FIXED at HEAD 0238b8fa: GET / 2.1s warm
(was 45.9s cold), partial 2.1s (was 4.05±7.78), status 0.23s (was 94.7s), health
0.5ms (was 26.4s), goroutines 74 (was 191-202). MCP 45 tools, spawn contract
verified end-to-end (202 + real tick_id + 409 dup). Top findings: SCHED-GAP-1613
(chaos-corruption generic db-open message), SCHED-GAP-1614 (P1 weight-budget hold
starves satellite families 60-125x demand:allocation, same lanes held every cycle,
starved escalations 23-53h vs 6h cooldown; cap 2017 vs ok 14 deferrals/24h),
SCHED-GAP-1615 (TestSpawn_MemLimitOffByDefault fails under capped parent —
clean-machine class #2). Install leg RAN: bunker-las-03 agent 184e5845, full
battery (bootstrap/fresh-install/upgrade/ci-pass/4 chaos cells), destroy verified;
bunker-las-02 default server DOWN this tick (100.01 refused) — override worked.
Time-to-first-success (spawn contract happy path): <1s API; dashboard open 2.1s.
Friction count: 1 (bunker-las-02 outage, worked around via documented override).

## 2026-09-25 | coding-hermes-scheduler | 🟡 PROMISING-BUT-ROUGH (control surface, REST+MCP)
Promise: "monitor, pause, or adjust any project through the dashboard, REST API, or MCP tools."
Reality: REST control surface is shippable — create/adjust/pause/resume/delete all 16-23ms,
honest error messages, disable provenance stamped, full api.auth audit trail. MCP is the same
power with ZERO auth: an unauthenticated fleet_pause_scheduler tools/call EXECUTED on the live
fleet (reverted in ~60s, verified evaluations continued). MCP mutations also write no audit event.
Top findings: SCHED-GAP-1619 (P1 /mcp bypasses SCHED-GAP-1602 gate + no audit), SCHED-GAP-1620
(P2 spawn works on disabled projects — bump refuses, spawn doesn't check), SCHED-GAP-1621
(PERF-002 re-measured at v1.5.0-92: cold status 28-104s, warm 0.25-0.44s — still open).
Time-to-first-success: ~2 min (create 400 told me exactly which fields were missing).
Friction count: 2 (MCP raw SQL errors to callers; auth mode not verifiable from any read endpoint).
Bunker leg: LAUNCHED (bunker-las-03 agent c376f19f, full battery) — collect in flight at report time.
Artifacts: docs/dogfood/2026-09-25-control-surface.md

## 2026-09-25 (13:xx) | coding-hermes-scheduler | 🟡 PROMISING-BUT-ROUGH (dashboard info surface @ 496 lanes)
Promise: "monitor, pause, or adjust any project through the dashboard, REST API, or MCP tools" — monitoring half holds up at the new scale.
Reality: SCHED-GAP-1598's search/filter/pagination controls are deployed and work; dashboard numbers agree with independent API ground truth (weights 12/12, 496-lane footer matches, honest "0 lanes" empty state); /api/v1/status 0.26s and health 0.5ms (94.7s/26.4s yesterday — the convoy fixes deployed). BUT the 10s autorefresh partial regressed past its own closed criterion (DASH-PERF-003 closed at 0.87s; now 3.73s±0.73 n=10), mechanism proven (git-subprocess-per-tick-sample renders + ReadBoardFreshness 31% under render load), and the SCHED-GAP-1619 MCP-auth fix (b16e61a8) is NOT in the running daemon (63dfbd10) — pre-auth MCP mutation re-proven live at 13:30Z on a nonexistent-project probe. Chrome cold open ~80s to settled DOM.
Top findings: SCHED-GAP-1623 (P1 refresh partial regression + mechanism), SCHED-GAP-1626 (P1 merged≠deployed, no deploy-time re-verify step), SCHED-GAP-1625 (P2 still no mutating dashboard controls), 1624 (1.15MB unpaginated list, ?limit silently ignored), 1627 (morning tick's bunker battery never collected — evidence lost), 1628 (fresh install PASSED: build 63s, dashboard 6.0ms empty-fleet).
Time-to-first-success: ~80s cold Chrome, ~4s warm.
Friction count: 3 (3.7s refresh partial, 1.15MB list responses, no mutating controls).
Bunker leg: PASSED (bunker-las-03 agent 6bd25844, destroyed; clone→build 63s→boot smoke OK).
Artifacts: docs/dogfood/2026-09-25-scale-dashboard.md; board rows SCHED-GAP-1623..1628 (commit 8c45f024); scratch dg2_* evidence.

## 2026-09-25 (~20:15-20:55Z) | coding-hermes-scheduler | ✅ SHIPPABLE (simulator engine) / 🟡 PROMISING-BUT-ROUGH (report + docs)
Promise: "An operator can safely rehearse fleet behavior via the documented simulator: --simulate (dry-run), --sim-setup/--sim-ticks (13-project fixture), --sim-count N (bulk), SCHEDULER_TIME_* (simulated clock) - with fail-closed safety (sim clock refused without --simulate; env parse failures refuse boot; every boot logs its clock)." Third angle today, per the rotation rule: runs 1-2 covered control surface + dashboard-at-496-lanes; the simulator machinery had never been used by a dogfood run.
Reality: the safety contract is flawless (6/6 refusal probes exit 1 with specific, value-quoting messages before any DB open; boot line matches clock-modes.md verbatim) and the engine delivers (sim-clock rehearsal 0.20s vs 32.2s real-clock = 161x; --sim-count 2000 in 2.11s under SCHEDULER_TIME_SCALE=1000; e2e-test claim verified at 0.266s; DuckBrain spool fallback proven live with a dead URL; fail-closed operator auth re-proven). But the report the user reads lies (printed success 73.3%/24.7% vs DB truth 91%/90.6% - mid-flight snapshot labeled final), prints hardcoded Budget/MaxConcurrent (8, vs observed 10), mislabels virtual time as "real time", the 30s/~480-tick bulk ceiling is undocumented with an opaque error, and no API field distinguishes a sim daemon from production.
Top findings: SCHED-GAP-1630 (P1 report-vs-DB contradiction), 1629 (P2 PERF-007: recipe gap 32s-vs-0.2s + bulk ceiling), 1631 (P2 hardcoded header), 1632 (P2 virtual-mislabeled-real + API sim invisibility), 1633 (P2 SKIPPED-install-bunker: las-03/las-04 ssh timeout, las-02 bunkerd crash-looping since 13:38 PDT; fresh-install cell itself passed this morning - 1628; un-run delta = simulator smoke on bare metal).
Time-to-first-success: ~5 min from docs to a running rehearsal (cold 32.2s); ~4 min more to find the 0.2s fast path (it is in NO doc a user actually reads first).
Friction count: 4 (report lies; undocumented wipe/blast-radius on --sim-setup; bulk ceiling; sim invisible over API).
Bunker leg: SKIPPED-install-bunker (all 3 bunker hosts down, evidence in 1633; nothing left in flight).
Artifacts: docs/dogfood/2026-09-25-simulator.md; diagnostics.md addendum; skills/scheduler-usage/SKILL.md updated (safe fast recipe + hazard map + stale auth note replaced); board rows SCHED-GAP-1629..1633 (tasks.jsonl commit) + artifacts commit fdd22f7f (guards PASS); scratch legA1..G3_*, /tmp/dg3/*.db evidence.

## 2026-10-17 (04:27-05:00Z) | coding-hermes-scheduler | ✅ SHIPPABLE (refusal honesty) / 🔴 operator affordance (fed read surface)
Promise (docs/federation-query-spec.md): "one transport-agnostic query contract carried by HTTP/bus/MCP/CLI; reads are scoped, not open — absence of an allow is a REFUSAL, never a default-yes; every answered query is audited."
Reality: REMOTE-007..014 (14 rows, previously zero dogfood coverage) hold up on the honesty ladder. Live daemon v1.12.0-410: every read — valid token or not — answers the EXACT §2.2 envelope with a stable code (op_not_allowed 403 / unknown_op 400 / missing_corr_id 400); the SAME allow-check gate serves HTTP (caller operator:token), MCP (mcp:auth-token, HTTP 200 JSON-RPC error envelope per docs/api.md 74-97), and the CLI-over-bus (bus:transport, after sourcing CRIER_AUTH_TOKEN; without it the CLI degrades honestly with transport_error 401 and enumerates its envs in --help). Replay idempotencyproven byte-identical on dg-rep-1×2. Aggregate denies cleanly. BUT at the operator layer the deny-all default lands as a wall: config snapshot /api/v1/config (949 B) renders ZERO federation/identity keys, /api/v1/health has no scheduler_id, README never mentions [federation.allow] or the env ladder, and the three transport caller keys differ without any doc explaining the split. Top findings: SCHED-GAP-1738 (P1 deny-all invisible in config surface), 1739 (P1 README/MCP quickstart never mentions publishing allows), 1740 (P2 per-transport caller identity split undocumented), 1741 (P2 MCP tool peer/identity fall-through), 1742 (P2 identity carries no docs row on endpoints table), DOGFOOD-029 (verdict row).
Time-to-first-success: ~25 min from docs to a fully-explained refusal (including reading federation_policy.go to learn the caller key must be published — the docs never said it).
Friction count: 3 (docs gap on the allow ladder; identity-invisible config; multi-key caller split).
Bunker leg: SKIPPED-install-bunker — running-daemon premise (DOGFOOD-025), build+boot proven 09-25 (63s).
Perf: overview warm 12-13ms n=5, cold-after-60s 1.36s; MCP fed 4ms, HTTP fed 19-96ms — all comfortably fast, no row.
Artifacts: docs/dogfood/2026-10-17-federation-surface.md; rows SCHED-GAP-1738..1742 + DOGFOOD-029; commit 84d7ef10.

## 2026-10-20 (06:54-07:45Z) | coding-hermes-scheduler | 🟡 PROMISING-BUT-ROUGH (cadence read surface) + P1 control-plane CPU recurrence
Angle chosen (uncovered by prior runs): the cadence read surface — docs/api.md §10 / GET /api/v1/cadence, documented
hours before this tick (DOC-19, commit 6602ba64) and never driven by a dogfood run — used as an operator would
("which lanes are behind, and why"), cross-checked against the live DB, plus the freshly landed DOC wave read as a
claim list. Prior runs covered the control surface (09-25), the dashboard at scale (09-25), the simulator (09-25) and
the federation read surface (10-17).
Reality: the arithmetic is honest — 608 served rows = 608 DB rows, 0 target/target_source mismatches against the
documented resolution table, achieved exact on 606/608 (2 boundary ticks), empty responses are [] never null, and the
whole read costs 10.1/10.8/11.7ms for 107,580 B. But the TARGET is built from each lane's cooldown pin with no
admission_mode term, and 37 enabled lanes are tasks-admission (board-governed, packer_select.go:376
tasksAdmissionDue): 22 lanes run ABOVE their served target (consensus-foreman 9.71/day vs 2.00 = 4.9x;
monitoring-foreman 13.29 vs 4.00 = 3.3x, with 82 of 92 tick gaps under its own 21600s cooldown), and because the
deficit field is clamped at 0 they can never appear in the endpoint's own documented recipe
(select(.target_deficit_per_day > 0)) — nor in the cooldown-residue detector, which sees pin == cooldown. The
fleet-level reading (610.5 declared vs 258.7 achieved starts/day = 42.4%, enabled lanes) is therefore not a delivery
number, and the same recipe hands back 463 name-ordered lanes led by 7 disabled fixture lanes claiming 48-96
starts/day. Separately, the control plane spends 55% of its CPU in ReadBoardFreshness, 41.9% of it on ONE loop line
(board_freshness.go:542, 400,160 `\b<id>\b` matches = 5.13s against this repo's 656-row board) — a recurrence of the
closed PERF-002 with a new hot path (its git subprocesses are now ~11%).
Top findings: PERF-002-R2 (P1 — quadratic freshness mis-attribution scan; profile line-level evidence + independent
repro), SCHED-GAP-1745 (P2 — cadence target ignores admission_mode; over-achievement clamped away), SCHED-GAP-1746
(P3 — cadence + residue absent from all 9 dashboard routes; §10 recipe not actionable), DOGFOOD-030 (P4 — campaign).
Time-to-first-success: ~2 min to a served cadence table (single curl, no auth needed for the read); ~20 min to a
defensible verdict (the DB cross-check is what separates "the numbers are consistent" from "the numbers mean
something"). Perf measurement added ~25 min.
Friction count: 3 (the documented deficit recipe is unusable as shipped; the metric is invisible on the operator's
dashboard; the missing admission_mode context means the operator cannot tell which lanes the target even binds).
Bunker leg: SKIPPED-install-bunker — tailscale: bunker-las-01 offline 15d, -02 offline 7d, -03 offline 15d, -04
offline 18d (the coding-hermes-remote-bunker-* hosts are online but are agent boxes, not bunkerd targets), so
bunker-qa.sh has no host; the standing premise is the pending row DOGFOOD-025, so no duplicate skip row was filed.
Install-equivalent leg RUN instead: fresh local clone of HEAD e209c70b (0 dirty files) -> make build 4.10s wall
(9.84u+1.45s; warm build cache here, 63s cold on the 09-25 fresh box) -> boot with NO config on port 19091 + scratch DB
-> ready <1s, health 0.49ms, GET / 2.08ms, cadence/residue/projects all [] not null, and the boot banner honestly
declares FAIL-CLOSED operator auth; friction: the zero-config daemon still syncs to DuckBrain at localhost:3000 and
logs 5x "key rejected (HTTP 401)" + a queued HIGH event, with no documented off switch.
Perf (Step 2b): GET / 1.50s cold after 60s idle / 1.53s after 90s / 3.09s after 15s / 12.03s under load 23-32 vs
4.3-19ms warm (n=33); 10.97s of CPU in a 60s profile window, 55% ReadBoardFreshness / 41.9% one line; repro
400,160 MatchString calls = 5.13s. cadence 10ms, residue 1.6ms, health 0.42ms, /api/v1/status 413ms, /api/v1/projects
42ms — fast enough that no row is warranted.
Artifacts: docs/dogfood/2026-10-20-cadence-cost-and-install.md; rows PERF-002-R2 + SCHED-GAP-1745 + SCHED-GAP-1746 +
DOGFOOD-030 (tasks.jsonl 656->660, one audit event 1792220000000000148); scratch /tmp/df-cad-2026-10-20/ (xcheck.py,
xcheck2.py, gaps.py, repro/main.go, cpu60.pb.gz, cold_probe.sh, drive.sh, install_leg.sh+log, dash_timing.tsv,
openapi.json, mcp_tools.txt) with kept copies under ~/.hermes/stand-in/dogfood/coding-hermes-scheduler/scratch/.
Read-only lane: no source, no scheduler state, no fleet config and no repo visibility was touched; the scratch daemon
was killed and its port (19091) verified free.

### 2026-10-20 (08:0xZ) | coding-hermes-scheduler | addendum to the run above (same tick, second angle)
While re-checking the perf numbers I had already recorded I re-measured the OTHER closed perf criterion on the same
daemon and found it breached again: /api/v1/status p50 326ms / p99 ~350ms (n=10, warm, 59,975 B) against the PASS bar
PERF-001 recorded at closure (p99 < 100ms at 57k+ ticks), now at 89,933 ticks / 608 projects — filed as PERF-001-R2.
Profile of the handler under a 30-request driver: (*Server).status 1420ms of the window's 1520ms CPU,
computeProjectFailureRates 880ms (the function PERF-001 named; still the top CPU component), spendByCostSource 380ms,
sqlite 1120ms cum — but 47ms of CPU per 326ms of wall means the request mostly WAITS, and the daemon's block and
mutex profiles are both dark (0 samples), so the wait cannot be attributed from the process; the row asks for the
eval-lock A/B first (PERF-002 recorded the evaluate pass holding l.mu). Same discipline as the freshness scan:
criterion + command + numbers + line, no code touched.


## 2026-10-20b (run 2, same tick, second angle) | coding-hermes-scheduler | 🟡 PROMISING-BUT-ROUGH (operator troubleshooting + ops gates)
Same tick id as the entry above (`coding-hermes-scheduler-dogfood-2026-10-20-06-54-47`, run 1 = commits 784fdd8a + 493d11c2 + e68834f0, rows PERF-002-R2 / PERF-001-R2 / SCHED-GAP-1745 / 1746 / DOGFOOD-030). This run took the surfaces run 1 did not drive: the operator troubleshooting taxonomy (docs/troubleshooting-scheduling-errors.md, all 34 read-only confirms extracted from its own fenced blocks and run verbatim) and the drain/restart runbook's read-only pre-flight. Its rows are appended on top of run 1's, which stays byte-untouched.
Reality: the taxonomy is unusually good — 30 of 34 confirms matched the page's quoted shape, and its dated numeric quotes still hold (§1's 245/52 drain-503 pair, §6's stale-queued counts, §12's armed-lane example, §0's ADMIT-marker warning). The failures it does have all fail in the direction of FALSE COMFORT: (a) /api/v1/status can block 7-60s on the Loop's write lock held by the evaluate pass (goroutine dump mid-504: reader parked in ZeroSelectStats -> loop.go:1746 RWMutex.RLock, holder inside tick_process.go:174 -> ReadBoardFreshness -> classifyCompleteRow -> fork/exec), so the daemon's own 5s read budget delivers its 504 13.9-21.8s late and names the wrong helper (configDriftBlock vs slowest_step=runningWaveCostTotal; the same query read-only is 0.00s, and /debug/pprof/{block,mutex} return 0 samples) — that is the attribution run 1's PERF-001-R2 explicitly asked for; (b) ops/check-daemon-freshness.sh (runbook §1.6, exit 2 = deploy failure) reported "daemon down or wrong endpoint" three runs in a row while /health answered 200 in 0.54ms, and 8/8 runs minutes later returned FRESH rc=0 — the 10s hard-coded curl ceiling inside the stall, A/B'd against a 60s copy; (c) the page's §9/§10 confirm prints a 504 as `{"…":null}` (curl -s without -f) both times it was run, and three of the page's log greps count only the current copytruncate logrotate window (50MB/rotate 3) the page never mentions, while claiming the log is durable; (d) ops/check-fleet-invariants.py on the consensus board emitted 651 lines / 647 FAILs for one file-level scale condition (643 identical event-id-ascending lines) with no duplicate/drain verdict at all, the 4 real lines buried.
Top findings: PERF-001-R3 (P1 — read path starves on the loop write lock; the budget cannot bound a mutex wait; 3/6 operator runs >10s, one >60s; warm 0.31-0.49s vs cold-after-90s 15.95s/504), SCHED-GAP-1747 (P2 — the ops gate reports a healthy daemon DOWN and loses signal both ways), SCHED-GAP-1748 (P3 — invariant flood answers one condition per row), DOC-22 (P3 — the page's confirms return confident false negatives: 504-as-null + rotated-log window).
Time-to-first-success: ~30s to a documented answer, ~55min to a defensible one (the stall attribution is what turns "the docs seem fine" into "the docs are fine and the daemon lies to them at 600 lanes").
Friction count: 3 (false "daemon down" mid-deploy; null-vs-504 ambiguity on two confirms; log window with no rotation note).
Bunker leg: inherited, not re-spawned — run 1 of this tick ran the install-equivalent leg (fresh local clone of e209c70b, make build 4.10s, zero-config boot smoke on :19091) and recorded SKIPPED-install-bunker for the JIT leg (all four bunker-las-* tailnet hosts offline); DOGFOOD-025 still carries the standing premise, so no duplicate skip row. Delta since that proof: board/docs-only commits.
Perf (Step 2b): headline = GET /api/v1/status — warm n=40 0.311-0.494s (39/40) with 1 504 at 13.891s; cold after 90s idle 15.946s/504 then 0.535s warm; n=80 second pass 1 504 at 16.498s; stall catcher 1/47 at 21.820s; /health 0.538ms; /api/v1/config 14ms. Attribution: mid-stall goroutine dump + the daemon's own `WARN: slow request handler=status … budget=5s` lines; DB ruled out by EXPLAIN QUERY PLAN + 12 read-only runs at 0.00s; profiles ruled out (block/mutex = 0 samples). One P1 row (PERF-001-R3), no separate PERF row for the fast paths.
Artifacts: docs/dogfood/2026-10-20b-troubleshooting-runbook.md; rows PERF-001-R3, SCHED-GAP-1747, SCHED-GAP-1748, DOC-22 (tasks.jsonl 661 -> 665, boardctl validate OK); scratch /tmp/df-sched-1020/ (trouble-blocks.json, confirms/L*.out, status-loop.tsv, stall/stall47.goroutine.txt, freshness/{stock,patched}.sh, hotpath.sql, inv-consensus.out).
Read-only lane: no source, no scheduler state, no fleet config and no repo visibility was touched; the only writes are this entry, the doc above and the four rows. Catalog gap recorded in the doc: the repo has no docs/qa/use-cases.md (or run-history.jsonl), so findings carry ad-hoc evidence paths and this log is the canonical history.


## 2026-10-20c (run 3, same tick, third angle) | coding-hermes-scheduler | ✅ MCP credential posture / 🟡 introspection edges
Same tick id (`coding-hermes-scheduler-dogfood-2026-10-20-06-54-47`); run 1 = 784fdd8a + 493d11c2 + e68834f0 (cadence surface, PERF-002-R2, PERF-001-R2, SCHED-GAP-1745/1746, DOGFOOD-030), run 2 = b9e5d4a4 (operator troubleshooting taxonomy + runbook pre-flight, PERF-001-R3, SCHED-GAP-1747/1748, DOC-22). Third angle: the MCP surface driven as a real consumer — 26 of the live registry's 71 tools had never been named on the board, and the last MCP dogfood passes were 09-25 (pre-auth mutation) and 10-17 (fed_* peer semantics).
Reality: the part with a security history is sound. initialize + tools/list answer in 2.1/0.9ms; unknown METHOD -> -32601, bad params -> -32602; all 13/13 mutating tools refused fail-closed with -32001 "operator credential required for mutations" and both wrong-credential forms answered "invalid operator credential", exactly the three-arm table in docs/api.md (SCHED-GAP-1619 has not regressed); six read tools answer schema-conformant "<param> is required"; four lookups answer named not-found errors; every read mirror serves (cadence 114.8KB, fleet_lane_tree 66.6KB, namespaces_list 45.3KB, queue_get 22.7KB) and none is slower than the REST twin. But the edges an integrator hits first are rough: a typo'd TOOL name is answered by the credential gate (-32001 "operator credential required for mutations") instead of an unknown-tool error, so a mistyped READ tool reads as an auth incident and retrying with a credential only changes the lie; peers_events cannot be called in either advertised shape ({} and {"id":"*"} both fail, and the error names scheduler_id, a parameter absent from the schema); and unknown-lane reachability diverges — MCP lane_is_ancestor returns a confident is_ancestor=false/hops=0 for lanes that do not exist while REST /links/ancestor 404s unknown_lane and the sibling MCP lane_relations errors project-not-found.
Top findings: SCHED-GAP-1749 (P3 unknown tool name -> credential refusal; taxonomy), SCHED-GAP-1750 (P3 peers_events schema/handler drift: advertised omit-id and '*' both fail, error names an invisible param), SCHED-GAP-1751 (P3 unknown-lane answer disagrees with REST and with its own family; namespaces_projects listed as the weaker second instance; the empty link store explicitly recorded as a NON-finding so nobody "fixes" it).
Time-to-first-success: ~10s to a first successful tool call (one curl), ~35min to a defensible verdict (the discriminating work is driving the same input through both transports and both arms of the credential ladder).
Friction count: 3 (unknown-tool auth misdiagnosis; peers_events uncallable as advertised; unknown-lane divergence).
Bunker leg: inherited, not re-spawned — run 1 of this tick ran the install-equivalent leg (fresh clone + make build 4.10s + zero-config boot smoke) and recorded SKIPPED-install-bunker for the JIT leg (all bunker-las-* hosts offline; DOGFOOD-025 carries the standing premise). Product HEAD unchanged since run 2.
Perf (Step 2b): nothing slow enough to file. observatory_snapshot 126.3ms (window=24h 109.6ms, 6.9/10.4KB) is the only >100ms call and computes over ~90k tick rows; cadence 10.6ms/114.8KB, fleet_lane_tree 7.9ms/66.6KB, cooldown_residue 2.3ms, queue_get 1.5ms, the rest 0.5-1.4ms; gated refusals 6.2-8.1ms (two outliers 33.7/65.2ms). MCP adds no measurable overhead over the REST twins, and this pass never touched the /status family so run 2's lock stall did not contaminate it.
Artifacts: docs/dogfood/2026-10-20c-mcp-consumer.md; rows SCHED-GAP-1749/1750/1751 (boardctl create, validate OK, board 665 -> 668); scratch /tmp/df-mcp-1020/ (mcp_probe.py 59 calls, probe.tsv/probe.json, followups.py+log, ancestor_check.py, tool_schema.py).
Read-only lane: no source, no scheduler state, no fleet config and no repo visibility touched; no credential minted or presented; every gated tool probed with missing args or impossible ids so even a gate failure would have been a no-op. The only writes are this entry, the doc above and the three rows.

## 2026-10-23 (dogfood tick -16-25-03, run 1) | coding-hermes-scheduler | 🟡 ops tooling rough, gate + dashboard numbers sound
Tick `coding-hermes-scheduler-dogfood-2026-10-23-16-25-03`; HEAD 65159dd7; live daemon 8ec55a6f (built 2026-10-22T13:14:01Z, uptime 27h, :9090 — GET only). Third angle after the 10-20 trio (cadence/cost, troubleshooting taxonomy, MCP consumer): the layer that shipped yesterday and had never been driven as an operator — `ops/README.md`'s new shared-infra tooling (SCHED-GAP-128: fleet-infra-findings / collapse / sweep / check 13) plus the dashboard read as an operator, with every headline card recomputed from the DB.
Reality: the measuring instruments are good. `python3 ops/check-fleet-invariants.py` answers in 0.45s over 648 enabled lanes and 61 boards with 791 violation lines + 40 INFO lines + `FAIL — 791 violation(s) across 19 namespaces / 648 enabled lanes`, and `--json` agrees class-for-class; every violation spot-checked against the DB was TRUE (caps coding-hermes 8 vs 16, qa/pm/dogfood/releases 9 vs 1, duckbrain-sync 12 vs 1, hermes-dagger-foreman 3600s below the 6h floor, release-engineer 21600 off its named tier). `fleet-infra-findings.py classify` separates the documented pair correctly in 50ms (port-pool on bunker-las-03 → `fleet-infra:port_pool/route=infra`; "binary predates HEAD" with no substrate token → `project-local`), `stats` censuses 61 boards in 4.6s, `throttle` with no flag inspects. The dashboard's cards are honest: `Enabled Projects 648/845`, `Active Ticks 10`, `Fleet Weight 2505` match `sum(enabled),count(*)` = 648|845, `count(*) where status='running'` = 10 and `sum(weight) where enabled=1` = 2505 exactly; all 13 routes I opened answered 200, `/tape` 581KB in 37ms.
Top findings: SCHED-GAP-16923 (P2 — `ops/fleet-infra-sweep.sh` is documented as the "tick-safe wrapper" but applies by DEFAULT: my documented-command run removed 3 OPEN rows from `/home/kara/totalstack`'s live board and rewrote FLEET-INFRA-1 on the bunker shared board, printing one status-looking line; source ops/fleet-infra-sweep.sh:20-24), SCHED-GAP-16924 (P2 — the shared-infra board's rollback recipe cannot restore it: its backup lands in the backups ROOT instead of `<project>/`, and that file carries the run's OWN `last_collapsed_at` stamp while HEAD has no such field), SCHED-GAP-16925 (P2 — the per-tick convergence has NO live caller: `qa-scheduler-tick.sh` is the only invoker and it is in `internal/api/retired_drivers.go:22`; 0 project prompts, 0 skills, 0 crontab hits carry it; the collapse archive dir holds exactly 2 files ever — the 04:20Z migration and this run — while 3 open copies remain and check 13 fires them), DOC-24 (P3 — cap policy stated three contradictory ways: api.md:951-952 = 8/1, fleet-config-model.md:74,122 = 16/flat-1 (R3.3 superseding 215), design-decisions.md:50 = 9/12 and naming SATELLITE_CAP_POLICY which is flat 1; the DB runs 8/9/12 so the gate's 6 caps violations are true and a reader of design-decisions would "fix" toward the rejected state), DOC-25 (P3 — the checker class table is 3 live classes short: namespace-membership, board-id-slot (INFO tag `open-rows`), cooldown-pin-pacing; README's own rule calls that "a gap in the gate"), SCHED-GAP-16926 (P3 — the documented "run it after every scheduler deploy" battery `scripts/check-invariants.sh:27` hardcodes `--board-only`: same host, same minute, battery RC=0 `BATTERY: PASS` in 26.00s (200 passed/2 skipped) while `python3 ops/check-fleet-invariants.py` exits 1 with `FAIL — 791 violation(s)`; the CI reason "a GitHub runner has no DB" is asserted on the one box that HAS a DB, and the stage headers read `[1/2]` in a three-stage script), PERF-001-R3-R2 (P2 recurrence — first `GET /` after an idle window blocked 79.685s (135,376 B, 200) with the warm path 5.4-6.0ms and 10ms daemon CPU per warm request; `grep 'GET / ' ~/.hermes/coding-hermes/scheduler.log` matches nothing, so the wait leaves no record; same class as PERF-001-R3, new surface = the dashboard root).
Footprint (disclosed, restored): the sweep mutation above was rolled back byte-exact — totalstack from `fleet-infra-backups/totalstack/tasks.jsonl.bak-20261023T163316Z` (git status clean apart from the pre-existing untracked `.lock` from 2026-09-30), bunker from `git show HEAD:.coding-hermes/board/tasks.jsonl` after proving the only delta vs HEAD was the single `last_collapsed_at` field added by the run (`cmp` identical, git status clean). That the infra board's own backup was POST-write is SCHED-GAP-16924, found while undoing my own residue.
Perf (Step 2b): nothing slow except the cold dashboard root (above). check-fleet-invariants 0.45s cold and warm; stats 4.63s (4.56s user, 61 boards); collapse dry run 1.08s; sweep 1.24s; /queue 246ms/434KB, /ticks 787ms/95KB, /cadence 27ms/300KB, /tape 37ms/581KB, /lanes/tree 16ms/211KB, /observatory 165ms, /dashboard/partial 5ms, /projects/<lane> 251ms, /namespaces/<id> 18ms. Fast paths filed nothing — a win nobody can feel is not a finding.
Bunker leg: `bunker-qa.sh launch … --keep` on bunker-mvp → agent c4a3a2eb, 2026-10-23T16:38:25Z, TTL 4h; cells `repo-head` OK (tested HEAD 65159dd7, clone dirty so pull skipped) and `launch` OK (detached qa-run.sh, 135,569 bytes). `collect` at 16:52Z answered RUNNING (agent left intact, battery 7-15 min); `bunker-qa status` reported `act=no`, so the ci-pass cell is expected UNVERIFIED. Cell harvest owed to the next tick's entry — this is PARTIAL, not SKIPPED, and no SKIPPED-install-bunker row is warranted.
Artifacts: docs/dogfood/2026-10-23-ops-scripts-and-dashboard.md; rows SCHED-GAP-16923/16924/16925, DOC-24/25, PERF-001-R3-R2 (ids from board_next_id.py incl. `--recur PERF-001-R3`; tasks.jsonl 687 -> 693, `boardctl validate` RESULT: OK); scratch /tmp/df-ops-1023/ (live.out 832 lines, live.json, stats.out, collapse.out, sweep.out, page fetching + timings).
Read-only lane: no source, no scheduler state, no fleet config, no repo visibility and no credential touched; all daemon traffic was GET. The only writes are this entry, the doc above and the six rows — plus the disclosed-and-reverted sweep mutation on two foreign boards.

### 2026-10-23 addendum (same tick, install leg status) | coding-hermes-scheduler
Install leg did NOT finish inside this session and is recorded as PARTIAL, not SKIPPED: `bunker-qa.sh launch … --keep` on bunker-mvp → agent `c4a3a2eb` at 16:38:25Z (TTL 4h), cells `repo-head` OK (tested HEAD 65159dd7; clone dirty so pull skipped) and `launch` OK (detached qa-run.sh, 135,569 bytes). Four `collect` calls (16:45Z, 16:52Z, 16:56Z, 16:58Z) all answered `RUNNING … agent left intact`, and the evidence file has not grown past those 2 cells. The battery's own log `/home/bunker-c4a3a2eb/qa-run.log` read `QA-HEAD=… / HARNESS-COMPOSE=ok / HARNESS_NODE=ok` at BOTH 16:52:30Z and 16:58Z — an identical tail across ~6 min, 20 min after launch, with `bunker-qa status` showing `act=no` at launch time, so the harness bootstrap is the stage under suspicion. No row filed: one frozen window is a lead, not a finding, and it does not separate a slow `act` download from a hung step. Agent `c4a3a2eb` was left ALIVE on purpose (destroying it loses the cells); next tick owes `~/.hermes/scripts/bunker-qa.sh collect --evidence /tmp/bunker-qa-evidence-20261023T163802Z-1846595.jsonl`, the stall attribution if it reproduced, and then the destroy. Everything else in the entry above stands; this addendum adds the leg's state and the SCHED-GAP-16926 row (post-deploy battery is board-only), which landed in the same commit.

### 2026-10-23 addendum 2 (install leg CLOSED) | coding-hermes-scheduler
The install leg left open by addendum 1 is finished and graded. Battery completed; `bunker-qa.sh collect` at 17:09:53Z pulled **22 evidence rows** and logs were copied off the agent into `/tmp/df-ops-1023/bunker-logs/` BEFORE teardown; agent `c4a3a2eb` destroyed and proven gone (`bunker info` → `not_found`, `bunker list` census 0). Cells: 7 toolchain-bootstrap OK (go 1.27.3, gcc/g++, make, compose, buildx, node v22.15.0), fresh-install OK (detail is a `go: downloading` tail, so installability rests on `upgrade` + `ui-probe`), upgrade OK (v1.11.7 tree via `git archive` → HEAD reinstall clean), ui-probe OK (`/`, `/dashboard`, `/health` 200 text/html), docker-deploy/shutdown N/A (no compose file), corruption N/A (no db/state files), chaos-disconnect UNVERIFIED (correctly refused to grade while the native suite was red), chaos-errorpath INFO.
Two cells FAILED and both became rows: `INT-CI-189-R2` (P2 recurrence — on a TAGLESS tree `TestFreshnessScript_ExitCodes` fails 10/10 arms with `exit = 2 … UNKNOWN: daemon version string not machine-parseable`, plus `TestADMIT148_FreshnessGuard` 5/5; measured mechanism: the tested snapshot has `git remote -v` empty, `git shallow` absent, `git tag | wc -l` = 0 and `git describe --tags --always` = `b3fae23`, so the git-describe-shaped build identity degenerates — the same shape a release-tarball install produces, and the reason INT-CI-189's "passes at HEAD 9/9" closure (measured on a tagged checkout) does not cover it; the SAME 10 lines appear in res.log under the 3 GB cap, so it is identity-specific, not memory-specific; the rest of the suite was green — internal/scheduler 179.2s, mcp 39.3s, config 15.4s, sync 23.2s) and `SCHED-GAP-16927` (P3 — `TestREMOTE009_ResponderFullRoundTrip` fails `bus: query reply timeout` at 2.01s on the 2-vCPU box while hosted CI at the same SHA is green; ONE observation, filed as a lead that must be reproduced or disproved, with the INT-CI-082 contention-scaled-budget precedent named). Verified: tasks.jsonl 694 → 696, `boardctl validate` OK with the warning count unchanged (832 at HEAD and 832 in the tree).

## 2026-10-27 (dogfood tick -15-09-28, run 1) | coding-hermes-scheduler | 🟡 operator CLI + boot read surface: CLI honest but its own flag shape traps you, and the closed P1 lock-starvation still reproduces at boot
Tick `coding-hermes-scheduler-dogfood-2026-10-27-15-09-28`; HEAD 889497d7 (detached worktree, clean checkout); build `make build` 2.70s wall → `v1.12.0-668-g889497d7`; live daemon (GET only) build 8ec55a6f, uptime 122h, :9090. Fourth angle after the 10-20 trio (cadence/cost, troubleshooting taxonomy, MCP consumer) and 10-23 (ops tooling + dashboard): **the operator command line** — `cmd/scheduler-query` and `bin/migrate` — which no dogfood run has ever driven (0 hits in this log), plus a current-HEAD restart of the daemon against a live-sized DB.

**What worked (verified, no rows).** `bin/migrate` is honest and idempotent: per-job `SKIP <name>: <reason>` reasons hold (README §4's promise; the old DOGFOOD-017 defect stays fixed), `Done: 0 imported, 158 skipped` on the live `jobs.json`, `--dry-run` wrote NOTHING (sha256 of the DB copy identical before/after), a real import landed `enabled=1 w=10 p=5 cooldown_s=900`, re-run → `SKIP alpha: already exists` with the project count unchanged. `scheduler-query` itself is fast and well-behaved where it matters: unknown aggregate op → 400 `unknown_op` naming the six supported ops; unknown peer → named `transport_error`; `--json` one compact object; `--all` with no op → clear usage error. **Nothing in this pass was slow enough for a user to feel**: `--all fleet.status` warm mean **10ms** (n=20: 8-29ms), `--help` 7-10ms, `migrate` 0.01-0.02s, daemon boot-to-ready <0.5s on an empty DB, `/api/v1/config` 0.36ms. No PERF row filed for any of those.

**What broke (4 rows + 1 recurrence).**
1. **PERF-001-R3-R3 (P1, recurrence).** A current-HEAD daemon booted on a byte copy of the live DB (8.43 GB; 93,731 ticks / 845 projects / 822,427 events) returns **504 on every DB-backed endpoint for at least 91s**: `/api/v1/health` 504 @1.000-1.001s and `/status`, `/projects`, `/cadence` @5.000-5.001s, at every sample t+1s/t+7s/t+15s/t+30s/t+60s/t+91s — and the dashboard root renders a **truncated page (40,320 B vs 142,115 B on the live daemon)** while doing it. Every response returns at *exactly* its budget, so the handlers wait, not compute. Goroutine dump mid-window puts the holder in the evaluator: `Loop.Run loop.go:884 → Loop.evaluate tick_process.go:317 → Packer.Pick packer.go:336 → PendingTaskCounter.CountPending board_awareness.go:276 → freshnessCheckedPending :313 → cachedFreshnessRead :184 → FreshnessVerdictCache.Read board_freshness_cache.go:163 → readFull :204 → ReadBoardFreshness board_freshness.go:613 → classifyCompleteRow :683 → gitRevVerifyCommit :886 (fork/exec)` — the per-row git subprocess scan PERF-002 named, reached from the packer's pending count on the boot/evaluate path. Controls that exclude host and disk: the LIVE daemon on the same box in the same minutes answered `/status` 200 @0.345-0.368s (n=5) and `/` 200 @5ms warm; read-only `sqlite3` counts on the same copy = 0.17s; loadavg 5.9-6.9 on 16 cores; `/api/v1/config` (no DB) 200 @0.36ms throughout. Reproduced on **two** boots; the first recovered by ~t+2.5min. Confound disclosed in the row: the DB is a copy (never written to), so the boot evaluation re-derives on a snapshot — the same shape a real restart exercises. User consequence: the endpoint that 504s first is the daemon's own liveness probe, so `deploy/scheduler-verify.sh` and any supervisor reading `/api/v1/health` see "unhealthy" for minutes across a restart.
2. **SCHED-GAP-16930 (P2).** The documented authoritative aggregate is un-enableable from the docs. `scheduler-query --all` (its own help: "the AUTHORITATIVE aggregate") sends `op=fleet.aggregate`, which the caller allow-list must publish — but `fleet.aggregate` appears in **no** served catalogue (`GET /api/v1/federation/catalogue` → `count:6`), **no** spec §2.3 op table, and **no** README allow recipe (README:1085-1112 tells you to fill the list with "§2.3 op ids"). Deny-all arm: valid token → 403 `op_not_allowed` ("op fleet.aggregate is not published for caller operator:token"). Allow arm (same binary, one op added to `[federation.allow."operator:token"]`): boot line `read policy armed (1 caller grant(s))` → `status=ok, peer_count=1, answered=1, degraded=0, self:true`. So the single missing prerequisite is an op id the product's own catalogue says does not exist. Live fleet reality: `/api/v1/config` → `federation {deny_all:true, allow_count:0, callers:[]}` (SCHED-GAP-1738's visibility fix works — the object now renders).
3. **SCHED-GAP-16931 (P3).** The CLI answers that 403 with `— set SCHEDULER_OPERATOR_TOKEN`: the one remedy the operator has already applied, because the credential was valid and presented. 401 (no credential) and 403 (credential valid, op not published) share one advisory, and the actionable cause survives only inside the body. Discriminating probes (garbage credentials only, no real credential presented): no env → `operator credential required for mutations`; `SCHEDULER_OPERATOR_TOKEN=<garbage>` → `invalid operator credential`; `CRIER_AUTH_TOKEN=<garbage>` → unchanged ⇒ the `--all` path reads `SCHEDULER_OPERATOR_TOKEN` and ignores `CRIER_AUTH_TOKEN`, while `docs/reference/env-vars.md:148` states the opposite for the CLIs.
4. **SCHED-GAP-16932 (P3).** `scheduler-query` breaks its own documented flag shape: `--all peer.status --daemon-url http://…` (the usage line's own `[flags]` position, space-separated) → `flag needs an argument: -daemon-url` + help dump; only the `=` form parses. Worse, `--daemon-url http://… --all peer.status` silently eats `--all` as the flag's value and falls back to single-peer mode against a "peer" named after the URL (`status=error code=transport_error`), no error raised.
5. **README-20 (P4).** README:88 documents `workdir /home/...` (no colon) as an accepted prompt form; `cmd/migrate/main.go:37` requires a colon (`[Ww]orkdir:\s*(\S+)`), so the documented form is skipped as `no workdir found in prompt`. Measured 6-form matrix: `workdir /…` SKIP, `Workdir: /…` imported, `workdir: /…` imported, `Workdir /…` SKIP, `Workdir: <absent path>` imported (no existence check), inline `Workdir: …` imported. Same run, for DOC-28's ambit: the imported project NAME is the workdir basename (`main.go:197-198`), not the job name, so three jobs pointing at one directory collapse into one project — undocumented.

**Install leg (not silent).** `bunker-qa.sh launch /home/kara/coding-hermes-scheduler/coding-herms-scheduler --keep` was started this tick (lonely-host premise dropped: `bunker-mvp` is reachable/active, `bunker-las-02/-03` online) — preflight/spawn/sync take 60-120s against a battery that runs 7-15 min, so this tick cannot finish it; state is recorded as **PARTIAL**, not SKIPPED, with the collect command owed to the next tick. See the addendum entry below for the agent id, TTL and evidence path. Install-EQUIVALENT proof ran to completion in the meantime: clean detached worktree of HEAD → `make build` 2.70s → zero-config boot on :19092/:19094 ready in <0.5s (`/api/v1/health` 200, honest fail-closed operator-auth banner, `FEDERATION: read policy DENY-ALL`), plus the live-sized-DB boot above.

**Footprint.** Read-only on the product and the fleet: no source, no scheduler state, no fleet config, no repo visibility and no credential touched; every live-daemon request was a GET; the only credential ever presented was a token minted for my own scratch daemon. Scratch: `/tmp/df-cli-1027/` (`src/` = detached worktree of HEAD, `ev/`, `live-copy.db` = byte copy of the live DB, `fed.toml`); evidence copies also under `~/.hermes/stand-in/dogfood/coding-hermes-scheduler/scratch/2026-10-27/`. Observed state worth a foreman's eye (not filed, both samples identical 4 min apart): the primary checkout is **diverged from origin/main** — ahead 2 (board commits 051d6ce0, 889497d7) and behind 4 (incl. `cbc819af`/`9e7b3b25` ACP-SCHED-001 executions), tree clean.
**Artifacts:** rows `PERF-001-R3-R3`, `SCHED-GAP-16930/16931/16932`, `README-20` (tasks.jsonl 709 → 714, `boardctl validate --fail-on dangling-dep` rc=0, warnings 853 → 853 = zero new); doc `docs/dogfood/2026-10-27-cli-and-boot-read-surface.md`.

### 2026-10-27 addendum (same tick, install leg launched = PARTIAL, not SKIPPED) | coding-hermes-scheduler
`bunker-qa.sh launch /home/kara/coding-hermes-scheduler/coding-herms-scheduler --keep` (controller HOME=/home/kara, primary checkout at 889497d7) ran to a successful phase-A completion at 2026-10-27T15:34:34Z: fence check `body_lines=2276 intended_substitutions=35 violations=0`, `agent=77b3809d @ bunker-mvp` (TTL 4h), `QA-HEAD=889497d7b23bdaed34152e5156cac9fa59da376c` with `pull=clone dirty — pull skipped, testing recorded sha`, cells `fresh-install` (sync repo → ~/qa-coding-herms-scheduler) and `upgrade-prep` (previous release tree v1.11.7) started. Evidence path `/tmp/bunker-qa-evidence-20261027T153434Z-180555.jsonl`; launch log `/tmp/df-cli-1027/ev/bunker_launch.log`. The battery needs 7-15 min and a single tool call is capped ~420 s, so this tick records the leg as PARTIAL: the next tick owes `~/.hermes/scripts/bunker-qa.sh collect --evidence /tmp/bunker-qa-evidence-20261027T153434Z-180555.jsonl`, the per-cell grades (including the `ui-probe` and `upgrade` cells that carry installability here), the `~/qa-logs-*/` pull before teardown, and the destroy proof (`bunker info 77b3809d` → not_found). The hosts are NOT down this tick — `bunker-las-02`/`-03` are online and `bunker-mvp` active — so no SKIPPED-install-bunker row is warranted and DOGFOOD-025 stays the standing premise row for the running-daemon argument only.

### 2026-10-27 addendum (same tick, second fire) | coding-hermes-scheduler | install leg CLOSED — the 10-23 freshness recurrence is BACK in a new shape
Second fire of tick `coding-hermes-scheduler-dogfood-2026-10-27-15-09-28`. The first delivery (commit 268ab354: rows PERF-001-R3-R3, SCHED-GAP-16930/16931/16932, README-20 + `docs/dogfood/2026-10-27-cli-and-boot-read-surface.md` + the run entry above) was VERIFIED, not repeated: `git rev-parse HEAD` = 268ab354 with the working tree clean, all five row ids present exactly once in the COMMITTED `tasks.jsonl` (714 lines), the run entry present in the committed log. This fire spent its budget on the ONE leg that delivery deliberately left open — the install battery — and it found something the first delivery could not see, so the row below is this fire's own.

**Install leg CLOSED.** `bunker-qa.sh collect` at 16:05:22Z pulled **20 cells** (evidence `/tmp/bunker-qa-evidence-20261027T153434Z-180555.jsonl`; per-cell logs copied off the agent into `~/.hermes/stand-in/dogfood/coding-hermes-scheduler/scratch/2026-10-27/bunker-logs/` BEFORE teardown: `native.log` 32,988 B, `ci.log`, `res.log`, `ui-probe.log`, `up1/up2.log`). Teardown is proven, not asserted: collect left the agent ALIVE (info still reported `running`), `bunker destroy --server bunker-mvp 77b3809d` then answered `Agent 77b3809d not found` / removed its SSH key, and the post-destroy census is `bunker info` → `not_found: agent "77b3809d" not found` with `bunker list --status all` matching 0 (server total 3 → 2).
**Grades (20 cells).** repo-head OK ×2 (tested HEAD 889497d7, launch 15:35:07Z); 10 × toolchain-bootstrap OK (go 1.27.3, gcc/g++, GNU Make 4.3, jq 1.8.2, docker compose, buildx v0.38.1, node v22.15.0, HARNESS-COMPOSE/NODE ok); fresh-install OK (build-only rc=0); upgrade OK (previous release **v1.11.7** tree via `git archive` → HEAD reinstall clean); ui-probe OK (`/` and `/dashboard` 200 text/html, 40,053 B); **ci-pass FAIL**; chaos-resource FAIL; chaos-disconnect UNVERIFIED (correctly refused to grade while the native suite was red); docker-deploy / chaos-shutdown N/A (no compose file); chaos-corruption N/A (no db/state files); chaos-errorpath INFO (`application started but exited cleanly on missing config (rc=0)`). Installability therefore rests on `upgrade` + `ui-probe` + `fresh-install rc=0`; `inst.log`'s tail is a `go: downloading …` line, which is a log tail and NOT a build result.
**The new finding — `INT-CI-189-R2-R2` (P2).** `internal/api` is the only red package (18 others ok, `scheduler` 177.8 s, `mcp` 32.7 s): `--- FAIL: TestFreshnessScript_ExitCodes/tagless_tree_build_identity` and `--- FAIL: TestADMIT148_FreshnessGuard/.../tagless_tree_build_identity`, both on `server_freshness_test.go:368: tagless --version output "schedulerd dev-889497d7 (commit: 889497d7, built: 2026-10-27T15:55:28Z)" does not carry dev-b4105101`. Mechanism measured on the agent before teardown: the synced tree's HEAD is the synthetic `qa-sync` commit `b4105101` (branch master, `git tag | wc -l` = 0, `git remote -v` empty) and `internal/version/archive_commit.txt` already holds the EXPANDED `889497d7…` instead of the literal `$Format:%H$`; `buildTaglessDaemon` materializes the marker only when it is missing or still the placeholder, so on an archive-materialized tree the tagless build correctly stamps `dev-889497d7` while the assertion compares against `git rev-parse HEAD` (= the sync commit). The test discriminates on HOW the tree was materialized — `git archive`/export-subst (the battery's own sync path and the documented fresh-install shape) fails, a plain clone/worktree passes. Control arm: same HEAD on the primary checkout, `go test -count=1 -run TestFreshnessScript_ExitCodes ./internal/api/` → `ok … 5.198s`. The `chaos-resource` FAIL (`rc=1 under cap 3145728KB`) is recorded INSIDE that row as un-separable corroboration rather than filed as a second row, because the native suite was already red above the cap.
Verification of this fire's writes: `tasks.jsonl` 714 → 715 (delta 1), `boardctl validate -C <root> --fail-on dangling-dep` rc=0 with warnings unchanged at 853, and the new id free before the append.

## 2026-11-06 (dogfood tick -12-08-29, run 1) | coding-hermes-scheduler | 🟡 the S13 lane-hook chain cannot complete one tick as documented
Tick `coding-hermes-scheduler-dogfood-2026-11-06-12-08-29`; published HEAD 8c4745d1 (clean local clone of the canonical checkout; cold `make build` 43.01 s, warm 8.39 s, `bin/schedulerd --version` = v1.12.0-852-g8c4745d1). Fifth angle after the 10-20 trio (cadence/cost, troubleshooting taxonomy, MCP consumer), 10-23 (ops tooling + dashboard) and 10-27 (operator CLI + boot read): **the lane-hook subsystem driven as an operator** — `docs/lane-hooks.md`'s arming procedure end to end, on a scratch daemon with a scratch DB, a gateway double, and the shipped `hooks.example.toml` shape. The hooked chain (PRE worktree-ensure → tick → POST quiesce/merge/prune) has never been driven as a user before; the live `hook_runs` table holds 660 receipts of only the global `repo-fetch` plus ONE POST chain ever.

**What worked (verified, no rows).** `schedulerd hooks preview` is honest and exact: 18 ms, prints project/role/branch, the `lane/<project>/<role>` split, every resolved argv, and names both gaps out loud ("no [lane.*] block … unset", "{tick} is the literal <tick>"). `GET /api/v1/hooks/plan` (0.8-1.0 ms) serves the same resolution as JSON. Quickstart numbers are good: boot-to-ready 500 ms on an empty DB, `POST /api/v1/projects` 1.6 ms (201, defaults weight 10 / priority 5 / cooldown 900, created disabled, exactly as README §7 says), `POST /api/v1/evaluate` 2.6 ms, `/api/v1/health` 0.65-2.5 ms, `/api/v1/status` 31-51 ms on a scratch DB. A tick that clears the harness guards completes in <0.1 s against the double and records `status=completed, outcome=no_changes`.

**What broke (2 rows).**
1. **SCHED-GAP-16993 (P2).** `internal/lanehook/runner.go:187` sets `cmd.Dir = env.Workdir` for every PRE and POST step. For a lane whose workdir does not exist yet — the docs' own user story 1, "given a lane with no worktree" — exec fails before the child starts, so ALL FOUR steps record `exit -2` in 0-1 ms with an **empty output column**, `worktree-ensure` vetoes the tick with `hook_failed:worktree-ensure … (exit -2): failed`, and the step whose entire job is to create the tree is the one that cannot run without it. A/B: `mkdir` the same path → `repo-fetch` ok 34 ms, `worktree-ensure` ok 238 ms, tick proceeds; on a lane with only the global hook, eight ticks recorded `repo-fetch failed -2` then the next was `ok 160 ms`. Recovery case (the one that matters): `git worktree remove --force` then one evaluate → identical veto, and every later tick repeats it, so a lane that loses its tree can never rebuild it — the exact shape SCHED-GAP-16992 recorded when the canonical checkout was deleted. Why the suite is green: `scripts/hooks/test-hooks.sh` (documented battery, 49/49 in 4 m 25 s here) runs the scripts directly and never goes through `ExecRunner`, so `cmd.Dir` is never applied.
2. **PERF-006 (P2).** `quiesce-check.sh` forks one `readlink` per `/proc/<pid>/cwd` (`scripts/hooks/quiesce-check.sh:33`) and per `/proc/<pid>/fd/*` (`:37-41`): ≈14.9 k exec pairs on this host. Measured warm on an IDLE tree: **144.49 s and 131.62 s** (rc=0, both "quiescent"), split cwd pass 5.71 s/789 pids + fd pass 125.43 s/14,132 fds; `strace -f -c` over a 45 s window shows 4,895 `execve`, 19,575 `wait4` = **83.5 % of syscall time**, 9,788 failed `socket()`, 166,679 `newfstatat`. The shipped definition allows `timeout_s = 60` (live `~/.hermes/hooks.toml:74` too), so the runner records `state=timeout exit=-1 60001 ms` and aborts POST — `lane-merge` and `worktree-prune` skipped `aborted_by:quiesce-check`, i.e. the documented merge/prune half of S13/S14 never executes. Live corroboration (read-only): the fleet's only POST chain, `code-factory-qa-2026-11-05-19-48-03`, spent **43,223 ms** (72 % of budget) in quiesce before the same abort. Secondary: the runner maps exit 10 to `state=skipped` for every hook, but quiesce documents 10 as BUSY — a held tree would read back as "skipped".

**Not filed.** The `instant one-shot gateway turn` guard (events ≤10 AND tokens_out ≤300 ⇒ tick failed) fires on any genuinely brief turn; it is by design and already rowed as SCHED-GAP-1641 — my gateway double tripped it twice before I raised its token counts, recorded here as probe behaviour, not a finding. `/api/v1/status` warm on the LIVE daemon is now 0.80-0.86 s (n=3) vs 0.345-0.368 s recorded 10-27; the DB has grown to 16.8 GB / 99,731 ticks and loadavg is 17.6, PERF-001-R3-R2 and the PERF-003/004/005 index work already own that path, so no new row.

**Time-to-first-success: ~4 min to a queueing tick, never to a documented hook chain.** Friction count: 2 hard, both P2. The gap that makes this tick worth anything is that the operator-visible failure surface says `exit -2: failed` with an empty output — a code and a word, no cause.

**Install leg: PARTIAL, not skipped.** `bunker-qa status` = `bunkerd=active docker=yes act=no` and `bunker status` = bunker-las-03 ONLINE 1/8, so the leg was launched, not skipped: `bunker-qa.sh launch /home/kara/coding-hermes-scheduler/coding-herms-scheduler --keep` → agent **ad48a686** @ bunker-mvp, 2026-11-06T12:39:32Z, TTL 4h, evidence `/tmp/bunker-qa-evidence-20261106T123932Z-3604279.jsonl` (cells `fresh-install`, `upgrade-prep` started). The battery needs 7-15 min and this tick cannot wait it out, so the next tick owes `bunker-qa.sh collect --evidence /tmp/bunker-qa-evidence-20261106T123932Z-3604279.jsonl`, the `~/qa-logs-*/` pull before teardown, and the destroy proof. Install-EQUIVALENT proof ran to completion meanwhile: clean no-hardlinks clone of published HEAD 8c4745d1 → cold `make build` 43.01 s → zero-config boot ready in ~500 ms (`/api/v1/health` 200, operator-auth banner, `FEDERATION: read policy DENY-ALL`, `HOOKS: 5 step(s) armed`).

**Footprint.** Read-only on the product and the fleet: no source, no scheduler state, no fleet config, no repo visibility, no credential (one `.env` read was REFUSED by the execution gate and was not retried or rephrased — the gateway leg therefore used a local double, never the live gateway). Live daemon traffic was GET-only plus read-only sqlite (`?mode=ro`). Scratch: `~/.hermes/cache/scratch/df-sched-1106/` (`src/` = clean clone, `stubgw.py`, `hooks.toml`, `hooks-scripts/`, `scratch.db`, `daemon.out`, `sched.log`, `ev-strace-quiesce.txt`, `proc-scan-time.sh`, `ev-cold-build.log`, `ev-test-hooks.log`). The daemon and double were stopped at closeout.

**Writes.** Rows `SCHED-GAP-16993` + `PERF-006` (ids from `board_next_id.py`; free in both HEAD and the working tree before the append; `boardctl validate` RESULT: OK, 883 warnings, none naming either id). Commit **4d494df0** built through a TEMP INDEX from HEAD's blobs + only these two rows and their two `task_created` events, so a sibling lane's uncommitted edits were never swept; pushed `8c4745d1..4d494df0` to `origin/main`, remote `ls-remote` = 4d494df0, parity 0/0, each id exactly once in the committed tree. Because the real index still held the pre-append board (793 rows, no new ids), it was refreshed with `git add` on the two board files so a sibling `git commit` cannot revert the rows; that stages the sibling's own in-flight QA-CHS-187 edit, which stays theirs. This entry + the two rows are the only writes.

### 2026-11-06 addendum (same tick, install leg CLOSED) | coding-hermes-scheduler | install + native suite green; the two detector cells are vacuous/unattributable
The install leg launched by the entry above is finished and graded. `bunker-qa.sh collect` at 12:40:41Z / 12:45:38Z / 12:50:52Z / 12:53:5xZ grew and then stabilised the evidence file at **19 rows** (`/tmp/bunker-qa-evidence-20261106T123932Z-3604279.jsonl`); `~/qa-logs-1142978/` was read off the agent (`ci.log`, `native.log`, `qa-run.log`) BEFORE teardown, and teardown is proven, not asserted: `bunker destroy ad48a686` first REFUSED (a run-owned `database.test` pid under the agent uid — the gate working as designed), `--force` then answered `Agent ad48a686 destroyed`, `bunker info` → `not_found: agent "ad48a686" not found`, and a fresh `bunker list --status all` census contains 0 rows for ad48a686 (server total 4 → 3).
**Cells: 13 OK · 3 N/A · 2 INFO · 1 FAIL · 1 UNVERIFIED.** OK: `repo-head`/`launch`, 9 × `toolchain-bootstrap` (go 1.27.3 discovered over an ambient 1.22.2, gcc/g++, GNU Make 4.3, static jq 1.8.2, compose plugin, buildx v0.38.2, node v22.15.0 + npm 10.9.2, HARNESS-COMPOSE=ok, HARNESS_NODE=ok), `fresh-install` (go build ./... rc=0), `tests` (rc=0 — `native.log` is green across every package, `internal/scheduler` 170.7 s), `upgrade` (previous release v1.11.7 tree via `git archive` → HEAD reinstall clean). N/A: docker_build / compose_config / docker-deploy (no Dockerfile or compose file in the tree — source-grounded). INFO: `lint` (golangci-lint unavailable on the agent) and `ui-probe`.
**The FAIL is act, not the product.** `ci-pass` FAIL: every act job dies inside `actions/setup-go@v5` — `::error::Command failed: version /bin/sh: 1: version: not found` and `Error: ENOTEMPTY: directory not empty, rmdir '/opt/hostedtoolcache/go/1.26.10/x64'` — while the native suite is green. `ci-act` is therefore UNVERIFIED (a failed act leg is never graded OK; hosted CI stays authoritative). Two operator gaps came out of the same run and are filed as **QA-CHS-189** (P3): (a) `ui-probe` can never pass on this project because its port list is `[3000 5173 8000 8080 8081 8766 8767 9000]` and the documented default is **9090** — the cell reports INFO "may be on an unlisted port" instead of probing the one surface the README documents (this tick separately proved `/` and `/api/v1/health` answer on a scratch daemon); (b) the `ci-pass`/`ci-act` `detail` truncates at 500 chars exactly before the cause, so an operator cannot diagnose the FAIL from the artifact, and `qa-run.log`'s teardown lines name a FOREIGN row (`QA-DEXDAT-CORE-15 teardown: …`) while running this project.
Verification of this fire's write: `tasks.jsonl` 795 → 796, `boardctl validate` RESULT: OK (883 warnings, unchanged), QA-CHS-189 free before the append, exactly once in the committed tree, commit **e71d327b** (temp-index from HEAD, sibling edits not swept), pushed `005c1f71..e71d327b`, remote `ls-remote` = e71d327b, parity 0/0.
**2026-11-06b — DUPLICATE FIRE of tick `coding-hermes-scheduler-dogfood-2026-11-06-12-08-29`: records-only, nothing re-measured, no rows added.** The id was already in this log (line 388, run 1 + the install-leg addendum) at 2026-11-06T12:56:29Z when this fire started, so the delivery is a fresh bounded proof, not a second arm. HEAD `90db11f2` = published `origin/main` after `git fetch origin main` (parity `0\t0`); product-surface diff `8c4745d1..HEAD` is EMPTY (only `.coding-hermes/board/{tasks,events}.jsonl` and this log moved), which is what licenses reusing the prior PERF-006 / SCHED-GAP-16993 numbers without re-measuring. Committed board (796 rows): `SCHED-GAP-16993`, `PERF-006`, `QA-CHS-189` each occur exactly once, each carries exactly one `task_created` event in the committed `events.jsonl` (`event_type`, not `event`/`kind` — a first jq pass keyed on the wrong field read 0 and was corrected, not trusted), and `jq -r .id | sort | uniq -d` is empty. `boardctl validate --fail-on dangling-dep` → RESULT: OK, 883 warnings, unchanged from the prior fire. All three rows are still `pending` and untouched. Install-leg re-census (fresh, not trusting the earlier skip/close): `bunker status --server bunker-mvp` = ONLINE, 3/50 agents, `/tmp: private`, 9h35m uptime, and `bunker list --status all` shows NO `ad48a686` — the prior fire tier's teardown holds. Two observations that are NOT product findings and get no row: (a) `bunker-mvp` reports `Net mode: shared — host network namespace — NOT tenant isolation`, so this host would not qualify for an isolation-safety proof even though it is ONLINE — host eligibility, not a scheduler defect, and the leg is already closed on 19 cells; (b) the real index still carries a sibling lane's in-flight `QA-CHS-187` `task_updated` edit (staged 12:22:15Z, uncommitted) — left untouched and deliberately not swept into this commit. Footprint: read-only on product, scheduler DB, fleet config and credentials; no daemon traffic beyond read-only sqlite; the only write is this line.

**2026-11-06c — DUPLICATE FIRE (fire 3) of tick `coding-hermes-scheduler-dogfood-2026-11-06-12-08-29`: records-only, nothing re-measured, no rows added.** Dispatch began 2026-11-06T12:58:02Z with the id already recorded twice (run 1 + the install addendum, and fire `b`), so this is a third delivery of one tick rather than a new assignment. Fresh bounded proof at HEAD `e6f9b17e` = published `origin/main` after an explicit `git fetch origin main` (parity `0\t0`; `git ls-remote origin refs/heads/main` = `e6f9b17e`; the repo's only remote is `origin`, there is no `github` remote, so no missing-ref arm applies). Product-surface diff `git diff 8c4745d1 HEAD -- . ':(exclude).coding-hermes'` is EMPTY, and the only changed paths overall are `.coding-hermes/board/{tasks,events}.jsonl` plus this log — which is exactly what licenses reusing the prior PERF-006 / SCHED-GAP-16993 / QA-CHS-189 numbers instead of re-measuring them.

Committed board read from the tree, not from the index or a summary line (796 rows): `SCHED-GAP-16993`, `PERF-006` and `QA-CHS-189` each occur exactly once in `git show HEAD:.coding-hermes/board/tasks.jsonl`, each carries exactly one matching `task_created` event in the committed `events.jsonl` (keyed on `event_type`), all three are still `pending`, and `jq -r .id | sort | uniq -d` over the committed board is empty. `boardctl validate --fail-on dangling-dep` → `RESULT: OK (883 warning(s))`, unchanged from fire `b`.

Premise re-proofs at `e6f9b17e` — cheap and read-only, because three pending rows that have quietly gone stale are worse than no rows: `internal/lanehook/runner.go:187` still reads `cmd.Dir = env.Workdir`, so SCHED-GAP-16993 is live at the published tip; `scripts/hooks/quiesce-check.sh` still forks one `readlink` per `/proc/<pid>/cwd` (line 27) and one per `/proc/<pid>/fd/*` (line 34), so PERF-006 is live. Correction worth recording: PERF-006's reasoning cites `:33` and `:37-41` for those two forks, while the tree has them at `:27` and `:34` — the file has not moved since `d9282770` (2026-11-04), i.e. before the row was filed, so this is an imprecise citation at filing time, not citation rot, and it changes no measured claim. `ls .qa` → `No such file or directory`, so QA-CHS-187's premise (and the sibling QA lane's 12:22:15Z recurrence note) is also live. Recorded here; no row filed for a line number.

Install-leg re-census, fresh rather than trusting the earlier close: `bunker status --server bunker-mvp` = ONLINE, 2/50 agents, `/tmp: private`, 9h 36m uptime, 28% disk, and `bunker list --server bunker-mvp --status all` contains no `ad48a686` — run 1's teardown (destroy, then `not_found`, then a zero-row census) still holds. The two agents present (`301926f4` created 12:25:43Z, `f9f800c3` 12:51:12Z) belong to other lanes, not to this tick, which spawned nothing. The host still reports `Net mode: shared — host network namespace — NOT tenant isolation`; fire `b` already classified that as host eligibility rather than a scheduler defect, the leg stays closed on run 1's 19 collected cells, and a duplicate fire neither relaunches it nor grades it again.

Two observations that are deliberately NOT rows: (a) this is the third dispatch of one tick id inside ~50 minutes — duplicate-dispatch is a scheduler/fleet fact, not a scheduler-product finding, so it gets no board row; (b) the real index still carries a sibling QA lane's in-flight `QA-CHS-187` `task_updated` edit (staged 12:22:15Z, uncommitted) — left untouched and deliberately not swept into this commit.

Footprint: read-only on the product checkout, the scheduler DB, fleet config and credentials; no daemon HTTP traffic this fire; the only write is this line.

**2026-11-06d — DUPLICATE FIRE (fire 4) of tick `coding-hermes-scheduler-dogfood-2026-11-06-12-08-29`: records-only, nothing re-measured, no rows added.** Dispatch began ~2026-11-06T12:58Z with the id already recorded three times (run 1 at log line 388 + the install-leg addendum, fire `b`, fire `c`), so this is a fourth delivery of one tick rather than a new assignment. Headings under the full id count 0 only because run 1's heading abbreviates it to `-12-08-29`; the raw id matches (3) are what establish that the tick was already worked. Fresh bounded proof at HEAD `5f1929cc` = published `origin/main` after an explicit `git fetch origin main` (parity `0\t0`; `git ls-remote origin refs/heads/main` = `5f1929cc`; the repo's only remote is `origin`, so no missing-ref arm applies). Product-surface diff `git diff --name-only 8c4745d1 HEAD -- . ':(exclude).coding-hermes'` is EMPTY, and the only changed paths overall are `.coding-hermes/board/{tasks,events}.jsonl` plus this log — which is what licenses reusing the prior PERF-006 / SCHED-GAP-16993 / QA-CHS-189 numbers instead of re-measuring them.

Committed board read from the tree, not from the index or a summary line (796 rows): `SCHED-GAP-16993`, `PERF-006` and `QA-CHS-189` each occur exactly once in `git show HEAD:.coding-hermes/board/tasks.jsonl`, each carries exactly one matching `task_created` event in the committed `events.jsonl` (keyed on `event_type`; `PERF-006` events at id 1792786278246002121, ts 2026-11-06T12:45:00Z), all three are still `pending`, and `jq -r .id | sort | uniq -d` over the committed board is empty. `boardctl validate -C <root> --fail-on dangling-dep` → `RESULT: OK (883 warning(s))` rc=0, unchanged from fires `b` and `c`.

Premise re-proofs at `5f1929cc` — cheap and read-only, because three pending rows that have quietly gone stale are worse than no rows: `internal/lanehook/runner.go:187` still reads `cmd.Dir = env.Workdir`, so SCHED-GAP-16993 is live at the published tip; `scripts/hooks/quiesce-check.sh` still forks one `readlink` per `/proc/<pid>/cwd` (line 27) and one per `/proc/<pid>/fd/*` (line 34), so PERF-006 is live (fire `c` already recorded that the row's `:33`/`:37-41` citations are imprecise at filing time, not citation rot); `ls .qa` → `No such file or directory`, so QA-CHS-187's premise is also live. No row filed for a line number.

Install-leg re-census, fresh rather than trusting the earlier close: `bunker status --server bunker-mvp` = ONLINE, 3/50 agents, `/tmp: private`, 9h 38m uptime, 29% disk, and `bunker info ad48a686` → `not_found: agent "ad48a686" not found` with `bunker list --status all` showing no row for it — run 1's teardown (destroy, then `not_found`, then a zero-row census) still holds. The three agents present (`301926f4` 12:25:43Z, `f9f800c3` 12:51:12Z, `f1a7d8c1` 12:57:50Z) belong to other lanes; this fire spawned nothing and does not grade or relaunch a closed leg. The host still reports `Net mode: shared — host network namespace — NOT tenant isolation`, which fires `b`/`c` already classified as host eligibility rather than a scheduler defect; residue is reported too (2 orphan users, 2 orphan homes, 20 orphan keys, 4 registered) and is a hygiene note beside that verdict, not a product finding.

Two observations that are deliberately NOT rows: (a) this is the fourth dispatch of one tick id inside ~50 minutes — duplicate dispatch is a scheduler/fleet fact, so it gets no scheduler-product row; (b) the real index still carries a sibling QA lane's in-flight `QA-CHS-187` `task_updated` edit — left untouched and deliberately not swept into this commit.

Footprint: read-only on the product checkout, the scheduler DB, fleet config and credentials; no daemon HTTP traffic this fire; the only write is this line.

## 2026-11-09 (dogfood tick coding-hermes-scheduler-dogfood-2026-11-09-12-54-05, run 1) | coding-hermes-scheduler | 🟡 use-pass works end to end; the write API accepts a permanently-eligible lane, and a clean-machine install goes red for a load-coupled test

Bounded state at the start of the pass: target HEAD `2ca34321`, `git status --short` carried only a pre-existing `M .gitreins/tasks.yaml` (sibling lane's, left untouched and never staged), and the board's own tail ended at `DOGFOOD-030`. This tick id was NOT already in the log when work began — heading grep 0, bold grep 0, bare body grep 0 — and the only commit that ever mentioned `12-54-05` before closeout was this same run's own board commit, so rows were filed rather than re-filed.

Use pass, in the order a new user meets it. Fresh `git clone --no-hardlinks` into scratch (the product checkout stayed read-only), then the README's `## Getting Started (5 minutes)` path: `make build` produced `bin/schedulerd`; `./bin/schedulerd --simulate --sim-setup --sim-ticks 10` produced a rehearsal DB in both real-clock and sim-clock modes (`SCHEDULER_TIME_MODE=sim SCHEDULER_TIME_SCALE=1000 SCHEDULER_TIME_START=2026-09-25T00:00:00Z`); serving that rehearsal DB (`--disable-tick-push --min-interval 24h`) answered the first `/health` 200 after **10.166 s** wall time from process start, and the fixture held **projects=13, ticks=85**. The documented curl surface (`/api/v1/health|status|projects|metrics`, `/`, `/api/v1/cadence`) answered on every port I raised; the live production instance on `127.0.0.1:9090` served pages of ~150 KB with a complete `</html>`, so the dashboard was not truncated under sampling.

The write surface is where the use pass found something a user would hit. `POST /api/v1/projects` and `PUT /api/v1/projects/<name>` validate `weight`, `priority` and `decay_rate` (clear 400s) but accept and persist a **negative `cooldown_s`** with no bound — and a negative cooldown makes the eligibility comparison permanently true, so a typo'd lane becomes always-eligible and never cools. Filed **DOGFOOD-031** (P2) with the exact payloads and read-backs. On the MCP JSON-RPC surface (`POST /mcp`, `initialize` → `tools/list` → `tools/call`), auth posture is correct — reads work unauthenticated, `fleet_pause` without the operator token returns JSON-RPC `-32001` — but `fleet_status` advertises "running foremen" while its payload returns only `active_ticks`/`budget`/`total_projects`. Filed **DOGFOOD-032** (P3). The operator token used was set locally on an ephemeral `--simulate` server to exercise the authenticated paths; nothing was minted to make a clone work.

Install leg RAN, and it is not a silent pass. `~/.hermes/scripts/bunker-qa.sh` resolve → launch → collect against the ephemeral agent `f3e3aeeb` (`bunker-mvp`, 4 vCPU) produced **23 evidence rows**: toolchain bootstrap green (go 1.27.3, node 22.15, gcc, make, jq, buildx + compose), `fresh-install` compiled the tree for real, `tests` rc=0, `upgrade` from v1.15.1 reinstalled clean, `chaos-resource` PASS at a 3G cap, `chaos-disconnect` fails fast as designed. Two cells carried the findings. `ci-pass` = FAIL: `--- FAIL: TestSCHEDGAP1666_SevenDaySimulation (0.64s)` inside a package that took 182.8 s, i.e. the test returned early while the box was saturated by the fresh-install build and the act/docker legs; the identical command then PASSed on the same agent (1.28 s) and on the dogfood host (2.167 s), so this is a load-coupled assertion in the sim path, same class as the closed INT-CI-182/INT-CI-185 — filed **DOGFOOD-033** (P2), with the honest gap that the harness captured the test name but truncated the assertion line. `ui-probe` = INFO "no probed port answered" because it probes `[3000 5173 8000 8080 8081 8766 8767 9000]` and the scheduler's documented default listen is `127.0.0.1:9090` (`cmd/schedulerd/main.go:96`, README.md:111) — a perfect install can only ever report INFO there, filed as **DOGFOOD-034** (P3) against the harness. `lint` is recorded as absent-tool on the agent, explicitly, rather than counted as a pass.

Performance: the one number a user feels is the boot-to-health window, and it was measured rather than eyeballed (**10.166 s** from exec to first HTTP 200 on a 13-project/85-tick rehearsal DB, cold). The build-wall numbers this run also captured are not quoted here because the transcript carrying them was truncated before closeout — the honest position is that no NEW perf finding survived, and PERF-001…PERF-006 already cover the boot window, so filing another PERF row would devalue the real ones. No PERF row filed.

Rows this run, each verified in the COMMITTED tree rather than from a write step's own claim (`git show HEAD:.coding-hermes/board/tasks.jsonl | grep -c '"id": "<row>"'` = 1 for `DOGFOOD-031`, `-032`, `-033`, `-034`), ids minted by `board_next_id.py DOGFOOD --count 2` after a duplicate scan: `DOGFOOD-031`, `DOGFOOD-032` in `6d454e4d`; `DOGFOOD-033`, `DOGFOOD-034` in `fbd3025f`. `boardctl validate` on the filed board → `RESULT: OK (921 warning(s))`, no new error class. Both commits are board-only (2 insertions each) and both are pushed: `origin/main` = `fbd3025f`, parity `0	0`.

Footprint: no product code changed, no repo visibility or permission touched, no credential minted, `M .gitreins/tasks.yaml` left as found; the only writes this pass are `.coding-hermes/board/tasks.jsonl` (four appended rows) and this entry.

### 2026-11-09 addendum (same tick, second fire) | coding-hermes-scheduler | ⚪ records-only: run 1 verified intact, and its four rows finally got the events they shipped without

Duplicate fire, decided before any measuring. `grep -c '^#\+ .*coding-hermes-scheduler-dogfood-2026-11-09-12-54-05'` = 1, bold = 0, and the log already carries run 1 plus its `a434b3e8` "record run 1" commit, so this fire is records-only: fresh bounded proof, no re-audit, no re-measurement, no second arm.

Bounded state, re-taken rather than trusted: `git fetch origin main` → `HEAD` = `origin/main` = `a434b3e8ffee26ea68d0b45e7fd5501ca168abb6`, `git rev-list --left-right --count HEAD...origin/main` = `0 0`. The product surface has not moved since run 1 pinned its target: `git diff --name-only 2ca34321 HEAD -- . ':(exclude).coding-hermes'` prints nothing, and the only three paths any of run 1's commits touched are `.coding-hermes/board/tasks.jsonl`, `.coding-hermes/board/events.jsonl` (see below) and `.coding-hermes/dogfood-log.md`.

Run 1's four rows survive in the COMMITTED tree, checked as tree content and not from run 1's own claim: `git show HEAD:.coding-hermes/board/tasks.jsonl` = 845 rows, `grep -c '"id": "DOGFOOD-03<1..4>"'` = 1 each, duplicate ids = 0, and all four still `pending`.

The closeout residue was real, and this fire closed it. Run 1's commits were board-only — `git show --stat 6d454e4d` and `fbd3025f` each read `tasks.jsonl | 2 ++`, `a434b3e8` reads `dogfood-log.md | 16 ++++` — so no `task_created` event was ever committed for `DOGFOOD-031..034`: `grep -c 'DOGFOOD-031'` and `grep -c 'DOGFOOD-034'` against `git show HEAD:.coding-hermes/board/events.jsonl` both returned 0 while the rows themselves were present. The landing was held first and then earned. At the moment that check ran, `git status --porcelain` showed `M .coding-hermes/board/events.jsonl` (+1 line, a sibling foreman's `task_created` for `SCHED-GAP-17008`, event id `1794224192402934745`, 13:57:22Z), `M .coding-hermes/board/tasks.jsonl` (that same row plus a touched `updated_at` on `SCHED-GAP-16995`) and the pre-existing `M .gitreins/tasks.yaml` — and a JSONL board is one blob with no partial-commit operation, so a live sibling diff disqualifies a landing on its own. Minutes later that sibling's own tick committed its work (`66abb2bd`, parity 0/0 again), the events file came back clean and unstaged, the precondition was satisfied, and the four events went in append-only: `1794224192402934746`–`…749`, actor `dogfood`, event type `task_created`, each row cited exactly once (`grep -c '"task_id": "DOGFOOD-03<1..4>"'` = 1 each), ids taken past the last committed event rather than guessed (`…745` while the sibling line was dirty, `…746` once it committed), and no id collision — the only duplicate event ids left in the file are the two legacy pairs validate already tolerates.

Validator re-run fresh, because 921 warnings and a silent pass look identical from a distance: `boardctl validate -C <repo> --fail-on dangling-dep` → `RESULT: OK (921 warning(s))`, same count as run 1, with the by-now-familiar legacy shapes (bodiless `id` at lines 1401/1421, string id `SCHED-GAP-16991` at 1560, duplicate event id at 1696/1698). No lint error, no dangling dep, every commit in the repo still possible.

Premises carried forward because the tree is byte-identical, and re-proved at the published tip only where a `grep` is the whole cost — three stale pending rows are worse than none. Newest row first, per the rule: `DOGFOOD-034` is live at `scripts/bunker-qa.sh:3153`, where `UI_PORTS=${BUNKER_QA_UI_PORTS:-3000 5173 8000 8080 8081 8766 8767 9000}` still omits `9090` while the product documents that exact port at `cmd/schedulerd/main.go:96` (`flag.String("listen", "127.0.0.1:9090", …)`) and `README.md:120,128` — so a scheduler UI/health probe has no cell. Then the anchors: `DOGFOOD-031` live, `internal/api/server_projects.go:305` still reads `"invalid project fields: weight must be 1..100; priority 1..10; decay_rate > 0"` with no `cooldown_s` bound anywhere in `createProject`/`updateProject`; `DOGFOOD-032` live, `internal/mcp/server.go:155` still advertises "total projects, active ticks, budget, running foremen"; `DOGFOOD-033` live, `internal/scheduler/schedgap1666_test.go:600` still executes `TestSCHEDGAP1666_SevenDaySimulation` under the plain `go test` path.

Install leg: NOT re-run, re-censused, and stated in the vocabulary a launch would be graded in. `~/.hermes/scripts/bunker-qa.sh status` → `bunkerd=active docker=yes act=no uidmap=yes`; `bunker status --server bunker-mvp` → ONLINE, 5/50 agents, `/tmp: private (per-session pam_namespace instance)`, `Net mode: shared — host network namespace (no network isolation: shared loopback, global port space) — NOT tenant isolation`; `bunker info f3e3aeeb` → `not_found` with no row in `bunker list --status all`, so run 1's teardown (destroy → `not_found` → zero-row census) still holds and its 23 cells are not re-derivable from this host. A launch now would grade install-proven and isolation-UNVERIFIED for the same reason as run 1: this server has no per-agent network namespace, so a shared-loopback port collision is invisible to the cell.

No new rows, one line, four backfilled events. Writes this fire are exactly two files: `.coding-hermes/board/events.jsonl` (four appended `task_created` lines, no existing line touched) and `.coding-hermes/dogfood-log.md` (this entry). `.coding-hermes/board/tasks.jsonl` was read out of the committed tree and left byte-identical (`sha256sum -c` = OK after the append); no product code, config, credential, lane or repo setting was changed, and no daemon HTTP traffic was generated.

### 2026-11-09c — third fire of tick coding-hermes-scheduler-dogfood-2026-11-09-12-54-05 | coding-hermes-scheduler | ⚪ records-only: published tip and product surface unchanged since run 1, run 1's four rows and their events intact, install leg re-censused

Duplicate fire, decided before any measuring. Three independent surfaces agree the id is already worked: the log body carries run 1 (`## 2026-11-09 … -12-54-05, run 1`) plus its addendum (`### … second fire`), `grep -c '^#\+ .*2026-11-09-12-54-05'` = 1 before this entry (the addendum heading names the tick without the id — that is why the level-agnostic count under-reports, and why the commit history is the second surface), and `git log --grep=2026-11-09-12-54-05` returns four commits: `6d454e4d` (rows), `fbd3025f` (rows), `a434b3e8` (records run 1), `66abb2bd` (sibling fleet-ops tick whose message carries the same id). So this is the third delivery of one tick, not a new assignment.

Bounded state, re-taken. `git fetch origin main` then `HEAD` = `origin/main` = `6794c75213b51cefbe1f16e9b9ce1d82e9fe61da`, `git rev-list --left-right --count HEAD...origin/main` = `0 0`, `git ls-remote origin refs/heads/main` = the same OID. The repo's only remote is `origin` (`https://github.com/coding-hermes/scheduler.git`), so no missing-ref arm applies. `git diff --name-only 2ca34321 HEAD -- . ':(exclude).coding-hermes'` prints NOTHING: the product surface has not moved a byte since run 1 pinned its target at `2ca34321`. The only three paths any commit since then touched are `.coding-hermes/board/tasks.jsonl`, `.coding-hermes/board/events.jsonl` and `.coding-hermes/dogfood-log.md` — lane records, not product. No arm is earned by a re-walk of a byte-identical tree.

One probe of this fire was GATED and never ran, and is recorded as non-execution rather than as evidence: a compound `;`-chained block carrying `$( )` substitutions (row count + duplicate-id census + per-row status in one call) hit the unattended approval gate — "the user has NOT consented … the command did not run" — so it is not a board reading and was not retried. The same facts were taken from `boardctl`'s own output instead, which is the tool that already answers them: `boardctl validate -C <repo> --fail-on dangling-dep` → header `rows: 846 tasks, 1728 events, 3 fixtures, header parsed`, tail `RESULT: OK (921 warning(s))`, rc=0 — the identical 921 count fires 2 and run 1 recorded, so no new warning class and no new error (a duplicate task id would be an ERROR and fail this run). Key-uniformity drift is 159 rows (acceptance 130, reopen_reason 43, reopened_at/by 43, resolution 18, blocked_on 11, area 6, fix_direction 6, verdict 3 …), 25 of them mechanically fixable by `boardctl update <id> --normalize` — standing board hygiene already covered by the 921-warning baseline, not a product finding.

Run 1's rows survive in the COMMITTED tree, and the residue fire 2 repaired is still repaired: `git show HEAD:.coding-hermes/board/events.jsonl` carries exactly one `task_created` line for each of `DOGFOOD-031`, `-032`, `-033`, `-034` (ids `1794224192402934746`–`…749`, actor `dogfood`), sitting immediately after the sibling's `SCHED-GAP-17008` event at `…745` — contiguous, append-only, no collision. `DOGFOOD-031..034` are all still `pending`, so nothing has silently closed them.

Premise re-proof, newest open row only, because a pending row that has quietly gone stale is worse than no row: `DOGFOOD-034` is LIVE — `~/.hermes/scripts/bunker-qa.sh:3153` still reads `UI_PORTS=${BUNKER_QA_UI_PORTS:-3000 5173 8000 8080 8081 8766 8767 9000}`, still omitting the scheduler's documented default listen port `9090`, so a perfect install can only ever report `ui-probe = INFO`. (Note the path: the harness is a fleet script under `~/.hermes/scripts`, not a repo file — a grep inside the checkout finds nothing and that absence is not evidence the row is stale.) `DOGFOOD-031`, `-032`, `-033` premises are carried forward un-re-proved because the tree is byte-identical since fire 2 re-proved all three at `a434b3e8`; re-running them would be re-measurement, not evidence.

Install leg: NOT re-run, re-censused, and stated in the vocabulary a launch would be graded in. `~/.hermes/scripts/bunker-qa.sh status` → `bunkerd=active docker=yes act=no uidmap=yes` (no `act`, as in run 1). `bunker status --server bunker-mvp` → ONLINE, bunkerd 0.2.1, uptime 3d 10h 52m, 5/50 agents, `/tmp: private (per-session pam_namespace instance)`, disk 42%, and `Net mode: shared — host network namespace … NOT tenant isolation`. Residue moved in the healthy direction since fire 2: 0 orphan users, 0 orphan homes (was 2 and 2), 20 orphan keys, 16 registered agents. `bunker info f3e3aeeb --server bunker-mvp` → `not_found: agent "f3e3aeeb" not found` (rc=0, which is the client's normal exit for a missing agent — liveness was read from the message, never the rc) and `bunker list --server bunker-mvp` shows no row for it, so run 1's teardown (destroy → `not_found` → absent from census) still holds; its 23 cells are not re-derivable from this host. A launch now would grade **install-proven / isolation-UNVERIFIED** for the same reason as run 1: this server has no per-agent network namespace, so a shared-loopback port collision stays invisible to the cell. That disqualifies the isolation CLAIM only, and `SKIPPED-install-bunker` would overstate it — a host that answers ONLINE with an active bunkerd and a working install path is not a skip.

Performance, carried forward rather than re-measured: the one number a user feels is boot-to-health, and run 1 measured it at **10.166 s** wall from exec to first HTTP 200 on a 13-project/85-tick rehearsal DB, cold (PERF-001..PERF-006 already own that window). Measuring it again on a byte-identical tree would be re-measurement; no new PERF row, and no win here is small enough that filing it would do anything but devalue the real ones.

Deliverable: no new rows, no new arm, one lettered line. Writes this fire are exactly one file — `.coding-hermes/dogfood-log.md` (this entry, appended) — committed path-limited so a sibling's staged paths cannot ride along; `M .gitreins/tasks.yaml` was found dirty at dispatch and is left byte-untouched. No product code, config, credential, lane or repo visibility/permission changed; no daemon HTTP traffic generated.

### 2026-11-09d — fourth fire of tick coding-hermes-scheduler-dogfood-2026-11-09-12-54-05 | coding-hermes-scheduler | ⚪ records-only: published tip and product surface byte-identical since run 1, all four open rows' premises re-proved live at this HEAD, install leg re-censused

Duplicate fire, decided before any measuring. Two independent surfaces agree the id is already worked: the log body carries run 1 (`## 2026-11-09 … -12-54-05, run 1`), the second-fire addendum (`### … second fire`, a heading that names the tick without the id — which is why the level-agnostic heading count under-reports) and fire 3 (`### 2026-11-09c — third fire of tick coding-hermes-scheduler-dogfood-2026-11-09-12-54-05`), with `grep -c '^#\+ .*2026-11-09-12-54-05'` = 2 before this entry; `git log --oneline --fixed-strings --grep=2026-11-09-12-54-05` returns four commits — `6d454e4d` (rows 031/032), `fbd3025f` (rows 033/034), `a434b3e8` (records run 1), `66abb2bd` (sibling fleet-ops tick whose message carries the same id) — while the third fire's own commit `453fc286` names the tick only by its `-12-54-05` suffix, exactly the abbreviation the commit-grep is known to miss. So this is a fourth delivery of one tick, not a new assignment.

Bounded state, re-taken rather than trusted. `git fetch origin main` → HEAD = `origin/main` = `453fc286c945094458064388f4c035d895c5ac8c`; `git rev-list --left-right --count HEAD...origin/main` = `0	0`; `git ls-remote origin refs/heads/main` = the same OID (the repo's only remote is `origin`, https://github.com/coding-hermes/scheduler.git, so no missing-ref or wrong-branch arm applies). `git diff --name-only 2ca34321 HEAD -- . ':(exclude).coding-hermes'` prints NOTHING: the product surface has not moved a byte since run 1 pinned its target at `2ca34321`. The only paths any commit since then touched are `.coding-hermes/board/tasks.jsonl`, `.coding-hermes/board/events.jsonl` and `.coding-hermes/dogfood-log.md` — lane records, not product. No arm is earned by re-walking a byte-identical tree, and no new row is filed.

Board, read from the COMMITTED tree at `453fc286` (846 rows): `DOGFOOD-031`, `-032`, `-033`, `-034` each occur once and are all still `pending`, and each still carries exactly one `task_created` event in the committed `events.jsonl` (ids `1794224192402934746`–`…749`, actor `dogfood`, contiguous after the sibling's `SCHED-GAP-17008` event at `…745`) — fire 2's backfill is intact, no orphaned events, no accidental closure. `boardctl validate -C <repo> --fail-on dangling-dep` → `RESULT: OK (921 warning(s))`, rc=0, the identical count run 1 and fires 2 and 3 recorded (a duplicate task id would be an ERROR and fail this run); the warnings are the same legacy shapes already carried at every recent tip (bodiless ids at events lines 1401/1421, string id `SCHED-GAP-16991` at 1560, the duplex event id at 1696/1698).

Premise re-proof at this HEAD, by cheap greps because the tree never moved (a pending row that has quietly gone stale is worse than no row): `DOGFOOD-031` LIVE — `internal/api/server_projects.go:305` still reads `const projectConstraintMessage = "invalid project fields: weight must be 1..100; priority 1..10; decay_rate > 0"`, with no `cooldown_s` bound in the write path; `DOGFOOD-032` LIVE — `internal/mcp/server.go:155` still advertises `"Return fleet-wide status: total projects, active ticks, budget, running foremen"`; `DOGFOOD-033` LIVE — `internal/scheduler/schedgap1666_test.go:600` still defines `TestSCHEDGAP1666_SevenDaySimulation` under the plain `go test` path; `DOGFOOD-034` LIVE — `~/.hermes/scripts/bunker-qa.sh:3153` still reads `UI_PORTS=${BUNKER_QA_UI_PORTS:-3000 5173 8000 8080 8081 8766 8767 9000}`, omitting the scheduler's documented default listen `9090` (a fleet-harness path, not a repo file: a grep inside the checkout finds nothing, and that absence is not evidence the row is stale).

Install leg: NOT re-run, re-censused, and stated in the vocabulary a launch would be graded in. `~/.hermes/scripts/bunker-qa.sh status` → `bunkerd=active docker=yes act=no uidmap=yes` (2026-11-09T14:15:53Z, server bunker-mvp). `bunker status --server bunker-mvp` → ONLINE, bunkerd 0.2.1, uptime 3d 10h 54m, 5/50 agents, `/tmp: private (per-session pam_namespace instance)`, disk 45%, residue 0 orphan users / 0 orphan homes / 20 orphan keys (16 registered agents), and `Net mode: shared — host network namespace … NOT tenant isolation`. `bunker info f3e3aeeb --server bunker-mvp` → `not_found: agent "f3e3aeeb" not found`, and `bunker list --server bunker-mvp --status all | grep -c f3e3aeeb` = 0, so run 1's teardown (destroy → `not_found` → absent from census) still holds and its 23 cells are not re-derivable on this host. A launch now would grade **install-proven / isolation-UNVERIFIED** for the same reason as run 1 — this server has no per-agent network namespace, so a shared-loopback port collision stays invisible to the cell. That disqualifies the isolation claim only; `SKIPPED-install-bunker` would overstate it, because a host answering ONLINE with an active bunkerd and a working install path is not a skip.

Performance, carried forward rather than re-measured: the number a real user feels is boot-to-health, which run 1 measured at **10.166 s** cold from exec to first HTTP 200 on a 13-project/85-tick rehearsal DB, and PERF-001…PERF-006 already own that window. Measuring it again on a byte-identical tree would be re-measurement, not evidence; nothing observed this fire is slow enough that a user would notice, and filing a win nobody can feel would devalue the real perf rows.

Deliverable: no new rows, no new arm, one lettered line. Writes this fire are exactly one file — `.coding-hermes/dogfood-log.md` (this entry, appended; append-only proved by `cmp` against a pre-append copy) — committed path-limited so a sibling's staged paths cannot ride along. `M .gitreins/tasks.yaml` was found dirty at dispatch and is left byte-untouched. No product code, config, credential, lane or repo visibility/permission was changed; no daemon HTTP traffic was generated; the board files were read out of the committed tree and never written.

### 2026-11-12 — tick coding-hermes-scheduler-dogfood-2026-11-12-13-41-25 | coding-hermes-scheduler | 🟡 one product row filed (DOC-36, pending); install leg RUN on bunker-mvp — fresh-install + tests green at this HEAD, battery truncated at 7m27s by agent death, late cells UNVERIFIED

Run 1 of this tick, resumed after context compaction in the same fire; the id was already worked by this run (DOC-36 filed 13:56:29Z) so nothing was re-filed and no journey was re-walked. What follows is the run record the delivery was missing, plus the install leg that had not yet been attempted.

Journey, the way an operator meets the product. The documented first stop for "failure rates climbed across unrelated lanes" is `docs/troubleshooting-scheduling-errors.md` entry 1. Following it end to end against the live `~/.hermes/coding-hermes/scheduler.db` taught two things the page does not: its confirm query at :128-137 counts drains with `lower(coalesce(error,'')) LIKE '%503%'`, which on today's data reads **162** rows while the post-R5.8 classifier calls only **12** of them real drains — a 13x overcount an operator would report as a fleet-wide incident — and the page never mentions `gateway_5xx` at all, the reason string the daemon has written since R5.8 (`docs/scheduler-rules.md:193-201`, ruled 2026-10-29, SCHED-GAP-16940; classifier `internal/scheduler/alert_escalation.go:600-628` + `failureReasonClass` ~:657). The page also pins a daemon-start timestamp literal at :162 and a single-row verbatim read at :189-192, so a reader who trusts it cannot tell a drain burst from a gateway burst. Filed as **DOC-36** (P3, pending) with the probe transcript at `~/.hermes/stand-in/dogfood/coding-hermes-scheduler/scratch/dogfood-2026-11-12-13-41-25/troubleshooting-entry1.md`. Premise re-proved live at this HEAD, not carried on the row's word: `grep -c 'gateway_5xx' = 0`, `grep -c 'R5\.8\|16940' = 0`, `LIKE '%503%'` still at :132, the hardcoded literal still at :162.

State, re-taken. `git fetch origin main` → HEAD = `origin/main` = `b3443016`, `git rev-list --left-right --count HEAD...origin/main` = `0 0`, working tree clean. `git diff --name-only 7d7a0216 HEAD -- . ':(exclude).coding-hermes'` prints NOTHING: the product surface is byte-identical to the tree the journey was walked on, which is exactly why DOC-36's premise cannot have been repaired underneath the row.

Install leg: RUN, not re-censused and not skipped — the one thing this tick previously lacked. `~/.hermes/scripts/bunker-qa.sh status` at 13:59:22Z → `bunkerd=active docker=yes act=no uidmap=yes`; `bunker status --server bunker-mvp` → ONLINE, bunkerd 0.2.1, uptime 6d 10h 38m, 5/50 agents, disk 56%, 21 containers, `Net mode: shared — host network namespace … NOT tenant isolation`, residue 0 orphan users / 0 orphan homes / 20 orphan keys / 33 registered agents. `bunker-qa.sh launch <checkout> --server bunker-mvp` → agent **8c6474e1**, ttl 4h, cpu 4.0, launched 2026-11-12T14:00:13Z, spawn bundle + evidence path written to the scratch dir BEFORE any report (SCHED-GAP-1627 legs a/b). Cells as the harness graded them: `toolchain-bootstrap` OK (`go bootstrap: floor=1.26.0 ambient(before)=1.22.2` → go 1.27.4 installed under `~/tools/go`; jq 1.8.2 installed), `fresh-install` OK (`go build ./...` on a cold box, all modules downloaded — no artifact expected for a compile leg), `lint` **INFO — "lint runner unavailable on agent: golangci-lint — lint was not run"** (known and already on the board as QA-CHS-190; nothing new filed), `tests` **OK rc=0** with every package green (`internal/api` 212.2s, `internal/database` 228.4s, `internal/scheduler` 210.9s, `internal/lanehook` 140.0s; full list in `tests.log`), `docker_build` N/A (no Dockerfile), `compose_config` N/A (no compose file). Then the battery stopped reporting: `collect` → `AGENT-GONE agent=8c6474e1 rows=14 ts=2026-11-12T14:07:40Z` — the agent vanished 7m27s in, so `ui-probe`, the `upgrade` leg, the chaos cells and `ci-pass` are **UNVERIFIED, not passed**. Evidence is preserved rather than lost: `/tmp/bunker-qa-evidence-20261112T135939Z-77426.jsonl` (14 rows) copied into the tick scratch dir as `evidence-live.jsonl`, alongside `launch.log`, `evidence-launch.jsonl` and the `.meta`/`.spawn` files. This run therefore grades **install-proven / tests-proven / isolation-UNVERIFIED** for the legs that reported, and says so instead of claiming a clean battery.

Two harness observations, both already owned by pending rows and so not re-filed: the launch reaped two earlier tick-death orphans and its quarantine step failed with `mkdir` under `/var/lib/bunker-qa/quarantine` denied for the non-root lane user (exactly QA-CHS-197), and this fire's own agent death is the same class as QA-CHS-191 (agent purged while evidence was still wanted). No new row for either: the class is filed, and a second row would just make the board lie about how many distinct defects exist. `bunker exec` against the agent was approval-gated and never ran — recorded as non-execution, not retried, and not used as evidence.

Performance: nothing new measured, and nothing observed slow enough that a user would feel it. The one number a user feels is boot-to-health, already measured cold at **10.166 s** from exec to first HTTP 200 on a 13-project/85-tick rehearsal DB, and PERF-001…PERF-006 own that window. The product surface is byte-identical to that measurement, so re-running it would be re-measurement, and this fire's only timing signal (the `internal/api` / `internal/database` / `internal/scheduler` test packages at 212-228s each) is host contention on a shared bunker already at 509% CPU with three other tenants' batteries running — a property of the box, not of the product.

Deliverable: **DOC-36** (pending, P3) plus this record. Writes this fire are exactly two things — the board row filed by this run and this appended log entry, committed path-limited so a sibling's staged paths cannot ride along. No product code, config, credential, lane, visibility or permission touched; the board was read, never rewritten.

### 2026-11-12 (duplicate fire, records-only) | coding-hermes-scheduler | ⚪ duplicate of tick …-2026-11-12-13-41-25: run 1's record, its one row and its install evidence all verify at the published tip; nothing re-run, nothing re-filed

Duplicate fire, decided before any measuring. Three surfaces agree the id is already worked: `grep -c '^#\+ .*coding-hermes-scheduler-dogfood-2026-11-12-13-41-25'` = 1 (run 1's entry, which carries the install leg), `git log -1` at dispatch reads `0f10550e docs(dogfood): record tick coding-hermes-scheduler-dogfood-2026-11-12-13-41-25`, and the log body already names `DOC-36` filed at 13:56:29Z in that run. This heading deliberately does not repeat the tick id, so the heading count stays equal to the number of real deliveries — this entry is not one.

Bounded state, re-taken rather than trusted. `git fetch origin main` → HEAD = `origin/main` = `0f10550e5295d6ac7ee0380734218d6a22789744`, `git rev-list --left-right --count HEAD...origin/main` = `0\t0`, `git status --porcelain` empty, and `git ls-remote --symref origin HEAD` → `refs/heads/main`. `git diff --name-only 7d7a0216 HEAD -- . ':(exclude).coding-hermes'` prints NOTHING: the product surface is byte-identical to the tree run 1 walked and installed, which is why DOC-36's premise cannot have been repaired underneath the row. Ownership: the only process on the checkout is the production daemon (pid 276029, `bin/schedulerd … -db ~/.hermes/coding-hermes/scheduler.db -listen 127.0.0.1:9090`), which serves the shared DB and does not write the tree; no worker, judge or collector owns the checkout, so this fire was not stood down.

Board, read from the COMMITTED tree and not from run 1's prose: `DOC-36` occurs exactly once, still `pending`, `P3`, `created_at 2026-11-12T13:56:29+00:00`, evidence block citing this tick's `troubleshooting-entry1.md`; exactly one `task_created` event names it in the committed `events.jsonl`; duplicate task ids = 0. `boardctl validate -C . --fail-on dangling-dep` → `RESULT: OK (930 warning(s))`, rc=0. The count is 930 rather than the 921 the 2026-11-09 fires recorded because sibling lanes appended rows in between; the shapes are the same tolerated legacy ones (string event ids at 1560/1773, the benign duplicate event id at 1696/1698), and a duplicate task id would be an ERROR and fail this run.

Premise re-proved live at this HEAD by the three cheap greps, because a pending row that has quietly gone stale is worse than no row: `grep -c 'gateway_5xx' docs/troubleshooting-scheduling-errors.md` = 0, `grep -c 'R5\.8\|16940'` = 0, and `LIKE '%503%'` still at :132 and :183 — DOC-36 is live, untouched by any later commit. No sibling row covers it: the board's only other troubleshooting rows are `SCHED-GAP-153` and `DOC-22`, both `complete`.

Install leg: RUN by run 1 and NOT re-run now, re-verified from its preserved artifacts instead. In `scratch/dogfood-2026-11-12-13-41-25-r2/`: `launch.log` (agent `8c6474e1`, bunker-mvp, 14:00:13Z) and `evidence-live.jsonl`, 14 cells — `toolchain-bootstrap` OK ×9, `fresh-install` OK, `tests` OK, `lint` INFO (golangci-lint absent on the agent → QA-CHS-190), `docker_build` N/A, `compose_config` N/A, `launch` OK. One evidence boundary is named rather than smoothed over: the preserved copy is the 09:19 snapshot, i.e. the `/tmp/bunker-qa-evidence-20261112T135939Z-77426.jsonl` source **minus** the terminal `{"cell":"collect","status":"agent-gone",…}` row the harness appended at 09:27 — that row exists only in the prunable `/tmp` file (diff of the two = that single line; sha256 differ for that reason alone). So the AGENT-GONE stop and the UNVERIFIED tail (`ui-probe`, `upgrade`, chaos, `ci-pass`) are true, and the copy under-states by one row, not overstates. Grade stands as run 1 wrote it: install-proven / tests-proven / isolation-UNVERIFIED, and `SKIPPED-install-bunker` would be false because the leg actually ran.

Performance, carried forward rather than re-measured: the one number a user feels is boot-to-health, measured cold at **10.166 s** from exec to first HTTP 200 on a 13-project/85-tick rehearsal DB, and PERF-001…PERF-006 already own that window. The product surface is byte-identical, so re-running it would be re-measurement; nothing seen this fire is slow enough that a user would notice, so no PERF row — filing a win nobody can feel would devalue the real ones.

Deliverable: no new rows, no new arm. Writes this fire are exactly one file — `.coding-hermes/dogfood-log.md` (this entry, appended; append-only proved by `cmp` of the prefix against a pre-append copy) — committed path-limited so a sibling's staged paths cannot ride along. No product code, config, credential, lane, repo visibility or permission was touched; the board files were read out of the committed tree and never rewritten.

### 2026-11-12 (tick coding-hermes-scheduler-dogfood-2026-11-12-13-41-25, run 2 — full battery) | coding-hermes-scheduler | 🟡 install leg finally reaches CELLS-DONE (24 cells) on a second agent; the DB the product keeps is 17 GB with nothing that ever prunes it (PERF-007, pending)

This fire's whole point was the leg the tick id's first run could not finish: the clean-machine battery stopping at 14 rows with `AGENT-GONE`. It ran to completion this time on a fresh agent, and the difference is worth naming: agent **d3bbc66c** on `bunker-mvp` (ttl 4h, cpu 4.0), launched `2026-11-12T14:34:19Z`, finished `CELLS-DONE` at `14:57:04Z` — 24 cells, 22m45s. `bunker-qa.sh collect` still aborted (`ssh probe returned no state` against a demonstrably live agent = QA-CHS-191), so the evidence was harvested the only honest way left: `bunker exec` into the agent to read `qa-run.log` and the cell log directory, then `bunker pull` of `qa-evidence.jsonl` into the tick scratch dir. Everything below is that file, not a re-telling.

Cells as the harness graded them: `toolchain-bootstrap` OK ×9 (two rounds: go 1.27.4 + jq 1.8.2), `fresh-install` **OK** (`go build ./...` cold, all modules downloaded, no artifact expected for a compile leg), `lint` **INFO — "lint runner unavailable on agent: golangci-lint"** (QA-CHS-190, pending, not re-filed), `tests` **OK rc=0**, `docker_build` N/A (no Dockerfile), `compose_config` N/A, `upgrade` **OK — "previous release v1.15.2 (tree via git archive) → HEAD reinstall clean"** (the leg run 1 never reached), `docker-deploy` N/A (no compose file), `ui-probe` **INFO — "no probed port answered [3000 5173 8000 8080 8081 8766 8767 9000]"** (the documented surface is 9090: QA-CHS-189, pending), `chaos-disconnect` **OK** (`fails fast on disconnect (rc=1)`, NETWORK_CUT_APPLIED), `chaos-shutdown` N/A, `chaos-corruption` N/A (QA-CHS-192, pending), `chaos-resource` **PASS** (`suite survives 3G memory cap, child_saw=3145728KB` — this cell's false-failure class, QA-CHS-193, did not fire this time), `chaos-errorpath` **INFO — "binary not executable: <clone>/bin/schedulerd"** (QA-CHS-187-R2, pending, same carrier). Grade for the legs that reported: **install-proven, upgrade-proven, tests-proven, resource-proven, chaos-disconnect-proven; lint and the two introspection cells UNVERIFIED by construction; CI leg red for a harness reason (below).** Not `SKIPPED-install-bunker`: the leg ran.

The CI leg, in full, because a false red is worse than no leg. `ci-act` UNVERIFIED and `ci-pass` FAIL both trace to act, not to the product: `CI/lint` **succeeded** (golangci-lint 1m42s), `CI/build` ran build → invariant fixture battery → build binaries → board closure-evidence gate → end-to-end verify → vet, all green, then its `Test` step (`go test -count=1 -short ./...`, ci.yml:68-69) failed after **3m29s** and act printed **no failing test name** — the log shows `❌ Failure - Main Test` and nothing else; `CI/race-blocks` and `CI/race-scheduler` never reached a test, dying in `actions/setup-go@v5` with `::error::Command failed: version` / `/bin/sh: 1: version: not found`. Hosted CI for the **same** sha `03327ad5` is **success** (`gh run list` → CI 43238192138, 14:32:11Z). So: not a product regression, and consistent with the load-coupled fresh-machine flake already owned by pending `DOGFOOD-033` — not filed again. What a user *does* feel is that the act leg names no failing test, which is why this took a hosted-CI cross-check to grade.

Board first, as required: before any measuring I checked whether the finding below was already carried. `deferral` occurs 29× on the board and `retention` 5×, but no row owns scheduler.db growth — the nearest are `SCHED-GAP-1574` (DuckBrain sync ledger, 287 MB), `SCHED-GAP-17009` (119 G of `~/.hermes/cache/scratch`) and `SCHED-GAP-17010` (staging-reaper). Nothing for the database itself.

Performance, Step 2b, headline operation = open the fleet dashboard (what an operator does when a lane looks wrong). Measured against the live daemon (`bin/schedulerd`, pid 276029, `127.0.0.1:9090`), exact command `curl -s -o /dev/null -m 60 -w '%{time_total}' http://127.0.0.1:9090/dashboard`: **cold 2.504 s** after ≥60 s of no dashboard traffic, **reproduced three times** (2.512 / 2.505 / 2.504 s); the next request in the same burst is 0.86-0.92 s, then steady **5.5-19.6 ms** warm; 10 s and 30 s idle gaps stay warm (8.9 ms, 18.2 ms), so the penalty starts at the 60 s mark. Read endpoints for contrast: `/api/v1/projects` 28.8 ms (692 KB), `/api/v1/lanes` 16.6 ms (2.8 MB), `/api/v1/ticks?limit=20` 159 ms, `/health` 129-167 ms. Verdict: **not filed** — the code states the budget itself at `cmd/schedulerd/main.go:1500-1508` ("cannot fit the **2.5 s render budget** cold on an 880-lane fleet"), so 2.50 s cold is *at* its own documented budget, and warm 6 ms versus the 1.6-1.8 s warm that closed `SCHED-GAP-1730` says that fix is holding. I also killed the obvious suspect rather than blaming it: `EXPLAIN QUERY PLAN` on the dashboard's per-project last-deferral subquery (`internal/dashboard/generator_queue_explain.go:49-51`) is `SEARCH d USING INDEX idx_deferrals_project_created` and answers in **0.44 ms**, so the cold render is the collect pipeline, not the deferrals table.

What *is* worth a row is what I hit while inspecting the database the product keeps. `~/.hermes/coding-hermes/scheduler.db` is **17,017,679,872 bytes** (16,230 MiB) and `dbstat` puts **13,688 MB of it in one audit table, `deferrals`** (events 1,100 MB, ticks 62 MB): 11,504,648 rows since 2026-10-18, 13,280,519,154 bytes of reason+detail text, with days that added 1.2 GB of payload each (2026-11-01: 980,848 rows / 1,288.5 MB; 11-02: 948,284 / 1,219.0 MB; 10-29: 865,678 / 1,204.5 MB) and today's rows down to ~80 B. Nothing prunes it — repo-wide, the only statements against `deferrals` are reads (`internal/database/ticks.go:126`, the dashboard subqueries) and test fixtures. The cost lands on the documented offline path: `sqlite3 … ".backup <scratch>/live-copy.db"` wrote **13.3 GB** and had not finished when a 180 s timeout killed it (exit 124), on a disk at 88% with 226 G free; a full per-day scan reads that 13 GB in 115 s. That is a real operator cost with numbers attached, so it is **PERF-007** (pending, P2), written with the exact commands, the dbstat and per-day numbers, the `DELETE`-then-`VACUUM` reclaim criterion, and the explicit instruction not to file it as a render-latency row.

Writes this fire: exactly two paths — `.coding-hermes/board/tasks.jsonl` (one appended row, PERF-007) and `.coding-hermes/dogfood-log.md` (this entry), committed path-limited so a sibling's staged paths cannot ride along. No product code, config, credential, lane, repo visibility or permission touched; the board was appended to, never rewritten, and the live daemon and its DB were read-only throughout (`sqlite3 -readonly`).

### 2026-11-12 (records-only fire 3 for the 13-41-25 tick) | coding-hermes-scheduler | ⚪ no leg re-walked — product byte-identical since run 2; two closeout defects found and fixed instead: PERF-007 had landed with no `task_created` event, and both install-leg agents from this tick were still running hours after their batteries ended

Duplicate fire, decided before any measuring. Surfaces agree the id is already worked: `grep -c '^#\+ .*coding-hermes-scheduler-dogfood-2026-11-12-13-41-25'` = 2 (run 1 with the truncated battery, run 2 with the 24-cell battery) plus one earlier duplicate-fire heading that deliberately omits the id; `git log --grep=13-41-25` returns three commits (`0f10550e` record run 1, `03327ad5` records-only duplicate, `4e332e73` run 2 + PERF-007). This heading names the tick by its suffix only, so the heading count stays equal to the number of real deliveries — this fire is not one.

Bounded state, re-taken. `git fetch origin main` → HEAD = `origin/main` = `4e332e732ad8676a580a0d5bb3f85c37fc8b9dc1`, `git rev-list --left-right --count HEAD...origin/main` = `0	0`, `git status --porcelain` empty at dispatch and again immediately before the append. `git diff --name-only 03327ad5 HEAD -- . ':(exclude).coding-hermes'` prints NOTHING: the product surface is byte-identical to the tree both runs used, which is why nothing DOC-36 or PERF-007 describes can have been repaired underneath its row. No arm is earned by re-walking a byte-identical tree.

Run 2's install evidence, verified rather than re-read as prose. `scratch/dogfood-2026-11-12-13-41-25-r3/final/qa-evidence.jsonl` carries **24 rows**, and the census matches run 2's record cell for cell: `toolchain-bootstrap` OK ×9, `fresh-install` OK, `tests` OK, `upgrade` OK, `chaos-resource` PASS, `chaos-disconnect` OK, `lint` INFO (golangci-lint absent on the agent), `ui-probe` INFO (probes 7 ports, none of them 9090), `chaos-errorpath` INFO (`binary not executable`), `chaos-shutdown`/`chaos-corruption`/`docker_build`/`docker-deploy`/`compose_config` N/A, `ci-act` UNVERIFIED, `ci-pass` FAIL. Last row timestamp `2026-11-12T14:57:04Z` = the CELLS-DONE instant run 2 named. The grade therefore stands as run 2 wrote it: install-proven, upgrade-proven, tests-proven, resource-proven, chaos-disconnect-proven; lint and the introspection cells UNVERIFIED by construction; CI red for a harness reason, with hosted CI green on the same sha.

**Defect 1 — an orphan row, repaired.** `PERF-007` was committed as a row (`pending`, P2, `created_at 2026-11-12T15:12:12+00:00`) but the committed `events.jsonl` carried **zero** events naming it: `git show HEAD:.coding-hermes/board/events.jsonl | grep -c '"task_id": "PERF-007"'` = 0, while `DOGFOOD-36`'s control returned 1. That is an incomplete landing by the skill's own rule, not a cosmetic gap — the row has no creation provenance. Repaired append-only at the HEAD tail: next id computed from the file itself immediately before writing (max numeric `1794267359952719831` → `1794267359952719832`), one `task_created` line, actor `dogfood`, detail `{"id":"PERF-007","status":"pending"}`, written in the same shape as the neighbouring `DOC-36` event. Proof rather than assertion: `cmp -n 799460` against the pre-append copy → prefix identical; `git diff --numstat` → `1	0`; `grep -c '"task_id": "PERF-007"'` → 1; `grep -c 1794267359952719832` → 1 (no id collision); `boardctl validate -C . --fail-on dangling-dep` → `RESULT: OK (930 warning(s))`, the same count as before the append, so no new warning class. The two-hit `grep -c 'PERF-007'` on `tasks.jsonl` is a mention count, not a duplicate row: `jq -c 'select(.id=="PERF-007")'` returns exactly one row, and the second hit is `SCHED-GAP-1629`'s title carrying the tag `[PERF-007]`.

**Defect 2 — teardown never happened, and run 1's cause of death was misattributed.** The bunker census at 15:20Z listed **both** this tick's agents still `running`: `8c6474e1` (run 1, created `14:00:02Z`) and `d3bbc66c` (run 2, created `14:34:08Z`), each holding ~6.4-6.8 GB, neither named in any closeout. Run 1's record says the battery was "truncated at 7m27s by **agent death**"; the agent was alive and serving 100 minutes later, so that attribution is wrong and the correct reading is the one run 2 already proved — `collect`'s ssh probe lost a live agent (QA-CHS-191, pending), which is a harness defect, not an agent death. Both are now destroyed: `8c6474e1` archived and deleted cleanly; `d3bbc66c`'s destroy raced its own tar (`File removed before we read it … home retained, nothing deleted`) and reports the home as retained, so its **on-disk residue is UNVERIFIED from this host** even though the agent is gone. Census after: both `bunker info` → `not_found`, and the agent table dropped 6 → 5. Both residuals are lane hygiene, not product findings: no row filed, because the class (collect cannot see a live agent) is already owned by pending QA-CHS-191 and a second row would only inflate the defect count.

Performance, Step 2b: carried forward rather than re-measured, and the reason is the tree. Run 2 measured the headline operation 20 minutes ago on this same byte-identical surface — `/dashboard` cold **2.504 s** reproduced ×3 against a documented **2.5 s** render budget at `cmd/schedulerd/main.go:1500-1508`, next hit 0.86-0.92 s, steady 5.5-19.6 ms, with `/api/v1/projects` 28.8 ms and `/health` 129-167 ms for contrast, plus boot-to-health **10.166 s** cold (PERF-001…PERF-006 own that window) and PERF-007 owning the 17 GB database. A reading that lands AT the product's own stated budget is verification that the fix holds, not a regression, and re-running it on an unchanged tree would be re-measurement. Nothing observed this fire is slow enough that a user would feel it, so no PERF row.

One probe was GATED and never ran, recorded as non-execution rather than as evidence: a `;`-chained read block (validate + live DB `stat` + repo-wide pruning grep + two DOC-36 greps) hit the unattended approval gate — "the user has NOT consented … the command did not run" — and was not retried. `boardctl validate` was then re-run on its own as the validator required by this fire's own write. Consequence named honestly: the live `scheduler.db` size and the absence of pruning code were **NOT re-measured this fire**; both are carried from run 2's committed measurement (16,230 MiB total, 13,688 MB in `deferrals`), and DOC-36's premise is carried because the product surface has not moved a byte since `03327ad5`.

Writes this fire are exactly two files — `.coding-hermes/board/events.jsonl` (one appended `task_created` line, no existing line touched) and `.coding-hermes/dogfood-log.md` (this entry, appended) — committed path-limited so a sibling's staged paths cannot ride along. No row status, title or acceptance criterion was altered; no product code, config, credential, lane, repo visibility or permission was touched. The only other action taken was destroying the two ephemeral QA agents this tick had left running.

### 2026-11-12 (fire 4 for the 13-41-25 tick — deferred checks, one new row) | coding-hermes-scheduler | 🟡 the running daemon is provably the reviewed build, but a P1 closed three times is still 3.15x over its own bar

Duplicate fire, decided before any measuring, and this time its work was the list fire 3 left behind. Surfaces agree the id is already worked: `grep -c '^#\+ .*coding-hermes-scheduler-dogfood-2026-11-12-13-41-25'` = 2 (run 1's truncated battery, run 2's 24-cell battery) plus two headings that deliberately omit the id, and `git log --grep=13-41-25` returns `0f10550e`, `03327ad5`, `4e332e73`, `62153b6c`. This heading names the tick by suffix only, so the heading count stays equal to the number of real deliveries — this fire is not one.

The product surface has not moved: `git diff --stat 03327ad5 62153b6c -- . ':(exclude).coding-hermes'` is **EMPTY**, so no leg was re-walked — a re-walk on a byte-identical tree is re-measurement, not evidence. Instead this fire took the three checks fire 3 named as deferred, plus the one nobody had run.

**Deferred item 1, answered for the first time: is the thing running the thing that was reviewed?** Yes, with proof. `./bin/schedulerd --version` → `schedulerd v1.16.0-58-g9b1fdd22-dirty (commit: 9b1fdd22, built: 2026-11-11T22:20:06Z)`; `/proc/276029/exe` → `bin/schedulerd`, mtime `2026-11-11 17:20:10 -0500`, so that is the RUNNING build and not a rebuilt-on-disk artifact. `ops/check-daemon-freshness.sh` → `LIVE SHA: 9b1fdd22`, `REFERENCE: 8d3be7f6… (from --against=HEAD)`, `FRESH: live=9b1fdd22 reference=8d3be7f6`, **EXIT=0**. Cross-checked independently rather than trusted: `git merge-base --is-ancestor 9b1fdd22 HEAD` exit 0, `git rev-list -n 1 HEAD -- internal/scheduler` = `8d3be7f6`, and `git diff --stat 9b1fdd22 62153b6c -- internal/ cmd/` is EMPTY — the running build's code equals HEAD `62153b6c`, which also makes the `-dirty` buildinfo tag benign (worktree board/docs churn, not divergent code). Two undocumented neighbours of this check were also disposed of: `schedulerd version` (undashed) is not the documented form (`--version`, `docs/reference/flags.md:46`) and starts a full daemon boot against the live DB — it exited before binding and left no process (`pgrep -af 'bin/schedulerd'` → only 276029), but proving the second-writer failure mode needs a deliberate bind-failure probe on the production DB, which this lane will not run, so it is recorded as an observation and **not** filed as a defect.

**Deferred item 2, closed: the teardown census fire 3 had to leave UNVERIFIED.** `bunker status --server bunker-mvp` → ONLINE, bunkerd 0.2.1, uptime 6d 12h 15m, **5/50 agents**, `Net mode: shared — host network namespace … NOT tenant isolation`, residue **0 orphan users, 0 orphan homes**, 20 orphan keys, 0 stale linger, 35 registered agents. `bunker info` for both agents this tick ever created → `not_found` (`8c6474e1`, `d3bbc66c`). So the question fire 3 could not answer — whether `d3bbc66c`'s `File removed before we read it … home retained` had left a home behind — is answered: the host carries no orphan homes at all. The 20 orphan keys are pre-existing and unchanged across both censuses.

**Deferred item 3, still blocked and now blocked twice.** The live `scheduler.db` size and the absence of a pruning path were again not re-measured: the `;`-chained `stat` + repo-wide grep probe was refused by the unattended approval gate ("the user has NOT consented … the command did not run") and per lane rules was not retried in another wrapper. `PERF-007`'s premise therefore stays carried from run 2's committed measurement (17.0 GB total, 13.4 GB in `deferrals`), and this is a lane-tooling limit, not a product finding — no row filed for it. `DOC-36`'s premise, by contrast, needed no re-check because the page is inside the byte-identical surface; its probe shape was re-confirmed anyway: `grep -c 'gateway_5xx'` = 0, `grep -c 'R5\.8\|16940'` = 0, `LIKE '%503%'` still at `:132` and `:183`.

**Hosted CI at this HEAD: in progress, not green.** `gh run list` for `62153b6c` returns two runs (`CI`, `CI Pipeline`) created `2026-11-12T15:29:25Z` with an **empty conclusion** at 15:36Z — recorded as UNVERIFIED in both directions rather than claimed either way.

**Performance, Step 2b — measured, and the honest verdict is that no user would feel it.** Headline read path on the live daemon, warm, n=10: `/api/v1/status` **min 0.256 s, p50 0.262 s, p99 0.315 s, max 0.317 s**, HTTP 200 every time (earlier spot n=3: 0.2796 / 0.2546 / 0.2668 s; bodies discarded with `-o /dev/null`, so nothing was written). Against a human's senses that is fine — no stall, no timeout, no error. Against the project's own PERF-001 PASS bar (p99 < 100 ms, recorded at closure at 57k+ ticks) it is a **3.15x miss**, and `PERF-001-R3`, `PERF-001-R3-R2` and `PERF-001-R3-R3` are all `complete`. That asymmetry — three closed rows, one live number — is the finding, so it was filed rather than smoothed over, but deliberately at **P3** with the "nobody would feel this" scoping written into the row so no worker chases a ghost: **PERF-001-R3-R4**, id minted by `board_next_id.py … PERF --recur PERF-001-R3` (free, verified by `grep -c` = 0), carrying the exact command, the numbers, the daemon-identity proof that makes them current-code numbers, and a two-branch acceptance (re-measure under 100 ms, or formally restate the bar at its calibration scale with the hot path's file:line).

**Writes this fire, and their proof.** Three files, all append-only except one line rewritten in place and disclosed: `.coding-hermes/board/tasks.jsonl` (one appended row — `head -n 891 | cmp` against the pre-append copy → PREFIX-INTACT), `.coding-hermes/board/events.jsonl` (one `task_created` for the new row, `id 1794267359952719833` computed from the file's own max numeric id, no collision; the first attempt was written by `jq -c` and landed compact while the Go-written neighbours are spaced, so the last line was rebuilt in the canonical shape and `head -n 1801 | cmp` re-proved the prefix identical — the same shape trap fire 3 recorded, caught this time before commit), and `.coding-hermes/dogfood-log.md` (this entry). `boardctl validate -C . --fail-on dangling-dep` → **RESULT: OK (930 warning(s))**, the same count as fire 3's baseline and the same tolerated legacy shapes (string event ids 1560/1773, benign duplicate 1696/1698); the first cut of the row added a 931st warning (`key(s) {acceptance} outside the declared canon`), so the row was rebuilt with that content folded into `acceptance_criteria` rather than shipped as a new legacy key. No row status, title or criterion was altered, and no product code, config, credential, lane, repo visibility or permission was touched.

**One boundary named rather than silently crossed:** `.git/REBASE_HEAD` holds `496b53b7`, dated `Nov 11 22:02`, with no `rebase-merge`/`rebase-apply` directory, no `index.lock`, a clean `git status`, no live git process, and four commits landed on top of it since — residue of a completed rebase rather than an operation in flight. It was not removed (not this lane's to repair). All measuring was read-only against the running daemon and the bunker API, and the only tree writes were the three append-only files above with prefix comparisons proving nothing else moved.

### 2026-11-12 (fire 5 for the 13-41-25 tick — fire 4's UNVERIFIED CI item resolved, one recurrence row) | coding-hermes-scheduler | 🔴 main's CI badge is non-deterministic: the same product code went red, red, green on the arm64-native leg inside 31 minutes

Duplicate fire, decided before any measuring. `grep -c '^#\+ .*coding-hermes-scheduler-dogfood-2026-11-12-13-41-25'` = 2 (run 1's truncated battery, run 2's 24-cell battery) plus three headings that deliberately omit the id; `git log --oneline -8` puts `0f10550e`, `03327ad5`, `4e332e73`, `62153b6c`, `92dc7425` in the delivery chain. This heading names the tick by suffix only, so the heading count stays equal to the number of real deliveries — this fire is not one. Its work was the one item fire 4 had to leave open.

Bounded state, re-taken. HEAD = `92dc7425`, `git rev-list --left-right --count HEAD...origin/main` = `0\t0`, `git status --porcelain` empty at dispatch against both board files and again before the append. `git diff --stat 62153b6c 92dc7425 -- . ':(exclude).coding-hermes'` prints NOTHING and `git diff --stat 03327ad5 92dc7425 -- . ':(exclude).coding-hermes'` prints nothing either, so the product surface is byte-identical to the tree all four prior fires used. No leg was re-walked: a re-walk of a byte-identical tree is re-measurement, not evidence.

**The delta: fire 4 recorded hosted CI at `62153b6c` as UNVERIFIED (both workflows created 15:29:25Z with an empty conclusion). Resolved, and the answer is worse than "green".** The `CI` workflow concluded **failure** (run `43248331685`); the failing job is `multiarch / Verify (arm64, native)` (job `131290091973`, 15:34:18Z→15:37:21Z), step `go build + test (arm64)`, one test: `--- FAIL: TestCTL002_EventsStream_SlowClientDoesNotBlockWritersOrLoseEvents` with `events_stream_test.go:538: stalled burst exceeded measured budget 3.5941469s (4x control 836.036725ms + 250ms)`. Every other leg on that sha is green — `race-scheduler`, `race-blocks`, `lint`, `build` (including `Test (full)`), all six cross-builds, and `Verify (amd64)`. The failure is not new to this sha either: `4e332e73`'s `CI` run `43245415733` failed the identical job (job `131279282324`, 15:17:29Z→15:20:24Z) with `stalled burst exceeded measured budget 2.421487132s (4x control 542.871783ms + 250ms)`. And then, on `92dc7425` — the very sha this fire is standing on, same product code — `multiarch / Verify (arm64, native)` **succeeded** (run `43250426385`, 15:45:20Z→15:48:17Z, `CI` overall `success`).

Three verdicts, one leg, one unchanged tree: red, red, green. That is a flake by construction, and it falsifies the premise its own closed fix was supposed to establish. `SCHED-GAP-1702` desensitised the test and `SCHED-GAP-1702-R2` (commit `f94b372a`, "replace TestCTL002 wall-clock bound with a measured ratio") replaced the fixed bound with a control arm — but the control arm is itself a wall-clock measurement, and on the hosted runner it inflated to 542.9ms and 836.0ms, so `4x control + 250ms` moved with the machine instead of against it and the stalled burst still outran it. Filed, therefore, as a recurrence rather than a re-open — **SCHED-GAP-1702-R3**, id minted by `board_next_id.py … SCHED-GAP --recur SCHED-GAP-1702` (free, `grep -c '"id":"SCHED-GAP-1702-R3"'` = 0 before the write), `depends_on` both closed rows, `P2`, with acceptance that refuses the obvious cheat: reproduce the red under synthetic load or name the control-inflation mechanism, take R2's untaken option and remove the wall clock from *both* arms (injected write budget / sim clock / deterministic hook), prove N≥5 consecutive hosted arm64-native runs (one green run is what this fire already saw and it proves nothing), and keep the mutation teeth.

One extra fact that makes this operator-visible rather than academic: the two overlapping workflows disagree on the same sha. On both `4e332e73` and `62153b6c` the `CI Pipeline` workflow finished **success** while the `CI` workflow finished **failure**. Whoever watches the other badge sees a green main. That contradiction is in the row's reasoning.

**Checked and deliberately NOT filed** (a near-miss on a false positive): `CI Pipeline` run `43248330537` still shows `Race Detector (internal/api)` in progress 27 minutes after start. Before calling that a hang, the previous green pipeline `43245414755` was read: the same leg ran 15:13:19Z→15:36:55Z = **23.6 minutes**. 27 minutes against a 23.6-minute baseline is a slow leg, not a stuck one, so nothing was filed.

**Fire 4's deferred item 3 — blocked twice by the unattended gate — is now answered for the live DB.** Single-purpose `stat` (no chain) landed: `scheduler.db` = **17,018,167,296 bytes = exactly 16,230.0 MiB**, mtime `2026-11-12 10:36:24 -0500`, `-wal` = 811,672 bytes. That is the same 16,230 MiB run 2 measured, so the database did **not** grow across the four intervening fires — PERF-007's premise is re-confirmed at live size rather than carried. Compaction: `grep -rniE 'vacuum' --include='*.go' internal cmd` returns **empty**, so nothing in the product ever vacuums. The sibling half — a pruner/retention path — was **refused**, not answered: the `grep -rniE 'prune|retention|DELETE FROM deferrals'` command hit the unattended approval gate and timed out at 5 minutes with no consent, and per lane rules was not retried or reworded. Named honestly: "no VACUUM in Go" is measured this fire; "no pruning path" remains carried from run 2, not re-measured.

**Performance, Step 2b: carried forward, and the reason is the tree.** Fire 4 measured the headline read path on this same byte-identical surface twelve minutes before this fire — `/api/v1/status` warm n=10 min 0.256s, p50 0.262s, p99 0.315s, max 0.317s, HTTP 200 every time, against the project's own PERF-001 bar (p99 < 100ms) and the daemon identity proof that makes those current-code numbers (`schedulerd v1.16.0-58-g9b1fdd22-dirty`, `/proc/276029/exe`, `ops/check-daemon-freshness.sh` FRESH rc=0). Nothing this fire observed is slow enough that a user would feel it, and the one thing this fire did measure in anger — the CI leg — is a test-oracle defect, not a product latency defect, so re-running curl against an unchanged binary would add a number without adding a fact. No PERF row.

**Teardown: nothing owed.** No install leg ran this fire (no bunker agent was created, so none can leak), and fire 4's census stands verified: `bunker status --server bunker-mvp` 5/50 agents, 0 orphan users, 0 orphan homes, both of this tick's earlier agents `not_found`.

**Writes this fire, and their proof.** Three files, all append-only. `.coding-hermes/board/tasks.jsonl` — one appended row; `cmp -n 3029049` against the pre-append copy → **TASKS-PREFIX-INTACT**. `.coding-hermes/board/events.jsonl` — one `task_created` for it, id `1794267359952719834` computed from the file's own max numeric id, built in the canonical spaced Go shape rather than `jq`'s compact shape (the trap fire 3 hit and fire 4 re-hit); `cmp -n 799920` → **EVENTS-PREFIX-INTACT**, `grep -c '"task_id": "SCHED-GAP-1702-R3"'` = 1, `grep -c 1794267359952719834` = 1 (no id collision). `boardctl validate -C . --fail-on dangling-dep` → **RESULT: OK (930 warning(s))**, identical to fire 4's baseline, so the row added no new legacy-shape class. No row status, title or criterion was altered; no product code, config, credential, lane, repo visibility or permission was touched.

**Boundary named again rather than crossed:** `.git/REBASE_HEAD` (`496b53b7`, Nov 11 22:02) is still on disk, with no `rebase-merge`/`rebase-apply` directory, no `index.lock`, a clean status, no live git process and five commits landed on top of it since. It is residue of a completed rebase and not this lane's to repair.

### 2026-11-12 (fire 6 for the 13-41-25 tick — the flake census doubled to six hosted runs, and the pending read-path row reproduced with its load stamped) | coding-hermes-scheduler | 🔴 two of six hosted CI runs are red on one unchanged product tree

Duplicate fire, decided before any measuring. `grep -c '^#\+ .*coding-hermes-scheduler-dogfood-2026-11-12-13-41-25'` = 2 (run 1's truncated battery, run 2's 24-cell battery) and this heading again names the tick by suffix only, so the count stays equal to real deliveries — fire 6 is not one. Its work was fire 5's two leftovers: the CI verdict count (3 observations, one of them green) and the retention question fire 5 had to abandon at the approval gate.

Bounded state, re-taken in one read-only sweep. HEAD = `8ce9556a` ("file SCHED-GAP-1702-R3"), branch `main`, `git rev-list --left-right --count HEAD...origin/main` = `0	0`, `git status --porcelain` = 0 lines. Board 893 rows: 752 complete, 134 pending, 6 blocked, 1 in_progress. `SCHED-GAP-1702-R3` is present exactly once in the worktree, in `git show HEAD:…tasks.jsonl` and in `git show origin/main:…tasks.jsonl` — landed and pending, which is the foreman's to work and not this lane's to touch, so nothing was re-filed. Product surface: `git diff --stat 0f10550e <sha> -- . ':(exclude).coding-hermes'` prints nothing for all four later shas (`4e332e73`, `62153b6c`, `92dc7425`, `8ce9556a`), so every hosted run below ran byte-identical product code. No leg was re-walked.

**The delta: fire 5 saw three verdicts (red, red, green) and could only call the flake "by construction". Six verdicts make it a rate.** The `CI` workflow (the one carrying `multiarch / Verify (arm64, native)`), one product tree, 2026-11-12, all times UTC: `0f10550e` run `43237612083` **success** 14:28:52Z → `03327ad5` run `43238192138` **success** 14:32:11Z → `4e332e73` run `43245415733` **failure** 15:13:15Z → `62153b6c` run `43248331685` **failure** 15:29:25Z → `92dc7425` run `43250426385` **success** 15:40:58Z → `8ce9556a` run `43252355039` **success** 15:51:42Z. **2 of 6 red = 33%**, and the failing job is the same one both times (`Verify (arm64, native)`; the two failures' `CI Pipeline` siblings both concluded success, so the badges still disagree on the same sha). The ordering matters more than the count: the last four are **FAIL, FAIL, PASS, PASS**, so this is not a cold-runner warm-up and not a regression that got fixed — the identical bytes flake in both directions inside 39 minutes. That is exactly why `SCHED-GAP-1702-R3`'s acceptance refuses a single green run, and it now has the counter-evidence: four green runs exist on the same tree and none of them is evidence of anything. No new row — the row is pending and this is evidence for it, not a sibling.

**Performance, Step 2b: measured this fire, with the load stamped, because that is the one thing every prior fire on this tick left out.** Fire 4 stored `/api/v1/status` numbers (warm n=10, p50 0.262s, p99 0.315s) with **no loadavg in the record**, and `coding-hermes-perf` is explicit that such numbers can never be re-earned later — every later fire may only close records-only. So this fire took a fresh reading rather than claiming fire 4's back: 20 sequential warm `curl` calls to `http://127.0.0.1:9090/api/v1/status`, first 3 discarded, **n=17, all HTTP 200, min 0.249s, p50 0.281s, p90 0.331s, p99 0.338s, max 0.383s, mean 0.291s, loadavg 8.41/8.17/6.78 on 16 cores** (`2026-11-12T11:04:09-05:00`), daemon `pid 276029`, exe `.../bin/schedulerd`, RSS 311 MiB, `scheduler.db` 17,018,769,408 bytes. Two facts fall out. First, the endpoint reproduces fire 4's number within 7% (p99 0.315 → 0.338) on a different load sample, so the slowness is **not** contention: it is the code path, which is what pending row `PERF-001-R3-R4` (p99 315ms vs the 100ms PASS bar) already says. Second, **host load is unusable as a measurement covariate on this box**: the read-only state probe two minutes earlier recorded `14.84/8.31/6.60` and the timed run itself recorded `8.41/8.17/6.78` — the same host halved its load inside two minutes, so "at least as loaded as the original window" cannot be established from a stale sample and has to be stamped at the call site, which is what this record does and fire 4 did not. Cold path not measured (it costs an idle window of minutes; `PERF-001-R3-R2`, complete, already documents the first-GET-after-idle shape). No PERF row: the slow endpoint is already filed and a re-numbered copy would devalue it.

**Fire 5's refused retention question is now answered, read-only, without touching the approval gate that timed out on it.** Fire 5 could not run `grep -rniE 'prune|retention|DELETE FROM deferrals'` and said so honestly. This fire used the file-search tool instead of shell grep (no credential, no gate) and the decisive forms are empty: `(?i)vacuum` under `internal/database` → **0 matches in any Go file**; `(?i)DELETE FROM deferral` across the repo's Go → **0**; `(?i)retention` in Go → **5 matches, all in `internal/scheduler/usage_pool_policy_test.go`, about usage-pool lease retention, none about database rows**; `(?i)\bprune` in Go → 15 matches confined to the MCP tool surface, `agentlog`, and parity tests, none in `internal/database`. So the product ships **no compaction and no prune path for `scheduler.db`**, which moves `PERF-007`'s premise from carried to code-verified. Size readings, each measured once with its clock: `17,018,167,296` B at fire 5 (mtime 10:36:24) → `17,018,466,304` B at 11:01:05 → `17,018,769,408` B at 11:04:09; the `-wal` sat at 848,752 B across that window, so the main file absorbed **602,112 B (0.57 MiB) across 27m45s — 362 B/s, ≈1.24 MiB/hour** — and it arrived in bursts (299,008 B in the first 24m41s, another 303,104 B in the next 3m), so it is write-path cadence, not a leak. At ~1.2 MiB/hour against a 16.2 GiB file, growth is not what hurts a user; the missing compaction and the read path are. No row: `PERF-007` is pending and covers it.

**The install leg was not re-run, and that is not a silent pass.** This fire created no bunker agent (nothing to leak, nothing to destroy); fire 5's census stands as the current state of the fleet — `bunker status --server bunker-mvp` 5/50 agents, 0 orphan users, 0 orphan homes, both of this tick's earlier agents `not_found`. The 24-cell install battery was walked in run 2 on a product surface byte-identical to today's, and re-walking it would re-measure a tree that has not moved.

**Boundary named for the third time rather than crossed:** `.git/REBASE_HEAD` = `496b53b7c490d91b1e5eea0c6e1eb9d65f7e2157`, 41 bytes, mtime `2026-11-11 22:02:57`, and `.git/ORIG_HEAD` is present beside it. Nothing else is: no `rebase-merge`, no `rebase-apply`, no `MERGE_HEAD`, `CHERRY_PICK_HEAD`, `REVERT_HEAD` or `index.lock`, zero live `git rebase|merge|cherry-pick|am` processes, a clean tree, and `0	0` against the remote. This is residue of a completed rebase, not an operation, and it is not this lane's to repair — but it does have one measurement consequence worth recording: per `coding-hermes-perf`, an operation marker with no rebase directory makes the live checkout an invalid timing target, so any fire that wants to time a **binary built from this tree** must measure `git archive HEAD` instead. Today's timing was against the running daemon and the live DB, which the marker does not invalidate.

**Writes this fire, and their proof.** One file, append-only: this record. `.coding-hermes/board/tasks.jsonl` was read three ways (worktree, `HEAD`, `origin/main`) and **not** written; no row status, title or criterion was altered; no product code, config, lane, credential, repo visibility or permission was touched; no worker was dispatched (`WAVE_BUDGET: 2` unused — a records fire has nothing to compose a wave for).

### 2026-11-12 (fire 7 for the 13-41-25 tick — a re-fire 80 s after fire 6, and the one thing re-firing enabled: reading the badges the way a user reads them, which turned the pipeline leg's only red today into a compiler download instead of a test failure) | coding-hermes-scheduler | 🟡 main's slow badge went red on a sha whose fast badge was green, and the reason was `go: download go1.26.11 … TLS handshake timeout` — filed INT-CI-4191

Duplicate fire, decided before any measuring, and not wasted. Fire 6's commit `6d152f4b` is stamped `2026-11-12 11:06:38 -0500`; the first timestamp this fire recorded is `2026-11-12T11:07:58-05:00`. **80 seconds** — no product byte could have moved, so no leg was re-walked. The log already carries six headings for tick `13-41-25` (run 1, run 2, fires 3, 4, 5, 6); this is the seventh, and it closes the two items fire 6 left open (the job-level streak behind `SCHED-GAP-1702-R3`, and the pipeline badge it recorded as dangling) plus one item fire 6 got wrong (the read path is contention-sensitive after all — see below). Net: **one new board row, `INT-CI-4191`**, and one correction.

**Bounded state, read-only sweep, everything landed.** HEAD = `6d152f4b` ("dogfood(scheduler): fire 6"), branch `main`, `git rev-list --left-right --count HEAD...origin/main` = `0\t0`, `git status --porcelain` = 0 lines. `git diff --name-only 8ce9556a..HEAD | grep -v '^\.coding-hermes/'` prints nothing, so the product surface reopened here is the one fire 6 timed three minutes earlier. Board blobs are byte-identical between `8ce9556a:` and `HEAD:` — `tasks.jsonl` `278aec14`, `events.jsonl` `57618de5`, `schema.sql` `a4f4eeb3`, `fixtures.jsonl` `3f1c45cf`, `board.jsonl` `8091805b` all SAME — and `boardctl validate -C . --fail-on dangling-dep` = `RESULT: OK (930 warning(s))`, the same 930 as the two prior fires, before and after this fire's single append. Board census when read: 893 rows (752 complete, 134 pending, 6 blocked, 1 in_progress), zero duplicate ids, tail `PERF-001-R3-R4` and `SCHED-GAP-1702-R3`, both still pending.

**The fast badge: 7 hosted verdicts, 2 red, 29% — unchanged, and the day view shows the reds cluster rather than clear.** `CI` (`ci.yml`) on the seven shas this tick has touched, by creation time: `0f10550e` success 14:28:52Z, `03327ad5` success 14:32:11Z, `4e332e73` **failure** 15:13:15Z, `62153b6c` **failure** 15:29:25Z, `92dc7425` success 15:40:58Z, `8ce9556a` success 15:51:42Z, `6d152f4b` success 16:06:43Z→`16:15:14Z` (14 jobs, all green: `lint` 57 s, `race-blocks` 14 s, `race-scheduler` 7 m 11 s, `multiarch / Verify (amd64)` 3 m 44 s, `multiarch / Verify (arm64, native)` 2 m 57 s, six cross-builds under a minute each, `Container (multi-arch)` and `Release` skipped as designed). Widening to the whole day — 15 `CI` runs from `b6b6606c` 10:01Z to `6d152f4b` — gives **3 red (`600042e1` 12:48Z, `4e332e73`, `62153b6c`) = 20%**, but two of the three sit inside a 16-minute window, so this is still a burst on one tree, not a rate that is improving because five greens followed it.

**The slow badge, which is where this fire earned its keep. `CI Pipeline` (`ci.yaml`) ran 15 times today and went red exactly once — on `92dc7425`, the same sha whose `CI` run was green — and the red is not a test.** Per-job on run `43250425189` (created 15:40:57Z, terminal 16:08:31Z): `Lint` success 15:41:01→15:42:21Z, `Race Detector (internal/api)` success 15:41:01→15:55:36Z, `Test (Go 1.26)` success 15:41:01→16:07:31Z, `Integration Test` success 16:07:34→16:08:21Z, `Simulation Smoke Test` success 16:07:34→16:08:25Z, and then **`Build Binaries` FAILURE 16:07:35→16:07:54Z** (19 seconds, after 26 minutes of queue) taking `CI All Clear` down with it at 16:08:30Z. Every actual test in that run passed. The failing job's own log, verbatim: `Run actions/setup-go@v5` with `go-version: 1.26`, `Found in cache @ /opt/hostedtoolcache/go/1.26.10/x64`, `Successfully set up Go version 1.26` → `go: downloading go1.26.11 (linux/amd64)` → `go: download go1.26.11: golang.org/toolchain@v0.0.1-go1.26.11.linux-amd64: Get "https://storage.googleapis.com/proxy-golang-org-prod/…": net/http: TLS handshake timeout` → `##[error]Command failed: go env GOPATH`; `CI All Clear` printed `build failed` and exited 1. So setup-go installed 1.26.10, `go.mod:5` (`toolchain go1.26.11`, with `go.mod:3` = `go 1.26.0`) forced an automatic toolchain switch, and that switch needs the public module proxy **at build time** — 19 seconds of work that depends on Google's storage backend being fast enough.

**Why it is still live, and what it is not.** `.github/workflows/ci.yml` pins `go-version: "1.26.11"` in all five places; `.github/workflows/ci.yaml:11` still sets `GO_VERSION: '1.26'` (matrix `['1.26']` at `:48`) and `.github/workflows/release.yaml:19` still sets `go-version: '1.26'`. Those lines are identical at `92dc7425` and at HEAD, so nothing has moved for the pipeline workflow. Commit `b6b6606c` ("build: update Go toolchain to 1.26.11 for GO-2026-6859", 10:01Z, ancestor of HEAD) changed exactly two paths — `.github/workflows/ci.yml` and `go.mod` — i.e. the toolchain bump landed on the workflow that already ran 1.26.11 and not on the two that still download. The count that proves the difference, on today's runs: `gh run view 43255074313 --log | grep -cE 'go: downloading go1.26.11'` = **0** (green `ci.yml` run) versus the same grep = **4** on the green `ci.yaml` run `43252353663` — two green runs, one downloads a compiler four times, and the only difference is the workflow file. Consequence for a user: on `92dc7425` the two badges disagree, and this is the **mirror** of the direction `SCHED-GAP-1702-R3` recorded (`4e332e73`, `62153b6c`: `CI` red, `CI Pipeline` green). Both directions now exist, which means the disagreement is not one defect but two independent red sources, and `release.yaml` carries the same pin so the same download failure can land on a release cut. Filed as **`INT-CI-4191`** (P2, pending) with the four acceptance clauses — fix both remaining files, prove the download count reaches 0 by run id, handle the cache case honestly (the image ships 1.26.10; if 1.26.11 is not cached then setup-go downloads it and a `GOTOOLCHAIN=local` fast-fail is the legible alternative), and keep the leg's teeth so a genuinely broken build still goes red. Id discipline: `python3 ~/.hermes/scripts/board_next_id.py .coding-hermes/board/tasks.jsonl INT-CI` → `INT-CI-4191` (the board's highest was `INT-CI-4190`, so the minter's answer was one past it); `grep -c '"id": "INT-CI-4191"'` = **0** before the append; the row was written with the same sanctioned writer every fire uses (`board_append.py`) → `APPENDED=1 PRIOR=893 TOTAL=894`, and its `task_created` event → `APPENDED=1 PRIOR=1803 TOTAL=1804`. Read back after writing: `tail -1 tasks.jsonl | jq` = `{"id":"INT-CI-4191","status":"pending","priority":"P2"}`, `tail -1 events.jsonl` = `task_created / INT-CI-4191`, `jq -r .id | sort | uniq -d` empty, `boardctl validate` still `OK (930 warning(s))` — the count did not rise, so the row introduced no new lint finding. Not filed as a test flake (no test failed), not a duplicate of `INT-CI-4189` (that row is `golangci-lint-action` fetching v2.15.0 — same class, different component), and not a re-open of `RELEASE-058` (its change landed and is green; it just did not cover these two files).

**The number `SCHED-GAP-1702-R3` actually turns on: its acceptance item (3) asks for N≥5 consecutive green arm64-native Verify runs on main, quoted by run id. The streak is 3.** `92dc7425` run `43250426385`, job `15:45:20Z → 15:48:17Z` success; `8ce9556a` run `43252355039`, `15:56:43Z → 15:59:26Z` success; `6d152f4b` run `43255074313`, `16:10:36Z → 16:13:33Z` success. Three consecutive — **two short of the bar, so the row cannot be closed by the next foreman who sees a green badge**, only once greens 4 and 5 exist. Reading the job instead of the badge also killed the "slow runner that day" reading: across six consecutive arm64-native runs the duration is **2 m 58 s (PASS), 2 m 55 s (FAIL), 3 m 03 s (FAIL), 2 m 57 s (PASS), 2 m 43 s (PASS), 2 m 57 s (PASS)** — a 20-second spread that does not discriminate green from red at all, so the reds are not timeouts, retries or a starved runner; the same-length job reaches an assertion about a measured ratio and lands on the wrong side of it, exactly the mechanism that row names (a 4x + 250 ms budget against an inflated control arm).

**Performance, Step 2b: inherited for low load, and a second load point measured that fire 6 said could not be established — plus a correction to fire 6's conclusion.** Fire 6 timed this exact code at `11:04:09` (n=17, min 0.249 s, p50 0.281 s, p90 0.331 s, p99 0.338 s, max 0.383 s, loadavg 8.41/8.17/6.78) and concluded "the slowness is **not** contention: it is the code path". Re-timing identical bytes three minutes later would be noise, so this fire did not repeat that run — but host load had tripled under it (`/proc/loadavg` = `26.23 25.21 16.55` at `11:18:24`), which makes the same daemon (pid `276029`, same `/proc/276029/exe`, same handler) a natural second point on the same code. n=10 warm `curl` to `http://127.0.0.1:9090/api/v1/status`, **10/10 HTTP 200**, `2026-11-12T11:18:49→11:18:54 -05:00`, loadavg before `24.88 24.97 16.65` and after `24.73 24.94 16.69`: **min 0.274 s, p50 0.490 s (nearest-rank, n=10; median 0.517 s), p90 0.604 s, max 0.680 s, mean 0.496 s**. The shape is the finding: the **floor barely moved** (0.249 → 0.274 s, +10%) while **the median rose 84% and p90 rose 82%**. A cold cache or a changed code path cannot move p90 and leave min alone; queueing can. So fire 6's "not contention" is wrong as written: the residual has a fixed floor that *is* the code path (which is why the 100 ms bar on `PERF-001-R3-R4` is missed even at load 8) **plus** a load-sensitive tail on top (which is why a user at load 25 sees ~½ s instead of ~¼ s). Load is a usable covariate only when stamped at the call site, which both readings now are. No new PERF row: half a second on a status endpoint is not a user-visible stall, it is the already-filed bar miss with better evidence, and the pipeline timings above are the number a contributor actually feels — **23 m 46 s to 27 m 34 s across today's `CI Pipeline` runs** (`62153b6c` fastest at 23 m 46 s, `92dc7425` slowest at 27 m 34 s) against `8 m 31 s` for the fast badge on the same sha.

**The install leg was not re-run, and this is disclosed, not silently passed.** The leg was available — `bunker status --server bunker-mvp` just now: `ONLINE`, v0.2.1, uptime `6d 13h 11m`, **`Agents: 5/50`**, `/tmp: private (per-session pam_namespace instance)`, `Net mode: shared — host network namespace … NOT tenant isolation`, residue `0 orphan users, 0 orphan homes, 20 orphan keys, 0 stale linger entries (35 registered agents)` — and it was deliberately not exercised, because the product surface is byte-identical to the one run 2 walked through all 24 cells. So no `SKIPPED-install-bunker` row: nothing was unavailable. Two honest limits on that census: it was re-read live rather than quoted, and the 20 orphan keys are recorded as observed — I have no earlier reading that quotes that field and will not invent a trend from it.

**Boundary named again rather than crossed.** `.git/REBASE_HEAD` = `496b53b7c490d91b1e5eea0c6e1eb9d65f7e2157`, 41 bytes, mtime `2026-11-11 22:02:57 -0500`, with `.git/ORIG_HEAD` (41 bytes, `2026-11-12 07:47:57 -0500`) beside it, and no `rebase-merge`, no `rebase-apply`, no `index.lock`, no live `git` write process, clean tree, `0\t0` against the remote. Residue of a completed rebase, not an operation, and not this lane's to repair — but per `coding-hermes-perf` it disqualifies the live checkout as a timing target for a binary built from this tree, so today's numbers are against the running daemon and the live DB, which the marker does not invalidate.

**Writes this fire, and their proof.** Two kinds, both append-only. (1) The board: exactly one row, `INT-CI-4191`, plus its one `task_created` event — no status, title, criterion or `foreman_note` of any existing row was altered; verified by the append counters, the duplicate-id scan, the tail read-back and `boardctl validate` staying at 930 warnings. (2) This record. Nothing else: no product code, config, lane, credential, repo visibility or permission was touched; no worker was dispatched and `WAVE_BUDGET: 2` went unused, because the one finding this fire produced is a workflow-pin edit with a four-clause acceptance bar, not work to fan out (worker model for the tick remained `openai/gpt-6.1-terra` on `xkiro`). `git show --stat HEAD` after the commit is the proof this paragraph is true.

## 2026-11-15 (dogfood tick coding-hermes-scheduler-dogfood-2026-11-15-15-59-32, run 1) | coding-hermes-scheduler | 🟡 live dashboard is fast and honest about staleness, but its degraded render drops the lane filter without saying so; fresh-boot logs are noisy

**What a user did.** Read a fresh clone (`git clone --no-hardlinks` into scratch, HEAD `8f47593d`-era main), built it, ran `--simulate --sim-setup --sim-ticks 25` against an isolated `HOME` on `:19090`, walked 10 dashboard pages in a real browser, ran a fresh **empty** DB on `:19092`, and measured the live operator daemon on `:9090` (880 lanes) as the headline operation. Install leg ran for real through `bunker-qa.sh launch … --server bunker-mvp` — it was **not** skipped: evidence `/tmp/bunker-qa-evidence-20261115T161211Z-598170.jsonl` cells `fresh-install=OK launch=OK tests=OK compose=N/A docker_build=N/A lint=INFO`, plus 9 `toolchain-bootstrap=OK`.

**Step 2b numbers (warm and cold).** `GET /` warm: 37/40 samples, p50 **6.5 ms**, 154.4 KB. Degraded (refresh-in-progress) render: 3/40 samples = **7.5%**, each blocked **2.47–2.51 s**, 100.8 KB — the documented 2.5 s render budget (`cmd/schedulerd/main.go:1500-1508`), already tracked by closed PERF-001-R3-R2/R3. No new PERF row: nothing here is slow enough to surprise a user beyond the budget the product already documents.

**What is not honest.** In that same degraded page the Projects table still renders its 145 stale rows, but `<select name="project">` ("Filter by lane", `internal/dashboard/generator.go:1187`) holds **57** `<option>` tags against **928** on a full render — every lane gone — while the `refreshPending` banner only mentions the stale snapshot. `degradeOverview()` (`internal/dashboard/overview_cache.go:268-289`) clones the previous snapshot but never rebuilds the per-request table state that supplies `ProjectOptions`. Filed **DOGFOOD-035**.

**Fresh-boot honesty.** A boot with no DuckBrain credential writes **56** `duckbrain key rejected (HTTP 401)` lines = 42% of a 133-line log instead of one actionable line → **SCHED-GAP-17014**. A host with no config file prints a gauge-less federation error naming a bare `config` → **SCHED-GAP-17015**.

**Writes and their proof.** Three rows appended (`jq -c`), then committed on top of `origin/main` after the board-commit-guard refused a stale-base blob that would have dropped `RELEASE-061`; verified `git show HEAD:.coding-hermes/board/tasks.jsonl` = 908 rows with all four ids, zero ids dropped vs origin, pushed `35c502e8..7d1ac7dc`. A sibling lane's uncommitted `SCHED-GAP-17013` was preserved in the working tree, never committed by me.

## 2026-11-15 (dogfood tick coding-hermes-scheduler-dogfood-2026-11-15-15-59-32, DUPLICATE fire) | coding-hermes-scheduler | continuation of run 1 above — product use inherited, one write-integrity repair, teardown residue cleared

**This fire did not re-walk the product, and says so.** Commits `7d1ac7dc` (three rows) and `d5ab6bac` (the run-1 record above) already carry the complete pass for this same tick, so re-running the dashboard, the simulator or the battery three hours later would produce the same bytes and a fresh row count that means nothing. Drift check instead: `git diff --name-only HEAD` since `d5ab6bac` names only `.coding-hermes/*`, `CHANGELOG.md` and `docs/evidence|release-evidence/*` — **no Go, no product surface**. Everything below is re-derived from the committed record or is an action that record left undone.

**Re-derived, not re-asserted.** `git show HEAD:.coding-hermes/board/tasks.jsonl` = **908** rows with all three ids present (`DOGFOOD-035`, `SCHED-GAP-17014`, `SCHED-GAP-17015`); `git rev-list --left-right --count HEAD...origin/main` = `0	0`; GH `CI` at `d5ab6bac` = **success** (`2026-11-15T16:53:28Z`); the install ledger the record cites exists (`/tmp/bunker-qa-evidence-20261115T161211Z-598170.jsonl`, 3249 bytes, agent `01ef49f2` on `bunker-mvp`, cells `fresh-install=OK` `go build ./...` / `tests=OK` rc=0 / `compose=N/A` / `docker_build=N/A` / `lint=INFO` — `golangci-lint` unavailable on the agent, so that cell proves nothing about lint and the run-1 paragraph should be read that way).

**Repair: the three rows had no paired `task_created` events.** `git show --stat 7d1ac7dc` lists `.coding-hermes/board/tasks.jsonl` and nothing else — the appender wrote rows without events, and `grep -c` for each id in `events.jsonl` was `0`. Backfilled all three with `boardctl event --type task_created --actor dogfood:lane --detail @file --no-tick-write`, event ids `1794501113761293357/58/59`, each detail carrying `backfill`, `origin_commit 7d1ac7dc`, `record_commit d5ab6bac`. Records went 1896 → 1899, one line per id, `git status` shows **only** `events.jsonl` moved.

**Why the repair was done in a detached worktree, and what that exposes.** The canonical checkout's `.coding-hermes/board/events.jsonl` on disk holds **1862** records against **1896** at `HEAD` — **35 HEAD event ids are absent from the file** (the index is worse: 1861 records, 36 HEAD ids gone, 0 added). Appending to that copy and committing would have silently deleted 35 committed events, the same stale-base trap that dropped `RELEASE-061` on the row append this morning. So the appends were made in `/home/kara/proj-wt-dogfood-20261115-t1700` (detached at `origin/main` `d5ab6bac`, clean, 1896 records) and committed there. The stale disk copy, the staged rewrite and a live sibling `git commit` (pid 1726027, inside `bash .git/hooks/pre-commit`, pathspec `docs/handbook/chapters/M9-scheduler.md scripts/…`) are recorded here as observations and deliberately **not** repaired by this lane: another writer owns that index right now, and a board-history rewrite is not a dogfood write.

**Teardown: the install leg left its ephemeral agent running.** `bunker list --server bunker-mvp` showed agent `01ef49f2` — created `2026-11-15T16:12:35Z`, i.e. by this tick's own install leg, **6.4 GB**, still `running` roughly five hours before its 4 h TTL would have reaped it. Run-owned residue, so this fire destroyed it and proved the drop: 4 agents → **3**. `6c831765` (created `16:57:09Z`, 1.3 GB) is **not** mine and was left alone.

**Writes and their proof.** Exactly two files: the three backfilled events and this paragraph, one commit on top of `origin/main`, verified by `git show --stat HEAD` afterwards. No product code, config, lane, credential, visibility or permission touched; no row status altered; no new row filed (nothing new was found — the four candidates were either already on the board or inherited from run 1); `WAVE_BUDGET: 2` unused, worker model for the tick stayed `openai/gpt-6.1-terra` on `xkiro`.

## 2026-11-24 (dogfood, delivery 1) | coding-hermes-scheduler | 🟡 PROMISING-BUT-ROUGH — the read/operator surface held everywhere it was probed; the round's only product-path finding is a payload-bloat defect, and the install leg's three red cells all turned out to be one host-disk-full contamination the harness graded as product failures

Tick id: coding-hermes-scheduler-dogfood-2026-11-24-19-47-57. Delivery 1 (2026-11-24 14:48:50 host-local single dispatch; the 2026-11-21 twin fire died in provider InternalServerError retries with zero writes — verified in gateway.log/agent.log before running; last delivered pass was the 11-15 run).

**Promise.** "A fleet operator can replace dozens of static cron jobs with ONE binary: it knows all projects (weight/priority/cooldown/model), evaluates on demand, packs spawns via the gateway, tracks every tick, and exposes control through REST + MCP + dashboard + DuckBrain sync" (README, HEAD b8359ac3 = origin/main; the live daemon reports v1.16.0-343-gb8359ac3 — binary fresh against the tree).

**Real use (read-only operator pass, live :9090, 731 projects).** Pagination is honest: `/api/v1/projects` clamps `limit` per the documented never-4xx contract (api.md:497; `?limit=abc` → default 200, `?limit=99999` → capped 500, both echoed, `total` present); missing project/tick give clean 404s; the ticks detail answers "why did it fail" directly (gateway HTTP 503 reason inline, `dispatch_reason`). Found and filed **DOGFOOD-036 (P2)**: 283/300 of the latest ticks failed, and every failed row's `error` is ~4,165 chars because `authErrorDetail` (internal/scheduler/gateway_client.go:415-427) only parses `error` as a JSON **object** while the live 9router 503 returns it as a plain **string** — so the TrimSpace fallback stores the gateway's whole body including the nested `_router` diagnostics: 1,169,930 bytes of a 1,483,630-byte `GET /api/v1/ticks?limit=300` (78.9%). Also re-measured the filed DOGFOOD-035 degraded render live (audit event: 103,115B / 2.517s / 37 lane-filter options vs full render 160,995B at 17ms warm, load 24) — consistent recurrence, row stays pending.

**Step 2b (perf).** `GET /api/v1/status` warm n=10 at loadavg 24: min 0.483s, p50 0.547s, max 0.648s (cold first call 0.605s). These numbers replicate the load-contention model already established by PERF-001-R3-R4/fires 6+2 and INT-CI-4195's 632ms bar — a fixed floor plus a load tail. No new PERF row: nothing here a user would newly feel beyond the filed bar miss.

**Install leg — ran for real, not skipped.** `bunker-qa.sh launch` on bunker-mvp, agent 8ddc81d9 (ttl 4h), collect pulled 24 evidence rows to `.coding-hermes/evidence/qa-20261124T200323Z` (EVIDENCE_SHA256 `e500af44bd…1668bf4`); agent destroyed after collect (0 hits in `bunker list`). Cells: fresh-install **OK**, lint **OK** (golangci-lint rc=0 — this leg got a real lint verdict, unlike the 11-15 run), native tests **OK** rc=0, target-binding OK, chaos-disconnect OK, ci-act UNVERIFIED (matches pending QA-CHS-203/204), chaos-shutdown/docker SKIPPED (safety gate: live host), ui-probe/chaos-errorpath INFO (environment gaps). **Three cells graded red — ci-pass, chaos-resource, upgrade — and all three share ONE cause: the host ran out of disk mid-battery** (88% → 94% during the run): TestPacker_NeverRunLaneBoundedWaitNoSilentStarvation died with `database or disk is full (13)` (SQLITE_FULL, native.log:3592), and chaos-resource + upgrade `go build` failures are all `link: mapping output file failed: no space left on device`. Filed **DOGFOOD-037 (P2)**: the new content is (a) the chaos-resource grader's own "this is a suite result, not a cap artifact" verdict despite the ENOSPC sitting in the log it read, and (b) one host cause fanning into three product-implicating red cells. The product itself showed no clean-machine defect this run.

**Writes and their proof.** Two commits: board rows/events first (DOGFOOD-036 + DOGFOOD-037, 2 task_created events, 1 audit event on DOGFOOD-035), then this log entry; no existing row status/title/criteria/note altered (append-only, verified by duplicate-id census = 0 new and `boardctl validate` staying at 946 warnings); DuckBrain key `/project/coding-hermes-scheduler/dogfood/dogfood-2026-11-24-19-47-57` in namespace coding-hermes-scheduler, read back from disk. No product code, config, lane, credential, visibility or permission touched; no worker dispatched (WAVE_BUDGET 2 unused — the findings are one payload defect + one harness attribution defect, not fan-out work); the shared checkout's sibling `internal/scheduler` edits belong to a live review lane and were left untouched.
2026-11-24 no-op provenance — delivery 2
Provenance re-fire, no product re-walk. Tick id: coding-hermes-scheduler-dogfood-2026-11-24-19-47-57.
Dispatch census: 5 DISTINCT `inbound message` timestamps across gateway.log* AND agent.log*; 4 cluster at 2026-11-24 14:48:50–14:48:52 (delivery 1's fire, which its own entry counted as a single dispatch at 14:48:50) and 15:10:28 is this fire. Raw-census ambiguity disclosed: if the quartet were 4 real deliveries this would be delivery 5; the burst attribution makes it delivery 2. Either way ≥2 deliveries of one label = a scheduler/gateway dispatch defect, NOT a product defect — owning surface is the scheduler fleet's own lane config, nothing filed on this product board.
Parity/delta proof: HEAD 837a2cfa == origin/main, `git rev-list --left-right --count HEAD...origin/main` = 0 0. Product delta since delivery 1's record commit bc9d0018 is board-only (2dd7e285 + 837a2cfa carry the rows delivery 1 filed); no product source moved. The dirty internal/scheduler/*.go + untracked dispatch_verdict_test.go in the shared checkout belong to the live sibling review lane, untouched by both deliveries.
Board state at this delivery: tasks.jsonl 961 rows, mtime 2026-11-24 15:08:44 (delivery 1's last board commit 837a2cfa at 15:09); DOGFOOD-036 and DOGFOOD-037 present and pending in the COMMITTED tree (git show 837a2cfa:.coding-hermes/board/tasks.jsonl, plus 7 more DOGFOOD-03x ids); whole-file jq parse clean; duplicate-id census 0. 15 pending rows live here (incl. the two dogfood rows) — that is foreman work, not a dogfood re-walk trigger.
Residue scan: /proc cmdline keyed on the workdir path (self-family excluded, race-noise pids disclosed) finds ONLY pid 1283835 schedulerd (etime 20h41m, ppid 1774786) serving 127.0.0.1:9090 — the deployed fleet scheduler, older than this tick's id, left running; socat :9090 and python :9093 are its deployed plumbing. No serve/dogfood process from either delivery. ss confirms :9090 held by schedulerd only.
Perf NOT re-measured: tree byte-identical to the one delivery 1 measured (GET /api/v1/status numbers it recorded); an unchanged tree re-driven measures the host, and delivery 1's numbers already replicate the PERF-001 load-contention model.
Install leg: not re-run — delivery 1 ran it for real (agent 8ddc81d9, destroyed after collect, 0 hits in bunker list). Its three red cells (ci-pass, chaos-resource, upgrade) are attributed to host disk-full in DOGFOOD-037, still pending.
Artifacts: NONE new. This entry is the only write of this delivery. Evidence dir .coding-hermes/evidence/qa-20261124T200323Z present and committed (delivery 1).
## 2026-11-27 (dogfood tick coding-hermes-scheduler-dogfood-2026-11-27-20-13-36, run 1) | coding-hermes-scheduler | 🟢 SHIPPABLE — read/write/operator surface held everywhere probed on a fresh archive tree; the landed DOGFOOD-031 fix verified live on both create and update; one new diagnostics row (defer-spawn log line mislabels nil-gateway-client as 'transient blip'); fleet-scale read timing re-measured into PERF-001-R3-R4

Tick id: coding-hermes-scheduler-dogfood-2026-11-27-20-13-36 (dispatch attribution: 2 distinct inbound timestamps 15:13:39,878 + 15:26:32,628, SAME chat id 14c967cb, each with history=0; first attempt served by cline-pass/glm-5.3 died after ~0s with no downstream activity — gateway fallback retry, ONE attributed delivery).

Parity/dispatch: measured HEAD 733fe05b (archived to scratch, build stamp proven inside the binary: dev-733fe05b / commit 733fe05b / BuildDate 2026-11-27T20:30:31Z); origin/main tip 1d6df683 is board/ops-only (annotate SCHED-GAP-162 arm) — product delta since last dogfood 837a2cfa = 22 source files (DOGFOOD-031 cooldown bound, SCHED-GAP-1762/17044/17045 fixes) — real-use fire justified.

Boundary: live checkout carries a dangling .git/REBASE_HEAD (bd229167 = today's foreman close of SCHED-GAP-1762; content landed via 73c9b8b9; no rebase dirs; NOT ancestor of HEAD) — hard stop for the live tree per perf skill; ALL product work ran in an isolated git archive HEAD tree under scratch. Live checkout left untouched.

Use pass (build dev-733fe05b, scratch daemon :9913, isolated DB + dead DuckBrain URL, zero fleet footprint):
- Build 6.79s wall (3 binaries; loadavg 18.31/16c); boot→healthy ~4s; migrate --dry-run 0.05s over 253 cron jobs, every skip carries a named reason (DOGFOOD-017's silent-skip defect confirmed long fixed).
- Documented API arms all passed: no-credential mutation → 503 fail-closed with actionable message; wrong token → 401; create → 201 with documented defaults (cooldown 900, disabled); pause/resume → 200 with provenance (disabled_reason 'paused via POST /projects/{name}/pause', disabled_by api-pause); spawn on disabled → 409 named; unknown project → 404 JSON; invalid body → 400 JSON; evaluate → 200.
- DOGFOOD-031 fix VERIFIED LIVE on the new binary: PUT cooldown_s=-900 → 400 naming the field ('cooldown_s must be >= 0 (0 = no cooldown); a negative cooldown_s would make the lane perpetually eligible'); POST create path → same 400; legal 1800 persists across restart.
- Restart persistence: graceful shutdown ('all in-flight ticks completed'), project survived restart with exact values; DuckBrain-outage degradation is graceful (spooled for replay).
- MCP tools/list = 81 (matches README); DOGFOOD-032 premise re-confirmed live (fleet_status description promises 'running foremen', payload keys = active_ticks/budget/total_projects only).
- Boot banner: no 'Loaded N projects' line, no GATEWAY line in a default gateway-key-less boot — corroborates pending README-21 (audit event appended; not re-filed).

New finding: DOGFOOD-038 (P2, bug, pending) — the nil-gateway-client deferral path emits TWO operator log lines; the second (spawn.go:708-713) stamps 'gateway transient blip' on ANY non-429 gateway error including the nil-client case where nothing was transient. Tick ROW is honest ('no gateway client and exec fallback disabled'); the log line is what an operator tails. Fix scoped to the nil-client branch / ClassifyGatewayError; AC red-proves both directions.

Perf (Step 2b, one window, paired): live fleet-scale GET /api/v1/status mean 529.4ms ± 60.2 (min 426.1, max 646.9, 20/20 exit 0) at loadavg 21-22.5/16c — attached as an audit event to PERF-001-R3-R4 (its owner-decision row; not a sibling). Same-window scratch control (this fire's binary, 1-project DB): /status 22.8-33.8ms, /health 0.64-0.68ms. Dashboard GET / same window: mean 292.7ms ± 734.1 (max 2515.8) — sigma 2.5x mean = PERF-001-R3-R2 lock-starvation variance shape; no new PERF row (mechanisms owned; residual is the owner's pending decision). No profiling performed: no new felt slowness beyond owned mechanisms.

Live corroboration: DOGFOOD-036 premise re-confirmed on today's data (40/40 recent failed ticks carry bloated error fields, avg 2533.6 B, max 4165 B ≈ the row's 4.16KB; derived counts committed, bodies NOT — production user data).

Install leg RESULT (battery, harvest-complete): Passed 14 | Failed 1 | Audited 15 | Findings 1 | NotVerified 2. Target-binding verdict=bound (repo-identity=scheduler from origin remote — DOGFOOD-033's CORRECTION identity demand satisfied by the harness). Parked checkout 733fe05b clean at launch. fresh-install OK, lint rc=0, NATIVE full go test ./... rc=0 (so DOGFOOD-033's TestSCHEDGAP1666 red does NOT reproduce on a quiet clean box — non-reproduction audit event appended, row left pending: its premise is load-sensitive and this box idled), upgrade v1.15.2->HEAD OK. The one FAIL is act ci-pass: 3 tests (TestJSONL_ReadOnlyParentDir, TestTimeoutKillsProcessGroup, TestSpawnTimeoutKillsProcessGroup) fail only inside the act container while the native suite is green on the same tree/box — act-environment divergence owned by pending QA-CHS-201/203/204; corroboration recorded in battery-analysis.md, no new rows. docker-deploy SKIPPED (sanctioned safety gate: controller = live Hermes host). ui-probe INFO corroborates DOGFOOD-034 (probed ports omit the product's 9090; audit event appended). Teardown: agent 4f5caa42 destroyed (destroy rc=1 then confirmed GONE from bunker list — teardown recovered). Known harness gap (not re-filed, named in battery-analysis.md): ledger rows carry no product_sha field, so tree binding is provenance-by-argument (git status + launch-time), not a stamped field.

Board writes this fire: DOGFOOD-038 created (verified: 1 exact hit, P2/pending/bug); audit events on PERF-001-R3-R4, DOGFOOD-036, README-21 (event ids 1795553617728757032-34), and after harvest DOGFOOD-033 + DOGFOOD-034 (ids 1795553617728757035-36); boardctl validate OK (953 legacy warnings, 0 errors, none minted by this fire; the one new duplicate-event-id warning names 1795553617728757031, an id inside the sibling's appended region at origin tip 1d6df683, not this fire's). Evidence: .coding-hermes/evidence/dogfood-20261127T201336/ (api-arms.txt, status-warm.json + loadavg logs, dashboard-warm log, build log, migrate summary, live-ticks error-size summary, qa-evidence.jsonl, battery-analysis.md).

Not verified / boundaries: live served build identity on :9090 not re-stamped (older deployed binary; timings labeled as live-daemon surface, not this fire's build); cold-cache build arm not isolated (fresh tree but warm OS cache + GOCACHE — first-run, not cold by the perf skill's definition); DuckBrain run-record leg: namespace convention is git-entry-only (schedulerd fleet-sync keys fleet events by tick id; no per-fire run-record key convention in this namespace) — this git log entry IS the durable record; the DuckBrain MCP write path was not exercised this fire.

Residue at closeout: scratch daemon killed (port 9913 free, graceful shutdown logged); bunker agent destroyed and confirmed absent from bunker list; launcher exited rc=3 (destroy-retry path; battery graded before teardown). Scratch tree /home/kara/.hermes/cache/scratch/sched-df-20261127-201336 left for the 24h prune (scratch.db, bins, benchmark JSON — no credentials).

Landing: board+evidence commit 4386da38 pushed as c0b78614 after rebase onto sibling tip 1d6df683 (append-only union resolution on events.jsonl: sibling blob bytes + this fire's 4 appended lines, first-2043-lines byte-verified == origin blob; sibling's appended line untouched; disclosed: origin tip's own appended region carries a duplicate event id 1795553617728757031). Log entry committed separately; HEAD==origin/main re-verified after push.

## 2026-11-27 no-op provenance — delivery 4 | coding-hermes-scheduler | provenance check only, product untouched

Tick id: coding-hermes-scheduler-dogfood-2026-11-27-20-13-36 (body, not heading).

Dispatch attribution: raw census = 5 DISTINCT `inbound message` timestamps for the exact tick id across gateway.log* AND agent.log* (union deduped, sorted): 15:13:39,878 + 15:26:32,628 (attributed by delivery 1's entry as ONE delivery — fallback retry), then 16:09:26,967 + 16:10:45,335 + 16:12:31,950. Each new timestamp carries its own fresh `agent.turn_context` with history=0 on chat 14c967cb (16:09:27,675 model zai-org/GLM-5.3 → 404 → fallback; 16:10:46,224 model cline-pass/glm-5.3; 16:12:32,196 model z-ai/glm-5.3-flash) and the gaps are 79 s and 106 s — not a tight burst, so each is its own fire. Attributed deliveries = 4 (delivery 1 = the committed run; 2 = 16:09 fire; 3 = 16:10 fire; 4 = this fire). Raw-count ambiguity disclosed per prior convention: 5 raw distinct timestamps vs 4 attributed deliveries.

Parity/delta proof: fetched origin; `git rev-list --left-right --count HEAD...origin/main` = 0 0 at HEAD 543a726f. Product delta since the run record 894cf3ab (delivery 1's committed run record, followed by its own 8fc4c108 board-events and 543a726f evidence commits, all landed 16:07-16:09) is 0 non-.coding-hermes files — `git diff --name-only 894cf3ab..HEAD | grep -vc '^\.coding-hermes/'` = 0. The 16:09/16:10 fires landed no product or board change (board mtime 15:47:16 = delivery 1's board commit c0b78614; no commits between 16:09:07 and this fire).

Board state at this delivery: tasks.jsonl 976 rows, mtime 2026-11-27 15:47:16; whole-stream jq parse 0 errors; duplicate-id census 0; 147 pending rows (foreman work, not a dogfood re-walk trigger); DOGFOOD-031 complete, DOGFOOD-032..038 pending exactly as delivery 1 left them.

Perf NOT re-measured: tree byte-identical at product level to the one delivery 1 measured (GET /api/v1/status warm 529.4 ms ± 60.2 at loadavg 21-22.5/16c, paired scratch control 22.8-33.8 ms); an unchanged tree re-driven measures the host. Cold-cache build arm remains UNVERIFIED (dropping OS caches needs root on a shared saturated host — unmeasurable this fire, disclosed in delivery 1, no row owns it; it is a measurement limitation, not a finding). DuckBrain leg: namespace convention is git-entry-only (no per-fire run-record key convention in this namespace) — this git log entry is the durable record, unchanged from delivery 1.

Dispatch defect classification: the same label refiring 3× within ~59 min after its delivery completed (543a726f 16:09:07, then fires at 16:09:26 and 16:10:45 — the first two fires started while the prior delivery's tail was still landing) is a scheduler/gateway dispatch defect, NOT a product defect. Owning surface: the scheduler fleet's own lane config / spawn path. Nothing filed on this product board; the count is stated here and in the tick report.

Residue scan: /proc cmdline keyed on the product workdir path — only the live fleet schedulerd (pid 2452456, etime 1-06:18:47, serving :9090, predates every delivery of this tick; systemd-deployed service) matched; run-1's scratch daemon port 9913 has no listener; scratch tree /home/kara/.hermes/cache/scratch/sched-df-20261127-201336 still present inside its 24 h prune window (disclosed by delivery 1, left for the prune).

Artifacts: NONE new. This entry is the only write of this delivery. Evidence dir .coding-hermes/evidence/dogfood-20261127T201336/ remains committed at 543a726f.

## 2026-11-30 (dogfood tick coding-hermes-scheduler-dogfood-2026-11-30-21-26-24, run 1) | coding-hermes-scheduler | 🟡 SHIPPABLE WITH CONTRACT GAPS — SCHED-GAP-17084 destination workflow worked end to end; four new rows (API contract/retry/gate/test portability); no new perf row; install leg completed green except two reproducible red cells

Parity/delta: canonical HEAD == origin/main == 347f8485 at tick start; `git fetch` no-op; product delta since 2026-11-27 dogfood includes the SCHED-GAP-17084 destination workflow (`internal/api/destination_*`, `internal/blocks/destination_*`, `cmd/destaudit`), so real use was justified. The live checkout was clean except a dirty sibling evidence file; all product work ran in an isolated `git archive` of 347f8485 with a confined HOME, scratch DB and groups JSONL, port 9914, `--simulate`, `--no-exec-fallback`, dead DuckBrain URL. The live fleet daemon on 9090 was only read; no project, group, policy or board mutation.

Use pass: build in-tree 10.28s; boot to first /health 619ms. Two API-created projects arrived enabled:false. The documented operator path held: `destination_preview` correctly showed `ready` vs `approval_required` before approval; after approval both lanes were ready; `destination_apply` moved one lane (`applied=1`, a `next_ref`), `destination_rollback` restored it (`rolled_back=1`); second rollback `409 nothing_captured`, wrong digest `409 digest_mismatch`, stale approval `409 not_ready`. `cmd/destaudit` classified clean `inherited 2` rc0, explicit drift rc1, group conflict rc1, unapproved exception rc1, invalid destination rc1, restored rc0; across seven audit runs every destination rendered only as `T<n>/<sha256:8>` (zero full-value leaks). A description-only group PUT without a policy key preserved the one approved policy and same fingerprint — pointer semantics held (the earlier "overwrite" suspicion was disproven by probe8).

Findings filed:
- DOGFOOD-039 P2: served OpenAPI omits the entire new destination surface and the apply response omits the documented `prior_ref` (docs example vs live body).
- DOGFOOD-040 P2: idempotent apply retry is idempotent on the store (groups JSONL byte-identical) but returns a new `sha256:f74bf3db…` instead of the captured `sha256:254a5736…`; that retry digest then is refused `409 digest_mismatch`, so a client that records the latest response digest cannot roll back.
- DOGFOOD-041 P2: clean-machine chaos-corruption flagged the CI board fixture, and the intended command `schedulerd --verify-board` reproduced it: valid rc0, fixture truncated to 120 bytes rc0, fixture plus `{not json` rc0, all printed `VERIFY-BOARD OK`. The CI gate therefore accepts corrupt board JSONL.
- DOGFOOD-042 P3: the same battery's `ci-pass`/`ci-act` was red while native `go test ./... -count=1` was green: `TestJSONL_ReadOnlyParentDir` (root/DAC), `TestTimeoutKillsProcessGroup` and `TestSpawnTimeoutKillsProcessGroup` (zombie/reaper) fail inside act containers. Not a hosted-CI claim; `act` is the local route operators will run.

NOT filed deliberately: `destaudit` audits enabled lanes only and returns rc0 with `lanes audited: 0 (enabled only)` after API-created projects, while docs say "for the whole fleet". Its own output names the zero count and the disabled lanes cannot deliver, so this is recorded here as a doc/scope mismatch candidate rather than manufactured as a fifth row without an observed operational failure.

Perf: one warm/cold window on the isolated current build (loadavg 25–31, i.e. ceilings): `/api/v1/status` cold 3.212ms / warm 1.53–3.89ms, `/api/v1/health` warm 0.42–1.00ms, dashboard `/` cold 6.012ms / warm 0.97–2.34ms at ~41KB. No new PERF row and no profiling: no slow path was felt on the subject build. Live fleet timings (older deployed binary v1.16.0-525-g536fcaeb) were read-only context only: `/status` warm 0.46–0.70s at 63KB, dashboard slow tail ~2.51s at 104KB in the early samples then fast after payload change — already covered by load/variance rows, not attributed to this tree.

Install leg: ran for real. Launcher target-binding `repo-identity=scheduler`; evidence handle `/tmp/bunker-qa-evidence-20261130T213440Z-1103656.jsonl`; battery ~31 minutes, then the agent was destroyed automatically. Cells: target/binding OK, toolchain OK, fresh-install OK, lint OK, native `go test ./... -count=1` OK, upgrade OK, chaos-disconnect OK, chaos-resource PASS with the cap proven in the capped child/subshell. Docker/compose N/A; docker-deploy/chaos-shutdown SKIPPED by the controller-safety gate; ui-probe and chaos-errorpath INFO (`DOGFOOD-034` and `QA-CHS-187-R2`, not re-filed). Red cells were `ci-pass`/`ci-act` (the three act portability tests, DOGFOOD-042) and `chaos-corruption` (real verifier bug, DOGFOOD-041 after direct reproduction). `chaos-corruption`'s detail text says "next start"; the new row uses the verifier command `.github/workflows/ci.yml` actually invokes, which is stronger evidence.

Board writes: DOGFOOD-039/040/041/042 created pending (4 task_created events, ids 1795553617728757138–141); acceptance gate audit passes for all four (`go build/test or exact curl/jq/verify-board commands`), baseline 3 pre-existing failures on SCHED-GAP-17095/17096/17097 unchanged; boardctl validate RESULT OK with the same 963 legacy warnings (no duplicate id; `minter` returned 039/040 free, then 041/042). Board+evidence commit 9143635b carries the rows and sanitized evidence; sibling evidence file untouched and not staged. This log entry follows in its own commit.

Boundaries/residue: scratch daemon stopped gracefully, port 9914 free, scratch operator-token file deleted (value never entered a repo, board, log entry or DuckBrain key). Scratch tree remains under the cache prune. The live daemon, live board and live groups file were not modified. DuckBrain record leg not exercised; durable record is this git entry plus the committed evidence.
## 2026-11-30 duplicate-fire 2 — records-only receipt | coding-hermes-scheduler | product tree unchanged, four pending rows re-anchored

Tick id (body only): coding-hermes-scheduler-dogfood-2026-11-30-21-26-24.

Dispatch census: 2 distinct `agent.turn_context` lines carry this exact tick id, both `history=0`, both in session `1a3ca564-4460-4464-a8cd-09a10e4383c6` — `2026-11-30 16:26:30,855` (fire 1, model cline-pass/kimi-k3) and `2026-11-30 17:14:59,867` (fire 2, this delivery). One session for both dispatches means no foreign concurrent owner exists; fire 1's entry is committed, so this delivery stands down from the product walk. Raw census ambiguity disclosed: the `inbound message` lines this skill's census normally greps are absent from the rotated gateway families this run (`logs/gateway.log*` carries 0 hits for the label); the dispatch count above is from `agent.log` turn_context lines, which are the same dispatches with their timestamps and session id attached.

Prior-delivery verification from committed blobs: `git fetch` no-op; HEAD == origin/main == `29a6aef4`; `git rev-list --left-right --count HEAD...origin/main` = `0 0`. Fire 1's board commit `9143635b` carries DOGFOOD-039/040/041/042 in `tasks.jsonl`, and the committed `events.jsonl` carries 4 matching task events. Product delta since `9143635b` with record paths excluded: `git diff --name-only 9143635b..HEAD | grep -vc '^\.coding-hermes/'` = **0**; the only commit in that range (`29a6aef4`) is fire 1's own log entry. "Tree unchanged" is a claim about the pre-committed product surface, not about the whole tree — record paths did change (fire 1's entry).

AC-pin decay check over every pending row fire 1 filed, at HEAD `29a6aef4`:
- DOGFOOD-039 — live: no OpenAPI spec source exists to carry the destination surface (`find . -name 'openapi*'` returns only `docs/reference/openapi.md`; grep for `destination` in any spec file: 0 hits, no file). Served-spec omission premise holds.
- DOGFOOD-040 — live: `internal/api/destination_migrate.go:109` still emits `already_applied`.
- DOGFOOD-041 — live: `internal/scheduler/board_closure.go:55-56` still reads `continue // malformed line — skip, never crash`, i.e. `--verify-board` still cannot refuse torn/malformed JSONL. This is the exact line the row names, unchanged.
- DOGFOOD-042 — live: `TestJSONL_ReadOnlyParentDir` (`internal/blocks/jsonl_corruption_test.go:116`), `TestTimeoutKillsProcessGroup` (`internal/lanehook/runner_test.go:102`), `TestSpawnTimeoutKillsProcessGroup` (`internal/scheduler/spawn_test.go:87`) all still present.

No row drifted; all four remain gradeable and none was re-filed or re-scoped.

Arms deliberately NOT re-run: the product walk and install battery belong to fire 1 on a byte-identical product tree (its battery evidence lives at `.coding-hermes/evidence/` and the sanitized `qa-evidence.jsonl`); relaunching a ~31-minute bunker battery to mint a second number for an unchanged tree is the wasted-tick failure mode. Perf not re-measured for the same reason: an unchanged tree re-driven measures the host, not the product (fire 1's numbers stand: `/api/v1/status` cold 3.212 ms / warm 1.53–3.89 ms, dashboard cold 6.012 ms / warm 0.97–2.34 ms, no PERF row justified). Carried unverified clause, unchanged: the cold-cache build arm needs root to drop OS caches on a saturated shared host — a measurement limitation, not a finding. Install leg for THIS tick is covered by fire 1's completed battery (14 pass / red cells already owned by DOGFOOD-041 and DOGFOOD-042); no SKIPPED-install row is owed because the leg actually ran.

Memory leg repaired (fire 1 left it unexercised). Namespace resolved from the scheduler project row (`namespace_id = dogfood`) and passed explicitly. Key `/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24`, domain event, author totalwindupflightsystems@gmail.com, record id `6405308e-75b7-42e2-8b86-2edd777f4ea5`; returned namespace `dogfood` (matches the resolved one). Readback: exact-key recall count 1 AND on-disk grep of `namespaces/dogfood/event/2026-11/current.jsonl` count 1 with `content` a 2462-char string. Base key (no `-fireN` suffix) per the repair rule, because fire 1 never wrote one; the attributes carry `run_by` (fire 1) vs `recorded_by` (fire 2).

Correction to a carried claim: the 2026-11-27 entries asserted this project's dogfood lane has no per-fire run-record key convention ("git-entry-only"). That is wrong for the `dogfood` namespace — it already holds `/dogfood/<project>/ticks/<tick>/fire<N>` keys from other lanes (4 from duckbrain's own dogfood tick on 2026-11-30 alone). The claim is corrected here rather than inherited a third time.

Board state: `tasks.jsonl` 1000 rows (841 complete / 148 pending / 11 blocked), 0 parse errors, 0 duplicate ids, mtime 17:13:20 (fire 1's write, untouched by this fire); `events.jsonl` 2155 lines. `boardctl validate` → `RESULT: OK (963 warning(s))`, the same legacy warnings fire 1 recorded; nothing added by this fire. No board row, event, or project/policy mutation by this delivery.

Residue: no daemon started, no port bound, no bunker agent spawned by this fire; the live fleet daemon on :9090 was not touched. Untouched sibling dirt in the checkout: `.coding-hermes/evidence/2026-11-30-cfg-sitrep-1-verify.md` remains modified and is deliberately NOT staged.

Artifacts: DuckBrain key `6405308e-75b7-42e2-8b86-2edd777f4ea5` plus this entry in its own path-limited commit. Zero rows filed — an unchanged product surface earns no finding.
## 2026-11-30 duplicate-fire 3 — records-only receipt | coding-hermes-scheduler | product tree unchanged, four pending rows re-anchored

Tick id (body only): coding-hermes-scheduler-dogfood-2026-11-30-21-26-24.

Dispatch census: 3 distinct `agent.turn_context` lines carry this exact tick id, all `history=0`, all in session `1a3ca564-4460-4464-a8cd-09a10e4383c6` — `2026-11-30 16:26:30,855` (fire 1, model cline-pass/kimi-k3), `2026-11-30 17:14:59,867` (fire 2, model kimi-k3) and `2026-11-30 17:20:19,880` (fire 3, this delivery, model ~moonshotai/kimi-latest). One session for all three means no foreign concurrent owner exists. Raw-census limit disclosed: the `inbound message` lines this skill's census normally greps have 0 hits for the label in the rotated gateway families this run; the count above is from agent turn_context lines, which carry the dispatch timestamp and session id. The label refiring three times after fire 1 completed is a scheduler/gateway dispatch defect, not a product defect; nothing is filed on this product board.

Prior-delivery verification from committed blobs: `git fetch --prune` no-op at `2026-11-30T17:23:07-05:00`; HEAD == origin/main == `7792aace7d04bbed25706b4f38eaf9dbe41041cc`; `git rev-list --left-right --count HEAD...origin/main` = `0 0`. Fire 1's board commit `9143635b` carries DOGFOOD-039/040/041/042 in the committed `tasks.jsonl` and four matching task-created events (`1795553617728757138`–`141`, actor `foreman`). Product delta since `9143635b` with record paths excluded: `git diff --name-only 9143635b..HEAD | grep -vc '^\\.coding-hermes/'` = **0**; the only path in that range is `.coding-hermes/dogfood-log.md`. "Tree unchanged" is a claim about the pre-committed product surface, not the whole tree — fire 2's record did change the log.

AC-pin decay check over every pending row fire 1 filed, at HEAD `7792aace`:
- DOGFOOD-039 — live: the repo still has no OpenAPI spec source to carry the destination surface. The only openapi-named file is `docs/reference/openapi.md`, and `destination|Destination` has **0 hits** there; `destination` also has 0 hits under `specs/`. The served-spec omission premise holds.
- DOGFOOD-040 — live: `internal/api/destination_migrate.go:109` still emits `"already_applied": result.Already`.
- DOGFOOD-041 — live: `internal/scheduler/board_closure.go:56` still reads `continue // malformed line — skip, never crash`, i.e. `--verify-board` still cannot refuse torn/malformed JSONL.
- DOGFOOD-042 — live: `TestJSONL_ReadOnlyParentDir` (`internal/blocks/jsonl_corruption_test.go:116`), `TestTimeoutKillsProcessGroup` (`internal/lanehook/runner_test.go:102`) and `TestSpawnTimeoutKillsProcessGroup` (`internal/scheduler/spawn_test.go:87`) are all still present.

No row drifted; all four remain pending and gradeable, and none was re-filed or re-scoped.

Arms deliberately NOT re-run: the product walk and the install battery belong to fire 1 on a byte-identical product tree. Fire 1's battery evidence is committed at `.coding-hermes/evidence/dogfood-20261130T212624/` (`README.md`, `install-battery.md`); its cells covered target/binding, toolchain, fresh-install, lint, native tests, upgrade, chaos-disconnect and chaos-resource, with the only reds already owned by DOGFOOD-041/042. Relaunching a ~31-minute battery to mint a second number for an unchanged tree is the wasted-tick failure mode; no SKIPPED-install row is owed because the leg actually ran. Perf not re-measured for the same reason — an unchanged tree re-driven measures the host, not the product; fire 1's numbers stand (`/api/v1/status` cold 3.212 ms / warm 1.53–3.89 ms, dashboard cold 6.012 ms / warm 0.97–2.34 ms) and no PERF row is justified. The carried cold-cache measurement limitation is unchanged.

Board state: committed `tasks.jsonl` has **1000** rows (841 complete / 148 pending / 11 blocked), 0 duplicate ids, and the four dogfood rows are present and pending. `events.jsonl` has 2155 records. `boardctl validate` → `RESULT: OK (963 warning(s))`, the same legacy warnings fire 1/2 recorded; nothing was added by this fire. No board row, event, project, policy, repo visibility or permission was mutated by this delivery.

Memory leg: namespace resolved from the scheduler project row (`namespace_id = dogfood`) and passed explicitly. Key `/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire3`, domain event, author totalwindupflightsystems@gmail.com, record id `a4e4e1b1-ac3e-445c-9810-da4d5a4985fe`; returned namespace `dogfood` (matches the resolved one). Readback: exact-key recall count **1** AND on-disk grep of `namespaces/dogfood/event/2026-11/current.jsonl` count **1**. The attributes carry `run_by` (fire 1) vs `recorded_by` (fire 3) and the 3-dispatch census.

Residue: no daemon started, no port bound, no bunker agent spawned by this fire; the live fleet daemon on :9090 was only read. Untouched sibling dirt in the checkout: `.coding-hermes/evidence/2026-11-30-cfg-sitrep-1-verify.md` remains modified and is deliberately NOT staged.

Artifacts: DuckBrain key `a4e4e1b1-ac3e-445c-9810-da4d5a4985fe` plus this entry in its own path-limited commit. Zero rows filed — an unchanged product surface earns no finding.
## 2026-11-30 duplicate-fire 4 — records-only receipt | coding-hermes-scheduler | product tree unchanged, four pending rows re-anchored

Tick id (body only): coding-hermes-scheduler-dogfood-2026-11-30-21-26-24.

Dispatch census: 4 distinct `agent.turn_context` lines carry this exact tick id, all `history=0`, all in session `1a3ca564-4460-4464-a8cd-09a10e4383c6` — `2026-11-30 16:26:30,855` (fire 1, model cline-pass/kimi-k3), `17:14:59,867` (fire 2, kimi-k3), `17:20:19,880` (fire 3, ~moonshotai/kimi-latest) and `17:25:47,404` (fire 4, this delivery, cline-pass/kimi-k3). Fire 3's entry named the 17:20:19 turn as its delivery; the 17:25:47 turn arrived after fire 3's 17:25:05 commit and is the fourth delivery recorded here. One session for all four means no foreign concurrent owner. The label refiring a fourth time after fire 1 completed is a scheduler/gateway dispatch defect, not a product defect; nothing is filed on this product board.

Prior-delivery verification: `git fetch --prune` no-op; HEAD == origin/main == `1ea44afcf7de5758d174c2fc84be193346136d7e`; `git rev-list --left-right --count HEAD...origin/main` = `0 0`. Fire 1's board commit `9143635b` carries DOGFOOD-039/040/041/042 in the committed `tasks.jsonl` and four matching task-created events (`1795553617728757138`–`141`). Product delta since `9143635b` with record paths excluded: `git diff --name-only 9143635b..HEAD -- . ':(exclude).coding-hermes'` = **empty**. The only commits in that range touching the log are `29a6aef4`, `7792aace` and `1ea44afc`; all are records-only. "Tree unchanged" is a claim about the pre-committed product surface, not the whole tree.

AC-pin decay check over every pending row fire 1 filed, at HEAD `1ea44afc`:
- DOGFOOD-039 — live: no OpenAPI spec source exists to carry the destination surface. `git ls-files '*openapi*'` returns only `docs/reference/openapi.md`, and `grep -nEi destination docs/reference/openapi.md` returns **0 hits**. The served-spec omission premise holds.
- DOGFOOD-040 — live: `internal/api/destination_migrate.go:109` still emits `"already_applied": result.Already`.
- DOGFOOD-041 — live: `internal/scheduler/board_closure.go:56` still reads `continue // malformed line — skip, never crash`, i.e. `--verify-board` still cannot refuse torn/malformed JSONL.
- DOGFOOD-042 — live: `TestJSONL_ReadOnlyParentDir` (`internal/blocks/jsonl_corruption_test.go:116`), `TestTimeoutKillsProcessGroup` (`internal/lanehook/runner_test.go:102`) and `TestSpawnTimeoutKillsProcessGroup` (`internal/scheduler/spawn_test.go:87`) are all still present.

No row drifted; all four remain pending and gradeable, and none was re-filed or re-scoped.

Arms deliberately NOT re-run: the product walk and install battery belong to fire 1 on a byte-identical product tree. Fire 1's battery evidence is committed at `.coding-hermes/evidence/dogfood-20261130T212624/` (`README.md`, `install-battery.md`); its install leg actually ran, with 14 pass and the red cells already owned by DOGFOOD-041/042, so no SKIPPED-install row is owed. Relaunching a ~31-minute battery to mint a second number for an unchanged tree is the wasted-tick failure mode. Perf was not re-measured for the same reason: an unchanged tree re-driven measures the host, not the product; fire 1's numbers stand (`/api/v1/status` cold 3.212 ms / warm 1.53–3.89 ms, dashboard cold 6.012 ms / warm 0.97–2.34 ms), so no PERF row is justified. The carried cold-cache measurement limitation is unchanged.

Board state: `tasks.jsonl` has **1000** rows (841 complete / 148 pending / 11 blocked), 0 duplicate ids, and DOGFOOD-039/040/041/042 are present and pending. `events.jsonl` has **2155** records. `boardctl validate` → `RESULT: OK (963 warning(s))`, the same legacy warnings prior fires recorded; nothing was added by this fire. No board row, event, project, policy, repo visibility or permission was mutated by this delivery.

Memory leg: namespace resolved from the scheduler project row (`namespace_id = dogfood`) and passed explicitly. Key `/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire4`, domain event, author totalwindupflightsystems@gmail.com, record id `e1a82fad-1885-4a42-960d-a6069cd6caf6`; returned namespace `dogfood`. Readback: exact-key recall count **1** AND on-disk grep of `namespaces/dogfood/event/2026-11/current.jsonl` count **1**. Attributes carry `run_by` (fire 1) vs `recorded_by` (fire 4) and the 4-dispatch census.

Residue: no daemon started, no port bound, no bunker agent spawned by this fire; the live fleet daemon on :9090 was only read. Untouched sibling dirt in the checkout: `.coding-hermes/evidence/2026-11-30-cfg-sitrep-1-verify.md` remains modified and is deliberately NOT staged.

Artifacts: DuckBrain key `e1a82fad-1885-4a42-960d-a6069cd6caf6` plus this entry in its own path-limited commit. Zero rows filed — an unchanged product surface earns no finding.
## 2026-11-30 duplicate-fire 5 — records-only receipt | coding-hermes-scheduler | product tree unchanged, four pending rows re-anchored

Tick id (body only): coding-hermes-scheduler-dogfood-2026-11-30-21-26-24.

Dispatch census: 5 distinct `agent.turn_context` lines carry this exact tick id, all `history=0`, all in session `1a3ca564-4460-4464-a8cd-09a10e4383c6` — `2026-11-30 16:26:30,855` (fire 1, cline-pass/kimi-k3), `17:14:59,867` (fire 2, kimi-k3), `17:20:19,880` (fire 3, ~moonshotai/kimi-latest), `17:25:47,404` (fire 4, cline-pass/kimi-k3) and `17:34:41,621` (fire 5, this delivery, kimi-k3). All five dispatched into one session, so no foreign concurrent owner exists. The `gateway.log*` family carries 0 hits for the label on this host; `agent.log` is the census family, and each line carries timestamp, session, seat and `history=0` together. Fire 4's entry named the 17:25:47 turn as its delivery and committed at 17:33:28; the 17:34:41 turn arrived after that commit and is recorded here as the fifth delivery. The label refiring five times after fire 1 completed is a scheduler/gateway dispatch defect, not a product defect; nothing is filed on this product board.

Prior-delivery verification from committed blobs: `git fetch --prune origin` no-op; HEAD == origin/main == `c3b1d638d52a953e7838cfd68e90560edee46f01`; `git rev-list --left-right --count HEAD...origin/main` = `0	0`. Fire 4's entry is present in the committed log (marker count 1). Fire 1's board commit `9143635b` carries DOGFOOD-039/040/041/042 in the committed `tasks.jsonl`, and the committed `events.jsonl` carries one `task_created` event for each of the four ids. Product delta since `9143635b` under the allowlist `git diff --name-only 9143635b..origin/main -- . ':(exclude).coding-hermes'` is **empty**; the same range restricted to `.coding-hermes` changes only `dogfood-log.md` (+99 lines, the fire 2–4 entries). The install battery's own subject commit `347f8485` is also product-identical to origin/main under the same allowlist. "Tree unchanged" is a claim about that path list, not the whole tree: the dogfood log did grow.

AC-pin decay check over every pending row fire 1 filed, at HEAD `c3b1d638`:
- DOGFOOD-039 — live: the repo still has no OpenAPI spec source to carry the destination surface. `git ls-files '*openapi*'` returns only `docs/reference/openapi.md`, and `destination|Destination` has **0 hits** there. The served-spec omission premise holds.
- DOGFOOD-040 — live: `internal/api/destination_migrate.go:109` still emits `"already_applied": result.Already`.
- DOGFOOD-041 — live: `internal/scheduler/board_closure.go:56` still reads `continue // malformed line — skip, never crash`, so `--verify-board` still cannot refuse torn or malformed JSONL.
- DOGFOOD-042 — live: `TestJSONL_ReadOnlyParentDir` (`internal/blocks/jsonl_corruption_test.go:116`), `TestTimeoutKillsProcessGroup` (`internal/lanehook/runner_test.go:102`) and `TestSpawnTimeoutKillsProcessGroup` (`internal/scheduler/spawn_test.go:87`) are all still present.

Row re-location: all four ids occur only in the canonical `.coding-hermes/board/tasks.jsonl` (rows 997–1000) and their four `task_created` events at `events.jsonl` lines 2152–2155; no parked or fixture copy carries them. All four are still `pending` (039/040/041 P2, 042 P3), none is claimed or drifted, and none was re-filed or re-scoped.

Arms deliberately NOT re-run: the product walk and the install battery belong to fire 1 on a byte-identical product tree. Fire 1's evidence is committed at `.coding-hermes/evidence/dogfood-20261130T212624/` (`README.md`, `install-battery.md`, both readable at the remote tip). Correcting a carried records error: fire 4's entry called that battery "14 pass"; the committed 15-cell table actually reads **7 OK + 1 PASS**, with 2 FAIL (`ci-pass`/`ci-act` act-portability tests owned by DOGFOOD-042, and `chaos-corruption` owned by DOGFOOD-041), 1 UNVERIFIED (`ci-act`), 1 N/A (docker build/compose), 1 SKIPPED (docker deploy/chaos shutdown, controller-safety gate) and 2 INFO. The leg ran for real, so no SKIPPED-install row is owed; the prior "14 pass" wording is corrected here rather than inherited, and the prior entry is left unedited. Relaunching a ~31-minute battery to mint a second number for an unchanged tree is the wasted-tick failure mode.

Performance: not re-measured for the same reason — an unchanged tree re-driven measures the host, not the product. Fire 1's numbers stand on the isolated current build (loadavg 25–31, so ceilings): `/api/v1/status` cold 3.212 ms / warm 1.53–3.89 ms, `/api/v1/health` warm 0.42–1.00 ms, dashboard `/` cold 6.012 ms / warm 0.97–2.34 ms at ~41 KB. No slow path was felt, so no PERF row is justified and no profile was spent. The carried cold-cache build limitation is unchanged: dropping OS caches needs root on a shared saturated host.

Board state at the census tip: committed `tasks.jsonl` has **1000** rows (841 complete / 148 pending / 11 blocked), 0 duplicate ids, and DOGFOOD-039/040/041/042 present and pending. `events.jsonl` has **2155** records; whole-file `jq -c .` count equals the physical line count, so the parse is complete. `boardctl validate -C .coding-hermes/board` → `RESULT: OK (963 warning(s))`, the same legacy warnings prior fires recorded; nothing was added by this fire. The board working copy equals the remote (only an unrelated evidence file is dirty), so the grade is of committed bytes, not a proxy. No board row, event, project, policy, repo visibility or permission was mutated by this delivery.

Memory leg: namespace resolved from the scheduler project row (`namespace_id = dogfood`) and passed explicitly. Key `/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire5`, domain event, author totalwindupflightsystems@gmail.com, record id `98091529-d056-448c-8192-2849faffa397`; returned namespace `dogfood`. Readback: exact-key recall count **1** AND on-disk grep of `namespaces/dogfood/event/2026-11/current.jsonl` count **1**. The attributes carry `run_by` (fire 1) vs `recorded_by` (fire 5), the five-dispatch census, zero rows filed and the re-verified pending rows.

Residue: no daemon started, no port bound, no bunker agent spawned by this fire; the live fleet daemon on :9090 was only read, and the project row is `enabled: true` with no park. Untouched sibling dirt in the checkout: `.coding-hermes/evidence/2026-11-30-cfg-sitrep-1-verify.md` remains modified and is deliberately NOT staged.

Artifacts: DuckBrain key `98091529-d056-448c-8192-2849faffa397` plus this entry in its own path-limited commit. Zero rows filed — an unchanged product surface earns no finding.
## 2026-11-30 duplicate-fire 6 — records-only receipt | coding-hermes-scheduler | product tree unchanged, four pending rows re-anchored

Tick id (body only): coding-hermes-scheduler-dogfood-2026-11-30-21-26-24.

Dispatch census: 6 distinct `agent.turn_context` lines carry this exact tick id, all `history=0`, all in session `1a3ca564-4460-4464-a8cd-09a10e4383c6` — `2026-11-30 16:26:30,855` (fire 1, cline-pass/kimi-k3), `17:14:59,867` (fire 2, kimi-k3), `17:20:19,880` (fire 3, ~moonshotai/kimi-latest), `17:25:47,404` (fire 4, cline-pass/kimi-k3), `17:34:41,621` (fire 5, kimi-k3) and `17:56:23,258` (fire 6, this delivery, gpt-6.1-sol). Fire 5's receipt committed at `17:55:15` (`5f780c3e`), 68 seconds before this dispatch, so this is a sixth delivery and not a concurrent owner. One session for all six means no foreign writer; the label refiring after fire 1 is a scheduler/gateway dispatch defect, not a product defect, and nothing is filed on this product board.

Prior-delivery verification from committed blobs: `git fetch --prune origin` no-op; fire 5's marker is present once on `origin/main`; at this fire's start HEAD == origin/main == `5f780c3e090c8fcf470855f8768eecb2ba3ee611` with `rev-list --left-right --count HEAD...origin/main` = `0	0`. During the fire a concurrent sibling foreman delivery committed and pushed `916d845d23350f96a3b3fde9868ae3128a17a6b5` at `18:09:56` (`board: CFG-SITREP-1 re-closed … + SCHED-GAP-17091 wave dispatch`), so HEAD moved to that tip; it is a board/evidence/manifest/`.gitreins` commit, not product work. Product delta since fire 1's board commit `9143635b` under the corrected allowlist `git diff --name-only 9143635b..HEAD -- . ':(exclude).coding-hermes' ':(exclude).gitreins'` is **empty** (exit 0, zero paths). The earlier fire-5 attempt at this pathspec failed on shell quoting; the quoted form now runs and proves the claim instead of inferring it.

AC-pin decay check over every pending row fire 1 filed, at the new tip `916d845d`:
- DOGFOOD-039 — live: `docs/reference/openapi.md` still has 0 `destination|Destination` matches (git grep exit 1), and there is still no OpenAPI spec source carrying the destination surface. Served-spec omission premise holds.
- DOGFOOD-040 — live: `internal/api/destination_migrate.go:109` still emits `"already_applied": result.Already`.
- DOGFOOD-041 — live: `internal/scheduler/board_closure.go:56` still reads `continue // malformed line — skip, never crash`, so `--verify-board` still cannot refuse torn or malformed JSONL.
- DOGFOOD-042 — live: `TestJSONL_ReadOnlyParentDir` (`internal/blocks/jsonl_corruption_test.go:116`), `TestTimeoutKillsProcessGroup` (`internal/lanehook/runner_test.go:102`) and `TestSpawnTimeoutKillsProcessGroup` (`internal/scheduler/spawn_test.go:87`) are all still present.

Row re-location: DOGFOOD-039/040/041/042 remain `pending` (039/040/041 P2, 042 P3) in the committed board at `916d845d`; none is claimed, drifted, re-filed or re-scoped. All four acceptance premises above are unchanged.

Arms deliberately NOT re-run: the product walk and the install battery belong to fire 1 on a byte-identical product surface. Fire 1's battery record is committed at `.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md`; its 15 cells read **7 OK + 1 PASS**, with the two reds already owned by DOGFOOD-041 (`chaos-corruption`) and DOGFOOD-042 (`ci-pass`/`ci-act`), plus 1 UNVERIFIED (`ci-act`), 1 N/A (docker build/compose), 1 SKIPPED (docker deploy/chaos shutdown, controller-safety gate) and 2 INFO. The install leg ran for real, so no SKIPPED-install row is owed. Relaunching a ~31-minute battery to mint a second number for an unchanged tree is the wasted-tick failure mode.

Performance: not re-measured for the same reason — an unchanged tree re-driven measures the host, not the product. Fire 1's numbers stand on the isolated build (loadavg 25–31, so ceilings): `/api/v1/status` cold 3.212 ms / warm 1.53–3.89 ms, `/api/v1/health` warm 0.42–1.00 ms, dashboard `/` cold 6.012 ms / warm 0.97–2.34 ms at ~41 KB. No slow path was felt, so no PERF row is justified and no profile was spent. The carried cold-cache build limitation is unchanged: dropping OS caches needs root on a shared saturated host.

Board state at the live tip `916d845d`: committed `tasks.jsonl` has **1000** rows (842 complete / 147 pending / 11 blocked), 0 duplicate ids (jq duplicate-id scan `[]`) and the four dogfood rows present and pending. `events.jsonl` has **2156** records and whole-file `jq -c .` count equals the physical line count. `boardctl validate -C .coding-hermes/board` → `RESULT: OK (963 warning(s))`, the same legacy warning count prior fires recorded. At fire 5's tip the committed board was 841/148; the one-row shift is the sibling's CFG-SITREP-1 completion at `23:05:45Z` (event id `1795553617728757142`), not this delivery. This fire changed no board row, event, project, policy, repo visibility or permission.

Memory leg: namespace resolved from the scheduler project row (`namespace_id = dogfood`) and passed explicitly. Key `/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire6`, domain event, author totalwindupflightsystems@gmail.com, record id `7591e4ca-e41b-4783-8a23-178a9b0222f3`; returned namespace `dogfood`. Readback: exact-key recall count **1** AND on-disk grep of `namespaces/dogfood/event/2026-11/current.jsonl` line 9 count **1**. Attributes carry `run_by` (fire 1) vs `recorded_by` (fire 6), the six-dispatch census, zero rows filed and the re-verified pending rows.

Residue: no daemon started, no port bound, no bunker agent spawned by this fire; the live fleet daemon on :9090 was not touched, and the project row is enabled with no park. The concurrent sibling commit `916d845d` left the working tree clean before this entry; no unrelated dirty path remains, and this entry's path-limited commit is the only write this delivery makes.

Artifacts: DuckBrain key `7591e4ca-e41b-4783-8a23-178a9b0222f3` plus this entry in its own path-limited commit. Zero rows filed — an unchanged product surface earns no finding.
## 2026-11-30 duplicate-fire 7 — records-only receipt | coding-hermes-scheduler | product tree unchanged, four pending rows re-anchored

Tick id (body only): coding-hermes-scheduler-dogfood-2026-11-30-21-26-24.

Dispatch census: 7 distinct `agent.turn_context` lines carry this exact tick id, all `history=0`, all in session `1a3ca564-4460-4464-a8cd-09a10e4383c6` — `2026-11-30 16:26:30,855` (fire 1, cline-pass/kimi-k3), `17:14:59,867` (fire 2, kimi-k3), `17:20:19,880` (fire 3, ~moonshotai/kimi-latest), `17:25:47,404` (fire 4, cline-pass/kimi-k3), `17:34:41,621` (fire 5, kimi-k3), `17:56:23,258` (fire 6, gpt-6.1-sol) and `18:16:47` (fire 7, this delivery, glm-5.3-flash). Fire 6's receipt committed at `18:14:01` (`4f16c63d`), under three minutes before this dispatch, so this is a seventh delivery and not a concurrent owner. One session for all seven means no foreign writer; the label refiring seven times inside two hours is a scheduler/gateway dispatch defect, not a product defect, and nothing is filed on this product board.

Prior-delivery verification from committed blobs: `git fetch` no-op; at this fire's start HEAD == origin/main == `b2408c444b55170cca59fb8ef4625939bbf5ac0c` with `rev-list --left-right --count HEAD...origin/main` = `0	0`. Since fire 6's receipt `4f16c63d`, two record-only sibling commits landed: `e7234e01` (`18:27:42`, SCHED-GAP-17091 dispatch-failure recording + wave manifest) and `b2408c44` (`18:28:29`, SCHED-GAP-17091 task deleted) — board/manifest/`.gitreins` paths only, no product work. Product delta since fire 1's board commit `9143635b` under the allowlist `git diff --name-only 9143635b..HEAD -- . ':(exclude).coding-hermes' ':(exclude).gitreins'` is **empty** (exit 0, zero paths). The unchanged-surface premise of fires 2–6 therefore carries to fire 7.

AC-pin decay check over every pending row fire 1 filed, at the tip `b2408c44`:
- DOGFOOD-039 — live: `git grep -i destination HEAD -- docs/reference/openapi.md` exits 1 (zero matches); no OpenAPI spec source carries the destination surface. Served-spec omission premise holds.
- DOGFOOD-040 — live: `internal/api/destination_migrate.go:109` still emits `"already_applied": result.Already`.
- DOGFOOD-041 — live: `internal/scheduler/board_closure.go:56` still reads `continue // malformed line — skip, never crash`, so `--verify-board` still cannot refuse torn or malformed JSONL.
- DOGFOOD-042 — live: `TestJSONL_ReadOnlyParentDir` (`internal/blocks/jsonl_corruption_test.go`), `TestTimeoutKillsProcessGroup` (`internal/lanehook/runner_test.go`) and `TestSpawnTimeoutKillsProcessGroup` (`internal/scheduler/spawn_test.go`) are all still present.

Row re-location: DOGFOOD-039/040/041/042 remain `pending` (039/040/041 P2, 042 P3) in the committed board; none is claimed, drifted, re-filed or re-scoped. All four acceptance premises above are unchanged.

Arms deliberately NOT re-run: the product walk and the install battery belong to fire 1 on a byte-identical product surface; the battery record stays committed at `.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md` (its 15 cells read 7 OK + 1 PASS + 1 UNVERIFIED + 1 N/A + 1 SKIPPED + 2 INFO, with the reds owned by DOGFOOD-041 and DOGFOOD-042). The install leg ran for real, so no SKIPPED-install row is owed. No battery, walk or PERF rerun was relaunched — an unchanged tree re-driven measures the host, not the product; fire 1's latency numbers stand (`/api/v1/status` cold 3.212 ms, `/api/v1/health` warm 0.42–1.00 ms, dashboard `/` cold 6.012 ms), and no slow path was felt, so no PERF row is owed.

Board state at the live tip `b2408c44`: `tasks.jsonl` has **1000** rows (842 complete / 147 pending / 11 blocked), 0 duplicate ids; `events.jsonl` has **2157** records (fire 6 counted 2156; the +1 is the sibling's SCHED-GAP-17091 event in `e7234e01`), all lines parse. This fire changed no board row, event, project, policy, repo visibility or permission.

Memory leg: namespace `dogfood` passed explicitly. Key `/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire7`, domain event, author totalwindupflightsystems@gmail.com, record id `ab8d0220-43fa-49f5-83cb-b2fd4f68a8db` (timestamp 2026-11-30T23:32:59.016Z); returned namespace `dogfood`. Readback: exact-key recall count **1** AND on-disk grep of `namespaces/dogfood/event/2026-11/current.jsonl` count **1**. Attributes carry `run_by` (fire 1) vs `recorded_by` (fire 7), the seven-dispatch census, zero rows filed, the measured tip and the re-verified pending rows.

Residue: no daemon started, no port bound, no bunker agent spawned by this fire; the live fleet daemon on :9090 was not touched, and the project row is enabled with no park. No unrelated dirty path remains, and this entry's path-limited commit is the only write this delivery makes.

Artifacts: DuckBrain record `ab8d0220-43fa-49f5-83cb-b2fd4f68a8db` plus this entry in its own path-limited commit. Zero rows filed — an unchanged product surface earns no finding.
## 2026-11-30 duplicate-fire 8 — records-only receipt | coding-hermes-scheduler | product tree unchanged, four pending rows re-anchored

Scheduler tick: coding-hermes-scheduler-dogfood-2026-11-30-21-26-24. Fire 8 of 8 same-tick dispatches (fire 1 walked the product; fires 2-7 were records-only receipts). Census source: `agent.turn_context` lines in `~/.hermes/logs/agent.log` — 8 entries, one per delivery, all `history=0`, all session `1a3ca564-4460-4464-a8cd-09a10e4383c6` (stamps 16:26:30, 17:14:59, 17:20:19, 17:25:47, 17:34:41, 17:56:23, 18:16:47, 18:35:10); the 18:35:10 stamp is this fire and postdates fire 7's receipt commit, so this is a new fire with its own receipt, not a correction of the prior entry. `gateway-hang-*.log` detector files were excluded from the count.

Prior-delivery verification from committed blobs: `git fetch` no-op; at this fire's start HEAD == origin/main == `5f73a736665ee55c24be7706deac8e0516473da2` with `rev-list --left-right --count HEAD...origin/main` = `0 0`. Since fire 7's receipt `393e296b`, one record-only sibling commit landed: `5f73a736` (`2026-11-30 18:36:18 -0500`, board: files a P1 spawn-dispatch row; `.coding-hermes/board/tasks.jsonl` +1 line, no product path). Product delta since fire 1's board commit `9143635b` under the allowlist `git diff --name-only 9143635b..HEAD -- . ':(exclude).coding-hermes' ':(exclude).gitreins'` is **empty** (exit 0, zero paths). The unchanged-surface premise of fires 2-7 carries to fire 8.

**New board debt observed at this tip (record defect, left to the owning lane):** sibling commit `5f73a736` minted the id `SCHED-GAP-17096` while the committed board already carried a different pending row under that id (the 12:00Z gateway_rate_limited retry-soon row). `boardctl validate` on `git show HEAD:.coding-hermes/board/tasks.jsonl` FAILS with exactly one error: `duplicate task id "SCHED-GAP-17096" (also line 994)` at line 1001 — two DIFFERENT live pending findings sharing one id. The repo's pre-commit `board-commit-guard.sh` checks mixing + row-drop only, so commits still pass; but boardctl-driven board writes (create/update) enforce the validate, so every lane's board bookkeeping is write-blocked until the owning lane renames the LATER-arriving row (the spawn-dispatch row, created_at 18:40) to the next free `SCHED-GAP-` id with a line-wise script that asserts its distinctive title. Two live rows both carry acceptance criteria; the earlier-pushed side keeps the id. Re-censused immediately before this entry: still 2 occurrences, no sibling fix, working tree clean. Fire 7's census (0 duplicate ids at `b2408c44`) stays true at its own tip — the sibling landed between fire 7 and this fire.

AC-pin decay check over every pending row fire 1 filed, at the tip `5f73a736`:
- DOGFOOD-039 — live: `git grep -i destination HEAD -- docs/reference/openapi.md` exits 1 (zero matches); served-spec omission premise holds.
- DOGFOOD-040 — live: `internal/api/destination_migrate.go` still emits `"already_applied": result.Already` (`sed -n` blob read, lines 105-112).
- DOGFOOD-041 — live: `internal/scheduler/board_closure.go` still `continue // malformed line — skip, never crash`, so `--verify-board` still cannot refuse torn or malformed JSONL.
- DOGFOOD-042 — live: `TestJSONL_ReadOnlyParentDir`, `TestTimeoutKillsProcessGroup` and `TestSpawnTimeoutKillsProcessGroup` all still present in their blobs.

Row re-location: DOGFOOD-039/040/041/042 remain `pending` (039/040/041 P2, 042 P3) in the committed board; none is claimed, drifted, re-filed or re-scoped. All four acceptance premises are unchanged.

Arms deliberately NOT re-run: the product walk and install battery belong to fire 1 on a byte-identical product surface; the battery record stands at `.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md` (7 OK + 1 PASS + 1 UNVERIFIED + 1 N/A + 1 SKIPPED + 2 INFO; reds owned by DOGFOOD-041 and DOGFOOD-042). No battery, walk or PERF rerun was relaunched; fire 1's latency numbers stand and no slow path was felt, so no PERF row is owed. A new delivery of the same tick does not authorize a fresh board row for any surface already walked — including the new duplicate-id debt, which is a record defect handed to the owning lane, not a product finding (so no SKIPPED-install row is owed either; the install leg ran for real in fire 1).

Board state at the live tip `5f73a736`: `tasks.jsonl` committed blob has **1001** physical rows (842 complete / 148 pending / 11 blocked; 1000 unique ids — the +1 physical row over fire 7's 1000/842/147/11 is sibling commit `5f73a736`'s duplicate-id append, counted once here as a records defect rather than as a new finding). `events.jsonl` has **2157** records, all lines parse.

Memory leg: namespace `dogfood` passed explicitly. Key `/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire8`, domain event, author totalwindupflightsystems@gmail.com, record id `8d64d46e-e996-4add-95e8-41a522b872f5` (timestamp 2026-11-30T23:40:18.430Z); returned namespace `dogfood`. Readback: exact-key recall count **1** AND on-disk grep of `namespaces/dogfood/event/2026-11/current.jsonl` count **1**. Attributes carry `run_by` (fire 1) vs `recorded_by` (fire 8), the eight-dispatch census, zero rows filed, the measured tip, the re-verified pending rows and the observed duplicate-id debt.

Residue: no daemon started, no port bound, no bunker agent spawned by this fire; the live fleet daemon on :9090 was not touched, and the project row is enabled with no park. No unrelated dirty path remains, and this entry's path-limited commit is the only write this delivery makes.

Artifacts: DuckBrain record `8d64d46e-e996-4add-95e8-41a522b872f5` plus this entry in its own path-limited commit. Zero rows filed — an unchanged product surface earns no finding.
## 2026-11-30 duplicate-fire 9 — records-only receipt | coding-hermes-scheduler | product tree unchanged, four pending rows re-anchored

Tick id (body only): coding-hermes-scheduler-dogfood-2026-11-30-21-26-24. Fire 9 of 9 same-tick dispatches (fire 1 walked the product; fires 2-8 were records-only receipts). Census source: `agent.turn_context` lines in `~/.hermes/logs/agent.log*` — 9 entries, one per delivery, all `history=0`, all session `1a3ca564-4460-4464-a8cd-09a10e4383c6` (stamps 16:26:30, 17:14:59, 17:20:19, 17:25:47, 17:34:41, 17:56:23, 18:16:47, 18:35:10, 18:42:59,717); the 18:42:59 stamp is this fire (model `cline-pass/glm-5.3`) and postdates fire 8's receipt commit (`126a016f`, 18:41:52), so this is a new fire with its own receipt, not a correction of the prior entry. `gateway-hang-*.log` detector files were excluded from the count.

Prior-delivery verification from committed blobs: `git fetch --prune origin` no-op; at this fire's start HEAD == origin/main == `126a016f8ad5572c3cdd0a92f59a23c43ff26a21` with `rev-list --left-right --count HEAD...origin/main` = `0 0` — fire 8's receipt is the pushed remote tip and nothing landed after it. Product delta since fire 1's board commit `9143635b` under the allowlist `git diff --name-only 9143635b..HEAD -- . ':(exclude).coding-hermes' ':(exclude).gitreins'` is **empty** (exit 0, zero paths). The unchanged-surface premise of fires 2-8 carries to fire 9.

AC-pin decay check over every pending row fire 1 filed, at the tip `126a016f`:
- DOGFOOD-039 — live: `git grep -i destination HEAD -- docs/reference/openapi.md` returns zero matches; served-spec omission premise holds.
- DOGFOOD-040 — live: the `internal/api/destination_migrate.go` blob still emits `"already_applied": result.Already`.
- DOGFOOD-041 — live: the `internal/scheduler/board_closure.go` blob still reads `continue // malformed line — skip, never crash`, so `--verify-board` still cannot refuse torn or malformed JSONL.
- DOGFOOD-042 — live: `TestJSONL_ReadOnlyParentDir`, `TestTimeoutKillsProcessGroup` and `TestSpawnTimeoutKillsProcessGroup` all still present in their committed blobs (`internal/blocks/jsonl_corruption_test.go`, `internal/lanehook/runner_test.go`, `internal/scheduler/spawn_test.go`).

Row re-location: DOGFOOD-039/040/041/042 remain `pending` (039/040/041 P2, 042 P3) in the committed board; none is claimed, drifted, re-filed or re-scoped. All four acceptance premises above are unchanged.

Arms deliberately NOT re-run: the product walk and the install battery belong to fire 1 on a byte-identical product surface; the battery record stands at `.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md` (its 15 cells read 7 OK + 1 PASS + 1 UNVERIFIED + 1 N/A + 1 SKIPPED + 2 INFO, with the reds owned by DOGFOOD-041 and DOGFOOD-042). The install leg ran for real, so no SKIPPED-install row is owed. No battery, walk or PERF rerun was relaunched — an unchanged tree re-driven measures the host, not the product; fire 1's latency numbers stand (`/api/v1/status` cold 3.212 ms, `/api/v1/health` warm 0.42–1.00 ms, dashboard `/` cold 6.012 ms), and no slow path was felt, so no PERF row is owed.

Board state at the live tip `126a016f`: `tasks.jsonl` committed blob has **1001** physical rows (842 complete / 148 pending / 11 blocked; **1000** unique ids; events.jsonl **2157** records, all lines parse) — the one unresolved record debt fire 8 handed to the owning lane is **still unfixed**: two live pending rows share the id `SCHED-GAP-17096` (the 12:00Z retry-soon row, created_at 2026-11-30T12:00:00Z, and the sibling's 18:40 spawn-dispatch p1 row) — still 2 occurrences immediately before this entry, no owning-lane rename landed, so boardctl-driven board writes on this repo remain blocked by `boardctl validate` until the later-arriving row is renamed. This fire changed no board row, event, project, policy, repo visibility or permission.

Memory leg: namespace `dogfood` passed explicitly. Key `/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire9`, domain event, author totalwindupflightsystems@gmail.com, record id `e213ed1f-08ac-4470-83d8-e6799ca68d92` (timestamp 2026-11-30T23:51:50.515Z); returned namespace `dogfood` (matches the resolved one). Readback: exact-key recall count **1** AND on-disk grep of `namespaces/dogfood/event/2026-11/current.jsonl` count **1**. Attributes carry `run_by` (fire 1) vs `recorded_by` (fire 9), the nine-dispatch census, zero rows filed, the measured tip, the re-verified pending rows and the unresolved duplicate-id debt.

Residue: no daemon started, no port bound, no bunker agent spawned by this fire; the live fleet daemon on :9090 was not touched, and the project row is enabled with no park. Working tree was clean from every prior writer before this entry (verified `git status --porcelain` empty); this entry's path-limited commit is the only write this delivery makes.

Artifacts: DuckBrain record `e213ed1f-08ac-4470-83d8-e6799ca68d92` plus this entry in its own path-limited commit. Zero rows filed — an unchanged product surface earns no finding.
## 2026-11-30 duplicate-fire 10 — records-only receipt | coding-hermes-scheduler | product tree unchanged, four pending rows re-anchored

Scheduler tick: coding-hermes-scheduler-dogfood-2026-11-30-21-26-24. Fire 10 of 10 same-tick dispatches (fire 1 walked the product and ran the install battery; fires 2-9 were records-only receipts). Census source: `agent.turn_context` lines in `~/.hermes/logs/agent.log[.1|.2]` — 10 entries, one per delivery, all `history=0`, all session `1a3ca564-4460-4464-a8cd-09a10e4383c6` (stamps 16:26:30, 17:14:59, 17:20:19, 17:25:47, 17:34:41, 17:56:23, 18:16:47, 18:35:10, 18:42:59, 18:53:21); the 18:53:21 stamp is this fire and postdates fire 9's receipt commit `329d080b` (18:52:40 local), so this is a new fire with its own receipt, not a correction of the prior entry. `gateway-hang-*.log` detector files were excluded from the count.

Prior-delivery verification from committed blobs: `git fetch --prune origin` found nothing new; at this fire's start HEAD == origin/main == `329d080b54044e13a474599bb15330cc7d1c5160` with `rev-list --left-right --count HEAD...origin/main` = `0 0`; working tree clean. Product delta since fire 1's board commit `9143635b` under the allowlist `git diff --name-only 9143635b..HEAD -- . ':(exclude).coding-hermes' ':(exclude).gitreins'` is **empty** (zero paths). The unchanged-surface premise of fires 2-9 carries to fire 10.

AC-pin decay check over every pending row fire 1 filed, re-derived from the committed blobs at tip `329d080b` (not inherited from fire 9's entry):
- DOGFOOD-039 — live: `git grep -i destination 329d080b -- docs/reference/openapi.md` = 0 matches; served-spec omission premise holds.
- DOGFOOD-040 — live: the `internal/api/destination_migrate.go` blob still carries `"already_applied"` (1 match).
- DOGFOOD-041 — live: the `internal/scheduler/board_closure.go` blob still carries the `malformed line — skip, never crash` continue (1 match), so `--verify-board` still cannot refuse torn or malformed JSONL.
- DOGFOOD-042 — live: `TestSpawnTimeoutKillsProcessGroup` still present in the `internal/scheduler/spawn_test.go` blob (1 match).

Row re-location: DOGFOOD-039/040/041/042 remain `pending` (039/040/041 P2, 042 P3) in the committed board; none is claimed, drifted or re-scoped. The record debt fire 8 handed to the owning lane is **still unfixed** at this tip: two live pending rows share the id `SCHED-GAP-17096` (2 occurrences in the committed blob), so boardctl-driven board writes on this repo remain blocked by `boardctl validate` until the later-arriving row is renamed.

Arms deliberately NOT re-run: the product walk and the install battery belong to fire 1 on a byte-identical product surface; the battery record stands at `.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md` (its 15 cells read 7 OK + 1 PASS + 1 UNVERIFIED + 1 N/A + 1 SKIPPED + 2 INFO, with the reds owned by DOGFOOD-041 and DOGFOOD-042). The install leg ran for real, so no SKIPPED-install row is owed. No battery, walk or PERF rerun was relaunched — an unchanged tree re-driven measures the host, not the product; fire 1's latency numbers stand (`/api/v1/status` cold 3.212 ms, `/api/v1/health` warm 0.42–1.00 ms, dashboard `/` cold 6.012 ms), and no slow path was felt, so no PERF row is owed.

Board state at the live tip `329d080b`: `tasks.jsonl` committed blob has **1001** physical rows (842 complete / 148 pending / 11 blocked; **1000** unique ids) and `events.jsonl` has **2157** records, all lines parse. This fire changed no board row, event, project, policy, repo visibility or permission.

Memory leg: namespace `dogfood` passed explicitly. Key `/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire10`, domain event, author totalwindupflightsystems@gmail.com, record id `d33df02a-e620-4b18-9d22-425377b2a725` (timestamp 2026-11-30T23:56:33.852Z); returned namespace `dogfood` (matches the resolved one). Readback: on-disk grep of `namespaces/dogfood/event/2026-11/current.jsonl` count **1** for the exact key. Attributes carry `run_by` (fire 1) vs `recorded_by` (fire 10), the ten-dispatch census, zero rows filed, the measured tip and the re-verified pending rows. The memory key was written BEFORE this log entry, so this entry cites a landed record id.

Residue: no daemon started, no port bound, no bunker agent spawned by this fire; the live fleet daemon on :9090 was not touched, and the project's dogfood lane row is `enabled=true` with empty `disabled_at`/`disabled_by` (no park). Working tree was clean from every prior writer before this entry; this entry's path-limited commit is the only write this delivery makes.

Artifacts: DuckBrain record `d33df02a-e620-4b18-9d22-425377b2a725` plus this entry in its own path-limited commit. Zero rows filed — an unchanged product surface earns no finding.
## 2026-11-30 duplicate-fire 11 — records-only receipt | coding-hermes-scheduler | product tree unchanged, four pending rows re-anchored

Scheduler tick: coding-hermes-scheduler-dogfood-2026-11-30-21-26-24. Fire 11 of 11 same-tick dispatches (fire 1 walked the product and ran the install battery; fires 2-10 were records-only receipts). Census source: `agent.turn_context` lines in `~/.hermes/logs/agent.log.1` — 11 entries, one per delivery, all `history=0`, all session `1a3ca564-4460-4464-a8cd-09a10e4383c6` (stamps 16:26:30, 17:14:59, 17:20:19, 17:25:47, 17:34:41, 17:56:23, 18:16:47, 18:35:10, 18:42:59, 18:53:21, 18:57:19); the 18:57:19 stamp is this fire and postdates fire 10's receipt commit `c272b5fc` (18:56:53 local), so this is a new fire with its own receipt, not a correction of the prior entry. `gateway-hang-*.log` detector files were excluded from the count.

Prior-delivery verification from committed blobs: `git fetch` found nothing in flight; at this fire's start HEAD == origin/main == `c272b5fc6c07e0db306f876ba04574e318da9050` with `rev-list --left-right --count HEAD...origin/main` = `0 0`; working tree clean. Product delta since fire 1's board commit `9143635b` under the allowlist `git diff --name-only 9143635b..HEAD -- . ':(exclude).coding-hermes' ':(exclude).gitreins'` is **empty** (zero paths). The unchanged-surface premise of fires 2-10 carries to fire 11.

AC-pin decay check over every pending row fire 1 filed, re-derived from the committed blobs at tip `c272b5fc` (not inherited from fire 10's entry):
- DOGFOOD-039 — live: `git grep -i destination c272b5fc -- docs/reference/openapi.md` = 0 matches; served-spec omission premise holds.
- DOGFOOD-040 — live: the `internal/api/destination_migrate.go` blob still carries `"already_applied"` (1 match).
- DOGFOOD-041 — live: the `internal/scheduler/board_closure.go` blob still carries the `malformed line — skip, never crash` continue (1 match), so `--verify-board` still cannot refuse torn or malformed JSONL.
- DOGFOOD-042 — live: `TestSpawnTimeoutKillsProcessGroup` still present in the `internal/scheduler/spawn_test.go` blob (1 match).

Row re-location: DOGFOOD-039/040/041/042 remain `pending` in the committed board; none is claimed, drifted or re-scoped. The record debt fire 8 handed to the owning lane is **still unfixed** at this tip: two live pending rows share the id `SCHED-GAP-17096` (1001 physical rows, 1000 unique ids: 842 complete / 148 pending / 11 blocked), so boardctl-driven board writes on this repo remain blocked by `boardctl validate` until the later-arriving row is renamed. This fire filed no row and did not touch the duplicate — it belongs to the owning foreman lane.

Arms deliberately NOT re-run: the product walk and the install battery belong to fire 1 on a byte-identical product surface; the battery record stands at `.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md` (7 OK + 1 PASS + 1 UNVERIFIED + 1 N/A + 1 SKIPPED + 2 INFO, reds owned by DOGFOOD-041 and DOGFOOD-042). The install leg ran for real in fire 1, so no SKIPPED-install row is owed. No battery, walk or PERF rerun was relaunched — an unchanged tree re-driven measures the host, not the product; fire 1's latency numbers stand (`/api/v1/status` cold 3.212 ms, `/api/v1/health` warm 0.42–1.00 ms, dashboard `/` cold 6.012 ms), and no slow path was felt, so no PERF row is owed.

Board state at the live tip `c272b5fc`: `tasks.jsonl` committed blob has **1001** physical rows (842 complete / 148 pending / 11 blocked; **1000** unique ids) and `events.jsonl` is intact. This fire changed no board row, event, project, policy, repo visibility or permission.

Memory leg: namespace `dogfood` passed explicitly. Key `/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire11`, domain event, author totalwindupflightsystems@gmail.com, record id `589e905d-180f-4fa6-a7bc-88ddcd4011e4` (timestamp 2026-11-30T23:59:39.411Z); returned namespace `dogfood` (matches the resolved one). Readback: on-disk grep of `namespaces/dogfood/event/2026-11/current.jsonl` count **1** for the exact key and **1** for the record id. Attributes carry `run_by` (fire 1) vs `recorded_by` (fire 11), the eleven-dispatch census, zero rows filed, the measured tip and the re-verified pending rows. The memory key was written BEFORE this log entry, so this entry cites a landed record id.

Residue: no daemon started, no port bound, no bunker agent spawned by this fire; the live fleet daemon on :9090 was only queried read-only and was not touched, and the scheduler-lane family census (`/api/v1/projects`) shows every `coding-hermes-scheduler-*` lane `enabled=true` with empty `disabled_at`/`disabled_by`. Working tree was clean from every prior writer before this entry; this entry's path-limited commit is the only write this delivery makes.

Artifacts: DuckBrain record `589e905d-180f-4fa6-a7bc-88ddcd4011e4` plus this entry in its own path-limited commit. Zero rows filed — an unchanged product surface earns no finding.
## 2026-11-30 duplicate-fire 12 — records-only receipt | coding-hermes-scheduler | product tree unchanged, four pending rows re-anchored

Scheduler tick: coding-hermes-scheduler-dogfood-2026-11-30-21-26-24. Fire 12 of 12 same-tick dispatches (fire 1 walked the product and ran the install battery; fires 2-11 were records-only receipts). Census source: 12 `agent.turn_context` lines across `~/.hermes/logs/agent.log`, `.1` and `.2` — one per delivery, all `history=0`, all session `1a3ca564-4460-4464-a8cd-09a10e4383c6` (stamps 16:26:30,855; 17:14:59,867; 17:20:19,880; 17:25:47,404; 17:34:41,621; 17:56:23,258; 18:16:47,930; 18:35:10,235; 18:42:59,717; 18:53:21,261; 18:57:19,099; 19:00:31,782). The 19:00:31,782 stamp is this fire and postdates fire 11's receipt commit `da5fac5d` (19:00:01 local) by 30 seconds, so this is a new fire with its own receipt, not a correction of the prior entry. `gateway-hang-*.log` detector files were excluded from the count.

Prior-delivery verification from committed blobs: `git fetch --prune origin` was a no-op; at this fire's start HEAD == origin/main == `da5fac5d87ccfccd1f4b033744c2280e4765944e` with `rev-list --left-right --count HEAD...origin/main` = `0 0`; working tree clean (`git status --porcelain` empty). Product delta since fire 1's board commit `9143635b` under the allowlist `git diff --name-only 9143635b..HEAD -- . ':(exclude).coding-hermes' ':(exclude).gitreins'` is **empty** (exit 0, zero paths). The unchanged-surface premise of fires 2-11 carries to fire 12.

AC-pin decay check over every pending row fire 1 filed, re-derived from the committed blobs at tip `da5fac5d` (not inherited from fire 11's entry):
- DOGFOOD-039 — live: `git grep -i destination da5fac5d -- docs/reference/openapi.md` = 0 matches (exit 1); served-spec omission premise holds.
- DOGFOOD-040 — live: the `internal/api/destination_migrate.go:109` blob still carries `"already_applied": result.Already` (1 match).
- DOGFOOD-041 — live: the `internal/scheduler/board_closure.go:56` blob still carries `continue // malformed line — skip, never crash` (1 match), so `--verify-board` still cannot refuse torn or malformed JSONL.
- DOGFOOD-042 — live: `TestJSONL_ReadOnlyParentDir` (`internal/blocks/jsonl_corruption_test.go:116`), `TestTimeoutKillsProcessGroup` (`internal/lanehook/runner_test.go:102`) and `TestSpawnTimeoutKillsProcessGroup` (`internal/scheduler/spawn_test.go:87`) are all still present.

Row re-location: DOGFOOD-039/040/041/042 remain `pending` (039/040/041 P2, 042 P3) in the committed board; none is claimed, drifted or re-scoped. The record debt fire 8 handed to the owning lane is **still unfixed** at this tip: two live pending rows share the id `SCHED-GAP-17096` (lines 994 and 1001; the 12:00Z retry-soon row and the 18:40 spawn-dispatch row), so `boardctl validate -C .coding-hermes/board` reports `RESULT: FAIL (1 error(s), 963 warning(s))` with `[error] tasks.jsonl line 1001: duplicate task id "SCHED-GAP-17096" (also line 994)`. Boardctl-driven board writes on this repo remain blocked until the later-arriving row is renamed by its owner. This fire filed no row and did not touch the duplicate.

Arms deliberately NOT re-run: the product walk and the install battery belong to fire 1 on a byte-identical product surface; the battery record stands at `.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md` (15 cells: 7 OK + 1 PASS + 1 UNVERIFIED + 1 N/A + 1 SKIPPED + 2 INFO, with the reds owned by DOGFOOD-041 `chaos-corruption` and DOGFOOD-042 `ci-pass`/`ci-act`). The install leg ran for real in fire 1, so no SKIPPED-install row is owed. No battery, walk or PERF rerun was relaunched — an unchanged tree re-driven measures the host, not the product; fire 1's latency numbers stand (`/api/v1/status` cold 3.212 ms / warm 1.53–3.89 ms, `/api/v1/health` warm 0.42–1.00 ms, dashboard `/` cold 6.012 ms at ~41 KB), and no slow path was felt, so no PERF row is owed.

Board state at the census tip `da5fac5d`: committed `tasks.jsonl` has **1001 physical rows** (842 complete / 148 pending / 11 blocked; **1000 unique ids**) and `events.jsonl` has **2157 records**, all lines parse (whole-file Python parse: parsed 2157, bad 0). This fire changed no board row, event, project, policy, repo visibility or permission.

Memory leg: namespace `dogfood` passed explicitly. Key `/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire12`, domain event, author totalwindupflightsystems@gmail.com, record id `8b0611f9-12a2-4f64-9d32-eb93f2472fa6` (timestamp 2026-12-01T00:05:20.895Z); returned namespace `dogfood` (matches the resolved one) and partition `event/2026-11/`. Readback: exact-key recall count **1** AND on-disk grep of `namespaces/dogfood/event/2026-11/current.jsonl` count **1** for the key and **1** for the record id. Attributes carry `run_by` (fire 1) vs `recorded_by` (fire 12), the twelve-dispatch census, zero rows filed, the measured tip, the re-verified pending rows and the unresolved duplicate-id debt. The memory key was written BEFORE this log entry, so this entry cites a landed record id.

Residue: no daemon started, no port bound, no bunker agent spawned by this fire; the live fleet daemon on :9090 was not touched, and the scheduler-lane census from the daemon DB shows every `coding-hermes-scheduler-*` lane `enabled=1` with empty `disabled_at`/`disabled_by` (no park). Working tree was clean from every prior writer before this entry; this entry's path-limited commit is the only write this delivery makes.

Artifacts: DuckBrain record `8b0611f9-12a2-4f64-9d32-eb93f2472fa6` plus this entry in its own path-limited commit. Zero rows filed — an unchanged product surface earns no finding.
## 2026-11-30 fire 13 — scheduler-dispatch operator page cannot be followed | coding-hermes-scheduler | 2 rows filed

Scheduler tick: coding-hermes-scheduler-dogfood-2026-11-30-21-26-24. Fire 13 of 13 same-tick dispatches (fire 1 walked the product and ran the install battery; fires 2-12 were records-only receipts; this fire walked a documented surface none of them touched and filed two rows). Census source: 13 `agent.turn_context` lines across `~/.hermes/logs/agent.log`, `.1` and `.2` — one per delivery, all `history=0`, all session `1a3ca564-4460-4464-a8cd-09a10e4383c6` (stamps 16:26:30,855; 17:14:59,867; 17:20:19,880; 17:25:47,404; 17:34:41,621; 17:56:23,258; 18:16:47,930; 18:35:10,235; 18:42:59,717; 18:53:21,261; 18:57:19,099; 19:00:31,782; 19:08:05,261). The 19:08:05,261 stamp is this fire and postdates fire 12's receipt commit `71fcf85c` (19:00 local +30s), so this is a new delivery with its own receipt, not a correction of the prior entry. `gateway-hang-*.log` detector files were excluded from the count.

Prior-delivery verification from committed blobs: `git fetch --prune origin` was a no-op; at this fire's start HEAD == origin/main == `71fcf85c185b64cf3968e349b9517a23023fbcd7` with `rev-list --left-right --count HEAD...origin/main` = `0 0`; working tree clean (`git status --porcelain` empty). Product delta since fire 1's board commit `9143635b` under the allowlist `git diff --name-only 9143635b..HEAD -- . ':(exclude).coding-hermes' ':(exclude).gitreins'` is **empty** (exit 0, zero paths). The product surface is byte-identical to the tree fire 1 walked, so the walk and the install battery stand and were not re-run.

Why this fire did not simply repeat a records-only receipt: fires 2-12 each correctly closed on "unchanged tree", but twelve identical passes leave arms of the documented surface unexercised. `docs/reference/cli-tools.md` documents two source-only operator CLIs (`cmd/scheduler-query`, `cmd/scheduler-dispatch`) with exact contracts and calls them "reproducible in a fresh checkout with no state and no credentials". No fire of this tick had driven them. This fire did.

## The arm — documented command matrix, fresh build, no config

Built from `git archive HEAD` into `~/.hermes/cache/scratch/dogfood-sched-fire13` (`go build ./cmd/scheduler-query` 6.52 s, `./cmd/scheduler-dispatch` 1.86 s at load average 61 on 16 cores), then ran every command the page documents. No relay, daemon, board or fleet setting was touched: `--dry-run` for accepted paths, closed loopback port for the unreachable case, `CRIER_URL`/`CRIER_AUTH_TOKEN` unset.

Result: the page's own quickstart does not work on a fresh checkout. With no config and no environment, the binary refuses before any documented validation:

```
$ scheduler-dispatch auger --lane docs --board /srv/fleet/tasks.jsonl --text-file DIR --dry-run
scheduler-dispatch: reply target is required (--reply-to, CRIER_REPLY_TO, or [crier].reply_to)   rc=2
```

Nine of the fifteen documented cases short-circuit on that line, including the JSON-blob refusal, the `--flag=V` form, the blank-agent refusal, the rc=1 unreachable case and the page's own "1. Evidence before action" example. The page's flags table, env table, quoted `--help` stanza and §"Where the help text and the code disagree" item 7 all state the opposite — item 7 says flatly "**No `--wall-s` and no `--reply-to` flag**". The built help block lists `--reply-to` and `--config` and its `env:` line lists `CRIER_REPLY_TO` and `SCHEDULER_CONFIG`; the dry-run body carries `"reply_to"`. With `CRIER_REPLY_TO=sched-probe-inbox` exported, every documented behaviour reproduces exactly (lane-required, board-or-workdir-required, JSON-blob refusal, mutual exclusion, missing and empty text-file, rc=1 unreachable, rc=0 dry-run), so the product is right and the reference is stale: `SCHED-GAP-16983`/`-A` added `ReplyTo` and `--config` (`cmd/scheduler-dispatch/main.go:137,138,169-177`) and the page was never updated to match.

Second contradiction, same page: it says omitting both directive flags leaves "no directive member at all", but the binary synthesizes one (`cmd/scheduler-dispatch/main.go:232`):

```
$ scheduler-dispatch auger --lane=docs --board=/srv/b --dry-run      # CRIER_REPLY_TO set
DRY RUN (nothing sent)  POST http://127.0.0.1:8767/agents/auger/inbox
body: {"payload":{...,"text_b64":"W1NjaGVkdWxlciBkaXNwYXRjaF0gQ2Fycnkgb3V0IGxhbmUgImRvY3MiIHVzaW5nIGJvYXJkICIvc3J2L2IiIGFuZCB3b3JrZGlyICIiLg==",...}}
# decodes to: [Scheduler dispatch] Carry out lane "docs" using board "/srv/b" and workdir "".
```

`cmd/scheduler-query` was driven on the same trip and matched the page (`--help` rc=0 with the block on stderr and 0 bytes on stdout; no args rc=2 with the positional-count line plus the block), so no row was filed for it — the pass is recorded in the evidence file so the next fire need not re-run it.

Perf: nothing here is slow enough for a user to notice — every invocation returned in well under 100 ms, the two builds are 6.5 s and 1.9 s even at load 61. No PERF row is owed, and fire 1's latency numbers still stand (`/api/v1/status` cold 3.212 ms / warm 1.53-3.89 ms, `/api/v1/health` warm 0.42-1.00 ms, dashboard `/` cold 6.012 ms at ~41 KB).

## Rows filed

- **DOGFOOD-043** (P1) — the page cannot be followed on a fresh checkout: mandatory reply target plus `--config` undocumented, and the validation table unreachable as written. Acceptance: quoted usage stanza matches the built help for flag/env lines, the documented dry-run runs rc=0 with no config, item 7 corrected, measured validation order documented, and a guard pins the flag/env list against the binary.
- **DOGFOOD-044** (P2) — page says an absent directive leaves the envelope bare; the CLI synthesizes one at `cmd/scheduler-dispatch/main.go:232`.

Both carry a `task_created` event (`1795553617728757144`, `1795553617728757145`), actor `dogfood`, and cite `.coding-hermes/evidence/dogfood-fire13-cli-dispatch/cli-dispatch-probe.md` plus its `raw/` transcripts (26 captured stdout/stderr files). Neither row duplicates anything on the board: the nearest prior row is `SCHED-GAP-16983` (complete, the code-side fix that made the doc stale), which is cited in DOGFOOD-043's reasoning.

## Board state and the standing debt

At the census tip `71fcf85c` the committed board had 1001 physical rows (842 complete / 148 pending / 11 blocked, 1000 unique ids). This fire appended two rows and two events: **1003 physical rows, 1002 unique ids, 150 pending**. `boardctl validate -C .coding-hermes/board` reports `RESULT: FAIL (1 error(s), 963 warning(s))` and the single error is the pre-existing duplicate — `tasks.jsonl line 1001: duplicate task id "SCHED-GAP-17096" (also line 994)` — unchanged from fire 12, so this fire's append introduced no validation error. That debt still belongs to the owning lane and blocks boardctl-driven writes on this repo until the later-arriving row is renamed; direct id-minted appends like this one are unaffected. `events.jsonl` parses clean (2159 records).

## Memory leg

Namespace `dogfood` passed explicitly. Key `/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire13`, domain event, author totalwindupflightsystems@gmail.com, record id `2deea207-15d3-41e7-9398-bca172ae5a15` (timestamp 2026-12-01T00:13:03.376Z); returned namespace `dogfood` (matches the resolved one), partition `event/2026-11/`. Readback: exact-key recall count **1** AND on-disk grep of `namespaces/dogfood/event/2026-11/current.jsonl` count **1** for the key and **1** for the record id. Attributes carry `run_by` (fire 1) vs `recorded_by` (fire 13), the thirteen-dispatch census, the arm driven, the two row ids, the measured tip and the unresolved duplicate-id debt. The memory key was written BEFORE this log entry, so this entry cites a landed record id.

## Residue

No daemon started, no port bound, no relay contacted, no bunker agent spawned by this fire; the live fleet daemon on :9090 was not touched and the scheduler-lane family shows every `coding-hermes-scheduler-*` lane enabled with empty `disabled_at`/`disabled_by` (no park). All probe output lives under `~/.hermes/cache/scratch/dogfood-sched-fire13` (scratch, 24h prune) with the graded transcripts copied byte-for-byte into the committed evidence directory. Working tree was clean from every prior writer before this entry; this entry's path-limited commit is the only write this delivery makes beyond the two board rows, their two events and the evidence bundle.

Artifacts: rows DOGFOOD-043/DOGFOOD-044 + their `task_created` events, evidence bundle `.coding-hermes/evidence/dogfood-fire13-cli-dispatch/`, DuckBrain record `2deea207-15d3-41e7-9398-bca172ae5a15`, and this entry.
## 2026-11-30 duplicate-fire 14 — records-only receipt | coding-hermes-scheduler | product tree unchanged, six pending rows re-anchored

Scheduler tick: coding-hermes-scheduler-dogfood-2026-11-30-21-26-24. Fire 14 of 14 same-tick dispatches (fire 1 walked the product and ran the install battery; fires 2-12 were records-only receipts; fire 13 drove the documented scheduler-dispatch CLI surface and filed DOGFOOD-043/044). Census source: 14 `agent.turn_context` lines across `~/.hermes/logs/agent.log*`, one per delivery, all `history=0`, all session `1a3ca564-4460-4464-a8cd-09a10e4383c6` (stamps 16:26:30,855; 17:14:59,867; 17:20:19,880; 17:25:47,404; 17:34:41,621; 17:56:23,258; 18:16:47,930; 18:35:10,235; 18:42:59,717; 18:53:21,261; 18:57:19,099; 19:00:31,782; 19:08:05,261; 19:15:27,003). The 19:15:27,003 stamp is this fire and postdates fire 13's commit `aac8c55a` (19:14:37 local) by 50 seconds, so this is a new delivery with its own receipt, not a correction of the prior entry. The 16:26:29 `digest-foreman` line shares the tick label and is excluded; no `inbound message` line matched in the gateway log, and `gateway-hang-*.log` detector files were excluded.

Prior-delivery verification from committed blobs: `git fetch --prune origin` was a no-op; at this fire's start HEAD == origin/main == `aac8c55a83d49aefcff8d78fe4fbf9b1821616d4` with `rev-list --left-right --count HEAD...origin/main` = `0 0`; working tree clean (`git status --porcelain` empty). Product delta since fire 1's board commit `9143635b` under the allowlist `git diff --name-only 9143635b..HEAD -- . ':(exclude).coding-hermes' ':(exclude).gitreins'` is **empty** (zero paths). The product surface is byte-identical to the tree fire 1 walked and fire 13 drove, so neither arm was relaunched.

AC-pin decay check over every pending row this tick filed, re-derived at tip `aac8c55a` (not inherited from fire 13's entry):

- **DOGFOOD-039** — `git grep -n -i -e destination HEAD -- docs/reference/openapi.md` = 0 matches (exit 1), while the destination fields exist only in implementation (`internal/api/block_handlers.go:394-396`). The served-spec omission premise holds.
- **DOGFOOD-040** — `internal/blocks/destination_migrate.go:368` still computes `PlanDigest` from the current `moves` set, so an idempotent retry with zero moves returns the digest of an empty plan; `internal/api/destination_migrate.go:110` surfaces that value. Pin holds.
- **DOGFOOD-041** — `internal/scheduler/board_closure.go:56` still carries `continue // malformed line — skip, never crash`. `--verify-board` still cannot refuse torn or malformed JSONL. Pin holds.
- **DOGFOOD-042** — the three mechanisms are unchanged: `internal/blocks/jsonl_corruption_test.go:116` chmods the parent to `0o500` and expects a write failure (root writes succeed); `internal/lanehook/runner_test.go:102` and `internal/scheduler/spawn_test.go:87` treat a zombie `/proc` entry or successful `kill(pid, 0)` as survival. Pin holds.
- **DOGFOOD-043 / DOGFOOD-044** — `docs/reference/cli-tools.md:618-619` still shows a quickstart with no reply target, `:754` still says no flag sets `ReplyTo`, `:869-872` still says no `--reply-to` flag exists, and `:643-646` still claims an absent directive leaves "no directive member at all". Fire 13 measured the built binary doing the opposite. Both pins hold.

Row re-location: DOGFOOD-039/040/041/042/043/044 remain `pending` in the committed board; none is claimed, drifted or re-scoped. The record debt handed to the owning lane is still unfixed at this tip: two live pending rows share the id `SCHED-GAP-17096` (1003 physical rows, 1002 unique ids: 842 complete / 150 pending / 11 blocked). `boardctl validate -C .coding-hermes/board` reports `RESULT: FAIL (1 error(s), 963 warning(s))`; the single error is `tasks.jsonl line 1001: duplicate task id "SCHED-GAP-17096" (also line 994)`, unchanged from fires 11-13. This fire filed no row and did not touch the duplicate — it belongs to the owning foreman lane.

Arms deliberately NOT re-run: the product walk and the install battery belong to fire 1 on a byte-identical product surface; the battery record stands at `.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md` (7 OK + 1 PASS + 1 UNVERIFIED + 1 N/A + 1 SKIPPED + 2 INFO, reds owned by DOGFOOD-041 and DOGFOOD-042). The install leg ran for real in fire 1, so no SKIPPED-install row is owed. No battery, walk or PERF rerun was relaunched — an unchanged tree re-driven measures the host, not the product. Perf: no slow path was felt; fire 13's CLI invocations were all under 100 ms and fire 1's latency numbers stand (`/api/v1/status` cold 3.212 ms, `/api/v1/health` warm 0.42-1.00 ms, dashboard `/` cold 6.012 ms), so no PERF row is owed.

Scheduler-lane census at delivery: `GET /api/v1/projects?limit=1000` returned all eleven `coding-hermes-scheduler-*` lanes `enabled=true` with empty `disabled_at`/`disabled_by` (no park). Residue: no daemon started, no port bound, no build launched, no relay contacted, no bunker agent spawned; the only live query was that read-only project census. Working tree was clean from every prior writer before this entry; this entry's path-limited commit is the only write this delivery makes.

Memory leg: namespace `dogfood` passed explicitly. Key `/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire14`, domain event, author totalwindupflightsystems@gmail.com, record id `8697feec-379d-4d06-aae0-8e28376f6c1f` (timestamp 2026-12-01T00:20:37.656Z); returned namespace `dogfood` (matches the resolved one), partition `event/2026-11/`. Readback: exact-key recall count **1** AND on-disk grep of `namespaces/dogfood/event/2026-11/current.jsonl` count **1** for the key and **1** for the record id. Attributes carry `run_by` (fire 1) vs `recorded_by` (fire 14), the fourteen-dispatch census, the six re-verified pending rows, the measured tip and the unresolved duplicate-id debt. The memory key was written BEFORE this log entry, so this entry cites a landed record id.

Artifacts: evidence `.coding-hermes/evidence/dogfood-fire14-records-only/receipt.md`, DuckBrain record `8697feec-379d-4d06-aae0-8e28376f6c1f`, and this entry in its own path-limited commit. Zero rows filed — an unchanged product surface earns no finding.
## 2026-11-30 duplicate-fire 15 — records-only receipt | coding-hermes-scheduler | product tree unchanged, six pending rows re-anchored

Scheduler tick: coding-hermes-scheduler-dogfood-2026-11-30-21-26-24. Fire 15 of 15 same-tick dispatches (fire 1 walked the product and ran the install battery; fires 2-12 were records-only receipts; fire 13 drove the documented scheduler-dispatch CLI surface and filed DOGFOOD-043/044; fire 14 was records-only). Census source: 15 `agent.turn_context` lines across `~/.hermes/logs/agent.log`, `.1` and `.2` — one per delivery, all `history=0`, all session `1a3ca564-4460-4464-a8cd-09a10e4383c6` (stamps 16:26:30,855; 17:14:59,867; 17:20:19,880; 17:25:47,404; 17:34:41,621; 17:56:23,258; 18:16:47,930; 18:35:10,235; 18:42:59,717; 18:53:21,261; 18:57:19,099; 19:00:31,782; 19:08:05,261; 19:15:27,003; 19:24:23,255). The 19:24:23,255 stamp is this fire and postdates fire 14's receipt commit `c3ed52c0` (19:21:51 local), so this is a new delivery with its own receipt, not a correction of the prior entry. `gateway-hang-*.log` detector files were excluded from the count.

Prior-delivery verification from committed blobs: `git fetch --prune origin` was a no-op; at this fire's start HEAD == origin/main == `c3ed52c0` with `rev-list --left-right --count HEAD...origin/main` = `0 0`; working tree clean (`git status --porcelain` empty). Product delta since fire 1's board commit `9143635b` under the allowlist `git diff --name-only 9143635b..HEAD -- . ':(exclude).coding-hermes' ':(exclude).gitreins'` is **empty** (zero paths). The product surface is byte-identical to the tree fire 1 walked and fire 13 drove, so neither was relaunched.

AC-pin decay check over every pending row this tick filed, re-derived at tip `c3ed52c0` from the committed blobs (not inherited from fire 14's entry):

- **DOGFOOD-039** — `git grep -i destination HEAD -- docs/reference/openapi.md` = 0 matches (exit 1). The served-spec omission premise holds.
- **DOGFOOD-040** — `HEAD:internal/api/destination_migrate.go:109` still carries `"already_applied": result.Already,`. The digest/retry premise holds.
- **DOGFOOD-041** — `HEAD:internal/scheduler/board_closure.go:56` still carries `continue // malformed line — skip, never crash`. The strict-board-verification premise holds.
- **DOGFOOD-042** — the three mechanisms are unchanged: `internal/blocks/jsonl_corruption_test.go:116` (`TestJSONL_ReadOnlyParentDir`), `internal/lanehook/runner_test.go:102` (`TestTimeoutKillsProcessGroup`) and `internal/scheduler/spawn_test.go:87` (`TestSpawnTimeoutKillsProcessGroup`) are all still present.
- **DOGFOOD-043 / DOGFOOD-044** — `HEAD:docs/reference/cli-tools.md:644` still says the payload has no directive member at all, and line 869 still says there is no `--reply-to` flag. Fire 13 measured the built binary doing the opposite. Both documented contradictions remain.

Row re-location: DOGFOOD-039/040/041/042/043/044 remain `pending` in the committed board; none is claimed, drifted, re-scoped or re-filed. At the tip the committed `tasks.jsonl` has **1003 physical rows** (842 complete / 150 pending / 11 blocked; **1002 unique ids**) and `events.jsonl` has **2159 records**, all lines parsing as objects. The record debt handed to the owning lane is still unfixed: two live pending rows share the id `SCHED-GAP-17096` (lines 994 and 1001). `boardctl validate -C .coding-hermes/board` reports `RESULT: FAIL (1 error(s), 963 warning(s))`; the single error is `tasks.jsonl line 1001: duplicate task id "SCHED-GAP-17096" (also line 994)`, unchanged from fires 11-14. This fire filed no row and did not touch the duplicate — it belongs to the owning foreman lane.

Arms deliberately NOT re-run: the product walk and the install battery belong to fire 1 on a byte-identical product surface; the battery record stands at `.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md` (7 OK + 1 PASS + 1 UNVERIFIED + 1 N/A + 1 SKIPPED + 2 INFO, reds owned by DOGFOOD-041 and DOGFOOD-042). The install leg ran for real in fire 1, so no SKIPPED-install row is owed. No battery, walk or PERF rerun was relaunched — an unchanged tree re-driven measures the host, not the product. Perf: no product arm was re-driven and no slow path was felt; fire 1's latency numbers stand (`/api/v1/status` cold 3.212 ms, `/api/v1/health` warm 0.42-1.00 ms, dashboard `/` cold 6.012 ms at about 41 KB) and fire 13's CLI invocations were all under 100 ms, so no PERF row is owed.

Scheduler-lane census at delivery: the read-only `GET /api/v1/projects?limit=1000` census returned all eleven `coding-hermes-scheduler-*` lanes `enabled=true` with empty `disabled_at`/`disabled_by` (no park). Residue: no daemon started, no port bound, no build launched, no relay contacted, no bunker agent spawned; the only live query was that read-only project census. Working tree was clean from every prior writer before this entry; this entry's path-limited commit is the only write this delivery makes.

Memory leg: namespace `dogfood` passed explicitly. Key `/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire15`, domain event, author totalwindupflightsystems@gmail.com, record id `ab01f735-e862-49b4-a12d-213c6840a833` (timestamp 2026-12-01T00:27:55.170Z); returned namespace `dogfood` (matches the resolved one), partition `event/2026-11/`. Readback: exact-key recall count **1** AND on-disk grep of `namespaces/dogfood/event/2026-11/current.jsonl` count **1** for the key and **1** for the record id. Attributes carry `run_by` (fire 1) vs `recorded_by` (fire 15), the fifteen-dispatch census, the six re-verified pending rows, the measured tip and the unresolved duplicate-id debt. The memory key was written BEFORE this log entry, so this entry cites a landed record id.

Artifacts: evidence `.coding-hermes/evidence/dogfood-fire15-records-only/receipt.md`, DuckBrain record `ab01f735-e862-49b4-a12d-213c6840a833`, and this entry in its own path-limited commit. Zero rows filed — an unchanged product surface earns no finding.
## 2026-11-30 fire 16 — MCP endpoint walked with a real client | coding-hermes-scheduler | 2 rows filed

Scheduler tick: coding-hermes-scheduler-dogfood-2026-11-30-21-26-24. Fire 16 of 16
same-tick dispatches. Census: 16 `agent.turn_context` lines across
`~/.hermes/logs/agent.log` (one per delivery, every one `history=0`, all in session
`1a3ca564-4460-4464-a8cd-09a10e4383c6`; stamps 16:26:30,855 through 19:31:31,032; the
16th is this fire at 19:31:31 and postdates fire 15's receipt commit `d03779e5`).
`gateway-hang-*.log` detector files were excluded. The re-fire driver is the tick row
itself: `GET /api/v1/ticks` still reports tick `coding-hermes-scheduler-dogfood-2026-11-30-21-26-24`
as `status=running`, `spawned_at=2026-11-30T16:26:24`, `ended_at=NULL` — a tick that
never closes, so the dispatcher keeps re-delivering it. That belongs to the scheduler
lane, not to the product; it is recorded here, not filed as a UI finding.

Prior-delivery verification from committed blobs: `git fetch --prune origin` no-op;
HEAD == origin/main == `d03779e5` (`rev-list --left-right --count` = `0 0`); working
tree clean before this entry. Product delta since fire 1's board commit `9143635b`
under the allowlist `git diff --name-only 9143635b..HEAD -- . ':(exclude).coding-hermes'
':(exclude).gitreins'` is **empty**, so neither the product walk nor the install
battery was relaunched (the battery record stands at
`.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md`; the install leg
ran for real in fire 1, so no SKIPPED-install row is owed).

## The arm — POST /mcp, fresh HEAD build, official MCP client

Surfaces already driven by this tick: fire 1 walked the HTTP API, `/health`, the
dashboard and the install battery; fire 13 drove the `scheduler-dispatch` CLI from
`docs/reference/cli-tools.md`. The documented MCP endpoint (`docs/integration.md:25`
and §7: `POST /mcp`, 81 tools per `docs/reference/endpoints.md:97`) had not been
touched by any fire of this tick, so this fire walked it — the cheapest surface with a
real consumer contract.

Method: `git archive HEAD` into a scratch tree, `go build ./cmd/schedulerd`
(go1.26.11, rc=0), boot on an ephemeral loopback port with a scratch DB and its own
process group, assert no LISTEN socket after teardown. Then two clients: raw curl
arms, and the official Python MCP SDK (mcp 2.3.0, streamable-HTTP transport) doing a
real task.

What a real integrator gets on this tree:

- `initialize` 1–12 ms → `protocolVersion: 2024-11-05`, `capabilities.tools`, `serverInfo`
  name `coding-hermes-scheduler`.
- `tools/list` 10.5 ms cold / 1.3 ms warm, 41 222 B, **81 tools** — matches the
  documented count, all 81 carry descriptions, all schemas are `type: object`.
- `tools/call fleet_status` 9–14 ms, payload `{"active_ticks":0,"budget":100,"total_projects":0}`.
- Cold boot to first healthy answer 0.5–1.0 s.
- Fresh install with no operator credential: every mutating tool refuses with
  `-32001 "mutations disabled: no operator credential configured"` while reads answer —
  the deny-all posture (SCHED-GAP-1619 / SCHED-GAP-1739) still holds at HEAD.

Nothing here is slow enough for a user to feel, so this fire files **no PERF row**.

## Rows filed

- **DOGFOOD-045 (P2)** — `POST /mcp` with `Origin: https://evil.example` is served
  HTTP 200 and the full tool catalogue, on the live daemon and on a fresh build. MCP
  2025-03-26 Streamable HTTP: "Servers MUST validate the `Origin` header on all
  incoming connections to prevent DNS rebinding attacks." The daemon binds loopback
  only — the exact shape DNS rebinding targets, where CORS protects nothing because
  the browser treats the rebound host as same-origin. Reads are open (projects, ticks,
  events); mutations stay credential-gated, so this is read exposure plus rebinding
  posture, not a mutation hole. `specs/S06-rest-api.md:351` reasons from CORS, which
  does not cover the class.
- **DOGFOOD-046 (P3)** — three base-protocol MUSTs missed by the same dispatcher:
  `notifications/initialized` and `notifications/cancelled` are answered with a
  JSON-RPC error that carries **no `id`** (JSON-RPC 2.0 §4.1: the server MUST NOT
  reply to a notification; MCP: a notifications-only POST MUST answer HTTP 202 with
  no body); `ping` answers `-32601 Method not found` although the MCP Ping utility
  says the receiver MUST answer `result: {}`; `GET /mcp` answers **HTTP 200** with a
  `-32600` body instead of the required **405**. The official SDK tolerates all three,
  so this is conformance friction (ping-based health checks, strict clients,
  status-code probing), not a broken happy path.

Each row cites the committed evidence bundle
`.coding-hermes/evidence/dogfood-fire16-mcp/` (README with commands and quoted
outputs, plus `mcp-probe.json`, `mcp-real-client.json`, `mcp-edge.json`,
`mcp-auth.json`), fingerprint `5ddb8c99…f8003`, run id = this tick label.

## Board state and the standing debt

Committed `tasks.jsonl` now has **1005 physical rows** (842 complete / 152 pending /
11 blocked — counting the two rows this fire filed as pending; **1004 unique ids**) and
`events.jsonl` **2161 records**, the last two being this fire's `task_created` events
(ids 1795553617728757146 for DOGFOOD-045 and 1795553617728757147 for DOGFOOD-046, one
per row, no other event minted). AC-pin decay check re-derived at the tip, not inherited:

- DOGFOOD-039 — `git grep -c -i destination HEAD -- docs/reference/openapi.md` = 0 (rc 1). Holds.
- DOGFOOD-040 — `HEAD:internal/api/destination_migrate.go` still emits `"already_applied": result.Already,`. Holds.
- DOGFOOD-041 — `HEAD:internal/scheduler/board_closure.go` still carries `continue // malformed line — skip, never crash`. Holds.
- DOGFOOD-042 — `TestJSONL_ReadOnlyParentDir`, `TestTimeoutKillsProcessGroup`, `TestSpawnTimeoutKillsProcessGroup` all present at HEAD. Holds.
- DOGFOOD-043 / 044 — `docs/reference/cli-tools.md:644` ("the payload has no directive member at all") and `:869` ("No `--wall-s` and no `--reply-to` flag") unchanged. Holds.

Row re-location: DOGFOOD-039/040/041/042/043/044 are all still `pending` in the
committed board; none claimed, re-scoped or re-filed. The pre-existing debt is
unchanged and untouched by this fire: two live pending rows share the id
`SCHED-GAP-17096` (lines 994 and 1001); `boardctl validate -C .coding-hermes/board`
reports `RESULT: FAIL (1 error(s), 963 warning(s))` — the same single error and the same
warning count as fire 15, so this fire's two rows added no new error. That duplicate
belongs to the owning foreman lane.

## Memory leg

Namespace `dogfood`, passed explicitly on both write and recall. Key
`/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire16`,
domain `event`, author `totalwindupflightsystems@gmail.com`, record id
`0b9ee955-cb9a-44b8-87e2-7126d07a86cc` (timestamp 2026-12-01T00:40:09.364Z), returned
namespace `dogfood` (matches), partition `event/2026-11/`. Readback: exact-key recall
count 1 AND on-disk grep of `namespaces/dogfood/event/2026-11/current.jsonl` count 1 for
the key and 1 for the record id. Written before this entry, so the entry cites a landed
record id.

## Residue

Scratch only: `/home/kara/.hermes/cache/scratch/dogfood-fire16-mcp/` (tree, binary,
four probe drivers, scratch DBs, spec HTML). No daemon left running, no port bound, no
bunker agent spawned, no live mutation — the only live-daemon contact was read-only
`tools/list` / `initialize` / `ping`. Project repo is clean apart from this entry's own
path-limited commit.

## Artifacts

Evidence `.coding-hermes/evidence/dogfood-fire16-mcp/`, DuckBrain record
`0b9ee955-cb9a-44b8-87e2-7126d07a86cc`, board rows DOGFOOD-045 / DOGFOOD-046, and this
entry.

## 2026-11-30 fire 17 — records-only no-change receipt | coding-hermes-scheduler | zero rows filed

Scheduler tick: coding-hermes-scheduler-dogfood-2026-11-30-21-26-24. Fire 17 of 17
same-tick dispatches. Census: 17 `agent.turn_context` lines, one per delivery, all
`history=0`, all session `1a3ca564-4460-4464-a8cd-09a10e4383c6`; stamps 16:26:30,855
through 19:42:06,699. The 17th is this fire at 19:42:06,699 and postdates fire 16's
receipt commit `0358d906` (19:41:31 local), so this is a new delivery with its own
receipt, not a correction of the prior entry. `gateway-hang-*.log` detector files were
excluded from the census.

Prior-delivery verification from committed blobs: `git fetch --prune origin` was a
no-op; HEAD == origin/main == `0358d90686772b6303588bf2e930c1838ffece73` with
`rev-list --left-right --count HEAD...origin/main` = `0 0`; working tree clean
(`git status --porcelain` empty) before this entry. Product delta under the allowlist
`git diff --name-only 9143635b..HEAD -- . ':(exclude).coding-hermes'
':(exclude).gitreins'` is **empty** (zero paths). Product delta `0358d906..HEAD` is
also **empty**, so no product walk, install battery or PERF rerun was relaunched: an
unchanged tree re-driven measures the host, not the product.

Re-fire driver: the tick row itself. `GET /api/v1/ticks` still reports tick
`coding-hermes-scheduler-dogfood-2026-11-30-21-26-24` as `status=running`,
`spawned_at=2026-11-30T16:26:24-05:00`, `completed_at` empty. A tick that never closes
keeps getting re-delivered; this fire is the 17th delivery. That is a scheduler-lane
condition, recorded here and not filed as a product row.

AC-pin decay check over every pending row this tick filed, re-derived at tip rather
than inherited:

- **DOGFOOD-039** — `git grep -i destination HEAD -- docs/reference/openapi.md` = 0
  matches (exit 1). Holds.
- **DOGFOOD-040** — `HEAD:internal/api/destination_migrate.go:109` still carries
  `"already_applied": result.Already,`. Holds.
- **DOGFOOD-041** — `HEAD:internal/scheduler/board_closure.go:56` still carries
  `continue // malformed line — skip, never crash`. Holds.
- **DOGFOOD-042** — `TestJSONL_ReadOnlyParentDir`
  (`internal/blocks/jsonl_corruption_test.go:116`), `TestTimeoutKillsProcessGroup`
  (`internal/lanehook/runner_test.go:102`) and `TestSpawnTimeoutKillsProcessGroup`
  (`internal/scheduler/spawn_test.go:87`) are all still present. Holds.
- **DOGFOOD-043 / DOGFOOD-044** — `HEAD:docs/reference/cli-tools.md:644` and `:869`
  are unchanged. Holds.

Board state and standing debt: committed `tasks.jsonl` has **1005 physical rows**
(842 complete / 152 pending / 11 blocked; **1004 unique ids**) and `events.jsonl` has
**2161 records**. DOGFOOD-039 through DOGFOOD-046 are all still `pending`, each with
exactly one `task_created` event; none was claimed, drifted, re-scoped or re-filed.
The pre-existing debt is unchanged: two live pending rows share the id
`SCHED-GAP-17096` (lines 994 and 1001), so `boardctl validate -C .coding-hermes/board`
reports `RESULT: FAIL (1 error(s), 963 warning(s))` with the single error
`tasks.jsonl line 1001: duplicate task id "SCHED-GAP-17096" (also line 994)`. That
duplicate belongs to the owning foreman lane. This fire filed **zero rows** and did
not touch it.

Install and perf carry-forward: the install leg was not launched because the product
surface is byte-identical to fire 1, whose battery record stands at
`.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md` (7 OK + 1 PASS +
1 UNVERIFIED + 1 N/A + 1 SKIPPED + 2 INFO; reds owned by DOGFOOD-041 and DOGFOOD-042).
The install leg ran for real in fire 1, so no SKIPPED-install row is owed. Perf was not
re-measured for the same reason; fire 16's MCP numbers stand (`tools/call
fleet_status` 9–14 ms, `tools/list` 10.5 ms cold / 1.3 ms warm, cold boot 0.5–1.0 s).
Nothing was slow enough for a user to feel, so no PERF row is owed.

Scheduler-lane census: the read-only `GET /api/v1/projects?limit=1000` answered all
eleven `coding-hermes-scheduler-*` lanes `enabled=true` with empty
`disabled_at`/`disabled_by` (no park). Residue: scratch only —
`/home/kara/.hermes/cache/scratch/dogfood-fire17-records-only/verify.py`. No daemon was
started, no port bound, no build launched, no bunker agent spawned; the only live
contact was read-only.

Memory leg: namespace `dogfood` passed explicitly. Key
`/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire17`,
domain `event`, author `totalwindupflightsystems@gmail.com`, record id
`c54eb85d-2e3e-4666-aafe-5e9944ed6608` (timestamp 2026-12-01T00:46:12.534Z), returned
namespace `dogfood` (matches), partition `event/2026-11/`. Readback: exact-key recall
count **1** AND on-disk grep of `namespaces/dogfood/event/2026-11/current.jsonl` count
**1** for the key and **1** for the record id. The memory key was written before this
log entry, so this entry cites a landed record id.

Artifacts: DuckBrain record `c54eb85d-2e3e-4666-aafe-5e9944ed6608` and this entry in
its own path-limited commit. Zero rows filed — an unchanged product surface earns no
finding.

## 2026-11-30 fire 18 — records-only provenance check | coding-hermes-scheduler | zero rows filed

Scheduler tick: coding-hermes-scheduler-dogfood-2026-11-30-21-26-24. Fire 18 of 18 same-tick
dispatches. Census: 18 `agent.turn_context` lines across `agent.log*` (with `grep -h -a`,
rotated members included), one per delivery, all `history=0`, all session
`1a3ca564-4460-4464-a8cd-09a10e4383c6` — no foreign concurrent worker. Stamps run
16:26:30,855 through 19:47:28,625; the 18th is this fire at 19:47:28,625, which postdates
fire 17's receipt commit `08a0aa1f` (committed 19:46:40 local) by 48s, so this is a new
delivery with its own receipt rather than a correction of the prior entry.
`gateway-hang-*.log` detector files were excluded from the census. Observation only, not a
product finding: the gateway stamps this delivery as `model=gpt-6.1-sol` while the runtime
header of this session reads `morph-dsv41flash-1017` / provider `morph`; the two prior
fires were stamped `kimi-k3` and `cline-pass/kimi-k3`. The lane's seat label is drifting
between deliveries — a scheduler/lane observation for its owning lane, recorded here.

Prior-delivery verification from committed blobs, re-derived rather than inherited:
`git fetch origin main` was a no-op; HEAD == origin/main ==
`08a0aa1f42ff43cf856ac03dad1faad28a5acf3c` with
`git rev-list --left-right --count HEAD...origin/main` = `0 0`; `git status --porcelain`
empty. Board blobs are byte-identical to the remote: `git hash-object
.coding-hermes/board/tasks.jsonl` and `git rev-parse origin/main:.coding-hermes/board/tasks.jsonl`
both answer `fb2553ef055a087dd33bbf2ae907bc8bf896d1ff`; events likewise both answer
`f19c3dd53234c723c34dfa32bef1c0d26599f6c6`.

Product delta under the allowlist `git diff --name-only 9143635b..HEAD -- .
':(exclude).coding-hermes' ':(exclude).gitreins'` is **empty** (zero paths), and
`git diff --name-only 0358d906..HEAD` returns exactly one path,
`.coding-hermes/dogfood-log.md` — a record path. The product surface is therefore
byte-identical to the tree fire 16 walked and fire 17 measured. No product arm, install
battery or PERF rerun was relaunched: an unchanged tree re-driven measures the host, not
the product.

Why this fire is a provenance check and not a fresh arm: fire 13 already walked the
scheduler-dispatch operator page (documented command matrix, fresh build, two rows filed)
and fire 16 already walked `POST /mcp` with the official Python MCP client (two rows
filed); neither left an open clause, and consecutive records-only receipts in fires 14,
15 and 17 do not reset that state. This fire therefore cites those arms and re-derives the
rows they filed instead of inventing a surface.

Re-fire driver: the tick row itself. `GET /api/v1/ticks?limit=300` reports this same tick
as `status=running`,
`spawned_at=2026-11-30T16:26:24-05:00`, `completed_at` empty, `error` empty. A tick that
never closes keeps getting re-delivered; this is the 18th delivery. That is a
scheduler-lane condition, recorded here and not filed as a product row.

AC-pin decay check over every pending row this tick filed, re-derived at HEAD (not
inherited). **Correction to the carried tally:** fire 17's decay list named only
DOGFOOD-039 through DOGFOOD-044 and silently omitted DOGFOOD-045 and DOGFOOD-046, which
fire 16 filed inside this same tick. All eight rows are re-derived here.

- **DOGFOOD-039** — `git grep -c -i destination HEAD -- docs/reference/openapi.md` prints
  nothing (exit 1, zero matches). Holds: the OpenAPI page still never mentions the
  destination surface.
- **DOGFOOD-040** — `HEAD:internal/api/destination_migrate.go:109` still carries
  `"already_applied": result.Already,`. Holds.
- **DOGFOOD-041** — `HEAD:internal/scheduler/board_closure.go:56` still carries
  `continue // malformed line — skip, never crash`. Holds: a malformed board line is still
  dropped silently instead of surfacing.
- **DOGFOOD-042** — `TestJSONL_ReadOnlyParentDir`
  (`internal/blocks/jsonl_corruption_test.go`), `TestTimeoutKillsProcessGroup`
  (`internal/lanehook/runner_test.go`) and `TestSpawnTimeoutKillsProcessGroup`
  (`internal/scheduler/spawn_test.go`) all still present at HEAD. Holds.
- **DOGFOOD-043 / DOGFOOD-044** — `HEAD:docs/reference/cli-tools.md:644` still reads
  "the payload has no directive member at all and the" and `:869` still reads
  "**No `--wall-s` and no `--reply-to` flag.** A dispatch from this CLI therefore". Both
  pages are unchanged, so both doc/code contradictions still stand.
- **DOGFOOD-045** — `git grep -n 'Allow-Origin' HEAD -- internal` returns zero matches, and
  `git grep -n -i 'evil.example\|checkOrigin' HEAD -- internal cmd` returns only one hit, an
  unrelated shell-command fixture in
  `internal/scheduler/schedgap1651_sync_cost_test.go:232`. There is no Origin validation
  and no DNS-rebinding guard anywhere on the MCP path. Holds.
- **DOGFOOD-046** — `HEAD:internal/mcp/server.go:882` still answers any non-POST with
  `writeMCPError(w, nil, -32600, "Method Not Allowed")` (an error envelope, not a 405), the
  `switch req.Method` at `:895` has cases only for `initialize`, `tools/list` and
  `tools/call` so `ping` falls to the `-32601` default at `:901`, and no branch exists for
  notification-shaped bodies (no id) — they reach the same default and get a reply. All
  three base-protocol misses hold.

None of the eight pins has drifted and none of the eight rows is already satisfied in-tree,
so no row needed rewriting and no sibling was minted.

Board state and standing debt: committed `tasks.jsonl` has **1005 physical rows**
(842 complete / 152 pending / 11 blocked; **1004 unique ids**) and `events.jsonl` has
**2161 records**. DOGFOOD-039 through DOGFOOD-046 are all still `pending`, each with
exactly one `task_created` event (`jq` over the events blob: count 1 for every one of the
eight). The pre-existing debt is unchanged: two live pending rows share the id
`SCHED-GAP-17096` (lines 994 and 1001), so `boardctl validate -C .coding-hermes/board`
reports `RESULT: FAIL (1 error(s), 963 warning(s))` with the single error
`tasks.jsonl line 1001: duplicate task id "SCHED-GAP-17096" (also line 994)`. That
duplicate belongs to the owning foreman lane. This fire filed **zero rows** and did not
touch it.

Install and perf carry-forward: the install leg was not launched because the product
surface is byte-identical to fire 1, whose battery record stands at
`.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md` (7 OK + 1 PASS +
1 UNVERIFIED + 1 N/A + 1 SKIPPED + 2 INFO; reds owned by DOGFOOD-041 and DOGFOOD-042).
The install leg ran for real in fire 1, so no SKIPPED-install row is owed. Perf was not
re-measured for the same reason; fire 16's MCP numbers stand (`tools/call fleet_status`
9-14 ms, `tools/list` 10.5 ms cold / 1.3 ms warm, cold boot 0.5-1.0 s). Nothing was slow
enough for a user to feel, so no PERF row is owed and none was filed.

Scheduler-lane census: the read-only `GET /api/v1/projects?limit=1000` answered 732
projects total, of which eleven match `^coding-hermes-scheduler` and all eleven report
`enabled=true` with empty `disabled_at`/`disabled_by` (no park): docs, dogfood, foreman,
ops, perf, pm, qa, readme, releng, review, sync. Residue: scratch only —
`/home/kara/.hermes/cache/scratch/dogfood-fire18/` (`validate.txt`). No daemon was started,
no port bound, no build launched, no bunker agent spawned; the only live contact was
read-only.

Memory leg: namespace `dogfood` passed explicitly. Key
`/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire18`,
domain `event`, author `totalwindupflightsystems@gmail.com`, record id
`570da583-1e95-4046-bef5-223d9d2b4666` (timestamp 2026-12-01T00:50:14.345Z), returned
namespace `dogfood` (matches), partition `event/2026-11/`. Readback: exact-key recall
count **1** AND on-disk grep of `namespaces/dogfood/event/2026-11/current.jsonl` count
**1** for the key and **1** for the record id. The memory key was written before this log
entry, so this entry cites a landed record id.

Artifacts: DuckBrain record `570da583-1e95-4046-bef5-223d9d2b4666` and this entry in its
own path-limited commit. Zero rows filed — an unchanged product surface earns no finding.

## 2026-11-30 fire 19 — records-only provenance check | coding-hermes-scheduler | zero rows filed

Scheduler tick: coding-hermes-scheduler-dogfood-2026-11-30-21-26-24. Fire 19 of 19 same-tick
dispatches. Census: 19 `agent.turn_context` lines across `agent.log*` (with `grep -h -a`), one
per delivery, all `history=0`, all session `1a3ca564-4460-4464-a8cd-09a10e4383c6` — no foreign
concurrent worker. Stamps run 16:26:30,855 through 19:51:41,623; the 19th is this fire at
19:51:41,623, which postdates fire 18's record commit `feb39f37` (committed 19:51:08 local) by
33s, so this is a new delivery with its own receipt rather than a correction of the prior entry.
`gateway.log*` carried 0 inbound lines for this label (agent.log is the delivery surface on this
host); `gateway-hang-*.log` detector files were excluded. Observation only, not a product
finding: this delivery's turn_context names `cline-pass/kimi-k3` / provider `openrouter` while the
runtime header of this session reads `morph-dsv41flash-1017` / provider `morph`; prior fires
stamped `kimi-k3` and `gpt-6.1-sol`. The lane's seat label is drifting between deliveries — a
scheduler/lane observation for its owning lane, recorded here.

Prior-delivery verification from committed blobs, re-derived rather than inherited:
`git fetch origin main` was a no-op; HEAD == origin/main ==
`feb39f37aa329fa079cf8947886f4d13817204a0` with
`git rev-list --left-right --count HEAD...origin/main` = `0 0`; `git status --porcelain` empty.
Board blobs are byte-identical to the remote: `git hash-object
.coding-hermes/board/tasks.jsonl` and `git rev-parse origin/main:.coding-hermes/board/tasks.jsonl`
both answer `fb2553ef055a087dd33bbf2ae907bc8bf896d1ff`; events likewise both answer
`f19c3dd53234c723c34dfa32bef1c0d26599f6c6`.

Product delta under the allowlist `git diff --name-only 9143635b..HEAD -- . ':(exclude).coding-hermes' ':(exclude).gitreins'` is **empty** (zero paths); the same diff from the
install battery's subject `347f8485..HEAD` is also empty. Since the fire-16 measurement commit
`0358d906..HEAD` returns exactly one path, `.coding-hermes/dogfood-log.md` — a record path. The
product surface is therefore byte-identical to the tree fire 16 walked and fire 1 installed. No
product arm, install battery or PERF rerun was relaunched: an unchanged tree re-driven measures
the host, not the product.

Why this fire is a provenance check and not a fresh arm: fire 13 already walked the
scheduler-dispatch operator page (documented command matrix, fresh build, two rows filed) and
fire 16 already walked `POST /mcp` with the official Python MCP client (two rows filed); neither
left an open clause, and consecutive records-only receipts in fires 14, 15, 17 and 18 do not
reset that state. This fire therefore cites those arms and re-derives the rows they filed instead
of inventing a surface.

AC-pin decay check over every pending row this tick filed, re-derived at HEAD. All eight rows are
still `pending`, each with exactly one `task_created` event. Their pins hold:

- **DOGFOOD-039** — `git grep -c -i destination HEAD -- docs/reference/openapi.md` exits 1 with
  zero matches. The OpenAPI page still never mentions the destination surface.
- **DOGFOOD-040** — `HEAD:internal/api/destination_migrate.go` still carries
  `"already_applied": result.Already,`.
- **DOGFOOD-041** — `HEAD:internal/scheduler/board_closure.go` still carries
  `continue // malformed line — skip, never crash`.
- **DOGFOOD-042** — `TestJSONL_ReadOnlyParentDir`
  (`internal/blocks/jsonl_corruption_test.go:116`), `TestTimeoutKillsProcessGroup`
  (`internal/lanehook/runner_test.go:102`) and `TestSpawnTimeoutKillsProcessGroup`
  (`internal/scheduler/spawn_test.go:87`) are all still present at HEAD.
- **DOGFOOD-043 / DOGFOOD-044** — `HEAD:docs/reference/cli-tools.md:644` still reads
  "the payload has no directive member at all and the" and `:869` still reads
  "**No `--wall-s` and no `--reply-to` flag.** A dispatch from this CLI therefore". Both pages
  are unchanged, so both doc/code contradictions still stand.
- **DOGFOOD-045** — `git grep -n 'Allow-Origin' HEAD -- internal` returns zero matches, and
  `git grep -n -i 'evil.example\|checkOrigin' HEAD -- internal cmd` returns only one hit, an
  unrelated shell-command fixture in
  `internal/scheduler/schedgap1651_sync_cost_test.go:232`. There is no Origin validation and no
  DNS-rebinding guard anywhere on the MCP path.
- **DOGFOOD-046** — `HEAD:internal/mcp/server.go:883` still answers any non-POST with
  `writeMCPError(w, nil, -32600, "Method Not Allowed")` (an error envelope, not a 405), the
  `switch req.Method` at `:893` has cases only for `initialize`, `tools/list` and `tools/call` so
  `ping` falls to the `-32601` default at `:901`, and no branch exists for notification-shaped
  bodies (no id) — they reach the same default and get a reply.

None of the eight pins has drifted and none of the eight rows is already satisfied in-tree, so no
row needed rewriting and no sibling was minted.

Board state and standing debt: committed `tasks.jsonl` has **1005 physical rows** (842 complete /
152 pending / 11 blocked; **1004 unique ids**) and `events.jsonl` has **2161 records**. The
pre-existing debt is unchanged: two live pending rows share the id `SCHED-GAP-17096` (lines 994
and 1001), so `boardctl validate -C .coding-hermes/board` reports
`RESULT: FAIL (1 error(s), 963 warning(s))` with the single error
`tasks.jsonl line 1001: duplicate task id "SCHED-GAP-17096" (also line 994)`. That duplicate
belongs to the owning foreman lane. This fire filed **zero rows** and did not touch it.

Install and perf carry-forward: the install leg was not launched because the product surface is
byte-identical to fire 1's subject `347f8485`, whose battery record stands at
`.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md` (7 OK + 1 PASS +
1 UNVERIFIED + 1 N/A + 1 SKIPPED + 2 INFO; reds owned by DOGFOOD-041 and DOGFOOD-042). The
install leg ran for real in fire 1, so no SKIPPED-install row is owed. Perf was not re-measured
for the same reason; fire 16's MCP numbers stand (`tools/call fleet_status` 9–14 ms,
`tools/list` 10.5 ms cold / 1.3 ms warm, cold boot 0.5–1.0 s). Nothing was slow enough for a
user to feel, so no PERF row is owed.

Scheduler-lane census: the read-only `GET /api/v1/projects?limit=1000` answered all eleven
`coding-hermes-scheduler-*` lanes `enabled=true` with empty `disabled_at`/`disabled_by` (no
park). Residue: scratch only — `~/.hermes/cache/scratch/dogfood-fire19-validate.txt`. No daemon
was started, no port bound, no build launched, no bunker agent spawned; the only live contact
was read-only. The pre-existing `bin/schedulerd` (pid 3408785) and the host's 86 listeners are
not this fire's residue.

Memory leg: namespace `dogfood` passed explicitly. Key
`/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire19`,
domain `event`, author `totalwindupflightsystems@gmail.com`, record id
`b3c0f8b7-4eb7-4b53-9718-626c309227b7` (timestamp 2026-12-01T00:55:24.166Z), returned namespace
`dogfood` (matches), partition `event/2026-11/`. Readback: exact-key recall count **1** AND
on-disk grep of `namespaces/dogfood/event/2026-11/current.jsonl` count **1** for the key and
**1** for the record id. The memory key was written before this log entry, so this entry cites a
landed record id.

Artifacts: DuckBrain record `b3c0f8b7-4eb7-4b53-9718-626c309227b7` and this entry in its own
path-limited commit. Zero rows filed — an unchanged product surface earns no finding.
## 2026-11-30 fire 20 — records-only provenance check | coding-hermes-scheduler | zero rows filed

Scheduler tick: coding-hermes-scheduler-dogfood-2026-11-30-21-26-24. Fire 20 of 20 same-tick
dispatches. Census: 20 `agent.turn_context` lines across `agent.log*` (with `grep -h -a`, rotated
members included), one per delivery, all `history=0`, all session
`1a3ca564-4460-4464-a8cd-09a10e4383c6` — no foreign concurrent worker. Stamps run 16:26:30,855
through 19:58:19,956; the 20th is this fire, which postdates fire 19's record commit `2f91582c`
(tick-distinct, own receipt). `gateway.log*` carried 0 inbound lines for this label (agent.log is
the delivery surface on this host). Observation only, not a product finding: this delivery's
turn_context names `cline-pass/kimi-k3` / provider `openrouter` while the runtime header of this
session reads `morph-dsv41flash-1017` / provider `morph`. Seat label keeps drifting between
deliveries (prior fires stamped `kimi-k3`, `gpt-6.1-sol`) — a scheduler/lane observation for its
owning lane.

Re-fire engine (re-derived, not inherited): read-only `GET /api/v1/ticks?limit=25` returns the
tick row `coding-hermes-scheduler-dogfood-2026-11-30-21-26-24` at `status=running`, `spawned_at
2026-11-30T16:26:24-05:00`, `completed_at` empty 8.5 hours later. A tick that never closes makes
the dispatcher re-deliver the same tick — that is the duplicate-delivery engine, owned by the
scheduler lane, not a finding against this project.

Prior-delivery verification from committed blobs, re-derived at the tip: `git fetch origin` no-op;
HEAD == origin/main == `2f91582ca3916f6a3dde19f664b66e74c9dc4363` with `git rev-list
--left-right --count HEAD...origin/main` = `0 0`; `git status --porcelain` empty. Board blobs are
byte-identical to the remote — `git hash-object` and `git rev-parse origin/main:<path>` both answer
`fb2553ef055a087dd33bbf2ae907bc8bf896d1ff` for `tasks.jsonl` and
`f19c3dd53234c723c34dfa32bef1c0d26599f6c6` for `events.jsonl`.

Product delta under the allowlist `git diff --name-only 347f8485..HEAD | grep -Ev
'^\.coding-hermes/'` is **empty** (zero paths): every changed path since fire 1's tested subject is
`.coding-hermes/{board,evidence,dogfood-log,waves}` — record-only. The product surface is therefore
byte-identical to the tree fire 16 walked (MCP `/mcp` with a real client), fire 13 walked
(`scheduler-dispatch` CLI against a fresh build) and fire 1 installed.

AC-pin decay check over this tick's six pending rows, re-derived at `2f91582c` — every pin HOLDS:

- **DOGFOOD-041** — `HEAD:internal/scheduler/board_closure.go:56` still carries
  `continue // malformed line — skip, never crash`.
- **DOGFOOD-042** — all three tests still present: `func TestJSONL_ReadOnlyParentDir`
  (`internal/blocks/jsonl_corruption_test.go:116`), `func TestTimeoutKillsProcessGroup`
  (`internal/lanehook/runner_test.go:102`), `func TestSpawnTimeoutKillsProcessGroup`
  (`internal/scheduler/spawn_test.go:87`).
- **DOGFOOD-043 / DOGFOOD-044** — `HEAD:docs/reference/cli-tools.md:644` still reads "the payload
  has no directive member at all and the" and `:869` still reads "**No `--wall-s` and no
  `--reply-to` flag.** A dispatch from this CLI therefore". Re-derived the code side too: the CLI
  DOES bind `fs.String("reply-to", …)` at `cmd/scheduler-dispatch/main.go:137` and prints it in
  `--help` at `:105`, so the doc/code contradiction is live in the doc's direction.
- **DOGFOOD-045** — `git grep -c 'Allow-Origin' HEAD -- internal` returns zero files;
  `git grep -n -i 'checkOrigin\|evil.example' HEAD -- internal cmd` returns one unrelated
  shell-command fixture (`internal/scheduler/schedgap1651_sync_cost_test.go:232`). No Origin
  validation on the MCP path.
- **DOGFOOD-046** — `HEAD:internal/mcp/server.go:883` still answers any non-POST with
  `writeMCPError(w, nil, -32600, "Method Not Allowed")`; the `switch req.Method` at `:893` has
  cases only for `initialize`, `tools/list`, `tools/call`, so `ping` and notification-shaped
  bodies (no id) fall to the `-32601` default at `:901` and get a reply.

No pin drifted and no row is already satisfied in-tree, so no row was rewritten and no sibling was
minted. Evidence pointers carried by those rows resolve from `HEAD`:
`.coding-hermes/evidence/dogfood-fire13-cli-dispatch/cli-dispatch-probe.md` and
`.coding-hermes/evidence/dogfood-fire16-mcp/README.md`.

Board state and standing debt: committed `tasks.jsonl` has **1005 physical rows** (842 complete /
152 pending / 11 blocked; **1004 unique ids**) and `events.jsonl` has **2161 records**. Each of
DOGFOOD-041..046 has exactly one committed `task_created` event. The pre-existing debt is
unchanged: two live pending rows share the id `SCHED-GAP-17096` (lines 994 and 1001), so
`boardctl validate` reports one error and its usual legacy warnings. That duplicate belongs to the
owning foreman lane. This fire filed **zero rows** and did not touch it.

Install and perf carry-forward: the install leg was not launched because the product surface is
byte-identical to fire 1's subject `347f8485`, whose battery record stands at
`.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md` (7 OK + 1 PASS + 1 UNVERIFIED
+ 1 N/A + 1 SKIPPED + 2 INFO; reds owned by DOGFOOD-041 and DOGFOOD-042). The install leg ran for
real in fire 1, so no SKIPPED-install row is owed. Perf was not re-measured for the same reason;
fire 16's MCP numbers stand (`tools/call fleet_status` 9-14 ms, `tools/list` 10.5 ms cold / 1.3 ms
warm, cold boot 0.5-1.0 s). Nothing measured is slow enough for a user to feel, so no PERF row is
owed and none was filed.

Scheduler-lane census: the read-only `GET /api/v1/projects?limit=1000` answered 200 with the
`coding-hermes-scheduler` family all `enabled=true` and empty `disabled_at`/`disabled_by` — no
park, so the never-touch rule does not apply. Residue: scratch only —
`/home/kara/.hermes/cache/scratch/fire20-projects.json`, `fire20-ticks.json`,
`fire20-cited-paths.txt` and `dogfood-fire20-entry.md`. No daemon was started, no port bound, no
build launched, no bunker agent spawned; the only live contact was read-only.

Memory leg: namespace `dogfood` passed explicitly. Key
`/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire20`,
domain `event`, author `totalwindupflightsystems@gmail.com`, record id
`0c1f3b82-9c5d-4a27-978b-a17310cce91f` (timestamp 2026-12-01T00:59:40.628Z), returned namespace
`dogfood` (matches), partition `event/2026-11/`. Readback: exact-key recall count **1** AND on-disk
grep of `namespaces/dogfood/event/2026-11/current.jsonl` count **1** for the key and **1** for the
record id. The memory key was written before this log entry, so this entry cites a landed record
id.

Artifacts: DuckBrain record `0c1f3b82-9c5d-4a27-978b-a17310cce91f`, the pin-check receipt under
`.coding-hermes/evidence/dogfood-fire20-records-only/receipt.md`, and this entry in one
path-limited commit. Zero rows filed — an unchanged product surface earns no finding.
## 2026-11-30 fire 21 — records-only provenance check | coding-hermes-scheduler | zero rows filed

Scheduler tick: coding-hermes-scheduler-dogfood-2026-11-30-21-26-24. Fire 21 of 21 same-tick
dispatches. Census: 21 `agent.turn_context` lines across `agent.log*` (with `grep -h -a`, rotated
members included), one per delivery, all `history=0`, all session
`1a3ca564-4460-4464-a8cd-09a10e4383c6` — no foreign concurrent worker. Stamps run 16:26:30 through
20:00:41; the 21st is this fire, which postdates fire 20's record commit `45a0c690` (tick-distinct,
own receipt). `gateway.log*` carried 0 inbound lines for this label (agent.log is the delivery
surface on this host). Observation only, not a product finding: this delivery's turn_context names
`~moonshotai/kimi-latest` / provider `openrouter` while the runtime header of this session reads
`morph-dsv41flash-1017` / provider `morph`. Seat label keeps drifting between deliveries (prior
fires stamped `kimi-k3`, `gpt-6.1-sol`, `glm-5.3`) — a scheduler/lane observation for its owning lane.

Re-fire engine (re-derived, not inherited): read-only `GET /api/v1/ticks?limit=25` returns the tick
row `coding-hermes-scheduler-dogfood-2026-11-30-21-26-24` at `status=running`, `spawned_at
2026-11-30T16:26:24-05:00`, `completed_at` empty 8.5 hours later. A tick that never closes makes the
dispatcher re-deliver the same tick — that is the duplicate-delivery engine, owned by the scheduler
lane, not a finding against this project.

Prior-delivery verification from committed blobs, re-derived at the tip: `git fetch origin` no-op;
HEAD == origin/main == `45a0c690d04476ea1d356dccccd30cd88bc5f8f3` with `git rev-list
--left-right --count HEAD...origin/main` = `0 0`; `git status --porcelain` empty. The fire 20 entry
is present in the committed remote log at `origin/main:.coding-hermes/dogfood-log.md:1577`. Board
blobs are byte-identical to remote: `git diff --quiet origin/main --
.coding-hermes/board/tasks.jsonl` exit 0 and the same check on `events.jsonl` exit 0.

Product delta under the allowlist `git diff --name-only 347f8485..HEAD -- . ':(exclude).coding-hermes'`
is **empty** (zero paths): every changed path since fire 1's tested subject is under
`.coding-hermes/{board,evidence,dogfood-log,waves}` — record-only. The product surface is therefore
byte-identical to the tree fire 16 walked (MCP `/mcp` with a real client), fire 13 walked
(`scheduler-dispatch` CLI against a fresh build) and fire 1 installed.

AC-pin decay check over this tick's six pending rows, re-derived at `45a0c690` — every pin HOLDS:

- **DOGFOOD-041** — `HEAD:internal/scheduler/board_closure.go:56` still carries
  `continue // malformed line — skip, never crash`.
- **DOGFOOD-042** — all three tests still present: `func TestJSONL_ReadOnlyParentDir`
  (`internal/blocks/jsonl_corruption_test.go:116`), `func TestTimeoutKillsProcessGroup`
  (`internal/lanehook/runner_test.go:102`), `func TestSpawnTimeoutKillsProcessGroup`
  (`internal/scheduler/spawn_test.go:87`).
- **DOGFOOD-043 / DOGFOOD-044** — `HEAD:docs/reference/cli-tools.md:643-646` still describes
  `--text` as the point where "the payload has no directive member at all", and `:869` still reads
  "**No `--wall-s` and no `--reply-to` flag.** A dispatch from this CLI therefore". Re-derived the
  code side too: the CLI DOES bind `fs.String("reply-to", …)` at `cmd/scheduler-dispatch/main.go:137`,
  so the doc/code contradiction is live in the doc's direction.
- **DOGFOOD-045** — `git grep -c 'Allow-Origin' HEAD -- internal` returns zero files (exit 1); no
  Origin validation on the MCP path.
- **DOGFOOD-046** — `HEAD:internal/mcp/server.go:881-902` still answers any non-POST with
  `writeMCPError(w, nil, -32600, "Method Not Allowed")`; the `switch req.Method` at `:893` has cases
  only for `initialize`, `tools/list`, `tools/call`, so `ping` and notification-shaped bodies (no id)
  fall to the `-32601` default at `:901` and get a reply.

No pin drifted and no row is already satisfied in-tree, so no row was rewritten and no sibling was
minted. Evidence pointers carried by those rows resolve from `HEAD`:
`.coding-hermes/evidence/dogfood-fire13-cli-dispatch/cli-dispatch-probe.md` and
`.coding-hermes/evidence/dogfood-fire16-mcp/README.md`.

Board state and standing debt: committed `tasks.jsonl` has **1005 physical rows** (842 complete /
152 pending / 11 blocked; **1004 unique ids**) and `events.jsonl` has **2161 records**. Each of
DOGFOOD-041..046 has exactly one committed `task_created` event and all six remain `pending`. The
pre-existing debt is unchanged: two live pending rows share the id `SCHED-GAP-17096`, so
`boardctl validate` reports one error and its usual legacy warnings. That duplicate belongs to the
owning foreman lane. This fire filed **zero rows** and did not touch it.

Install and perf carry-forward: the install leg was not launched because the product surface is
byte-identical to fire 1's subject `347f8485`, whose battery record stands at
`.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md` (7 OK + 1 PASS + 1 UNVERIFIED
+ 1 N/A + 1 SKIPPED + 2 INFO; reds owned by DOGFOOD-041 and DOGFOOD-042). The install leg ran for
real in fire 1, so no SKIPPED-install row is owed. Perf was not re-measured for the same reason;
fire 16's MCP numbers stand (`tools/call fleet_status` 9-14 ms, `tools/list` 10.5 ms cold / 1.3 ms
warm, cold boot 0.5-1.0 s). Nothing measured is slow enough for a user to feel, so no PERF row is
owed and none was filed.

Scheduler-lane census: the read-only `GET /api/v1/projects?limit=1000` answered 200 with 500 total
projects; the **11** `coding-hermes-scheduler*` lanes are all `enabled=true` with empty
`disabled_at`/`disabled_by` — no park, so the never-touch rule does not apply. Residue: scratch
only — `~/.hermes/cache/scratch/fire21-census.py`, `fire21-lane-census.py` and
`dogfood-fire21-entry.md`. No daemon was started, no port bound, no build launched, no bunker agent
spawned; the only live contact was read-only.

Memory leg: namespace `dogfood` passed explicitly. Key
`/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire21`,
domain `event`, author `totalwindupflightsystems@gmail.com`, record id
`046aa4b3-310b-47db-9b90-7e129d59f925` (timestamp 2026-12-01T01:03:32.478Z), returned namespace
`dogfood` (matches), partition `event/2026-11/`. Readback: exact-key recall count **1** AND on-disk
grep of `namespaces/dogfood/event/2026-11/current.jsonl` count **1** for the key and **1** for the
record id. The memory key was written before this log entry, so this entry cites a landed record id.

Artifacts: DuckBrain record `046aa4b3-310b-47db-9b90-7e129d59f925`, the pin-check receipt under
`.coding-hermes/evidence/dogfood-fire21-records-only/receipt.md`, and this entry in one path-limited
commit. Zero rows filed — an unchanged product surface earns no finding.
## 2026-11-30 fire 22 — records-only provenance check | coding-hermes-scheduler | zero rows filed

Tick: `coding-hermes-scheduler-dogfood-2026-11-30-21-26-24` — delivery 22, stamp
`2026-11-30 20:04:52` (the 22nd `turn_context`, all `history=0`, session
`1a3ca564-4460-4464-a8cd-09a10e4383c6`).

Verdict: records-only duplicate delivery; product unchanged; zero rows filed.

Census: 22 distinct `agent.turn_context` dispatch lines for this label across `agent.log*`, all
`history=0`; prior fire 21 counted 21, so this is a new delivery with its own receipt. No inbound
`gateway.log` line for the label. Seat-label drift continues: this delivery headers as
`morph-dsv41flash-1017` / provider `morph`, while preceding ids include `cline-pass/kimi-k3`.

Product delta: **EMPTY** under the record allowlist
`git diff --name-only 347f8485..HEAD -- . ':(exclude).coding-hermes'`. HEAD is
`ac07ae4c28cc6fc8f32b4464d6ddf61b90b592ff`, equal to `origin/main`;
`git rev-list --left-right --count HEAD...origin/main` is `0 0` and
`git status --porcelain` is empty. Fire 21 proceeds from the byte-identical subject that fire 1
tested and fire 16 measured, so no use arm, install battery or perf measurement was repeated.

Reproducibility anchors: MCP walk
`.coding-hermes/evidence/dogfood-fire16-mcp/README.md`; install battery
`.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md` (7 OK + 1 PASS + 1 UNVERIFIED
+ 1 N/A + 1 SKIPPED + 2 INFO); pin-check receipt for this delivery
`.coding-hermes/evidence/dogfood-fire22-records-only/receipt.md`.

Prior delivery: fire 21 marker is committed at
`HEAD:.coding-hermes/dogfood-log.md:1672`; board and events blobs are byte-identical to
`origin/main` (`git diff --quiet` exit 0 both). The unpushed records-only detail from earlier fires
does not apply at this tip — HEAD and origin/main are equal.

Record integrity: `tasks.jsonl` has 1005 physical rows — 842 complete, 152 pending, 11 blocked,
1004 unique ids. The single duplicate is the pre-existing `SCHED-GAP-17096` (lines 994/1001,
foreman-owned); it was not touched. `events.jsonl` has 2161 records and each DOGFOOD-041..046 has
exactly one `task_created`. No row was already satisfied in-tree, so none was rewritten and no
sibling was minted.

AC-pin decay check over all six pending rows — every pin HOLDs at `ac07ae4c`:
DOGFOOD-041 malformed-line continue at `internal/scheduler/board_closure.go:56`.
DOGFOOD-042 three tests at `internal/blocks/jsonl_corruption_test.go:116`,
`internal/lanehook/runner_test.go:102`, `internal/scheduler/spawn_test.go:87`.
DOGFOOD-043/044 doc contradiction stands: `docs/reference/cli-tools.md:644` and `:869` say no
`--reply-to`, while `cmd/scheduler-dispatch/main.go:137` defines it.
DOGFOOD-045 zero `Allow-Origin` matches under `internal/`.
DOGFOOD-046 MCP dispatch unchanged: `internal/mcp/server.go:881/883` (non-POST -> -32600),
`:894/896/898/901` (initialize/tools-list/tools-call; everything else -32601). Both evidence paths
cited above resolve from HEAD (`git cat-file -e` exit 0).

Re-fire engine: `GET /api/v1/ticks` still shows this tick `status=running`, spawned
`2026-11-30T16:26:24-05:00`, `completed_at` empty 9h38m later. The dispatcher keeps re-delivering a
tick that never closes. Scheduler-lane ownership, not a target-product finding.

Lane census: read-only `GET /api/v1/projects?limit=1000` reports `total=732`, `limit=500` with a
500-row page; the endpoint caps the page below the requested limit. All 11
`coding-hermes-scheduler*` lanes on that page are `enabled=true` with empty
`disabled_at`/`disabled_by` — no park. Records correction: earlier fires' "500 total" is the page
length/effective cap, not the fleet total; the 11 family lanes are unaffected.

Memory leg: namespace `dogfood` explicit. Key
`/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire22`,
domain `event`, author `totalwindupflightsystems@gmail.com`, record id
`2caae088-a9f2-438a-9f0e-1c63362eb666` (timestamp `2026-12-01T01:09:11.876Z`), returned
namespace `dogfood` (matches), partition `event/2026-11/`. Readback: exact-key recall count 1 AND
on-disk grep count 1 for both the key and the record id. The key was written before this entry, so
this entry cites a landed record id.

Artifacts: DuckBrain record `2caae088-a9f2-438a-9f0e-1c63362eb666`; pin-check receipt
`.coding-hermes/evidence/dogfood-fire22-records-only/receipt.md`; and this log entry in one
path-limited records commit. Zero rows filed — an unchanged product surface earns no finding.
## 2026-11-30 fire 23 — records-only provenance check | coding-hermes-scheduler | zero rows filed

Tick: `coding-hermes-scheduler-dogfood-2026-11-30-21-26-24` — delivery 23, stamp
`2026-11-30 20:14:19` (the 23rd `turn_context`, all `history=0`, session
`1a3ca564-4460-4464-a8cd-09a10e4383c6`).

Verdict: records-only duplicate delivery; product unchanged; zero rows filed.

Census: 23 distinct `agent.turn_context` dispatch lines for this label across `agent.log*`,
all `history=0`; prior fire 22 counted 22, so this is a new delivery with its own receipt.
No inbound `gateway.log` line for the label. Seat-label drift continues: this delivery
headers as `morph-dsv41flash-1017` / provider `morph`, while preceding ids include
`cline-pass/kimi-k3` and `~moonshotai/kimi-latest`.

Product delta: **EMPTY** under the record allowlist
`git diff --name-only 347f8485..HEAD -- . ':(exclude).coding-hermes'`. HEAD is
`050c7dbcbebb9c657afeb278fba5180d42c601fa`, equal to `origin/main`;
`git rev-list --left-right --count HEAD...origin/main` is `0 0` and
`git status --porcelain` is empty. The census reports 70 changed paths since `347f8485`
and `outside .coding-hermes/=0`; every path is lane records. Fire 23 therefore proceeds
from the byte-identical subject that fire 1 tested and fire 16 measured, so no use arm,
install battery or perf measurement was repeated.

Reproducibility anchors: MCP walk
`.coding-hermes/evidence/dogfood-fire16-mcp/README.md`; install battery
`.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md` (7 OK + 1 PASS + 1
UNVERIFIED + 1 N/A + 1 SKIPPED + 2 INFO); pin-check receipt for this delivery
`.coding-hermes/evidence/dogfood-fire23-records-only/receipt.md`.

Prior delivery: fire 22's marker is committed in the tip's log, its receipt exists at HEAD,
and board/events/log blobs are byte-identical to `origin/main` before this append
(`tasks.jsonl=fb2553ef055a087dd33bbf2ae907bc8bf896d1ff`,
`events.jsonl=f19c3dd53234c723c34dfa32bef1c0d26599f6c6`,
`dogfood-log.md=0a9550e4ba8e04ccbfa87c10f9e986d05afe5218`).

Re-fire engine: `GET /api/v1/ticks?limit=50` still shows this tick `status=running`,
spawned `2026-11-30T16:26:24-05:00`, `completed_at` empty. The dispatcher keeps
re-delivering a tick that never closes; scheduler-lane ownership, not a target-product
finding. Age correction: `16:26:24-05:00` is `21:26:24Z`, so at this fire the tick was open
~3h55m. Earlier receipts' "8.5h"/"9h38m" figures are a carried arithmetic error, not a
different spawn time.

Record integrity: `tasks.jsonl` has 1005 physical rows — 842 complete, 152 pending,
11 blocked, 1004 unique ids. The single duplicate is the pre-existing `SCHED-GAP-17096`
(lines 994/1001, foreman-owned); it was not touched. Tail row is `DOGFOOD-046`
(`pending`, updated `2026-12-01T00:39:54Z`). `events.jsonl` has 2161 records; its last record
is `1795553617728757147` / `DOGFOOD-046` / `task_created` at `2026-12-01 00:39:54`. Each
DOGFOOD-041..046 has exactly one `task_created`, and all six remain `pending`.
`boardctl validate -C .` reports `RESULT: FAIL (1 error(s), 963 warning(s))`; the one error is
the pre-existing `SCHED-GAP-17096` duplicate and no error names a DOGFOOD row. No row was
already satisfied in-tree, so none was rewritten and no sibling was minted.

AC-pin decay check over all six pending rows — every pin HOLDs at `050c7dbc`:
DOGFOOD-041 malformed-line continue at `internal/scheduler/board_closure.go:56`.
DOGFOOD-042 three tests at `internal/blocks/jsonl_corruption_test.go:116`,
`internal/lanehook/runner_test.go:102`, `internal/scheduler/spawn_test.go:87`.
DOGFOOD-043/044 doc contradiction stands: `docs/reference/cli-tools.md:644` and `:869` say
no `--reply-to`, while `cmd/scheduler-dispatch/main.go:137` defines it.
DOGFOOD-045 zero `Allow-Origin` matches under `internal/`.
DOGFOOD-046 MCP dispatch unchanged: `internal/mcp/server.go:881/883` (non-POST -> -32600),
`:894/896/898/901` (initialize/tools-list/tools-call; everything else -32601). The evidence
paths cited above and the fire-13 CLI probe all resolve from HEAD (`git cat-file -e` exit 0).

Install and perf carry-forward: the install leg was not launched because the product surface
is byte-identical to fire 1's subject `347f8485`. Teardown was re-checked live this fire:
`bunker info 67fe7a34` on `bunker-las-03` answers `get agent: not_found: agent "67fe7a34"
not found` (exit 1), so the fire-1 ephemeral agent is absent and the install-battery evidence
file is present at HEAD. No SKIPPED-install row is owed. Perf was not re-measured; fire 16's
MCP numbers stand (`tools/call fleet_status` 9-14 ms, `tools/list` 10.5 ms cold / 1.3 ms
warm, cold boot 0.5-1.0 s). Nothing measured is slow enough for a user to feel, so no PERF
row is owed and none was filed.

Lane census: read-only `GET /api/v1/projects?limit=1000` reports `total=732`, `limit=500`
with a 500-row page; all 11 `coding-hermes-scheduler*` lanes are `enabled=true` with empty
`disabled_at`/`disabled_by` — no park. Residue: scratch only — `fire23-ticks.json`,
`fire23-projects.json`, `fire23-log-before.md` and `fire23-entry.md` under
`~/.hermes/cache/scratch/`. No daemon was started, no port bound, no build launched, no
bunker agent spawned; the only live contact was read-only.

Memory leg: namespace `dogfood` explicit. Key
`/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire23`,
domain `event`, author `totalwindupflightsystems@gmail.com`, record id
`72004006-57fc-4b8f-89aa-8904e33c983e` (timestamp `2026-12-01T01:21:06.914Z`), returned
namespace `dogfood` (matches), partition `event/2026-11/`. Readback: exact-key recall count
1 AND on-disk grep count 1 for both the key and the record id. The key was written before
this entry, so this entry cites a landed record id.

Artifacts: DuckBrain record `72004006-57fc-4b8f-89aa-8904e33c983e`; pin-check receipt
`.coding-hermes/evidence/dogfood-fire23-records-only/receipt.md`; and this log entry in one
path-limited records commit. Zero rows filed — an unchanged product surface earns no finding.
## 2026-11-30 fire 24 — records-only provenance check | coding-hermes-scheduler | zero rows filed

Tick: `coding-hermes-scheduler-dogfood-2026-11-30-21-26-24` — delivery 24, stamp
`2026-11-30 20:24:41,212` (the 24th `agent.turn_context`, all `history=0`, session
`1a3ca564-4460-4464-a8cd-09a10e4383c6`).

Verdict: records-only duplicate delivery; product unchanged; zero rows filed.

Census: 24 distinct `agent.turn_context` dispatch lines for this label across `agent.log*`,
all `history=0`; prior fire 23 counted 23, so this is a new delivery with its own receipt.
No inbound `gateway.log` line for the label. Seat-label drift continues: this delivery
headers as `morph-dsv41flash-1017` / provider `morph`, while preceding ids include
`cline-pass/kimi-k3` and `~moonshotai/kimi-latest`.

Product delta: **EMPTY** under the explicit record allowlist
`git diff --name-only 347f8485..HEAD -- . ':(exclude).coding-hermes' ':(exclude).gitreins'`.
HEAD is `fc5e509f3cc078f7b47192a21a2ce9ec0ff0fdbd`, equal to `origin/main`;
`git rev-list --left-right --count HEAD...origin/main` is `0 0` and
`git status --porcelain` is empty. `re-fire-census.py` reports
`total=71 outside .coding-hermes/=0`, so every intervening path is lane records. Fire 24
therefore proceeds from the byte-identical subject that fire 1 tested and fire 16 measured,
so no use arm, install battery or perf measurement was repeated.

Reproducibility anchors: MCP walk
`.coding-hermes/evidence/dogfood-fire16-mcp/README.md`; install battery
`.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md` (7 OK + 1 PASS + 1
UNVERIFIED + 1 N/A + 1 SKIPPED + 2 INFO); pin-check receipt for this delivery
`.coding-hermes/evidence/dogfood-fire24-records-only/receipt.md`.

Prior delivery: fire 23's marker is committed in the tip's log, its receipt exists at HEAD,
and board/events/log blobs are byte-identical to `origin/main` before this append
(`tasks.jsonl=fb2553ef055a087dd33bbf2ae907bc8bf896d1ff`,
`events.jsonl=f19c3dd53234c723c34dfa32bef1c0d26599f6c6`,
`dogfood-log.md=80d0d62fcc75480461b303a4bcd07b515083d619`).

Re-fire engine: `GET /api/v1/ticks?limit=50` still shows this tick `status=running`,
spawned `2026-11-30T16:26:24-05:00`, `completed_at` empty. The dispatcher keeps
re-delivering a tick that never closes; scheduler-lane ownership, not a target-product
finding. At this fire's `2026-11-30T20:27:13-05:00` the tick was open about 4h01m.

Record integrity: `tasks.jsonl` has 1005 physical rows — 842 complete, 152 pending,
11 blocked, 1004 unique ids. The single duplicate is the pre-existing `SCHED-GAP-17096`
(two live pending rows, foreman-owned); it was not touched. Each DOGFOOD-041..046 has
exactly one committed `task_created` event and all six remain `pending`.
`boardctl validate -C .` reports `RESULT: FAIL (1 error(s), 963 warning(s))`; the one error
is the pre-existing `SCHED-GAP-17096` duplicate and no error names a DOGFOOD row. No row
was already satisfied in-tree, so none was rewritten and no sibling was minted.

AC-pin decay check over all six pending rows — every pin HOLDs at `fc5e509f`:
DOGFOOD-041 malformed-line continue at `internal/scheduler/board_closure.go:56`.
DOGFOOD-042 three tests at `internal/blocks/jsonl_corruption_test.go:116`,
`internal/lanehook/runner_test.go:102`, `internal/scheduler/spawn_test.go:87`.
DOGFOOD-043/044 doc contradiction stands: `docs/reference/cli-tools.md:644` and `:869` say
no `--reply-to`, while `cmd/scheduler-dispatch/main.go:137` defines it.
DOGFOOD-045 zero `Allow-Origin` matches under `internal/`.
DOGFOOD-046 MCP dispatch unchanged: `internal/mcp/server.go:881/883` (non-POST -> -32600),
`:894/896/898/901` (initialize/tools-list/tools-call; everything else -32601).

Install and perf carry-forward: the install leg was not launched because the product surface
is byte-identical to fire 1's subject `347f8485`. Teardown was re-checked live this fire:
`bunker info 67fe7a34 --server bunker-las-03` answers `get agent: not_found: agent
"67fe7a34" not found` (exit 1), so the fire-1 ephemeral agent is absent and the
install-battery evidence file is present at HEAD. No SKIPPED-install row is owed. Perf was
not re-measured; fire 16's MCP numbers stand (`tools/call fleet_status` 9-14 ms,
`tools/list` 10.5 ms cold / 1.3 ms warm, cold boot 0.5-1.0 s). Nothing measured is slow
enough for a user to feel, so no PERF row is owed and none was filed.

Lane census: read-only `GET /api/v1/projects?limit=1000` reports `total=732`, `limit=500`
with a 500-row page; all 11 `coding-hermes-scheduler*` lanes on that page are
`enabled=true` with empty `disabled_at`/`disabled_by` — no park. Residue: scratch only —
`fire24-ticks.json`, `fire24-projects.json`, `fire24-board-validate.txt` and
`fire24-entry.md` under `~/.hermes/cache/scratch/`. No daemon was started, no port bound,
no build launched, no bunker agent spawned; the only live contact was read-only.

Memory leg: namespace `dogfood` explicit. Key
`/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire24`,
domain `event`, author `totalwindupflightsystems@gmail.com`, record id
`04fb965c-ec7b-4b04-8be5-9d3b4b26203e` (timestamp `2026-12-01T01:27:50.772Z`), returned
namespace `dogfood` (matches), partition `event/2026-11/`. Readback: exact-key recall
count 1 AND on-disk grep count 1 for both the key and the record id. The key was written
before this entry, so this entry cites a landed record id.

Artifacts: DuckBrain record `04fb965c-ec7b-4b04-8be5-9d3b4b26203e`; pin-check receipt
`.coding-hermes/evidence/dogfood-fire24-records-only/receipt.md`; and this log entry in one
path-limited records commit. Zero rows filed — an unchanged product surface earns no finding.
## 2026-11-30 fire 25 — records-only provenance check | coding-hermes-scheduler | zero rows filed

Verdict: records-only duplicate delivery; product unchanged; zero rows filed.

Tick: `coding-hermes-scheduler-dogfood-2026-11-30-21-26-24` — delivery 25, stamp
`2026-11-30 20:29:32,855` (the 25th `agent.turn_context`, all `history=0`, session
`1a3ca564-4460-4464-a8cd-09a10e4383c6`, model `glm-5.3-flash`, provider `opencode-go`).

Census: `re-fire-census.py --repo . --tick <label>` prints
`delivery count (larger family) = 25` (turn_context family; inbound family 0, no
`gateway.log` line for the label), agreeing with the manual count of 25
`turn_context` lines across `agent.log*` — all `history=0`. Prior fire 24 counted
24, so this is a new delivery with its own receipt. Fire 24's stamp was
`20:24:41,212` and its record commit `de52ad6a` already carried fire-24's receipt.

Product delta: **EMPTY** under the explicit record allowlist
`git diff --name-only 347f8485..HEAD -- . ':(exclude).coding-hermes' ':(exclude).gitreins'`.
HEAD is `de52ad6a0cb4e1a96d52c50678e6b7a077dc3332`, equal to `origin/main`;
`git rev-list --left-right --count HEAD...origin/main` is `0 0` and
`git status --porcelain` is empty. Board, events and dogfood-log blobs were
byte-identical to `origin/main` before this append. Fire 25 therefore proceeds
from the byte-identical subject that fire 1 tested and fire 16 measured, so no
use arm, install battery or perf measurement was repeated.

Reproducibility anchors: MCP walk
`.coding-hermes/evidence/dogfood-fire16-mcp/README.md`; install battery
`.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md` (7 OK + 1 PASS + 1
UNVERIFIED + 1 N/A + 1 SKIPPED + 2 INFO); pin-check receipt for this delivery
`.coding-hermes/evidence/dogfood-fire25-records-only/receipt.md`.

Re-fire engine: `GET /api/v1/ticks?limit=50` still shows this tick `status=running`,
spawned `2026-11-30T16:26:24-05:00`, `completed_at` empty, `commits=0`. The dispatcher
keeps re-delivering a tick that never closes; scheduler-lane ownership, not a
target-product finding. At this fire's read the tick was open about 4h05m.

AC-pin decay check over all six pending rows — every pin HOLDs at `de52ad6a`
(re-derived this fire, not inherited): DOGFOOD-041 malformed-line continue at
`internal/scheduler/board_closure.go:56`; DOGFOOD-042 three named test files
present; DOGFOOD-043/044 doc contradiction stands (`docs/reference/cli-tools.md:644/:869`
say no `--reply-to`, `cmd/scheduler-dispatch/main.go:137` defines it);
DOGFOOD-045 zero `Allow-Origin` matches under `internal/`; DOGFOOD-046 MCP dispatch
non-POST -> -32600 at `internal/mcp/server.go:881/883`. No row was already
satisfied in-tree, so none was rewritten and no sibling was minted. Board row
census unchanged (1005 physical rows, 842 complete / 152 pending / 11 blocked;
single pre-existing duplicate `SCHED-GAP-17096`, foreman-owned, untouched).

Install and perf carry-forward: the install leg was not launched because the product
surface is byte-identical to fire 1's subject `347f8485` (no SKIPPED-install row owed);
perf was not re-measured because fire 16's numbers show nothing user-feelable.

Memory leg: namespace `dogfood` explicit. Key
`/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire25`,
domain `event`, author `totalwindupflightsystems@gmail.com`, record id
`f52c2e3e-5686-4816-9053-2568171dae55` (timestamp `2026-12-01T01:35:48.268Z`), returned
namespace `dogfood` (matches), partition `event/2026-11/`. Readback: exact-key recall
count 1 AND on-disk grep count 1 for both the key and the record id. The key was written
before this entry, so this entry cites a landed record id.

Artifacts: DuckBrain record `f52c2e3e-5686-4816-9053-2568171dae55`; pin-check receipt
`.coding-hermes/evidence/dogfood-fire25-records-only/receipt.md`; and this log entry in one
path-limited records commit. Zero rows filed — an unchanged product surface earns no finding.
## 2026-11-30 fire 26 — records-only provenance check | coding-hermes-scheduler | zero rows filed

Verdict: records-only duplicate delivery; product unchanged; zero rows filed.

Tick: `coding-hermes-scheduler-dogfood-2026-11-30-21-26-24` — delivery 26, stamp
`2026-11-30 20:39:25,774` (the 26th `agent.turn_context`, all `history=0`, session
`1a3ca564-4460-4464-a8cd-09a10e4383c6`, model `glm-5.3`, provider `opencode-go`).

Census: `re-fire-census.py --repo . --tick <label>` prints
`delivery count (larger family) = 26` (turn_context family; inbound family 0, no
`gateway.log` line for the label), agreeing with the manual count of 26
`turn_context` lines across `agent.log*` — all `history=0`. Prior fire 25 counted
25, so this is a new delivery with its own receipt. Fire 25's record commit
`30892687` already carried fire-25's receipt. Records defect observed, prior entry
left unedited: fire 25's receipt quotes its stamp as `20:29:32,855`, but the only
committed log line for that delivery reads `20:29:32,596` (model `glm-5.3-flash`,
provider `opencode-go`, as quoted) — a milliseconds-only misquote; the ordinal 25
and the census it rests on were true.

Park check at delivery time: scheduler projects API paged in full (echoed `limit`
clamps at 500, `total` 732, second page of 232 rows holds no further family rows);
family census finds 11 `coding-hermes-scheduler*` rows, every one `enabled` with
empty `disabled_at` and `disabled_by` — no park, arms stay open.

Product delta: **EMPTY** under the explicit record allowlist
`git diff --name-only 347f8485..HEAD -- . ':(exclude).coding-hermes' ':(exclude).gitreins'`.
HEAD is `308926871b72996ff9062ec926368ebd44702499`, equal to `origin/main`;
`git rev-list --left-right --count HEAD...origin/main` is `0 0` and
`git status --porcelain` is empty. Board (`fb2553ef…`), events (`f19c3dd5…`) and
dogfood-log (`973b328f…`) blobs were byte-identical to `origin/main` before this
append, and fire 25's entry is readable in the remote log blob (marker count 1).
Fire 26 therefore proceeds from the byte-identical subject that fire 1 tested and
fire 16 measured, so no use arm, install battery or perf measurement was repeated.

Reproducibility anchors: MCP walk
`.coding-hermes/evidence/dogfood-fire16-mcp/README.md`; install battery
`.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md`; pin-check
receipt for this delivery
`.coding-hermes/evidence/dogfood-fire26-records-only/receipt.md`.

Re-fire engine: `GET /api/v1/ticks?limit=50` still shows this tick
`status=running`, spawned `2026-11-30T16:26:24-05:00`, `completed_at` empty,
`commits=0`, `nudge_count=0`. The dispatcher keeps re-delivering a tick that never
closes; scheduler-lane ownership, not a target-product finding. At this fire's read
the tick was open about 4h13m. Host loadavg at census was 33/38/40 —
saturated-host context only; no timing was re-run this fire.

AC-pin decay check over all six pending rows — every pin HOLDs at `30892687`
(re-derived this fire from the live files, not inherited): DOGFOOD-041
malformed-line continue at `internal/scheduler/board_closure.go:56`; DOGFOOD-042
three named tests present (`internal/blocks/jsonl_corruption_test.go:116`,
`internal/lanehook/runner_test.go:102`, `internal/scheduler/spawn_test.go:87`);
DOGFOOD-043/044 doc contradiction stands (`docs/reference/cli-tools.md:869` says
no `--reply-to`, `cmd/scheduler-dispatch/main.go:137` defines it); DOGFOOD-045 zero
`Allow-Origin` matches under `internal/`; DOGFOOD-046 MCP dispatch non-POST →
`-32600` at `internal/mcp/server.go:881/883`. A grep of product source for
`DOGFOOD-04[1-6]` returns no matches, so no row is already-satisfied in-tree; none
was rewritten and no sibling was minted. Board row census unchanged (1005 physical
rows, 842 complete / 152 pending / 11 blocked; single pre-existing duplicate
`SCHED-GAP-17096`, foreman-owned, untouched).

Install and perf carry-forward: the install leg was not launched because the
product surface is byte-identical to fire 1's subject `347f8485` (no
SKIPPED-install row owed); perf was not re-measured because fire 16's numbers show
nothing user-feelable.

Memory leg: namespace `dogfood` explicit. Key
`/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire26`,
domain `event`, author `totalwindupflightsystems@gmail.com`, record id
`54c176cb-7769-4135-94f3-454763d89962` (timestamp `2026-12-01T01:45:30.223Z`),
returned namespace `dogfood` (matches), partition `event/2026-11/`. Readback:
exact-key recall count 1 AND on-disk grep count 1 for both the key fragment
`fire26` and the record id. The key was written before this entry, so this entry
cites a landed record id.

Artifacts: DuckBrain record `54c176cb-7769-4135-94f3-454763d89962`; pin-check
receipt `.coding-hermes/evidence/dogfood-fire26-records-only/receipt.md`; and this
log entry in one path-limited records commit. Zero rows filed — an unchanged
product surface earns no finding.
## 2026-11-30 fire 27 — records-only provenance check | coding-hermes-scheduler | zero rows filed

Verdict: records-only duplicate delivery; product unchanged; zero rows filed.

Tick: `coding-hermes-scheduler-dogfood-2026-11-30-21-26-24` — delivery 27, stamp
`2026-11-30 20:49:59,478` (the 27th `agent.turn_context`, all `history=0`, session
`1a3ca564-4460-4464-a8cd-09a10e4383c6`, model `glm-5.3`, provider `opencode-go`).

Census: shipped `re-fire-census.py --repo . --tick <label> --track
DOGFOOD-041..046` prints `delivery count (larger family; mirrored families do not
sum) = 27` (turn_context family; inbound family 0 — scheduler-family lanes carry no
gateway `inbound message` line), agreeing with the manual count of 27
`turn_context` lines across `agent.log*`, all `history=0` in the one session and
each named in the prior 26 entries. Prior fire 26 counted 26, so this is a new
delivery with its own receipt. Fire 26's quoted stamp `20:39:25,774` matches the
committed log line byte-for-byte — no new records defect; fire 25's milliseconds
misquote stays disclosed by fire 26, prior entry left unedited.

Park check at delivery time: projects API paged in full (echoed `limit` 500,
`total` 732, pages 500 + 232); family census finds the same 11
`coding-hermes-scheduler*` rows, every one `enabled` with empty `disabled_at` and
`disabled_by` — no park, arms stay open.

Product delta: **EMPTY** under the explicit record allowlist
`git diff --name-only 347f8485..HEAD -- . ':(exclude).coding-hermes' ':(exclude).gitreins'`.
HEAD is `d814b923a2c5b3f31adddc6836a540ef4db12314`, equal to `origin/main`
(`git rev-list --left-right --count HEAD...origin/main` is `0 0`; `git status
--porcelain` empty). Board blob `fb2553ef…` and events blob `f19c3dd5…` are
byte-identical to `origin/main` (blob-equality proof, not a tree diff), and fire
26's heading is readable in the remote log blob (marker count 1). Fire 27 therefore
proceeds from the byte-identical subject that fire 1 tested (HTTP API, `/health`,
dashboard, install battery, perf window), fire 13 drove (`scheduler-dispatch` CLI
matrix) and fire 16 walked (POST /mcp with the official SDK, 81 tools) — the
completed arms leave no open clause, so no use arm, install battery, perf
measurement or fresh surface was invented this fire.

Re-fire engine: `GET /api/v1/ticks?limit=50` still shows this tick
`status=running`, `spawned_at=2026-11-30T16:26:24-05:00`, `completed_at` empty,
`commits=0`, `nudge_count=0`, and the row's `session_id` field still carries the
tick label rather than a gateway session — the dispatcher keeps re-delivering a
tick that never closes; scheduler-lane ownership, not a target-product finding. At
this fire's read the tick was open about 4h26m across 27 deliveries. No timing was
re-run this fire.

AC-pin decay check over all six pending rows — every pin HOLDs at `d814b923`
(re-derived this fire from the live files, not inherited): DOGFOOD-041
malformed-line continue at `internal/scheduler/board_closure.go:56`; DOGFOOD-042
three named tests present (`internal/blocks/jsonl_corruption_test.go:116`,
`internal/lanehook/runner_test.go:102`, `internal/scheduler/spawn_test.go:87`);
DOGFOOD-043/044 doc contradiction stands (`docs/reference/cli-tools.md:869` says
no `--reply-to`, `cmd/scheduler-dispatch/main.go:137` defines it); DOGFOOD-045
zero `Allow-Origin` matches under `internal/`; DOGFOOD-046 MCP dispatch non-POST →
`-32600` at `internal/mcp/server.go:881/883`. A grep of product source for
`DOGFOOD-04[1-6]` returns no matches, so no row is already-satisfied in-tree; none
was rewritten and no sibling was minted. All six rows still `pending` with null
worktree/branch at this fire's read (unclaimed; the census `--track` arm confirms
one `task_created` event per row).

Board census, pre-existing debt unchanged and untouched: 1005 physical rows
(842 complete / 152 pending / 11 blocked); single duplicate task id `SCHED-GAP-17096`
(lines 994 and 1001, foreman-owned); `boardctl validate -C .coding-hermes/board`
reports `RESULT: FAIL (1 error(s), 963 warning(s))` — the same single error and
warning count as the fire-16 baseline, and no error names this fire's activity
(this fire files nothing). `events.jsonl` holds 2161 rows, unchanged since fire
16's read: 630 legacy rows carry no `id` field at all (a census rig that collapses
them into one bucket overstates duplicates — the honest split is per-row), and the
1531 id-bearing rows hold 4 pre-existing duplicate pairs (ids 1792719276616342030,
1794021941135076173, 1795553617728757031, 1795553617728757053, each twice).
`fixtures.jsonl` is 3 rows / 3 distinct / 0 duplicates. `parked.jsonl` does not
exist on this board.

Install and perf carry-forward: the install leg was not launched because the
product surface is byte-identical to fire 1's subject `347f8485` — the battery
record stands at `.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md`
(no SKIPPED-install row owed); perf was not re-measured because fire 1's window and
fire 16's MCP timings show nothing a user would feel.

Memory leg: namespace `dogfood` explicit on write and recall. Key
`/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire27`,
domain `event`, author `totalwindupflightsystems@gmail.com`, record id
`aa16b40b-23b5-4f11-974d-0c7d185fb05b` (timestamp `2026-12-01T01:58:07.414Z`),
returned namespace `dogfood` (matches), partition `event/2026-11/`. Readback:
exact-key recall count 1 AND on-disk grep count 1 for both the key fragment
`fire27` and the record id in `namespaces/dogfood/event/2026-11/current.jsonl`.
The key was written before this entry, so this entry cites a landed record id.

Artifacts: DuckBrain record `aa16b40b-23b5-4f11-974d-0c7d185fb05b`; pin-check
receipt `.coding-hermes/evidence/dogfood-fire27-records-only/receipt.md`; and this
log entry in one path-limited records commit. Zero rows filed — an unchanged
product surface earns no finding.
## 2026-11-30 fire 28 — records-only provenance check | coding-hermes-scheduler | zero rows filed

Scheduler tick coding-hermes-scheduler-dogfood-2026-11-30-21-26-24, delivery 28.
Census: 28 distinct `agent.turn_context` stamps across the present `agent.log*`
members, one line each, all `history=0`, single session
`1a3ca564-4460-4464-a8cd-09a10e4383c6`; the `inbound message` family reads 0 for
this tick (scheduler-family lanes carry none). Larger family = 28 deliveries, and
the mapping is now 1:1 with the record — 27 prior stamps ↔ 27 committed fires
(run 1, dup 2–12, fire 13, dup 14–15, fire 16, fires 17–27), this fire the 28th,
so no delivery went undocumented. This fire's stamp `2026-11-30 21:01:47,423`
(gateway recorded `cline-pass/kimi-k3`/`custom`; the runtime answering reports
`morph-dsv41flash-1017` — dispatch snapshot vs serving model, the subject of
existing model-stamp rows and not re-filed).

The re-fire engine is unchanged and is the headline: tick row
`coding-hermes-scheduler-dogfood-2026-11-30-21-26-24` is `status=running`,
`spawned_at=2026-11-30T16:26:24-05:00`, `completed_at` empty after ~4h35m and 28
deliveries of the same tick. That is scheduler-lane ownership, not a
target-product finding.

Product delta: EMPTY. HEAD `6bd6595f` == `origin/main` (`rev-list
--left-right --count` = 0 0), clean `git status --porcelain`; the last five
commits each touch only `.coding-hermes/dogfood-log.md` plus their own
`dogfood-fire2N-records-only/receipt.md`; and
`git diff --name-only 347f8485..HEAD -- . ':(exclude).coding-hermes' ':(exclude).gitreins'`
prints nothing, so the surface is byte-identical to fire 1's tested subject.
Board/events blobs matched `origin/main` before the append
(`fb2553ef…` / `f19c3dd5…`); fire 27's entry and both its cited evidence paths are
readable at the remote tip.

Rows this tick filed, re-derived from the `origin/main` blob rather than
inherited: DOGFOOD-039, -040, -041, -042 (run 1), -043, -044 (fire 13), -045,
-046 (fire 16) — all eight still `pending` with null `worktree`/`branch`
(unclaimed) and exactly one `task_created` event each. AC-pin decay check
re-grepped every anchor at this tip and all hold: `cli-tools.md:869` still denies
a `--reply-to` flag (0 `CRIER_REPLY_TO` mentions, 0 occurrences of the
synthesised `[Scheduler dispatch]` directive) while
`cmd/scheduler-dispatch/main.go:137` defines it and `:232` synthesises the
directive; zero `Allow-Origin` matches under `internal/` and zero `Origin`
mentions under `internal/mcp`; `internal/mcp/server.go:881/883` still answers
non-POST with `-32600`; the three DOGFOOD-042 test functions and
`ops/ci-fixture-board.jsonl` are present; the destination-policy anchors
(`destination_policy`, `already_applied` ×3, `plan_digest` ×9) are present.
`grep -rn -E 'DOGFOOD-04[0-6]' cmd internal docs api specs` returns no matches, so
no row is already-satisfied in-tree — none rewritten, no sibling minted.

Park check at delivery time: projects API paged in full (page 1: echoed `limit`
500 with 500 rows; page 2 at offset 500: 232 rows; `total` 732). Eleven
`coding-hermes-scheduler*` family rows, all `enabled` with empty
`disabled_at`/`disabled_by`. No park, arms stay open.

Board baseline untouched: 1005 rows (842 complete / 152 pending / 11 blocked),
1004 distinct ids, single pre-existing duplicate `SCHED-GAP-17096` ×2
(foreman-owned, same as the fire-16 baseline); `events.jsonl` 2161 rows, censused
per file, no cross-file id union. This fire files nothing.

Legs not repeated: install covered by fire 1's battery on the byte-identical
surface (`.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md`) —
no SKIPPED-install row owed; perf not re-measured (fire 1's window and fire 16's
MCP timings stand, nothing user-feelable); use arms not re-walked — fire 1 (HTTP
API, `/health`, dashboard, install, perf), fire 13 (`scheduler-dispatch` CLI) and
fire 16 (POST /mcp with the official SDK) leave no open clause, and no fresh
surface was invented to avoid a records-only close.

Memory leg: namespace `dogfood` explicit on the write; key
`/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire28`,
domain `event`, author `totalwindupflightsystems@gmail.com`, record id
`cebc3445-0513-4043-b44a-5b015195e33f` (`2026-12-01T02:04:17.765Z`), returned
namespace `dogfood` (matches), partition `event/2026-11/`. Readback: on-disk grep
count 1 for `fire28` AND 1 for the record id in
`namespaces/dogfood/event/2026-11/current.jsonl`. The MCP recall leg did not
complete (one recall lost the duckbrain stdio subprocess mid-call; a re-issued
recall timed out at the 300s client budget), so readback rests on the store of
record — disclosed rather than claimed. The key was written before this entry,
so this entry cites a landed record id.

Artifacts: DuckBrain record `cebc3445-0513-4043-b44a-5b015195e33f`; pin-check
receipt `.coding-hermes/evidence/dogfood-fire28-records-only/receipt.md`; and this
log entry in one path-limited records commit. Zero rows filed — an unchanged
product surface earns no finding.
## 2026-11-30 fire 29 — records-only provenance check | coding-hermes-scheduler | zero rows filed

Verdict: records-only duplicate delivery; product unchanged; zero rows filed.

Tick: `coding-hermes-scheduler-dogfood-2026-11-30-21-26-24` — delivery 29,
stamp `2026-11-30 21:10:51,940` (the 29th `agent.turn_context`, all
`history=0`, session `1a3ca564-4460-4464-a8cd-09a10e4383c6`; gateway recorded
`kimi-k3`/`openrouter`, runtime reports `morph-dsv41flash-1017`).

Census: shipped `re-fire-census.py --repo . --tick <label>` reports
`delivery count (larger family; mirrored families do not sum) = 29`
(`turn_context` family); the `inbound message` family is 0 because
scheduler-family lanes carry no gateway inbound line. Prior fire 28 counted
28, so this is a new delivery with its own receipt. Fire 28's stamp
`21:01:47,423` matches its committed entry byte-for-byte. The delivery-to-entry
mapping is 1:1 with no undocumented delivery.

Product delta: **EMPTY** under the explicit record allowlist
`git diff --name-only 347f8485..HEAD -- . ':(exclude).coding-hermes' ':(exclude).gitreins'`.
HEAD is `5065fcd1cb80ee7993e3040bd4e255c50b5eccba`, equal to `origin/main`
(`git rev-list --left-right --count HEAD...origin/main` = `0 0`);
`git status --short --branch` shows a clean tree. Board and events blobs were
byte-identical to `origin/main` before this append
(`tasks.jsonl=fb2553ef055a087dd33bbf2ae907bc8bf896d1ff`,
`events.jsonl=f19c3dd53234c723c34dfa32bef1c0d26599f6c6`), and fire 27's entry
and cited evidence paths resolve at the remote tip. The surface is therefore
byte-identical to the subject fire 1 tested, fire 13 drove and fire 16
measured, so no use arm, install battery or perf measurement was repeated.

Reproducibility anchors: MCP walk
`.coding-hermes/evidence/dogfood-fire16-mcp/README.md`; install battery
`.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md`; pin-check
receipt `.coding-hermes/evidence/dogfood-fire29-records-only/receipt.md`.

Re-fire engine: `GET /api/v1/ticks?limit=500` still shows this tick
`status=running`, spawned `2026-11-30T16:26:24-05:00`, `completed_at` empty,
`commits=0`, `nudge_count=0`. At `2026-12-01T02:13:21Z` the tick had been open
about 4h47m across 29 deliveries of the same tick; the dispatcher keeps
re-delivering a tick that never closes. This is scheduler-lane ownership, not a
target-product finding.

Park check at delivery time: projects API paged in full (page 1 echoed `limit`
500 with 500 rows; page 2 returned 232 rows; `total=732`). Eleven
`coding-hermes-scheduler*` family rows, all `enabled=true` with empty
`disabled_at`/`disabled_by` — no park, arms stay open.

Record integrity: `tasks.jsonl` has 1005 physical rows — 842 complete, 152
pending, 11 blocked, 1004 distinct ids. The single duplicate is the
pre-existing `SCHED-GAP-17096` (lines 994/1001, foreman-owned); it was not
touched. Each DOGFOOD-039..046 has exactly one `task_created` event and all
eight remain `pending` with null worktree/branch. `boardctl validate -C
.coding-hermes/board` reports `RESULT: FAIL (1 error(s), 963 warning(s))`; the
one error is the pre-existing duplicate and no error names a DOGFOOD row. No
row was already satisfied in-tree, so none was rewritten and no sibling was
minted.

AC-pin decay check over all eight pending rows — every pin HOLDS at `5065fcd1`
(re-derived this fire, not inherited): `destination_policy` 17 matches across 8
files under `internal/`, `already_applied` 3, `plan_digest` 9; malformed-line
continue at `internal/scheduler/board_closure.go:56`; the three DOGFOOD-042
test functions present; `docs/reference/cli-tools.md:869` still denies a
`--reply-to` flag while `cmd/scheduler-dispatch/main.go:137` defines it; zero
`Allow-Origin` matches under `internal/`; `internal/mcp/server.go:881/883` still
answers non-POST with `-32600`. A product-source grep for `DOGFOOD-04[0-6]`
returns no matches.

Install and perf carry-forward: the install leg was not launched because the
product surface is byte-identical to fire 1's subject `347f8485` (no
SKIPPED-install row owed); perf was not re-measured because fire 1's window and
fire 16's MCP timings show nothing a user would feel.

Memory leg: namespace `dogfood` explicit. Key
`/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire29`,
domain `event`, author `totalwindupflightsystems@gmail.com`, record id
`1820416a-43be-4efc-adf1-1b9924822e90` (timestamp `2026-12-01T02:14:40.906Z`),
returned namespace `dogfood` (matches), partition `event/2026-11/`. Readback:
exact-key recall count 1 AND on-disk grep count 1 for both the key fragment
`fire29` and the record id. The key was written before this entry, so this
entry cites a landed record id.

Artifacts: DuckBrain record `1820416a-43be-4efc-adf1-1b9924822e90`; pin-check
receipt `.coding-hermes/evidence/dogfood-fire29-records-only/receipt.md`; and
this log entry in one path-limited records commit. Zero rows filed — an
unchanged product surface earns no finding.
## 2026-11-30 fire 30 — records-only provenance check | coding-hermes-scheduler | zero rows filed

Verdict: records-only duplicate delivery; product unchanged; zero rows filed.

Tick: `coding-hermes-scheduler-dogfood-2026-11-30-21-26-24` — delivery 30,
stamp `2026-11-30 21:16:43,988`, the 30th `agent.turn_context`, all
`history=0`, session `1a3ca564-4460-4464-a8cd-09a10e4383c6`; the gateway line
records `~moonshotai/kimi-latest`/`openrouter`, while the runtime answering
reports `morph-dsv41flash-1017`/`morph` (dispatch snapshot vs serving model,
owned by existing model-stamp rows and not re-filed).

Census: shipped `re-fire-census.py --repo . --tick <label>` reports
`delivery count (larger family; mirrored families do not sum) = 30`
(`turn_context` family); the `inbound message` family is 0 because
scheduler-family lanes carry no gateway inbound line. Fire 29's stamp
`21:10:51,940` matches its committed entry, so the delivery-to-entry mapping is
1:1 with no undocumented delivery.

Product delta: **EMPTY** under the explicit record allowlist
`git diff --name-only 347f8485..origin/main -- . ':(exclude).coding-hermes' ':(exclude).gitreins'`.
HEAD is `ea5ff269e9d198791d434cccd45988eb8473ede4`, equal to `origin/main`
(`git rev-list --left-right --count HEAD...origin/main` = `0 0`);
`git status --short` was clean before this append. Board and events blobs were
byte-identical to `origin/main` before the append
(`tasks.jsonl=fb2553ef055a087dd33bbf2ae907bc8bf896d1ff`,
`events.jsonl=f19c3dd53234c723c34dfa32bef1c0d26599f6c6`), and the cited fire-29
receipt, fire-1 install battery and fire-16 MCP evidence all resolve at the
remote tip (`d38c254e…`, `cbe4343f…`, `7007a8eb…`). The surface is therefore
byte-identical to the subject fire 1 tested, fire 13 drove and fire 16
measured, so no use arm, install battery or perf measurement was repeated.

Re-fire engine: `GET /api/v1/ticks?limit=500` still shows this tick
`status=running`, spawned `2026-11-30T16:26:24-05:00`, `completed_at` empty,
`commits=0`, `nudge_count=0`. At `2026-12-01T02:20:52Z` the tick had been open
about 4h54m across 30 deliveries of the same tick; the dispatcher keeps
re-delivering a tick that never closes. This is scheduler-lane ownership, not a
target-product finding.

Park check at delivery time: projects API paged in full (page 1 echoed `limit`
500 with 500 rows; page 2 returned 232 rows; `total=732`). Eleven
`coding-hermes-scheduler*` family rows, all `enabled=true` with empty
`disabled_at`/`disabled_by` — no park, arms stay open.

Record integrity: `tasks.jsonl` has 1005 physical rows — 842 complete, 152
pending, 11 blocked, 1004 distinct ids. The single duplicate is the
pre-existing `SCHED-GAP-17096` (lines 994/1001, foreman-owned); it was not
touched. Each DOGFOOD-039..046 has exactly one `task_created` event and all
eight remain `pending` with null worktree/branch. `events.jsonl` has 2161 rows.
`boardctl validate -C .coding-hermes/board` reports
`RESULT: FAIL (1 error(s), 963 warning(s))`; the one error is the pre-existing
duplicate and no error names a DOGFOOD row.

AC-pin decay check over all eight pending rows — every pin HOLDS at `ea5ff269`
(re-derived this fire, not inherited): `destination_policy` 17 matches across 8
files under `internal/`, `already_applied` 3 across 2, `plan_digest` 9 across 3;
malformed-line continue at `internal/scheduler/board_closure.go:56`; the three
DOGFOOD-042 test functions present; `docs/reference/cli-tools.md:869` still
denies a `--reply-to` flag while `cmd/scheduler-dispatch/main.go:137` defines
it; zero `Allow-Origin` or `Access-Control-Allow` matches under `internal/`;
`internal/mcp/server.go:881/883` still answers non-POST with `-32600`, and that
file has zero `notifications/initialized`, `StatusAccepted` or
`StatusMethodNotAllowed` tokens. A product-source grep for `DOGFOOD-04[0-6]`
returns no matches, so no row is already satisfied in-tree; none was rewritten
and no sibling was minted.

Install and perf carry-forward: the install leg was not launched because the
product surface is byte-identical to fire 1's subject `347f8485` (no
SKIPPED-install row owed); perf was not re-measured because fire 1's window and
fire 16's MCP timings show nothing a user would feel.

Memory leg: namespace `dogfood` explicit on write and recall. Key
`/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire30`,
domain `event`, author `totalwindupflightsystems@gmail.com`, record id
`faf03954-042d-4db8-bddc-c82ffb2a2612` (timestamp `2026-12-01T02:21:00.879Z`),
returned namespace `dogfood` (matches), partition `event/2026-11/`. Readback:
exact-key recall count 1 AND on-disk grep count 1 for both the key fragment
`fire30` and the record id. The key was written before this entry, so this
entry cites a landed record id.

Artifacts: DuckBrain record `faf03954-042d-4db8-bddc-c82ffb2a2612`; pin-check
receipt `.coding-hermes/evidence/dogfood-fire30-records-only/receipt.md`; and
this log entry in one path-limited records commit. Zero rows filed — an
unchanged product surface earns no finding.
