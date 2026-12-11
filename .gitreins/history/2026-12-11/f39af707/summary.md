# Verdict: README-22

**Task:** Documented install path installs a USER unit whose ExecStartPre helper is not in the repo (stranger install fails)
**Evaluated:** 2026-12-11T09:19:49.314015
**Result:** ✗ FAIL

## Criteria

- — **On the merged tree: a helper script equivalent to the live ExecStartPre rebuild step exists in-repo (host-agnostic: derives the repo root from its own location, no hardcoded /home/kara paths), the Makefile deploy-install path installs or references the in-repo helper, README documents the in-repo helper as the canonical ExecStartPre target, and the live helper at /home/kara/.hermes/scripts/schedulerd-build.sh is byte-identical to its pre-tick state (live host untouched). Proofs: bash -n passes on the new script; make -n deploy-install output shows the in-repo helper; grep proves no new /home/kara hardcodes in repo files; sha256 of the live helper recorded unchanged. FAILIF: live helper modified, hardcoded host paths introduced, or README/docs left referencing only the out-of-repo path.**
  - scripts/schedulerd-build.sh:1-11 (cd "$(dirname "$0")/.." host-agnostic); Makefile:139 (references $(CURDIR)/scripts/...); README.md:241 (documents in-repo canonical); bash -n PASS (run_command); make -n shows in-repo path; grep shows only pre-existing deploy/ hardcodes, no new ones; live sha256 unverifiable in this env [resolution 0.00; /home/kara/.hermes/scripts/schedulerd-build.sh]

## Could NOT verify — needs human review

- **On the merged tree: a helper script equivalent to the live ExecStartPre rebuild step exists in-repo (host-agnostic: derives the repo root from its own location, no hardcoded /home/kara paths), the Makefile deploy-install path installs or references the in-repo helper, README documents the in-repo helper as the canonical ExecStartPre target, and the live helper at /home/kara/.hermes/scripts/schedulerd-build.sh is byte-identical to its pre-tick state (live host untouched). Proofs: bash -n passes on the new script; make -n deploy-install output shows the in-repo helper; grep proves no new /home/kara hardcodes in repo files; sha256 of the live helper recorded unchanged. FAILIF: live helper modified, hardcoded host paths introduced, or README/docs left referencing only the out-of-repo path.** — scripts/schedulerd-build.sh:1-11 (cd "$(dirname "$0")/.." host-agnostic); Makefile:139 (references $(CURDIR)/scripts/...); README.md:241 (documents in-repo canonical); bash -n PASS (run_command); make -n shows in-repo path; grep shows only pre-existing deploy/ hardcodes, no new ones; live sha256 unverifiable in this env [resolution 0.00; /home/kara/.hermes/scripts/schedulerd-build.sh]
  - What would settle it: not named

## Pipeline Stages

- ✓ **tier1**
  -   ✓ guard: WARN: hook_timeout=300s <= test_timeout=1800s in /home/kara/coding-hermes-scheduler/coding-herms-sch
- ✗ **tier2**
  - COMPLETE
  — On the merged tree: a helper script equivalent to the live ExecStartPre rebuild step exists in-repo (host-agnostic: derives the repo root from its own location, no hardcoded /home/kara paths), the Makefile deploy-install path installs or references the in-repo helper, README documents the in-repo helper as the canonical ExecStartPre target, and the live helper at /home/kara/.hermes/scripts/schedulerd-build.sh is byte-identical to its pre-tick state (live host untouched). Proofs: bash -n passes on the new script; make -n deploy-install output shows the in-repo helper; grep proves no new /home/kara hardcodes in repo files; sha256 of the live helper recorded unchanged. FAILIF: live helper modified, hardcoded host paths introduced, or README/docs left referencing only the out-of-repo path.: scripts/schedulerd-build.sh:1-11 (cd "$(dirname "$0")/.." host-agnostic); Makefile:139 (references $(CURDIR)/scripts/...); README.md:241 (documents in-repo canonical); bash -n PASS (run_command); make -n shows in-repo path; grep shows only pre-existing deploy/ hardcodes, no new ones; live sha256 unverifiable in this env [resolution 0.00; /home/kara/.hermes/scripts/schedulerd-build.sh]
  ✗ Coverage FAILED — not verifiable — needs human review: On the merged tree: a helper script equivalent to the live ExecStartPre rebuild step exists in-repo (host-agnostic: derives the repo root from its own location, no hardcoded /home/kara paths), the Makefile deploy-install path installs or references the in-repo helper, README documents the in-repo helper as the canonical ExecStartPre target, and the live helper at /home/kara/.hermes/scripts/schedulerd-build.sh is byte-identical to its pre-tick state (live host untouched). Proofs: bash -n passes on the new script; make -n deploy-install output shows the in-repo helper; grep proves no new /home/kara hardcodes in repo files; sha256 of the live helper recorded unchanged. FAILIF: live helper modified, hardcoded host paths introduced, or README/docs left referencing only the out-of-repo path.
All requirements satisfied on merged tree; only tasks.yaml status touched in this step.

## Summary

Stage tier1: PASS
    ✓ guard: WARN: hook_timeout=300s <= test_timeout=1800s in /home/kara/coding-hermes-scheduler/coding-herms-sch

Stage tier2: FAIL
  COMPLETE
  — On the merged tree: a helper script equivalent to the live ExecStartPre rebuild step exists in-repo (host-agnostic: derives the repo root from its own location, no hardcoded /home/kara paths), the Makefile deploy-install path installs or references the in-repo helper, README documents the in-repo helper as the canonical ExecStartPre target, and the live helper at /home/kara/.hermes/scripts/schedulerd-build.sh is byte-identical to its pre-tick state (live host untouched). Proofs: bash -n passes on the new script; make -n deploy-install output shows the in-repo helper; grep proves no new /home/kara hardcodes in repo files; sha256 of the live helper recorded unchanged. FAILIF: live helper modified, hardcoded host paths introduced, or README/docs left referencing only the out-of-repo path.: scripts/schedulerd-build.sh:1-11 (cd "$(dirname "$0")/.." host-agnostic); Makefile:139 (references $(CURDIR)/scripts/...); README.md:241 (documents in-repo canonical); bash -n PASS (run_command); make -n shows in-repo path; grep shows only pre-existing deploy/ hardcodes, no new ones; live sha256 unverifiable in this env [resolution 0.00; /home/kara/.hermes/scripts/schedulerd-build.sh]
  ✗ Coverage FAILED — not verifiable — needs human review: On the merged tree: a helper script equivalent to the live ExecStartPre rebuild step exists in-repo (host-agnostic: derives the repo root from its own location, no hardcoded /home/kara paths), the Makefile deploy-install path installs or references the in-repo helper, README documents the in-repo helper as the canonical ExecStartPre target, and the live helper at /home/kara/.hermes/scripts/schedulerd-build.sh is byte-identical to its pre-tick state (live host untouched). Proofs: bash -n passes on the new script; make -n deploy-install output shows the in-repo helper; grep proves no new /home/kara hardcodes in repo files; sha256 of the live helper recorded unchanged. FAILIF: live helper modified, hardcoded host paths introduced, or README/docs left referencing only the out-of-repo path.
All requirements satisfied on merged tree; only tasks.yaml status touched in this step.

Review scope: repo-read (whole worktree; criteria source: task)

Overall: FAIL ✗
