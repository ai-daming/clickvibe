# macOS 原生 Runner 正常退出验收

对应 [#827](https://github.com/ai-daming/clickvibe/issues/827) 第一项。验收入口为 `apps/integration/runner_native_darwin_test.go` 的 `TestRunnerNativeExit`。夹具自 [#1169](https://github.com/ai-daming/clickvibe/issues/1169) 起区分两层检查：沙箱内只验证授权外路径写入被拒，哨兵文件的完整内容由验收进程在沙箱外复读——macOS 原生读隔离会拒绝沙箱内读取这些路径。

## 在非嵌套 macOS 复验

在可运行 Apple `sandbox-exec` 的 macOS 终端执行，使用仓库 `apps/go.mod` 指定的 Go 版本，先记录系统、工具链和代码版本。以下命令从仓库根目录开始，将构建与模块缓存放在临时目录。

```sh
sw_vers
git rev-parse HEAD
git --version
/usr/bin/sandbox-exec -p '(version 1) (allow default)' /usr/bin/true

cd apps
go version
native_go_dir="$(mktemp -d "${TMPDIR%/}/cv-native-go.XXXXXXXX")"
GOCACHE="$native_go_dir/build" GOMODCACHE="$native_go_dir/modules" \
  CV_ACCEPT_RUNNER_NATIVE=1 go test -count=1 -timeout 3m -v \
  ./integration -run '^TestRunnerNativeExit$'
```

显式启用后，预检失败会让命令返回失败，并标明两种场景均未执行。正常验收现场使用现场构建的原版 `clickvibe-runner` 和系统 `/usr/bin/sandbox-exec`。测试打印 Runner 的 `go version -m` 构建元数据。Server 在回环地址随机端口运行，现场数据均为临时 Git 仓库、归档、任务目录和缓存。模型由确定性的本地 Shell 夹具驱动，覆盖真实 Runner 入口与模型子进程的文件写隔离。常规 CI 默认不启动该场景。

| 阶段 | 从 Runner 外部核对的事实 |
| --- | --- |
| 结果提交前 | 当前任务持有 `spool.lock`，Lead 的临时文件及产物实际落盘。Server 已归档同时可按摘要读回产物与模型 stdout 原件，Runner 已写入产物收据。 |
| 单次 | `-once` 在前台完成，无隐藏 Team 子进程，退出码为 0，此时本次任务目录已回收。 |
| 常驻 | 通过父 PID 找到实际隐藏 Team 的子 PID，正常退出由同一会话的 INFO 记录确认。外部轮询确认子 PID 已退出、任务目录消失和父 Runner 仍在运行。随后以 SIGTERM 停止父进程并确认退出码为 0。 |
| 回收与留存 | 放行结果提交后在 10 秒内核对退出回收，并验证 Server 还能读回归档、找到 `team finished no_changes` 诊断。已持真实 flock 的模拟并发任务及其文件保留，另一未持锁的新鲜任务保留。 |
| 写保护 | 模型子进程在沙箱内逐个尝试覆盖 Server 项目、Server 归档、隔离的外部缓存哨兵和其他任务的文件，必须被拒绝；macOS 原生读隔离同时拒绝沙箱内读取这些授权外路径，哨兵原内容只由验收进程在沙箱外逐个复读确认（结果提交后与退出后各一次）。专用 Go 构建缓存允许写入，回收后缓存哨兵继续保留。 |

并发见证目录由验收进程持锁，事先将该见证目录设为超过默认宽限。被验收的真实任务使用正常时间与默认宽限。日志给出父子 PID、非敏感会话标识、产物收据摘要，以及自放行结果提交至观察到回收的耗时。默认 30 分钟自然宽限由独立场景验证。

## 本轮执行记录

执行于 2026-12-24，基线 `fc5fea026b9816029c7bb1ba503f844ab2608e79`。macOS 27.3（26C62），arm64，Go 1.27.4，Git 2.54.0（Apple Git-157）。

| 验证项 | 实际结果 |
| --- | --- |
| 原生预检与两种启动模式 | 按上方验收命令运行，预检返回 71，`sandbox-exec: sandbox_apply: Operation not permitted`。原生单次、常驻、写隔离均待测。 |
| Runner 退出及回收夹具 | 七项通过，覆盖单次、常驻正常退出、常驻异常保留、未确认归档和待传事件保留、并发持锁和符号链接保护。 |
| macOS 临时启动替身 | 单次与常驻均通过，放行后分别在 1.350 秒和 1.028 秒观察到回收。工作区外的 Go overlay 将启动器替换为直接执行夹具脚本的测试替身，并将五个哨兵设成 POSIX 只读。这一结果覆盖编排、归档、退出与回收流程。原生沙箱证据仍待复验。 |

退出及回收夹具从 `apps/` 复验。

```sh
go test -count=1 -timeout 60s -v ./internal/node \
  -run '^(TestExitReclaim.*|TestResident(NormalExitReclaimsOwnClaim|AbnormalExitKeepsClaim)|TestOnceNormalExitReclaimsOwnClaim)$'
```

本次 Team 交付日志保存在验收工件 `tests/` 下，包含 `runner-native-preflight.log`、`runner-native-node-fixture.log` 和 `runner-native-launch-fixture.log`。仅复验替身结果时，从仓库根目录生成临时 overlay，再从 `apps/` 运行测试。

```sh
overlay="$(python3 "$CV_ARTIFACT_DIR/tests/runner-native-launch-fixture-overlay.py")"
cd apps
CV_ACCEPT_RUNNER_NATIVE=1 go test -overlay "$overlay" -count=1 -timeout 3m -v \
  ./integration -run '^TestRunnerNativeExit$'
```
