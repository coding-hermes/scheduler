# QA shared infrastructure finding integration (SCHED-GAP-128)

Status: **candidate helper, not deployed or wired**. The live QA foreman is an
agent guided by `~/.hermes/skills/devops/qa-foreman/SKILL.md`: its Filing
section tells the agent to append `QA-<PROJ>-NNN` to each project's board.
That skill, its cron prompt, and the project boards are outside this worktree.
The scheduler does not own that filing path. A scheduler-only change cannot
prevent those external writers or change existing boards.

## Integration contract for the owner

1. Change the QA and dogfood filing instructions to classify proven shared
   harness/provider/registry incidents separately from project-local product
   defects. Do not classify on a keyword alone; a project-specific failure may
   mention infrastructure. Keep project-local findings on the project board.
2. Configure one canonical infrastructure board and require **all** writers of
   that board to use the same advisory lock as `scripts/qa_shared_infra.py` (or
   provide a single atomic filing service). An ordinary board appender does not
   acquire this lock and cannot safely be mixed with this helper.
3. For each shared incident pass a JSON object with `scope: fleet-infra`, stable
   `incident_key` (issue/episode identity, not a title), `resource` (the
   affected host/provider/pool), `title`, `project`, and `evidence`. Invoke
   `python3 scripts/qa_shared_infra.py --board /path/to/shared/tasks.jsonl
   --finding /path/to/finding.json`. Store the returned board path and task ID
   in the QA run ledger as a cross-reference, not another project-board row.
   Distinct incidents need distinct keys; a recurrence of the same incident is
   permanently deduplicated, including after closure. No 30-minute expiry is
   used: refiling the same incident every 30 minutes would reintroduce spam.
4. Use an approved, reviewed migration to identify actual duplicate shared
   incidents on canonical boards, preserve evidence and references, and resolve
   duplicates without deleting unrelated project findings. Worktree and clone
   copies should be handled separately by their owners. This helper does **not**
   perform migration or remove historical text. In particular, the requested
   raw grep counts any occurrence, including closed rows, unrelated findings,
   and copies; normal closure alone cannot reduce it.
5. After deployment and migration, measure the exact grep in the brief before
   and after a real QA tick; investigate all matches, not just pending rows.

The helper fails closed on malformed boards and requires a trailing newline.
Its lock is cooperative, applies only on a filesystem supporting `flock`, and
all cooperating writers must use the identical lock path. It is not a replacement
for a board store's own transactional write protocol. Never point it at a live
board until the existing writer topology and lock compatibility are verified.
