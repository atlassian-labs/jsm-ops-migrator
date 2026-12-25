"""Retry a single ci.yml job when GitHub could not allocate a Mac."""

import json
import os
import subprocess
from urllib.parse import urlencode

MAC = "build-test (macos-latest)"
# Keep this in sync with ci.yml. Missing results must never qualify for a retry.
OTHER_JOBS = {
    "build-test (ubuntu-latest)", "build-test (windows-latest)", "cross-build",
    "race", "fuzz", "lint", "supply-chain", "testdata-scan",
}
NO_RUNNER = "The job was not acquired by Runner of type hosted even after multiple attempts"
CAPACITY = "Due to capacity constraints, jobs targeting macOS arm64 runners may experience longer queue times."


def first_failure(run):
    return (run["path"] == ".github/workflows/ci.yml" and run["run_attempt"] == 1
            and run["status"] == "completed" and run["conclusion"] == "failure")


def current(run, get):
    if run["event"] == "pull_request":
        if len(run["pull_requests"]) != 1:
            return False
        pr = get(f"pulls/{run['pull_requests'][0]['number']}")
        if pr["state"] != "open" or pr["head"]["sha"] != run["head_sha"]:
            return False
    elif run["event"] in ("push", "schedule") and run["head_branch"] == "main":
        if get("branches/main")["commit"]["sha"] != run["head_sha"]:
            return False
    else:
        return False

    # Runs created in the same second can arrive in either order. The workflow
    # run number increases with each new run and stays the same on a retry.
    query = urlencode(dict(event=run["event"], branch=run["head_branch"],
                           head_sha=run["head_sha"], per_page=100))
    result = get(f"actions/workflows/ci.yml/runs?{query}")
    runs = result["workflow_runs"]
    if not runs or result["total_count"] != len(runs):
        return False
    latest = max(runs, key=lambda r: r["run_number"])
    return latest["id"] == run["id"] and first_failure(latest)


def retry(run, get, rerun):
    if not first_failure(run):
        return "Skipping a different workflow, conclusion or attempt."

    result = get(f"actions/runs/{run['id']}/attempts/1/jobs?per_page=100")
    jobs = result["jobs"]
    passed = {j["name"] for j in jobs if j["conclusion"] == "success"}
    mac = [j for j in jobs if j["name"] == MAC]
    if (result["total_count"] != len(jobs) or len(jobs) != len(OTHER_JOBS) + 1
            or passed != OTHER_JOBS or len(mac) != 1):
        return "Skipping incomplete CI or another unsuccessful job."

    job = mac[0]
    if (job["conclusion"] != "cancelled" or job["labels"] != ["macos-latest"]
            or job["runner_id"] != 0 or job["runner_name"] != "" or job["steps"] != []):
        return "Skipping because macOS ran, was assigned a runner or was not cancelled."

    # GitHub also attaches the capacity warning to jobs that actually ran.
    notes = get(f"check-runs/{job['id']}/annotations?per_page=100")
    if not {NO_RUNNER, CAPACITY} <= {note["message"] for note in notes}:
        return "Skipping cancellation without both runner acquisition annotations."
    if not current(run, get):
        return "Skipping a stale, unlinked or already retried run, or an incomplete run list."

    rerun(job["id"])
    return f"Requested one retry of macOS job {job['id']} in run {run['id']}."


if __name__ == "__main__":
    repo = "repos/" + os.environ["GITHUB_REPOSITORY"]

    def get(path):
        return json.loads(subprocess.check_output(["gh", "api", f"{repo}/{path}"]))

    def rerun(job_id):
        subprocess.run(["gh", "api", "--method", "POST", f"{repo}/actions/jobs/{job_id}/rerun"], check=True)

    with open(os.environ["GITHUB_EVENT_PATH"]) as event:
        print(retry(json.load(event)["workflow_run"], get, rerun))
