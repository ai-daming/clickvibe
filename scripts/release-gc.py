#!/usr/bin/env python3
"""release-gc.py — ClickVibe standalone 安装的历史发布与预检现场回收。

原则（对应 #598）：
- 只回收有可证明的「成功 + 无引用」证据的对象；不按目录年龄、名称或 mtime
  猜测。成功时间取标记中的 success_at 事件时间，不依赖目录 mtime。
- 名称不证明归属：不扫描删除 .trash-* / .gc-purge-*。回收前先原子写一条
  回收记录（.gc-journal.json：根、父目录、唯一随机目标名、源目录 dev+ino），
  再同父改名、删除；中断后只续清匹配记录且身份（dev+ino）相符的垃圾，不覆盖
  同名目标；无记录的未知目录一律保留。
- 保留集 = 在用版本 ∪ 最近 3 个成功版本（CLI 不可调低）。在用证据按角色匹配
  「最新已验证且完整」的实际部署来源：当前 bin 与运行映像（Linux /proc/PID/exe，
  含旧 Team 的 (deleted)）各自归属到含该角色摘要的最新已验证发布；保留混合来
  源、旧 Team 与回退链。识别为 clickvibe 的进程映像读取失败不静默忽略，整体
  保守中止。活动 cwd / fd 占用的目录保留。
- 保留集严格核对：marker 的 root、revision、manifest、bin 摘要与实际文件完全
  一致，且 success_at 可解析；损坏、清单重写后不匹配、成功时间不明的发布保留
  且不占名额。
- 预检现场只有带 .gc-owner.json（root、现场名，由部署流程建立）的受管现场才
  管理。中断时长从「首次观察到无人持锁」的 .gc-firstseen 起算 ≥ 24 小时；回收
  时持有现场独占锁直到删除完成，锁打开失败保留。preflight-done 必须持现场锁
  且归档真实外部证据文件后才能删现场，不接受「默认完成」代替证据。
- 实际删除全部受 switch.lock 保护；releases/preflight 父目录不得是 symlink；
  项、快照、标记与清单资产不越界，保护外部文件。
- 每次实际 gc 向 #597 只读上报 storage/deploy.json；失败原因脱敏有界。
- 不提供生产 restore 子命令；恢复实现仅保留在测试文件验证可恢复性。
"""
import argparse
import datetime
import fcntl
import hashlib
import json
import os
import re
import secrets
import shutil
import stat
import subprocess
import sys
import tempfile
from pathlib import Path

KEEP = 3                      # 保留的最近成功版本数，CLI 不可调低
MARK = ".verified.json"
JOURNAL = ".gc-journal.json"  # 回收记录（同父目录一份，原子写）
OWNER = ".gc-owner.json"      # 预检现场归属文件（部署流程建立）
FIRSTSEEN = ".gc-firstseen"   # 首次观察到中断现场无人持锁的时间
COMPLETE = ".complete"        # 仅由 preflight-done（带证据）写入
IDLE_SECONDS = 24 * 3600      # 中断的受管预检现场自首次发现起至少 24 小时
EXCLUDE_ETC = {"clickvibe-proxy.yaml"}   # 永不快照、永不恢复
# 引用匹配指向 releases/<name> 目录本身：JSON 字符串值、环境变量行尾或
# 带尾斜杠的文件路径均可；不把 releases/<name><后续字符>（如更长目录名）
# 误匹配为引用。
UNIT_REF = re.compile(r"releases/([A-Za-z0-9._-]+)(?![A-Za-z0-9._-])")
REASON_LIMIT = 200
TS_FMT = "%Y-%m-%dT%H:%M:%S.%fZ"   # UTC 带微秒，同秒内顺序由微秒稳定区分
TS_FMT_LEGACY = "%Y-%m-%dT%H:%M:%SZ"
UNIT_NAME = re.compile(r"clickvibe-standalone-(server|runner|intake)\.service\Z")
PURGE_NAME = re.compile(r"\.gc-purge-[0-9a-f]{16}\Z")
ROLE_PROG = re.compile(r"clickvibe-(server|runner|intake)\Z")
# etc/ 只快照三个角色的应用配置与 Ubuntu 部署的真实环境文件；其余文件
# （含无关应用的配置）一律不进快照，代理 yaml 永不快照。
APP_ETC = {"server.json", "runner.json", "intake.json",
           "common.env", "worker.env", "socket.env",
           "console.env", "intake.env"}


def sha256_file(path):
    with open(path, "rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def dir_size(path):
    total = 0
    for base, dirs, files in os.walk(path):
        total += os.lstat(base).st_size
        for name in dirs + files:
            try:
                total += os.lstat(os.path.join(base, name)).st_size
            except OSError:
                pass
    return total


def atomic_write_json(path, obj):
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp = tempfile.mkstemp(dir=str(path.parent), prefix=path.name + ".tmp-")
    try:
        with os.fdopen(fd, "w") as stream:
            json.dump(obj, stream, ensure_ascii=False, sort_keys=True)
        os.replace(tmp, path)
    except BaseException:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


def load_json(path):
    try:
        return json.loads(Path(path).read_text())
    except (OSError, ValueError):
        return None


def utc_now():
    return datetime.datetime.now(datetime.timezone.utc).strftime(TS_FMT)


def parse_ts(text):
    """UTC 时间戳解析；结果按 UTC 折算，不用本地时区的 naive .timestamp()。"""
    if not isinstance(text, str):
        return None
    for fmt in (TS_FMT, TS_FMT_LEGACY):
        try:
            return (datetime.datetime.strptime(text, fmt)
                    .replace(tzinfo=datetime.timezone.utc).timestamp())
        except ValueError:
            continue
    return None


def bounded(text, limit=REASON_LIMIT):
    text = " ".join(str(text).split())
    return text if len(text) <= limit else text[:limit - 1] + "…"


# ---------------------------------------------------------------- 清单核对

def verify_manifest(stage, require_console=True):
    """核对 stage 的 SHA256SUMS 与 REVISION，返回 (hashes, revision)。

    与部署技能 standalone.py 的 read_stage 同口径；任一不符、资产为 symlink
    或清单损坏（含解析 ValueError）即抛 RuntimeError，调用方一律保守处理。
    """
    sums = stage / "SHA256SUMS"
    if sums.is_symlink() or not sums.is_file():
        raise RuntimeError("missing SHA256SUMS")
    hashes = {}
    try:
        for line in sums.read_text().splitlines():
            if not line.strip():
                continue
            parts = line.split()
            if len(parts) != 2:
                raise RuntimeError("malformed SHA256SUMS")
            sha, name = parts
            if Path(name).name != name:
                raise RuntimeError("invalid release asset " + name)
            asset = stage / name
            if asset.is_symlink() or not asset.is_file() or sha256_file(asset) != sha:
                raise RuntimeError("asset mismatch " + name)
            hashes[name] = sha
    except OSError as exc:
        raise RuntimeError("manifest unreadable: " + str(exc))
    for required in (("REVISION", "CONSOLE") if require_console else ("REVISION",)):
        if required not in hashes:
            raise RuntimeError("incomplete release metadata: missing " + required)
    try:
        revision = (stage / "REVISION").read_text().strip()
    except OSError as exc:
        raise RuntimeError("REVISION unreadable: " + str(exc))
    if not revision:
        raise RuntimeError("stage REVISION is empty")
    return hashes, revision


def extra_entries(stage, hashes):
    allowed = set(hashes) | {"SHA256SUMS", "REVISION", MARK, "snapshot", JOURNAL}
    return [entry.name for entry in stage.iterdir() if entry.name not in allowed]


# ---------------------------------------------------------------- 标记与快照

def marker_dict(stage, root, hashes, revision, pair=None):
    roles = sorted(name[len("clickvibe-"):] for name in hashes
                   if name.startswith("clickvibe-"))
    if not roles:
        raise RuntimeError("marker requires at least one clickvibe program")
    data = {
        "revision": revision,
        "manifest": sha256_file(stage / "SHA256SUMS"),
        "roles": roles,
        "bin": {name: sha for name, sha in hashes.items()
                if name.startswith("clickvibe-")},
        "root": str(root),
    }
    if pair is not None:
        data["pair"] = pair   # 混合发布的实际启用组合与配套 stage 关联
    return data


def success_ts(marker):
    return parse_ts(marker.get("success_at"))


def read_marker(stage, root=None):
    """读取完整有效的 marker；root 不符、marker 为 symlink、success_at 缺失/
    不可解析 → None。"""
    if (stage / MARK).is_symlink():
        return None
    data = load_json(stage / MARK)
    if not isinstance(data, dict):
        return None
    for key in ("revision", "manifest", "roles", "bin", "root", "success_at"):
        if key not in data:
            return None
    if root is not None and data["root"] != str(root):
        return None
    if success_ts(data) is None:
        return None
    return data


def marker_matches_files(stage, root, marker):
    """严格核对 marker 与按重算 marker_dict 的各字段完全一致（root/revision/
    manifest/roles/bin 摘要）；不信任 marker 自称的任意 bin 键。root 为 None 时
    跳过安装根比对（迁移恢复场景，旧根由恢复流程改写）。"""
    if stage.is_symlink() or not stage.is_dir():
        return False
    try:
        hashes, revision = verify_manifest(stage, require_console=False)
        expected = marker_dict(stage, root, hashes, revision)
    except RuntimeError:
        return False
    if root is None:
        expected.pop("root", None)
    pair = marker.get("pair")
    core = {k: v for k, v in marker.items() if k != "success_at"}
    if root is None:
        # 迁移恢复场景：两侧同时排除 root，避免旧安装根比对必然失败。
        core.pop("root", None)
        expected.pop("root", None)
    if pair is not None:
        # pair 是部署事实，不随本 stage 文件重算；但记录必须格式合法，且在
        # 已知安装根时其 manifest 摘要仍须与配套 stage 的 SHA256SUMS 相符。
        if not (isinstance(pair, dict)
                and isinstance(pair.get("stage"), str)
                and isinstance(pair.get("manifest"), str)
                and isinstance(pair.get("roles"), dict)
                and re.fullmatch(r"[A-Za-z0-9._-]+", pair.get("stage") or "")):
            return False
        expected["pair"] = pair
        if root is not None:
            pdir = root / "releases" / pair["stage"]
            try:
                if pdir.is_symlink() \
                        or sha256_file(pdir / "SHA256SUMS") != pair["manifest"]:
                    return False
            except OSError:
                return False
    if core != expected or not expected["bin"]:
        return False
    if extra_entries(stage, hashes):
        return False
    for name, sha in expected["bin"].items():
        f = stage / name
        try:
            if f.is_symlink() or not f.is_file() or sha256_file(f) != sha:
                return False
        except OSError:
            return False
    return True


def snapshot_stage(stage, root, unit_dir=None):
    """快照该成功版本的应用配置（etc/ 白名单，保留权限）与
    clickvibe-standalone-{server,runner,intake}.service 及其 .d/*.conf。
    在独立临时目录写完后原子改名为 snapshot；已有快照（含 symlink）一律
    拒绝，不沿链接、不覆盖。任一必要备份读写失败抛 RuntimeError（报告后
    不标记、保留现场、停止清理），不静默吞掉。"""
    snap = stage / "snapshot"
    if snap.is_symlink() or snap.exists():
        raise RuntimeError("snapshot already exists; refusing to overwrite or follow it")
    tmp = stage / ("snapshot.tmp-" + secrets.token_hex(8))
    try:
        (tmp / "etc").mkdir(parents=True)
        os.chmod(tmp, 0o700)   # 备份目录仅本人可访问
        etc = root / "etc"
        if etc.is_dir() and not etc.is_symlink():
            for name in sorted(APP_ETC):
                entry = etc / name
                if entry.is_symlink() or not entry.is_file():
                    continue
                shutil.copy2(entry, tmp / "etc" / name)   # copy2 保留权限
        if unit_dir is not None:
            unit_dir = Path(unit_dir)
            if unit_dir.is_dir() and not unit_dir.is_symlink():
                (tmp / "units").mkdir()
                for entry in sorted(unit_dir.iterdir()):
                    if entry.is_symlink():
                        continue
                    name = entry.name
                    if entry.is_file() and UNIT_NAME.fullmatch(name):
                        shutil.copy2(entry, tmp / "units" / name)
                    elif entry.is_dir() and name.endswith(".service.d") \
                            and UNIT_NAME.fullmatch(name[:-len(".d")]):
                        dest = tmp / "units" / name
                        dest.mkdir()
                        for conf in sorted(entry.glob("*.conf")):
                            if conf.is_symlink() or not conf.is_file():
                                continue
                            shutil.copy2(conf, dest / conf.name)
        os.rename(tmp, snap)   # 同目录原子落地
    except OSError as exc:
        shutil.rmtree(tmp, ignore_errors=True)
        raise RuntimeError("snapshot backup failed: " + bounded(exc))


def mark_verified(stage, root, unit_dir=None, manifest_hash=None, pair=None):
    """将 stage 标记为成功版本并快照匹配配置/unit；幂等（不重置 success_at）。

    混合发布时 pair 记录实际启用组合与配套 stage（相对名、主清单摘要、
    各角色实际版本来源）。已有验证记录且仅 pair 关联更新时，保留旧快照与
    原成功时间，仅原子更新 marker；其余差异一律拒绝，不覆盖旧快照。
    """
    hashes, revision = verify_manifest(stage, require_console=False)
    digest = sha256_file(stage / "SHA256SUMS")
    if manifest_hash is not None and manifest_hash != digest:
        raise RuntimeError("manifest differs from --manifest")
    core = marker_dict(stage, root, hashes, revision, pair=pair)
    existing = read_marker(stage)
    old_core = ({k: v for k, v in existing.items() if k != "success_at"}
                if existing else None)
    if old_core == core:
        return existing
    marker = dict(core, success_at=utc_now())
    if existing:
        base_old = {k: v for k, v in old_core.items() if k != "pair"}
        base_new = {k: v for k, v in core.items() if k != "pair"}
        snap = stage / "snapshot"
        if base_old != base_new or snap.is_symlink() or not snap.is_dir():
            raise RuntimeError("marker differs from existing record; refusing "
                               "to overwrite a verified snapshot")
        marker["success_at"] = existing["success_at"]   # 保留原快照与成功时间
    else:
        snapshot_stage(stage, root, unit_dir)
    atomic_write_json(stage / MARK, marker)
    return marker


# ---------------------------------------------------------------- 运行映像与占用

def proc_images(root, proc_root="/proc"):
    """扫描 Linux /proc/PID/exe，返回属于本安装根的 [(程序名, 摘要)]；
    不可用/不完整返回 None。

    归属按 /proc/PID/exe 链接指向的真实完整路径判断：剥离末尾 " (deleted)"
    后必须位于本安装根内（bin/、releases/ 等）；不按程序名猜测——同一用户
    另一套同名安装的进程不得被当成这里的服务。摘要仍通过 /proc/PID/exe
    打开读取，热升级存活的旧 Team 映像（链接带 " (deleted)"）也能核对。
    无法确定归属却疑似本产品服务（exe 链接读不到但 comm 表明是 clickvibe）、
    或已识别为本安装的映像读取失败时，一律保守返回 None，不静默忽略。
    """
    root_real = os.path.realpath(root)
    root_prefix = root_real + os.sep
    proc = Path(proc_root)
    if not proc.is_dir():
        return None
    images = []
    for entry in sorted(proc.iterdir()):
        if not entry.name.isdigit():
            continue
        try:
            exe_link = os.readlink(entry / "exe")
        except OSError:
            try:
                name = (entry / "comm").read_text().strip()
            except OSError:
                name = ""
            if ROLE_PROG.fullmatch(name):
                return None   # 无法确定归属却疑似本产品服务：保守中止
            continue
        path_text = exe_link.replace(" (deleted)", "")
        real = os.path.realpath(path_text)
        if real != root_real and not real.startswith(root_prefix):
            continue   # 其他安装或无关进程：不归属本安装
        name = Path(path_text).name
        if not ROLE_PROG.fullmatch(name):
            continue
        try:
            images.append((name, sha256_file(entry / "exe")))
        except OSError:
            return None       # 已识别为本安装的映像读取失败不能静默忽略
    return images


MANAGED_PARENTS = {"releases", "preflight"}


def occupied_dirs(proc_root="/proc", install_root=None):
    """收集所有进程 cwd / fd 指向的目录身份集合 {(dev, ino)}。

    除目标目录本身外，install_root 给定时按真实路径相对安装根的前两段判定
    受管顶层：真实路径位于 <install_root>/releases/<名>/… 或
    <install_root>/preflight/<名>/… 之下时，该受管顶层对象视为被占用。
    否则 cwd=<root>/preflight/pf/repo/subdir 或 fd=<root>/releases/v/snapshot/
    etc/server.json 的空闲受管现场/旧包会被误删。不遍历安装全树，
    不做有界向上猜测，也不保护安装根外的同名结构。
    """
    root = Path(proc_root)
    occupied = set()
    if not root.is_dir():
        return occupied
    for entry in sorted(root.iterdir()):
        if not entry.name.isdigit():
            continue
        links = [entry / "cwd"]
        fd_dir = entry / "fd"
        try:
            if fd_dir.is_dir():
                links += sorted(fd_dir.iterdir())   # Linux 下常 PermissionError：不中断
        except OSError:
            pass
        for link in links:
            try:
                st = os.stat(link)
            except OSError:
                continue
            try:
                real = os.path.realpath(os.readlink(link))
            except OSError:
                real = None
            if stat.S_ISDIR(st.st_mode):
                occupied.add((st.st_dev, st.st_ino))
            else:
                # 打开的文件或子目录：占用其所在目录（不局限正好打开根目录句柄）。
                try:
                    pst = os.stat(os.path.dirname(os.readlink(link)))
                    if stat.S_ISDIR(pst.st_mode):
                        occupied.add((pst.st_dev, pst.st_ino))
                except OSError:
                    pass
            if real and install_root is not None:
                _add_managed_top(real, stat.S_ISDIR(st.st_mode),
                                 occupied, install_root)
    return occupied


def _add_managed_top(real, is_dir, occupied, install_root):
    """真实路径相对 install_root 的前两段为 releases|preflight/<名> 时，
    把对应受管顶层目录的身份加入 occupied；根外或非受管父目录不保护任何
    东西，不向上猜测目录名。"""
    p = Path(real)
    if not is_dir:
        p = p.parent
    try:
        rel = p.relative_to(install_root)
    except ValueError:
        return
    if len(rel.parts) < 2 or rel.parts[0] not in MANAGED_PARENTS:
        return
    top = Path(install_root) / rel.parts[0] / rel.parts[1]
    try:
        pst = os.stat(top)
        if stat.S_ISDIR(pst.st_mode):
            occupied.add((pst.st_dev, pst.st_ino))
    except OSError:
        pass


def lock_state(path):
    """None=锁打开失败（保守保留）；True=被持有；False=空闲。"""
    try:
        fd = os.open(path, os.O_RDONLY)
    except OSError:
        return None
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except OSError:
        os.close(fd)
        return True
    fcntl.flock(fd, fcntl.LOCK_UN)
    os.close(fd)
    return False


def acquire_lock(path):
    try:
        fd = os.open(path, os.O_RDONLY)
    except OSError:
        return None
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except OSError:
        os.close(fd)
        return None
    return fd


# ---------------------------------------------------------------- 回收记录

def journal_add(base, rec):
    entries = load_json(Path(base) / JOURNAL) or []
    entries.append(rec)
    atomic_write_json(Path(base) / JOURNAL, entries)


def journal_drop(base, target):
    entries = load_json(Path(base) / JOURNAL) or []
    entries = [e for e in entries if e.get("target") != target]
    atomic_write_json(Path(base) / JOURNAL, entries)


def resume_journal(base, result):
    """只续清匹配记录且身份（dev+ino）相符的垃圾；身份不符或无记录的目录保留。"""
    base = Path(base)
    label = base.name
    for rec in load_json(base / JOURNAL) or []:
        if not isinstance(rec, dict) or rec.get("parent") != base.name:
            continue
        target_name = rec.get("target")
        # 恢复日志校验：随机目标名格式、dev/ino 类型齐全才可续清；
        # 非法记录保守保留，绝不用于删除真实 stage 或证据。
        if (not isinstance(target_name, str) or not PURGE_NAME.fullmatch(target_name)
                or not isinstance(rec.get("dev"), int)
                or not isinstance(rec.get("ino"), int)):
            continue
        target = base / target_name
        if target.parent != base:
            journal_drop(base, target_name)
            continue
        try:
            st = target.stat()
        except OSError:
            journal_drop(base, target_name)   # 已删完，收记录
            continue
        if target.is_symlink() or not stat.S_ISDIR(st.st_mode):
            result.failed.append((f"{label}/{target_name}", "record target type mismatch",
                                  "kept; journal target is not a directory"))
            continue
        if (st.st_dev, st.st_ino) != (rec.get("dev"), rec.get("ino")):
            result.failed.append((f"{label}/{target.name}", "identity mismatch",
                                  "kept; record does not match this directory"))
            continue   # 身份不符：绝不删除，也保留记录供人工核对
        size = dir_size(target)
        try:
            shutil.rmtree(target)
        except OSError as exc:
            result.failed.append((f"{label}/{target.name}", bounded(exc),
                                  "moved to purge target, retry next run"))
            result.reclaimable += size
            continue
        journal_drop(base, rec.get("target"))
        result.reclaimed.append(f"{label}/{target.name}")
        result.freed += size


def reclaim_object(base, name):
    """原子写回收记录 → 同父改名到唯一随机目标 → 删除。返回 (size, ok)。"""
    base = Path(base)
    src = base / name
    st = os.stat(src)          # rename 不变 dev+ino，作为后续身份凭据
    target = ".gc-purge-" + secrets.token_hex(8)
    journal_add(base, {"parent": base.name, "target": target,
                       "dev": st.st_dev, "ino": st.st_ino})
    os.replace(src, base / target)
    size = dir_size(base / target)
    try:
        shutil.rmtree(base / target)
    except OSError:
        return size, False     # 记录保留，下一次运行续收
    journal_drop(base, target)
    return size, True


# ---------------------------------------------------------------- 计划

class Item:
    def __init__(self, kind, name, action, reason):
        self.kind, self.name, self.action, self.reason = kind, name, action, reason

    def __repr__(self):
        return f"Item({self.kind}/{self.name}:{self.action})"


class Plan:
    def __init__(self, items, aborted=None):
        self.items, self.aborted = items, aborted

    def item(self, kind, name):
        for it in self.items:
            if it.kind == kind and it.name == name:
                return it
        raise KeyError(f"{kind}/{name}")


def _refs_from_file(path):
    """读取一个相关文件并抽取 releases/<名> 引用；读取失败绝不能静默
    跳过（否则可能误删被引用对象），保守抛出有界脱敏诊断。"""
    try:
        text = Path(path).read_text()
    except (OSError, UnicodeDecodeError) as exc:
        # 只报文件名与异常类型：原始异常消息可能含绝对路径，不得外泄。
        raise RuntimeError("unreadable clickvibe reference file "
                           + Path(path).name + " ("
                           + type(exc).__name__ + ")") from None
    return set(UNIT_REF.findall(text))


def unit_reference_names(paths):
    """只认实际三角色 unit 与其 drop-in（<unit>.service.d/*.conf）；
    无关文件不计。相关文件读取失败 → RuntimeError（保守保护）。"""
    names = set()
    for path in paths:
        base = Path(path) if path is not None else None
        if base is None or base.is_symlink() or not base.is_dir():
            continue
        try:
            units = sorted(base.iterdir())
        except OSError as exc:
            raise RuntimeError("unreadable clickvibe reference directory "
                               + base.name + " (" + type(exc).__name__ + ")") from None
        for unit in units:
            if unit.is_symlink():
                continue
            if unit.is_file() and UNIT_NAME.fullmatch(unit.name):
                names.update(_refs_from_file(unit))
            elif unit.is_dir() and unit.name.endswith(".service.d") \
                    and UNIT_NAME.fullmatch(unit.name[:-len(".d")]):
                try:
                    confs = sorted(unit.iterdir())
                except OSError as exc:
                    raise RuntimeError("unreadable clickvibe reference directory "
                                       + unit.name + " ("
                                       + type(exc).__name__ + ")") from None
                for conf in confs:
                    if conf.is_symlink() or not conf.is_file() \
                            or not conf.name.endswith(".conf"):
                        continue
                    names.update(_refs_from_file(conf))
    return names


def config_reference_names(etc_dir):
    """应用配置（etc/ 白名单文件）中 releases/<名>/ 的引用；不扫无关文件。
    相关文件读取失败 → RuntimeError（保守保护），不静默跳过。"""
    names = set()
    etc = Path(etc_dir)
    if etc.is_symlink() or not etc.is_dir():
        return names
    for name in sorted(APP_ETC):
        entry = etc / name
        if entry.is_symlink() or not entry.is_file():
            continue
        names.update(_refs_from_file(entry))
    return names


def classify_release(entry, root):
    """返回 (status, marker)；status ∈ verified/unmarked。严格核对 marker 与实际
    文件一致且成功时间可解析；任一不符 → unmarked（保留、不占名额）。"""
    if entry.is_symlink() or not entry.is_dir():
        return "unmarked", None
    if entry.name.startswith("."):
        return "unmarked", None   # 记录目标、未知隐藏目录：名称不证明归属
    marker = read_marker(entry, root)
    if marker is None or not marker_matches_files(entry, root, marker):
        return "unmarked", None
    return "verified", marker


def build_plan(root, *, running=(), protect=(), unit_dir=None, keep=KEEP,
               record_firstseen=True, proc_root="/proc"):
    """构建回收计划。running: [(程序名, 摘要)]、返回该列表的 callable、
    或 None（未知→保守中止）。"""
    root = Path(root)
    if callable(running):
        running = running()
    items = []
    aborted = None

    for sub in ("releases", "preflight"):
        base = root / sub
        if base.is_symlink():
            aborted = f"{sub}/ parent directory is a symlink; conservative keep"
    releases_dir = root / "releases"
    entries = sorted(releases_dir.iterdir()) if (releases_dir.is_dir()
                                                 and not releases_dir.is_symlink()) else []
    verified = []
    unmarked = []
    entry_names = set()
    for entry in entries:
        entry_names.add(entry.name)
        status, marker = classify_release(entry, root)
        if status == "unmarked":
            unmarked.append((entry.name, entry))
            reason = ("staging (dev/runner candidate, no success evidence)"
                      if entry.name.startswith(("dev-", "runner-config-"))
                      else "unmarked or marker/manifest mismatch; kept conservatively")
            items.append(Item("release", entry.name, "keep", reason))
        else:
            verified.append((entry.name, marker))

    ranked = sorted(verified, key=lambda it: (-success_ts(it[1]), it[0]))
    keep_names = set()
    if aborted is None and running is None:
        aborted = "running images unavailable (procfs); conservative keep"
    if aborted is None:
        # 在用证据按角色匹配「最新已验证且完整」的实际部署来源：
        # 当前 bin 与每个运行映像各自归属到含该角色摘要的最新已验证发布。
        # 无法归属到已验证发布时，若能证实对应某个未标记但清单实际匹配的
        # 旧保留源，则只保留该源，不永久阻断其余回收。
        def newest_source(prog, sha):
            for name, marker in ranked:
                if marker["bin"].get(prog) == sha:
                    return name
            return None

        def unmarked_sources(prog, sha):
            hits = []
            for name, entry in unmarked:
                if entry.is_symlink() or not entry.is_dir():
                    continue
                try:
                    hashes, _rev = verify_manifest(entry, require_console=False)
                except (RuntimeError, OSError):
                    continue
                if hashes.get(prog) == sha:
                    hits.append(name)
            return hits

        bin_dir = root / "bin"
        digests = []
        if bin_dir.is_dir():
            for prog in sorted(bin_dir.iterdir()):
                if prog.is_symlink() or not ROLE_PROG.fullmatch(prog.name):
                    continue   # 只核对三角色程序；clickvibe-proxy 等不参与
                try:
                    digests.append((prog.name, sha256_file(prog)))
                except OSError:
                    aborted = "installed bin image unreadable; conservative keep"
                    break
        if aborted is None:
            for prog, sha in digests + list(running):
                hit = newest_source(prog, sha)
                if hit is not None:
                    keep_names.add(hit)
                    continue
                alts = unmarked_sources(prog, sha)
                if alts:
                    keep_names.update(alts)
                    continue
                aborted = ("unrecognized running or installed image: "
                           + prog + "; conservative keep")
                break
    if aborted is None:
        # 引用扫描只做一次：当前 unit 目录与各已验证发布的快照 unit，加上
        # 现役 etc/ 与各已验证发布快照 etc/ 的应用配置白名单文件（只扫
        # APP_ETC 白名单，不扫无关文件）。
        refs = set()
        try:
            refs = set(unit_reference_names([unit_dir]))
            refs.update(unit_reference_names(
                [releases_dir / name / "snapshot" / "units" for name, _m in verified]))
            refs.update(config_reference_names(root / "etc"))
            for name, _m in verified:
                refs.update(config_reference_names(
                    releases_dir / name / "snapshot" / "etc"))
        except RuntimeError as exc:
            # 相关引用文件读不到时范围不确定：整体保守保留，绝不误报清理成功。
            aborted = "reference scan blocked: " + str(exc)
            refs = set()
    if aborted is None:
        keep_names.update(n for n in refs if n in entry_names)
        for pinned in protect:
            if pinned not in entry_names:
                raise ValueError("protect target does not exist: " + pinned)
            keep_names.add(pinned)
        keep_names.update(name for name, _m in ranked[:keep])
        # 混合版本组合关联：保留 Runner（或主）版本时必须保留其记录的
        # 配套 stage，即使相邻版本哈希相同。
        changed = True
        while changed:
            changed = False
            for name, marker in verified:
                if name not in keep_names:
                    continue
                p = marker.get("pair")
                if (isinstance(p, dict) and p.get("stage") in entry_names
                        and p["stage"] not in keep_names):
                    keep_names.add(p["stage"])
                    changed = True

    bin_shas = set()
    if (root / "bin").is_dir():
        for p in (root / "bin").glob("clickvibe-*"):
            if not p.is_symlink() and ROLE_PROG.fullmatch(p.name):
                try:
                    bin_shas.add(sha256_file(p))
                except OSError:
                    pass
    run_shas = {sha for _n, sha in (running or ())}
    occupied = occupied_dirs(proc_root, install_root=root.resolve())
    for name, marker in verified:
        if name in keep_names:
            attr = []
            marker_shas = set(marker["bin"].values())
            if aborted is None:
                if marker_shas & bin_shas:
                    attr.append("current bin image")
                if marker_shas & run_shas:
                    attr.append("running image")
                if name in refs:
                    attr.append("reference (unit/config)")
                if name in set(protect or ()):
                    attr.append("protected by flag")
            items.append(Item("release", name, "keep",
                              bounded("keep: " + (", ".join(attr) or "recent success"))))
        else:
            try:
                st = os.stat(releases_dir / name)
                if (st.st_dev, st.st_ino) in occupied:
                    items.append(Item("release", name, "keep",
                                      "occupied by a live process (cwd/fd)"))
                    continue
            except OSError:
                pass
            action = "keep" if aborted else "reclaim"
            reason = ("aborted: " + aborted) if aborted else \
                     "verified success beyond keep set, no references"
            items.append(Item("release", name, action, reason))

    # preflight 现场：只有带有效归属文件的受管现场才管理。
    preflight_dir = root / "preflight"
    if preflight_dir.is_dir() and not preflight_dir.is_symlink():
        for entry in sorted(preflight_dir.iterdir()):
            if entry.is_symlink() or not entry.is_dir():
                items.append(Item("preflight", entry.name, "keep",
                                  "not a managed scene"))
                continue
            if entry.name.startswith(".evidence-"):
                items.append(Item("preflight", entry.name, "keep",
                                  "retained acceptance evidence"))
                continue
            owner = load_json(entry / OWNER)
            if not (isinstance(owner, dict) and owner.get("root") == str(root)
                    and owner.get("scene") == entry.name):
                items.append(Item("preflight", entry.name, "keep",
                                  "unmanaged scene; kept conservatively"))
                continue
            state = lock_state(entry / ".lock")
            if state is not False:
                # 首次无人持锁早于后来再次活动：重置 firstseen，不能刚停就删。
                if state and record_firstseen and (entry / FIRSTSEEN).exists():
                    try:
                        (entry / FIRSTSEEN).unlink()
                    except OSError:
                        pass
                items.append(Item("preflight", entry.name, "keep",
                                  "active lock held" if state else
                                  "scene lock unavailable; kept conservatively"))
                continue
            occ = False
            try:
                st = os.stat(entry)
                occ = (st.st_dev, st.st_ino) in occupied
            except OSError:
                pass
            if occ:
                items.append(Item("preflight", entry.name, "keep",
                                  "occupied by a live process (cwd/fd)"))
                continue
            if (entry / COMPLETE).exists():
                if complete_valid(entry):
                    # .complete 只由 preflight-done（持锁 + 归档真实证据）写入。
                    items.append(Item("preflight", entry.name, "reclaim",
                                      "managed completed with archived evidence"))
                else:
                    items.append(Item("preflight", entry.name, "keep",
                                      "completion marker not backed by archived "
                                      "evidence; kept conservatively"))
                continue
            firstseen = entry / FIRSTSEEN
            data = load_json(firstseen)
            ts = parse_ts(data.get("at")) if isinstance(data, dict) else None
            if ts is None:
                if record_firstseen:
                    try:
                        atomic_write_json(firstseen, {"at": utc_now()})
                    except OSError:
                        pass
                items.append(Item("preflight", entry.name, "keep",
                                  "interrupted scene first observed now; idle < 24h"))
                continue
            idle = max(0, datetime.datetime.now(datetime.timezone.utc).timestamp() - ts)
            if idle >= IDLE_SECONDS:
                items.append(Item("preflight", entry.name, "reclaim",
                                  "interrupted scene idle >= 24h since first observed"))
            else:
                items.append(Item("preflight", entry.name, "keep",
                                  "interrupted scene, idle < 24h"))
    return Plan(items, aborted)


def render_report(plan, dry_run=False):
    lines = []
    for it in plan.items:
        lines.append(f"{it.kind}/{it.name}: {it.action} ({it.reason})")
    if plan.aborted:
        lines.append(f"aborted: {plan.aborted}")
    lines.append(("dry-run: no changes" if dry_run else
                  f"planned reclaim={sum(1 for i in plan.items if i.action == 'reclaim')}"
                  f" keep={sum(1 for i in plan.items if i.action == 'keep')}"))
    return "\n".join(lines)


class Result:
    def __init__(self):
        self.reclaimed = []
        self.failed = []
        self.freed = 0
        self.reclaimable = 0


def apply_plan(root, plan):
    """执行回收：续清记录内垃圾 → 逐项记录后改名删除。失败保留现场可续收。"""
    root = Path(root)
    result = Result()
    for sub in ("releases", "preflight"):
        base = root / sub
        if base.is_dir() and not base.is_symlink():
            resume_journal(base, result)
    for it in plan.items:
        if it.action != "reclaim":
            continue
        sub = "releases" if it.kind == "release" else "preflight"
        base = root / sub
        if base.is_symlink() or not base.is_dir():
            continue
        src = base / it.name
        if src.parent != base or src.is_symlink() or not src.is_dir():
            continue   # 已消失或越界：跳过
        lock_fd = None
        if it.kind == "preflight":
            # 持有现场独占锁直到删除完成；打开失败保留。
            lock_fd = acquire_lock(src / ".lock")
            if lock_fd is None:
                result.failed.append((f"{sub}/{it.name}", "scene lock unavailable",
                                      "kept; retry next run"))
                continue
        try:
            try:
                size, ok = reclaim_object(base, it.name)
            except OSError as exc:
                result.failed.append((f"{sub}/{it.name}", bounded(exc),
                                      "retry next run"))
                result.reclaimable += dir_size(src) if src.exists() else 0
                continue
        finally:
            if lock_fd is not None:
                os.close(lock_fd)
        if ok:
            result.reclaimed.append(f"{sub}/{it.name}")
            result.freed += size
        else:
            result.failed.append((f"{sub}/{it.name}", "delete interrupted",
                                  "moved to purge target, retry next run"))
            result.reclaimable += size
    return result


# ---------------------------------------------------------------- 上报 #597

def write_report(root, *, freed, reclaimable, had_failure, reason):
    """按 etc/server.json 的绝对 data_dir 原子写入 storage/deploy.json。"""
    try:
        cfg = load_json(Path(root) / "etc" / "server.json")
        data_dir = (cfg or {}).get("data_dir")
        if not data_dir or not os.path.isabs(data_dir):
            return
        storage = Path(data_dir) / "storage"
        prior = load_json(storage / "deploy.json") or {}
        failures = int(prior.get("consecutive_failures") or 0)

        failures = failures + 1 if had_failure else 0
        atomic_write_json(storage / "deploy.json", {
            "at": utc_now(),
            "freed_bytes": int(freed),
            "reclaimable_bytes": None if reclaimable is None else int(reclaimable),
            "consecutive_failures": failures,
            "reason": sanitize(reason, root),
        })
    except (OSError, ValueError):
        pass


# ---------------------------------------------------------------- 预检收尾

def complete_valid(scene):
    """场景 .complete 必须是 preflight-done 写入的 JSON（含可解析时间与已归档
    证据目录名）；伪造空文件不触发回收。"""
    if (scene / COMPLETE).is_symlink():
        return False
    data = load_json(scene / COMPLETE)
    if not (isinstance(data, dict) and parse_ts(data.get("at")) is not None):
        return False
    name = data.get("evidence_dir")
    # 实际证据目录名 .evidence-<现场>-<UTC> 含冒号，必须允许。
    if not isinstance(name, str) or not re.fullmatch(r"\.evidence-[A-Za-z0-9._:-]+", name):
        return False
    evidence = scene.parent / name
    return evidence.is_dir() and not evidence.is_symlink()


def scene_owner_ok(scene, root):
    owner = load_json(scene / OWNER)
    return (isinstance(owner, dict) and owner.get("root") == str(root)
            and owner.get("scene") == scene.name)


def preflight_done(root, scene, evidence=None, evidence_file=None):
    """预检完成：持现场锁、归档指定证据文件后删除临时现场。

    必须提供真实外部证据文件（--evidence-file）；不接受「默认完成」代替证据。
    证据只归档指定文件到 .evidence-<现场>-<时间>/，不做整目录改名。删除经
    回收记录保护，可中断续收。
    """
    root, scene = Path(root), Path(scene)
    if evidence_file is None:
        return 2, "refuse: --evidence-file (real external evidence) is required"
    if ".." in scene.parts:
        return 2, "refuse path traversal"
    efile = Path(evidence_file)
    if efile.is_symlink() or not efile.is_file():
        return 2, "evidence file is not a readable regular file: " + str(efile)
    managed = root / "preflight"
    if managed.is_symlink():
        return 2, "preflight parent directory is a symlink; refuse"
    if not scene.exists():
        return 0, "scene already removed; nothing to do"
    try:
        resolved = scene.resolve(strict=True)
        if resolved.parent != managed.resolve() or resolved == managed.resolve():
            return 2, "scene is outside this install's preflight directory"
    except OSError as exc:
        return 2, bounded(exc)
    if scene.is_symlink() or not scene.is_dir():
        return 2, "not a managed preflight scene directory"
    if scene.name.startswith((".evidence-", ".gc-purge-")):
        return 2, "not a live preflight scene"
    if not scene_owner_ok(scene, root):
        return 2, "scene has no valid ownership record; not recognized as managed"
    if complete_valid(scene):
        return 0, "already completed; nothing to do"
    # 预检完成必须同持 switch.lock 与现场独占锁；任一不可得则拒绝。
    try:
        switch_fd = os.open(root / "switch.lock", os.O_RDWR | os.O_CREAT, 0o600)
    except OSError:
        return 3, "switch.lock unavailable; refuse to finish"
    try:
        try:
            fcntl.flock(switch_fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except OSError:
            return 3, "switch.lock is actively held; refuse to finish"
        try:
            lock = scene / ".lock"
            lock_fd = acquire_lock(lock)
            if lock_fd is None:
                return 3, "scene lock is actively held or unavailable; refuse to finish"
            try:
                evidence_dir = root / "preflight" / f".evidence-{scene.name}-{utc_now()}"
                try:
                    evidence_dir.mkdir(parents=True)
                    shutil.copyfile(efile, evidence_dir / efile.name)
                    atomic_write_json(evidence_dir / COMPLETE,
                                      {"at": utc_now(), "evidence": evidence or "preflight "
                                       "completed", "source": bounded(str(efile))})
                    atomic_write_json(scene / COMPLETE,
                                      {"at": utc_now(), "evidence": evidence or "preflight "
                                       "completed", "evidence_dir": evidence_dir.name})
                except OSError as exc:
                    return 4, bounded(exc)
                try:
                    _size, ok = reclaim_object(root / "preflight", scene.name)
                except OSError as exc:
                    return 4, bounded(exc)
                if not ok:
                    return 4, "scene moved to purge target; resume next gc run"
            finally:
                os.close(lock_fd)
        finally:
            fcntl.flock(switch_fd, fcntl.LOCK_UN)
    finally:
        os.close(switch_fd)
    return 0, f"evidence archived at {evidence_dir.name}; temp scene removed"


# ---------------------------------------------------------------- 总入口

# ---------------------------------------------------------------- 探针接入
class ProbeError(RuntimeError):
    """探针不可用/超时/结果损坏：脱敏、有界上报，可独立重试 gc。"""


def sanitize(text, root):
    """脱敏有界：不泄漏安装根与 HOME 路径，截断到单行有界长度。"""
    text = bounded(text)
    return text.replace(str(root), "<root>").replace(str(Path.home()), "~")


def managed_stage(root, stage):
    """候选 stage 必须是受管 releases/ 下的真实目录（非链接）。"""
    stage = Path(stage)
    if stage.is_symlink() or not stage.is_dir():
        raise ProbeError("candidate stage must be a real directory")
    if (root / "releases").is_symlink():
        raise ProbeError("releases parent directory is a symlink; refuse")
    try:
        base = (root / "releases").resolve()
        resolved = stage.resolve(strict=True)
    except OSError:
        raise ProbeError("candidate stage is not resolvable")
    if resolved.parent != base:
        raise ProbeError("candidate stage is outside the managed releases/ directory")
    return stage


def run_probe(root, probe, verify_stage, manifest, runner_stage, runner_manifest):
    """用 sys.executable 以真实 CLI 参数调用部署技能探针，解析其验证结果。"""
    probe = Path(probe)
    if probe.is_symlink() or not probe.is_file() or not os.access(probe, os.R_OK):
        raise ProbeError("probe is not a readable regular file")
    cmd = [sys.executable, str(probe), "--verify", str(verify_stage),
           "--manifest", manifest]
    if runner_stage:
        cmd += ["--runner-stage", str(runner_stage), "--runner-manifest",
                runner_manifest]
    try:
        proc = subprocess.run(cmd, capture_output=True, text=True, timeout=120)
    except subprocess.TimeoutExpired:
        raise ProbeError("probe timed out after 120s; retry gc independently")
    except OSError as exc:
        raise ProbeError("probe unavailable: " + sanitize(exc, root))
    if proc.returncode != 0:
        # 非零退出时不回传子进程任意 stdout/stderr，只报告阶段与退出码。
        raise ProbeError("probe failed at stage verification with exit "
                         + str(proc.returncode) + "; no mark, no reclaim")
    lines = [l for l in (proc.stdout or "").splitlines() if l.strip()]
    if not lines:
        raise ProbeError("probe produced no verification result")
    try:
        data = json.loads(lines[-1])   # 末行是验证结果（首行为只读 inventory）
    except ValueError:
        raise ProbeError("probe result data is corrupt (not JSON)")
    if not isinstance(data, dict):
        raise ProbeError("probe result data is corrupt")
    return data


def gc(root, *, verify_stage=None, manifest=None, runner_stage=None,
       runner_manifest=None, probe=None, protect=(), unit_dir=None,
       dry_run=False, running=None, keep=KEEP):
    """持 switch.lock 执行一次 gc；返回退出码。

    verify_stage 模式先用 sys.executable 以真实 CLI 参数调用部署技能探针
    （standalone.py --verify ...），探针成功且结果（revision、console matched、
    runner_revision）与本地清单、stage 文件、bin/ 逐一核对通过，才标记成功
    版本并快照实际安装组合；失败绝不清理、不切换。混合升级：主组（server 与
    启用的 intake）按主清单，独立 runner 按次清单，两者都要标记并备份。
    运行映像读取发生在持锁之后（running 传 callable 时）。
    """
    root = Path(root)
    dry = dry_run
    lock_fd = None
    if dry:
        try:
            lock_fd = os.open(root / "switch.lock", os.O_RDONLY)
        except OSError:
            lock_fd = None   # dry run 绝不创建任何文件
    else:
        lock_fd = os.open(root / "switch.lock", os.O_WRONLY | os.O_CREAT, 0o600)
    if lock_fd is not None:
        try:
            fcntl.flock(lock_fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except OSError:
            print("error: switch.lock is actively held; gc aborted", file=sys.stderr)
            return 3

    try:
        if verify_stage is not None:
            if not manifest or not probe:
                print("error: --verify-stage requires --manifest and --probe",
                      file=sys.stderr)
                return 2
            try:
                verify_stage = managed_stage(root, verify_stage)
                if runner_stage:
                    runner_stage = managed_stage(root, runner_stage)
            except ProbeError as exc:
                print("error: " + str(exc), file=sys.stderr)
                return 2
            try:
                result = run_probe(root, probe, verify_stage, manifest,
                                   runner_stage, runner_manifest)
            except ProbeError as exc:
                print("error: probe unavailable or failed; no mark, no reclaim: "
                      + str(exc), file=sys.stderr)
                return 2
            try:
                hashes, revision = verify_manifest(verify_stage)
                runner_hashes = None
                if runner_stage:
                    runner_hashes, runner_revision = verify_manifest(
                        runner_stage, require_console=False)
            except RuntimeError as exc:
                print("error: candidate check failed: " + bounded(exc), file=sys.stderr)
                return 2
            if result.get("revision") != revision or result.get("console") != "matched":
                print("error: probe result does not match the local candidate "
                      "(revision/console); no mark, no reclaim", file=sys.stderr)
                return 2
            if runner_stage and result.get("runner_revision") != runner_revision:
                print("error: probe result runner_revision differs from the runner "
                      "candidate; no mark, no reclaim", file=sys.stderr)
                return 2
            # 磁盘映像核对：未混合时 runner 也按主清单核对；混合升级时主组
            # 按主清单、runner 按次清单分开核对。两份 digest 全部通过才标记。
            digest_main = sha256_file(verify_stage / "SHA256SUMS")
            digest_runner = (sha256_file(runner_stage / "SHA256SUMS")
                             if runner_stage else None)
            # 写任何标记之前，先明确核对传入的 manifest/runner-manifest 参数
            # 与实际两份 SHA256SUMS 摘要一致；不一致绝不标记。
            if digest_main != manifest or (runner_stage and digest_runner != runner_manifest):
                print("error: --manifest/--runner-manifest does not match the "
                      "stage SHA256SUMS; no mark, no reclaim", file=sys.stderr)
                return 2
            intake_enabled = bool((load_json(root / "etc" / "server.json") or {})
                                  .get("intake"))
            runner_pair = None
            if runner_stage:
                # 只让新 Runner marker 记录实际启用组合与配套主 stage（主组
                # server 与启用的 intake 来自主 stage，runner 来自独立
                # runner stage；这些 stage 可能都是全量包，bin/ 资产不代表
                # 实际启用组合）。不双向强绑：主版本未变、连续升级独立
                # Runner 不拒绝后续 Runner；主 stage 旧快照不改写。
                combo = {"server": verify_stage.name,
                         "runner": runner_stage.name}
                if intake_enabled:
                    combo["intake"] = verify_stage.name
                runner_pair = {"stage": verify_stage.name,
                               "manifest": digest_main, "roles": combo}
                # 写任何标记之前，先核对既有 Runner marker 记录的配套主
                # stage 与主清单摘要；关联不同主清单时拒绝，不部分标记。
                prior = read_marker(runner_stage, root)
                old_pair = prior.get("pair") if isinstance(prior, dict) else None
                if (isinstance(old_pair, dict)
                        and (old_pair.get("stage") != runner_pair["stage"]
                             or old_pair.get("manifest") != runner_pair["manifest"])):
                    print("error: existing runner marker records a different "
                          "paired main manifest; no mark, no reclaim",
                          file=sys.stderr)
                    return 2
            names = [n for n in hashes if n.startswith("clickvibe-")]
            if runner_stage:
                checks = [(hashes, n) for n in names if n != "clickvibe-runner"]
                checks.append((runner_hashes, "clickvibe-runner"))
            else:
                checks = [(hashes, n) for n in names]
            bin_dir = root / "bin"
            for source, name in checks:
                installed = bin_dir / name
                if name == "clickvibe-intake" and not intake_enabled \
                        and not installed.exists():
                    continue   # Intake 未启用且无磁盘映像：允许缺席
                try:
                    match = installed.is_file() and sha256_file(installed) == source.get(name)
                except OSError:
                    match = False
                if not match:
                    print(f"error: bin/{name} does not match the verified candidate",
                          file=sys.stderr)
                    return 2
            if dry:
                # dry-run 无论任何组合不写不改。
                plan = build_plan(root, running=running, protect=protect,
                                  unit_dir=unit_dir, keep=keep,
                                  record_firstseen=False)
                print(render_report(plan, dry_run=True))
                return 0
            try:
                marker = mark_verified(verify_stage, root, unit_dir=unit_dir,
                                       manifest_hash=manifest)
                if runner_stage:
                    mark_verified(runner_stage, root, unit_dir=unit_dir,
                                  manifest_hash=runner_manifest,
                                  pair=runner_pair)
            except RuntimeError as exc:
                print("error: verify succeeded but backup (mark/snapshot) failed: "
                      + bounded(exc) + "; retry gc independently", file=sys.stderr)
                return 4
            print(f"marked success revision {marker['revision']} ({verify_stage})"
                  + (f" with runner {runner_revision} ({runner_stage})" if runner_stage else ""))
        else:
            marker = None

        plan = build_plan(root, running=running, protect=protect,
                          unit_dir=unit_dir, keep=keep,
                          record_firstseen=not dry)
        print(render_report(plan, dry_run=dry))
        if dry:
            return 0
        if plan.aborted:
            # 保护集未知计为受阻而非成功：连续失败计数递增，可重试。
            write_report(root, freed=0, reclaimable=None, had_failure=True,
                         reason="aborted: " + plan.aborted)
            return 0
        result = apply_plan(root, plan)
        parts = []
        if result.failed:
            for label, exc, note in result.failed:
                scope = label.split("/")[0]
                parts.append(f"{scope}: {note} ({exc})")
        reason = "; ".join(parts) if parts else "ok"
        write_report(root, freed=result.freed, reclaimable=result.reclaimable,
                     had_failure=bool(result.failed), reason=reason)
        print(f"reclaimed={len(result.reclaimed)} freed_bytes={result.freed} "
              f"failed={len(result.failed)}")
        return 0
    finally:
        if lock_fd is not None:
            os.close(lock_fd)   # 释放 switch.lock


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", type=Path,
                        default=Path.home() / ".local" / "clickvibe",
                        help="install root (default ~/.local/clickvibe)")
    sub = parser.add_subparsers(dest="cmd", required=True)
    g = sub.add_parser("gc", help="reclaim history (optionally after verify)")
    g.add_argument("--dry-run", action="store_true")
    g.add_argument("--protect", action="append", default=[],
                   help="pin a release directory by exact name")
    g.add_argument("--unit-dir", type=Path,
                   default=Path.home() / ".config" / "systemd" / "user",
                   help="systemd user unit directory "
                        "(default ~/.config/systemd/user)")
    g.add_argument("--verify-stage", type=Path, help="release directory just verified")
    g.add_argument("--manifest", help="sha256 of the stage SHA256SUMS")
    g.add_argument("--runner-stage", type=Path,
                   help="runner-only release directory (paired)")
    g.add_argument("--runner-manifest", help="sha256 of the runner SHA256SUMS")
    g.add_argument("--probe", type=Path, help="path to the deploy skill's standalone.py")
    d = sub.add_parser("preflight-done", help="archive evidence and drop the scene")
    d.add_argument("scene", type=Path)
    d.add_argument("--evidence", default=None, help="short evidence note")
    d.add_argument("--evidence-file", type=Path, required=True,
                   help="real external evidence file to archive")
    args = parser.parse_args(argv)
    root = Path(args.root)
    if args.cmd == "preflight-done":
        rc, msg = preflight_done(root, args.scene, evidence=args.evidence,
                                 evidence_file=args.evidence_file)
        print(msg)
        return rc
    if bool(args.verify_stage) != bool(args.manifest):
        print("error: --verify-stage/--manifest must be given together", file=sys.stderr)
        return 2
    if bool(args.runner_stage) != bool(args.runner_manifest):
        print("error: --runner-stage/--runner-manifest must be given together",
              file=sys.stderr)
        return 2
    # 运行映像以 callable 传入（按传入 root 判定归属），读取发生在持锁之后；
    # unit 目录明确传入 gc。
    return gc(root, verify_stage=args.verify_stage, manifest=args.manifest,
              runner_stage=args.runner_stage, runner_manifest=args.runner_manifest,
              probe=args.probe, protect=tuple(args.protect),
              unit_dir=args.unit_dir,
              dry_run=args.dry_run, running=lambda: proc_images(root))


if __name__ == "__main__":
    sys.exit(main())
