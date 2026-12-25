import re
import unittest
from pathlib import Path
from unittest.mock import Mock, patch
from urllib.parse import parse_qs

from retry_macos import MAC, OTHER_JOBS, retry

CI = Path(__file__).resolve().parents[1] / "workflows" / "ci.yml"


class RetryMacOS(unittest.TestCase):
    def setUp(self):
        self.run_info = dict(id=17, path=".github/workflows/ci.yml", event="pull_request",
                             head_branch="fix/foo", head_sha="abc", pull_requests=[{"number": 2}],
                             run_attempt=1, status="completed", conclusion="failure")
        self.mac = dict(id=42, name="build-test (macos-latest)", labels=["macos-latest"],
                        conclusion="cancelled", runner_id=0, runner_name="", steps=[])
        jobs = [dict(name=name, conclusion="success") for name in sorted(OTHER_JOBS)] + [self.mac]
        self.jobs = dict(jobs=jobs, total_count=len(jobs))
        self.annotations = [
            {"message": "The job was not acquired by Runner of type hosted even after multiple attempts"},
            {"message": "Due to capacity constraints, jobs targeting macOS arm64 runners may experience longer queue times."},
        ]
        self.pr = dict(state="open", head={"sha": "abc"})
        self.latest = dict(self.run_info, run_number=7)
        self.runs = dict(workflow_runs=[self.latest], total_count=1)

    def get(self, path):
        if path.startswith("actions/workflows/ci.yml/runs?"):
            self.assertEqual(parse_qs(path.split("?")[1]), {
                "event": [self.run_info["event"]],
                "branch": [self.run_info["head_branch"]],
                "head_sha": [self.run_info["head_sha"]],
                "per_page": ["100"],
            })
            return self.runs
        responses = {
            "actions/runs/17/attempts/1/jobs?per_page=100": self.jobs,
            "check-runs/42/annotations?per_page=100": self.annotations,
            "pulls/2": self.pr,
            "branches/main": {"commit": {"sha": "abc"}},
        }
        return responses[path]

    def check(self, expected=False):
        rerun = Mock()
        retry(self.run_info, self.get, rerun)
        if expected:
            rerun.assert_called_once_with(42)
        else:
            rerun.assert_not_called()

    def test_only_the_unassigned_job(self):
        self.check(expected=True)

    def test_runs_created_in_the_same_second(self):
        # Only run_number is guaranteed to increase for this workflow.
        older = dict(self.latest, id=19, run_number=6, conclusion="cancelled")
        newer = dict(self.latest, id=18, run_number=8, status="in_progress", conclusion=None)
        for other, expected in ((older, True), (newer, False)):
            for order in ([other, self.latest], [self.latest, other]):
                with self.subTest(numbers=[run["run_number"] for run in order]):
                    self.runs = dict(workflow_runs=order, total_count=len(order))
                    self.check(expected)

    def test_missing_or_incomplete_run_list(self):
        self.runs["total_count"] = 2
        self.check()
        self.runs = dict(workflow_runs=[], total_count=0)
        self.check()

    def test_several_linked_pull_requests(self):
        self.run_info["pull_requests"].append({"number": 3})
        self.check()

    def test_other_branches_and_events(self):
        for event, branch in (("push", "release"), ("schedule", "release"), ("workflow_dispatch", "main")):
            with self.subTest(event=event), patch.dict(self.run_info, event=event, head_branch=branch):
                self.check()

    def test_main(self):
        for event in ("push", "schedule"):
            with patch.dict(self.run_info, event=event, head_branch="main"):
                self.check(expected=True)
                self.run_info["head_sha"] = "old"
                self.check()

    def test_other_failures_and_incomplete_reads(self):
        sibling = self.jobs["jobs"][0]
        with patch.dict(sibling, conclusion="failure"):
            self.check()
        with patch.dict(sibling, name="unknown"):
            self.check()
        self.jobs["total_count"] += 1
        self.check()

    def test_unknown_extra_job(self):
        self.jobs["jobs"].append(dict(name="new-job", conclusion="failure"))
        self.jobs["total_count"] += 1
        self.check()

    def test_job_names_match_ci_yml(self):
        jobs = CI.read_text().split("\njobs:\n", 1)[1]
        # The only explicit job name expands the single OS matrix.
        self.assertEqual(re.findall(r"^    name: (.+)$", jobs, re.M), ["build-test (${{ matrix.os }})"])
        names = re.findall(r"^  ([\w-]+):", jobs, re.M)
        names.remove("build-test")
        systems, = re.findall(r"^        os: \[(.+)\]", jobs, re.M)
        names.extend(f"build-test ({system.strip()})" for system in systems.split(","))
        self.assertCountEqual(names, {MAC} | OTHER_JOBS)

    def test_only_the_second_bot_attempt_can_switch_to_intel(self):
        # Check the actual routing expression without executing workflow text.
        build = CI.read_text().split("\n  build-test:\n", 1)[1].split("\n    steps:", 1)[0]
        selector = build.split("runs-on:", 1)[1].strip().removeprefix(">-").strip()
        self.assertRegex(selector, r"^\${{[\s\S]+}}$")
        guards = " ".join(selector[3:-2].split()).split(" && ")
        self.assertEqual(guards.pop(), "'macos-26-intel' || matrix.os")
        self.assertCountEqual(guards, [
            "matrix.os == 'macos-latest'",
            "github.run_attempt == '2'",
            "github.triggering_actor == 'github-actions[bot]'",
        ])

    def test_intel_cancellation_cannot_trigger_another_retry(self):
        self.mac["labels"] = ["macos-26-intel"]
        self.check()
        self.run_info["run_attempt"] = 2
        retry_request = Mock()
        get = Mock()
        retry(self.run_info, get, retry_request)
        get.assert_not_called()
        retry_request.assert_not_called()

    def test_real_test_failures_stay_visible_even_with_capacity_notes(self):
        self.mac.update(conclusion="failure", runner_id=9, runner_name="mac", steps=[{"conclusion": "failure"}])
        self.check()

    def test_both_annotations_required(self):
        for notes in ([], self.annotations[:1], self.annotations[1:]):
            self.annotations = notes
            self.check()

    def test_api_errors_propagate(self):
        rerun = Mock(side_effect=RuntimeError)
        with self.assertRaises(RuntimeError):
            retry(self.run_info, Mock(side_effect=RuntimeError), rerun)
        rerun.assert_not_called()
        with self.assertRaises(RuntimeError):
            retry(self.run_info, self.get, rerun)
        rerun.assert_called_once_with(42)

    def test_ineligible_jobs_and_stale_runs(self):
        for obj, changes in [
            (self.run_info, dict(run_attempt=2, conclusion="cancelled", path="other", pull_requests=[])),
            (self.mac, dict(conclusion="failure", runner_id=10, runner_name="runner",
                            steps=[{}], labels=["other"], name="some other job")),
            (self.pr, dict(state="closed", head={"sha": "new"})),
            (self.latest, dict(id=18, run_attempt=2, status="in_progress")),
        ]:
            for key, value in changes.items():
                with self.subTest(key=key, value=value), patch.dict(obj, {key: value}):
                    self.check()
