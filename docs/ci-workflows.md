# CI workflows

This repo has TWO active GitHub Actions CI workflows. Both gate every push to
`main` and every PR against `main`, so the README carries a badge for each —
a single badge would report only one workflow's result while both gate the
push.

## The two workflows

| | `.github/workflows/ci.yml` | `.github/workflows/ci.yaml` |
|---|---|---|
| Workflow name | `CI` | `CI Pipeline` |
| Triggers | push `main`, PR `main` | push `main` **+ tags `v*`**, PR `main` |
| Jobs | `build`, `multiarch`, `lint`, `govulncheck`, `race-blocks`, `race-scheduler`, `guard-log` | `lint`, `guard-log`, `test` (Go matrix), `race-api`, `simulation`, `integration`, `build-artifacts`, `all-clear` |

There is no job named `race` in either file: the race detector is split across
three dedicated jobs, one per package tree (see the bounds below). A third
workflow, `.github/workflows/release.yaml` (single job `release`), runs the
tag-driven release path and does not gate pushes to `main`.

Re-derive both inventories from the YAML rather than trusting this table:

```sh
for f in .github/workflows/ci.yml .github/workflows/ci.yaml; do
  echo "== $f"
  awk '/^jobs:/{f=1;next} f && /^  [a-z0-9_-]+:$/{print} f && /^[^ ]/{f=0}' "$f"
done
```

### What only ci.yml runs

- Full (non-`-short`) test suite (`go test -count=1 ./...`, `build` job)
- Live-config invariant fixture battery (`scripts/check-invariants.sh`,
  SCHED-GAP-147, `build` job)
- Board gate (`schedulerd --verify-board` on a fixture board, SCHED-GAP-085 +
  DOGFOOD-041, `build` job): first a strict structure pass that REFUSES a
  structurally damaged board — a torn/truncated trailing record, an
  invalid-JSON line, or a blank interior line — with a `<path>: line N: …`
  error on stderr (exit 1), then the closure-evidence check (a closed row
  missing all of reasoning/commit_hash/worker_summary exits 1 listing
  `VIOLATION <id>` lines). A damaged board can no longer pass CI.
- End-to-end scheduler verify (`schedulerd --test-verify 3`)
- TWO dedicated race jobs, one per package tree, both `-p 1`:
  `race-blocks` runs `go test -short -race -count=1 -p 1 -timeout=300s
  ./internal/blocks/...` (300s bound); `race-scheduler` runs
  `go test -short -race -count=1 -p 1 -timeout=1800s ./internal/scheduler/...`
  with `GOMAXPROCS: "8"` (CI-004) — `-race` overhead scales with goroutine
  scheduling breadth on oversized hosted runners, and 1800s is a safety bound,
  not a runtime target.
- Toolchain/stdlib vulnerability gate (`govulncheck`, pinned scanner —
  RELEASE-061; it is a required check on `main`). The scan is pinned because
  the verdict is scanner-version sensitive.
- Guard-log evidence enforcement (`guard-log`, SCHED-GAP-17021): rejects
  non-board commits in the pushed range that carry neither a `Guard-Run:` /
  `Evidence-Run:` trailer nor an in-tree verdict for that commit. It runs on
  `push` only, and the same job exists in `ci.yaml`.
- Org multi-arch build/attestation via the reusable
  `coding-hermes/.github` workflow (SCHED-GAP-159)

### What only ci.yaml runs

- Simulation smoke test (`-sim-setup -sim-ticks 3` with output assertions)
- Integration-tagged tests (`go test -v -run TestIntegration -tags integration
  -count=1 -timeout 60s .` over the root `integration_test.go` — the only place
  that build tag is exercised; see also `docs/integration.md`)
- CHANGELOG structural hygiene (`scripts/check-version-authority.sh
  --structure-only`, RELEASE-006, in the `lint` job)
- `race-api`: `go test -short -race -count=1 -p 1 -timeout=1800s
  ./internal/api/...` — `internal/api` exceeds the race step's shared 1200s
  bound, so it gets its own job with a longer one (QA-CHS-178-R2)
- Go matrix job with coverage artifact upload, plus an `all-clear` gate job
- Runs on `v*` tag pushes (the release path's CI companion)

### Shared (duplicated) ground

`go build ./...`, `go vet ./...`, `go test -count=1 -short ./...` and
`golangci-lint` (pinned, `--timeout=5m`) run in both, and the `guard-log`
evidence job exists in both. The race detector is where they differ: `ci.yaml`'s
`test` job races the tree MINUS the three heavy trees —

```sh
mapfile -t packages < <(go list ./... | grep -Ev '/internal/(api|scheduler|blocks)(/|$)')
go test "${packages[@]}" -count=1 -short -race -p 1 -timeout=1200s
```

— so `internal/api`, `internal/scheduler` and `internal/blocks` are NOT raced
there; they are covered by the dedicated `race-api` (`ci.yaml`) and
`race-blocks` / `race-scheduler` (`ci.yml`) jobs, each with its own bound. A
`go test -short -race` over the whole tree does not exist in either workflow.

## Canonical status: NEITHER — both are load-bearing

Neither file is a strict superset of the other. Each runs steps the other
does not (listed above), so retiring either would silently drop real gates:

- Retiring `ci.yml` loses the invariant battery, board gate, full test run,
  dedicated race lane, and multi-arch builds.
- Retiring `ci.yaml` loses the simulation smoke, integration-tagged tests,
  CHANGELOG hygiene, and tag-push CI.

The repo's own inventory agrees (`README.md`, repository layout section):
both are live, and merging them "is filed as a finding, not done blind."

Evidence that both gate every push — paired runs seconds apart for the same
commit (`gh run list --repo coding-hermes/scheduler --limit 12`):

    CI            | board: close DOC-5 ... | main | failure | 2026-09-27T20:15:05Z
    CI Pipeline   | board: close DOC-5 ... | main | success | 2026-09-27T20:15:04Z

Note the divergence above: a single `CI` badge would have shown red while
`CI Pipeline` was green for the same commit — the reason the README shows
both badges.

Follow-up (maintainer decision, outside docs scope): consolidate the two
files into one workflow so one badge is honest again, keeping every unique
step listed above. Until then, keep both badges.

## Local `act` runner posture

The supported local `act` posture is a **non-root runner** — the same posture as
GitHub-hosted `ubuntu-*` runners. All three act-sensitive tests below run their
normal assertions there. An `act` container running as root is not the supported
posture: root bypasses `chmod` permission bits, so a test whose premise is
"mode 0500 denies writes" cannot make an honest assertion in that container.

- `internal/blocks` — `TestJSONL_ReadOnlyParentDir` asserts that a write into a
  `chmod 0500` parent fails. Under `euid 0` it skips with a named reason
  (`requires non-root: euid=0 bypasses chmod mode bits`), because the test would
  otherwise be asserting the wrong outcome.
- `internal/lanehook` — `TestTimeoutKillsProcessGroup`, and
  `internal/scheduler` — `TestSpawnTimeoutKillsProcessGroup`, kill a process
  group and then assert no survivor. Some container inits do not reap the killed
  grandchild, leaving a `/proc/<pid>` entry in state `Z` (zombie). Both tests
  treat `Z` as dead and fail only on a **LIVE** process. A genuinely live
  survivor still fails them; this is a liveness distinction, not a skip.

## `[ci skip]`

Neither workflow documents a `[ci skip]` convention; no commit-message skip
token is honoured by these files (GitHub Actions honours `[ci skip]` /
`[skip ci]` natively in commit messages, but this repo's docs do not
establish a convention around it — do not rely on skipping CI for merges to
`main`).
