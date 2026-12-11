# Verdict: SCHED-GAP-16927-R2

**Task:** Round-trip REMOTE009 test is budget-independent
**Evaluated:** 2026-12-11T07:15:05.439201
**Result:** ✗ FAIL

## Criteria

- — **GOMAXPROCS=1 go test ./internal/bus/ -run TestREMOTE009 -count=5 exits ok with the retry-based round trip and the slow-responder red-proof test present. FAILIF: queryDefaultBudgetMS in internal/bus/query.go is not 10000, or TestREMOTE009_RoundTripSlowResponderRetry is absent from internal/bus/query_responder_test.go. PROOF: GOMAXPROCS=1 go test ./internal/bus/ -run TestREMOTE009 -count=5 prints ok**
  - internal/bus/query.go:64 (const=10000), internal/bus/query_responder_test.go:133 (func present), run_command exit_code=0 + "ok" output

## Could NOT verify — needs human review

- **GOMAXPROCS=1 go test ./internal/bus/ -run TestREMOTE009 -count=5 exits ok with the retry-based round trip and the slow-responder red-proof test present. FAILIF: queryDefaultBudgetMS in internal/bus/query.go is not 10000, or TestREMOTE009_RoundTripSlowResponderRetry is absent from internal/bus/query_responder_test.go. PROOF: GOMAXPROCS=1 go test ./internal/bus/ -run TestREMOTE009 -count=5 prints ok** — internal/bus/query.go:64 (const=10000), internal/bus/query_responder_test.go:133 (func present), run_command exit_code=0 + "ok" output
  - What would settle it: not named

## Pipeline Stages

- ✓ **tier1**
  -   ✓ guard: WARN: hook_timeout=300s <= test_timeout=1800s in /home/kara/worktrees/coding-herms-scheduler-SCHED-G
- ✗ **tier2**
  - COMPLETE
  — GOMAXPROCS=1 go test ./internal/bus/ -run TestREMOTE009 -count=5 exits ok with the retry-based round trip and the slow-responder red-proof test present. FAILIF: queryDefaultBudgetMS in internal/bus/query.go is not 10000, or TestREMOTE009_RoundTripSlowResponderRetry is absent from internal/bus/query_responder_test.go. PROOF: GOMAXPROCS=1 go test ./internal/bus/ -run TestREMOTE009 -count=5 prints ok [band: pass]: internal/bus/query.go:64 (const=10000), internal/bus/query_responder_test.go:133 (func present), run_command exit_code=0 + "ok" output
  ✗ Coverage FAILED — not verifiable — needs human review: GOMAXPROCS=1 go test ./internal/bus/ -run TestREMOTE009 -count=5 exits ok with the retry-based round trip and the slow-responder red-proof test present. FAILIF: queryDefaultBudgetMS in internal/bus/query.go is not 10000, or TestREMOTE009_RoundTripSlowResponderRetry is absent from internal/bus/query_responder_test.go. PROOF: GOMAXPROCS=1 go test ./internal/bus/ -run TestREMOTE009 -count=5 prints ok
All criteria satisfied with direct evidence from files and test run.

## Summary

Stage tier1: PASS
    ✓ guard: WARN: hook_timeout=300s <= test_timeout=1800s in /home/kara/worktrees/coding-herms-scheduler-SCHED-G

Stage tier2: FAIL
  COMPLETE
  — GOMAXPROCS=1 go test ./internal/bus/ -run TestREMOTE009 -count=5 exits ok with the retry-based round trip and the slow-responder red-proof test present. FAILIF: queryDefaultBudgetMS in internal/bus/query.go is not 10000, or TestREMOTE009_RoundTripSlowResponderRetry is absent from internal/bus/query_responder_test.go. PROOF: GOMAXPROCS=1 go test ./internal/bus/ -run TestREMOTE009 -count=5 prints ok [band: pass]: internal/bus/query.go:64 (const=10000), internal/bus/query_responder_test.go:133 (func present), run_command exit_code=0 + "ok" output
  ✗ Coverage FAILED — not verifiable — needs human review: GOMAXPROCS=1 go test ./internal/bus/ -run TestREMOTE009 -count=5 exits ok with the retry-based round trip and the slow-responder red-proof test present. FAILIF: queryDefaultBudgetMS in internal/bus/query.go is not 10000, or TestREMOTE009_RoundTripSlowResponderRetry is absent from internal/bus/query_responder_test.go. PROOF: GOMAXPROCS=1 go test ./internal/bus/ -run TestREMOTE009 -count=5 prints ok
All criteria satisfied with direct evidence from files and test run.

Review scope: repo-read (whole worktree; criteria source: task)

Overall: FAIL ✗
