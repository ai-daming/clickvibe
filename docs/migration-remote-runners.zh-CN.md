# ClickVibe v1.22+ 统一跨机 Runner 迁移指南

[English](migration-remote-runners.md) · [跨机 Runner 架构](design/remote-runners.zh-CN.md) · [独立版部署说明](../apps/README.md) · [运维指南](operations.zh-CN.md)

v1.22 切换了执行协议。请先等旧 Team 收尾，再一起升级 Server 和**所有** Runner。同机与跨机 Runner 使用同一套 HTTP 协议。项目仓库、Git 凭据、`data_dir`、工单与审查历史、会话绑定仍由 Server 保管。Server、Runner 与 Intake 继续使用各自已有的凭据。

## 1. 停领并备份 v1.21

标准 Ubuntu 用户服务安装下，先确认 Runner 单元采用 `KillMode=process`，然后停领，保持 Server 在线。

```sh
systemctl --user show -p KillMode clickvibe-standalone-runner.service
systemctl --user stop clickvibe-standalone-runner.service
```

等待在途 Team 交回，也可通过控制台暂停或取消。核对认证后的 `GET /api/status` 返回空的 `teams` 列表，并在每台旧 Runner 主机通过 `pgrep -af clickvibe-runner` 确认 Team 子进程已退出。租约到期也会使 Team 从列表消失，因此还要核对进程。

```sh
systemctl --user stop clickvibe-standalone-server.service
```

备份旧二进制、服务配置、Server 实际配置的 `data_dir` 与项目仓库，包括 `refs/clickvibe/decisions/*`。如果也要替换 Intake 二进制，等讨论请求收尾后停止其服务。

## 2. 按需清理旧执行状态

确认所有旧 Team 已退出且 Server 已停止后，检查**实际配置的 `data_dir`** 下的 `leases/`。如有遗留的 v1.21 租约 JSON 文件，将其移到 `leases/` 之外的备份目录，避免重启后沿用旧领取权。也可清理项目仓遗留的 `.git/*.team.lock` 文件。

可保留 Runner 现有的 `runtime`，或设置新的绝对路径。v1.22 首次领单时按项目名的 SHA-256 在 `<runtime>/repos/<sha256>.git` 建立可重建的裸仓缓存。Runner 在 `sweep_after_seconds` 宽限期结束且处理完待归档数据后回收已退出 Team 的领取目录。

## 3. 在 Ubuntu 上启动 v1.22+

1. 将新版 Server 与 Runner 二进制安装至服务单元实际引用的路径。保留 Server 的 `listen`、`data_dir`、`projects[].path` 及已配置的 `intake` 和 `feishu`。
2. Ubuntu 的 `runner.json` 保留 `models` 和绝对路径 `runtime`。若 Server 在本机回环的 8787 端口监听，将 `server` 设为 `http://127.0.0.1:8787`。可加上可读的 `"name": "ubuntu"` 以便在控制台识别。以下使用标准服务名和端口，按实际安装调整。
3. 如果停了 Intake，先启动 Intake。然后启动 Server，确认健康探针返回 `ok` 后再启动 Runner。

```sh
systemctl --user start clickvibe-standalone-server.service
curl -fsS http://127.0.0.1:8787/healthz
systemctl --user start clickvibe-standalone-runner.service
```

在控制台确认 Ubuntu Runner 的名称、在线状态和容量。先用本机回环完整交付一张测试工单，核对候选和工单达到项目配置规定的交付状态，并可从控制台查询日志与下载产物。

## 4. 通过 SSH 接入远端 Mac

在 Mac 上安装与本机架构匹配的 `clickvibe-runner`，确认 Git、`/usr/bin/sandbox-exec` 和所配置的模型 CLI 可用。项目检查命令须在实际领单的主机上可执行。GitHub 交付凭据留在 Server。

按[运维说明通过 autossh 和 launchd 托管端口转发](operations.zh-CN.md#8-通过-ssh-隧道运行远端-mac-runner)。启动 Runner 前，在 Mac 上执行 `curl -fsS http://127.0.0.1:18787/healthz` 核对隧道。以下示例用 Codex 执行三个角色，请替换运行目录并使用本机安装的命令。

```json
{
  "name": "mac",
  "server": "http://127.0.0.1:18787",
  "runtime": "/Users/your-account/.local/clickvibe/runtime",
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

把共享执行令牌读入 `CV_SERVER_TOKEN` 后启动 Runner。

```sh
CV_SERVER_TOKEN="$CV_SERVER_TOKEN" clickvibe-runner -config "$HOME/.local/clickvibe/etc/runner.json"
```

用两台正在运行的节点核验切换结果。

- 在控制台或认证后的 `GET /api/status` 中核对两台 Runner 的 ID、不同的名称及各自容量。确认活跃 Team 归属实际执行的 Runner。
- 让 Mac 交付一张测试工单。核对 Server 记录的交付状态，以及控制台上的日志、审查历史及已归档产物。Runner 近期异常可通过 `GET /api/diagnostics?runner_id=<id>` 查询，Team 退出诊断在工单日志按 `kind=team_diagnostic` 筛选。
- Mac 有活跃 Team 时让系统挂起。最后一次心跳 35 秒后，控制台将该 Runner 标为失联。最后一次续期 90 秒后，工单可被接手。若工单仍符合准入且无人接手，唤醒 Mac，确认原 Team 续期并交付。另测接手时，让另一台 Runner 在过期后有空位，核对它先领可执行的普通工单，随后在普通工单耗尽或被依赖阻塞时接手过期工单。唤醒 Mac 后，旧 Team 无法更改接手方的交付成果。

## 回退

停止所有 v1.22+ Runner 的领单进程，保持 v1.22+ Server 在线并等待 Team 退出。停止 Server 并备份当前数据，将 `data_dir/leases/` 中剩余的 v1.22+ 租约 JSON 移出该目录。恢复 v1.21 二进制和服务配置，再启动 v1.21 Server 与同机 Runner。保留当前项目仓库及归档，以保留切换期间已完成的工作。
