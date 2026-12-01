# Dogfood fire 16 — MCP integration surface (`POST /mcp`), 2026-11-30

Tick: `coding-hermes-scheduler-dogfood-2026-11-30-21-26-24` (fire 16).
Tested tree: committed HEAD `d03779e5`, extracted with `git archive HEAD` into
`/home/kara/.hermes/cache/scratch/dogfood-fire16-mcp/tree` and built with
`go build -o ../schedulerd-fresh ./cmd/schedulerd` (go1.26.11, rc=0).
Every daemon boot used a scratch DB (`--db .../scratch/sched*.db`), an ephemeral
loopback port, its own process group, and asserted no LISTEN socket after teardown
(`port_quiet_after_teardown: true` in each JSON below). No live-daemon state was
mutated; the only live queries were read-only `tools/list` / `initialize` / `ping`.

## Files

| File | What it is |
|---|---|
| `mcp-probe.json` | Fresh build: cold start, `initialize`, `notifications/initialized`, `tools/list`, one successful `tools/call` (`fleet_status`), one required-argument negative, unknown tool, unknown method, warm `tools/list`. |
| `mcp-real-client.json` | The official Python MCP SDK (2.3.0, streamable-HTTP transport) driving the same fresh build: `initialize` → `list_tools` (81) → `call_tool fleet_status`. |
| `mcp-edge.json` | Transport/protocol edges: notification methods, `GET /mcp`, malformed body, batch array, `jsonrpc:"1.0"`, `ping`, foreign `Origin`. |
| `mcp-auth.json` | Mutation gate on a fresh install with no operator credential configured. |

## What works (a real integrator's happy path)

The official Python MCP SDK completes against a fresh build of HEAD:

```
[OK] initialize: {'ms': 12.1, 'serverInfo': "... name='coding-hermes-scheduler' ... version='dev'", 'protocolVersion': '2024-11-05', 'capabilities': '... tools=ToolsCapability(...)'}
[OK] list_tools: {'ms': 16.3, 'count': 81, 'nextCursor': None}
[OK] call_tool fleet_status: {'ms': 9.3, 'isError': False, 'payload': '{"active_ticks":0,"budget":100,"total_projects":0}'}
```

`initialize` 1–12 ms, `tools/list` 1.3 ms warm / 10.5 ms cold (41 222 B, 81 tools —
matches the documented tool count), `tools/call` 9–14 ms, cold boot to first healthy
answer 0.5–1.0 s. Nothing here is slow enough for a user to notice, so this run files
no PERF row.

Mutations on a fresh install are refused cleanly rather than silently applied:

```
fleet_add (no credential)      -> -32001 "mutations disabled: no operator credential configured (set SCHEDULER_OPERATOR_TOKEN / [api] operator_token)"
fleet_set_weight (no cred.)    -> -32001 (same)
fleet_status (read)            -> result payload
```

That is the documented deny-all posture holding at HEAD (SCHED-GAP-1619 / SCHED-GAP-1739).

## What breaks (findings)

### 1. Foreign `Origin` is served — no DNS-rebinding protection (DOGFOOD-045)

```
curl -s -o /dev/null -w '%{http_code}\n' -H 'Origin: https://evil.example' \
     -H 'Content-Type: application/json' -X POST http://127.0.0.1:9090/mcp \
     -d '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}'
200
```

Same on the fresh build (`mcp-edge.json` → `origin_cross`: HTTP 200, 41 223 B of tool
metadata, no CORS headers). Spec: MCP 2025-03-26, *Transports → Streamable HTTP →
Security Warning* — "Servers **MUST** validate the `Origin` header on all incoming
connections to prevent DNS rebinding attacks". The daemon binds `127.0.0.1:9090`
(`ss -tln`), which is the exact configuration DNS rebinding targets: a page on any
attacker origin can read the fleet's project list, events and status through the open
read tools. `specs/S06-rest-api.md:351` reasons from CORS ("no `Access-Control-Allow-Origin`
… same-origin by browser default"), which does not cover rebinding, where the browser
believes the request **is** same-origin.

### 2. Three base-protocol MUSTs are missed by the MCP dispatcher (DOGFOOD-046)

```
POST {"jsonrpc":"2.0","method":"notifications/initialized"}
  -> 200 {"jsonrpc":"2.0","error":{"code":-32601,"message":"Method not found: notifications/initialized"}}
POST {"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":99}}
  -> 200 {"jsonrpc":"2.0","error":{"code":-32601,...}}
POST {"jsonrpc":"2.0","id":14,"method":"ping"}
  -> 200 {"jsonrpc":"2.0","id":14,"error":{"code":-32601,"message":"Method not found: ping"}}
GET  /mcp
  -> 200 {"jsonrpc":"2.0","error":{"code":-32600,"message":"Method Not Allowed"}}
```

- JSON-RPC 2.0 §4.1: "A Notification is a Request object without an `id` member …
  The Server **MUST NOT** reply to a Notification, including those that are within a
  batch request." The replies above are also malformed responses — a JSON-RPC error
  object with **no `id`**.
- MCP 2025-03-26, Streamable HTTP: when the POST body is solely notifications/responses
  "the server **MUST** return HTTP status code 202 Accepted with no body."
- MCP 2025-03-26, *Utilities → Ping*: "The receiver **MUST** respond promptly with an
  empty response: `{"jsonrpc":"2.0","id":"123","result":{}}`" — measured: `-32601`.
- MCP 2025-03-26, Streamable HTTP: for `GET` the server "**MUST** either return
  `Content-Type: text/event-stream` … or else return HTTP 405 Method Not Allowed" —
  measured: HTTP 200 with a JSON-RPC error body, so a client that probes by status
  code cannot tell "no stream offered" from "stream offered".

Supporting observation (not in the acceptance criteria): a JSON-RPC batch array is
rejected with `-32700 Parse error` (leaking the Go type name) while `initialize`
advertises `protocolVersion: 2024-11-05`, whose batching semantics the server does not
implement.

## Reproduction (from a clean checkout)

```
SCR=/tmp/df-mcp && mkdir -p $SCR/tree
git archive HEAD | tar -x -C $SCR/tree
( cd $SCR/tree && go build -o $SCR/schedulerd ./cmd/schedulerd )
$SCR/schedulerd --db $SCR/s.db --listen 127.0.0.1:18090 --log-file $SCR/s.log &
curl -s -X POST http://127.0.0.1:18090/mcp -H 'Content-Type: application/json' \
     -H 'Origin: https://evil.example' -d '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}' | head -c 120
curl -s -X POST http://127.0.0.1:18090/mcp -H 'Content-Type: application/json' \
     -d '{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}'
curl -s -X POST http://127.0.0.1:18090/mcp -H 'Content-Type: application/json' \
     -d '{"jsonrpc":"2.0","id":2,"method":"ping","params":{}}'
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:18090/mcp
```

Driver scripts used for this run: `mcp_probe.py`, `mcp_real_client.py`, `mcp_edge.py`
in `/home/kara/.hermes/cache/scratch/dogfood-fire16-mcp/` (scratch, 24 h retention).
