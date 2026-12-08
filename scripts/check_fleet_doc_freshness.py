#!/usr/bin/env python3
"""Check the age of the generated fleet snapshot against the UTC wall clock."""

import os
import re
import sys
from datetime import datetime, timedelta, timezone
from pathlib import Path

DEFAULT_MAX_AGE_DAYS = 14
STAMP = re.compile(r"^\*\*Generated (\d{4}-\d{2}-\d{2} \d{2}:\d{2} UTC) from the live schedulerd API\*\*")


def main():
    path = Path(sys.argv[1]) if len(sys.argv) == 2 else Path(__file__).resolve().parent.parent / "docs/fleet.md"
    if len(sys.argv) > 2:
        print("usage: check_fleet_doc_freshness.py [fleet.md]", file=sys.stderr)
        return 2
    setting = os.environ.get("FLEET_DOC_MAX_AGE_DAYS", str(DEFAULT_MAX_AGE_DAYS))
    if setting == "off":
        print(f"SKIP: {path} freshness check disabled by FLEET_DOC_MAX_AGE_DAYS=off")
        return 0
    try:
        days = int(setting)
        if days < 0:
            raise ValueError("maximum age must be non-negative")
        lines = path.read_text(encoding="utf-8").splitlines()
        match = STAMP.match(lines[2])
        if not match:
            raise ValueError("missing or malformed Generated stamp on line 3")
        generated = datetime.strptime(match.group(1), "%Y-%m-%d %H:%M UTC").replace(tzinfo=timezone.utc)
        age = datetime.now(timezone.utc) - generated
        if age < timedelta(0):
            raise ValueError("Generated stamp is in the future")
        if age > timedelta(days=days):
            raise ValueError(f"Generated stamp is older than {days} days; run python3 docs/regenerate_fleet.py")
    except (OSError, UnicodeError, ValueError, IndexError, OverflowError) as exc:
        print(f"FAIL: {path}: {exc}", file=sys.stderr)
        return 1
    print(f"PASS: {path} Generated stamp is within {days} days")
    return 0


if __name__ == "__main__":
    sys.exit(main())
