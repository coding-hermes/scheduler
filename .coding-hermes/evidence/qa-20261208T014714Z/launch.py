#!/usr/bin/env python3
import os
import subprocess
import sys

DRIVER = "/home/kara/.hermes/scripts/bunker-qa.sh"
env = dict(os.environ)
env.update({
    "CODING_HERMES_PROJECT": "scheduler-qa",
    "CODING_HERMES_QA_TARGET": "scheduler",
    "CODING_HERMES_TICK": "coding-hermes-scheduler-qa-2026-12-08-00-26-22",
    "BUNKER_QA_SERVER": "bunker-drs-01",
    "BUNKER_QA_SSH_PORT": "22",
    "BUNKER_QA_UI_PORTS": "9090",
    "BUNKER_QA_EVIDENCE": "/home/kara/.hermes/cache/scratch/coding-hermes-scheduler-qa-2026-12-08-00-26-22/bunker-evidence.jsonl",
})
sys.exit(subprocess.run(["bash", DRIVER, *sys.argv[1:]], env=env).returncode)
