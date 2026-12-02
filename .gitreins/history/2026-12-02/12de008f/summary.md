# Verdict: SCHED-GAP-16930

**Task:** Federation aggregate is enableable from shipped docs: fleet.aggregate named in the allow recipe
**Evaluated:** 2026-12-02T17:46:55.960117
**Result:** ✓ PASS (DEGRADED — skipped checks)

## Pipeline Stages

- ✓ **tier1**
  -   ✓ guard: WARN: hook_timeout=300s <= test_timeout=1800s in /home/kara/coding-hermes-scheduler/coding-herms-sch
- ✓ **tier2**
  - INCOMPLETE
  ✗ Coverage FAILED — ungraded: PROOF: an operator following only shipped docs can enable the aggregate - either GET /api/v1/federation/catalogue lists fleet.aggregate with count 7 and README's allow recipe/examples name it for a caller presenting operator:token, or the docs state explicitly that fleet.aggregate must be granted in addition to the six catalogue ops; the README allow recipe and examples name the ledger op in the caller-grant stanza; a grep of README.md and docs/ for fleet.aggregate hits the recipe (not just api.md); existing catalogue-purity tests stay green (go test ./internal/api -run Federation -count=1 exits 0). FAILIF: the allow recipe still instructs only the six catalogue op ids, or the docs change contradicts the catalogue-purity test.
Evaluator error: LLM call failed: LLM request failed after 3 attempts (provider=openai model=glm-5.3-flash url=https://api.z.ai/api/coding/paas/v4/chat/completions key=<GITREINS_LLM_API_KEY>) — last error: 429 Client Error: Too Many Requests for url: https://api.z.ai/api/coding/paas/v4/chat/completions

## Summary

Stage tier1: PASS
    ✓ guard: WARN: hook_timeout=300s <= test_timeout=1800s in /home/kara/coding-hermes-scheduler/coding-herms-sch

Stage tier2: PASS
  INCOMPLETE
  ✗ Coverage FAILED — ungraded: PROOF: an operator following only shipped docs can enable the aggregate - either GET /api/v1/federation/catalogue lists fleet.aggregate with count 7 and README's allow recipe/examples name it for a caller presenting operator:token, or the docs state explicitly that fleet.aggregate must be granted in addition to the six catalogue ops; the README allow recipe and examples name the ledger op in the caller-grant stanza; a grep of README.md and docs/ for fleet.aggregate hits the recipe (not just api.md); existing catalogue-purity tests stay green (go test ./internal/api -run Federation -count=1 exits 0). FAILIF: the allow recipe still instructs only the six catalogue op ids, or the docs change contradicts the catalogue-purity test.
Evaluator error: LLM call failed: LLM request failed after 3 attempts (provider=openai model=glm-5.3-flash url=https://api.z.ai/api/coding/paas/v4/chat/completions key=<GITREINS_LLM_API_KEY>) — last error: 429 Client Error: Too Many Requests for url: https://api.z.ai/api/coding/paas/v4/chat/completions

Review scope: repo-read (whole worktree; criteria source: task)

Overall: PASS ✓
