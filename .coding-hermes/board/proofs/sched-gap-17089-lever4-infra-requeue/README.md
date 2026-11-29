# SCHED-GAP-17089 — Lever-4 filing evidence (infra-error requeue)

Filed: 2026-11-29, lane: lever-4 board-filing (owner-authorized task, 2026-11-29 chat).
Owner census: 619 of 1,956 foreman ticks in 14d died on gateway connection-refused /
HTTP 429 (Too many concurrent runs) / HTTP 5xx / 3h tick-timeout. Owner ruling verbatim:
an infra-error tick does not count as that iteration — the tick is put into the head of
the line again for the next time it can be dispatched. Owner HELD the gateway
max-concurrent cap change (44→64): out of scope for this row.

## File:line map (repo coding-herms-scheduler, tree at 8bb673d2, 2026-11-29)

How ticks.error is populated:
- internal/scheduler/lifecycle.go:686 — `UPDATE ticks SET status=?, outcome=?, ... error=? ...`
  inside LifecycleTracker.complete (entry points Complete :401 / CompleteWithRepair :416).
- internal/scheduler/lifecycle.go:471 — the failure_reason stamp: transport-class text is
  classified and stamped into ticks.failure_reason; empty = not transport-class.
- Spawn-phase failures book through noteSpawnFailureClassed (internal/scheduler/spawn.go:580).
- 3h-tick-deadline text producer: Spawner.tickDeadlineTimeout (internal/scheduler/spawn.go:804,
  error text "tick-timeout wall <d>: … [phase=gateway_call …]" at :812).

Existing infra-vs-failure taxonomy (single authority, SCHED-GAP-173):
- HarnessFailure(errText) — internal/scheduler/failureclass.go:48. Markers include
  "connection refused" (:58), "too many concurrent runs" = the gateway 429 admission
  limiter (:82), "tick deadline exceeded" (:92); HTTP 5xx via isGatewayHTTP5xx (:142).
- failureReasonClass(errText) — internal/scheduler/alert_escalation.go:651 — closed
  vocabulary: gateway_drain, gateway_5xx, gateway_transport, operator_restart,
  session_silent, sleep_poll, hook_failed, instant_turn. Non-empty ⇒ harness verdict.
- isGatewayHTTP5xx — internal/scheduler/alert_escalation.go:724 (requires the
  "http 5xx"-shaped status token; body mentions cannot flip the class).
- host/work discrimination: failureCause — internal/scheduler/failure_cause.go:58
  (failure_reason non-empty OR HarnessFailure ⇒ host; else work; lookup fails CLOSED
  to work). loadHostFailureLanes :110 is the per-eval grouped query.

How cooldown restart is applied post-tick (SCHED-GAP-214):
- lifecycle.Complete stamps projects.last_tick_status (migration v38); failed ⇒ the
  SCHED-GAP-124 tasks waiver stands down (lastTickStatusFailed, internal/scheduler/
  admission_mode.go:266; abort excluded :269-279).
- Full-cooldown consumption for a failed tick is enforced at THREE packer paths:
  internal/scheduler/packer.go:592 (legacy non-namespace), packer_select.go:389 and
  multipool_packer.go:459 (namespace packers) — and inside the ONE shared admission
  predicate effectiveCooldownGate (internal/scheduler/schedgap1666.go:184, LastTickStatus
  input :128-132, failed_cooldown reason) that every entry point consults (SCHED-GAP-1666).
- Eligibility mirror: internal/scheduler/loop.go:1868-1884 (GAP-050: packer skips ⇒ mirror
  never counts eligible).

Existing retry/pacing code paths (precedent machinery):
- SCHED-GAP-17036 host-floor: host-caused failure paces the tasks waiver on the SHORT
  floor instead of full cooldown — failure_cause.go:52 built-in 60s floor, hostFailurePacingFloor
  :68 (reads --tasks-pacing), hostFailurePacingDeferred :80; applied at packer.go:592-598,
  packer_select.go:389-399, multipool_packer.go:459-473, mirrored loop.go:1868-1884.
  Implementation landed (commit 441cc194, worker complete 2026-11-29 04:45Z; row itself
  still pending, blocked on remote CI).
- SCHED-GAP-136 post-tick pacing: internal/scheduler/tasks_pacing.go — 60s fleet default
  (--tasks-pacing) + 20% jitter, tasksPacingDeferredJittered :93; mirror tasksPacingDeferred :109.
- Gateway Retry-After: GatewayStatusError.RetryAfter parsed in gateway_client.go:608-618
  (decl :52-58), honored as a FLOOR by gatewayRetrySleep (spawn.go:1133) in the GAP-080 retry loop.
- SCHED-GAP-133 FailureBackoff keys on consecutive_failures > 1 — but SCHED-GAP-143
  (spawn.go:580-586) deliberately leaves consecutive_failures untouched for transport-class
  failures, so the backoff never fires for infra deaths. Any retry cap must therefore use
  NEW persistent state, not consecutive_failures (which FailureBackoff and auto-disable read).
- SCHED-GAP-170 gateway-health gate: defer-not-drop pre-spawn admission; evaluate()
  liveness ping pauses spawns when the gateway is unreachable.

Gap vs ruling: today an infra-failed tick consumes the FULL effective cooldown on
cooldown-mode lanes (7200s default) and the shared predicate; on tasks-waiver lanes it
consumes the 60s/60s-jitter floor (17036). Neither is the owner's ruling: the cadence slot
must not be consumed at all — the lane is eligible again at the next evaluation — bounded
by a max-3-consecutive infra-retry cap that falls back to normal cadence.

## Filing measurements

- boardctl validate baseline BEFORE append: RESULT: OK (958 warning(s)) — snapshot
  /tmp/board-pre-lever4.jsonl, /tmp/events-pre-lever4.jsonl.
- Next SCHED-GAP id from board_next_id.py: SCHED-GAP-17089 (asserted absent at append time).
- Dedupe sweep (title+reasoning, root-cause terms): only SCHED-GAP-214 (complete, the
  opposite ruling), SCHED-GAP-17036 (pending, short-floor sibling — cross-cited, not
  duplicated), SCHED-GAP-16975 (complete, premise refuted — adaptive escalation),
  SCHED-429-001 (complete — 429 deferral classification). No existing row names
  zero-consumption requeue + retry cap through the shared predicate.
