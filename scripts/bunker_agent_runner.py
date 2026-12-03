#!/usr/bin/env python3
"""Run one model-generated shell block in a job directory using only stdlib.

Required environment: ROUTER_URL (origin or /v1/chat/completions URL),
ROUTER_API_KEY, MODEL, PROMPT, JOB_DIR. Optional: RUNNER_TIMEOUT (seconds).
Invoke as a script, including with `bunker exec --server <srv> <agent>
--script runner.py`; neither the runner nor its child reads stdin.
Model-generated commands are arbitrary code, not a security sandbox. Run only
on a trusted, isolated agent. The router key is removed from the child env.
"""
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import urllib.error
import urllib.request


def run():
    result = {"model_http": None, "model": None, "provider": None,
              "prompt_tokens": None, "completion_tokens": None,
              "total_tokens": None, "command_exit": None, "error": None}
    key = os.environ.pop("ROUTER_API_KEY", "")
    try:
        model = os.environ["MODEL"]
        prompt = os.environ["PROMPT"]
        url = os.environ["ROUTER_URL"].rstrip("/")
        job = Path(os.environ["JOB_DIR"]).resolve()
        if not key or not model or not prompt or not url:
            raise ValueError("missing configuration")
        timeout = float(os.environ.get("RUNNER_TIMEOUT", "120"))
        if timeout <= 0:
            raise ValueError("invalid timeout")
        result["model"] = model.replace(key, "[REDACTED]")
        if not url.endswith("/v1/chat/completions"):
            url += "/v1/chat/completions"
        # No body, response, error detail or child output is logged or saved.
        body = json.dumps({"model": model, "messages": [{"role": "user", "content": prompt}]}).encode()
        request = urllib.request.Request(url, data=body, headers={
            "Authorization": "Bearer " + key, "Content-Type": "application/json"}, method="POST")
        class NoRedirect(urllib.request.HTTPRedirectHandler):
            def redirect_request(self, req, fp, code, msg, headers, newurl):
                return None
        try:
            with urllib.request.build_opener(NoRedirect()).open(request, timeout=timeout) as response:
                result["model_http"] = response.status
                payload = json.load(response)
        except urllib.error.HTTPError as exc:
            result["model_http"] = exc.code
            result["error"] = "model_http_error"
            return result
        usage = payload.get("usage") or {}
        for field in ("prompt_tokens", "completion_tokens", "total_tokens"):
            value = usage.get(field)
            if type(value) is int and value >= 0:
                result[field] = value
        provider = payload.get("provider") or os.environ.get("PROVIDER")
        if isinstance(provider, str):
            result["provider"] = provider.replace(key, "[REDACTED]")
        content = payload["choices"][0]["message"]["content"]
        match = re.search(r"```(?:sh|shell|bash)\s*\n(.*?)```", content, re.DOTALL | re.IGNORECASE)
        if not match:
            result["error"] = "missing_command_block"
            return result
        if key in match.group(1):
            result["error"] = "secret_in_command"
            return result
        job.mkdir(parents=True, exist_ok=True, mode=0o700)
        # Avoid passing the command in argv or inheriting credentials.
        import tempfile
        fd, command_path = tempfile.mkstemp(prefix=".runner-", dir=job, text=True)
        command_file = Path(command_path)
        try:
            with os.fdopen(fd, "w", encoding="utf-8") as out:
                out.write(match.group(1))
            env = {name: os.environ[name] for name in ("PATH", "HOME", "TMPDIR", "LANG") if name in os.environ}
            proc = subprocess.run(["/bin/sh", str(command_file)], cwd=job, env=env,
                                  stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                                  stderr=subprocess.DEVNULL, timeout=timeout, check=False)
            result["command_exit"] = proc.returncode
        finally:
            command_file.unlink(missing_ok=True)
            # A model can repeat a credential in generated artifacts; fail closed.
            for root, dirs, files in os.walk(job, followlinks=False):
                dirs[:] = [name for name in dirs if not (Path(root) / name).is_symlink()]
                for name in files:
                    path = Path(root) / name
                    if path.is_symlink():
                        path.unlink()
                    elif path.is_file() and key.encode() in path.read_bytes():
                        path.unlink()
                        result["error"] = "secret_in_artifact"
    except subprocess.TimeoutExpired:
        result["error"] = "command_timeout"
    except Exception:
        # Exception messages may contain request data or credentials.
        result["error"] = "runner_error"
    return result


def main():
    result = run()
    print(json.dumps(result, separators=(",", ":")))
    return 0 if result["error"] is None and result["command_exit"] == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
