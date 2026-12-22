# ClickVibe v1.22+ 破坏性迁移指南（统一跨机 Runner）

[English](migration-remote-runners.md) · [跨机 Runner 架构设计](design/remote-runners.zh-CN.md) · [独立版部署说明](../apps/README.md) · [运维指南](operations.zh-CN.md)

## 概述

从 **v1.22** 起，ClickVibe 将 v1.21 及之前版本的“同机本地文件系统直连”Runner 协议，整体切换为**所有 Runner 统一的 HTTP 执行协议**（同机 Ubuntu Runner 与远端 Mac Runner 走完全相同的链路）。

**本次为有意为之的破坏性升级，不保留向后兼容。** v1.21 的 `clickvibe-runner` 无法对接 v1.22+ 的 `clickvibe-server`，反之亦然。升级时需一次性将 `clickvibe-server` 与所有 `clickvibe-runner` 同步切换到 v1.22+。

### v1.21 → v1.22+ 核心变化

| 维度 | v1.21（旧版） | v1.22+（新版） |
|---|---|---|
| **Git 访问** | Runner 直接读写 Server 的 `Job.Project.Path` | 移除 `Job.Project.Path`；Runner 维护本地 `<runtime>/repos/<project>.git`，经 Server HTTP 拉取与 `git bundle` 上传 |
| **产物与大日志原件** | Team 直接写 `Job.ArtifactDir` | 移除 `Job.ArtifactDir`；原件、审查对象、共享产物与诊断日志统一经 Server HTTP 汇总 |
| **项目仓本地锁** | Runner 在 `<project>/.git/*.team.lock` 建锁 | 移除；Runner 仅在自身 `runtime` 目录内加锁 |
| **Runner 展示** | 仅 16 位哈希 ID | `runner.json` 支持可选 `"name"`（默认 hostname），Web Console「运行态」按 Runner 分组展示 Team |
| **租约过期** | 到期或重启即删除 | 过期不删，仅在交回/撤销/被挤掉/关单时删；选单降到第二档，未被挤掉时开盖可直接续回 |

> **不受影响的数据：** 项目 Git 仓库、GitHub/GitSocial 工单、`refs/clickvibe/decisions/*`、`data_dir` 历史事件归档与 SQLite 索引、飞书/Web 会话绑定、`clickvibe-intake` 以及 `CV_SERVER_TOKEN` / `CV_INTAKE_TOKEN` / `CV_ADMIN_PASSWORD` 均原样保留，无需重建。

---

## 第一步：在 Ubuntu 上停领并关闭 v1.21 服务

1. **先停旧版 Runner 停止领新单**（保持 Server 在线，让在途 Team 正常收尾交回）：
   ```bash
   systemctl --user stop clickvibe-standalone-runner.service
   ```
2. **等待所有在途 Team 退出**（或在 Web Console 手动暂停/取消）：
   - 在 Web Console「运行态」或 `GET /api/status` 确认 `teams` 为空；
   - 核实没有残留的 `clickvibe-runner` Team 子进程：
     ```bash
     pgrep -af clickvibe-runner
     ```
3. **停止旧版 Server**：
   ```bash
   systemctl --user stop clickvibe-standalone-server.service
   ```
   （`clickvibe-intake` 如无需更新二进制可保持不动。）

---

## 第二步：清理 v1.21 旧版 Runner 残留（建议执行）

v1.22+ 不再使用项目仓 `.git/*.team.lock` 及旧版租约文件：

1. **清理 `data_dir/leases/` 中的旧租约文件**（仅在第一步确认零在途 Team 后执行）：
   ```bash
   rm -f ~/.local/clickvibe/data/leases/*.json
   ```
2. **清理各项目仓遗留的 `.team.lock` 文件**（v1.22+ 不再读取或创建）：
   ```bash
   # 对每个已配置项目仓库执行
   rm -f /path/to/project/.git/*.team.lock
   ```
3. **Runner `runtime` 目录**：可直接保留现有 `runtime` 目录（v1.22+ 会自动创建 `<runtime>/repos/` 并在宽限期后回收旧 claim 目录），也可以在确认所有旧 Team 已退出后换一个全新目录。

---

## 第三步：在 Ubuntu 上更新配置并启动 v1.22+

1. **替换 v1.22+ 二进制**（`clickvibe-server`、`clickvibe-runner`，以及可选的 `clickvibe-intake`）。
2. **`server.json`**：无需破坏性改动，保留现有 `listen`、`data_dir`、`projects[].path`、`intake` 与 `feishu` 配置。
3. **Ubuntu 的 `runner.json`**：建议新增可读的 `"name"`，方便在控制台与通知里区分不同机器：
   ```json
   {
     "name": "ubuntu",
     "server": "http://127.0.0.1:8787",
     "runtime": "/home/<user>/.local/clickvibe/runtime",
     "capacity": 2,
     "poll_seconds": 5,
     "models": {
       "...": "保持不变"
     }
   }
   ```
4. **先启 Server 并核对健康探针，再启 Ubuntu Runner**：
   ```bash
   systemctl --user start clickvibe-standalone-server.service
   curl -fsS http://127.0.0.1:8787/healthz
   systemctl --user start clickvibe-standalone-runner.service
   ```
5. **在 Web Console「运行态」核验**：
   - 确认 `ubuntu` 显示在线且容量正确；
   - 先在 Ubuntu 上完整跑通一张测试工单，确认走本地回环的统一 HTTP Git、产物和日志汇总链路无误后，再接入 Mac。

---

## 第四步：接入远端 Mac Runner（通过 SSH 隧道）

Ubuntu 上 v1.22+ 跑稳后，按以下步骤接入 Mac：

1. **在 Mac 上安装 v1.22+ `clickvibe-runner`**（darwin/arm64 或 amd64），确认 `/usr/bin/sandbox-exec`、`git` 以及所选模型 CLI（`codex` / `claude` / `pi`）已可用。
2. **在 Mac 上建立到 Ubuntu 的 SSH 本地端口转发**（无需暴露公网端口，也无需 Ubuntu 反向连 Mac）：
   ```bash
   autossh -M 0 -N \
     -o ServerAliveInterval=15 \
     -o ServerAliveCountMax=3 \
     -o ExitOnForwardFailure=yes \
     -L 127.0.0.1:18787:127.0.0.1:8787 \
     <ubuntu-ssh-host>
   ```
   建议用 macOS `launchd`（`~/Library/LaunchAgents/`）同时托管 `autossh` 与 `clickvibe-runner`，合盖唤醒后隧道与 Runner 自动恢复。
3. **编写 Mac 的 `runner.json`**（注意：Mac 上**不需要**配置任何项目路径，也不需要配置 GitHub 凭据）：
   ```json
   {
     "name": "mac",
     "server": "http://127.0.0.1:18787",
     "runtime": "/Users/<user>/.local/clickvibe/runtime",
     "capacity": 2,
     "poll_seconds": 5,
     "models": {
       "lead": ["codex", "exec", "--skip-git-repo-check", "--sandbox", "runner", "-"],
       "worker": ["codex", "exec", "--skip-git-repo-check", "--sandbox", "runner", "-"],
       "reviewer": ["codex", "exec", "--skip-git-repo-check", "--sandbox", "runner", "-"],
       "max_workers": 2,
       "timeout_seconds": 1800
     }
   }
   ```
4. **使用与 Ubuntu 相同的 `CV_SERVER_TOKEN` 启动 Mac Runner**：
   ```bash
   CV_SERVER_TOKEN="$CV_SERVER_TOKEN" clickvibe-runner -config ~/clickvibe/runner.json
   ```
5. **在 Web Console「运行态」核验**：
   - `ubuntu` 与 `mac` 同时显示在线，各自容量与名下正在执行的 Team 一目了然。
   - 合盖 35 秒后 `mac` 标为失联；90 秒后其租约降到第二档（Ubuntu 有其他普通单时不打扰，没普通单或被依赖阻塞时自动接手）；若期间未被挤掉，开盖后自动续回继续干。

---

## 回退说明

若切换过程中需要退回 v1.21：
1. 停止所有 v1.22+ Runner（Mac 与 Ubuntu）并等待在途 Team 退出。
2. 停止 v1.22+ Server。
3. 清空 `data_dir/leases/*.json`（避免 v1.22+ 租约字段与旧版冲突）。
4. 启动 v1.21 Server 与 Ubuntu Runner。项目仓库、工单、决策引用与归档日志均不受影响。
