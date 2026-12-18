"""Exercise installed binaries on a fresh non-remote repo. Requires Python Playwright."""
import fcntl
import json
import os
from pathlib import Path
import secrets
import subprocess
import sys
import tempfile
import time
from playwright.sync_api import sync_playwright

MODEL = """
import json, sys, time, os, urllib.request
from pathlib import Path
role = sys.argv[1]
prompt = sys.stdin.read()
marker = Path(__file__).with_name("assigned")
def sync_gate(step):
    here = marker.with_name(step)
    here.touch()
    for _ in range(300):
        if here.with_suffix(".release").exists():
            return
        time.sleep(.1)
    raise TimeoutError(step)


def tool(method, out):
    req = dict(jsonrpc="2.0", id=1, method="tools/call", params=dict(name=method, arguments=out))
    r = urllib.request.Request(os.environ["CLICKVIBE_MCP"], data=json.dumps(req).encode(),
                               headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(r, timeout=15) as response:
        result = json.load(response)["result"]
        assert not result.get("isError"), result
    return result["content"][0].get("text", result["content"][0])


if role == "intake":
    names = [t["name"] for t in json.loads(os.environ["CLICKVIBE_TOOLS"])]
    if "cv_authorize_issue" in names:
        assert names == ["cv_authorize_issue"] and "可以干了" in prompt and "one.txt" not in prompt
        out = dict(action="authorize_issue")
    else:
        assert "cv_draft" in prompt and "##" in prompt
        if "material_id=" in prompt:
            import re
            refs = re.findall("material_id=([a-zA-Z0-9_-]+)", prompt)
            shot = tool("cv_material", dict(id=refs[0]))
            assert shot["type"] == "image" and shot["mimeType"] == "image/png"
            assert tool("cv_material", dict(id=refs[1])) == "blueprint-294"
            tool("cv_attach", dict(source_id=refs[0], name="圈图.png",
                                   boxes=[dict(x=50, y=50, w=600, h=400)], description="演示区域"))
            tool("cv_attach", dict(source_id=refs[1]))
            tool("cv_attach", dict(name="方案.md", content="# 测试文档"))
            sys.exit()
        if "查一下当前文件" in prompt:
            if "可以干了" in prompt:
                assert "保持第一份不变" in prompt
                out = dict(action="create_issue", title="追加第三份文件", body="只增加 third.txt。")
            elif "先别做" in prompt:
                print("保持第一份不变，等你决定。")
                sys.exit()
            else:
                assert "one.txt" in tool("cv_files", dict(filter="one"))
                assert "one.txt" in tool("cv_search", dict(query="one"))
                assert tool("cv_read", dict(path="one.txt")).strip() == "one"
                print("当前 one.txt 里写着 one。")
                sys.exit()
        else:
            out = dict(action="draft", title="多语言搜索", body="搜索时支持多语言分词。")
elif role == "lead":
    if marker.exists():
        out = dict(action="review", summary="review the combined change")
    else:
        marker.touch()
        out = dict(action="assign", assignments=[dict(id=n, task="create " + n + ".txt") for n in ("one", "two")], spec="two files")
elif role == "worker":
    name = prompt.splitlines()[0].removeprefix("Agent: ")
    assert name in ("one", "two")
    if "contents?" in prompt:
        out = dict(action="talk", to="review", message="checked one")
    else:
        if name == "two":
            sync_gate("working")
        Path(name + ".txt").write_text(name)
        out = dict(action="done", summary="created " + name)
else:
    for name in ("one", "two"):
        assert Path(name + ".txt").read_text() == name
    asked = marker.with_name("asked")
    if not asked.exists():
        sync_gate("review")
        asked.touch()
        out = dict(action="talk", to="one", message="contents?")
    elif not marker.with_name("posted").exists():
        assert "checked one" in prompt
        marker.with_name("posted").touch()
        out = dict(action="post", message="verified both files")
    else:
        out = dict(action="approve", summary="verified both files")
method = "cv_" + out.pop("action")
tool(method, out)
print("工具已调用。这句话只是交谈。")
"""


def smoke(root, binaries, browser):
    git = lambda *args: subprocess.run(["git", *args], cwd=root, check=True,
                                       capture_output=True, timeout=10)
    git("init", "-b", "main")
    git("config", "user.email", "test@example.org")
    git("config", "user.name", "Test")
    git("config", "commit.gpgsign", "false")
    git("commit", "--allow-empty", "-m", "base")
    base = git("rev-parse", "HEAD").stdout
    project = dict(name="demo", path=str(root), base="main", kind="local",
                   checks=[["test", "-f", "one.txt"], ["test", "-f", "two.txt"]], manual=True,
                   worker_profiles={"one": dict(id="example-author", name="First author")})
    cfg = dict(listen="127.0.0.1:0", data_dir=str(root.parent / "data"), projects=[project], board=True)
    draft = root.parent / "draft.py"
    draft.write_text(MODEL)
    cfg["intake"] = dict(model=[sys.executable, str(draft), "intake"])
    env = dict(os.environ, CV_SERVER_TOKEN=secrets.token_hex(24), CV_ADMIN_PASSWORD=secrets.token_hex(16))
    (root.parent / "server.json").write_text(json.dumps(cfg))
    proc = subprocess.Popen([binaries / "clickvibe-server"], cwd=root.parent, env=env,
                            stderr=subprocess.PIPE, text=True)
    try:
        line = proc.stderr.readline()
        assert line.startswith("ClickVibe http://127.0.0.1:"), line
        url = line.strip().split()[1]
        page = browser.new_page(http_credentials=dict(username="admin", password=env["CV_ADMIN_PASSWORD"]))
        page.set_default_timeout(15000)
        page.on("pageerror", lambda e: print("Page error", e))
        page.on("dialog", lambda dialog: dialog.accept())
        page.goto(url)
        page.select_option("#create-project", "demo")
        page.fill("#create-title", "生成两份独立的文件")
        page.fill("#create-body", "请生成 one.txt 和 two.txt，内容分别为 one 和 two。")
        with page.expect_response("**/api/issues") as created:
            page.click("#create-submit")
        assert created.value.ok, created.value.text()
        issue = created.value.json()["issue"]["id"]
        page.wait_for_selector(".item")
        model = root.parent / "fake_model.py"
        model.write_text(MODEL)
        models = {name: [sys.executable, str(model), name] for name in ("worker", "lead", "reviewer")}
        models["max_workers"] = 2
        config = dict(server=url, runtime=str(root.parent / "runtime"), models=models, capacity=1, poll_seconds=1)
        (root.parent / "worker.json").write_text(json.dumps(config))
        def daemon():
            return subprocess.Popen([binaries / "clickvibe-worker"], cwd=root.parent, env=env,
                                    stderr=subprocess.PIPE, text=True)

        def check(expected):
            log = root.parent / "runtime/teams.log"
            for _ in range(300):
                if expected():
                    return
                assert worker.poll() is None, worker.stderr.read()
                time.sleep(.1)
            raise TimeoutError(log.read_text() if log.exists() else "worker did not start")

        worker = daemon()
        try:
            for step in ("working", "review"):
                check(lambda: (root.parent / step).is_file())
                worker.terminate()
                assert worker.wait(timeout=10) == 0
                worker = daemon()
                # Confirm the replacement sees the live inherited slot.
                def owned():
                    with (root.parent / "runtime/daemon.lock").open("rb") as lock:
                        try:
                            fcntl.flock(lock, fcntl.LOCK_SH | fcntl.LOCK_NB)
                        except BlockingIOError:
                            return True
                    return False

                check(owned)
                (root.parent / (step + ".release")).touch()
            check(lambda: any(i["status"] == "approval" for i in page.request.get(url + "/api/items").json()["items"]))
        finally:
            for step in ("working", "review"):
                (root.parent / (step + ".release")).touch()
            if worker.poll() is None:
                worker.terminate()
                worker.wait(timeout=10)
        assert git("rev-parse", "HEAD").stdout == base
        page.click("#items-refresh")
        page.locator(".item", has_text="待批准").click()
        stale = page.request.post(url + "/api/actions", data=dict(project="demo", issue=issue,
                                             action="approve", head="0" * 40))
        assert stale.status == 409 and git("rev-parse", "HEAD").stdout == base
        with page.expect_response("**/api/actions") as action:
            page.get_by_role("button", name="批准候选").click()
        assert action.value.ok, action.value.text()
        page.locator(".item", has_text="已关闭").wait_for()
        assert git("status", "--porcelain").stdout == b""
        for name in ("one", "two"):
            assert (root / (name + ".txt")).read_text() == name
        page.click("#tab-board")
        page.locator("#board-list", has_text="verified both files").wait_for()
        page.click("#tab-logs")
        page.select_option("#logs-project", "demo")
        page.fill("#logs-issue", issue)
        page.click("#logs-search")
        page.get_by_role("button", name="First author · example-author").first.wait_for()
        page.locator("#logs-list").get_by_text("reviewer", exact=False).first.wait_for()
        with page.expect_download() as download:
            page.click("#logs-export")
        events = [json.loads(row) for row in Path(download.value.path()).read_text().splitlines()]
        assert {e["role"] for e in events} >= {"lead", "worker", "reviewer"}
        assert sum(e["role"] == "daemon" and e["kind"] == "start" for e in events) == 1
        assert sum(e["role"] == "daemon" and e["kind"] == "decision" for e in events) == 1
        with page.expect_response("**/api/logs?**profile=example-author") as filtered:
            page.get_by_role("button", name="First author · example-author").first.click()
        selected = filtered.value.json()["events"]
        assert selected and all(e["agent"] == "one" for e in selected)
        page.click("#tab-talk")
        page.click("#conv-new")
        page.select_option("#talk-project", "demo")
        page.fill("#talk-text", "请先预览草稿，搜索时支持多语言分词。")
        page.click("#talk-submit")
        confirm = page.get_by_role("button", name="确认建单")
        confirm.wait_for()
        assert len(page.request.get(url + "/api/items").json()["items"]) == 1
        with page.expect_response("**/api/conversations/confirm") as response:
            confirm.click()
        receipt = response.value
        assert receipt.ok, receipt.text()
        repeat = page.request.post(receipt.url, data=receipt.request.post_data_json)
        assert repeat.ok and repeat.json()["issue"]["id"] == receipt.json()["issue"]["id"]
        assert len(page.request.get(url + "/api/items").json()["items"]) == 2
        page.locator("#conv-issue", has_text="已建单").wait_for()
        page.click("#conv-new")
        page.select_option("#talk-project", "demo")
        for text, answer, count in [
            ("查一下当前文件，能否再增加一份？", "当前 one.txt 里写着 one", 2),
            ("先别做，保留已有文件", "保持第一份不变", 2),
            ("可以干了", "已创建 Issue", 3),
        ]:
            page.fill("#talk-text", text)
            page.click("#talk-submit")
            page.locator("#conv-messages .assistant", has_text=answer).wait_for()
            assert page.locator("#conv-draftbox button").count() == 0
            assert len(page.request.get(url + "/api/items").json()["items"]) == count
        assert not page.locator("#talk-form").is_visible()
        page.click("#conv-new")
        page.select_option("#talk-project", "demo")
        shot = page.locator("#talk-form").screenshot()
        page.set_input_files("#talk-files", [
            dict(name="截图.png", mimeType="image/png", buffer=shot),
            dict(name="需求.txt", mimeType="text/plain", buffer=b"blueprint-294"),
        ])
        assert page.locator("#talk-file-list .file-row").count() == 2
        with page.expect_response("**/api/conversations/talk") as sent:
            page.click("#talk-submit")
        assert sent.value.ok, sent.value.text()
        files = sent.value.json()["attachments"]
        assert [f["name"] for f in files] == ["圈图.png", "需求.txt", "方案.md"]
        page.locator(".assistant .material-thumb").click()
        page.wait_for_function("document.querySelector('#material-preview-image').naturalWidth > 0")
        page.click("#material-preview-close")
        assert page.locator(".user .material-thumb").count() == 1
        for link, expected in zip(page.locator(".assistant .material-download").all(),
                                  [None, b"blueprint-294", "# 测试文档".encode()], strict=True):
            with page.expect_download() as delivery:
                link.click()
            data = delivery.value.path().read_bytes()
            if expected is None:
                assert data.startswith(b"\x89PNG") and data != shot
            else:
                assert data == expected
        assert len(page.request.get(url + "/api/items").json()["items"]) == 3
        print("OK image and text upload, annotated preview and binary downloads")
        print("OK code discussion, deferral, natural start and duplicate confirmation. OK two restarts + board + messages. Web -> Issue -> daemon -> two workers -> review -> manual approval -> merge -> export", len(events))
    finally:
        proc.terminate()
        proc.wait(timeout=15)


if __name__ == "__main__":
    bins = Path(sys.argv[1] if len(sys.argv) > 1 else "dist").resolve()
    with tempfile.TemporaryDirectory(prefix="clickvibe-web-") as tmp, sync_playwright() as pw:
        repo = Path(tmp) / "repo"
        repo.mkdir()
        smoke(repo, bins, pw.chromium.launch())
