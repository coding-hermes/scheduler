# SCHED-GAP-16949: gateway provider cancellation blocker

Status: **blocked; not implemented or verified in this repository**.

The scheduler is an HTTP client of the Hermes gateway. Its streaming code is
`internal/scheduler/gateway_stream.go`; it supervises and aborts the scheduler's
POST, not the gateway's provider request. This checkout contains neither the
Hermes gateway's `gateway/platforms/api_server_openai_routes.py` nor the agent
implementation, and has no `tests/gateway/` harness. Cancelling a scheduler
request alone cannot prove that a synchronous provider call running in a gateway
worker thread was cancelled or that its session was accounted correctly.

## Required work in the repository owning the gateway and agent

1. Add a `tests/gateway/` regression test with a channel-blocked fake upstream
   and an SSE client that disconnects while the provider request is in flight.
   Include a legacy/abort-disabled control that remains in flight and then runs
   to completion when released, and an enabled arm in which the upstream sees
   transport cancellation within five seconds. Exercise the real route and
   provider call, not a simulated cancellation seam.
2. Thread gateway disconnect detection through the agent's hard interrupt to a
   cancellable provider operation or equivalent transport abort. Cancelling the
   asyncio waiter alone is insufficient if the synchronous worker keeps running.
   Preserve all existing timeout and budget values.
3. Finalize the session accurately: persist actual provider usage when known, or
   an explicit abandoned status when it is not; do not report an unobserved
   completion or silently represent unknown usage as zero. Test the persisted
   record for both outcomes and races between completion and disconnect.
4. Document the actual streaming contract across gateway disconnect detection,
   agent interruption, provider transport cancellation, and session accounting.
   If the provider client cannot be cancelled, measure and record the smallest
   achievable per-call bound and observed worst case instead of claiming release.

The exact provider API, cancellation seam, abort latency, timeout bound, billing,
and session behavior have **not** been established by this checkout. In
particular, no five-second cancellation or measured worst-case bound is claimed.
