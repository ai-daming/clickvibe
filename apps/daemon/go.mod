module github.com/ai-daming/clickvibe/apps/daemon

go 1.27.4

require (
	github.com/ai-daming/clickvibe/apps/internal/codexhome v0.0.0
	github.com/ai-daming/clickvibe/apps/internal/ghcli v0.0.0
	github.com/ai-daming/clickvibe/apps/internal/gitexec v0.0.0
	github.com/ai-daming/clickvibe/apps/internal/reconcile v0.0.0
	github.com/ai-daming/clickvibe/apps/internal/reviewwait v0.0.0
	github.com/ai-daming/clickvibe/apps/internal/sqlitebackup v0.0.0
	github.com/google/uuid v1.6.0
	golang.org/x/crypto v0.54.0
	golang.org/x/net v0.57.0
	golang.org/x/sys v0.47.0
	golang.org/x/term v0.45.0
	gopkg.in/yaml.v3 v3.0.1
	modernc.org/libc v1.65.7
	modernc.org/sqlite v1.37.1
	mvdan.cc/sh/v3 v3.12.0
)

require (
	github.com/dustin/go-humanize v1.0.1 // indirect
	github.com/mattn/go-isatty v0.0.20 // indirect
	github.com/ncruces/go-strftime v0.1.9 // indirect
	github.com/pelletier/go-toml/v2 v2.4.3 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	golang.org/x/exp v0.0.0-20250408133849-7e4ce0ab07d0 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.11.0 // indirect
)

replace github.com/ai-daming/clickvibe/apps/internal/ghcli => ../internal/ghcli

replace github.com/ai-daming/clickvibe/apps/internal/gitexec => ../internal/gitexec

replace github.com/ai-daming/clickvibe/apps/internal/sqlitebackup => ../internal/sqlitebackup

replace github.com/ai-daming/clickvibe/apps/internal/reconcile => ../internal/reconcile

replace github.com/ai-daming/clickvibe/apps/internal/reviewwait => ../internal/reviewwait

replace github.com/ai-daming/clickvibe/apps/internal/codexhome => ../internal/codexhome
