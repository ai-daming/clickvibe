package server

import (
	"context"
	"errors"
	"os"
	"sort"
	"strings"
	"syscall"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const storagePressureAction = "保留在途和待补送数据，先查看可重建项和到期副本，必要时扩容或转存"

func (s *Server) observeStorageDataDisk(at time.Time) []storageFailureView {
	scope := storageScopeRef{Source: "server"}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(s.root, &fs); err != nil {
		kind := storageFailureCollectionFailed
		if errors.Is(err, os.ErrPermission) {
			kind = storageFailurePermissionDenied
		}
		return []storageFailureView{{At: at, Scope: scope, Kind: kind,
			Reason: "Server 数据盘空间和 inode 使用量不可读", SafeAction: "核对 Server 数据盘及访问权限"}}
	}
	return storageDiskFailures(at, scope, p.StorageDisk{
		State: p.StorageMeasured, TotalBytes: uint64(fs.Blocks), FreeBytes: uint64(fs.Bavail),
		InodesTotal: uint64(fs.Files), InodesFree: uint64(fs.Ffree),
	})
}

func storageDiskFailures(at time.Time, scope storageScopeRef, disk p.StorageDisk) []storageFailureView {
	if disk.State != p.StorageMeasured {
		return nil
	}
	var out []storageFailureView
	for _, value := range []struct {
		kind, label string
		total, free uint64
	}{
		{storageFailureDiskPressure, "磁盘空间", disk.TotalBytes, disk.FreeBytes},
		{storageFailureInodePressure, "inode", disk.InodesTotal, disk.InodesFree},
	} {
		if value.total == 0 || value.free > value.total {
			continue
		}
		used := 100 * float64(value.total-value.free) / float64(value.total)
		if used > thresholdDiskPct {
			out = append(out, storageFailureView{At: at, Scope: scope, Kind: value.kind,
				Reason: value.label + "实测使用 " + fmtPct(used) + "，超过 80%", SafeAction: storagePressureAction})
		}
	}
	return out
}

func (s *Server) storageFailures(ctx context.Context, now time.Time, scope *serverStorageScope, runners []runnerStorageView, runs []p.CleanupBatch) []storageFailureView {
	server := storageScopeRef{Source: "server"}
	var out []storageFailureView
	if scope != nil {
		if scope.Stale || !storageMeasurementFresh(scope.At, now) {
			out = append(out, storageFailureView{At: scope.At, Scope: server, Kind: storageFailureCollectionStale,
				Reason: "Server 目录占用采集已过期", SafeAction: "等待下一轮采集，核对采集进程和数据盘"})
		} else {
			out = append(out, scope.Failures...)
		}
	}
	for _, runner := range runners {
		source := storageScopeRef{Source: runner.ID}
		if runner.Stale {
			out = append(out, storageFailureView{At: runner.At, Scope: source, Kind: storageFailureCollectionStale,
				Reason: "Runner 存储上报已过期", SafeAction: "检查该 Runner 的运行状态和上报连接"})
			continue
		}
		if runner.AdminState == p.StorageUnknown || runner.Disk.State == p.StorageUnknown {
			out = append(out, storageFailureView{At: runner.At, Scope: source, Kind: storageFailureCollectionFailed,
				Reason: "Runner 目录占用或文件系统读数不可用", SafeAction: "检查该 Runner 的采集日志与文件系统"})
		}
		out = append(out, storageDiskFailures(runner.At, source, runner.Disk)...)
	}
	seen := map[storageScopeRef]bool{}
	for i := len(runs) - 1; i >= 0; i-- {
		run := runs[i]
		ref := s.storageFactScope(run.Project, run.Issue)
		if seen[ref] {
			continue
		}
		seen[ref] = true
		if run.State == "failed" || run.Failure != "" {
			out = append(out, storageFailureView{At: run.At, Scope: ref, Kind: storageFailureReclaimFailed,
				Reason: "最新回收批次有故障", SafeAction: "查看回收批次和原件，依据已核实的释放量判断"})
		}
	}
	out = append(out, s.storageAuditFailures(ctx, now)...)
	s.storageHistoryMu.Lock()
	for _, f := range s.storageHistoryState.disk {
		if storageMeasurementFresh(f.At, now) {
			out = append(out, f)
		}
	}
	if f := s.storageHistoryState.trendWrite; f != nil {
		out = append(out, *f)
	}
	if f := s.storageHistoryState.process; f != nil {
		out = append(out, *f)
	}
	for _, f := range s.storageHistoryState.reclaimWrites {
		out = append(out, f)
	}
	for _, f := range s.storageHistoryState.pendingFailures() {
		out = append(out, f)
	}
	s.storageHistoryMu.Unlock()
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if !a.At.Equal(b.At) {
			return a.At.After(b.At)
		}
		if a.Scope != b.Scope {
			return storageScopeOrder(a.Scope) < storageScopeOrder(b.Scope)
		}
		return a.Kind < b.Kind
	})
	return out
}

func storageScopeOrder(scope storageScopeRef) string {
	return scope.Source + "\x00" + scope.Project + "\x00" + scope.Issue
}

func (st storageHistoryState) pendingFailures() []storageFailureView {
	counts := map[storageScopeRef]int64{}
	last := map[storageScopeRef]time.Time{}
	for _, e := range st.pending {
		counts[e.Scope]++
		if e.At.After(last[e.Scope]) {
			last[e.Scope] = e.At
		}
	}
	out := make([]storageFailureView, 0, len(counts))
	for ref, count := range counts {
		out = append(out, storageFailureView{At: last[ref], Scope: ref, Kind: storageFailureWriteFailed,
			Reason: "系统留证写入未确认，当前进程将重试", SafeAction: storagePressureAction, PendingSupplement: &count})
	}
	return out
}

func (s *Server) storageAuditFailures(ctx context.Context, now time.Time) []storageFailureView {
	st := s.AuditPreservationStatus(ctx)
	var out []storageFailureView
	server := storageScopeRef{Source: "server"}
	if st.Pending > 0 {
		count := int64(st.Pending)
		out = append(out, storageFailureView{At: now.UTC(), Scope: server, Kind: storageFailureWriteFailed,
			Reason: "审计归档有已保全待补记录", SafeAction: storagePressureAction, PendingSupplement: &count})
	}
	for _, g := range st.Gaps {
		split := strings.LastIndex(g.Scope, "#")
		if split < 0 {
			continue // the server-level count covers unrouted/unknown records
		}
		ref := s.storageFactScope(g.Scope[:split], g.Scope[split+1:])
		if ref.Project == "" {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, g.PreservedAt)
		if err != nil {
			continue
		}
		out = append(out, storageFailureView{At: at, Scope: ref, Kind: storageFailureWriteFailed,
			Reason: "审计补送流程尚未完成，保全副本仍在", SafeAction: storagePressureAction})
	}
	if st.Unpreserved > 0 {
		ref, at := server, now.UTC()
		if gap := st.LastUnpreserved; gap != nil {
			if split := strings.LastIndex(gap.Scope, "#"); split >= 0 {
				ref = s.storageFactScope(gap.Scope[:split], gap.Scope[split+1:])
			}
			if last, err := time.Parse(time.RFC3339Nano, gap.At); err == nil {
				at = last
			}
		}
		out = append(out, storageFailureView{At: at, Scope: ref, Kind: storageFailureWriteFailed,
			Reason: "审计归档和保全均失败，存在未保存记录", SafeAction: "核对数据盘，恢复后检查缺失范围"})
	}
	if st.Diagnostic != "" {
		out = append(out, storageFailureView{At: now.UTC(), Scope: server, Kind: storageFailureHistoryRead,
			Reason: "审计保全状态不可读", SafeAction: "核对保全目录及权限"})
	}
	return out
}
