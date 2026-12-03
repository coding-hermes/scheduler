# Remote runner SSH adapter (SCHED-GAP-16944)

This is a preliminary operator adapter, **not a completed remote-execution integration**. The SCHED-GAP-16943 runner and its tick accounting were not present in the base tree. No second execution host was supplied or verified. Do not close the task on the strength of this script or its local receipt.

An operator must provision a genuinely separate host, a dedicated SSH key, a pinned host key in `known_hosts`, Python 3, an existing private remote job directory, and the runner's own remote-only credentials/configuration. Provisioning the remote account and trust is outside this adapter. Do not pass credentials in command arguments, runner output or artifacts. Review the runner result for secrets before using this adapter: it stores the result unfiltered.

Run from the control machine, after the runner lands:

```sh
python3 scripts/remote-runner-ssh.py --host user@execution-host \
  --key /absolute/path/to/dedicated-key --runner /path/to/16943-runner.py \
  --remote-dir /absolute/private/remote/dir --receipt /private/path/new-receipt.json
```

The script verifies SSH reachability and compares hostnames, copies the specified runner by SCP, and runs it over SSH. It records the SSH key path, both reported hostnames, transport exit status, and runner JSON in a newly created receipt. The remote account must already have its execution environment configured; standard input is not forwarded as a runner input. A successful probe is not sufficient proof of physical distance: aliases, containers, hostname changes, or SSH proxies can mislead it. Independently verify machine identity before use. The receipt is **not a scheduler tick record**, and the adapter does not capture process-level evidence of control-box CPU usage, validate artifact digests, or guarantee a runner result contains build/run exits. Its fixed remote runner path is not concurrency-safe; use a separate remote directory for each run.

A failed SSH probe refuses as `remote_host_unreachable`; it never calls a local runner. An execution-time transport failure reports `remote_execution_transport_failed`; SSH reserves exit 255 so a runner exiting 255 is indistinguishable. Other refusals are emitted as JSON on stderr. On nonzero runner exit, a JSON object is still required to preserve the result; the adapter exits nonzero.

To finish the acceptance criteria: onboard and document the actual second host and its key path, run the exact 16943 runner on it, independently prove host distance and observe control-box processes throughout execution, validate the artifact digest and both work exit codes, and persist the evidence in the actual scheduler tick. Exercise and record the unreachable-host refusal. Never claim those proofs from a mocked transport.
