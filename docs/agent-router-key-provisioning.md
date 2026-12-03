# Per-agent 9router key provisioning (SCHED-GAP-16943)

This operator-invoked tool issues a separate key for one agent, sets and reads back the explicit access allowlist, and tests that a different model is refused before writing the key to a new mode-0600 file. It does not modify a running system unless the operator runs it. The tool never prints the key, cookie, router response, or exception text. Store the file outside job/artifact directories, transfer it to the intended agent through an independently secured channel, and ensure the runner reads it without placing it in arguments, logs, or artifacts. The tool does not itself install the key on the agent or enforce that the agent keeps it secret.

Prerequisites: Python 3; authenticated 9router dashboard session in an owner-owned, mode-0600 file containing the complete `Cookie` header value; verified key-access-enabled 9router deployment; and an operator-approved list of exact model/combination identities. Use HTTPS with a verified certificate for remote routers; plain HTTP is permitted only for loopback. Prepare the cookie file without placing the cookie in shell history or process arguments. Run once for each distinct agent, with separate output files:

```sh
python3 ops/provision_agent_router_key.py \
  --router https://router.example \
  --cookie-file /secure/dashboard-cookie \
  --agent agent-a --allow provider/model-a \
  --deny-test-model provider/model-not-allowed \
  --output /secure/agent-a-router-key
```

`--allow` may be repeated. Pick a denial test model that resolves to a different identity from every allowlisted entry: aliases can resolve to the same model. A listed combo authorizes its members through that combo; changes to a combo can therefore expand effective access. The refusal probe sends a minimal request and expects the 9router key-access-specific 403; it does not prove where the router performed credential lookup. The upstream 9router access-control change includes a handler test asserting no provider credential lookup on refusal: https://github.com/decolua/9router/pull/4567. Deployment version and behavior must be independently verified; a mocked test is not evidence about the running router.

**Important limits:** The upstream create endpoint initially creates an *active unrestricted* key; restriction is a separate PUT. This is not atomic. Do not use this automation if the transient unrestricted key or an orphan is unacceptable; a router-side atomic restricted-create endpoint is needed. A failed or interrupted create, network timeout, interruption during cleanup, or delete failure can leave a key behind, possibly unrestricted. Before retrying, inspect the router for orphaned `agent:<name>` keys and revoke them through the authorized dashboard. The tool attempts deletion on failure but does not assert successful cleanup. Runs are not idempotent; the operator must ensure one live key per agent and revoke old keys on rotation. A denial response alone cannot prove that authentication is enabled, that allowed requests work, or that credential lookup was not performed; conduct an authorized integration test on the actual router and instrument provider credential lookup. Never infer full isolation from same-host agents sharing a network namespace.

9router has **no per-key quota or spend cap** in the access-control mechanism described here. The allowlist is not a spend limit; apply independent budget controls and monitoring.

Local isolated tests: `python3 -m unittest discover -s tests -p 'test_provision_agent_router_key.py'`. The fake router tests provisioning, per-agent key separation, failure cleanup, and a modeled denial-before-provider-lookup; they do not test real 9router code or live infrastructure.
