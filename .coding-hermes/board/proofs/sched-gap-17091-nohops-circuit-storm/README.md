# SCHED-GAP-17091 evidence — the 2026-11-30 no-hops circuit storm

Measured 2026-11-30 by the lever-board-filing lane (rows-only tick; live gateway
and router touched read-only, nothing mutated).

## Incident facts (owner census, 2026-11-30)

- 06:25Z, under host saturation, 102 circuit pairs opened simultaneously.
- 139 failed ticks in the storm window.
- Backup preserved at `/home/kara/.hermes/model-router/circuit-state.json.bak-storm-20261130`
  (mode 0600, outside the repo — hashes recorded here, bytes stay on host).
- Cleared manually the same day; zero re-opens since.

## Parse of the preserved backup (this lane's measurement)

- file: `circuit-state.json.bak-storm-20261130`, sha256
  `867a16c132719a6e5829630108e5eb6584ba80e45d2a70b6c2bf8582fe9a547d`
- top-level shape: `{version, pairs, v2}`; `pairs` carries 103 entries.
- 47 pairs carry `reason` containing `no-hops` / `gateway failure` with
  `class="api_down"`.
- representative entry `/pairs/zai-glm/glm-5.3-flash`:
  `failures=33, open_until=2026-11-30T07:08:38+00:00, last_failure=2026-11-30T06:38:38+00:00,`
  `reason="gateway failure: gateway POST: HTTP 503: no open hop for this request failure_reason: no-hops",`
  `class="api_down", cooldown_s=1800`.
- entry key shape: `{failures, open_until, last_failure, reason, class, cooldown_s}`
  — exactly the shape `router_circuit.py` writes.

## The write site chain (read this code before implementing)

1. `internal/scheduler/spawn.go:2774-2776` — the storm site:
   `if !circuitFailureRecorded && ClassifyGatewayError(gwErr) != GatewayErrClassRateLimited429 {`
   `s.recordCircuitFailure(provider, model, "gateway failure: "+gwErr.Error()) }`
   — recorded on EVERY gateway error except 429; the no-hops 503 matches nothing.
2. `internal/scheduler/spawn.go:2469` — failed-session path records
   `"gateway response "+resp.Status` body-blind (a 503 no-hops session failure
   there bypasses any text predicate).
3. `internal/scheduler/spawn.go:856-864` — `Spawner.recordCircuitFailure`.
4. `internal/scheduler/circuit_client.go:106-110` — `RecordFailure` argv is
   `record-failure provider model [reason]` — NO `--class` is ever passed.
5. `~/.hermes/scripts/router_circuit.py:129` — `api_down` hard-class cooldown
   1800s; `:627` — `record_failure` default `fclass='api_down'`; `:123` /
   `:542` — `HARD_CLASSES` + `_open_provider_breaker`: 3+ same-class pairs in
   the window open a provider-wide breaker.

## The classifier that already existed and was not consulted

- `internal/scheduler/gateway_client.go:91` — `routerRefusalMarkers`
  (`no open hop`, `no-hops`, `no hops`, `unservable-rating`, `registry-missing`,
  `no eligible model`), deliberately synced to the task-router's
  `_ROUTER_GENERATED_MARKERS` (router_server.py:4305, TR-340/TR-172).
- `internal/scheduler/gateway_client.go:100` — `isRouterRefusal` (503 + marker
  in body). Used by the chain-walk routing (a refusal advances the chain —
  correct), but NOT by the circuit-record site — so one empty-ladder response
  advanced the chain AND blackened every pair the chain walked through, which
  closed more circuits, emptied the ladder further and opened more pairs:
  the self-reinforcing 139-failed-tick loop.
- The task-router's own `_proxy_record` guard held during this storm
  (router_server.py `route_outcome in ('rejected','no-hops')` return +
  `_is_router_generated(reason)` return, ~4710-4725); the scheduler-side writer
  is the unguarded one.
