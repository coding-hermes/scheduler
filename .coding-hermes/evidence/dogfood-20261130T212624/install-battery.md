# Install-leg result — `bunker-qa.sh` battery

Tick `coding-hermes-scheduler-dogfood-2026-11-30-21-26-24`, subject tree `347f8485` (`origin/main`). The detached battery ran on an ephemeral clean-machine agent and completed in about 31 minutes; the agent was destroyed afterward. Evidence handle `/tmp/bunker-qa-evidence-20261130T213440Z-1103656.jsonl`; 26 evidence rows were collected locally.

## Cell outcomes

| cell | result | evidence |
| --- | --- | --- |
| target binding | OK | origin-remote identity `scheduler`, subject commit `347f8485` |
| toolchain bootstrap | OK | Go 1.27.4, gcc/g++, make, jq |
| fresh-install | OK | native compile/dependency install |
| lint | OK | `golangci-lint run` exit 0 |
| native tests | OK | `go test ./... -count=1` exit 0 |
| docker build / compose config | N/A | no matching project files |
| `ci-pass` | FAIL | `act` red, three named tests below |
| `ci-act` | UNVERIFIED | the failed act leg is not graded as a pass |
| upgrade | OK | previous release v1.15.2 tree to HEAD reinstall clean |
| docker deploy / chaos shutdown | SKIPPED | controller-safety gate, no production lifecycle mutation |
| ui-probe | INFO | port list never reached scheduler default 9090; existing `DOGFOOD-034` |
| chaos disconnect | OK | deliberate network cut exercised |
| chaos corruption | FAIL | torn and malformed board controls were accepted; reproduced directly below |
| chaos resource | PASS | suite survived 3G cap; child/subshell both reported cap 3,145,728 KiB |
| chaos errorpath | INFO | probe could not execute because `bin/schedulerd` was not built; existing `QA-CHS-187-R2` |

The existing `DOGFOOD-034` and `QA-CHS-187-R2` rows already cover the two vacuous app-start probes, so this tick did not re-file them.

## Act CI failures (test portability, not a claim about hosted CI)

The native suite on the same agent passed. The `act` CI workflow then failed consistently in `CI/build` and the amd64 multiarch leg. Exact failures:

```
internal/blocks/TestJSONL_ReadOnlyParentDir
jsonl_corruption_test.go:130: writeJSONL into read-only dir succeeded, wanted error

internal/lanehook/TestTimeoutKillsProcessGroup (4.07s)
runner_test.go:134: grandchild 10286 survived the group kill

internal/scheduler/TestSpawnTimeoutKillsProcessGroup (3.22s)
spawn_test.go:135: grandchild process 20592 survived scheduler timeout
```

The permission test chmods a directory `0500` and expects the write to fail; an `act` container running as root has DAC override, so this assertion needs an unprivileged execution or a root skip. The two process-group tests require `/proc/<pid>` to disappear within three seconds. In the act container the killed child remained as a zombie (parent/container reaper behavior), while the native agent reaped it. This is why native green and act red can coexist; it does not prove the production kill path failed on the native agent. The act leg remains red for a developer using the documented local-CI route until the tests are made root/reaper-portable or explicitly skipped there.

## Board-corruption verifier reproduction

The battery selected `ops/ci-fixture-board.jsonl`, the exact fixture `.github/workflows/ci.yml` passes to `schedulerd --verify-board`. To test the intended verifier instead of relying on the battery's plain-start control, disposable copies were made under scratch and run against the freshly built `347f8485` binary:

```
valid:     ./bin/schedulerd --verify-board <valid fixture>     -> rc=0
torn:      ./bin/schedulerd --verify-board <truncated fixture>  -> rc=0
malformed: ./bin/schedulerd --verify-board <fixture + {not json> -> rc=0
```

All three printed:

```
VERIFY-BOARD OK: no closure-evidence violations
```

The malformed input produced no parse error. The torn fixture was cut to 120 bytes (complete first record plus a partial next line); the malformed fixture appended a literal `{not json` line. Both invalid boards therefore pass the CI board-verification gate as if healthy.
