"""Real-browser acceptance for the Web Console collaboration view (#567, this phase).

One bounded run against freshly built binaries:

* a temporary isolated git repo under the short portable ``/tmp`` root, no
  remote, random tokens, no real credentials;
* the page creates both issues; a real clickvibe-runner runs deterministic
  fake models, so every fact the page shows comes from real team and
  review records: two same-specialty Workers plus a third instance
  withdrawn after registering, code and shared-file adoption, consult /
  formal-specialist / delivery reviews, a multi-reviewer conflict design
  reset, a formal specialist re-invited with the same scope on the
  reworked candidate (the recheck — not an auto-approval — settles F1
  on that candidate), a reviewer replacement, and a manual approval merge;
* between the specialist recheck and the delivery review the paced
  scripted reply waits on a gate file under the run's GOCACHE path until
  the browser checks release it; in that deterministic window the real
  browser must show F1 resolved with the recheck's own basis and the
  issue still undelivered — a release is never an auto-approval;
* the assertions compare the rendered view with the Server's formal
  records (GET /api/logs/collaboration), click the card's lightweight
  jump buttons, expand the details, download a shared artifact and check
  nothing private leaks (message bodies, raw command text,
  credential-shaped text). Before asserting the absence,
  the script verifies the sentinel texts really entered real model
  inputs, so the no-leak checks are meaningful;
* the failure-path displays (delayed issue switch, failed-read retry,
  wrong-issue response, history insufficiency) are simulated with
  temporary Playwright GET interception only — the normal path is never
  intercepted or injected;
* screenshots are written only when ``CV_COLLAB_SHOTS`` is set: the
  default (unexpanded) card while a released reset still awaits review
  mid-run, the default card once settled, plus the desktop / narrow
  pages; without it no screenshot is taken.

Every wait is a stage with a 45 s hard cap, the whole script self-bounds
at 170 s (run it under an outer ``timeout``), an off-script Lead turn
raises immediately with a bounded, token-redacted summary of the local
``data/events`` note/failure/tool_error records, and every started
process is terminated in ``finally`` while the temporary tree is always
removed. Requires Python Playwright with Chromium. Run from ``apps/``:

    timeout 180 python3 integration/console_collaboration.py dist
"""
import json
import os
import secrets
import shutil
import subprocess
import sys
import tempfile
import time
from pathlib import Path
from playwright.sync_api import sync_playwright

START = time.monotonic()
DEADLINE_S = 170      # whole-script self-bound, under the outer timeout
STAGE_WAIT_S = 45     # one stage's hard cap
PAGE_TIMEOUT_MS = 15000
PACE_GATE_S = 45      # the paced reply's own hard cap waiting for the release

# Marker text the Lead's private chat carries; neither the chat nor any
# reply round may ever render it on the page.
PRIVATE = "不应出现在页面上"
# Credential-shaped text a Worker summary carries on purpose; the display
# must redact it before it ever reaches the page or the API response.
SECRET = "supersecret-ref-123"

MODEL_SHELL = """#!/bin/sh
d=@GC@/@NAME@
n=$(cat "$d.n" 2>/dev/null || echo 0); n=$((n+1))
echo "$n" > "$d.n" || { echo "fake model: cannot write $d.n" >&2; exit 21; }
cat > "$d.in-$n.md" || { echo "fake model: cannot save stdin" >&2; exit 21; }
@BODY@
if [ -n "${params:-}" ]; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' \\
    --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":'"$params"'}' "$CLICKVIBE_MCP" >/dev/null || exit 23
fi
echo "Completed the tool request"
"""

# The Lead serves both issues: the mini team's prompts carry solo.txt.
# Main-flow turns 1..11 are the scripted scenario; line 12 (`*`) is a
# trap: it must never be consumed, because the settling delivery review
# publishes and ends the run before the Lead is revived. Sentinel texts
# are substituted by the generator (@PRIVATE@), never interpolated here.
LEAD_BODY = """if grep -qF 'solo.txt' "$d.in-$n.md"; then
  if [ -f "$d.mini" ]; then
    rm -f "$d.mini"
    params='{"name":"cv_review","arguments":{"summary":"review the solo change"}}'
  else
    touch "$d.mini"
    params='{"name":"cv_assign","arguments":{"assignments":[{"id":"solo","task":"create solo.txt"}]}}'
  fi
else
  case $n in
   1) params='{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add the retry feature","specialist":"impl"}]}}' ;;
   2) params='{"name":"cv_review","arguments":{"reviewers":[{"id":"r1","specialist":"r1def"},{"id":"r2","specialist":"r2def"},{"id":"r3","specialist":"r3def"}],"summary":"three independent delivery reviewers"}}' ;;
   3) params='{"name":"cv_talk","arguments":{"to":"w","message":"私聊：重试规则或许该集中化，你怎么看？此消息@PRIVATE@"}}' ;;
   4) params='{"name":"cv_reset","arguments":{"summary":"the retry rule fails on web and api each with their own backoff; rework covers both; progress: shared layer planned","findings":[{"id":"F1","severity":"reset","title":"retry policy contradicts idempotency"}]}}' ;;
   5) params='{"name":"cv_review","arguments":{"reviewers":[{"id":"peer","kind":"consult","specialist":"peerdef","scope":"general design advice"},{"id":"sp","kind":"specialist","specialist":"spdef","scope":"retry semantics"}],"summary":"consult plus a first specialist pass on the current candidate"}}' ;;
   6) params='{"name":"cv_assign","arguments":{"assignments":[{"id":"w3","task":"verify entry points on every path","specialist":"impl"}]}}' ;;
   7) params='{"name":"cv_stop","arguments":{"to":"w3","summary":"not needed, withdrawn"}}' ;;
   8) params='{"name":"cv_assign","arguments":{"assignments":[{"id":"w2","task":"rework: one shared retry layer for every entry point","specialist":"impl"}]}}' ;;
   9) params='{"name":"cv_review","arguments":{"reviewers":[{"id":"sp","kind":"specialist","specialist":"spdef","scope":"retry semantics"}],"summary":"formal specialist recheck of the reworked candidate"}}' ;;
   10) params='{"name":"cv_talk","arguments":{"to":"w2","message":"pace check: while this reply is pending, the console must show the released reset and no delivery yet"}}' ;;
   11) params='{"name":"cv_review","arguments":{"reviewers":[{"id":"r4","specialist":"r4def"}],"summary":"independent delivery review of the reworked candidate"}}' ;;
   *) params='{"name":"cv_needs_input","arguments":{"summary":"unexpected trap"}}' ;;
  esac
fi"""

# One specialist script serves the three same-specialty Workers; the
# assignment and chat texts in the prompt select the turn, never the
# shared call counter (w3 talks in a loop until the Lead's stop lands, so
# the impl count is timing-dependent). The pace reply holds on a gate file
# under the run's GOCACHE path until the script releases it after the
# browser checks; the hard cap keeps the member inside its model timeout.
# The private-chat and pace reply turns make no tool call: a discussion
# reply never delivers.
IMPL_BODY = """if grep -qF 'rework: one shared retry layer' "$d.in-$n.md"; then
  grep -q shared-layer f.txt || echo shared-layer >> f.txt
  params='{"name":"cv_done","arguments":{"summary":"shared retry layer in place"}}'
elif grep -qF 'verify entry points' "$d.in-$n.md"; then
  params='{"name":"cv_talk","arguments":{"to":"lead","message":"w3 registered and queued; stop it now"}}'
elif grep -qF 'this reply is pending' "$d.in-$n.md"; then
  : > "$d.pace"
  i=0
  while [ ! -f "$d.pace.release" ] && [ "$i" -lt @PACE@ ]; do
    sleep 1
    i=$((i+1))
  done
  params=''
elif grep -qF '此消息@PRIVATE@' "$d.in-$n.md"; then
  params=''
else
  echo retry-x > f.txt
  printf 'field report body' > "$CV_ARTIFACT_DIR/report.md"
  params='{"name":"cv_done","arguments":{"summary":"did it (token=@SECRET@ must never display)"}}'
fi"""

# The formal specialist: the first pass approves its own scope on the old
# candidate and rightly leaves the reset standing (a specialist approval
# never has to settle a reset). After the rework it is re-invited with
# the same scope on the NEW candidate; that recheck — a formal delegation
# stating the scope it covered — is what factually settles F1.
SP_BODY = """test -f f.txt || exit 15
case $n in
 1) params='{"name":"cv_approve","arguments":{"summary":"the retry semantics hold on this candidate; the open reset stays with the delivery review"}}' ;;
 *) params='{"name":"cv_approve","arguments":{"scope":"re-checked the retry rule across every entry point","summary":"rechecked on the reworked candidate: the finding no longer holds","findings":[{"id":"F1","severity":"reset","title":"retry policy contradicts idempotency","status":"resolved","basis":"every entry point goes through the shared retry layer; re-ran the retry test"}]}}' ;;
esac"""

# member script name -> (pre shell, single tool call)
SIMPLE_BODIES = {
    "r1": ("test -f f.txt || exit 15",
           '{"name":"cv_approve","arguments":{"summary":"no concern from my angle"}}'),
    "r2": ("test -f f.txt || exit 15",
           '{"name":"cv_approve","arguments":{"summary":"nothing on my side"}}'),
    "r3": ("test -f f.txt || exit 15",
           '{"name":"cv_changes","arguments":{"summary":"the retry rule is wrong across every entry point",'
           '"findings":[{"severity":"reset","title":"retry policy contradicts idempotency",'
           '"detail":"web, api and the job runner each retry with their own backoff; reproduced on two entries"}]}}'),
    "peer": ("test -f f.txt || exit 15",
             '{"name":"cv_approve","arguments":{"summary":"advisory: the design could centralize retries"}}'),
    "r4": ("grep -q shared-layer f.txt || exit 15",
           '{"name":"cv_approve","arguments":{"summary":"the reworked candidate answers the original finding; approving the complete candidate"}}'),
    "solo": ("echo solo-content > solo.txt",
             '{"name":"cv_done","arguments":{"summary":"solo file created"}}'),
    "rev2": ("test -f solo.txt || exit 15",
             '{"name":"cv_approve","arguments":{"summary":"solo verified"}}'),
}

# specialist definition id -> (script name, display name)
DEFS = [
    ("leaddef", "lead", "Lead 主持"),
    ("impl", "impl", "重试实现"),
    ("r1def", "r1", "独立评审一"),
    ("r2def", "r2", "独立评审二"),
    ("r3def", "r3", "独立评审三"),
    ("r4def", "r4", "独立评审四"),
    ("peerdef", "peer", "设计同侪咨询"),
    ("spdef", "sp", "重试专项复核"),
    ("solodef", "solo", "单人实现"),
    ("rev2def", "rev2", "单人评审"),
]

TITLE_MAIN = "重试规则系统性返工与多人审查"
BODY_MAIN = ("多人协作场景：add the retry feature。同专业两名 Worker、多人审查冲突、"
             "设计重置、独立复核后手动批准。")
TITLE_MINI = "精简团队单点交付"
BODY_MINI = "solo.txt 单人交付与单人审查，编制与工单一不同。"

PAGE_LEAKS = (SECRET, PRIVATE, "registered and queued", "grep -q shared-layer",
              "echo retry-x", "token=")


class Boundary(Exception):
    """A bounded wait ran out or the flow went off-script; carries the
    bounded diagnostic context."""


def redact_all(s, secrets):
    for v in secrets:
        if v:
            s = s.replace(v, "[redacted]")
    return s


def eventually(what, check, timeout_s, runner=None, server=None, interval=0.5,
               guard=None, diagnose=None):
    """Poll a predicate with a hard upper limit; die on a dead process or
    an off-script turn (the guard raises straight through)."""
    deadline = min(time.monotonic() + timeout_s, START + DEADLINE_S)
    last = None
    while time.monotonic() < deadline:
        for proc, label in ((runner, "runner"), (server, "server")):
            if proc is not None and proc.poll() is not None:
                tail = ""
                try:
                    tail = (proc.stderr.read() or "")[-1200:]
                except Exception:
                    pass
                raise Boundary(f"{label} exited during {what}: {tail}")
        if guard is not None:
            guard()  # may raise Boundary with the bounded diagnostics
        try:
            if check():
                return
        except Exception as exc:  # transient page/api races are retried, bounded
            last = exc
        time.sleep(interval)
    msg = f"timeout waiting for {what}: {last}"
    if diagnose is not None:
        msg += "\n" + diagnose()
    raise Boundary(msg)


def counter(gc, name):
    f = gc / f"{name}.n"
    return f.read_text().strip() if f.exists() else "0"


def tail_in_view(page):
    """The body/actions card (#item-detail's tail container, which holds
    the approval entry) is scrolled into the viewport."""
    return page.evaluate("""() => {
      const d = document.getElementById('item-detail');
      const t = d && d.lastElementChild;
      if (!t) return false;
      const r = t.getBoundingClientRect();
      return r.top >= 0 && r.top < window.innerHeight;
    }""")


def review_in_view(page):
    """The review section heading inside the collaboration card is in view."""
    return page.evaluate("""() => {
      const t = [...document.querySelectorAll('#item-detail .collab h3')]
        .find(h => h.textContent === '审查与 Design Reset');
      if (!t) return false;
      const r = t.getBoundingClientRect();
      return r.top >= 0 && r.top < window.innerHeight;
    }""")


def dump(root, gc, runner, server, secrets=()):
    """One bounded, token-redacted diagnostic: dead-process stderr, the
    runner's teams.log tail, the call counters and the local data/events
    note/failure/tool_error summaries. Never prints a token."""
    parts = []
    for proc, label in ((runner, "runner"), (server, "server")):
        if proc and proc.poll() is not None:
            try:
                parts.append(f"{label} stderr tail: "
                             + redact_all(proc.stderr.read() or "", secrets)[-1200:])
            except Exception:
                pass
    log = root / "runtime" / "teams.log"
    if log.exists():
        parts.append("teams.log tail: " + redact_all(log.read_text(errors="replace"), secrets)[-1200:])
    parts.append(f"counters: lead={counter(gc, 'lead')} impl={counter(gc, 'impl')} sp={counter(gc, 'sp')}")
    evs = []
    for f in sorted((root / "data" / "events").glob("*/*.json")):
        try:
            ev = json.loads(f.read_text(errors="replace"))
        except Exception:
            continue
        if ev.get("kind") not in ("note", "failure", "tool_error"):
            continue
        line = " ".join(str(ev.get("text", "")).split())[:200]
        when = str(ev.get("time", ""))[11:19]
        evs.append(f"{when} {ev.get('kind')} {ev.get('agent')}: {redact_all(line, secrets)}")
        if len(evs) >= 30:
            evs.append("…(more events omitted)")
            break
    if evs:
        parts.append("data/events note/failure/tool_error:\n  " + "\n  ".join(evs))
    return "\n".join(parts)


def main(bins, shots):
    root = Path(tempfile.mkdtemp(prefix="cv-collab-", dir="/tmp"))
    runner = server = None
    pace_release = None
    try:
        repo = root / "repo"
        repo.mkdir()
        def git(*a):
            out = subprocess.run(["git", *a], cwd=repo, check=True, capture_output=True, timeout=15)
            return out.stdout
        git("init", "-q", "-b", "main")
        git("config", "user.email", "t@example.org")
        git("config", "user.name", "T")
        git("config", "commit.gpgsign", "false")
        git("config", "--local", "maintenance.autoDetach", "false")
        (repo / "base.txt").write_text("base\n")
        git("add", ".")
        git("commit", "-qm", "base")

        gc = root / "gocache"          # members may write here under the sandbox
        gc.mkdir()
        pace_release = gc / "impl.pace.release"   # freed in finally on any exit
        def model_body(text):
            # The sentinel texts and the pace duration are substituted into
            # the shell templates here, at generation time — shell quoting
            # stays intact, and every script is sh -n checked below.
            return (text.replace("@PRIVATE@", PRIVATE).replace("@SECRET@", SECRET)
                        .replace("@PACE@", str(PACE_GATE_S)))
        def script(name, body):
            path = gc / name
            path.write_text(MODEL_SHELL.replace("@GC@", str(gc)).replace("@NAME@", name)
                            .replace("@BODY@", model_body(body)))
            path.chmod(0o755)
            # Every generated script must parse; a quoting slip is a
            # generation bug, not a run-time surprise.
            subprocess.run(["sh", "-n", str(path)], check=True, timeout=10)
            return [str(path)]
        argv = {"lead": script("lead", LEAD_BODY), "impl": script("impl", IMPL_BODY),
                "sp": script("sp", SP_BODY)}
        for mid, (pre, params) in SIMPLE_BODIES.items():
            argv[mid] = script(mid, pre + "\nparams='" + params + "'")
        specialists = [dict(id=fid, name=name, description=name, model=argv[sn])
                       for fid, sn, name in DEFS]
        models = dict(lead=[], worker=[], reviewer=[], max_workers=4, timeout_seconds=60,
                      specialists=specialists,
                      bindings={"lead": "leaddef", "worker": "solodef", "reviewer": "rev2def"})

        project = dict(name="collab", path=str(repo), base="main", kind="local", manual=True)
        (root / "server.json").write_text(json.dumps(
            dict(listen="127.0.0.1:0", data_dir=str(root / "data"), projects=[project])))
        token, admin = secrets.token_hex(24), secrets.token_hex(16)
        env = dict(os.environ, GOCACHE=str(gc), CV_SERVER_TOKEN=token)
        # Credential isolation: the temporary Runner never inherits the
        # outer CV_ADMIN_PASSWORD / CV_INTAKE_TOKEN; only the Server sees
        # its own fresh admin password.
        for inherited in ("CV_ADMIN_PASSWORD", "CV_INTAKE_TOKEN"):
            env.pop(inherited, None)
        server_env = dict(env, CV_ADMIN_PASSWORD=admin)
        server = subprocess.Popen([str(bins / "clickvibe-server")], cwd=root, env=server_env,
                                  stderr=subprocess.PIPE, text=True)
        line = server.stderr.readline()
        assert line.startswith("ClickVibe http://127.0.0.1:"), line
        url = line.strip().split()[1]
        (root / "runner.json").write_text(json.dumps(dict(
            server=url, runtime=str(root / "runtime"), capacity=1, poll_seconds=1, models=models)))
        secrets_all = (token, admin)
        def diagnose():
            return dump(root, gc, runner, server, secrets_all)
        def turns(limit):
            # The scripted flow consumes exactly `limit` Lead turns; a
            # further turn means the trap fired or the flow derailed.
            def guard():
                c = counter(gc, "lead")
                if int(c or 0) > limit:
                    raise Boundary(f"off-script: the Lead consumed turn {c} (> {limit}); "
                                   f"the scripted flow ended elsewhere\n{diagnose()}")
            return guard

        with sync_playwright() as pw:
            browser = pw.chromium.launch()
            ctx = browser.new_context(http_credentials=dict(username="admin", password=admin))
            ctx.set_default_timeout(PAGE_TIMEOUT_MS)
            page = ctx.new_page()
            page.on("pageerror", lambda e: print("Page error", e))
            page.on("dialog", lambda d: d.accept())
            api = ctx.request
            page.goto(url)

            def create_issue(title, body):
                page.select_option("#create-project", "collab")
                page.fill("#create-title", title)
                page.fill("#create-body", body)
                with page.expect_response("**/api/issues") as created:
                    page.click("#create-submit")
                assert created.value.ok, created.value.text()
                return created.value.json()["issue"]["id"]

            def snap(node, name):
                if shots is None:
                    return
                shots.mkdir(parents=True, exist_ok=True)
                node.screenshot(path=str(shots / name))

            issue1 = create_issue(TITLE_MAIN, BODY_MAIN)
            page.wait_for_selector(".item")
            runner = subprocess.Popen([str(bins / "clickvibe-runner")], cwd=root, env=env,
                                      stderr=subprocess.PIPE, text=True)

            def statuses():
                return {i["issue"]["id"]: i["status"] for i in api.get(url + "/api/items").json()["items"]}

            # ---- stage: the specialist recheck on the NEW candidate ----
            # Turn 10's paced reply waits on a gate file under the run's
            # GOCACHE path, so the mid-run window is deterministic: the Lead
            # holds between the specialist recheck (turn 9) and the delivery
            # review (turn 11). There F1 is released ON the reworked
            # candidate — resolved with the recheck's own basis, never
            # stale — while no delivery review has approved yet: the release
            # is never an auto-approval, and the API gate waits for every
            # fact the browser check will assert, since the page reads the
            # same recorded sources.
            collab_url = url + f"/api/logs/collaboration?project=collab&issue={issue1}"
            pace_gate = gc / "impl.pace"
            eventually("the paced reply reaching its gate", lambda: pace_gate.is_file(),
                       STAGE_WAIT_S, runner, server, guard=turns(10), diagnose=diagnose)

            def released_not_ready():
                rep = api.get(collab_url).json()
                rv = rep["review"]
                f = rv.get("findings") or []
                if not (f and f[0]["id"] == "F1" and f[0]["status"] == "resolved"
                        and "shared retry layer" in f[0].get("basis", "")):
                    return False
                if rv["ready"] or rv.get("approval") or rep.get("delivery") is not None:
                    return False
                if not any(r.get("decision") == "reset" for r in rv["rounds"]):
                    return False
                if rv.get("stale_resets"):
                    return False   # released on the reworked candidate: never stale mid-run
                return "shared retry layer" in json.dumps(rep, ensure_ascii=False)
            eventually("the specialist recheck releasing F1 mid-run", released_not_ready,
                       STAGE_WAIT_S, runner, server, guard=turns(10), diagnose=diagnose)

            # A released reset is not a delivery: real-browser view mid-run.
            # The recheck's release shows resolved with its own basis on the
            # reworked candidate — never 失效待复核, never an auto-approval
            # — and nothing has been delivered yet. Every attempt re-clicks
            # the issue so the card remounts and fetches the current state.
            card = page.locator("#item-detail .collab")
            def midrun_facts():
                page.locator(".item", has_text=TITLE_MAIN).click()
                card.locator(".member").first.wait_for()
                mid = card.inner_text()
                assert "交付未获支持" in mid, "a released reset must not read as supported delivery"
                assert "所审版本已通过" not in mid, "no approval had concluded yet"
                assert "已解决" in mid and "本轮判定依据" in mid, \
                    "the recheck's release shows resolved with its own basis"
                assert "失效待复核" not in mid, \
                    "a release on the reworked candidate is never displayed stale"
                assert "shared retry layer" in mid, "the recheck's basis is visible mid-run"
                assert "暂无交付记录" in mid and "最终交付依据" not in mid, \
                    "before the delivery review nothing has been delivered"
                assert "运行标识：" in mid, "the live run's member cards show their run marker"
                assert "进行中" in page.locator(".item", has_text=TITLE_MAIN).inner_text(), \
                    "the issue is still running, not awaiting approval"
                return True
            eventually("the mid-run browser view (released ≠ delivered)", midrun_facts,
                       STAGE_WAIT_S, runner, server, guard=turns(10), diagnose=diagnose)
            snap(card, "collab-issue1-midrun-default.png")
            pace_release.touch()   # browser checked the mid-run view; start the delivery review

            # ---- stage: the settling delivery review ends the run ----
            eventually("issue 1 reaching approval", lambda: statuses().get(issue1) == "approval",
                       STAGE_WAIT_S, runner, server, guard=turns(11), diagnose=diagnose)
            assert counter(gc, "lead") == "11", \
                f"the scripted flow must consume exactly 11 Lead turns, got {counter(gc, 'lead')}"
            assert counter(gc, "sp") == "2", "the specialist passes once per invitation"

            # The sentinels really entered real model inputs — the private
            # chat reached the Worker's reply turn, the credential-shaped
            # summary reached the Lead's next turn — so the no-leak checks
            # below assert about a system that actually carried them.
            assert any(PRIVATE in p.read_text() for p in gc.glob("impl.in-*.md")), \
                "the private chat text never reached a real model input"
            assert SECRET in (gc / "lead.in-2.md").read_text(), \
                "the credential-shaped summary never reached the Lead's real model input"

            # ---- the formal records behind issue 1 ----
            report = api.get(collab_url).json()
            assert report["project"] == "collab" and report["issue"] == issue1
            members = {m["id"]: m for m in report["members"]}
            assert set(members) == {"lead", "w", "w2", "w3", "r1", "r2", "r3", "peer", "sp", "r4"}, \
                members.keys()
            assert members["w"]["specialist"] == members["w2"]["specialist"] \
                == members["w3"]["specialist"] == "impl"
            assert members["lead"]["role"] == "lead" and members["w"]["role"] == "worker"
            assert members["r3"]["role"] == "reviewer" and members["sp"]["specialist"] == "spdef"
            wr = members["w"]["rounds"]
            assert len(wr) == 1 and wr[0].get("assigned") and wr[0].get("done") and wr[0].get("commits"), wr
            assert members["w"]["adoptions"] and members["w"]["adoptions"][0].get("candidate")
            assert [a["file"] for a in members["w"]["artifacts"]] == ["report.md"]
            assert members["w"]["messages"] and members["w"]["messages"][0].get("received") == 1
            assert members["w2"]["adoptions"], "w2's rework must be adopted into the candidate"
            w3r = members["w3"]["rounds"]
            assert w3r and w3r[0].get("assigned") and not w3r[0].get("done") and w3r[0].get("stopped"), w3r
            review = report["review"]
            rounds = review["rounds"]
            invites = [r for r in rounds if r["decision"] == "invite"]
            resets = [r for r in rounds if r["decision"] == "reset"]
            approves = [r for r in rounds if r["decision"] == "approve" and r.get("kind", "") != "consult"]
            consults = [r for r in rounds if r.get("kind") == "consult"]
            specials = [r for r in rounds if r.get("kind") == "specialist"]
            changes = [r for r in rounds if r["decision"] == "changes"]
            assert len(invites) == 4 and len(resets) == 1 and len(approves) == 5, \
                (len(invites), len(resets), len(approves))
            assert len(consults) == 1 and len(specials) == 2 and len(changes) == 1
            assert len(invites[0]["assignments"]) == 3, "one atomic three-reviewer invitation"
            assert specials[0].get("assigned") == "retry semantics"
            # The rework's specialist re-invitation and the delivery
            # approval bind one and the same reworked candidate — never the
            # old candidate the first pass judged.
            assert specials[1].get("head") and specials[1]["head"] == approves[-1].get("head") \
                != members["w"]["adoptions"][0].get("candidate"), \
                "the recheck and the delivery approval must bind the reworked candidate"
            assert members["w2"]["adoptions"][0].get("candidate") == approves[-1].get("head"), \
                "the delivered candidate is w2's adopted rework"
            assert members["r3"].get("reviews") and members["r4"].get("reviews")
            f1 = review["findings"]
            assert len(f1) == 1 and f1[0].get("id") == "F1" and f1[0].get("status") == "resolved", f1
            assert "shared retry layer" in f1[0].get("basis", ""), \
                "the final report keeps the recheck's basis for the release"
            assert review["ready"] and review.get("approval", 0) > 0
            assert report["delivery"] and report["delivery"]["review"].get("round") == review.get("approval")
            blob = json.dumps(report, ensure_ascii=False)
            for leak in PAGE_LEAKS + ("field report body",):
                assert leak not in blob, f"report leaked {leak!r}"

            # ---- the page renders the same facts ----
            page.click("#items-refresh")
            page.locator(".item", has_text="待批准").click()
            card = page.locator("#item-detail .collab")
            card.locator(".member", has_text="重试实现").first.wait_for()
            assert card.locator(".member", has_text="重试实现").count() == 3, \
                "w, w2 and w3 are three separate instances of the same specialty"
            # the ordinary user's default view before any manual expansion
            snap(card, "collab-issue1-default.png")
            # the lightweight jump buttons: a real click must bring each
            # target into view — pure scrolling, no request, and a quiet
            # no-op while a refresh has cleared the target
            jumps = card.locator(".collab-jumps")
            assert jumps.is_visible() and jumps.locator("button").count() == 2, \
                "the jump buttons sit at the top of the collaboration card"
            jumps.locator("button", has_text="正文与操作").click()
            assert tail_in_view(page), "the jump must reach the body/actions card"
            jumps.locator("button", has_text="审查与交付").click()
            assert review_in_view(page), "the jump must reach the review section"
            # expand state survives a refresh of the same issue
            card.locator("details").first.locator("summary").click()
            page.click("#items-refresh")
            page.locator(".item", has_text="待批准").click()
            card.locator(".member", has_text="重试实现").first.wait_for()
            assert card.locator("details").first.evaluate("d => d.open"), \
                "an expanded detail must stay expanded across refreshes"
            # open everything and inspect the actual rendered content
            card.locator("details").evaluate_all("els => els.forEach(e => e.open = true)")
            text = card.inner_text()
            for fact in ("已进入候选", "已终止（撤回）", "add the retry feature",
                         "成果采纳", "report.md", "评审邀请 · 3 名评审", "设计重置记录",
                         "触发原因与进展", "正式专项", "retry semantics", "咨询记录（仅供参考",
                         "发现追踪", "已解决", "retry policy contradicts idempotency",
                         "所审版本已通过", "结论：", "审查成员", "受邀正式范围", "自述覆盖范围",
                         "本轮判定依据", "最终交付依据", "shared retry layer", "[redacted]",
                         "正式审查", "不进入门禁追踪", "范围级通过不等于完整候选通过",
                         "本身不解除重置"):
                assert fact in text, f"page misses {fact!r}"
            assert "已被推翻" not in text, "F1 was released by the recheck, not overturned"
            assert "已交回（成员自述）" not in text, "every done round here was adopted"
            for leak in PAGE_LEAKS + ("field report body",):
                assert leak not in text, f"page leaked {leak!r}"
            r3card = page.locator(".member", has_text="独立评审三")
            assert r3card.count() == 1 and "正式审查" in r3card.inner_text()
            # 结论关联按该轮真实 kind 标注：交付审查、正式专项与咨询各归
            # 各的名称，咨询不再冒充正式审查；历史运行逐卡标明运行标识。
            assert "（正式审查）" in r3card.inner_text()
            assert "（正式专项）" in page.locator(".member", has_text="重试专项复核").inner_text()
            assert "（咨询）" in page.locator(".member", has_text="设计同侪咨询").inner_text()
            assert "运行标识（历史运行）：" in text, \
                "after the run ends every card names its own (past) run"
            assert "仅参与沟通或审查" not in text, \
                "the page never invents a role or permission from missing rounds"

            # the shared artifact downloads through the page
            with page.expect_download() as dl:
                card.locator("a", has_text="report.md").click()
            assert dl.value.path().read_text() == "field report body"

            snap(card, "collab-issue1-card.png")
            snap(page, "collab-issue1-desktop.png")
            if shots is not None:
                narrow = browser.new_context(viewport=dict(width=390, height=844),
                                             http_credentials=dict(username="admin", password=admin))
                npage = narrow.new_page()
                npage.goto(url)
                npage.locator(".item", has_text=TITLE_MAIN).click()
                npage.locator("#item-detail .collab .member").first.wait_for()
                njumps = npage.locator("#item-detail .collab .collab-jumps")
                assert njumps.is_visible() \
                    and njumps.locator("button", has_text="正文与操作").is_visible(), \
                    "the jump buttons stay usable on a narrow viewport"
                npage.screenshot(path=str(shots / "collab-issue1-narrow.png"), full_page=True)
                narrow.close()

            # ---- manual approval merges; the closed issue stays viewable ----
            with page.expect_response("**/api/actions") as act:
                page.get_by_role("button", name="批准候选").click()
            assert act.value.ok, act.value.text()
            page.locator(".item", has_text="已关闭").first.wait_for()
            eventually("merged f.txt", lambda: (repo / "f.txt").read_text() == "retry-x\nshared-layer\n",
                       15)
            assert git("status", "--porcelain") == b""
            page.locator("#item-detail .collab", has_text="最终交付依据").wait_for()

            page.click("#tab-logs")
            page.select_option("#logs-project", "collab")
            page.fill("#logs-issue", issue1)
            page.click("#logs-collab")
            closed = page.locator("#item-detail .collab")
            closed.locator(".member", has_text="重试实现").first.wait_for()
            assert "当前没有持有工单的团队" in closed.inner_text()
            assert "PR 已合入：是" in closed.inner_text(), "the local PR records the merge fact"

            # ---- issue 2: a different, minimal composition ----
            issue2 = create_issue(TITLE_MINI, BODY_MINI)
            eventually("issue 2 reaching approval", lambda: statuses().get(issue2) == "approval",
                       STAGE_WAIT_S, runner, server, guard=turns(13), diagnose=diagnose)
            assert counter(gc, "lead") == "13", "mini flow: two more Lead turns"
            page.click("#items-refresh")
            page.locator(".item", has_text=TITLE_MINI).click()
            card2 = page.locator("#item-detail .collab")
            card2.locator(".member", has_text="solo").wait_for()
            assert card2.locator(".member").count() == 3, "mini team: lead, solo, reviewer only"
            t2 = card2.inner_text()
            assert "所审版本已通过" in t2 and "设计重置记录" not in t2 and "咨询记录" not in t2
            snap(page, "collab-issue2-desktop.png")
            with page.expect_response("**/api/actions") as act:
                page.get_by_role("button", name="批准候选").click()
            assert act.value.ok, act.value.text()
            page.locator(".item", has_text="已关闭").first.wait_for()
            eventually("merged solo.txt", lambda: (repo / "solo.txt").read_text() == "solo-content\n", 15)

            # ---- failure paths, simulated only by intercepting the GET ----
            collab = lambda i: url + f"/api/logs/collaboration?project=collab&issue={i}"
            real2 = api.get(collab(issue2)).json()

            def wrong_issue(route):
                route.fulfill(json=dict(real2, issue=issue1))  # response not of this issue

            page.route(f"**/api/logs/collaboration*issue={issue2}*", wrong_issue)
            page.locator(".item", has_text=TITLE_MINI).click()
            card2.locator(".collab-bar", has_text="与工单不符").wait_for()
            assert card2.locator(".member").count() == 0, "a wrong-issue response shows no data"
            page.unroute(f"**/api/logs/collaboration*issue={issue2}*")
            card2.get_by_role("button", name="立即重试").click()
            card2.locator(".member", has_text="solo").wait_for()

            def failing(route):
                route.abort()

            page.route(f"**/api/logs/collaboration*issue={issue1}*", failing)
            page.locator(".item", has_text=TITLE_MAIN).click()
            card.locator(".collab-bar", has_text="读取协作与审查记录失败").wait_for()
            assert card.locator(".member").count() == 0, "a failed read must clear old data"
            page.unroute(f"**/api/logs/collaboration*issue={issue1}*")
            card.get_by_role("button", name="立即重试").click()
            card.locator(".member", has_text="重试实现").first.wait_for()

            # delayed switch: hold issue 2's response, switch to issue 1, then
            # let the late reply land — it must never render into the other card
            held = []
            pattern2 = f"**/api/logs/collaboration*issue={issue2}*"
            page.route(pattern2, lambda route: held.append(route))
            try:
                page.locator(".item", has_text=TITLE_MINI).click()
                card2.locator(".collab-bar", has_text="正在读取").wait_for()
                page.locator(".item", has_text=TITLE_MAIN).click()
                card.locator(".member", has_text="重试实现").first.wait_for()
                held.pop().fulfill(json=real2)     # the late response lands now
                time.sleep(1)
                assert card.locator(".member", has_text="solo").count() == 0, \
                    "the stale delayed response must never render for the other issue"
                assert "更新于" in card.locator(".collab-bar").inner_text(), \
                    "the stale response must not clear or overwrite the good state"
            finally:
                while held:
                    try:
                        held.pop().abort()
                    except Exception:
                        pass
                page.unroute(pattern2)

            def with_history_gap(route):
                route.fulfill(json=dict(route.fetch().json(), unattributed=2))

            pattern1 = f"**/api/logs/collaboration*issue={issue1}*"
            page.route(pattern1, with_history_gap)
            page.click("#items-refresh")
            page.locator(".item", has_text=TITLE_MAIN).click()
            card.locator(".collab-body", has_text="另有 2 条早期记录无法归属").wait_for()
            page.unroute(pattern1)
            page.click("#items-refresh")
            page.locator(".item", has_text=TITLE_MAIN).click()
            card.locator(".member", has_text="重试实现").first.wait_for()
            assert "另有 2 条早期记录" not in card.inner_text()

            # The replacement reviewer's real input carried the released
            # finding and the recheck's basis — the trail it judged, never a
            # hidden history; the Lead saw the open reset before organizing
            # the specialist pass.
            r4in = (gc / "r4.in-1.md").read_text()
            assert "F1" in r4in and "re-ran the retry test" in r4in
            lead5 = (gc / "lead.in-5.md").read_text()
            assert "F1" in lead5 and "Design reset" in lead5

            browser.close()
        print("OK collaboration view matches the formal records of real team runs")
        print("OK specialist re-invited on the reworked candidate; release resolved mid-run ≠ delivery")
        print("OK multi-reviewer reset, consult/specialist/delivery kinds, withdrawal, adoption")
        print("OK kind-labeled member cards, run markers, artifact download, expand persistence, mini-team")
        print("OK failure paths: history gap, wrong issue, failed retry, delayed switch; no private leak")
        if shots is not None:
            print("OK screenshots in", shots)
    finally:
        # A failed run still frees the paced reply, so the bounded member
        # wait never drags past its model timeout while processes wind down.
        if pace_release is not None:
            try:
                pace_release.touch()
            except OSError:
                pass
        for proc in (runner, server):
            if proc and proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait(timeout=10)
        shutil.rmtree(root, ignore_errors=True)


if __name__ == "__main__":
    bins = Path(sys.argv[1] if len(sys.argv) > 1 else "dist").resolve()
    shots = Path(os.environ["CV_COLLAB_SHOTS"]) if os.environ.get("CV_COLLAB_SHOTS") else None
    try:
        main(bins, shots)
    except (Boundary, AssertionError) as exc:
        print(f"FAILED: {exc}", file=sys.stderr)
        raise
