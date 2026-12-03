#!/usr/bin/env python3
"""Fail-closed SSH transport for a separately supplied 16943 runner.

This is an operator-side adapter, not scheduler tick integration.
"""
import argparse
import json
import os
from pathlib import Path
import re
import socket
import subprocess
import sys

SAFE = re.compile(r"^[A-Za-z0-9_./@:-]+$")


def refuse(reason, detail):
    print(json.dumps({"refusal": reason, "detail": detail}), file=sys.stderr)
    raise SystemExit(2)


def call(argv):
    try:
        return subprocess.run(argv, capture_output=True, text=True, timeout=30, check=False)
    except (OSError, subprocess.TimeoutExpired) as exc:
        refuse("remote_transport_unavailable", str(exc))


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--host", required=True, help="SSH user@host; host key must already be trusted")
    p.add_argument("--key", required=True, help="absolute path to a dedicated SSH private key")
    p.add_argument("--runner", required=True, help="local 16943 runner script")
    p.add_argument("--remote-dir", required=True, help="existing absolute private directory on execution host")
    p.add_argument("--receipt", required=True, help="new local JSON receipt path; not a tick record")
    a = p.parse_args()
    if not SAFE.fullmatch(a.host) or a.host.startswith('-') or not SAFE.fullmatch(a.remote_dir) or not a.remote_dir.startswith('/') or '..' in a.remote_dir.split('/'):
        refuse("invalid_remote_configuration", "unsafe host or remote directory")
    if not os.path.isabs(a.key) or not Path(a.key).is_file() or not Path(a.runner).is_file():
        refuse("invalid_remote_configuration", "key must be an absolute existing file and runner must exist")
    opts = ["-i", a.key, "-o", "BatchMode=yes", "-o", "IdentitiesOnly=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=10"]
    ssh = ["ssh", *opts, a.host]
    probe = call([*ssh, "hostname"])
    if probe.returncode != 0 or not probe.stdout.strip():
        refuse("remote_host_unreachable", probe.stderr.strip() or "hostname probe failed")
    remote = probe.stdout.strip()
    local = socket.gethostname()
    if remote == local:
        refuse("remote_host_not_distinct", "execution hostname matches control hostname")
    remote_path = a.remote_dir.rstrip('/') + '/sched-gap-16944-runner.py'
    copy = call(["scp", *opts, "--", a.runner, a.host + ':' + remote_path])
    if copy.returncode:
        refuse("remote_onboarding_failed", copy.stderr.strip())
    # The runner's environment and secrets must be provisioned on the remote host;
    # neither are put in argv or copied into the receipt by this adapter.
    try:
        result = subprocess.run([*ssh, "python3", remote_path], capture_output=True, text=True, check=False)
    except OSError as exc:
        refuse("remote_transport_unavailable", str(exc))
    if result.returncode == 255:
        refuse("remote_execution_transport_failed", result.stderr.strip())
    try:
        payload = json.loads(result.stdout)
    except json.JSONDecodeError:
        refuse("remote_runner_invalid_result", "runner did not produce a single JSON object")
    if not isinstance(payload, dict):
        refuse("remote_runner_invalid_result", "runner result is not an object")
    receipt = {"executor": "ssh:" + a.host, "ssh_key_path": a.key, "control_hostname": local,
               "execution_hostname": remote, "ssh_exit_code": result.returncode, "runner_result": payload}
    try:
        with open(a.receipt, 'x', encoding='utf-8') as f:
            json.dump(receipt, f, sort_keys=True)
            f.write('\n')
    except OSError as exc:
        refuse("receipt_write_failed", str(exc))
    print(json.dumps({"receipt": a.receipt, "ssh_exit_code": result.returncode}))
    if result.returncode:
        raise SystemExit(result.returncode)


if __name__ == '__main__':
    main()
