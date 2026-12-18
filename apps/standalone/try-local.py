"""Run an isolated ClickVibe trial with the bundled binaries and a real CLI."""

import argparse
import base64
import json
import os
import signal
from pathlib import Path
import secrets
import shutil
import subprocess
import sys
import tempfile
import time
import urllib.request

root = Path(__file__).resolve().parent
parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("cli", choices=["codex", "pi"])
parser.add_argument("--no-intake", action="store_true",
                    help="不启动可选的 Intake，关闭建单前的模型讨论")
opts = parser.parse_args()
cli = opts.cli
server = root / "dist/clickvibe-server"
runner = root / "dist/clickvibe-runner"
intake = root / "dist/clickvibe-intake"
needed = [server, runner] + ([] if opts.no_intake else [intake])
missing = [p.name for p in needed if not p.is_file()]
if missing:
    sys.exit("缺少 dist 下的程序（%s），请先运行 ./build.sh" % "、".join(missing))
for exe in ("git", cli):
    if not shutil.which(exe):
        sys.exit(f"请先安装并配置 {exe}")

work = Path(tempfile.mkdtemp(prefix="clickvibe-try-")).resolve()
repo = work / "repo"
repo.mkdir()
for args in (["init", "-q", "-b", "main"], ["config", "user.name", "Demo"],
             ["config", "user.email", "demo@example.org"], ["config", "commit.gpgsign", "false"],
             ["commit", "-q", "--allow-empty", "-m", "Initial commit"]):
    subprocess.run(["git", *args], cwd=repo, check=True, timeout=15)

examples = root / "examples"
s = json.loads((examples / "server.json").read_text())
w = json.loads((examples / ("runner-pi.json" if cli == "pi" else "runner.json")).read_text())
s["projects"][0]["path"] = str(repo)
s["data_dir"] = str(work / "data")
w["runtime"] = str(work / "runtime")
configs = [("server", s), ("runner", w)]
if opts.no_intake:
    s.pop("intake", None)
else:
    ic = json.loads((examples / "intake.json").read_text())
    if cli == "pi":
        # The Intake model only reads and discusses; keep it on the old read-only
        # argv instead of reusing the team Lead's command above.
        ic["model"] = [
            "pi", "--provider", "zai-coding-cn", "--model", "glm-5.3-flash",
            "--thinking", "off", "--no-session", "--no-extensions",
            "--no-skills", "--no-context-files", "--tools", "read", "-p",
        ]
    configs.append(("intake", ic))
for name, cfg in configs:
    (work / (name + ".json")).write_text(json.dumps(cfg, indent=2))

password = secrets.token_urlsafe(16)
base_env = {k: v for k, v in os.environ.items() if not k.startswith("CV_")}
env = dict(base_env, CV_SERVER_TOKEN=secrets.token_hex(24))
# Intake shares only CV_INTAKE_TOKEN with the server. It never inherits the
# runner token, the console password or any Git/GitHub/SSH credential from the
# environment; the model CLI it starts likewise sees no CV_INTAKE_TOKEN.
intake_env = {k: v for k, v in base_env.items()
              if not k.startswith(("GIT_", "GH_", "GITHUB_", "SSH_"))}
intake_env["CV_INTAKE_TOKEN"] = secrets.token_hex(24)

children = []


def stop_all():
    for child in reversed(children):
        if child.poll() is not None:
            continue
        try:
            os.killpg(child.pid, signal.SIGTERM)
        except ProcessLookupError:
            continue
        try:
            child.wait(timeout=15)
        except subprocess.TimeoutExpired:
            try:
                os.killpg(child.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            try:
                child.wait(timeout=15)
            except subprocess.TimeoutExpired:
                pass


signal.signal(signal.SIGTERM, signal.default_int_handler)

try:
    server_env = dict(env, CV_ADMIN_PASSWORD=password)
    if not opts.no_intake:
        server_env["CV_INTAKE_TOKEN"] = intake_env["CV_INTAKE_TOKEN"]
    server_proc = subprocess.Popen([server], cwd=work, start_new_session=True,
                                   env=server_env)
    children.append(server_proc)
    url = w["server"]
    auth = base64.b64encode(("admin:" + password).encode()).decode()
    request = urllib.request.Request(url + "/api/projects", headers={"Authorization": "Basic " + auth})
    local = urllib.request.build_opener(urllib.request.ProxyHandler({}), urllib.request.HTTPHandler())
    for _ in range(100):
        if server_proc.poll() is not None:
            sys.exit("试用服务未启动。请检查上方错误和 8787 端口。")
        try:
            with local.open(request, timeout=1) as response:
                if response.status == 200:
                    break
        except OSError:
            time.sleep(0.1)
    else:
        sys.exit("无法连接试用服务。")
    intake_proc = None
    if not opts.no_intake:
        intake_proc = subprocess.Popen([intake], cwd=work, env=intake_env, start_new_session=True)
        children.append(intake_proc)
    runner_proc = subprocess.Popen([runner], cwd=work, env=env, start_new_session=True)
    children.append(runner_proc)
    print(url, "admin", password)
    print(work, flush=True)
    intake_down = False
    while True:
        if server_proc.poll() is not None or runner_proc.poll() is not None:
            sys.exit("试用进程退出，请检查上方错误。")
        if intake_proc is not None and not intake_down and intake_proc.poll() is not None:
            intake_down = True
            print("Intake 已退出，建单前讨论停用；其余进程继续运行。", flush=True)
        time.sleep(0.5)
except KeyboardInterrupt:
    pass
finally:
    stop_all()
