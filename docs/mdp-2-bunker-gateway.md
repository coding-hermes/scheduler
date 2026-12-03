# MDP-2: repo-per-bunker and Hermes gateway over Crier

**Status: NOT VERIFIED.** This is an operator procedure and evidence checklist,
not a record of a completed MDP-2 run. No bunker was provisioned, installed,
contacted, destroyed, or rebuilt for this document. All six acceptance arms
remain outstanding. MDP-1 is described in the task brief as using a bespoke
Python worker; it is not evidence for a Crier-to-Hermes gateway path.

## What exists and what is missing

* `internal/scheduler/dispatch_targets.go` maps a lane to a Crier agent, with
  optional remote checkout and board references. `SCHEDULER_DISPATCH_TARGETS`
  selects the JSONL file; otherwise it is
  `~/.hermes/coding-hermes/dispatch-targets.jsonl`. A missing file, an absent
  lane, or an explicitly disabled target selects the historical local path;
  do not confuse that with a successful remote dispatch. An enabled remote
  target with no agent is invalid. Usage-pool enforcement also requires a
  stable `host_id` for an enabled remote lane.
* `internal/scheduler/dispatch_leg.go` sends lane, workdir/board references,
  directive, deadline, correlation ID and scheduler `reply_to` over Crier.
  It records `tick_dispatch`, waits on the scheduler's signed inbox, and
  matches the relay message ID or echoed correlation ID. Missing bus/inbox
  configuration and refused dispatches fail rather than silently falling back
  to a local gateway. The reply leg requires `CRIER_AGENT_ID` and
  `CRIER_AGENT_KEY_FILE` at scheduler boot. These facts establish scheduler
  plumbing, **not** a receiver that invokes a bunker Hermes HTTP gateway.
* `internal/scheduler/dispatch_leg_live_test.go` documents a live relay test
  which creates test identities and manually simulates the agent reply; it is
  not an end-to-end bunker or gateway test. No Crier-to-Hermes receiver,
  provisioning/install ladder, artifact retrieval, or destroy/recreate proof
  is established by that test. The exact supported product integration that
  receives Crier work and invokes Hermes must be identified and verified; if
  absent, implementation is a prerequisite, not an invitation to substitute
  a bespoke polling worker and call the acceptance arm complete.
* Hermes' [API server documentation](https://hermes-agent.nousresearch.com/docs/user-guide/features/api-server)
  describes `API_SERVER_ENABLED`, `API_SERVER_HOST`, `API_SERVER_PORT`, and
  required `API_SERVER_KEY`; the default host is loopback, port 8642.
  `/health` is liveness only, not proof of a usable model, command execution,
  or Crier integration. Validate the installed version's own capabilities and
  settings; current online docs are not evidence about an installed binary.

## Prerequisites and safety boundary

Select an authorized disposable bunker, a real repository and a pinned commit,
a control host on the same tailnet, an approved Crier relay/agent identity,
and a bounded harmless job with an objectively checkable artifact and gate.
Record host and agent IDs, repo URL **without embedded credentials**, commit,
operating system, resource limits, toolchain, and UTC timestamps. Obtain
permission before provisioning, exposing a listener, triggering a job, stopping
services, or destroying the agent. Do not put keys in commands, logs, evidence,
or the dispatch JSONL. Use a secret store or protected environment/config file.
The Hermes API grants access to its tools including terminal execution: bind to
an explicitly authorized tailnet interface with firewall/ACL restrictions and
bearer authentication, not a public wildcard. Check reachability and access
controls from both authorized and unauthorized peers; do not rely on CORS as a
network access control.

The following snippets are **operator templates, not recorded successful runs**.
Replace placeholders after discovering the actual environment; run in the
indicated location and capture output/exit codes in a protected evidence bundle.
Provisioning, Crier receiver setup, and destruction commands are deliberately
not invented: record the actual product/version-specific commands used. If a
step has no supported command or integration, stop and mark it BLOCKED.

## Evidence-producing sequence

1. **Fresh agent, repo and build (arm 1).** Record the actual fresh-agent
   creation command, resulting identity, and clean state. On the agent, clone a
   real repo using its approved HTTPS or SSH URL (without credentials in URL),
   check out the recorded immutable commit, and use that repo's documented build
   command. Record clone command and URL form, commit (`git rev-parse HEAD`),
   build command, complete log, exit status and wall time, and disk headroom
   before and after (`df -h` for the checkout filesystem). Example measurement,
   after selecting the real repo's build command:

   ```sh
   git rev-parse HEAD
   df -h .
   /usr/bin/time -p go build ./...  # only for a repo whose build is this command
   df -h .
   ```

   Preserve the build exit status independently of logging/pipelines. A clone
   alone or a build on the control host is not acceptance evidence.

2. **Install and reach Hermes (arm 2).** Record each actual install command,
   source URL or package, pinned version/commit, Python and venv paths, package
   versions, any missing libraries and fixes, provider configuration (not
   secrets), and command exit statuses. The supported starting point is
   [Hermes documentation](https://hermes-agent.nousresearch.com/docs/); record
   deviations needed on the fresh image. Enable the API server with its own
   protected key and an approved tailnet bind, start the gateway using the
   installed version's documented command, and retain service logs without
   credentials. Record `hermes --version` and `hermes doctor` output, redacted.
   From the **control host**, not merely inside the bunker, run:

   ```sh
   curl --fail --silent --show-error --max-time 10 \
     "http://<bunker-tailnet-address>:<port>/health"
   ```

   Record endpoint, time, HTTP status/body and connection outcome. Confirm the
   observed response against the installed version. A healthy response is
   liveness only; it does not meet arm 3.

3. **Real Crier-to-gateway round trip (arm 3).** Identify the supported Crier
   consumer/integration and its exact configuration and commands; demonstrate
   it receives the addressed message and submits the directive to the bunker
   Hermes HTTP API, rather than executing through a bespoke poller. Configure
   the scheduler's Crier bus and signed reply identity, register authorized
   identities, and point a dedicated test lane at the agent and its real checkout.
   Capture the redacted target row, Crier receipt, tick ID, correlation ID,
   relay message ID, gateway request/run ID and gateway-side execution evidence,
   followed by the agent's Crier reply and the matching scheduler receipt.
   Establish the relationship between these IDs rather than matching on arrival
   time. Verify the gateway's terminal result and actual job gate; relay
   acceptance, HTTP 200, or an assistant message alone is not job success.
   The scheduler database can be inspected read-only with the actual tick ID:

   ```sh
   sqlite3 -readonly '<scheduler-db>' \
     "SELECT tick_id,lane,agent,corr_id,message_id,transport,state,issued_at,updated_at,error FROM tick_dispatch WHERE tick_id='<tick-id>';"
   ```

   Substitute trusted identifiers safely; this example is a query template,
   not a recommendation to interpolate untrusted strings. A row alone does not
   prove gateway execution. Keep redacted logs and the terminal result together.

4. **Artifact integrity (arm 4).** Record the exact approved artifact paths and
   transport command. On the agent compute `sha256sum` for each output before
   transfer; pull the same bytes to the control host, recompute `sha256sum`
   there, and compare each digest and filename. Preserve both manifests and
   transfer exit status. Do not count a remotely reported digest as a local
   verification, and do not transfer secrets or unrelated checkout contents.

5. **Negative control (arm 5).** On a disposable test instance only, either
   stop its gateway with the documented, authorized command before sending a
   distinct correlated job, or submit a job with an intentionally failing gate.
   Record the expected fault, exact command and ID, logs, terminal status and
   error at the receiver and scheduler, and the assertion that the run is
   **FAIL**, not success or an unobserved timeout. Restore service if needed;
   verify no fallback executed work on another gateway. A dispatch rejection
   before the target gateway was reached is useful diagnosis but is not proof
   that gateway-down or failing-gate handling works end to end.

6. **Destroy and recreate (arm 6).** First preserve the evidence and obtain
   explicit authorization. Record the actual destroy command, its result, and
   independent confirmation that the original agent is gone. Create a fresh
   agent and rerun arms 1–5 from the recorded commands, noting new identities,
   versions, timing and any manual intervention. Re-establish credentials
   securely; never publish or reuse secrets as evidence. A description of how
   to rebuild is not a successful rebuild.

## Closeout record

For each arm record `PASS`, `FAIL`, or `BLOCKED`, exact evidence location,
operator, timestamp, versions, and the reason for any non-pass. Link the
creation and recreation runs separately. Close SCHED-GAP-16956 only when all
six arms have independently verifiable evidence, including the real product
Crier-to-Hermes path and its negative control. Neither a passing scheduler unit
suite nor a relay-only test replaces these proofs.
