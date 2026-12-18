"""Run an isolated ClickVibe trial with the bundled binaries and a real CLI."""

import argparse
import base64
import json
import os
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
cli = parser.parse_args().cli
server = root / "dist/clickvibe-server"
runner = root / "dist/clickvibe-runner"
if not server.is_file() or not runner.is_file():
    sys.exit("缺少 dist 下的程序，请先运行 ./build.sh")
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
if cli == "pi":
    s["intake"]["model"] = w["models"]["lead"]
for name, cfg in (("server", s), ("runner", w)):
    (work / (name + ".json")).write_text(json.dumps(cfg, indent=2))

password = secrets.token_urlsafe(16)
env = {k: v for k, v in os.environ.items() if not k.startswith("CV_")}
env["CV_SERVER_TOKEN"] = secrets.token_hex(24)
children = []
try:
    proc = subprocess.Popen([server], cwd=work, env=dict(env, CV_ADMIN_PASSWORD=password))
    children.append(proc)
    url = w["server"]
    auth = base64.b64encode(("admin:" + password).encode()).decode()
    request = urllib.request.Request(url + "/api/projects", headers={"Authorization": "Basic " + auth})
    local = urllib.request.build_opener(urllib.request.ProxyHandler({}), urllib.request.HTTPHandler())
    for _ in range(100):
        if proc.poll() is not None:
            sys.exit("试用服务未启动。请检查上方错误和 8787 端口。")
        try:
            with local.open(request, timeout=1) as response:
                if response.status == 200:
                    break
        except OSError:
            time.sleep(0.1)
    else:
        sys.exit("无法连接试用服务。")
    children.append(subprocess.Popen([runner], cwd=work, env=env))
    print(url, "admin", password)
    print(work, flush=True)
    while all(child.poll() is None for child in children):
        time.sleep(0.5)
    sys.exit("试用进程退出，请检查上方错误。")
except KeyboardInterrupt:
    pass
finally:
    for child in reversed(children):
        if child.poll() is None:
            child.terminate()
        child.wait(timeout=15)
