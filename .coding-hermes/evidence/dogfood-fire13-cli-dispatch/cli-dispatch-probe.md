# scheduler-dispatch operator surface — measured probe (tick 2026-11-30-21-26-24, fire 13)

Subject: `cmd/scheduler-dispatch` and `cmd/scheduler-query` on `origin/main` at
`71fcf85c185b64cf3968e349b9517a23023fbcd7`. Built from `git archive HEAD` into a
scratch tree (`~/.hermes/cache/scratch/dogfood-sched-fire13/src`), binaries at
`$S/bin`. No repo file, board row, daemon, relay or fleet setting was written by
the probe; every command below ran with `CRIER_URL`/`CRIER_AUTH_TOKEN` unset or
pointed at a closed loopback port, and `--dry-run` was used for every accepted
path, so no relay connection was attempted.

Headline operation cost: `go build ./cmd/scheduler-query` 6.52 s (maxrss 239 MB),
`go build ./cmd/scheduler-dispatch` 1.86 s (maxrss 240 MB) on a host at load
average 61 (16 cores). Each CLI invocation returned in well under 100 ms; nothing
here is slow enough for a user to notice, so no PERF row is filed.

## Arm: documented command matrix (`docs/reference/cli-tools.md` §cmd/scheduler-dispatch)

Fresh checkout, no config, no env. The doc says every command below is
"reproducible in a fresh checkout with no state and no credentials".

| invoked | doc expectation | measured rc | measured first stderr line |
|---|---|---|---|
| `scheduler-dispatch --help` | usage block on stderr, rc=2 | 2 | `usage: scheduler-dispatch <agent-id> --lane <lane> (--board <ref> \| --workdir <ref>) [flags]` (stderr 1863 B, stdout 0 B) |
| `scheduler-dispatch` | usage, rc=2 | 2 | usage block (identical 1863 B) |
| `... auger extra --lane docs --board b` | usage, rc=2 | 2 | usage block |
| `... --bogus auger --lane docs --board b` | `flag provided but not defined: -bogus` + usage, rc=2 | 2 | `flag provided but not defined: -bogus` then usage (1901 B) |
| `... auger --workdir /tmp/x --dry-run` | `bus: dispatch: lane is required`, rc=2 | **2** | `scheduler-dispatch: reply target is required (--reply-to, CRIER_REPLY_TO, or [crier].reply_to)` |
| `... auger --lane docs --dry-run` | `bus: dispatch: a board or workdir reference is required`, rc=2 | **2** | same reply-target line |
| `... auger --lane docs --board /srv/fleet/tasks.jsonl --text-file DIR --dry-run` (the doc's own "1. Evidence before action" command) | render endpoint + exact body, send nothing | **2** | same reply-target line |
| `... auger --lane docs --board b --text '{"a":1}' --dry-run` | `bus: dispatch: text is a JSON blob, not a directive`, rc=2 | **2** | same reply-target line |
| `... auger --lane docs --board b --text '[Scheduler tick: probe] do the thing' --dry-run` | accepted (dry-run) | **2** | same reply-target line |
| `... auger --lane=docs --board=/srv/b --dry-run` | `--flag=V` form accepted | **2** | same reply-target line |
| `... '   ' --lane docs --board b --dry-run` | `bus: dispatch refused: agent id is required`, rc=2 | **2** | same reply-target line |
| `... auger --lane docs --board b --text hi --url http://127.0.0.1:1` | rc=1 not accepted, unreachable | **2** | same reply-target line |
| `... auger --lane docs --board b --text hi --text-file F --dry-run` | `--text and --text-file are mutually exclusive`, rc=2 | 2 | matches doc exactly |
| `... auger --lane docs --board b --text-file MISSING --dry-run` | `--text-file <p>: open <p>: no such file or directory` | 2 | matches doc exactly |
| `... auger --lane docs --board b --text-file EMPTY --dry-run` | `--text-file <p> is empty`, rc=2 | 2 | matches doc exactly |

Re-run with `CRIER_REPLY_TO=sched-probe-inbox` exported, every documented
behaviour becomes reachable and correct:

```
scheduler-dispatch: bus: dispatch: lane is required                                  rc=2
scheduler-dispatch: bus: dispatch: a board or workdir reference is required          rc=2
DRY RUN (nothing sent) POST http://127.0.0.1:1/agents/auger/inbox                     rc=0
scheduler-dispatch: bus: dispatch: text is a JSON blob, not a directive              rc=2
DRY RUN (nothing sent) ... [Scheduler tick: probe] directive accepted                rc=0
DRY RUN (nothing sent) ... --lane=docs --board=/srv/b accepted                       rc=0
scheduler-dispatch: bus: dispatch refused: agent id is required                      rc=2
scheduler-dispatch: NOT dispatched: bus: dispatch agent "auger" (corr q-...) : bus: dispatch unreachable: Post "http://127.0.0.1:1/agents/auger/inbox": dial tcp 127.0.0.1:1: connect: connection refused   rc=1
```

So the product surface is fine; the reference is not. A user who follows the
page verbatim on a fresh checkout hits rc=2 on the page's own dry-run example,
with an error naming a flag that appears nowhere in that page's flag table.

## Measured `--help` block vs the block the page quotes

Measured (verbatim, host-derived default included):

```
usage: scheduler-dispatch <agent-id> --lane <lane> (--board <ref> | --workdir <ref>) [flags]
...
  --url <url>            Crier relay base URL (env CRIER_URL; config [crier].url; default http://127.0.0.1:8767)
  --scheduler-id <id>    sender identity (env SCHEDULER_ID; default karaHermes-mde-7840hs)
  --reply-to <id>        reply inbox identity (env CRIER_REPLY_TO; config [crier].reply_to)
  --config <path>        TOML config file (env SCHEDULER_CONFIG)
  --dry-run              print the endpoint + exact body, send nothing
  --json                 print the receipt as JSON

env: CRIER_URL, CRIER_AUTH_TOKEN (the credential — never a flag), SCHEDULER_ID, CRIER_REPLY_TO, SCHEDULER_CONFIG
```

The page quotes the same block WITHOUT `--reply-to`, WITHOUT `--config`, with
`--url` described as `(env CRIER_URL; default …)` (no `config [crier].url`), and
with an `env:` line naming only three variables. Its flag table and env table
match the stale block, and §"Where the help text and the code disagree" item 7
states flatly: "**No `--wall-s` and no `--reply-to` flag.** A dispatch from this
CLI therefore never carries `payload.reply_to`". The binary does carry it — the
dry-run body contains `"reply_to":"sched-probe-inbox"` — and the requirement is
enforced at `cmd/scheduler-dispatch/main.go:169-177`.

## Second contradiction: the synthesized directive

`docs/reference/cli-tools.md:641-646` (the page's own quoted help) and item 5
say that without `--text`/`--text-file` "the payload has no directive member at
all and the node receives the bare envelope". Measured, with no directive flag:

```
$ scheduler-dispatch auger --lane=docs --board=/srv/b --dry-run     (CRIER_REPLY_TO set)
DRY RUN (nothing sent)
  POST http://127.0.0.1:8767/agents/auger/inbox
  body: {"payload":{...,"text_b64":"W1NjaGVkdWxlciBkaXNwYXRjaF0gQ2Fycnkgb3V0IGxhbmUgImRvY3MiIHVzaW5nIGJvYXJkICIvc3J2L2IiIGFuZCB3b3JrZGlyICIiLg==",...}}
```

`text_b64` decodes to `[Scheduler dispatch] Carry out lane "docs" using board "/srv/b" and workdir "".`
The synthesizer is `cmd/scheduler-dispatch/main.go:232`. So the envelope is
never bare: the CLI now supplies a directive, which is a behaviour the page
documents in the opposite direction.

## `cmd/scheduler-query` (same page, same trip)

| invoked | doc expectation | measured |
|---|---|---|
| `scheduler-query --help` | block on stderr, rc=0 | rc=0, stderr 4019 B, stdout 0 B — matches |
| `scheduler-query` | usage, rc=2 | rc=2, `scheduler-query: expected: scheduler-query <peer> <op> [flags]  (or --all <op>) — got 0 positional(s): []` then the block — matches |

No finding here; recorded so the next fire does not re-drive it.
