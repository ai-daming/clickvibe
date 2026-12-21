#!/usr/bin/env python3
"""隔离验证 scripts/release-gc.py：假安装根、假运行映像、假探针与假 /proc。

不触真实安装、网络、systemd 与其他工单；一切写入都在 tempfile 临时目录。
口径（#598 本轮）：回收必须先原子写记录再改名删除，不按名称扫描 .trash-*；
marker 严格核对且按 success_at 事件时间排序；运行来源按角色匹配最新已验证
发布（保留混合来源）；预检现场须归属文件 + firstseen 24h + 持锁删除；
preflight-done 须持锁且归档真实外部证据文件；占用（cwd/fd）保护；文件删除
失败用 unittest.mock 模拟，不用 chmod 模拟 root；restore 仅隔离验证。
"""
import datetime
import fcntl
import hashlib
import importlib.util
import json
import os
import shutil
import stat
import subprocess
import sys
import tempfile
import textwrap
import time
import unittest
from pathlib import Path
from unittest import mock

HERE = Path(__file__).resolve().parent
SCRIPT = HERE / "release-gc.py"

REV_A = "a" * 40
REV_B = "b" * 40
REV_C = "c" * 40
REV_D = "d" * 40
REV_E = "e" * 40
ROLES = ("server", "runner", "intake")
HOUR = 3600.0


def load():
    spec = importlib.util.spec_from_file_location("release_gc_" + str(os.getpid()), SCRIPT)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


mod = load()


def sha_bytes(data):
    return hashlib.sha256(data).hexdigest()


def sha_file(path):
    return hashlib.sha256(Path(path).read_bytes()).hexdigest()


def _adapt(value, old, new):
    """（从 release-gc.py 移入）恢复时的历史安装根路径改写。"""
    if isinstance(value, str):
        return value.replace(old, new)
    if isinstance(value, list):
        return [_adapt(v, old, new) for v in value]
    if isinstance(value, dict):
        return {k: _adapt(v, old, new) for k, v in value.items()}
    return value


def restore(root, target, unit_dir=None, dry_run=False):
    """从保留的成功版本恢复程序、配置与 unit（历史路径适配当前安装根）。

    单版按单版目录恢复；混合版本按 marker 记录的实际启用组合逐项恢复
    （每个角色程序取自其记录的实际来源 stage）。仅在本测试文件中验证保留
    包可恢复性；生产脚本不提供 restore，生产回退按 docs/release-gc.md 逐项
    手工执行。永不触碰 etc/clickvibe-proxy.yaml、state/ 与业务状态。
    """
    root = Path(root)
    if "/" in target or target in (".", "..") or target.startswith("."):
        return 2, f"refuse invalid release name: {target!r}"
    if (root / "switch.lock").exists() and mod.lock_state(root / "switch.lock"):
        return 3, "switch.lock is actively held; refuse to restore"
    stage = root / "releases" / target
    if stage.is_symlink() or not stage.is_dir():
        return 2, f"release directory not found: {target}"
    marker = mod.read_marker(stage)
    if marker is None or not mod.marker_matches_files(stage, None, marker):
        return 2, "release has no valid success marker; refuse"
    combo = (marker.get("pair") or {}).get("roles") or {}
    if not isinstance(combo, dict):
        return 2, "marker records a corrupt role combo; refuse"
    for role, src in combo.items():
        if not (isinstance(src, str)
                and re.fullmatch(r"[A-Za-z0-9._-]+", src)):
            return 2, f"marker records an invalid source stage for {role}: refuse"
    old_root = marker["root"]
    new_root = str(root)
    notes = []
    programs = sorted(marker["bin"])
    if dry_run:
        notes.append(f"dry-run: would copy {len(programs)} programs to bin/, "
                     f"adapt snapshot configs and units from {old_root} to {new_root}")
        notes.append("then run: systemctl --user daemon-reload")
        return 0, "; ".join(notes)
    try:
        for name in programs:
            role = name[len("clickvibe-"):]
            src = combo.get(role, target)
            shutil.copyfile(root / "releases" / src / name, root / "bin" / name)
        snap_etc = stage / "snapshot" / "etc"
        if snap_etc.is_dir():
            for entry in sorted(snap_etc.iterdir()):
                if entry.name in mod.EXCLUDE_ETC or entry.is_symlink() or not entry.is_file():
                    continue
                dest = root / "etc" / entry.name
                if entry.suffix == ".json":
                    data = json.loads(entry.read_text())
                    mod.atomic_write_json(dest, _adapt(data, old_root, new_root))
                else:
                    dest.write_text(entry.read_text().replace(old_root, new_root))
        snap_units = stage / "snapshot" / "units"
        if unit_dir is not None and snap_units.is_dir():
            Path(unit_dir).mkdir(parents=True, exist_ok=True)
            for unit in sorted(snap_units.glob("*")):
                if unit.is_symlink() or not unit.is_file():
                    continue
                (Path(unit_dir) / unit.name).write_text(
                    unit.read_text().replace(old_root, new_root))
    except (OSError, ValueError) as exc:
        return 4, mod.bounded(exc)
    notes.append(f"restored {len(programs)} programs, configs and units; "
                 f"paths adapted {old_root} -> {new_root}")
    notes.append("next: systemctl --user daemon-reload")
    return 0, "; ".join(notes)


def binimg(revision, role):
    """每个版本一对独立的假映像：运行映像按内容唯一归属到发布目录。"""
    return f"{role}-image-{revision}".encode()


def flaky_rmtree(path, *args, **kwargs):
    """模拟 rmtree 删掉一个文件后失败（跨 macOS/Linux，不用 chmod 模拟）。"""
    p = Path(path)
    removed = 0
    for child in sorted(p.rglob("*")):
        if child.is_file() and not child.is_symlink():
            child.unlink()
            removed += 1
            if removed == 1:
                raise OSError("simulated partial delete failure")
    raise OSError("simulated delete failure")


class GCEnv:
    """一个隔离的假安装根。"""

    def __init__(self, base):
        self.base = Path(base)
        self.root = self.base / "home" / ".local" / "clickvibe"
        (self.root / "bin").mkdir(parents=True)
        (self.root / "etc").mkdir()
        (self.root / "releases").mkdir()
        (self.root / "preflight").mkdir()
        (self.root / "state" / "proxy").mkdir(parents=True)
        (self.root / "state" / "proxy" / "proxy-state").write_text("proxy-state-must-survive")
        (self.root / "state" / "business").mkdir()
        (self.root / "state" / "business" / "ledger").write_text("business-state-must-survive")
        (self.root / "etc" / "clickvibe-proxy.yaml").write_text("proxy-config-must-survive")
        self.set_config("server.json", {"data_dir": str(self.root / "state"), "projects": []})
        self.set_config("runner.json", {"runtime": str(self.root / "runtime")})
        self.unit_dir = self.base / "home" / ".config" / "systemd" / "user"
        self.proc = self.base / "proc"     # 假 procfs，供占用/映像测试构造
        self._seq = 0

    # --- 布局构造 ---
    def set_config(self, name, obj):
        (self.root / "etc" / name).write_text(json.dumps(obj))

    def config(self, name):
        return json.loads((self.root / "etc" / name).read_text())

    def stage(self, name, revision=REV_A, intake_image=None, roles=ROLES):
        stage = self.root / "releases" / name
        stage.mkdir()
        files = {f"clickvibe-{role}": binimg(revision, role) for role in roles}
        if intake_image is not None:
            files["clickvibe-intake"] = intake_image
        files["REVISION"] = revision.encode()
        files["CONSOLE"] = f"<html>console-{revision}</html>".encode()
        for fname, data in files.items():
            (stage / fname).write_bytes(data)
        lines = [f"{sha_bytes(v)}  {k}" for k, v in files.items()]
        (stage / "SHA256SUMS").write_text("\n".join(lines) + "\n")
        return stage

    def deploy(self, stage, roles=ROLES):
        for role in roles:
            shutil.copyfile(stage / ("clickvibe-" + role), self.root / "bin" / ("clickvibe-" + role))

    def verify(self, stage, roles=ROLES, unit_dir=True):
        """标记成功版本并写入单调递增的 success_at 事件时间（不依赖 mtime）。"""
        marker = mod.mark_verified(stage, self.root,
                                   unit_dir=self.unit_dir if unit_dir else None)
        self._seq += 1
        self.set_success(stage, self._seq)
        return marker

    def set_success(self, stage, seq):
        base = (datetime.datetime.now(datetime.timezone.utc)
                - datetime.timedelta(days=100)).timestamp()
        ts = datetime.datetime.fromtimestamp(base + seq * HOUR,
                                             datetime.timezone.utc).strftime(mod.TS_FMT)
        data = json.loads((stage / mod.MARK).read_text())
        data["success_at"] = ts
        (stage / mod.MARK).write_text(json.dumps(data))

    def release(self, name, *, revision=REV_A, roles=ROLES, intake_image=None):
        stage = self.stage(name, revision=revision, intake_image=intake_image)
        self.deploy(stage, roles)
        self.verify(stage, roles=roles)
        return stage

    def runner_only(self, name, revision=REV_D):
        """独立 runner 次清单候选：只有 clickvibe-runner + REVISION。"""
        stage = self.root / "releases" / name
        stage.mkdir()
        files = {"clickvibe-runner": binimg(revision, "runner"),
                 "REVISION": revision.encode()}
        for fname, data in files.items():
            (stage / fname).write_bytes(data)
        (stage / "SHA256SUMS").write_text(
            "\n".join(f"{sha_bytes(v)}  {k}" for k, v in files.items()) + "\n")
        return stage

    def unit(self, role, target_dir):
        self.unit_dir.mkdir(parents=True, exist_ok=True)
        (self.unit_dir / f"clickvibe-standalone-{role}.service").write_text(
            "[Service]\n"
            f"ExecStart={target_dir}/clickvibe-{role} -config {self.root}/etc/runner.json\n"
            f"WorkingDirectory={self.root}\n")

    def set_age(self, rel, hours):
        t = time.time() - hours * HOUR
        os.utime(self.root / rel, (t, t))

    def preflight(self, name, files=None):
        """未归属的普通目录：无人持锁也不可删。"""
        scene = self.root / "preflight" / name
        scene.mkdir()
        for fname, data in (files or {"scene.txt": b"temp"}).items():
            (scene / fname).write_bytes(data)
        return scene

    def managed(self, name, *, complete=False, firstseen_hours=None):
        """受管预检现场：归属文件 + .lock；可带 .complete / firstseen。"""
        scene = self.preflight(name)
        mod.atomic_write_json(scene / mod.OWNER, {
            "root": str(self.root), "scene": name,
            "created_at": mod.utc_now()})
        (scene / ".lock").write_bytes(b"")
        if complete:
            # 模拟 preflight-done 写入的合法 .complete：JSON + 已归档证据目录。
            evdir = self.root / "preflight" / f".evidence-{name}-archived"
            evdir.mkdir(exist_ok=True)
            (evdir / "evidence.txt").write_text("archived evidence")
            mod.atomic_write_json(scene / mod.COMPLETE,
                                  {"at": mod.utc_now(), "evidence": "preflight completed",
                                   "evidence_dir": evdir.name})
        if firstseen_hours is not None:
            ts = (datetime.datetime.now(datetime.timezone.utc)
                  - datetime.timedelta(hours=firstseen_hours)).strftime(mod.TS_FMT)
            mod.atomic_write_json(scene / mod.FIRSTSEEN, {"at": ts})
        return scene

    def probe(self, fail=False, mode="ok"):
        """隔离假探针：按真实 CLI 参数解析 --verify/--manifest/--runner-stage，
        输出与部署技能 standalone.py 同构的两行 JSON（inventory + verify 结果）；
        mode 注入损坏场景；fail 标记使命令退出 1。"""
        script = self.base / "probe.py"
        flag = self.base / "probe-fail"
        if fail:
            flag.write_text("")
        log = self.base / "probe-argv.json"
        if mode == "ok":
            body = textwrap.dedent(f"""
                import json, sys
                from pathlib import Path
                args = sys.argv[1:]
                def val(flag):
                    return args[args.index(flag) + 1] if flag in args else None
                out = {{"revision": Path(val("--verify")).joinpath("REVISION").read_text().strip(),
                        "console": "matched"}}
                rs = val("--runner-stage")
                if rs:
                    out["runner_revision"] = Path(rs).joinpath("REVISION").read_text().strip()
                Path({str(log)!r}).write_text(json.dumps(args))
                print(json.dumps({{"services": {{}}}}))
                print(json.dumps(out))
                sys.exit(1 if Path({str(flag)!r}).exists() else 0)
            """).strip()
        elif mode == "bad-revision":
            body = 'print(json.dumps({"revision": "wrong", "console": "matched"}))'
        elif mode == "no-runner-revision":
            body = 'print(json.dumps({"revision": "x", "console": "matched"}))'
        elif mode == "garbage":
            body = 'print("not-json")'
        else:
            raise ValueError(mode)
        script.write_text("#!/usr/bin/env python3\n" + body + "\n")
        script.chmod(0o755)
        return script

    def probe_argv(self):
        return json.loads((self.base / "probe-argv.json").read_text())

    # --- 计划辅助 ---
    def plan(self, *, keep=3, protect=(), running=(), unit_dir=True):
        return mod.build_plan(self.root, keep=keep, protect=protect, running=running,
                              unit_dir=self.unit_dir if unit_dir else None,
                              proc_root=str(self.proc))

    def action(self, plan, kind, name):
        return plan.item(kind, name).action

    def apply(self, plan):
        return mod.apply_plan(self.root, plan)

    def running(self, *rels_and_roles):
        """构造运行映像 provider：[(程序名, 摘要), ...]。"""
        images = []
        for i in range(0, len(rels_and_roles), 2):
            rel, role = rels_and_roles[i], rels_and_roles[i + 1]
            images.append(("clickvibe-" + role,
                           sha_file(self.root / "releases" / rel / ("clickvibe-" + role))))
        return lambda: list(images)

    def report(self):
        return json.loads((self.root / "state" / "storage" / "deploy.json").read_text())


class ReleaseGCTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.env = GCEnv(Path(self.tmp.name))

    def tearDown(self):
        self.tmp.cleanup()

    # --- 1. 成功流程：保留并集 = 在用 ∪ 最近 3 个成功版本（按 success_at）---
    def test_keeps_union_of_in_use_and_three_newest(self):
        env = self.env
        env.release("v1", revision=REV_A)
        env.release("v2", revision=REV_B)
        env.release("v3", revision=REV_C)
        env.release("v4", revision=REV_D)
        env.release("v5", revision=REV_E)
        env.deploy(env.root / "releases" / "v5", ("server",))
        plan = env.plan()
        self.assertIsNone(plan.aborted)
        for name in ("v3", "v4", "v5"):
            self.assertEqual(env.action(plan, "release", name), "keep", name)
        self.assertEqual(env.action(plan, "release", "v1"), "reclaim")
        self.assertEqual(env.action(plan, "release", "v2"), "reclaim")
        result = env.apply(plan)
        self.assertEqual(result.failed, [])
        for name in ("v1", "v2"):
            self.assertFalse((env.root / "releases" / name).exists(), name)
        for name, rev in (("v3", REV_C), ("v4", REV_D), ("v5", REV_E)):
            for role in ROLES:
                self.assertEqual(sha_file(env.root / "releases" / name / ("clickvibe-" + role)),
                                 sha_bytes(binimg(rev, role)), (name, role))
        self.assertFalse(any(p.name.startswith(".gc-purge-")
                             for p in (env.root / "releases").iterdir()),
                         "删除后不得残留清理目标")

    def test_in_use_protected_even_beyond_keep(self):
        env = self.env
        env.release("old-main", revision=REV_A)
        env.release("new-runner", revision=REV_B)
        env.deploy(env.root / "releases" / "old-main", ("server",))
        env.deploy(env.root / "releases" / "new-runner", ("runner",))
        plan = env.plan(keep=1)
        self.assertEqual(env.action(plan, "release", "old-main"), "keep")
        self.assertIn("bin", plan.item("release", "old-main").reason)
        self.assertEqual(env.action(plan, "release", "new-runner"), "keep")

    def test_mixed_roles_match_their_newest_verified_source(self):
        """运行来源按角色匹配最新已验证发布：Intake 多版本内容相同时只保留
        最新来源，旧版本不被永久钉住；旧 Team 独有映像的来源保留。"""
        env = self.env
        shared_intake = b"intake-shared-image"
        env.release("v1", revision=REV_A)                       # 旧 Team：独有映像
        for name, rev in (("v2", REV_B), ("v3", REV_C), ("v4", REV_D)):
            env.release(name, revision=rev, intake_image=shared_intake)
        # 实际部署：server 来自 v3（混合来源），runner 来自 v4。
        env.deploy(env.root / "releases" / "v3", ("server",))
        env.deploy(env.root / "releases" / "v4", ("runner",))
        plan = env.plan(keep=1, running=env.running("v1", "intake"))
        self.assertIsNone(plan.aborted)
        self.assertEqual(env.action(plan, "release", "v3"), "keep",
                         "server 混合来源必须保留")
        self.assertEqual(env.action(plan, "release", "v4"), "keep",
                         "runner 来源必须保留")
        self.assertEqual(env.action(plan, "release", "v1"), "keep",
                         "旧 Team 运行映像来源必须保留")
        self.assertEqual(env.action(plan, "release", "v2"), "reclaim",
                         "Intake 内容相同不得阻断回收")

    def test_unit_reference_protects_beyond_keep(self):
        env = self.env
        target = env.release("v-ref", revision=REV_A)
        env.release("v-cur", revision=REV_B)
        env.deploy(env.root / "releases" / "v-cur", ("server", "runner"))
        env.unit("runner", target)
        plan = env.plan(keep=1)
        self.assertEqual(env.action(plan, "release", "v-ref"), "keep")
        self.assertIn("unit", plan.item("release", "v-ref").reason)

    def test_snapshot_unit_reference_protects_older_release(self):
        env = self.env
        old = env.release("v-ancient", revision=REV_A)
        kept = env.release("v-kept", revision=REV_B)
        env.release("v-cur", revision=REV_C)
        env.deploy(env.root / "releases" / "v-cur", ("server", "runner"))
        kept.joinpath("snapshot", "units").mkdir(parents=True, exist_ok=True)
        (kept / "snapshot" / "units" / "clickvibe-standalone-server.service").write_text(
            f"ExecStart={old}/clickvibe-server\n")
        plan = env.plan(keep=1)
        self.assertEqual(env.action(plan, "release", "v-ancient"), "keep")
        self.assertIn("unit", plan.item("release", "v-ancient").reason)

    def test_protect_flag_pins_a_release(self):
        env = self.env
        env.release("v-pin", revision=REV_A)
        env.release("v-cur", revision=REV_B)
        env.deploy(env.root / "releases" / "v-cur", ("server", "runner"))
        plan = env.plan(keep=1, protect=("v-pin",))
        self.assertEqual(env.action(plan, "release", "v-pin"), "keep")
        self.assertIn("protected", plan.item("release", "v-pin").reason)
        with self.assertRaises(ValueError):
            env.plan(protect=("no-such-dir",))

    # --- 2. dry run 与幂等 ---
    def test_dry_run_writes_nothing(self):
        env = self.env
        env.release("v1", revision=REV_A)
        env.release("v2", revision=REV_B)
        env.release("v3", revision=REV_C)
        env.release("v4", revision=REV_D)
        env.deploy(env.root / "releases" / "v4", ("server",))
        scene = env.managed("pf-dry")
        plan = env.plan()
        self.assertEqual(env.action(plan, "release", "v1"), "reclaim")
        before = sorted(p.name for p in (env.root / "releases").iterdir())
        mod.render_report(plan, dry_run=True)
        rc = mod.gc(env.root, dry_run=True, running=env.running(),
                    unit_dir=env.unit_dir, keep=1)
        self.assertEqual(rc, 0)
        self.assertEqual(before, sorted(p.name for p in (env.root / "releases").iterdir()))
        self.assertFalse((env.root / "releases" / mod.JOURNAL).exists())
        self.assertFalse((env.root / "state" / "storage" / "deploy.json").exists())
        self.assertFalse((env.root / "switch.lock").exists())
        # 计划之后新出现的受管中断现场：dry run 不得写入 firstseen。
        scene2 = env.managed("pf-dry2")
        rc = mod.gc(env.root, dry_run=True, running=env.running(),
                    unit_dir=env.unit_dir, keep=1)
        self.assertEqual(rc, 0)
        self.assertFalse((scene2 / mod.FIRSTSEEN).exists(),
                         "dry run 不得写入 firstseen")
        self.assertTrue((scene2 / ".lock").exists())

    def test_gc_is_idempotent(self):
        env = self.env
        env.release("v1", revision=REV_A)
        env.release("v2", revision=REV_B)
        env.release("v3", revision=REV_C)
        env.release("v4", revision=REV_D)
        env.deploy(env.root / "releases" / "v4", ("server",))
        first = env.apply(env.plan())
        self.assertEqual(first.reclaimed, ["releases/v1"])
        self.assertEqual(first.failed, [])
        second = env.apply(env.plan())
        self.assertEqual(second.reclaimed, [])
        self.assertEqual(second.failed, [])
        marker = json.loads((env.root / "releases" / "v2" / ".verified.json").read_text())
        self.assertTrue(marker["success_at"])

    def test_repeated_verify_does_not_recount_success_time(self):
        env = self.env
        stage = env.release("v1", revision=REV_A)
        before = json.loads((stage / mod.MARK).read_text())
        for _ in range(3):
            mod.mark_verified(stage, env.root, unit_dir=env.unit_dir)
        after = json.loads((stage / mod.MARK).read_text())
        self.assertEqual(before["success_at"], after["success_at"],
                         "幂等重跑不得重置成功时间")

    # --- 3. 未标记 / 严格核对失败：保留且不占名额 ---
    def test_unmarked_stages_always_kept_and_never_ranked(self):
        env = self.env
        for name, rev in (("v1", REV_A), ("v2", REV_B), ("v3", REV_C),
                          ("v4", REV_D), ("v5", REV_E)):
            env.release(name, revision=rev)
        env.deploy(env.root / "releases" / "v5", ("server",))
        abandoned = env.stage("dev-abandoned", revision=REV_C)
        runner_cfg = env.stage("runner-config-x", revision=REV_D)
        env.set_age("releases/dev-abandoned", 48)
        env.set_age("releases/runner-config-x", 48)
        current_source = env.stage("dev-current-source", revision=REV_E)
        env.deploy(current_source, ("intake",))
        env.set_age("releases/dev-current-source", 48)
        plan = env.plan()
        for name in ("dev-abandoned", "runner-config-x", "dev-current-source"):
            self.assertEqual(env.action(plan, "release", name), "keep", name)
            self.assertNotIn("reclaim", plan.item("release", name).reason)
        self.assertEqual(env.action(plan, "release", "v1"), "reclaim")
        env.apply(plan)
        for name in ("dev-abandoned", "runner-config-x", "dev-current-source"):
            self.assertTrue((env.root / "releases" / name).exists(), name)

    def test_strict_marker_checks_keep_and_do_not_consume_slot(self):
        env = self.env
        env.release("v1", revision=REV_A)
        env.release("v2", revision=REV_B)
        bad = env.release("v3", revision=REV_C)
        env.release("v4", revision=REV_D)
        env.deploy(env.root / "releases" / "v4", ("server",))
        # 损坏一：清单资产被重写，与 marker 不符。
        (bad / "REVISION").write_text("rewritten")
        # 损坏二：成功时间不明。
        v1 = env.root / "releases" / "v1" / mod.MARK
        data = json.loads(v1.read_text())
        data["success_at"] = "not-a-timestamp"
        v1.write_text(json.dumps(data))
        plan = env.plan(keep=1)
        for name in ("v1", "v3"):
            self.assertEqual(env.action(plan, "release", name), "keep", name)
            self.assertIn("kept conservatively", plan.item("release", name).reason)
        self.assertEqual(env.action(plan, "release", "v2"), "reclaim",
                         "损坏发布不得挤占名额")
        env.apply(plan)
        self.assertTrue((env.root / "releases" / "v1").exists())
        self.assertTrue((env.root / "releases" / "v3").exists())
        self.assertFalse((env.root / "releases" / "v2").exists())

    def test_corrupt_or_missing_manifest_is_kept(self):
        env = self.env
        env.release("v-cur", revision=REV_B)
        env.deploy(env.root / "releases" / "v-cur", ("server",))
        missing = env.stage("dev-no-manifest", revision=REV_A)
        (missing / "SHA256SUMS").unlink()
        bad = env.stage("dev-bad-manifest", revision=REV_C)
        (bad / "SHA256SUMS").write_text("deadbeef  clickvibe-server\n")
        norev = env.stage("dev-no-revision", revision=REV_D)
        (norev / "REVISION").unlink()
        plan = env.plan(keep=1)
        for name in ("dev-no-manifest", "dev-bad-manifest", "dev-no-revision"):
            self.assertEqual(env.action(plan, "release", name), "keep", name)
        env.apply(plan)
        for name in ("dev-no-manifest", "dev-bad-manifest", "dev-no-revision"):
            self.assertTrue((env.root / "releases" / name).exists(), name)

    def test_unknown_content_is_kept_and_not_ranked(self):
        env = self.env
        env.release("v1", revision=REV_A)
        env.release("v2", revision=REV_B)
        (env.root / "releases" / "v2" / "ROLLBACK-NOTE.txt").write_text("human note")
        env.release("v3", revision=REV_C)
        env.release("v4", revision=REV_D)
        env.release("v5", revision=REV_E)
        env.deploy(env.root / "releases" / "v5", ("server",))
        plan = env.plan()
        self.assertEqual(env.action(plan, "release", "v2"), "keep")
        self.assertEqual(env.action(plan, "release", "v1"), "reclaim",
                         "unknown-content dir must not consume a keep slot")
        self.assertEqual(env.action(plan, "release", "v3"), "keep")
        self.assertEqual(env.action(plan, "release", "v4"), "keep")

    def test_marker_unreadable_is_kept(self):
        env = self.env
        env.release("v-bad", revision=REV_A)
        (env.root / "releases" / "v-bad" / ".verified.json").write_text("{oops")
        env.release("v-cur", revision=REV_B)
        env.deploy(env.root / "releases" / "v-cur", ("server",))
        plan = env.plan(keep=1)
        self.assertEqual(env.action(plan, "release", "v-bad"), "keep")

    def test_unrecognized_current_binary_aborts_reclaim(self):
        env = self.env
        env.release("v1", revision=REV_A)
        env.release("v2", revision=REV_B)
        env.deploy(env.root / "releases" / "v2", ("server",))
        (env.root / "bin" / "clickvibe-runner").write_bytes(b"alien-image")
        plan = env.plan(keep=1)
        self.assertIn("unrecognized", plan.aborted)
        env.apply(plan)
        self.assertTrue((env.root / "releases" / "v1").exists())
        self.assertTrue((env.root / "releases" / "v2").exists())

    def test_unknown_running_state_aborts_reclaim(self):
        env = self.env
        env.release("v1", revision=REV_A)
        env.release("v2", revision=REV_B)
        env.deploy(env.root / "releases" / "v2", ("server",))
        plan = env.plan(keep=1, running=None)
        self.assertIn("running", plan.aborted)
        for it in plan.items:
            self.assertEqual(it.action, "keep", it.name)
        env.apply(plan)
        self.assertTrue((env.root / "releases" / "v1").exists())

    # --- 4. /proc：识别 (deleted)，读取失败不静默忽略，cwd/fd 占用保留 ---
    def test_proc_images_parses_linux_procfs_including_deleted(self):
        env = self.env
        proc = env.proc
        proc.mkdir(parents=True)
        for pid in ("11", "22", "33", "44"):
            (proc / pid).mkdir()
        live = env.root / "bin" / "clickvibe-server"
        live.write_bytes(b"server-image")
        os.symlink(live, proc / "11" / "exe")
        deleted = env.root / "bin" / "clickvibe-runner (deleted)"
        deleted.write_bytes(b"runner-image-old")
        os.symlink(deleted, proc / "22" / "exe")
        os.symlink(env.base / "other", proc / "33" / "exe")
        images = dict(mod.proc_images(env.root, str(proc)))
        self.assertEqual(images.get("clickvibe-server"), sha_file(live))
        self.assertEqual(images.get("clickvibe-runner"), sha_file(deleted))
        self.assertNotIn("other", images)
        # 本根内可识别的 clickvibe 进程映像读取失败：不静默忽略，返回 None。
        dangling = proc / "44" / "exe"
        os.symlink(env.root / "bin" / "clickvibe-intake", dangling)   # 根内但目标不存在
        self.assertIsNone(mod.proc_images(env.root, str(proc)),
                          "本安装 clickvibe 映像读取失败必须保守中止")
        # exe 链接读不到但 comm 表明非 clickvibe：跳过。
        os.unlink(dangling)
        (proc / "44" / "comm").write_text("bash\n")
        self.assertEqual(dict(mod.proc_images(env.root, str(proc))).get("clickvibe-runner"),
                         sha_file(deleted))
        # exe 链接读不到且 comm 表明是 clickvibe：无法确定归属，保守中止。
        (proc / "55").mkdir()
        (proc / "55" / "comm").write_text("clickvibe-server\n")
        self.assertIsNone(mod.proc_images(env.root, str(proc)))
        self.assertIsNone(mod.proc_images(env.root, str(env.base / "no-proc")))

    def test_proc_images_scoped_to_root_across_installs(self):
        """同一用户另一套同名安装的进程不得被归属到本安装；本根内带
        " (deleted)" 的旧 Runner 映像仍识别并保留其发布。"""
        env = self.env
        foreign = env.base / "other-home" / ".local" / "clickvibe"
        (foreign / "bin").mkdir(parents=True)
        (foreign / "bin" / "clickvibe-server").write_bytes(b"foreign-server")
        old = env.release("v-old", revision=REV_A)
        env.release("v-cur", revision=REV_B)
        env.deploy(env.root / "releases" / "v-cur", ("server",))
        proc = env.proc
        proc.mkdir(parents=True)
        (proc / "70").mkdir()   # 根外另一套安装的 server：同名但必须跳过
        os.symlink(foreign / "bin" / "clickvibe-server", proc / "70" / "exe")
        # 本根内含 " (deleted)" 的旧 Runner（模拟热升级存活的旧 Team）。
        deleted = env.root / "bin" / "clickvibe-runner (deleted)"
        deleted.write_bytes((old / "clickvibe-runner").read_bytes())
        (proc / "71").mkdir()
        os.symlink(deleted, proc / "71" / "exe")
        images = mod.proc_images(env.root, str(proc))
        self.assertEqual(sorted(images), [("clickvibe-runner", sha_file(deleted))],
                         "只识别本安装根内的映像")
        plan = env.plan(keep=1, running=lambda: list(images))
        self.assertIsNone(plan.aborted, "根外同名安装不得触发保守中止")
        self.assertEqual(env.action(plan, "release", "v-old"), "keep",
                         "本根 deleted 旧 Runner 映像必须保留其发布")
        self.assertEqual(env.action(plan, "release", "v-cur"), "keep")

    def test_occupied_cwd_or_fd_directory_is_kept(self):
        env = self.env
        env.release("v-old", revision=REV_A)
        kept = env.release("v2", revision=REV_B)
        env.deploy(env.root / "releases" / "v2")
        proc = env.proc
        proc.mkdir(parents=True)
        (proc / "77").mkdir(parents=True)
        os.symlink(env.root / "releases" / "v-old", proc / "77" / "cwd")
        (proc / "77" / "fd").mkdir()
        os.symlink(kept, proc / "77" / "fd" / "3")
        plan = env.plan(keep=1)
        self.assertEqual(env.action(plan, "release", "v-old"), "keep",
                         "活动 cwd 占用的目录必须保留")
        self.assertIn("occupied", plan.item("release", "v-old").reason)
        env.apply(plan)
        self.assertTrue((env.root / "releases" / "v-old").exists())
        self.assertTrue((env.root / "releases" / "v2").exists(),
                        "fd 占用同样保护")

    def test_symlinked_parent_directory_aborts_reclaim(self):
        env = self.env
        env.release("v1", revision=REV_A)
        env.release("v2", revision=REV_B)
        env.deploy(env.root / "releases" / "v2")
        outside = env.base / "outside-releases"
        outside.mkdir()
        keep_dir = env.root / "releases"
        for child in list(keep_dir.iterdir()):
            shutil.move(str(child), str(outside / child.name))
        keep_dir.rmdir()
        os.symlink(outside, keep_dir)
        try:
            plan = env.plan(keep=1)
            self.assertIn("symlink", plan.aborted)
            env.apply(plan)
            self.assertTrue((outside / "v1").exists())
        finally:
            keep_dir.unlink()
            keep_dir.mkdir()
            for child in list(outside.iterdir()):
                shutil.move(str(child), str(keep_dir / child.name))

    # --- 5. 清理记录：原子记录 → 同父改名 → 删除；中断续收；未知目录保留 ---
    def test_reclaim_writes_record_then_renames_and_deletes(self):
        env = self.env
        env.release("v-old", revision=REV_A)
        env.release("v-cur", revision=REV_B)
        env.deploy(env.root / "releases" / "v-cur", ("server",))
        plan = env.plan(keep=1)
        self.assertEqual(env.action(plan, "release", "v-old"), "reclaim")
        result = env.apply(plan)
        self.assertEqual(result.reclaimed, ["releases/v-old"])
        self.assertEqual(result.failed, [])
        self.assertFalse((env.root / "releases" / "v-old").exists())
        self.assertFalse(any(p.name.startswith(".gc-purge-")
                             for p in (env.root / "releases").iterdir()))
        entries = json.loads((env.root / "releases" / mod.JOURNAL).read_text())
        self.assertEqual(entries, [], "删除完成后回收记录应收干净")

    def test_interrupted_reclaim_resumes_from_record_only(self):
        env = self.env
        env.release("v-old", revision=REV_A)
        env.release("v-cur", revision=REV_B)
        env.deploy(env.root / "releases" / "v-cur", ("server",))
        plan = env.plan(keep=1)
        with mock.patch("shutil.rmtree", flaky_rmtree):
            result = env.apply(plan)
        self.assertEqual(result.reclaimed, [])
        self.assertEqual(len(result.failed), 1)
        self.assertIn("retry", result.failed[0][2])
        # 现场已改名到唯一随机目标并部分删除，等待续收。
        purges = [p for p in (env.root / "releases").iterdir()
                  if p.name.startswith(".gc-purge-")]
        self.assertEqual(len(purges), 1)
        entries = json.loads((env.root / "releases" / mod.JOURNAL).read_text())
        self.assertEqual(len(entries), 1)
        # 续收：只清记录内身份相符的目标。
        resume = env.apply(env.plan(keep=1))
        self.assertTrue([r for r in resume.reclaimed
                         if r.startswith("releases/.gc-purge-")],
                        "必须续收记录内的清理目标")
        self.assertFalse(purges[0].exists())
        self.assertTrue((env.root / "releases" / "v-cur" / ".verified.json").exists())
        entries = json.loads((env.root / "releases" / mod.JOURNAL).read_text())
        self.assertEqual(entries, [])

    def test_identity_mismatch_record_never_deletes(self):
        env = self.env
        decoy = env.root / "releases" / ".gc-purge-deadbeefdeadbeef"
        decoy.mkdir()
        (decoy / "keepme").write_bytes(b"not mine")
        entries = [{"parent": "releases", "target": ".gc-purge-deadbeefdeadbeef",
                    "dev": -1, "ino": -1}]
        mod.atomic_write_json(env.root / "releases" / mod.JOURNAL, entries)
        result = env.apply(env.plan(keep=1))
        self.assertTrue(decoy.exists(), "身份不符的目录绝不删除")
        self.assertTrue((decoy / "keepme").exists())
        self.assertTrue(any("identity" in exc or "identity" in note
                            for _l, exc, note in result.failed))

    def test_unrecorded_trash_like_dirs_are_never_scanned(self):
        env = self.env
        env.release("v-cur", revision=REV_B)
        env.deploy(env.root / "releases" / "v-cur", ("server",))
        stale = env.root / "releases" / ".trash-something-old"
        stale.mkdir()
        (stale / "x").write_bytes(b"y")
        pf = env.root / "preflight" / ".trash-pf-old"
        pf.mkdir()
        (pf / "y").write_bytes(b"z")
        plan = env.plan(keep=1)
        self.assertEqual(env.action(plan, "release", ".trash-something-old"), "keep",
                         "名称不证明归属：未知目录保留")
        self.assertEqual(env.action(plan, "preflight", ".trash-pf-old"), "keep")
        env.apply(plan)
        self.assertTrue(stale.exists())
        self.assertTrue(pf.exists())

    def test_partial_delete_failure_reports_and_retries_without_chmod(self):
        env = self.env
        env.release("v2", revision=REV_B)
        env.deploy(env.root / "releases" / "v2")
        trash = env.root / "releases" / ".gc-purge-0123456789abcdef"
        (trash / "locked-sub").mkdir(parents=True)
        (trash / "locked-sub" / "f").write_bytes(b"x")
        entries = [{"parent": "releases", "target": ".gc-purge-0123456789abcdef",
                    "dev": trash.stat().st_dev, "ino": trash.stat().st_ino}]
        mod.atomic_write_json(env.root / "releases" / mod.JOURNAL, entries)
        with mock.patch("shutil.rmtree", flaky_rmtree):
            result = env.apply(env.plan(keep=1))
        self.assertEqual(len(result.failed), 1, result.failed)
        self.assertTrue(trash.exists())
        self.assertGreater(result.reclaimable, 0)
        retry = env.apply(env.plan(keep=1))
        self.assertEqual(retry.failed, [])
        self.assertFalse(trash.exists())
        entries = json.loads((env.root / "releases" / mod.JOURNAL).read_text())
        self.assertEqual(entries, [])
        self.assertTrue((env.root / "releases" / "v2" / ".verified.json").exists())

    # --- 6. preflight 规则：归属文件 + firstseen 24h + 独占锁 ---
    def test_preflight_managed_rules(self):
        env = self.env
        done = env.managed("pf-done", complete=True)                       # 受管完成 → 立即清
        interrupted_old = env.managed("pf-interrupted-old", firstseen_hours=25)
        interrupted_fresh = env.managed("pf-interrupted-fresh", firstseen_hours=2)
        env.set_age("preflight/pf-interrupted-fresh", 48)   # mtime 老 ≠ 可删
        firstseen_now = env.managed("pf-firstseen-now")
        env.set_age("preflight/pf-firstseen-now", 240)      # 首次发现才起算 24h
        active = env.managed("pf-active", firstseen_hours=48)
        unmanaged = env.preflight("pf-unmanaged")
        env.set_age("preflight/pf-unmanaged", 240)
        handle = os.open(active / ".lock", os.O_RDONLY)
        try:
            fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
            plan = env.plan(keep=1)
            self.assertEqual(env.action(plan, "preflight", "pf-done"), "reclaim")
            self.assertEqual(env.action(plan, "preflight", "pf-interrupted-old"), "reclaim")
            self.assertEqual(env.action(plan, "preflight", "pf-interrupted-fresh"), "keep")
            self.assertEqual(env.action(plan, "preflight", "pf-active"), "keep")
            self.assertIn("active", plan.item("preflight", "pf-active").reason)
            self.assertEqual(env.action(plan, "preflight", "pf-unmanaged"), "keep",
                             "无人持锁不等于未管理目录可删")
            self.assertIn("unmanaged", plan.item("preflight", "pf-unmanaged").reason)
        finally:
            os.close(handle)
        # 无 firstseen 的受管现场：首次观察到即记录时间，保留。
        self.assertEqual(env.action(env.plan(keep=1), "preflight", "pf-firstseen-now"),
                         "keep")
        self.assertTrue((firstseen_now / mod.FIRSTSEEN).exists(),
                        "首次发现未持锁时必须记录时间")
        result = env.apply(plan)
        self.assertEqual(result.failed, [])
        self.assertFalse(done.exists())
        self.assertFalse(interrupted_old.exists())
        self.assertTrue(interrupted_fresh.exists())
        self.assertTrue(active.exists())
        self.assertTrue(unmanaged.exists())

    def test_preflight_reclaim_holds_scene_lock_until_deleted(self):
        env = self.env
        scene = env.managed("pf-locky", firstseen_hours=25)
        holder = os.open(scene / ".lock", os.O_RDONLY)
        try:
            fcntl.flock(holder, fcntl.LOCK_EX | fcntl.LOCK_NB)
            plan = env.plan(keep=1)
            self.assertEqual(env.action(plan, "preflight", "pf-locky"), "keep")
            result = env.apply(plan)
            self.assertTrue(scene.exists())
        finally:
            os.close(holder)
        ts = (datetime.datetime.now(datetime.timezone.utc)
              - datetime.timedelta(hours=25)).strftime(mod.TS_FMT)
        mod.atomic_write_json(scene / mod.FIRSTSEEN, {"at": ts})
        plan = env.plan(keep=1)
        self.assertEqual(env.action(plan, "preflight", "pf-locky"), "reclaim")
        result = env.apply(plan)
        self.assertEqual(result.failed, [])
        self.assertFalse(scene.exists())

    def test_preflight_scene_lock_open_failure_keeps_scene(self):
        env = self.env
        scene = env.managed("pf-nolockfile", firstseen_hours=25)
        (scene / ".lock").unlink()
        plan = env.plan(keep=1)
        self.assertEqual(env.action(plan, "preflight", "pf-nolockfile"), "keep")
        self.assertIn("unavailable", plan.item("preflight", "pf-nolockfile").reason)
        env.apply(plan)
        self.assertTrue(scene.exists())

    def test_preflight_occupied_scene_is_kept(self):
        env = self.env
        scene = env.managed("pf-busy-cwd", firstseen_hours=25)
        proc = env.proc
        proc.mkdir(parents=True)
        (proc / "88").mkdir(parents=True)
        os.symlink(scene, proc / "88" / "cwd")
        plan = env.plan(keep=1)
        self.assertEqual(env.action(plan, "preflight", "pf-busy-cwd"), "keep")
        self.assertIn("occupied", plan.item("preflight", "pf-busy-cwd").reason)
        env.apply(plan)
        self.assertTrue(scene.exists())

    def test_preflight_symlink_scene_never_touched(self):
        env = self.env
        outside = self.env.base / "outside-scene"
        outside.mkdir()
        (outside / "data").write_bytes(b"external")
        scene = env.root / "preflight" / "pf-link"
        os.symlink(outside, scene)
        plan = env.plan(keep=1)
        self.assertEqual(env.action(plan, "preflight", "pf-link"), "keep")
        self.assertTrue(outside.exists())

    def test_preflight_done_requires_lock_and_real_evidence_file(self):
        env = self.env
        report = env.base / "acceptance-report.txt"
        report.write_text("acceptance evidence body")
        scene = env.managed("pf-target")
        (scene / "scene-data.txt").write_bytes(b"temp data, not evidence")
        # 缺证据文件：拒绝。
        rc, msg = mod.preflight_done(env.root, scene)
        self.assertNotEqual(rc, 0)
        self.assertTrue(scene.exists())
        # 证据文件不存在：拒绝。
        rc, msg = mod.preflight_done(env.root, scene, evidence_file=env.base / "nope")
        self.assertNotEqual(rc, 0)
        # 别人持锁：拒绝。
        holder = os.open(scene / ".lock", os.O_RDONLY)
        try:
            fcntl.flock(holder, fcntl.LOCK_EX | fcntl.LOCK_NB)
            rc, msg = mod.preflight_done(env.root, scene, evidence_file=report)
            self.assertNotEqual(rc, 0)
            self.assertTrue(scene.exists())
        finally:
            os.close(holder)
        # 持锁 + 真实证据文件：只归档指定文件，删除现场。
        rc, msg = mod.preflight_done(env.root, scene, evidence="验收通过",
                                     evidence_file=report)
        self.assertEqual(rc, 0, msg)
        self.assertFalse(scene.exists(), "临时现场应在证据归档后自动移除")
        archived = list((env.root / "preflight").glob(".evidence-pf-target-*"))
        self.assertEqual(len(archived), 1)
        self.assertEqual((archived[0] / "acceptance-report.txt").read_text(),
                         "acceptance evidence body")
        self.assertTrue((archived[0] / mod.COMPLETE).exists())
        self.assertFalse((archived[0] / "scene-data.txt").exists(),
                         "只归档指定证据文件，不得整目录改名成 evidence")
        self.assertFalse(any(p.name.startswith(".gc-purge-")
                             for p in (env.root / "preflight").iterdir()))
        rc2, _ = mod.preflight_done(env.root, scene, evidence_file=report)
        self.assertEqual(rc2, 0)   # 幂等：现场已不存在
        plan = env.plan(keep=1)
        self.assertEqual(env.action(plan, "preflight", archived[0].name), "keep",
                         "证据目录必须保留，不被回收")

    def test_preflight_done_refuses_unmanaged_scene(self):
        env = self.env
        report = env.base / "evidence.txt"
        report.write_text("x")
        bare = env.preflight("pf-nolock")
        rc, msg = mod.preflight_done(env.root, bare, evidence_file=report)
        self.assertNotEqual(rc, 0)
        self.assertTrue(bare.exists())
        outside = env.preflight("pf-escape")
        rc, msg = mod.preflight_done(env.root, outside / ".." / "pf-escape" / ".." / "etc",
                                     evidence_file=report)
        self.assertNotEqual(rc, 0)

    def test_preflight_done_journal_resumes_after_interrupt(self):
        env = self.env
        report = env.base / "evidence.txt"
        report.write_text("evidence")
        scene = env.managed("pf-resume")
        with mock.patch("shutil.rmtree", flaky_rmtree):
            rc, msg = mod.preflight_done(env.root, scene, evidence_file=report)
        self.assertEqual(rc, 4, "删除中断必须报告")
        self.assertFalse(scene.exists())
        purges = [p for p in (env.root / "preflight").iterdir()
                  if p.name.startswith(".gc-purge-")]
        self.assertEqual(len(purges), 1)
        resumed = mod.apply_plan(env.root, mod.build_plan(env.root, running=(),
                                                          proc_root=str(env.proc)))
        self.assertFalse(purges[0].exists())
        self.assertTrue(any(r.startswith("preflight/.gc-purge-")
                            for r in resumed.reclaimed))

    # --- 7. verify-stage 钩子（假探针注入） ---
    def verify_gc(self, stage, *, manifest=None, runner_stage=None,
                  runner_manifest=None, fail=False, dry_run=False, keep=1):
        env = self.env
        return mod.gc(env.root, verify_stage=stage,
                      manifest=manifest or sha_file(stage / "SHA256SUMS"),
                      runner_stage=runner_stage, runner_manifest=runner_manifest,
                      probe=env.probe(fail=fail), protect=(), unit_dir=env.unit_dir,
                      dry_run=dry_run, running=env.running(), keep=keep)

    def test_verify_stage_marks_snapshots_then_reclaims(self):
        env = self.env
        env.release("v-old", revision=REV_A)
        stage = env.stage("dev-new", revision=REV_E)
        env.deploy(stage)
        env.unit("intake", stage)
        gc = self.verify_gc(stage)
        self.assertEqual(gc, 0)
        marker = json.loads((stage / ".verified.json").read_text())
        self.assertEqual(marker["revision"], REV_E)
        self.assertEqual(marker["roles"], ["intake", "runner", "server"])
        self.assertEqual(marker["bin"]["clickvibe-server"], sha_bytes(binimg(REV_E, "server")))
        self.assertEqual(marker["root"], str(env.root))
        self.assertTrue(marker["success_at"])
        self.assertEqual((stage / "snapshot" / "etc" / "server.json").read_text(),
                         (env.root / "etc" / "server.json").read_text())
        self.assertFalse((stage / "snapshot" / "etc" / "clickvibe-proxy.yaml").exists())
        unit = (stage / "snapshot" / "units" / "clickvibe-standalone-intake.service").read_text()
        self.assertIn("releases/dev-new/", unit)
        self.assertFalse((env.root / "releases" / "v-old").exists())
        report = env.report()
        self.assertGreater(report["freed_bytes"], 0)
        self.assertEqual(report["consecutive_failures"], 0)

    def test_verify_stage_unit_reference_protects_old_release(self):
        env = self.env
        old = env.release("v-old", revision=REV_A)
        stage = env.stage("dev-new", revision=REV_E)
        env.deploy(stage)
        env.unit("runner", old)
        self.assertEqual(self.verify_gc(stage), 0)
        self.assertTrue((env.root / "releases" / "v-old").exists())

    def test_verify_stage_invokes_probe_with_expected_args(self):
        env = self.env
        stage = env.stage("dev-new", revision=REV_E)
        runner = env.stage("dev-runner", revision=REV_D)
        env.deploy(stage, ("server", "intake"))
        shutil.copyfile(runner / "clickvibe-runner",
                        env.root / "bin" / "clickvibe-runner")
        mh, rh = sha_file(stage / "SHA256SUMS"), sha_file(runner / "SHA256SUMS")
        self.assertEqual(self.verify_gc(stage, runner_stage=runner,
                                        runner_manifest=rh), 0)
        self.assertEqual(env.probe_argv(),
                         ["--verify", str(stage), "--manifest", mh,
                          "--runner-stage", str(runner), "--runner-manifest", rh])

    def test_verify_stage_idempotent_on_retry(self):
        env = self.env
        stage = env.stage("dev-new", revision=REV_E)
        env.deploy(stage)
        self.assertEqual(self.verify_gc(stage), 0)
        marker = (stage / ".verified.json").read_text()
        self.assertEqual(self.verify_gc(stage), 0)
        self.assertEqual((stage / ".verified.json").read_text(), marker)

    def test_verify_stage_probe_failure_no_mark_no_reclaim_no_report(self):
        env = self.env
        env.release("v-old", revision=REV_A)
        stage = env.stage("dev-new", revision=REV_E)
        env.deploy(stage)
        gc = self.verify_gc(stage, fail=True)
        self.assertNotEqual(gc, 0)
        self.assertFalse((stage / ".verified.json").exists())
        self.assertTrue((env.root / "releases" / "v-old").exists())
        self.assertFalse((env.root / "state" / "storage" / "deploy.json").exists())

    def test_verify_stage_refused_on_tampered_stage_or_bin_mismatch(self):
        env = self.env
        stage = env.stage("dev-new", revision=REV_E)
        env.deploy(stage)
        (stage / "clickvibe-server").write_bytes(b"tampered")
        self.assertNotEqual(self.verify_gc(stage), 0)
        self.assertFalse((stage / ".verified.json").exists())
        stage2 = env.stage("dev-new2", revision=REV_D)
        self.assertNotEqual(self.verify_gc(stage2), 0)
        self.assertFalse((stage2 / ".verified.json").exists())

    def test_verify_stage_dry_run_writes_nothing(self):
        env = self.env
        stage = env.stage("dev-new", revision=REV_E)
        env.deploy(stage)
        self.assertEqual(self.verify_gc(stage, dry_run=True), 0)
        self.assertFalse((stage / ".verified.json").exists())
        self.assertFalse((stage / "snapshot").exists())
        self.assertFalse((env.root / "switch.lock").exists())

    # --- 8. restore：仅隔离验证保留包可恢复性（无生产子命令） ---
    def make_two_roots(self):
        old = GCEnv(self.env.base / "old")
        stage = old.stage("v-old", revision=REV_A)
        old.deploy(stage, ("server", "runner"))
        old.set_config("server.json", {"data_dir": str(old.root / "state"),
                                       "runtime_hint": str(old.root / "runtime")})
        old.set_config("runner.json", {"runtime": str(old.root / "runtime")})
        old.unit("server", old.root / "releases" / "v-old")
        old.verify(stage, roles=("server", "runner"))
        new = GCEnv(self.env.base / "new")
        shutil.copytree(stage, new.root / "releases" / "v-old")
        new.set_config("server.json", {"data_dir": str(new.root / "state"), "projects": []})
        new.set_config("runner.json", {"runtime": str(new.root / "runtime")})
        return old, new

    def test_restore_recovers_programs_configs_units_with_path_adaptation(self):
        old, new = self.make_two_roots()
        rc, report = restore(new.root, "v-old", unit_dir=new.unit_dir, dry_run=True)
        self.assertEqual(rc, 0, report)
        self.assertFalse((new.root / "bin" / "clickvibe-server").exists())
        rc, report = restore(new.root, "v-old", unit_dir=new.unit_dir, dry_run=False)
        self.assertEqual(rc, 0, report)
        for role in ("server", "runner"):
            self.assertEqual(sha_file(new.root / "bin" / ("clickvibe-" + role)),
                             sha_bytes(binimg(REV_A, role)), role)
        cfg = new.config("server.json")
        self.assertEqual(cfg["data_dir"], str(new.root / "state"))
        self.assertEqual(cfg["runtime_hint"], str(new.root / "runtime"))
        self.assertEqual(new.config("runner.json")["runtime"], str(new.root / "runtime"))
        unit = (new.unit_dir / "clickvibe-standalone-server.service").read_text()
        self.assertNotIn(str(old.root), unit)
        self.assertIn(f"ExecStart={new.root}/releases/v-old/clickvibe-server", unit)
        self.assertIn("daemon-reload", report)
        self.assertEqual((new.root / "state" / "proxy" / "proxy-state").read_text(),
                         "proxy-state-must-survive")
        self.assertEqual((new.root / "state" / "business" / "ledger").read_text(),
                         "business-state-must-survive")
        self.assertEqual((new.root / "etc" / "clickvibe-proxy.yaml").read_text(),
                         "proxy-config-must-survive")

    def test_restore_never_touches_proxy_even_if_snapshot_had_it(self):
        old, new = self.make_two_roots()
        (new.root / "releases" / "v-old" / "snapshot" / "etc" / "clickvibe-proxy.yaml").write_text("evil")
        rc, report = restore(new.root, "v-old", unit_dir=new.unit_dir, dry_run=False)
        self.assertEqual((new.root / "etc" / "clickvibe-proxy.yaml").read_text(),
                         "proxy-config-must-survive")

    def test_restore_refuses_unverified_stage_and_outside_root(self):
        env = self.env
        stage = env.stage("dev-unverified", revision=REV_A)
        rc, report = restore(env.root, "dev-unverified", unit_dir=env.unit_dir, dry_run=False)
        self.assertNotEqual(rc, 0)
        rc, report = restore(env.root, "../../etc", unit_dir=env.unit_dir, dry_run=False)
        self.assertNotEqual(rc, 0)
        rc, report = restore(env.root, "no-such", unit_dir=env.unit_dir, dry_run=False)
        self.assertNotEqual(rc, 0)

    def test_restore_refuses_when_locked(self):
        old, new = self.make_two_roots()
        handle = os.open(new.root / "switch.lock", os.O_WRONLY | os.O_CREAT, 0o600)
        try:
            fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
            rc, report = restore(new.root, "v-old", unit_dir=new.unit_dir, dry_run=False)
            self.assertNotEqual(rc, 0)
            self.assertIn("switch.lock", report)
        finally:
            os.close(handle)

    def test_restore_fails_when_manifest_tampered(self):
        old, new = self.make_two_roots()
        (new.root / "releases" / "v-old" / "clickvibe-server").write_bytes(b"corrupted")
        rc, report = restore(new.root, "v-old", unit_dir=new.unit_dir, dry_run=False)
        self.assertNotEqual(rc, 0)
        self.assertFalse((new.root / "bin" / "clickvibe-server").exists())

    # --- 9. 上报 #597 与锁 / CLI ---
    def test_report_written_on_real_gc_only(self):
        env = self.env
        for name, rev in (("v1", REV_A), ("v2", REV_B), ("v3", REV_C), ("v4", REV_D)):
            env.release(name, revision=rev)
        env.deploy(env.root / "releases" / "v4", ("server",))
        mod.gc(env.root, dry_run=True, running=env.running(), unit_dir=env.unit_dir)
        self.assertFalse((env.root / "state" / "storage" / "deploy.json").exists())
        rc = mod.gc(env.root, dry_run=False, running=env.running(), unit_dir=env.unit_dir)
        self.assertEqual(rc, 0)
        record = env.report()
        self.assertGreater(record["freed_bytes"], 0)
        self.assertEqual(record["reclaimable_bytes"], 0)
        self.assertEqual(record["consecutive_failures"], 0)
        self.assertEqual(record["reason"], "ok")
        self.assertTrue(record["at"].endswith("Z") and "T" in record["at"])
        self.assertFalse((env.root / "releases" / ".gc.log").exists())

    def test_report_counts_consecutive_failures_and_resets(self):
        env = self.env
        env.release("v2", revision=REV_B)
        env.deploy(env.root / "releases" / "v2")
        trash = env.root / "releases" / ".gc-purge-0123456789abcdef"
        (trash / "sub").mkdir(parents=True)
        (trash / "sub" / "f").write_bytes(b"x")
        entries = [{"parent": "releases", "target": ".gc-purge-0123456789abcdef",
                    "dev": trash.stat().st_dev, "ino": trash.stat().st_ino}]
        mod.atomic_write_json(env.root / "releases" / mod.JOURNAL, entries)
        with mock.patch("shutil.rmtree", flaky_rmtree):
            mod.gc(env.root, dry_run=False, running=env.running(), unit_dir=env.unit_dir)
        record = env.report()
        self.assertEqual(record["consecutive_failures"], 1)
        self.assertGreater(record["reclaimable_bytes"], 0)
        mod.gc(env.root, dry_run=False, running=env.running(), unit_dir=env.unit_dir)
        record = env.report()
        self.assertEqual(record["consecutive_failures"], 0)
        self.assertEqual(record["reason"], "ok")

    def test_report_on_aborted_plan_marks_unknown_reclaimable(self):
        env = self.env
        env.release("v1", revision=REV_A)
        env.release("v2", revision=REV_B)
        env.deploy(env.root / "releases" / "v2", ("server",))
        mod.gc(env.root, dry_run=False, running=None, unit_dir=env.unit_dir)
        record = env.report()
        self.assertIsNone(record["reclaimable_bytes"])
        self.assertIn("aborted", record["reason"])
        self.assertEqual(record["consecutive_failures"], 1,
                         "中止计为受阻而非成功：连续失败计数递增")

    def test_snapshot_refuses_existing_or_linked_paths_and_skips_symlinked_etc(self):
        env = self.env
        stage = env.stage("dev-new", revision=REV_E)
        env.deploy(stage)
        # etc 本身是软链时不快照（不沿链接读外部）。
        etc_real = env.base / "outside-etc"
        etc_real.mkdir()
        (etc_real / "server.json").write_text("{}")
        os.rename(env.root / "etc", env.base / "etc-real")
        os.symlink(etc_real, env.root / "etc")
        env.unit_dir.mkdir(parents=True, exist_ok=True)
        mod.snapshot_stage(stage, env.root, env.unit_dir)
        self.assertFalse((stage / "snapshot" / "etc" / "server.json").exists())
        # 已有快照：不覆盖、不沿链接。
        with self.assertRaises(RuntimeError):
            mod.snapshot_stage(stage, env.root, env.unit_dir)
        stage2 = env.stage("dev-new2", revision=REV_D)
        outside = env.base / "outside-snapshot"
        outside.mkdir()
        (outside / "data").write_text("external")
        os.symlink(outside, stage2 / "snapshot")
        with self.assertRaises(RuntimeError):
            mod.snapshot_stage(stage2, env.root, env.unit_dir)
        self.assertEqual((outside / "data").read_text(), "external",
                         "绝不写入快照链接指向的外部目录")

    def test_snapshot_backup_failure_reports_no_mark_and_keeps_releases(self):
        env = self.env
        env.release("v-old", revision=REV_A)
        stage = env.stage("dev-new", revision=REV_E)
        env.deploy(stage)
        real_copy2 = shutil.copy2

        def failing_copy2(src, dst, *a, **k):
            raise OSError("simulated backup write failure")

        with mock.patch("shutil.copy2", side_effect=failing_copy2):
            rc = self.vgc(stage)
        self.assertEqual(rc, 4, "必要备份失败必须报告，不得标记")
        self.assertFalse((stage / mod.MARK).exists(), "备份失败不得标记成功")
        self.assertFalse((stage / "snapshot").exists(),
                         "失败的临时快照不得原子落地")
        self.assertFalse(list(stage.glob("snapshot.tmp-*")))
        self.assertTrue((env.root / "releases" / "v-old").exists(),
                        "备份失败时保留现场、停止清理")

    def test_gc_aborts_on_lock_conflict(self):
        env = self.env
        env.release("v1", revision=REV_A)
        env.release("v2", revision=REV_B)
        env.deploy(env.root / "releases" / "v2", ("server",))
        handle = os.open(env.root / "switch.lock", os.O_WRONLY | os.O_CREAT, 0o600)
        try:
            fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
            rc = mod.gc(env.root, dry_run=False, running=env.running(),
                        unit_dir=env.unit_dir)
            self.assertNotEqual(rc, 0)
        finally:
            os.close(handle)
        self.assertTrue((env.root / "releases" / "v1").exists())

    def run_cli(self, env, *args):
        return subprocess.run([sys.executable, "-B", str(SCRIPT), "--root", str(env.root),
                               *args], capture_output=True, text=True, timeout=30,
                              env=dict(os.environ, PYTHONHASHSEED="0"))

    def test_cli_lock_conflict_and_usage(self):
        env = self.env
        env.release("v1", revision=REV_A)
        handle = os.open(env.root / "switch.lock", os.O_WRONLY | os.O_CREAT, 0o600)
        try:
            fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
            proc = self.run_cli(env, "gc")
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("switch.lock", proc.stdout + proc.stderr)
        finally:
            os.close(handle)
        self.assertNotEqual(self.run_cli(env, "nonsense").returncode, 0)
        self.assertNotEqual(self.run_cli(env, "gc", "--keep", "1").returncode, 0)
        self.assertNotEqual(self.run_cli(env, "gc", "--verify-stage", "x").returncode, 0)
        self.assertNotEqual(self.run_cli(env, "restore", "v1").returncode, 0)
        # preflight-done 缺少 --evidence-file：拒绝。
        scene = env.preflight("pf-cli-noev")
        proc = self.run_cli(env, "preflight-done", str(scene))
        self.assertNotEqual(proc.returncode, 0)
        self.assertTrue(scene.exists())

    def test_cli_preflight_done_and_gc_flow(self):
        env = self.env
        report = env.base / "cli-evidence.txt"
        report.write_text("ok")
        scene = env.managed("pf-cli")
        proc = self.run_cli(env, "preflight-done", str(scene),
                            "--evidence-file", str(report), "--evidence", "ok")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertFalse(scene.exists())
        self.assertEqual(len(list((env.root / "preflight").glob(".evidence-pf-cli-*"))), 1)
        rc = mod.gc(env.root, dry_run=True, running=env.running(), unit_dir=env.unit_dir)
        self.assertEqual(rc, 0)

    def test_fresh_root_without_release_dirs_is_safe(self):
        env = self.env
        plan = env.plan()
        self.assertIsNone(plan.aborted)
        self.assertEqual([i for i in plan.items if i.action == "reclaim"], [])
        result = env.apply(plan)
        self.assertEqual(result.failed, [])

    # --- 10. 本轮：真实部署接入与边界修正 ---
    def vgc(self, stage, *, runner_stage=None, runner_manifest=None, probe=None,
            dry_run=False):
        env = self.env
        return mod.gc(env.root, verify_stage=stage,
                      manifest=sha_file(Path(stage) / "SHA256SUMS"),
                      runner_stage=runner_stage, runner_manifest=runner_manifest,
                      probe=probe or env.probe(), protect=(),
                      unit_dir=env.unit_dir, dry_run=dry_run,
                      running=env.running(), keep=1)

    def test_cli_verify_with_nonexec_probe_marks_and_conservatively_keeps(self):
        """真实 CLI 子进程：临时 HOME，探针只要求可读普通文件（0600 的 .py
        由 python3 调用），输出与真实 standalone.py 同构的两行 JSON；主版本 +
        单独 Runner（无 CONSOLE）都标记，--unit-dir 明确传入 gc 并写快照；
        无 /proc（macOS）时成功标记但保守回收，不误删。夹具含 5 个成功版本
        （v-old + v-m1 + v-m2 + dev-main + dev-runner-only）：v-old、v-m1
        超出 KEEP=3 且无引用，Linux 上必须被回收；--unit-dir 夹具与临时
        HOME 下的默认 unit 路径不同。"""
        env = self.env
        default_units = Path(env.base / "home" / ".config" / "systemd" / "user")
        env.release("v-old", revision=REV_A)
        env.release("v-m1", revision=REV_B)
        env.release("v-m2", revision=REV_C)
        units = env.base / "unit-fixture"   # 与默认 HOME 下的 unit 路径不同
        self.assertNotEqual(units, default_units)
        env.unit_dir = units
        main = env.stage("dev-main", revision=REV_E, roles=("server", "intake"))
        env.deploy(main, ("server", "intake"))
        runner = env.runner_only("dev-runner-only", REV_D)
        shutil.copyfile(runner / "clickvibe-runner",
                        env.root / "bin" / "clickvibe-runner")
        env.unit("server", main)
        env.unit("intake", main)
        env.unit("runner", runner)
        probe = env.probe()
        probe.chmod(0o600)   # 可读不可执行：仍可用，调用方是 python3
        mh = sha_file(main / "SHA256SUMS")
        rh = sha_file(runner / "SHA256SUMS")
        proc = subprocess.run(
            [sys.executable, "-B", str(SCRIPT), "--root", str(env.root), "gc",
             "--verify-stage", str(main), "--manifest", mh,
             "--runner-stage", str(runner), "--runner-manifest", rh,
             "--unit-dir", str(units), "--probe", str(probe)],
            capture_output=True, text=True, timeout=60,
            env=dict(os.environ, HOME=str(env.base / "home"),
                     PYTHONHASHSEED="0"))
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(env.probe_argv(),
                         ["--verify", str(main), "--manifest", mh,
                          "--runner-stage", str(runner), "--runner-manifest", rh])
        main_marker = json.loads((main / mod.MARK).read_text())
        runner_marker = json.loads((runner / mod.MARK).read_text())
        self.assertEqual(main_marker["roles"], ["intake", "server"])
        self.assertEqual(runner_marker["roles"], ["runner"])
        self.assertEqual(main_marker["manifest"], mh)
        self.assertEqual(runner_marker["manifest"], rh)
        # 快照来自实际传入的 --unit-dir，内容为真实命名 unit。
        unit = (main / "snapshot" / "units"
                / "clickvibe-standalone-server.service").read_text()
        self.assertIn("releases/dev-main/", unit)
        self.assertTrue((runner / "snapshot" / "units"
                         / "clickvibe-standalone-runner.service").is_file())
        record = env.report()
        if not Path("/proc").is_dir():
            # 无 procfs：保护集未知，必须保守保留，不得回收。
            self.assertIsNone(record["reclaimable_bytes"])
            self.assertIn("aborted", record["reason"])
            self.assertEqual(record["consecutive_failures"], 1)
            self.assertTrue((env.root / "releases" / "v-old").exists())
        else:
            self.assertEqual(record["consecutive_failures"], 0)
            self.assertEqual(record["reclaimable_bytes"], 0)
            # 超出 KEEP=3 且无引用的 v-old 与 v-m1 必须被回收。
            self.assertFalse((env.root / "releases" / "v-old").exists())
            self.assertFalse((env.root / "releases" / "v-m1").exists())
            self.assertTrue((env.root / "releases" / "v-m2").exists())

    def test_probe_symlink_or_missing_is_rejected(self):
        env = self.env
        stage = env.stage("dev-new", revision=REV_E)
        env.deploy(stage)
        real = env.probe()
        link = env.base / "probe-link.py"
        os.symlink(real, link)
        self.assertNotEqual(self.vgc(stage, probe=link), 0)
        self.assertNotEqual(self.vgc(stage, probe=env.base / "no-such-probe.py"), 0)
        self.assertFalse((stage / mod.MARK).exists())

    def test_probe_result_fields_validated(self):
        env = self.env
        for mode in ("bad-revision", "garbage"):
            stage = env.stage("dev-" + mode, revision=REV_E)
            env.deploy(stage)
            rc = self.vgc(stage, probe=env.probe(mode=mode))
            self.assertNotEqual(rc, 0, mode)
            self.assertFalse((stage / mod.MARK).exists(), mode)

    def test_runner_result_requires_runner_revision(self):
        env = self.env
        main = env.stage("dev-main", revision=REV_E, roles=("server", "intake"))
        env.deploy(main, ("server", "intake"))
        runner = env.runner_only("dev-runner-only", REV_D)
        shutil.copyfile(runner / "clickvibe-runner",
                        env.root / "bin" / "clickvibe-runner")
        rc = self.vgc(main, runner_stage=runner,
                      runner_manifest=sha_file(runner / "SHA256SUMS"),
                      probe=env.probe(mode="no-runner-revision"))
        self.assertNotEqual(rc, 0)
        self.assertFalse((main / mod.MARK).exists())
        self.assertFalse((runner / mod.MARK).exists())

    def test_probe_timeout_reports_bounded_and_retryable(self):
        env = self.env
        stage = env.stage("dev-new", revision=REV_E)
        env.deploy(stage)
        with mock.patch.object(mod.subprocess, "run",
                               side_effect=subprocess.TimeoutExpired(cmd="probe", timeout=120)):
            rc = self.vgc(stage)
        self.assertNotEqual(rc, 0)
        self.assertFalse((stage / mod.MARK).exists())
        self.assertFalse((env.root / "state" / "storage" / "deploy.json").exists())

    def test_verify_stage_outside_managed_releases_refused(self):
        env = self.env
        outside = env.base / "outside-stage"
        outside.mkdir()
        shutil.copytree(env.stage("seed", revision=REV_E), outside,
                        dirs_exist_ok=True)
        self.assertNotEqual(self.vgc(outside), 0)
        self.assertFalse((outside / mod.MARK).exists())

    def test_verify_checks_runner_against_main_manifest_when_not_mixed(self):
        """非混合升级：runner 也必须按主清单核对磁盘映像，不得跳过。"""
        env = self.env
        stage = env.stage("dev-new", revision=REV_E)
        env.deploy(stage, ("server",))
        (env.root / "bin" / "clickvibe-runner").write_bytes(b"alien-runner")
        rc = self.vgc(stage)
        self.assertNotEqual(rc, 0, "runner 映像与主清单不符必须拒绝")
        self.assertFalse((stage / mod.MARK).exists())

    def test_intake_absent_from_bin_is_ok_when_not_enabled(self):
        """Intake 未启用且无磁盘映像时，构建清单含该二进制也不阻塞验证。"""
        env = self.env
        env.set_config("server.json", {"data_dir": str(env.root / "state"),
                                       "projects": []})   # 无 intake 块
        stage = env.stage("dev-new", revision=REV_E)
        env.deploy(stage, ("server", "runner"))   # bin/ 无 clickvibe-intake
        rc = self.vgc(stage)
        self.assertEqual(rc, 0)
        self.assertTrue((stage / mod.MARK).exists())

    def test_plan_ignores_non_role_programs(self):
        """clickvibe-proxy 等非三角色程序不参与映像核对，不得误阻塞。"""
        env = self.env
        env.release("v-old", revision=REV_A)
        env.release("v-cur", revision=REV_B)
        env.deploy(env.root / "releases" / "v-cur", ("server",))
        (env.root / "bin" / "clickvibe-proxy").write_bytes(b"proxy-image")
        plan = env.plan(keep=1)
        self.assertIsNone(plan.aborted, "proxy 不得触发保守中止")
        self.assertEqual(env.action(plan, "release", "v-old"), "reclaim")

    def test_mixed_upgrade_marks_and_keeps_both_stages(self):
        env = self.env
        main = env.stage("dev-main", revision=REV_E, roles=("server", "intake"))
        env.deploy(main, ("server", "intake"))
        runner = env.runner_only("dev-runner-only", REV_D)
        shutil.copyfile(runner / "clickvibe-runner",
                        env.root / "bin" / "clickvibe-runner")
        rc = self.vgc(main, runner_stage=runner,
                      runner_manifest=sha_file(runner / "SHA256SUMS"))
        self.assertEqual(rc, 0)
        main_marker = json.loads((main / mod.MARK).read_text())
        runner_marker = json.loads((runner / mod.MARK).read_text())
        self.assertEqual(main_marker["manifest"], sha_file(main / "SHA256SUMS"))
        self.assertNotIn("runner", main_marker["roles"],
                         "主清单不含 runner 时不得把 runner 记到主 marker")
        self.assertEqual(runner_marker["roles"], ["runner"])
        self.assertEqual(runner_marker["manifest"], sha_file(runner / "SHA256SUMS"))
        # 只有 Runner marker 记录实际启用组合与配套主 stage；主 marker 不双向
        # 强绑，避免连续升级独立 Runner 被旧关联拒绝。
        self.assertEqual(runner_marker["pair"]["stage"], "dev-main")
        self.assertEqual(runner_marker["pair"]["manifest"],
                         sha_file(main / "SHA256SUMS"))
        self.assertNotIn("pair", main_marker)
        plan = env.plan()
        self.assertEqual(env.action(plan, "release", "dev-main"), "keep")
        self.assertEqual(env.action(plan, "release", "dev-runner-only"), "keep")

    def test_linux_semantics_old_full_stages_reclaimed_and_combo_kept(self):
        """Linux 语义隔离：不依赖真实 /proc，直接以模拟 running 调 gc。4 个
        以上旧全量三角色版本（主与 Runner 均为三角色全量包，不缩小清单）
        超出保留集被回收；实际启用的角色版本（主组来自主 stage、runner
        来自独立 runner stage）与其快照、unit 备份保留。"""
        env = self.env
        for i, rev in enumerate((REV_A, REV_B, REV_C, REV_D)):
            stage = env.stage(f"v-old-{i}", revision=rev)   # 三角色全量旧包
            env.deploy(stage)
            env.verify(stage)
        main = env.stage("dev-main", revision=REV_E)        # 三角色全量主包
        runner = env.stage("dev-runner", revision=REV_D)    # 三角色全量 runner 包
        env.deploy(main, ("server", "intake"))
        shutil.copyfile(runner / "clickvibe-runner",
                        env.root / "bin" / "clickvibe-runner")
        env.unit("server", main)
        env.unit("runner", runner)
        images = env.running("dev-main", "server", "dev-main", "intake",
                             "dev-runner", "runner")
        rc = mod.gc(env.root, verify_stage=main,
                    manifest=sha_file(main / "SHA256SUMS"),
                    runner_stage=runner,
                    runner_manifest=sha_file(runner / "SHA256SUMS"),
                    probe=env.probe(), unit_dir=env.unit_dir,
                    dry_run=False, running=images)
        self.assertEqual(rc, 0)
        # gc 自身（keep=3）已回收超出保留集且无引用的 v-old-0..2。
        for i in range(3):
            self.assertFalse((env.root / "releases" / f"v-old-{i}").exists(),
                             f"v-old-{i}")
        self.assertTrue((env.root / "releases" / "v-old-3").exists())
        self.assertTrue((env.root / "releases" / "dev-main").exists())
        self.assertTrue((env.root / "releases" / "dev-runner").exists())
        rm = json.loads((runner / mod.MARK).read_text())
        self.assertEqual(rm["pair"]["roles"],
                         {"server": "dev-main", "runner": "dev-runner"})
        self.assertTrue((main / "snapshot" / "units"
                         / "clickvibe-standalone-server.service").is_file())
        self.assertTrue((runner / "snapshot" / "units"
                         / "clickvibe-standalone-runner.service").is_file())
        plan = env.plan(running=images)
        self.assertIsNone(plan.aborted)
        self.assertEqual(env.action(plan, "release", "v-old-3"), "keep")
        self.assertEqual(env.action(plan, "release", "dev-main"), "keep")
        self.assertEqual(env.action(plan, "release", "dev-runner"), "keep")

    def test_runner_pair_keeps_paired_main_beyond_keep(self):
        """保留 Runner 版本时必须保留其 marker 记录的配套主 stage，即使主
        stage 已超出最近保留集且哈希与相邻版本相同；关联只在 Runner marker
        上，主 stage 旧快照不改写。当前磁盘 server/intake 来自最新版本，旧
        主 stage 只靠 pair 关联存活。"""
        env = self.env
        main = env.stage("dev-main", revision=REV_A)
        env.deploy(main, ("server", "intake"))
        runner = env.stage("dev-runner", revision=REV_B)
        shutil.copyfile(runner / "clickvibe-runner",
                        env.root / "bin" / "clickvibe-runner")
        rc = mod.gc(env.root, verify_stage=main,
                    manifest=sha_file(main / "SHA256SUMS"),
                    runner_stage=runner,
                    runner_manifest=sha_file(runner / "SHA256SUMS"),
                    probe=env.probe(), unit_dir=env.unit_dir,
                    dry_run=False, running=env.running())
        self.assertEqual(rc, 0)
        # 更新的版本都不部署到 bin/（不作为运行来源），且都晚于旧主 stage；
        # 最新版本接管磁盘 server/intake 后，保留 dev-main 只能靠 Runner
        # marker 的 pair 关联，不能靠 bin/ 或最新名额。
        for i, rev in enumerate((REV_E, REV_C, REV_D)):
            stage = env.stage(f"v-new-{i}", revision=rev)
            env.verify(stage)
        env.deploy(env.root / "releases" / "v-new-2", ("server", "intake"))
        env.set_success(main, 0)
        env.set_success(runner, 0)
        plan = env.plan(keep=1, running=env.running("dev-runner", "runner"))
        self.assertEqual(env.action(plan, "release", "v-new-2"), "keep",
                         "最近成功版本名额保留")
        self.assertEqual(env.action(plan, "release", "v-new-0"), "reclaim")
        self.assertEqual(env.action(plan, "release", "dev-runner"), "keep",
                         "运行映像必须保留 Runner 版本")
        self.assertEqual(env.action(plan, "release", "dev-main"), "keep",
                         "旧主 stage 只能靠 Runner marker 的 pair 关联保留")

    def test_continuous_runner_upgrade_remarks_new_runner_and_keeps_main(self):
        """实际主版本未变、连续升级独立 Runner：新 Runner marker 记录同一
        配套主 stage；不得拒绝后续 Runner，主 marker 与主 stage 旧快照不改
        写。"""
        env = self.env
        main = env.stage("dev-main", revision=REV_A)
        env.deploy(main, ("server", "intake"))
        runner1 = env.stage("dev-runner-1", revision=REV_B)
        shutil.copyfile(runner1 / "clickvibe-runner",
                        env.root / "bin" / "clickvibe-runner")
        rc = mod.gc(env.root, verify_stage=main,
                    manifest=sha_file(main / "SHA256SUMS"),
                    runner_stage=runner1,
                    runner_manifest=sha_file(runner1 / "SHA256SUMS"),
                    probe=env.probe(), unit_dir=env.unit_dir,
                    dry_run=False, running=env.running())
        self.assertEqual(rc, 0)
        mark_before = json.loads((main / mod.MARK).read_text())
        snap_stat = (main / "snapshot" / "etc" / "server.json").stat()
        runner2 = env.stage("dev-runner-2", revision=REV_C)
        shutil.copyfile(runner2 / "clickvibe-runner",
                        env.root / "bin" / "clickvibe-runner")
        rc = mod.gc(env.root, verify_stage=main,
                    manifest=sha_file(main / "SHA256SUMS"),
                    runner_stage=runner2,
                    runner_manifest=sha_file(runner2 / "SHA256SUMS"),
                    probe=env.probe(), unit_dir=env.unit_dir,
                    dry_run=False, running=env.running())
        self.assertEqual(rc, 0, "连续升级独立 Runner 不得被旧关联拒绝")
        p2 = json.loads((runner2 / mod.MARK).read_text())["pair"]
        self.assertEqual(p2, {"stage": "dev-main",
                              "manifest": sha_file(main / "SHA256SUMS"),
                              "roles": {"server": "dev-main",
                                        "runner": "dev-runner-2"}})
        self.assertEqual(json.loads((main / mod.MARK).read_text()), mark_before,
                         "主 marker 不得改写")
        snap_after = (main / "snapshot" / "etc" / "server.json").stat()
        self.assertEqual((snap_stat.st_ino, snap_stat.st_mtime_ns),
                         (snap_after.st_ino, snap_after.st_mtime_ns),
                         "主 stage 旧验证快照不得覆盖")

    def test_config_reference_protects_and_unrelated_files_are_ignored(self):
        """现役 etc/ 白名单应用配置与保留快照内的应用配置中的 releases/
        引用受保护；无关文件中的引用不扫，不保护。引用指向 releases/<名>
        目录本身（JSON 字符串、环境变量行尾或带尾斜杠路径）均匹配。v-cur
        是唯一磁盘部署的最新版；v-ref 靠现役配置、v-snap 只靠保留快照内的
        应用配置存活（不在 bin/，也不占最新名额）。"""
        env = self.env
        env.release("v-ref", revision=REV_A)
        env.release("v-unrel", revision=REV_B)
        env.release("v-cur", revision=REV_C)
        env.release("v-snap", revision=REV_D)
        env.deploy(env.root / "releases" / "v-cur", ("server",))
        # 现役应用配置引用不带尾斜杠（JSON 字符串值，指向目录本身）。
        cfg = env.config("runner.json")
        cfg["release"] = str(env.root / "releases" / "v-ref")
        env.set_config("runner.json", cfg)
        # 保留快照的应用配置引用带尾斜杠（环境变量行尾带斜杠也匹配）。
        (env.root / "releases" / "v-cur" / "snapshot" / "etc"
         / "intake.env").write_text(
            f"CV_INTAKE_STAGE={env.root}/releases/v-snap/\n")
        (env.root / "etc" / "unrelated.conf").write_text(
            f"other={env.root}/releases/v-unrel/\n")
        # v-cur 拿最新成功名额；v-ref/v-snap/v-unrel 均超出名额。
        for seq, name in ((1, "v-snap"), (2, "v-unrel"), (3, "v-ref"),
                          (4, "v-cur")):
            env.set_success(env.root / "releases" / name, seq)
        plan = env.plan(keep=1)
        self.assertEqual(env.action(plan, "release", "v-ref"), "keep",
                         "现役应用配置引用（无尾斜杠）必须保护")
        self.assertEqual(env.action(plan, "release", "v-snap"), "keep",
                         "保留快照的应用配置引用（带尾斜杠）必须保护")
        self.assertEqual(env.action(plan, "release", "v-unrel"), "reclaim",
                         "无关文件中的引用不得保护")

    def test_managed_stage_refuses_symlinked_releases_parent(self):
        """resolve 之前：releases 父目录是 symlink 时拒绝候选 stage。"""
        env = self.env
        stage = env.stage("dev-new", revision=REV_E)
        env.deploy(stage)
        real = env.base / "releases-real"
        shutil.move(str(env.root / "releases"), str(real))
        os.symlink(real, env.root / "releases")
        rc = self.vgc(stage)
        self.assertNotEqual(rc, 0)
        self.assertFalse((stage / mod.MARK).exists())

    def test_snapshot_scope_is_clickvibe_only_and_preserves_modes(self):
        env = self.env
        stage = env.stage("v-cur", revision=REV_B)
        env.deploy(stage)
        env.unit("server", env.root / "bin")   # 常规 ExecStart 为 bin/
        env.unit_dir.mkdir(parents=True, exist_ok=True)
        (env.unit_dir / "unrelated.service").write_text("[Service]\nExecStart=/bin/true\n")
        drop = env.unit_dir / "clickvibe-standalone-server.service.d"
        drop.mkdir(exist_ok=True)
        (drop / "override.conf").write_text("[Service]\nEnvironment=X=1\n")
        envf = env.root / "etc" / "console.env"
        envf.write_text("CV_ADMIN_PASSWORD=secret\n")
        envf.chmod(0o600)
        for name in ("common.env", "worker.env", "socket.env"):
            (env.root / "etc" / name).write_text(f"# {name}\n")
        (env.root / "etc" / "other-app.conf").write_text("not ours\n")
        env.verify(stage)   # 标记时快照当前配置与 clickvibe unit/drop-in
        snap = stage / "snapshot"
        self.assertEqual(stat.S_IMODE(snap.stat().st_mode), 0o700,
                         "备份目录必须仅本人可访问")
        self.assertFalse((snap / "etc" / "other-app.conf").exists(),
                         "无关应用配置不得进入快照")
        self.assertEqual((snap / "etc" / "console.env").read_text(),
                         "CV_ADMIN_PASSWORD=secret\n")
        for name in ("common.env", "worker.env", "socket.env"):
            self.assertEqual((snap / "etc" / name).read_text(), f"# {name}\n",
                             f"{name} 必须进入快照")
        self.assertEqual(stat.S_IMODE((snap / "etc" / "console.env").stat().st_mode),
                         0o600, "环境文件权限必须保留")
        units = sorted(p.name for p in (snap / "units").iterdir())
        self.assertIn("clickvibe-standalone-server.service", units)
        self.assertIn("clickvibe-standalone-server.service.d", units)
        self.assertNotIn("unrelated.service", units,
                         "非 clickvibe unit 不得进入快照")
        self.assertTrue((snap / "units" / "clickvibe-standalone-server.service.d"
                         / "override.conf").is_file())

    def test_success_timestamps_utc_micro_and_stable_within_second(self):
        self.assertEqual(mod.parse_ts("2026-03-01T08:00:00.000123Z"),
                         datetime.datetime(2026, 3, 1, 8, 0, 0, 123,
                                           tzinfo=datetime.timezone.utc).timestamp())
        self.assertEqual(mod.parse_ts("2026-03-01T08:00:00Z"),
                         datetime.datetime(2026, 3, 1, 8, 0, 0,
                                           tzinfo=datetime.timezone.utc).timestamp())
        self.assertIsNone(mod.parse_ts("nope"))
        env = self.env
        a = env.release("v-a", revision=REV_A)
        b = env.release("v-b", revision=REV_B)
        c = env.release("v-c", revision=REV_C)
        d = env.release("v-d", revision=REV_D)
        env.deploy(env.root / "releases" / "v-d", ("server",))
        stamps = {a: "2026-05-01T10:00:00.000001Z", b: "2026-05-01T10:00:00.000002Z",
                  c: "2026-05-01T09:00:00.000000Z", d: "2026-05-01T08:00:00.000000Z"}
        for stage, ts in stamps.items():
            data = json.loads((stage / mod.MARK).read_text())
            data["success_at"] = ts
            (stage / mod.MARK).write_text(json.dumps(data))
        plan = env.plan(keep=1)
        self.assertEqual(env.action(plan, "release", "v-b"), "keep",
                         "同秒内微秒大者更新，必须保留")
        self.assertEqual(env.action(plan, "release", "v-a"), "reclaim")

    def test_fd_on_file_inside_release_keeps_directory(self):
        env = self.env
        env.release("v-old", revision=REV_A)
        env.release("v-cur", revision=REV_B)
        env.deploy(env.root / "releases" / "v-cur")
        proc = env.proc
        proc.mkdir(parents=True)
        (proc / "90").mkdir()
        (proc / "90" / "fd").mkdir()
        os.symlink(env.root / "releases" / "v-old" / "REVISION",
                   proc / "90" / "fd" / "3")   # 打开的是文件，不是目录本身
        plan = env.plan(keep=1)
        self.assertEqual(env.action(plan, "release", "v-old"), "keep",
                         "打开目录内文件也必须视为占用")

    def test_proc_fd_permission_error_does_not_abort(self):
        env = self.env
        proc = env.proc
        proc.mkdir(parents=True)
        (proc / "91").mkdir()
        os.symlink(env.root, proc / "91" / "cwd")
        (proc / "91" / "fd").mkdir()
        real_scandir = os.scandir

        def fake_scandir(path, *a, **k):
            if str(path).endswith("/fd"):
                raise PermissionError(13, "simulated Linux /proc/PID/fd")
            return real_scandir(path, *a, **k)

        with mock.patch("os.scandir", side_effect=fake_scandir):
            occupied = mod.occupied_dirs(str(proc))   # 不得抛 PermissionError
        self.assertIn((env.root.stat().st_dev, env.root.stat().st_ino), occupied)

    def test_cwd_deep_inside_preflight_scene_keeps_scene(self):
        """cwd 在受管现场深层子目录时，空闲满 24h 的现场顶层也必须保留。"""
        env = self.env
        scene = env.managed("pf-deep", firstseen_hours=25)
        (scene / "repo" / "subdir").mkdir(parents=True)
        proc = env.proc
        proc.mkdir(parents=True)
        (proc / "81").mkdir()
        os.symlink(scene / "repo" / "subdir", proc / "81" / "cwd")
        plan = env.plan(keep=1)
        self.assertEqual(env.action(plan, "preflight", "pf-deep"), "keep",
                         "cwd 在受管现场深层子目录也必须保护该现场顶层")
        env.apply(plan)
        self.assertTrue(scene.exists(), "被 cwd 深层占用的现场不得被删除")

    def test_fd_deep_inside_release_snapshot_keeps_release(self):
        """fd 打开旧包快照深层文件时，旧包顶层也必须保留。"""
        env = self.env
        env.release("v-old", revision=REV_A)
        env.release("v-cur", revision=REV_B)
        env.deploy(env.root / "releases" / "v-cur")
        target = (env.root / "releases" / "v-old" / "snapshot" / "etc"
                  / "server.json")
        self.assertTrue(target.is_file(), "前置：快照内应有 etc/server.json")
        proc = env.proc
        proc.mkdir(parents=True)
        (proc / "82").mkdir()
        (proc / "82" / "fd").mkdir()
        os.symlink(target, proc / "82" / "fd" / "5")
        plan = env.plan(keep=1)
        self.assertEqual(env.action(plan, "release", "v-old"), "keep",
                         "fd 在旧包快照深层也必须保护该旧包顶层")
        env.apply(plan)
        self.assertTrue((env.root / "releases" / "v-old").exists())

    def test_cwd_nested_same_name_releases_beyond_depth_keeps_release(self):
        """嵌套同名目录（含内层同名 releases、超过 8 级）时，仍按相对安装根
        的前两段保护真实目标顶层；内层同名结构不得顶替身份。"""
        env = self.env
        env.release("v-old", revision=REV_A)
        env.release("v-cur", revision=REV_B)
        env.deploy(env.root / "releases" / "v-cur")
        deep = (env.root / "releases" / "v-old" / "snapshot" / "repo"
                / "releases" / "inner" / "a" / "b" / "c" / "d" / "e" / "f")
        deep.mkdir(parents=True)
        proc = env.proc
        proc.mkdir(parents=True)
        (proc / "84").mkdir()
        os.symlink(deep, proc / "84" / "cwd")
        plan = env.plan(keep=1)
        self.assertEqual(env.action(plan, "release", "v-old"), "keep",
                         "深于 8 级且含内层同名 releases 的真实目标仍必须保护")
        self.assertEqual(env.action(plan, "release", "v-cur"), "keep")
        env.apply(plan)
        self.assertTrue((env.root / "releases" / "v-old").exists())

    def test_cwd_outside_managed_tree_does_not_protect_idle_scene(self):
        """cwd 在 releases/preflight 之外的深层目录不得保护空闲受管现场。"""
        env = self.env
        scene = env.managed("pf-idle", firstseen_hours=25)
        other = env.base / "elsewhere" / "deep"
        other.mkdir(parents=True)
        proc = env.proc
        proc.mkdir(parents=True)
        (proc / "83").mkdir()
        os.symlink(other, proc / "83" / "cwd")
        plan = env.plan(keep=1)
        self.assertEqual(env.action(plan, "preflight", "pf-idle"), "reclaim",
                         "无关占用不得粗暴保护空闲受管现场")

    def _plan_with_read_failure(self, fail_predicate, setup=None):
        """mock Path.read_text：命中 fail_predicate 的文件读取抛 OSError。"""
        env = self.env
        env.release("v-old", revision=REV_A)
        env.release("v-cur", revision=REV_B)
        env.deploy(env.root / "releases" / "v-cur")
        if setup is not None:
            setup(env)
        real_read_text = Path.read_text

        def fake_read_text(self, *a, **k):
            if fail_predicate(self):
                raise OSError(13, "simulated unreadable reference file")
            return real_read_text(self, *a, **k)

        with mock.patch.object(Path, "read_text", fake_read_text):
            plan = env.plan(keep=1)
        return env, plan

    @staticmethod
    def _is_relevant_ref_file(p):
        name = p.name
        parent = p.parent.name
        return (name in mod.APP_ETC
                or bool(mod.UNIT_NAME.fullmatch(name))
                or (name.endswith(".conf") and parent.endswith(".service.d")
                    and bool(mod.UNIT_NAME.fullmatch(parent[:-len(".d")]))))

    def test_unreadable_config_reference_keeps_conservatively(self):
        """现役 APP_ETC 应用配置读不到时不得静默跳过继续删除：整体保守
        保留 + 有界脱敏诊断，不误报清理成功。"""
        env, plan = self._plan_with_read_failure(
            lambda p: p.name in mod.APP_ETC)
        self.assertIsNotNone(plan.aborted,
                             "相关配置读取失败不得静默跳过")
        self.assertIn("reference scan blocked", plan.aborted)
        self.assertIn("unreadable", plan.aborted)
        self.assertLessEqual(len(plan.aborted), mod.REASON_LIMIT + 64,
                             "诊断必须有界")
        self.assertEqual(env.action(plan, "release", "v-old"), "keep")
        self.assertEqual(env.action(plan, "release", "v-cur"), "keep")
        env.apply(plan)
        self.assertTrue((env.root / "releases" / "v-old").exists())
        self.assertTrue((env.root / "releases" / "v-cur").exists(),
                        "不确定范围时不得误报清理成功")

    def test_unit_dir_iterdir_failure_aborts_with_sanitized_diagnostic(self):
        """unit 目录 iterdir 失败（如权限）同样中止，诊断脱敏：只含文件名与
        异常类型，不含绝对路径；不能用 glob 吞掉权限错误。"""
        env = self.env
        env.release("v-old", revision=REV_A)
        env.release("v-cur", revision=REV_B)
        env.deploy(env.root / "releases" / "v-cur")
        env.unit("server", env.root / "releases" / "v-cur")
        real_iterdir = Path.iterdir

        def fake_iterdir(self, *a, **k):
            if self == Path(env.unit_dir):
                raise PermissionError(13, f"simulated {self}")
            return real_iterdir(self, *a, **k)

        with mock.patch.object(Path, "iterdir", fake_iterdir):
            plan = env.plan(keep=1)
        self.assertIsNotNone(plan.aborted, "unit 目录列举失败不得静默跳过")
        self.assertIn("reference scan blocked", plan.aborted)
        self.assertIn("PermissionError", plan.aborted)
        self.assertNotIn(str(env.root), plan.aborted,
                         "诊断不得泄露绝对路径")
        self.assertEqual(env.action(plan, "release", "v-old"), "keep")
        self.assertEqual(env.action(plan, "release", "v-cur"), "keep")

    def test_unreadable_snapshot_dropin_reference_keeps_conservatively(self):
        """快照内三角色 unit drop-in 读不到时同样保守保留。"""
        def setup(env):
            drop = (env.root / "releases" / "v-old" / "snapshot" / "units"
                    / "clickvibe-standalone-server.service.d")
            drop.mkdir(parents=True)
            (drop / "override.conf").write_text(
                f"[Service]\nEnvironment=CV_OLD={env.root}/releases/v-old\n")
        env, plan = self._plan_with_read_failure(
            lambda p: p.name == "override.conf"
            and p.parent.name.endswith(".service.d"), setup=setup)
        self.assertIsNotNone(plan.aborted,
                             "快照 drop-in 读取失败不得静默跳过")
        self.assertEqual(env.action(plan, "release", "v-old"), "keep")
        env.apply(plan)
        self.assertTrue((env.root / "releases" / "v-old").exists())

    def test_unreadable_unrelated_file_does_not_block_reclaim(self):
        """无关文件读不到不计入：不得因无关文件失败而阻断回收。"""
        env, plan = self._plan_with_read_failure(
            lambda p: p.name == "unrelated.conf",
            setup=lambda env: (env.root / "etc" / "unrelated.conf").write_text(
                f"x={env.root}/releases/v-old\n"))
        self.assertIsNone(plan.aborted, "无关文件不得阻断回收")
        self.assertEqual(env.action(plan, "release", "v-old"), "reclaim",
                         "无关文件中的引用不计入保护")

    def test_unmarked_stage_matching_running_image_does_not_block_reclaim(self):
        env = self.env
        env.release("v-old", revision=REV_A)
        env.release("v-cur", revision=REV_B)
        env.deploy(env.root / "releases" / "v-cur")
        legacy = env.stage("legacy-old", revision=REV_C)   # 旧未标记但清单可核对
        plan = env.plan(keep=1, running=env.running("legacy-old", "server"))
        self.assertIsNone(plan.aborted,
                          "在用映像可证实对应旧保留源时不得永久阻断回收")
        self.assertEqual(env.action(plan, "release", "legacy-old"), "keep")
        self.assertEqual(env.action(plan, "release", "v-old"), "reclaim")

    def test_forged_empty_complete_marker_never_reclaims(self):
        env = self.env
        scene = env.managed("pf-forged", firstseen_hours=25)
        (scene / mod.COMPLETE).write_text("")   # 伪造空 .complete
        plan = env.plan(keep=1)
        self.assertEqual(env.action(plan, "preflight", "pf-forged"), "keep",
                         "伪造空 .complete 不得直接删除受管现场")
        env.apply(plan)
        self.assertTrue(scene.exists())

    def test_reactivated_scene_resets_firstseen(self):
        env = self.env
        scene = env.managed("pf-react", firstseen_hours=25)
        handle = os.open(scene / ".lock", os.O_RDONLY)
        try:
            fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
            plan = env.plan()
            self.assertEqual(env.action(plan, "preflight", "pf-react"), "keep")
            self.assertFalse((scene / mod.FIRSTSEEN).exists(),
                             "首次无人持锁早于后来再次活动：必须重置")
        finally:
            os.close(handle)
        plan2 = env.plan()
        self.assertEqual(env.action(plan2, "preflight", "pf-react"), "keep",
                         "刚停的现场不得立即删除")
        self.assertTrue((scene / mod.FIRSTSEEN).exists())

    def test_journal_entries_with_invalid_targets_are_ignored(self):
        env = self.env
        env.release("v-old", revision=REV_A)
        env.release("v-cur", revision=REV_B)
        env.deploy(env.root / "releases" / "v-cur")
        st = os.stat(env.root / "releases" / "v-old")
        bad = [{"parent": "releases", "target": "v-old",
                "dev": st.st_dev, "ino": st.st_ino},          # 真实 stage 名：非法目标
               {"parent": "releases", "target": ".gc-purge-ZZZZ",
                "dev": st.st_dev, "ino": st.st_ino},          # 随机名格式不符
               {"parent": "releases", "target": ".gc-purge-0123456789abcdef"},
               {"parent": "elsewhere", "target": ".gc-purge-0123456789abcdef",
                "dev": 1, "ino": 1}]
        mod.atomic_write_json(env.root / "releases" / mod.JOURNAL, bad)
        result = env.apply(env.plan(keep=1, protect=("v-old",)))
        self.assertTrue((env.root / "releases" / "v-old").exists(),
                        "恢复日志不得用于删除真实 stage")
        self.assertEqual(result.failed, [])
        remaining = {e.get("target") for e in
                     json.loads((env.root / "releases" / mod.JOURNAL).read_text())}
        self.assertIn("v-old", remaining, "非法记录保守保留供人工核对")

    def test_preflight_done_refuses_when_switch_lock_held(self):
        env = self.env
        report = env.base / "ev.txt"
        report.write_text("evidence")
        scene = env.managed("pf-swlock")
        handle = os.open(env.root / "switch.lock", os.O_WRONLY | os.O_CREAT, 0o600)
        try:
            fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
            rc, msg = mod.preflight_done(env.root, scene, evidence_file=report)
            self.assertNotEqual(rc, 0)
            self.assertIn("switch.lock", msg)
        finally:
            os.close(handle)
        self.assertTrue(scene.exists())

    def test_cli_accepts_default_unit_dir_and_path_args(self):
        env = self.env
        env.release("v1", revision=REV_A)
        proc = self.run_cli(env, "gc", "--dry-run")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        proc = self.run_cli(env, "gc", "--dry-run",
                            "--unit-dir", str(env.unit_dir))
        self.assertEqual(proc.returncode, 0, proc.stderr)


if __name__ == "__main__":
    unittest.main(verbosity=2)
