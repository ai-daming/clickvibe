# ClickVibe 运维指南

[English](operations.md) · [独立版部署说明](../apps/README.md) · [统一架构](design/standalone.md) · [发布回收](release-gc.md)

面向 Linux（Ubuntu）与 macOS 主机的 ClickVibe 独立运行版（`clickvibe-server`、`clickvibe-runner` 及可选的 `clickvibe-intake`）一线运维经验与排障手册。

---

## 1. Ubuntu AppArmor 与嵌套 `bubblewrap`（`bwrap`）沙箱

### 适用场景

在 Ubuntu 24.04+ 上，`clickvibe-runner` 使用 `/usr/bin/bwrap` 为每个 Team 成员做文件系统写隔离（`--ro-bind / /`，仅放开各自工作区、`TMPDIR` 与产物目录可写）。

- **普通被托管项目**（业务 Web / 后端 / 工具库，其自身测试不会再调用 `bwrap`）：在 Ubuntu 默认 AppArmor 策略下**开箱即用，无需修改宿主机**。
- **自身测试会嵌套调用 `bwrap` 的项目**（例如 ClickVibe 自举开发时的 `internal/team` 与 `integration` 套件，或同类沙箱项目）：在 Worker / Reviewer 沙箱内跑测试时会报错：
  ```text
  bwrap: No permissions to create a new namespace, likely because the kernel does not allow non-privileged user namespaces.
  ```
  宿主机 `dmesg` 可见：
  ```text
  apparmor="DENIED" profile="unpriv_bwrap" capname="sys_admin"
  ```

### 根因

Ubuntu 默认开启 `kernel.apparmor_restrict_unprivileged_userns = 1` 并加载 `/etc/apparmor.d/bwrap-userns-restrict`：

1. Runner 启动的外层 `/usr/bin/bwrap` 命中 `profile bwrap /usr/bin/bwrap`（允许 `userns` 与 `capability`），因此外层沙箱可以正常启动。
2. `bwrap` 执行子进程（Worker）时，规则 `allow pix /** -> &bwrap//&unpriv_bwrap` 会强制给子进程叠加 `unpriv_bwrap`。
3. `unpriv_bwrap` 中写死了 `audit deny capability,`。由于 AppArmor 中 `deny` 规则优先级恒高于 `allow`，在 `/etc/apparmor.d/local/unpriv_bwrap` 追加 `allow capability` **无效**；子进程里再起嵌套 `bwrap` 时，连新 userns 内的 `CAP_SYS_ADMIN` 也会被拒。

### 推荐修法（生产 / 客户主机）

保留全局 `kernel.apparmor_restrict_unprivileged_userns = 1`，仅禁用 `bwrap-userns-restrict` 并为 `/usr/bin/bwrap` 添加极简放行 profile（不再叠加 `unpriv_bwrap`）：

```bash
sudo sh -c 'mkdir -p /etc/apparmor.d/disable \
  && ln -sf /etc/apparmor.d/bwrap-userns-restrict /etc/apparmor.d/disable/ \
  && apparmor_parser -R /etc/apparmor.d/bwrap-userns-restrict \
  && printf "abi <abi/4.0>,\ninclude <tunables/global>\n\nprofile bwrap /usr/bin/bwrap flags=(unconfined) {\n  userns,\n}\n" > /etc/apparmor.d/bwrap \
  && apparmor_parser -r /etc/apparmor.d/bwrap'
```

用两层嵌套 `bwrap` 验证：

```bash
bwrap --ro-bind / / --dev /dev --proc /proc --unshare-user --unshare-pid -- \
  bwrap --ro-bind / / --dev /dev --proc /proc --unshare-user --unshare-pid -- true \
  && echo "NESTED_BWRAP_OK"
```

**为何推荐给客户环境使用：**
- 保留宿主机对其他所有非特权程序的全局 `userns` 安全限制，易于通过安全审计。
- 嵌套 `bwrap` 依然受外层沙箱的只读 `/` 挂载和普通用户权限约束，无法突破写隔离边界。
- 禁用软链与 `/etc/apparmor.d/bwrap` 均为独立路径，不受 `apt upgrade apparmor` 覆盖。
- 回滚简单：删除 `/etc/apparmor.d/disable/bwrap-userns-restrict` 和 `/etc/apparmor.d/bwrap`，再执行 `sudo apparmor_parser -r /etc/apparmor.d/bwrap-userns-restrict`。

### 备选方案（仅限个人单机开发环境）

如果是不承载多租户的个人开发机，也可以直接关闭全局限制并禁用该 profile：

```bash
echo 'kernel.apparmor_restrict_unprivileged_userns = 0' | sudo tee /etc/sysctl.d/99-userns.conf
sudo sysctl --system
sudo mkdir -p /etc/apparmor.d/disable
sudo ln -sf /etc/apparmor.d/bwrap-userns-restrict /etc/apparmor.d/disable/
sudo apparmor_parser -R /etc/apparmor.d/bwrap-userns-restrict
```

> 注意：仅修改 `sysctl` 而不禁用 `bwrap-userns-restrict` 是**不够的**，因为 `unpriv_bwrap` 仍会拦截 `capability`。

---

## 2. Go 工具链升级与只读沙箱 `sumdb` 报错

### 现象

当被托管项目的 `go.mod` 要求比宿主机 `/usr/bin/go` 更新的 Go 版本时，Worker / Reviewer 在沙箱内执行 `go test` 会触发 `GOTOOLCHAIN=auto` 自动下载并校验 `sumdb`。由于宿主机模块/校验缓存（如 `~/go/pkg/sumdb`）在 `bwrap` 内为只读，命令会卡死或报错。

### 修法：在用户目录 `PATH` 前置安装最新版 Go

沿用本机 Node（`~/.local/opt/node`）的目录约定，将官方最新 Go 解压到 `~/.local/opt/go-<版本>` 并软链到 `~/.local/bin`（它在 `~/.local/clickvibe/etc/common.env` 的 `PATH` 中排在 `/usr/bin` 之前）：

```bash
# 将 VERSION 和 SHA256 替换为 https://go.dev/dl/ 最新的 linux-amd64 版本
VERSION="1.27.5"
SHA256="<官方校验值>"

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
curl -fSL -o "$TMP/go${VERSION}.linux-amd64.tar.gz" "https://go.dev/dl/go${VERSION}.linux-amd64.tar.gz"
echo "${SHA256}  $TMP/go${VERSION}.linux-amd64.tar.gz" | sha256sum -c -
mkdir -p "$TMP/extract"
tar -C "$TMP/extract" -xzf "$TMP/go${VERSION}.linux-amd64.tar.gz"
rm -rf "$HOME/.local/opt/go-${VERSION}"
mv "$TMP/extract/go" "$HOME/.local/opt/go-${VERSION}"
ln -sfn "go-${VERSION}" "$HOME/.local/opt/go"
ln -sfn "$HOME/.local/opt/go/bin/go" "$HOME/.local/bin/go"
ln -sfn "$HOME/.local/opt/go/bin/gofmt" "$HOME/.local/bin/gofmt"
```

因为 `~/.local/bin` 已在 Runner 的 `PATH` 中且随 `/` 只读挂载进 `bwrap`，新启动的 Worker 与 Reviewer 会立刻使用新版 Go，**无需重启 `clickvibe-standalone-runner.service`**。只要本机 Go 版本 `>= go.mod` 要求，`GOTOOLCHAIN=auto` 就不会再触碰 `sumdb`。

---

## 3. 沙箱文件系统、`TMPDIR` 与共享 Go 编译缓存

- **沙箱内 `/tmp` 只读**：任务运行期间创建的临时脚本、临时 `git worktree` 和测试产物应放入 `$TMPDIR`（交付留证放入 `CV_ARTIFACT_DIR`）。
- **受管 `TMPDIR` 路径较长**：受管 `TMPDIR` 长度可达 100 字节以上，测试中不要在 `t.TempDir()` 下直接创建 Unix Socket（Linux `sun_path` 上限为 108 字节），应改用短路径隔离根。
- **共享 Go 编译缓存**：同一安装下的 Team 与检查任务默认共享 `~/.local/clickvibe/cache/go-build/`（可通过 `go_build_cache` 指定），由共享租约保护——只要有 Team 存活，周期回收即跳过，不影响在途构建。默认留存 14 天 / 上限 10 GiB（`go_build_cache_retain_days`、`go_build_cache_max_mb`）。
- **Codex 沙箱参数**：`--sandbox runner` 仅用于 `runner.json`（由 Runner 承担文件写隔离），不可直接用于独立 Codex CLI 或 Intake；旧版 `read-only` / `workspace-write` 会叠加原生沙箱，在不支持嵌套沙箱的环境需移除。

---

## 4. 热升级、systemd `KillMode` 与无中断部署

Ubuntu 标准安装根为 `~/.local/clickvibe/`，用户级服务为 `clickvibe-standalone-{server,runner,intake}.service`。

- **Runner（`KillMode=process`）**：停止或升级 `clickvibe-standalone-runner.service` 时仅向 Runner 主进程发 `SIGTERM`，在途 Team 子进程继续运行、续期和交付。新版 Runner 启动后自动识别已有任务锁并计入已占名额。
- **Server（`KillMode=mixed`，`TimeoutStopSec=32min`）**：为在途 Git 操作、检查和交付预留充足收尾时间；切换期间活跃 Team 自动等待重连。
- **迁移保留代理配置**：跨目录或跨机迁移时保留 `etc/clickvibe-proxy.yaml` 与 `state/proxy/`，勿整目录覆盖。
- **发布回收**：部署验证通过并释放 `switch.lock` 后，按 [release-gc.md](release-gc.md) 运行 `python3 scripts/release-gc.py gc --verify-stage ...` 回收不再引用的历史发布与预检现场。

---

## 5. 凭据隔离与运行环境卫生

- `CV_SERVER_TOKEN`（Server + Runner）、`CV_INTAKE_TOKEN`（Server + Intake）与 `CV_ADMIN_PASSWORD`（仅 Server）**必须是三个互不相同的随机值**；任两者相同会被 Server 拒绝启动。
- **Web Console 登录开关（`console_login`）默认关闭**：能访问 Server 的访客可直接使用控制台。开放控制台的访客保持普通浏览器会话身份，仍受原提出人与审批规则约束；只有发送与配置完全一致的 Basic 凭据的调用方才具备控制台操作者权限，且两种模式下未通过校验的 Authorization 头都会在转发到桌面端之前被剥离。开启需显式配置 `admin` 用户名并配合 `CV_ADMIN_PASSWORD`（不得与 `CV_SERVER_TOKEN` 相同）；控制台会话为签名、HttpOnly、同站 Cookie，12 小时过期，控制台认证失败从不返回 Basic 质询。
- 在交互式终端手工启动进程前，先 `unset` 这三个环境变量，避免子进程误继承其他角色的凭据。
- `clickvibe-intake` 应使用**无磁盘 Git/SSH 凭据**的系统账号运行（环境变量过滤无法隔离同一 UID 磁盘上的 `~/.ssh` 或 `~/.git-credentials`）。
- 不要在 `runner.json` 引用的 `skills` 文件中写入密钥、令牌或敏感私人路径——技能全文会进入模型输入并归档到执行日志。

---

## 6. 反向代理、健康检查、日志与存储告警

- **SSE 反向代理**：Web Console 通过 `GET /api/events/stream?project=...&issue=...` 接收实时更新。反向代理需支持 SSE 并**关闭该路径的响应缓冲**，否则页面会降级为定时轮询。
- **存活探针**：Server 与 Intake 均提供免登录的 `GET /healthz`，正常返回 HTTP `200` 与 `ok`（仅检查进程存活，不探测模型或外部代码托管平台）。
- **日志关联与轮转**：
  - 三个进程向 `stderr` 输出结构化 JSON 日志，可按 `req_id`（对应响应头 `X-Request-ID`）排查 Server 请求，按 `session` 串联 Server / Intake / Team 记录。
  - 单团队兜底日志在 `runtime/*/team.log`，满 50 MiB 自动轮转压缩，最多保留 7 份（`team.log.1.gz`..`team.log.7.gz`）。**对外排障不要泄露完整 `runtime/<claim>/...` 路径**，目录名包含领取密钥。
- **存储告警（`GET /api/storage`）**：总占用 > 30 GiB、Go 编译缓存 > 10 GiB、单任务工作区 > 5 GiB、失效残留 > 2 小时、自动回收连续失败 3 次、整盘空间或 inode 使用率 > 80% 时触发只读告警（不阻塞领单与交付）。

---

## 7. 故障排查与恢复准则

- **自动退避 vs. 立即暂停**：外部瞬时故障（HTTP 429/5xx、托管 CI 排队中、模型限流）进入持久化指数退避（30 秒起翻倍至 16 分钟，单条交付链最多 6 次 / 1 小时）并释放 Runner 名额；认证、权限、配置、计费等确定性错误立即暴露根因，不无限占位。
- **外写回执未知时先读后写**：发布、评审、合入、关单等外部写入丢响应时，系统先以只读核实远端权威事实，绝不盲目重放；人工介入排障同样应先查项目事实再决定是否补做。
- **无 CI 时分辨环境性测试失败**：在受限主机上复核候选时，可在 `$TMPDIR` 下用干净基线建临时 `git worktree`，对同一失败测试包各跑一遍并用 `sed 's/ ([0-9.]*s)//'` 剥离耗时后 diff 两份 `--- FAIL:` 清单——逐条一致即可准确归因为宿主环境问题，比单纯比较失败条数更可靠。

## 8. 通过 SSH 隧道运行远端 Mac Runner

在 Mac 上将本机回环端口转发到 Ubuntu Server。将 `ubuntu-ssh-host` 替换为实际 SSH 主机别名。

```sh
autossh -M 0 -N -o BatchMode=yes -o ServerAliveInterval=15 \
  -o ServerAliveCountMax=3 -o ExitOnForwardFailure=yes \
  -L 127.0.0.1:18787:127.0.0.1:8787 ubuntu-ssh-host
```

用设置了 `KeepAlive` 的 `launchd` 用户 LaunchAgent 前台托管 `autossh`，并使用可执行文件的绝对路径。把 Mac 的 Runner 配置中的 `server` 设为 `http://127.0.0.1:18787`，设置本地 `runtime` 与易识别的 `name`，给 Runner 进程注入共享的 `CV_SERVER_TOKEN`。如果 Runner 要随登录启动，用单独的 LaunchAgent 托管。完整配置见[迁移指南](migration-remote-runners.zh-CN.md)。

Mac 失联时，先在 Mac 执行 `curl -fsS http://127.0.0.1:18787/healthz` 核对隧道，再从控制台或认证后的 `GET /api/status` 获取 Runner ID。用控制台凭据查询 `GET /api/diagnostics?runner_id=<id>` 查看近期 Runner 故障。单个 Team 的诊断通过 `GET /api/logs?project=<project>&issue=<issue>&kind=team_diagnostic` 查询。断线期间暂存的诊断在成功上传后可见。

## 9. 在宿主预检已授权的 Windows 设备

`cv_platform_verify` 由符合平台条件的空闲 Runner 领取。出现 `no-matching-runner` 只能说明在本次窗口内没有匹配的 Runner 领取。设备名或宿主 SSH 别名不能充当补验路由。沙箱保持对个人 SSH 配置、密钥和代理的隔离。

对于已经获准只读检查的设备，运维人员可在持有连接的 Mac 上使用可信版本的脚本。请使用已验证主机密钥的现有 SSH 别名和可向该工单展示的设备名称。不要在受管任务里运行脚本。

```sh
python3 scripts/observe-windows-host.py ~/.local/clickvibe/etc/runner.json SSH_ALIAS PUBLIC_LABEL < scope.json
```

仅从受信任的当前领取记录抽取以下字段生成 `scope.json`，不要复制完整租约、凭据或聊天记录。

| 字段 | 取值 |
|---|---|
| project | Job.project.name |
| repo | Job.project.repo |
| issue | Job.issue.id（字符串） |
| digest | Job.digest |
| feedback | Job.feedback_human |

脚本只执行固定的 PowerShell 预检，查询 Hyper-V、常用虚拟机管理工具、标准目录中的虚拟磁盘和 Runner 进程。发现磁盘不代表可以使用，未发现也不排除其他位置。刷新失败将清除本次预检对应的旧回执。

同一台 Runner 上，GitHub 工单的 Lead 每轮读取匹配的本地回执。回执在 24 小时内有效，项目、仓库、工单、需求版本和人工反馈摘要必须一致。已有待答不会被预检自动清除。恢复前请先确认该问题确实由预检覆盖，并核实已保存的进度。预检不授予新的设备操作权限，也不计入候选验收。
