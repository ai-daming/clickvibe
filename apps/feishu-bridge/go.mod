module github.com/ai-daming/clickvibe/apps/feishu-bridge

go 1.27.4

require (
	github.com/ai-daming/clickvibe/apps/internal/codexhome v0.0.0
	github.com/ai-daming/clickvibe/apps/internal/ghcli v0.0.0
	github.com/ai-daming/clickvibe/apps/internal/gitexec v0.0.0
	github.com/ai-daming/clickvibe/apps/internal/reconcile v0.0.0
	github.com/ai-daming/clickvibe/apps/internal/reviewwait v0.0.0
	github.com/ai-daming/clickvibe/apps/internal/sqlitebackup v0.0.0
	github.com/larksuite/oapi-sdk-go/v3 v3.14.0
	modernc.org/sqlite v1.37.1
	mvdan.cc/sh/v3 v3.12.0
)

require (
	github.com/dustin/go-humanize v1.0.1 // indirect
	github.com/gogo/protobuf v1.3.2 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/gorilla/websocket v1.5.0 // indirect
	github.com/mattn/go-isatty v0.0.20 // indirect
	github.com/ncruces/go-strftime v0.1.9 // indirect
	github.com/pelletier/go-toml/v2 v2.4.3 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	golang.org/x/exp v0.0.0-20250408133849-7e4ce0ab07d0 // indirect
	golang.org/x/sys v0.33.0 // indirect
	modernc.org/libc v1.65.7 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.11.0 // indirect
)

replace github.com/ai-daming/clickvibe/apps/internal/ghcli => ../internal/ghcli

replace github.com/ai-daming/clickvibe/apps/internal/gitexec => ../internal/gitexec

replace github.com/ai-daming/clickvibe/apps/internal/sqlitebackup => ../internal/sqlitebackup

replace github.com/ai-daming/clickvibe/apps/internal/reconcile => ../internal/reconcile

replace github.com/ai-daming/clickvibe/apps/internal/reviewwait => ../internal/reviewwait

replace github.com/ai-daming/clickvibe/apps/internal/codexhome => ../internal/codexhome
