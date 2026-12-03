# Verdict: BIND-746632CE

**Task:** bind evidence for 746632ce
**Evaluated:** 2026-12-03T10:59:12.616745
**Result:** ✓ PASS (DEGRADED — skipped checks)

## Pipeline Stages

- ✓ **tier1**
  -   ✓ guard: WARN: hook_timeout=300s <= test_timeout=1800s in /home/kara/worktrees/bind-746632ce: the guard would
- ✓ **tier2**
  - INCOMPLETE
  ✗ Coverage FAILED — ungraded: PROOF: verdict.json commit field equals 746632ceb1bf56544212203da0992fc04790b90b
Evaluator error: LLM call failed: LLM request failed after 3 attempts (provider=openai model=glm-5.3-flash url=https://api.z.ai/api/coding/paas/v4/chat/completions key=<GITREINS_LLM_API_KEY>) — last error: 429 Client Error: Too Many Requests for url: https://api.z.ai/api/coding/paas/v4/chat/completions

## Summary

Stage tier1: PASS
    ✓ guard: WARN: hook_timeout=300s <= test_timeout=1800s in /home/kara/worktrees/bind-746632ce: the guard would

Stage tier2: PASS
  INCOMPLETE
  ✗ Coverage FAILED — ungraded: PROOF: verdict.json commit field equals 746632ceb1bf56544212203da0992fc04790b90b
Evaluator error: LLM call failed: LLM request failed after 3 attempts (provider=openai model=glm-5.3-flash url=https://api.z.ai/api/coding/paas/v4/chat/completions key=<GITREINS_LLM_API_KEY>) — last error: 429 Client Error: Too Many Requests for url: https://api.z.ai/api/coding/paas/v4/chat/completions

Review scope: repo-read (whole worktree; criteria source: task)

Overall: PASS ✓
