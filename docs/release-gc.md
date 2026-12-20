# release-gc：发布与预检现场自动回收

`scripts/release-gc.py` 维护 `~/.local/clickvibe/` 的历史发布包与预检现场，
对应 Issue #598。所有写入仅限：`releases/`、`preflight/`、`switch.lock`，以及
按 `etc/server.json` 的绝对 `data_dir` 原子写入的 `storage/deploy.json`（#597
只读上报）。绝不触碰 `etc/clickvibe-proxy.yaml`、`state/proxy/`、业务状态、
外部备份与验收证据。新发布的构建产物不得与外部备份（`backup/` 等）或历史
stage 混放在同一发布目录；旧包中的 `backup/` 等历史内容按未知目录保守保留。

## 保留规则（不按年龄、名称或 mtime 猜测）

- 只回收有可证明「成功 + 无引用」证据的对象：
  - **已验证发布**：存在完整有效的 `.verified.json`（revision、manifest、
    roles、bin 摘要、安装根、`success_at` 事件时间），且与按
    `marker_dict` **重算的各字段完全相等**——root、revision、manifest 摘要、
    roles、每个 bin 摘要逐一核对，不信任 marker 自称的任意 bin 键；无清单
    外内容；空 bin（无 clickvibe 程序）直接拒绝。损坏、清单被重写后与记录
    不符、成功时间（`success_at`）缺失或不可解析的发布一律保留，且**不占
    「最近 3 个成功版本」名额**。marker、清单资产、快照一律不接受 symlink。
  - **保留集** = 在用证据 ∪ 最近 **3** 个成功版本（CLI 不可调低）。排名按
    marker 中的 `success_at` 事件时间（UTC 带微秒，`%Y-%m-%dT%H:%M:%S.%fZ`；
    解析按 UTC 折算，不用本地时区的 naive `.timestamp()`），同一秒内按微秒
    稳定排序，再按名称决序；不依赖目录/文件 mtime；重复验证已匹配的发布
    不重置成功时间、不重复计数。
  - **在用证据按角色匹配「最新已验证且完整」的实际部署来源**：当前 `bin/`
    程序摘要与每个运行映像摘要（Linux 按 `/proc/PID/exe` 读内容，含旧 Team
    热升级存活的 `(deleted)` 映像；归属按 exe 链接指向的真实完整路径判断，
    剥离末尾 `(deleted)` 后必须位于本安装根内，同一用户另一套同名安装的
    进程不归属本安装；已识别为本安装的映像读取失败不静默忽略，整体保守
    中止；`/proc/PID/fd` 的 PermissionError 不中断扫描）各自
    归属到**含该角色摘要的最新**已验证发布。运行摘要无法归属到任何已验证
    发布时，若能证实对应某个**未标记但清单实际匹配**的旧保留源，只保留该源
    （不永久阻断其余回收）；完全无法识别才整体保守中止。当前实际混合来源、
    旧 Team 独有映像的来源与 unit/快照 unit 的 `releases/<名>/` 引用（回退链）
    均保留。引用匹配指向 `releases/<名>` 目录本身：JSON 字符串值、环境变量
    行尾或带尾斜杠的文件路径均可，不匹配更长目录名的前缀。运行映像读取
    发生在持 `switch.lock` 之后；只检查
    `clickvibe-server/runner/intake`，不扫描代理程序。
  - **活动占用保护**：任何进程（含旧 Team）的 cwd、fd 指向的目录，**以及
    被打开文件/子目录所在的目录**，无论发布还是预检现场，一律保留。
- **一律保留、不占名额**：任何未标记 stage（`dev-*`、`runner-config-*`）、
  marker/清单核对失败、symlink、未知目录；旧未标记预检现场；`.evidence-*`
  证据目录。父目录 `releases/`、`preflight/` 为 symlink 时整体保守中止。
  **名称不证明归属：绝不扫描删除 `.trash-*` 或其他按名称命名的目录**。

## 快照范围（备份实际安装匹配组合）

`mark_verified` 只快照真实 clickvibe 内容（etc/ 白名单，严禁全目录扫描后
抄写无关文件）：

- `etc/` 下的指定应用配置：`server.json`、`runner.json`、`intake.json` 与
  Ubuntu 真实部署的 `common.env`、`worker.env`、`socket.env`、`console.env`、
  `intake.env`（**用 `copy2` 保留权限**；其余文件与
  `etc/clickvibe-proxy.yaml` 一律不进快照；`etc/` 本身为软链时
  不沿链接读外部）。
- `~/.config/systemd/user/`（`--unit-dir`，默认
  `~/.config/systemd/user`）下的
  `clickvibe-standalone-{server,runner,intake}.service` 及其
  `.d/*.conf` drop-in——常规 ExecStart 为 `bin/` 的 unit 同样快照；
  非 clickvibe 的 unit、无关文件与代理一律不进快照。

混合升级（主组 server 与启用的 intake 按主清单，独立 runner 按次清单）
在 verify 成功后**两个 stage 都写各自 marker 并各自快照**；实际启用组合
（各角色实际版本来源、配套主 stage 相对路径与主清单摘要）只记录在
Runner marker 的 `pair` 上，不双向强绑：主版本未变、连续升级独立 Runner
不拒绝后续 Runner，主 stage 旧有验证快照不覆盖；保留 Runner 版本时经
`pair` 关联保留配套主 stage（即使相邻版本哈希相同）。不把 runner 记入主
清单不含它的 marker。

快照在**独立临时目录写完后同目录原子改名为 `snapshot/`**（权限 `0700`，
仅本人可访问）；已有快照（含 symlink）一律拒绝，不沿链接、不覆盖。任何
必要备份读写失败都会报告且**不标记、保留现场、停止清理**（退出码 4）。

## 回收记录（.gc-journal.json）：先记录、再改名、后删除

每次回收一个已核实的可回收对象（发布或预检现场）：

1. 在同父目录的 `.gc-journal.json` 中**原子追加一条记录**：父目录、唯一随机
   目标名（`.gc-purge-<16 位十六进制>`）、源目录的 `dev+ino`。
2. 同父 `rename` 到该唯一目标（rename 不变 `dev+ino`，作为身份凭据）。
3. 删除目标目录，成功后从记录中移除该条。

续清时逐条校验恢复日志：父目录、随机目标名格式、`dev+ino` 类型与身份、
目标类型必须为目录；**任一不符（含日志目标写着真实 stage 名）一律不删**，
非法/身份不符记录保留供人工核对；无记录的未知目录一律保留，不覆盖同名
目标。删除失败（如目录被部分占用）保留现场与记录，计入失败上报，下一次
运行续收。所有实际删除都在 `switch.lock` 保护下执行。

## 预检现场：归属文件 + firstseen + 独占锁

- **归属文件** `.gc-owner.json` 由部署流程在创建现场时建立（现场唯一归属凭
  据，`.lock` 文件本身不是归属证据）：

  ```json
  {"root": "/home/user/.local/clickvibe", "scene": "pf-20260301-abc",
   "created_at": "2026-03-01T08:00:00.000000Z"}
  ```

  无有效归属文件（root 不符、现场名不符或缺失）的目录是**未管理现场**，
  即使无人持锁也保留。
- **中断时长**从 `.gc-firstseen`（gc 首次观察到该现场无人持锁时原子写入）起
  算 ≥ 24 小时才可回收；mtime 老化不算空闲。若首次无人持锁早于后来再次
  活动（观察到锁被持有），**重置 firstseen**——刚停的现场不得立即删除。
- 回收时**持有现场 `.lock` 的独占 flock 直到删除完成**；锁打开失败（文件缺
  失或不可打开）一律保留。
- `.complete` 只由 `preflight-done` 写入且必须是 JSON（可解析时间 +
  `evidence_dir` 指向已归档证据目录）。**伪造空 `.complete` 不触发回收**：
  有完成标记但无证据背书的受管现场保守保留；合法完成的现场立即回收。

## 命令

```sh
# 部署验证成功后的自动清理（探针 = 部署技能 standalone.py；用 sys.executable 调用）
python3 <安装树>/scripts/release-gc.py --root "$HOME/.local/clickvibe" gc \
  --verify-stage "$HOME/.local/clickvibe/releases/<候选>" \
  --manifest <候选 SHA256SUMS 的 sha256> \
  [--runner-stage <独立 runner 候选> --runner-manifest <runner SHA256SUMS 的 sha256>] \
  [--unit-dir ~/.config/systemd/user] \
  --probe <部署技能>/scripts/standalone.py

# 单独清理（不切换、不验证；可独立重试）
python3 scripts/release-gc.py gc [--dry-run] [--protect NAME]... [--unit-dir DIR]

# 预检收尾：同持 switch.lock + 现场锁，归档指定证据文件并移除临时现场
python3 scripts/release-gc.py preflight-done <preflight 现场> \
  --evidence-file <验收证据文件> [--evidence 说明]
```

`--verify-stage` 流程：持 `switch.lock` → 候选 stage 必须是受管 `releases/`
下的真实目录（非链接；runner 候选同）→ 用 `sys.executable` 以真实 CLI 参数
调用探针 `standalone.py --verify DIR --manifest HASH [--runner-stage ...
--runner-manifest ...]`（120s 超时；探针只要求是**可读普通文件**，可读不
可执行的 `.py` 同样可用，因为由 `python3` 调用）→ 探针退出 0 **且**其验证
结果 JSON 含
`revision`、`console: "matched"`（提供 runner 候选时还须含
`runner_revision`）并与本地 `REVISION` 一致 → 本地核对清单、stage 资产与
`bin/` 磁盘映像：**未混合时 runner 也按主清单核对；混合升级时主组按主
清单、runner 按次清单分开核对**，两份 digest 全部通过才标记；Intake 未
启用且无磁盘映像时允许缺席；只核对三角色程序，`clickvibe-proxy` 等
不参与 → 全部通过才标记
成功版本（两个 stage）并快照 → 随后自动清理。

失败分类（互不混淆，均不标记、不切换、不误报成功）：

- **探针失败/不可用**：探针缺失或非可读普通文件（含 symlink）、退出非 0、
  超时、结果 JSON 损坏 → 退出码 2，报告脱敏有界（不泄漏原始 stderr、凭据
  与安装根路径）。
- **探针成功但备份失败**：本地核对通过而标记/快照失败 → 退出码 4，可独立
  重试 gc。
- **清理受阻**：保护集不确定（运行映像不可识别等）→ 整体保守保留，#597
  上报 `reclaimable_bytes: null`，不阻塞已成功部署，可重试。

`--dry-run` 无论任何组合绝不写入任何文件（含 `switch.lock` 与
`.gc-firstseen`），只打印计划。`preflight-done` 只归档**指定的证据文件**到
`.evidence-<现场>-<时间>/`，不做整目录改名；现场删除同样经回收记录保护、
可中断续收。

## 部署接入示例（无人值守）

路径与摘要全部来自本次部署实际传入的 stage、清单摘要与探针路径，不猜日
期、不从远端反算可信摘要。切换流程结束时先释放切换时已持有的
`switch.lock`，再调用 release-gc（CLI 内部自行持 `switch.lock` 完成验证
与清理；失败不回滚部署，可稍后重试）：

```sh
# 部署流程变量（示例）：
#   STAGE=本次验证的主候选目录        MAIN_DIGEST=主 SHA256SUMS 的 sha256
#   RUNNER_STAGE=独立 runner 候选    RUNNER_DIGEST=runner SHA256SUMS 的 sha256
#   PROBE=部署技能 standalone.py 路径（如无独立 runner 候选则省略后两个参数）
# 在 switch 完成并释放 switch.lock 之后：
python3 "$INSTALL/scripts/release-gc.py" --root "$HOME/.local/clickvibe" gc \
  --verify-stage "$STAGE" \
  --manifest "$MAIN_DIGEST" \
  --runner-stage "$RUNNER_STAGE" --runner-manifest "$RUNNER_DIGEST" \
  --probe "$PROBE" \
  || echo "gc failed; deployment itself is unaffected; retry later"
```

预检收尾示例：

```sh
# 预检完成、验收证据文件已生成后：
python3 scripts/release-gc.py --root "$HOME/.local/clickvibe" preflight-done \
  "$HOME/.local/clickvibe/preflight/pf-20260301-abc" \
  --evidence-file /tmp/acceptance-report.txt --evidence "预检验收通过"
# 异常中断的现场无人持锁满 24 小时后由 gc 自动回收；活跃现场持续受保护。
```

## #597 上报

每次**实际** gc 后，按 `etc/server.json` 的 `data_dir`（必须绝对路径）原子写
`storage/deploy.json`：

```json
{"at": "2026-12-20T12:00:00.000000Z", "freed_bytes": 12345,
 "reclaimable_bytes": 0, "consecutive_failures": 0, "reason": "ok"}
```

`reclaimable_bytes` 为剩余可回收量（失败续收现场），中止（保护集未知）时为
`null`，**计为受阻而非成功**（`consecutive_failures` 同样递增）；
`consecutive_failures` 连续失败轮数，成功清零（失败次数可恢复）；`reason`
脱敏（不回传异常原文，不泄漏安装根与 HOME 路径）、有界（≤200 字符），失败
时区分 `releases:` / `preflight:`。dry run、探针失败、锁冲突不上报。无无限
增长日志文件。

## 恢复说明（无生产 restore 子命令）

生产回退逐项手工执行（恢复实现仅存在于 `test_release_gc.py`，供隔离验证
保留包可恢复性）：

1. **确认无切换进行中**：`switch.lock` 未被持有（`flock -n` 探测）；回退期间
   持有 `switch.lock`。Runner 停止领单（`systemctl --user stop
   clickvibe-standalone-runner`），核对在途 Team 已完成或知其将失败，再停
   Server 写入。
2. **选定恢复来源**：单版本按单一保留版本 `releases/<名>` 恢复；混合版本
   按 marker `pair.roles` 留存的版本组合逐项恢复（每个角色程序取自其记录
   的实际来源 stage，保留 Runner 版本时配套主 stage 必须同在）。来源目录
   必须有完整有效且与文件一致的 `.verified.json`（用 `sha256sum -c
   SHA256SUMS` 核对，非 `SHA256SUMS -c`）。
3. 程序逐个**同目录原子替换**（先 `cp releases/<名>/clickvibe-server
   bin/.clickvibe-server.new && mv bin/.clickvibe-server.new
   bin/clickvibe-server`，同目录 `rename` 原子生效）。**禁止
   `cp releases/<名>/clickvibe-* bin/` 这类通配覆盖**——会把 marker 里
   不存在的程序也覆盖进运行目录。
4. 配置逐文件原子替换：取 `releases/<名>/snapshot/etc/` 下与该版本匹配的
   `server.json`、`console.env`、`intake.env` 等，把其中**旧安装根前缀**
   改写为当前安装根后同目录 `mv` 覆盖；`etc/clickvibe-proxy.yaml` 一律保留
   现值，绝不用快照覆盖。
5. unit 逐文件原子替换：`releases/<名>/snapshot/units/` 中该 marker `roles`
   对应的 `clickvibe-standalone-*.service` 及 `.d/*.conf`，旧根前缀改写为
   当前根后同目录 `mv` 放回 `~/.config/systemd/user/`。
6. `systemctl --user daemon-reload` 后按需重启服务；重启前后用部署技能
   `standalone.py`（只读 inventory / `--verify`）核对运行映像摘要与候选一致。
7. 保护代理与业务状态：`state/proxy/`、业务 ledger、工单决策不回写、不被旧
   快照覆盖；回退只影响 `bin/`、`etc/`（代理除外）与 unit 文件。

## 测试

```sh
python3 -B scripts/test_release_gc.py
```

全部在临时目录运行：假安装根、逐版本独立假映像、按真实 CLI 参数解析的假
探针（探针只要求可读普通文件；另含 symlink、坏 revision、缺
runner_revision、垃圾输出、超时注入）、真实 flock、假 `/proc` 树（含
`(deleted)` 映像、cwd/fd 占用、fd PermissionError）；文件删除失败用
`unittest.mock` 模拟 `rmtree` 部分删除后抛错（不依赖 chmod 模拟 root）；
不触真实安装、网络与 systemd。
