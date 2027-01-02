#!/usr/bin/env python3
"""隔离验证 scripts/ci-reuse.sh 与 scripts/ci-probe.sh（#1211 平台锚重做）。

用本地 HTTP mock 提供 GitHub API 的真实应答形状（commits / pulls / runs 列表 /
attempts/{n} 含 referenced_workflows / contents / attempts/{n}/jobs /
jobs/{id}/steps/{n}/logs），端到端运行真实的 ci-reuse.sh 决策脚本，断言
skip/reason 与 GITHUB_OUTPUT。

证据链分三个阶段验证，三个 SHA 全程是互不相同的独立事实：
  1. 归属与树：落地提交为两父合并且 pulls API 的 merge_commit_sha 直接绑定 PR；
     平台锚 referenced_workflows 的 path@sha 是该 PR 的 SYNTHETIC 合成提交
     （refs/pull/N/merge），经 commits API 证明是 PR head 的两父合并且 tree 与
     落地树相等。锚 sha 永不与落地 sha 比较。
  2. 内容绑定：caller ci.yml 以相对 ./ 调用 callee，且两个文件都在锚 sha
     （历史 run 实际执行的提交）下经 contents API 读取，与落地检出逐字节一致。
  3. 日志探针：先用结构化 jobs API 绑定唯一的 probe step（精确 step 名 +
     唯一 number + success），再取官方 /jobs/{id}/steps/{n}/logs 的该步日志，
     逐字节只读该步 stdout 中的恰好一条规范探针行；探针 head 必须是锚合成
     提交（pull_request 检出的真实 SHA），jobs API 的 head_sha 必须是 PR head。
一切缺口一律保守回退且脚本不退出非零。一切写入都在 tempfile。
"""
import base64
import json
import os
import re
import subprocess
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

HERE = Path(__file__).resolve().parent
REUSE = HERE / "ci-reuse.sh"
PROBE = HERE / "ci-probe.sh"
CALLEE = HERE.parent / ".github" / "workflows" / "witness.yml"
CALLER = HERE.parent / ".github" / "workflows" / "ci.yml"

REPO = "ai-daming/clickvibe"
BASE_SHA = "b" * 40
HEAD_SHA = "f" * 40          # PR_HEAD_SHA：落地合并提交的第二个父
SYNTHETIC_SHA = "e" * 40     # SYNTHETIC_SHA：referenced_workflows 锚 sha
LANDING_SHA = "7" * 40       # LANDING_SHA：push 事件收到的提交
TREE = "4" * 40              # 三者内容相同时共享的 git tree
OTHER_TREE = "5" * 40
PR = 1204
RUN_ID = 53237925607
JOB_ID = 164866191917
JOB_NAME = "Go Server (1/2)"
PROBE_STEP_NAME = "Record CI reuse probe"
PROBE_STEP_NUMBER = 4
CALLER_PATH = ".github/workflows/ci.yml"
CALLEE_PATH = ".github/workflows/witness.yml"
ANCHOR_PATH = f"{REPO}/{CALLEE_PATH}@{SYNTHETIC_SHA}"
ANCHOR_REF = f"refs/pull/{PR}/merge"

ENV_KEYS = ("runner_os", "runner_arch", "runner_environment", "image_os",
            "image_version", "kernel", "os", "go", "node", "npm", "git", "bwrap")


def probe_line(tree=TREE, head=SYNTHETIC_SHA, event="pull_request", run=RUN_ID,
               attempt=1, **env_over):
    """源 run 的探针行：pull_request 检出的 head 是合成提交。"""
    env = {k: v for k, v in zip(ENV_KEYS, (
        "Linux", "X64", "github-hosted", "ubuntu", "24.04.1",
        "6.8.0-1015-github", "Ubuntu 24.04.1 LTS", "go1.25.0", "v20.0.0",
        "9.0.0", "2.43.0", ""))}
    env.update(env_over)
    d = {"tree": tree, "head": head, "event": event, "run": run,
         "attempt": attempt, "kernel": env.pop("kernel"), "os": env.pop("os"),
         "go": env.pop("go"), "node": env.pop("node"), "npm": env.pop("npm"),
         "git": env.pop("git"), "bwrap": env.pop("bwrap")}
    d.update(env)
    return "ci-reuse-probe v1 " + json.dumps(
        d, sort_keys=True, separators=(",", ":"))


TS = "2027-01-02T02:48:0%d.0000000Z "


def step_log(lines, step_cmd='Run ../scripts/ci-probe.sh "$RUNNER_TEMP/ci-reuse-probe.txt"'):
    """probe step 自己日志的真实形状：runner 的 ##[group]Run…##[endgroup]
    包着命令横幅，真实 stdout 在其后，全部带时间戳前缀。"""
    out = [TS % 2 + f"##[group]{step_cmd}",
           TS % 2 + "##[endgroup]"]
    out += [TS % 3 + ln for ln in lines]
    return "\n".join(out) + "\n"


def default_fixture():
    return {
        "landing": {
            "sha": LANDING_SHA,
            "commit": {"tree": {"sha": TREE},
                       "message": f"Merge pull request #{PR} from "
                                  f"ai-daming/clickvibe/work\n\nbody"},
            "parents": [{"sha": BASE_SHA}, {"sha": HEAD_SHA}],
        },
        "synthetic_commit": {
            "sha": SYNTHETIC_SHA,
            "commit": {"tree": {"sha": TREE}},
            "parents": [{"sha": BASE_SHA}, {"sha": HEAD_SHA}],
        },
        "pr": {
            "number": PR, "merged": True, "merge_commit_sha": LANDING_SHA,
            "head": {"sha": HEAD_SHA, "ref": "clickvibe/work",
                     "repo": {"full_name": REPO}},
            "base": {"ref": "dev", "repo": {"full_name": REPO}},
        },
        "runs": [ {
            "id": RUN_ID, "path": ".github/workflows/ci.yml",
            "event": "pull_request", "status": "completed",
            "conclusion": "success", "run_attempt": 1,
            "head_branch": "clickvibe/work", "head_sha": HEAD_SHA,
            "head_repository": {"full_name": REPO},
            "html_url": f"https://github.com/{REPO}/actions/runs/{RUN_ID}",
            "pull_requests": [],
        } ],
        "run_attempt": {
            "id": RUN_ID, "run_attempt": 1, "event": "pull_request",
            "status": "completed", "conclusion": "success",
            "referenced_workflows": [{"path": ANCHOR_PATH,
                                      "sha": SYNTHETIC_SHA,
                                      "ref": ANCHOR_REF}],
        },
        "caller_content": CALLER.read_text(),
        "callee_content": CALLEE.read_text(),
        "attempt_jobs": [ {
            "id": JOB_ID, "name": JOB_NAME, "run_id": RUN_ID,
            "run_attempt": 1,
            # jobs API 的 head_sha 是 PR head，不是合成提交
            "head_sha": HEAD_SHA, "status": "completed",
            "conclusion": "success",
            "steps": [{"number": 1, "name": "Set up job", "conclusion": "success"},
                      {"number": 2, "name": "Run actions/checkout@v4",
                       "conclusion": "success"},
                      {"number": 3, "name": "Run actions/setup-go@v6",
                       "conclusion": "success"},
                      {"number": PROBE_STEP_NUMBER, "name": PROBE_STEP_NAME,
                       "conclusion": "success"},
                      {"number": 5, "name": "Decide CI reuse",
                       "conclusion": "success"},
                      {"number": 6, "name": "Test Server with race detector",
                       "conclusion": "success"}],
        } ],
        "probe_step_log": step_log([probe_line()]),
        "codes": {},  # route -> 强制 http code
    }


class MockGitHub:
    ATTEMPT_RE = re.compile(
        r"^/repos/[^/]+/[^/]+/actions/runs/\d+/attempts/(\d+)$")
    STEP_LOG_RE = re.compile(
        r"^/repos/[^/]+/[^/]+/actions/jobs/(\d+)/steps/(\d+)/logs$")

    def __init__(self, fixture):
        self.fixture = fixture

    def handle(self, handler, path):
        fx = self.fixture
        code = 200
        body = b"{}"
        ctype = "application/json"
        bare = path.split("?")[0]
        try:
            if bare.startswith(f"/repos/{REPO}/commits/"):
                sha = bare.split("/")[-1]
                if sha == LANDING_SHA:
                    body = json.dumps(fx["landing"]).encode()
                elif sha == SYNTHETIC_SHA:
                    body = json.dumps(fx["synthetic_commit"]).encode()
                else:
                    code, body = 404, b'{"message":"Not Found"}'
            elif bare == f"/repos/{REPO}/pulls/{PR}":
                body = json.dumps(fx["pr"]).encode()
            elif path.startswith(f"/repos/{REPO}/actions/runs?"):
                body = json.dumps({"total_count": len(fx["runs"]),
                                   "workflow_runs": fx["runs"]}).encode()
            elif bare.startswith(
                    f"/repos/{REPO}/actions/runs/{RUN_ID}/attempts/") \
                    and bare.endswith("/jobs"):
                body = json.dumps({"total_count": len(fx["attempt_jobs"]),
                                   "jobs": fx["attempt_jobs"]}).encode()
            elif self.ATTEMPT_RE.match(bare):
                body = json.dumps(fx["run_attempt"]).encode()
            elif bare.startswith(f"/repos/{REPO}/contents/{CALLER_PATH}"):
                body = self.contents(fx["caller_content"])
            elif bare.startswith(f"/repos/{REPO}/contents/{CALLEE_PATH}"):
                body = self.contents(fx["callee_content"])
            elif bare == f"/repos/{REPO}/actions/jobs/{JOB_ID}/logs":
                # 整 job 日志端点：决策脚本不得再使用它
                code, body = 404, b'{"message":"Not Found"}'
            elif self.STEP_LOG_RE.match(bare):
                job_id, step_no = self.STEP_LOG_RE.match(bare).groups()
                if int(job_id) != JOB_ID:
                    code, body = 404, b'{"message":"Not Found"}'
                else:
                    body = fx["probe_step_log"].encode()
                    ctype = "text/plain"
            else:
                code, body = 404, b'{"message":"Not Found"}'
        except Exception as exc:  # noqa: BLE001
            code, body = 500, str(exc).encode()
        forced = fx["codes"].get(bare)
        if forced:
            code = forced
            body = b'{"message":"forced"}'
        handler.send_response(code)
        handler.send_header("Content-Type", ctype)
        handler.send_header("Content-Length", str(len(body)))
        handler.end_headers()
        handler.wfile.write(body)

    @staticmethod
    def contents(text):
        content = base64.b64encode(text.encode()).decode()
        return json.dumps({"encoding": "base64", "content": content}).encode()


def serve(fixture):
    mock = MockGitHub(fixture)

    class H(BaseHTTPRequestHandler):
        def do_GET(self):
            mock.handle(self, self.path)

        def log_message(self, *args):
            pass

    srv = ThreadingHTTPServer(("127.0.0.1", 0), H)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    return srv


class ReuseTest(unittest.TestCase):
    def setUp(self):
        self.fx = default_fixture()
        self.srv = serve(self.fx)
        self.tmp = Path(tempfile.mkdtemp(prefix="ci-reuse-test."))
        self.ws = self.tmp / "ws"
        (self.ws / ".github" / "workflows").mkdir(parents=True)
        (self.ws / CALLER_PATH).write_text(CALLER.read_text())
        (self.ws / CALLEE_PATH).write_text(CALLEE.read_text())
        self.out = self.tmp / "github_output"
        self.summary = self.tmp / "summary.md"
        self.probe_file = self.tmp / "probe.txt"
        # 本 job 是 push 运行：检出的是落地提交本身
        self.probe_file.write_text(
            probe_line(head=LANDING_SHA, event="push") + "\n")

    def tearDown(self):
        self.srv.shutdown()
        self.srv.server_close()

    def run_reuse(self, job_name=JOB_NAME, sha=LANDING_SHA, branch="dev",
                  event="push", extra_env=None):
        env = dict(os.environ)
        env.update({
            "GITHUB_REPOSITORY": REPO, "GITHUB_SHA": sha,
            "GITHUB_REF_NAME": branch, "GITHUB_EVENT_NAME": event,
            "GITHUB_API_URL": f"http://127.0.0.1:{self.srv.server_port}",
            "GITHUB_TOKEN": "test-token", "GITHUB_WORKSPACE": str(self.ws),
            "GITHUB_OUTPUT": str(self.out), "GITHUB_STEP_SUMMARY": str(self.summary),
        })
        if extra_env:
            for k, v in extra_env.items():
                if v is None:
                    env.pop(k, None)
                else:
                    env[k] = v
        p = subprocess.run(["bash", str(REUSE), job_name, str(self.probe_file)],
                           capture_output=True, text=True, env=env, timeout=120)
        outputs = {}
        if self.out.exists():
            for line in self.out.read_text().splitlines():
                k, _, v = line.partition("=")
                outputs[k] = v
        return p, outputs

    # ======================= 阶段 1：归属与树 ==============================
    # 三个 SHA 互不相同、树相同：完整的正例。
    def test_positive_dev_merge_reuses_with_three_distinct_shas(self):
        self.assertNotEqual(HEAD_SHA, SYNTHETIC_SHA)
        self.assertNotEqual(SYNTHETIC_SHA, LANDING_SHA)
        self.assertNotEqual(HEAD_SHA, LANDING_SHA)
        self.assertEqual(self.fx["landing"]["commit"]["tree"]["sha"],
                         self.fx["synthetic_commit"]["commit"]["tree"]["sha"])
        p, o = self.run_reuse()
        self.assertEqual(p.returncode, 0, p.stderr)
        self.assertEqual(o["skip"], "true")
        self.assertIn("verified", o["reason"])
        self.assertIn(ANCHOR_PATH, o["reason"])
        self.assertIn(SYNTHETIC_SHA, o["reason"])
        self.assertIn(f"run {RUN_ID}", p.stderr)
        s = self.summary.read_text()
        self.assertIn("reused", s)
        self.assertIn(f"#{PR}", s)
        self.assertIn("attempts/1", s)
        self.assertIn("refs/pull/1204/merge", s)

    def test_positive_main_branch(self):
        self.fx["pr"]["base"]["ref"] = "main"
        p, o = self.run_reuse(branch="main")
        self.assertEqual(p.returncode, 0)
        self.assertEqual(o["skip"], "true")

    def test_positive_run_attribution_via_pull_requests_field(self):
        self.fx["runs"][0]["pull_requests"] = [{"number": PR}]
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "true")

    def test_positive_rerun_attempt_2(self):
        self.fx["runs"][0]["run_attempt"] = 2
        self.fx["run_attempt"]["run_attempt"] = 2
        self.fx["attempt_jobs"][0]["run_attempt"] = 2
        self.fx["probe_step_log"] = step_log([probe_line(attempt=2)])
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "true")
        self.assertIn("attempt 2", self.summary.read_text())

    def test_positive_other_shard_job_independent(self):
        self.fx["attempt_jobs"].append({**self.fx["attempt_jobs"][0],
                                        "id": 999, "name": "Go Server (0/2)",
                                        "conclusion": "failure",
                                        "steps": [{"number": 4, "name": "t",
                                                   "conclusion": "failure"}]})
        p, o = self.run_reuse()
        # 同名唯一的是 (1/2)，其它分片失败不影响本分片的证据绑定
        self.assertEqual(o["skip"], "true")

    # ---- 锚（referenced_workflows）缺口 ----------------------------------
    def test_anchor_missing_falls_back(self):
        del self.fx["run_attempt"]["referenced_workflows"]
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("no referenced_workflows field", o["reason"])

    def test_anchor_not_a_list_falls_back(self):
        self.fx["run_attempt"]["referenced_workflows"] = {}
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("not a list", o["reason"])

    def test_anchor_two_entries_falls_back(self):
        self.fx["run_attempt"]["referenced_workflows"] = [
            self.fx["run_attempt"]["referenced_workflows"][0],
            {"path": f"{REPO}/{CALLEE_PATH}@{SYNTHETIC_SHA}",
             "sha": SYNTHETIC_SHA, "ref": ANCHOR_REF}]
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("exactly one relative callee", o["reason"])

    def test_anchor_same_path_from_other_repo_falls_back(self):
        self.fx["run_attempt"]["referenced_workflows"][0]["path"] = \
            f"evil/clickvibe/{CALLEE_PATH}@{SYNTHETIC_SHA}"
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("same-path call from another repo", o["reason"])

    def test_anchor_fixed_sha_call_falls_back(self):
        # callee 固定在别的 sha 上：path@sha 形如本仓库 callee 但锚提交查无此提交
        self.fx["run_attempt"]["referenced_workflows"][0]["path"] = \
            f"{REPO}/{CALLEE_PATH}@{'9' * 40}"
        self.fx["run_attempt"]["referenced_workflows"][0]["sha"] = "9" * 40
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("synthetic anchor commit", o["reason"])

    def test_anchor_path_sha_field_disagreement_falls_back(self):
        self.fx["run_attempt"]["referenced_workflows"][0]["sha"] = "9" * 40
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("disagrees with the sha embedded", o["reason"])

    def test_anchor_non_commit_path_falls_back(self):
        self.fx["run_attempt"]["referenced_workflows"][0]["path"] = \
            f"{REPO}/{CALLEE_PATH}@refs/heads/dev"
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("non-commit form", o["reason"])

    def test_anchor_ref_other_pr_falls_back(self):
        self.fx["run_attempt"]["referenced_workflows"][0]["ref"] = \
            f"refs/pull/{PR + 1}/merge"
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn(f"refs/pull/{PR + 1}/merge", o["reason"])

    def test_anchor_branch_ref_falls_back(self):
        self.fx["run_attempt"]["referenced_workflows"][0]["ref"] = \
            "refs/heads/dev"
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("not this PR's synthetic merge", o["reason"])

    def test_anchor_record_of_other_run_falls_back(self):
        self.fx["run_attempt"]["id"] = 111
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("attempt record names run", o["reason"])

    def test_anchor_record_of_other_attempt_falls_back(self):
        self.fx["run_attempt"]["run_attempt"] = 9
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("attempt 9", o["reason"])

    def test_anchor_entry_missing_fields_falls_back(self):
        self.fx["run_attempt"]["referenced_workflows"][0] = \
            {"path": ANCHOR_PATH}
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("lacks path/sha/ref", o["reason"])

    def test_synthetic_commit_unknown_falls_back(self):
        # 锚 sha 指向平台查无的提交：不是该 PR 的真实合成提交
        self.fx["run_attempt"]["referenced_workflows"][0] = {
            "path": f"{REPO}/{CALLEE_PATH}@{'9' * 40}",
            "sha": "9" * 40, "ref": ANCHOR_REF}
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("synthetic anchor commit", o["reason"])

    def test_synthetic_tree_differs_falls_back(self):
        # 同 PR head 的合成提交内容已改变（tree 不同）：执行的不再是落地内容
        self.fx["synthetic_commit"]["commit"]["tree"]["sha"] = OTHER_TREE
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("differs from landing tree", o["reason"])

    def test_synthetic_not_a_merge_falls_back(self):
        self.fx["synthetic_commit"]["parents"] = [{"sha": BASE_SHA}]
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("1-parent commit", o["reason"])

    def test_synthetic_second_parent_not_pr_head_falls_back(self):
        self.fx["synthetic_commit"]["parents"][1] = {"sha": "c" * 40}
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("not a merge of PR head", o["reason"])

    def test_synthetic_commit_query_500_falls_back(self):
        self.fx["codes"][f"/repos/{REPO}/commits/{SYNTHETIC_SHA}"] = 500
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")

    # ---- 归属（PR 绑定）缺口 ---------------------------------------------
    def test_pr_merge_sha_mismatch_falls_back(self):
        self.fx["pr"]["merge_commit_sha"] = "9" * 40
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("merge_commit_sha", o["reason"])

    def test_pr_targets_other_branch_falls_back(self):
        self.fx["pr"]["base"]["ref"] = "release"
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("not dev", o["reason"])

    def test_non_merge_commit_falls_back(self):
        self.fx["landing"]["parents"] = [{"sha": BASE_SHA}]
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("1 parents", o["reason"])

    def test_subject_without_pr_hint_falls_back(self):
        self.fx["landing"]["commit"]["message"] = "direct push"
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")

    def test_pr_not_merged_falls_back(self):
        self.fx["pr"]["merged"] = False
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")

    def test_pr_merged_onto_other_base_rejected_by_merge_sha(self):
        # PR 曾落在另一 base：第二次合并产生不同的合成提交，pulls API 直接拒绝
        self.fx["pr"]["merge_commit_sha"] = "8" * 40
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("merge_commit_sha", o["reason"])

    # ---- 事件与分支 ------------------------------------------------------
    def test_pull_request_event_never_reuses(self):
        p, o = self.run_reuse(event="pull_request")
        self.assertEqual(o["skip"], "false")
        self.assertIn("push-only", o["reason"])

    def test_feature_branch_never_reuses(self):
        p, o = self.run_reuse(branch="clickvibe/work")
        self.assertEqual(o["skip"], "false")

    # ---- run/attempt 缺口 ------------------------------------------------
    def test_latest_run_failed_older_success_never_reused(self):
        self.fx["runs"].insert(1, {**self.fx["runs"][0], "id": RUN_ID + 1,
                                   "conclusion": "failure"})
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("no reuse of older runs", o["reason"])

    def test_latest_run_cancelled_falls_back(self):
        self.fx["runs"][0]["conclusion"] = "cancelled"
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")

    def test_latest_run_in_progress_falls_back(self):
        self.fx["runs"][0]["status"] = "in_progress"
        self.fx["runs"][0]["conclusion"] = None
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")

    def test_run_head_sha_mismatch_falls_back(self):
        self.fx["runs"][0]["head_sha"] = "a" * 40
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("head_sha mismatch", o["reason"])

    def test_run_of_other_workflow_ignored(self):
        self.fx["runs"][0]["path"] = ".github/workflows/other.yml"
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("no .github/workflows/ci.yml run", o["reason"])

    def test_run_pull_requests_other_pr_falls_back(self):
        self.fx["runs"][0]["pull_requests"] = [{"number": 999}]
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("attributes itself", o["reason"])

    def test_run_from_fork_head_repo_falls_back(self):
        self.fx["runs"][0]["head_repository"] = {"full_name": "other/clickvibe"}
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")

    # ======================= 阶段 2：内容绑定 ==============================
    def caller_ci_yml(self, text):
        (self.ws / CALLER_PATH).write_text(text)

    def test_caller_external_uses_falls_back(self):
        self.caller_ci_yml(
            "jobs:\n  reuse-anchor:\n    uses: ai-daming/clickvibe"
            "/.github/workflows/witness.yml@7e05c3de\n")
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("only the relative same-commit form", o["reason"])

    def test_caller_fixed_sha_relative_uses_falls_back(self):
        self.caller_ci_yml(
            "jobs:\n  reuse-anchor:\n"
            "    uses: ./.github/workflows/witness.yml@7e05c3de\n")
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("only the relative same-commit form", o["reason"])

    def test_caller_without_witness_falls_back(self):
        self.caller_ci_yml("jobs:\n  plain:\n    runs-on: ubuntu-latest\n")
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("exactly one relative uses:", o["reason"])

    def test_caller_double_witness_falls_back(self):
        self.caller_ci_yml(
            "jobs:\n  a:\n    uses: ./.github/workflows/witness.yml\n"
            "  b:\n    uses: ./.github/workflows/witness.yml\n")
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("2 times", o["reason"])

    def test_callee_content_differs_falls_back(self):
        self.fx["callee_content"] = "name: evil\n"
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("differs from the landing checkout's own file",
                      o["reason"])

    def test_caller_content_differs_at_anchor_falls_back(self):
        # 历史提交上的 caller 与落地树不一致：平台锚证明的是别的内容
        self.fx["caller_content"] = "name: old caller\njobs:\n  plain: {}\n"
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn(CALLER_PATH, o["reason"])
        self.assertIn(SYNTHETIC_SHA, o["reason"])

    def test_callee_content_query_500_falls_back(self):
        self.fx["codes"][f"/repos/{REPO}/contents/{CALLEE_PATH}"] = 500
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")

    def test_missing_local_witness_falls_back(self):
        (self.ws / CALLEE_PATH).unlink()
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("local callee witness.yml not readable", o["reason"])

    # ---- job/shard 缺口 --------------------------------------------------
    def test_missing_shard_falls_back(self):
        self.fx["attempt_jobs"] = []
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("0 jobs named", o["reason"])

    def test_duplicated_job_name_falls_back(self):
        self.fx["attempt_jobs"].append({**self.fx["attempt_jobs"][0], "id": 998})
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("2 jobs named", o["reason"])

    def test_failed_shard_falls_back(self):
        self.fx["attempt_jobs"][0]["conclusion"] = "failure"
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")

    def test_job_bound_to_other_attempt_falls_back(self):
        self.fx["attempt_jobs"][0]["run_attempt"] = 3
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("run_attempt", o["reason"])

    def test_job_bound_to_other_run_falls_back(self):
        self.fx["attempt_jobs"][0]["run_id"] = 1
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("run_id", o["reason"])

    def test_job_head_sha_mismatch_falls_back(self):
        # jobs API 的 head_sha 必须是 PR head，不是合成提交
        self.fx["attempt_jobs"][0]["head_sha"] = "c" * 40
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("head_sha", o["reason"])

    def test_job_head_sha_synthetic_instead_of_pr_head_falls_back(self):
        self.fx["attempt_jobs"][0]["head_sha"] = SYNTHETIC_SHA
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("head_sha", o["reason"])

    def test_empty_step_list_falls_back(self):
        self.fx["attempt_jobs"][0]["steps"] = []
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("empty step list", o["reason"])

    def test_failed_step_falls_back(self):
        self.fx["attempt_jobs"][0]["steps"][-1]["conclusion"] = "failure"
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("step 6", o["reason"])

    def test_skipped_step_falls_back(self):
        self.fx["attempt_jobs"][0]["steps"][-1]["conclusion"] = "skipped"
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")

    def test_other_name_job_queries_fall_back(self):
        p, o = self.run_reuse(job_name="Go Integration (2/3)")
        self.assertEqual(o["skip"], "false")
        self.assertIn("0 jobs named", o["reason"])

    # ======================= 阶段 3：日志探针 ==============================
    def test_probe_step_missing_falls_back(self):
        # jobs API 中没有结构化的 probe step：不猜、不搜日志
        self.fx["attempt_jobs"][0]["steps"] = [
            s for s in self.fx["attempt_jobs"][0]["steps"]
            if s["name"] != PROBE_STEP_NAME]
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("0 steps named", o["reason"])

    def test_probe_step_duplicated_falls_back(self):
        self.fx["attempt_jobs"][0]["steps"].append(
            {"number": 9, "name": PROBE_STEP_NAME, "conclusion": "success"})
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("2 steps named", o["reason"])

    def test_probe_step_skipped_falls_back(self):
        for s in self.fx["attempt_jobs"][0]["steps"]:
            if s["name"] == PROBE_STEP_NAME:
                s["conclusion"] = "skipped"
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("Record CI reuse probe)=skipped", o["reason"])

    def test_probe_step_log_unavailable_falls_back(self):
        self.fx["codes"][f"/repos/{REPO}/actions/jobs/{JOB_ID}"
                         f"/steps/{PROBE_STEP_NUMBER}/logs"] = 403
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("403", o["reason"])

    def test_probe_step_log_without_probe_line_falls_back(self):
        self.fx["probe_step_log"] = step_log(["plain output, no probe"])
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("0 canonical probe lines", o["reason"])

    def test_probe_step_log_duplicated_probe_line_falls_back(self):
        self.fx["probe_step_log"] = step_log([probe_line(), probe_line()])
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("2 canonical probe lines", o["reason"])

    def test_probe_step_log_without_timestamp_prefix_still_parsed(self):
        # 无时间戳的 step log 形状同样可解析
        self.fx["probe_step_log"] = \
            f"##[group]Run probe\n##[endgroup]\n{probe_line()}\n"
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "true")

    def test_probe_line_outside_step_log_never_consumed(self):
        # 即便探针行出现在任何别处，脚本也只读被绑定 step 的日志端点
        self.fx["codes"][f"/repos/{REPO}/actions/jobs/{JOB_ID}"
                         f"/steps/{PROBE_STEP_NUMBER}/logs"] = 500
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")

    def test_probe_bound_to_other_run_falls_back(self):
        self.fx["probe_step_log"] = step_log([probe_line(run=111)])
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("probe names run 111", o["reason"])

    def test_probe_bound_to_other_attempt_falls_back(self):
        self.fx["probe_step_log"] = step_log([probe_line(attempt=7)])
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("attempt 7", o["reason"])

    def test_probe_head_not_synthetic_falls_back(self):
        # 历史检出的 head 必须是锚合成提交；PR head 或落地 sha 都是缺口
        self.fx["probe_step_log"] = step_log([probe_line(head=HEAD_SHA)])
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("not the anchor synthetic commit", o["reason"])

    def test_probe_head_landing_sha_falls_back(self):
        self.fx["probe_step_log"] = step_log([probe_line(head=LANDING_SHA)])
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")

    def test_probe_event_not_pull_request_falls_back(self):
        self.fx["probe_step_log"] = step_log(
            [probe_line(event="push")])
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")

    def test_probe_without_tree_falls_back(self):
        line = probe_line().replace(f'"tree":"{TREE}"', '"tree":""')
        self.fx["probe_step_log"] = step_log([line])
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")

    def test_preview_merge_tree_differs_falls_back(self):
        # PR head 与落地同树，但历史 job 实际检出的是不同的预合并树
        self.fx["probe_step_log"] = step_log(
            [probe_line(tree="6" * 40)])
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("differs from landing tree", o["reason"])

    def test_environment_mismatch_falls_back(self):
        self.fx["probe_step_log"] = step_log(
            [probe_line(image_version="26.04.2")])
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("environment differs", o["reason"])
        self.assertIn("image_version", o["reason"])

    def test_own_probe_tree_differs_from_landing_falls_back(self):
        self.probe_file.write_text(
            probe_line(head=LANDING_SHA, event="push",
                       tree=OTHER_TREE) + "\n")
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("differs from landing tree", o["reason"])

    def test_own_probe_head_not_landing_falls_back(self):
        self.probe_file.write_text(
            probe_line(head=SYNTHETIC_SHA, event="push") + "\n")
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("own probe head", o["reason"])

    def test_missing_own_probe_file_falls_back(self):
        self.probe_file.unlink()
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("missing or unreadable", o["reason"])

    # ---- 查询故障与回退 --------------------------------------------------
    def force(self, route, code):
        self.fx["codes"][route] = code

    def test_commits_query_500_falls_back(self):
        self.force(f"/repos/{REPO}/commits/{LANDING_SHA}", 500)
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("500", o["reason"])

    def test_pr_query_404_falls_back(self):
        self.force(f"/repos/{REPO}/pulls/{PR}", 404)
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        self.assertIn("404", o["reason"])

    def test_runs_query_500_falls_back(self):
        self.force(f"/repos/{REPO}/actions/runs", 500)
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")

    def test_run_attempt_query_500_falls_back(self):
        self.force(f"/repos/{REPO}/actions/runs/{RUN_ID}/attempts/1", 500)
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")

    def test_jobs_query_500_falls_back(self):
        self.force(f"/repos/{REPO}/actions/runs/{RUN_ID}/attempts/1/jobs", 500)
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")

    def test_summary_written_on_fallback(self):
        self.fx["pr"]["merged"] = False
        p, o = self.run_reuse()
        self.assertEqual(o["skip"], "false")
        s = self.summary.read_text()
        self.assertIn("fallback", s)
        self.assertIn(o["reason"], s)

    def test_script_never_exits_nonzero(self):
        for kwargs in ({}, {"event": "pull_request"},
                       {"sha": ""}, {"branch": "feature"}):
            self.out.write_text("")
            p, o = self.run_reuse(**kwargs)
            self.assertEqual(p.returncode, 0, p.stderr)


class ProbeTest(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp(prefix="ci-probe-test."))

    def init_repo(self):
        repo = self.tmp / "repo"
        (repo / "apps").mkdir(parents=True)
        (repo / "apps" / "main.go").write_text("package main\n")
        for cmd in ("git init -q", "git config user.email t@t",
                    "git config user.name t", "git add -A",
                    "git commit -qm init"):
            subprocess.run(cmd.split(), cwd=repo, check=True)
        return repo

    def run_probe(self, cwd, env_extra=None):
        env = dict(os.environ)
        env.update({"RUNNER_OS": "Linux", "RUNNER_ARCH": "X64",
                    "ImageOS": "ubuntu", "ImageVersion": "24.04.1",
                    "GITHUB_EVENT_NAME": "pull_request", "GITHUB_RUN_ID": "1",
                    "GITHUB_RUN_ATTEMPT": "1"})
        env.update(env_extra or {})
        f = self.tmp / "probe.txt"
        p = subprocess.run(["bash", str(PROBE), str(f)], cwd=cwd,
                           capture_output=True, text=True, env=env, timeout=60)
        lines = [ln for ln in p.stdout.splitlines()
                 if ln.startswith("ci-reuse-probe v1 ")]
        return p, f, lines

    def test_probe_records_checkout_tree_and_single_line(self):
        repo = self.init_repo()
        tree = subprocess.run(["git", "rev-parse", "HEAD^{tree}"], cwd=repo,
                              capture_output=True, text=True,
                              check=True).stdout.strip()
        p, f, lines = self.run_probe(repo / "apps")
        self.assertEqual(p.returncode, 0, p.stderr)
        self.assertEqual(len(lines), 1)
        self.assertEqual(len(f.read_text().splitlines()), 1)
        d = self.parse(lines[0])
        self.assertEqual(d["tree"], tree)
        self.assertEqual(d["event"], "pull_request")
        self.assertEqual(d["image_version"], "24.04.1")
        for k in ("head", "run", "attempt", "runner_os", "image_os", "os",
                  "go", "git", "bwrap", "kernel"):
            self.assertIn(k, d)

    def parse(self, line):
        return json.loads(line[len("ci-reuse-probe v1 "):])

    def test_probe_fails_without_git(self):
        bare = self.tmp / "not-a-repo"
        bare.mkdir()
        p, f, lines = self.run_probe(bare)
        self.assertNotEqual(p.returncode, 0)
        self.assertEqual(lines, [])
        self.assertFalse(f.exists())

    def test_probe_needs_exactly_one_arg(self):
        p = subprocess.run(["bash", str(PROBE)], capture_output=True)
        self.assertEqual(p.returncode, 2)

    def test_probe_json_sorted_compact_and_stable(self):
        repo = self.init_repo()
        _, _, lines = self.run_probe(repo / "apps")
        d = self.parse(lines[0])
        again = json.dumps(d, sort_keys=True, separators=(",", ":"))
        self.assertEqual(lines[0], "ci-reuse-probe v1 " + again)


class WorkflowPermissionsTest(unittest.TestCase):
    """ci.yml 中实际含 id: reuse 的 job 必须显式只读权限，且仅这些 job 有。"""

    WORKFLOW = HERE.parent / ".github" / "workflows" / "ci.yml"

    def load_jobs(self):
        import yaml
        with open(self.WORKFLOW) as f:
            doc = yaml.safe_load(f)
        return doc["jobs"]

    def test_reuse_jobs_exactly_expected_set_with_readonly_permissions(self):
        import yaml
        jobs = self.load_jobs()
        reuse_ids = [jid for jid, job in jobs.items()
                     if any(s.get("id") == "reuse"
                            for s in job.get("steps") or [])]
        self.assertEqual(sorted(reuse_ids),
                         ["go-core", "go-integration", "go-server", "go-team"])
        for jid in reuse_ids:
            perms = jobs[jid].get("permissions")
            self.assertEqual(
                perms, {"contents": "read", "actions": "read",
                        "pull-requests": "read"},
                f"job {jid} permissions mismatch",
            )
            token_env = next(s for s in jobs[jid]["steps"]
                             if s.get("id") == "reuse")["env"]["GITHUB_TOKEN"]
            self.assertIn("github.event_name == 'push'", token_env)

    def test_non_reuse_jobs_do_not_gain_api_permissions(self):
        jobs = self.load_jobs()
        for jid, job in jobs.items():
            steps = job.get("steps") or []
            if any(s.get("id") == "reuse" for s in steps):
                continue
            perms = job.get("permissions")
            self.assertNotIn("actions", perms or {}, f"job {jid} gained actions:read")
            self.assertNotIn("pull-requests", perms or {},
                             f"job {jid} gained pull-requests:read")


if __name__ == "__main__":
    unittest.main(verbosity=2)
