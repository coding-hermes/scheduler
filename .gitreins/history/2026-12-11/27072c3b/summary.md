# Verdict: README-22

**Task:** Documented install path installs a USER unit whose ExecStartPre helper is not in the repo (stranger install fails)
**Evaluated:** 2026-12-11T07:23:26.698702
**Result:** ✓ PASS

## Criteria

- ✓ **On the merged tree: a helper script equivalent to the live ExecStartPre rebuild step exists in-repo (host-agnostic: derives the repo root from its own location, no hardcoded /home/kara paths), the Makefile deploy-install path installs or references the in-repo helper, README documents the in-repo helper as the canonical ExecStartPre target, and the live helper at /home/kara/.hermes/scripts/schedulerd-build.sh is byte-identical to its pre-tick state (live host untouched). Proofs: bash -n passes on the new script; make -n deploy-install output shows the in-repo helper; grep proves no new /home/kara hardcodes in repo files; sha256 of the live helper recorded unchanged. FAILIF: live helper modified, hardcoded host paths introduced, or README/docs left referencing only the out-of-repo path.**
  - scripts/schedulerd-build.sh:1 (cd "$(dirname "$0")/.."), Makefile:139 (printf ... "$(CURDIR)/scripts/schedulerd-build.sh"), README.md:241, run_command: bash -n PASS + make -n shows in-repo path, grep no new hardcodes in source files

## Pipeline Stages

- ✓ **tier1**
  -   ✓ guard: WARN: hook_timeout=300s <= test_timeout=1800s in /home/kara/worktrees/coding-herms-scheduler-README-
- ✓ **tier2**
  - COMPLETE
  ✓ On the merged tree: a helper script equivalent to the live ExecStartPre rebuild step exists in-repo (host-agnostic: derives the repo root from its own location, no hardcoded /home/kara paths), the Makefile deploy-install path installs or references the in-repo helper, README documents the in-repo helper as the canonical ExecStartPre target, and the live helper at /home/kara/.hermes/scripts/schedulerd-build.sh is byte-identical to its pre-tick state (live host untouched). Proofs: bash -n passes on the new script; make -n deploy-install output shows the in-repo helper; grep proves no new /home/kara hardcodes in repo files; sha256 of the live helper recorded unchanged. FAILIF: live helper modified, hardcoded host paths introduced, or README/docs left referencing only the out-of-repo path. [band: pass]: scripts/schedulerd-build.sh:1 (cd "$(dirname "$0")/.."), Makefile:139 (printf ... "$(CURDIR)/scripts/schedulerd-build.sh"), README.md:241, run_command: bash -n PASS + make -n shows in-repo path, grep no new hardcodes in source files
All criteria satisfied with direct evidence from files and command runs.

## Summary

Stage tier1: PASS
    ✓ guard: WARN: hook_timeout=300s <= test_timeout=1800s in /home/kara/worktrees/coding-herms-scheduler-README-

Stage tier2: PASS
  COMPLETE
  ✓ On the merged tree: a helper script equivalent to the live ExecStartPre rebuild step exists in-repo (host-agnostic: derives the repo root from its own location, no hardcoded /home/kara paths), the Makefile deploy-install path installs or references the in-repo helper, README documents the in-repo helper as the canonical ExecStartPre target, and the live helper at /home/kara/.hermes/scripts/schedulerd-build.sh is byte-identical to its pre-tick state (live host untouched). Proofs: bash -n passes on the new script; make -n deploy-install output shows the in-repo helper; grep proves no new /home/kara hardcodes in repo files; sha256 of the live helper recorded unchanged. FAILIF: live helper modified, hardcoded host paths introduced, or README/docs left referencing only the out-of-repo path. [band: pass]: scripts/schedulerd-build.sh:1 (cd "$(dirname "$0")/.."), Makefile:139 (printf ... "$(CURDIR)/scripts/schedulerd-build.sh"), README.md:241, run_command: bash -n PASS + make -n shows in-repo path, grep no new hardcodes in source files
All criteria satisfied with direct evidence from files and command runs.

Review scope: repo-read (whole worktree; criteria source: task)

Overall: PASS ✓
