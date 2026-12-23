# Runner 默认 30 分钟归档恢复验收

对应 [#827](https://github.com/ai-daming/clickvibe/issues/827) 的归档恢复和周期回收。测试在 Go 的 `node.Serve` 单次模式领取一个任务，使用 Team 回调写入一份交付原件并通过 Runner 的归档客户端发布。随后常驻模式接管同一份运行目录。HTTP 测试服务只在本机回环地址监听，先拒绝归档请求，再保存补传的字节并确认发布事件。测试从外部检查原件、收据和目录是否存在。适用范围为 Runner 生命周期与归档协议，Team 回调和测试服务分别充当模型和 Server 的夹具。

## 复验

从仓库根目录执行。需要能运行该版本 Go 工具链的 macOS 或 Linux、Python 3 和支持 `-k` 的 `timeout`。预留约 34 分钟自然运行时间。测试通过 `runner_grace_acceptance` 构建标签单独启用。

```sh
(
  set -eu
  fixture=$(mktemp -d "${TMPDIR:?}/runner-grace-827.XXXXXXXX")
  printf 'fixture and log: %s\n' "$fixture"
  git rev-parse HEAD
  git hash-object apps/internal/node/runner_grace_acceptance_test.go
  go version
  cd apps
  GOCACHE="$fixture/go-build" GOMODCACHE="$fixture/go-mod" \
    timeout -k 5s 5m go test -c -tags runner_grace_acceptance \
    -o "$fixture/node.test" ./internal/node

  status=0
  timeout -k 5s 36m python3 -c '
import datetime
import os
import sys

start = datetime.datetime.now().astimezone()
term = start + datetime.timedelta(minutes=36)
kill = term + datetime.timedelta(seconds=5)
print(f"pid={os.getpid()} pgid={os.getpgrp()} start={start.isoformat()} "
      f"TERM={term.isoformat()} KILL={kill.isoformat()}", flush=True)
os.execv(sys.argv[1], sys.argv[1:])
' "$fixture/node.test" -test.v -test.timeout=35m \
    -test.run '^TestRunnerDefaultGraceAcceptance$' >"$fixture/acceptance.log" 2>&1 || status=$?
  cat "$fixture/acceptance.log"
  exit "$status"
)
```

受管环境可先把已安装的项目 Go 工具链加入 `PATH`，设 `GOTOOLCHAIN=local`，并把 `GOPROXY` 指向已获授权的只读模块镜像。编译和运行均使用隔离目录。验收日志的首行在运行测试前记下测试 PID、进程组和停止时点。测试本身的总超时为 35 分钟，外层在 36 分钟发 TERM，5 秒后发 KILL。

验收日志应依次记录归档 HTTP 500、原件保留且无收据、常驻补传失败后的诊断、恢复后归档事件确认、收据落盘、宽限内扫描保留目录、宽限后扫描回收。恢复需要常驻进程下一轮 drain。Runner 根据任务目录的实际 mtime 算年龄。归档确认并清空待补传队列时会更新目录 mtime，因此以该阶段实读的 mtime 算宽限截止时点。测试在等待期间持续读原件并检查最终的回收日志，使用自然时间和默认配置，持锁见证目录和隔离的缓存哨兵也必须保留。

已有正常退出即时回收用例可以单独复验，直接从 `apps` 运行以下命令。

```sh
go test ./internal/node -run '^Test(Once|Resident)NormalExitReclaimsOwnClaim$' -count=1
```

## 实测记录

Runner 源码为 `fc5fea026b9816029c7bb1ba503f844ab2608e79`。验收测试文件的 Git blob 为 `b70276f60199ed97ff50a77655e8ac8f477a10e2`。环境为 macOS 27.3 arm64，Go 1.27.4。时区为 UTC+08:00。

2026-12-24 00:56:11，五项现有 Runner 快速用例通过，覆盖单次及常驻正常退出即时回收、异常退出保留、归档收据保护和补传事件确认。`tests/runner-grace-related.log` 保存输出。00:57:24，再用上面的常规命令单独复验两项正常退出用例，均通过。普通 `go list` 排除长测文件，指定构建标签后可发现长测。

| 自然长测时点 | 观察结果 |
| --- | --- |
| 2026-12-24 00:55:47.447797 | 进程组 `63585`，测试 PID `63587`。外层 TERM 与 KILL 分别设为 01:31:47.447797 和 01:31:52.447797。 |
| 00:55:47.962738 | 单次 Runner 返回 `archive pending: artifact transfer: HTTP 500`，原件内容完整，收据缺失。 |
| 00:55:47.968881 | 常驻 Runner 首轮补传记录 HTTP 500，原件仍在。 |
| 00:55:48.214096 | 测试端点恢复，常驻 Runner 继续按原有周期补传。 |
| 00:56:48.226199 | 测试端点确认原件内容和发布事件摘要一致，接受事件。 |
| 00:56:48.499584 | 观察到摘要收据和空队列。任务目录 mtime 为 00:56:48.235707425，当时年龄约 264 毫秒。宽限截止 01:26:48.235707425。 |
| 00:57:49.152873 | 下一轮扫描结束时仍保留已确认的任务目录及原件，任务年龄 1 分 0.917 秒。 |
| 01:26:43.258236 | 独立读取核对原件内容及收据，任务年龄 29 分 55.023 秒。此前最近一轮扫描于 01:25:57.996310 结束。 |
| 01:26:58.110634 | 周期扫描回收任务目录，任务年龄 30 分 9.875 秒。归档端点保留一份补传内容和一个确认事件，持锁见证任务与缓存哨兵均保留。 |
| 01:26:58 | 测试 `PASS`，耗时 1870.35 秒，退出码 0。 |

长测及截止前独立检查的原始日志分别保存在交付证据 `acceptance/runner-grace-macos.log` 和 `acceptance/runner-grace-pre-cutoff.log`。本次自然长测在 macOS 完成，Linux 可用同一入口复验。
