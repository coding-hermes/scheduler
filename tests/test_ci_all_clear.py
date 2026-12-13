"""Execute the real CI aggregator with simulated Actions job results."""

import pathlib
import re
import subprocess

import pytest


WORKFLOW = pathlib.Path(__file__).resolve().parents[1] / ".github/workflows/ci.yaml"
REQUIRED = ("lint", "test", "race-api", "simulation", "integration", "build-artifacts")


def job_block(name):
    text = WORKFLOW.read_text()
    match = re.search(rf"(?m)^  {re.escape(name)}:\s*\n((?:(?!  [\w-]+:).*(?:\n|$))*)", text)
    assert match, f"missing workflow job {name}"
    return match.group(1)


def run_check(event, results):
    job = job_block("all-clear")
    needs = re.search(r"(?m)^    needs: \[(.+)\]$", job)
    assert needs and set(needs.group(1).split(", ")) == set(REQUIRED) | {"guard-log"}
    assert re.search(r"(?m)^    if: always\(\)$", job)
    assert re.search(r"(?m)^    if: github.event_name == 'push'$", job_block("guard-log"))
    match = re.search(r"(?m)^        run: \|\n((?:          .*\n?)+)", job)
    assert match, "missing aggregator script"
    script = match.group(1)
    values = {f"needs.{name}.result": result for name, result in results.items()}
    values["github.event_name"] = event

    def substitute(match):
        expression = match.group(1).strip()
        assert expression in values, f"Unknown workflow expression: {expression}"
        return values[expression]

    script = re.sub(r"\$\{\{\s*(.*?)\s*\}\}", substitute, script)
    return subprocess.run(["bash", "-e", "-o", "pipefail", "-c", script], capture_output=True, text=True)


def results(guard="success"):
    return {**{name: "success" for name in REQUIRED}, "guard-log": guard}


@pytest.mark.parametrize("event,guard", [("pull_request", "skipped"), ("push", "success")])
def test_applicable_jobs_succeed(event, guard):
    result = run_check(event, results(guard))
    assert result.returncode == 0, result.stdout + result.stderr


@pytest.mark.parametrize("event,guard", [("pull_request", "skipped"), ("push", "success")])
@pytest.mark.parametrize("job", REQUIRED)
@pytest.mark.parametrize("bad", ["failure", "cancelled", "skipped", "neutral", ""])
def test_every_required_job_must_succeed(event, guard, job, bad):
    statuses = results(guard)
    statuses[job] = bad
    assert run_check(event, statuses).returncode != 0


@pytest.mark.parametrize("bad", ["failure", "cancelled", "skipped", "neutral", ""])
def test_push_requires_guard_success(bad):
    assert run_check("push", results(bad)).returncode != 0


@pytest.mark.parametrize("bad", ["failure", "cancelled", "neutral", ""])
def test_pr_guard_must_not_hide_bad_result(bad):
    assert run_check("pull_request", results(bad)).returncode != 0


def test_unknown_event_fails_closed():
    assert run_check("workflow_dispatch", results("skipped")).returncode != 0
