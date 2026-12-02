# Verdict: SCHED-GAP-17097

**Task:** Gateway endpoint client derived eagerly at schedulerd start, not lazily hours later
**Evaluated:** 2026-12-02T18:07:56.914177
**Result:** ✓ PASS (DEGRADED — skipped checks)

## Pipeline Stages

- ✓ **tier1**
  -   ✓ guard: WARN: hook_timeout=300s <= test_timeout=1800s in /home/kara/coding-hermes-scheduler/coding-herms-sch
- ✓ **tier2**
  - INCOMPLETE
  ✗ Coverage FAILED — ungraded: PROOF: on schedulerd start (or gateway endpoint/key config change) the gateway endpoint client is derived before the first admission pass - journal shows 'GATEWAY: derived endpoint client' within seconds of startup; if derivation cannot complete, admission emits a loud once-per-window warning naming the missing endpoint/key source instead of silent per-tick defers; a unit test covers the restart-with-unresolvable-endpoint path asserting ticks defer with the named reason while a recovery timer re-derives; go build ./... && go vet ./... exit 0 and env -u SCHEDULER_OPERATOR_RESTART_APPROVED go test -short -count=1 ./internal/... exits 0. FAILIF: derivation remains lazy with no eager warm-up and no loud warning path, or the test only asserts compilation.
Evaluator error: LLM call failed: LLM request failed after 3 attempts (provider=openai model=glm-5.3-flash url=https://api.z.ai/api/coding/paas/v4/chat/completions key=<GITREINS_LLM_API_KEY>) — last error: 429 Client Error: Too Many Requests for url: https://api.z.ai/api/coding/paas/v4/chat/completions

## Summary

Stage tier1: PASS
    ✓ guard: WARN: hook_timeout=300s <= test_timeout=1800s in /home/kara/coding-hermes-scheduler/coding-herms-sch

Stage tier2: PASS
  INCOMPLETE
  ✗ Coverage FAILED — ungraded: PROOF: on schedulerd start (or gateway endpoint/key config change) the gateway endpoint client is derived before the first admission pass - journal shows 'GATEWAY: derived endpoint client' within seconds of startup; if derivation cannot complete, admission emits a loud once-per-window warning naming the missing endpoint/key source instead of silent per-tick defers; a unit test covers the restart-with-unresolvable-endpoint path asserting ticks defer with the named reason while a recovery timer re-derives; go build ./... && go vet ./... exit 0 and env -u SCHEDULER_OPERATOR_RESTART_APPROVED go test -short -count=1 ./internal/... exits 0. FAILIF: derivation remains lazy with no eager warm-up and no loud warning path, or the test only asserts compilation.
Evaluator error: LLM call failed: LLM request failed after 3 attempts (provider=openai model=glm-5.3-flash url=https://api.z.ai/api/coding/paas/v4/chat/completions key=<GITREINS_LLM_API_KEY>) — last error: 429 Client Error: Too Many Requests for url: https://api.z.ai/api/coding/paas/v4/chat/completions

Review scope: repo-read (whole worktree; criteria source: task)

Overall: PASS ✓
