#!/usr/bin/env python3
"""File explicitly classified QA infrastructure findings in one shared board.

This is an integration candidate: the external QA foreman must call it instead
of its per-project board appender. It does not modify historical boards.
"""
import argparse
import datetime as dt
import fcntl
import hashlib
import json
import os
import sys
from pathlib import Path


def append(board: Path, finding: dict) -> tuple[str, bool]:
    """Serialize identity check + append using an adjacent advisory lock.

    Identity is explicit and stable: incident class + affected resource, not
    a free-text similarity guess. Existing matching rows (including closed
    ones) suppress re-filing; reopening requires an explicit new incident key.
    """
    if finding.get("scope") != "fleet-infra":
        raise ValueError("scope must be fleet-infra; file local findings normally")
    key = finding.get("incident_key")
    resource = finding.get("resource")
    if not all(isinstance(x, str) and x.strip() for x in (key, resource)):
        raise ValueError("incident_key and resource are required")
    for field in ("title", "project", "evidence"):
        if not isinstance(finding.get(field), str) or not finding[field].strip():
            raise ValueError(f"{field} is required")
    identity = json.dumps([key.strip(), resource.strip()], ensure_ascii=False, separators=(",", ":"))
    task_id = "QA-INFRA-" + hashlib.sha256(identity.encode()).hexdigest()[:24]
    board.parent.mkdir(parents=True, exist_ok=True)
    with open(str(board) + ".lock", "a", encoding="utf-8") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        if board.exists():
            with board.open("rb") as raw:
                raw.seek(0, os.SEEK_END)
                if raw.tell():
                    raw.seek(-1, os.SEEK_END)
                    if raw.read(1) != b"\n":
                        raise ValueError("board lacks trailing newline; refusing unsafe append")
            with board.open(encoding="utf-8") as src:
                for n, line in enumerate(src, 1):
                    try:
                        row = json.loads(line)
                    except json.JSONDecodeError as exc:
                        raise ValueError(f"malformed board line {n}: {exc}") from exc
                    if not isinstance(row, dict):
                        raise ValueError(f"board line {n} is not an object")
                    if row.get("id") == task_id:
                        if row.get("infra_identity") != identity:
                            raise ValueError("task id collision with mismatched identity")
                        return task_id, False
        row = {"id": task_id, "scope": "fleet-infra", "infra_identity": identity,
               "incident_key": key.strip(), "resource": resource.strip(),
               "title": finding["title"], "status": "pending", "priority": finding.get("priority", "P1"),
               "project": finding["project"], "evidence": finding["evidence"],
               "created_at": dt.datetime.now(dt.timezone.utc).isoformat()}
        payload = (json.dumps(row, ensure_ascii=False, separators=(",", ":")) + "\n").encode()
        fd = os.open(board, os.O_WRONLY | os.O_APPEND | os.O_CREAT, 0o600)
        try:
            with os.fdopen(fd, "ab") as out:
                out.write(payload)
                out.flush()
                os.fsync(out.fileno())
        except BaseException:
            raise
        return task_id, True


def main() -> int:
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--board", type=Path, required=True, help="shared infrastructure tasks.jsonl")
    p.add_argument("--finding", type=Path, required=True, help="UTF-8 JSON finding with explicit scope and identity")
    args = p.parse_args()
    try:
        finding = json.loads(args.finding.read_text(encoding="utf-8"))
        if not isinstance(finding, dict):
            raise ValueError("finding must be an object")
        task_id, created = append(args.board, finding)
        print(json.dumps({"task_id": task_id, "board": str(args.board), "created": created}))
        return 0
    except (OSError, ValueError) as exc:
        print(f"qa shared infrastructure filing failed: {exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
