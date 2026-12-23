package server

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

const storageMeasurementDays = 30

// The budget and groups share the collector timestamp. One latest sample per
// UTC date is enough to compare day-scale growth and bounds the disk history.
type storageAllocatedSample struct {
	At     time.Time        `json:"at"`
	Budget *int64           `json:"budget,omitempty"`
	Groups map[string]int64 `json:"groups,omitempty"`
}

func storageGroupKey(group storageInventoryGroup) string {
	return group.Scope.Source + "\x00" + group.Scope.Project + "\x00" + group.Kind
}

func (s *Server) loadStorageAllocated() ([]storageAllocatedSample, error) {
	path := filepath.Join(s.root, "storage", "allocated-trend.json")
	data, ok := readFactFile(path)
	if !ok {
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			return nil, nil
		}
		return nil, errors.New("allocated trend unreadable")
	}
	var samples []storageAllocatedSample
	if err := json.Unmarshal(data, &samples); err != nil || len(samples) > storageMeasurementDays {
		return nil, errors.New("allocated trend invalid")
	}
	for i, sample := range samples {
		if sample.At.IsZero() || (sample.Budget != nil && *sample.Budget < 0) ||
			(i > 0 && !storageDayStart(samples[i-1].At).Before(storageDayStart(sample.At))) {
			return nil, errors.New("allocated trend invalid")
		}
		for _, bytes := range sample.Groups {
			if bytes < 0 {
				return nil, errors.New("allocated trend invalid")
			}
		}
	}
	return samples, nil
}

func storageMeasurementFresh(at, now time.Time) bool {
	return !at.IsZero() && !at.After(now) && now.Sub(at) <= storageStaleAfter
}

// Called under storageMu only after a Server collection. Runner reports
// preserve the legacy overall trend but cannot generate local log samples.
func (s *Server) recordStorageAllocatedLocked(now time.Time) error {
	scope := s.serverStorage
	if scope == nil || scope.Stale || !storageMeasurementFresh(scope.At, now) {
		return nil
	}
	sample := storageAllocatedSample{
		At: scope.At.UTC(), Budget: scope.LocalLogAllocatedBytes, Groups: map[string]int64{},
	}
	if inv := scope.Inventory; inv != nil && !inv.Stale && inv.At.Equal(scope.At) {
		for _, group := range inv.Groups {
			if group.AllocatedBytes != nil {
				sample.Groups[storageGroupKey(group)] = *group.AllocatedBytes
			}
		}
	}
	if sample.Budget == nil && len(sample.Groups) == 0 {
		return nil
	}
	samples, err := s.loadStorageAllocated()
	if err != nil {
		return err
	}
	day := storageDayStart(sample.At)
	start := day.AddDate(0, 0, 1-storageMeasurementDays)
	kept := make([]storageAllocatedSample, 0, storageMeasurementDays)
	for _, old := range samples {
		if old.At.After(sample.At) {
			return nil
		}
		if !old.At.Before(start) && old.At.Before(day) {
			kept = append(kept, old)
		}
	}
	kept = append(kept, sample)
	dir := filepath.Join(s.root, "storage")
	if err := os.MkdirAll(dir, 0700); err != nil || !plainDirChain(dir) {
		return errors.New("allocated trend persistence failed")
	}
	data, err := json.Marshal(kept)
	if err != nil || len(data)+1 > storageMaxFactBytes {
		return errors.New("allocated trend exceeds read bound")
	}
	return s.atomicWrite(filepath.Join(dir, "allocated-trend.json"), kept)
}

func storageGrowthFor(samples []storageAllocatedSample, now time.Time, key string) *storageGrowth {
	window := func(days int) storageGrowthWindow {
		start := storageDayStart(now).AddDate(0, 0, 1-days)
		var first, last time.Time
		var firstBytes, lastBytes int64
		out := storageGrowthWindow{}
		for _, sample := range samples {
			if sample.At.Before(start) || sample.At.After(now) {
				continue
			}
			bytes, measured := sample.Groups[key]
			if key == "" && sample.Budget != nil {
				bytes, measured = *sample.Budget, true
			}
			if !measured {
				continue
			}
			if out.MeasuredDays == 0 {
				first, firstBytes = sample.At, bytes
			}
			last, lastBytes = sample.At, bytes
			out.MeasuredDays++
		}
		if elapsed := last.Sub(first); elapsed >= 24*time.Hour {
			rate := float64(lastBytes-firstBytes) / (elapsed.Hours() / 24)
			out.BytesPerDay = &rate
		}
		return out
	}
	return &storageGrowth{Days7: window(7), Days30: window(30)}
}

func storageBudgetView(scope *serverStorageScope, now time.Time, samples []storageAllocatedSample) *storageLogBudgetView {
	b := &storageLogBudgetView{
		LimitBytes: storageLogBudgetBytes, WarningPct: storageLogBudgetWarningPct,
		WarningDays: storageLogBudgetWarningDays, Growth: storageGrowthFor(samples, now, ""),
	}
	if scope == nil || scope.At.IsZero() {
		return b
	}
	at := scope.At.UTC()
	b.At = &at
	if scope.Stale || !storageMeasurementFresh(at, now) || scope.LocalLogAllocatedBytes == nil {
		return b
	}
	b.AllocatedBytes = scope.LocalLogAllocatedBytes
	rate := b.Growth.Days30.BytesPerDay
	if rate == nil {
		rate = b.Growth.Days7.BytesPerDay
	}
	// A prediction must use a trend ending at this measured sample,
	// rather than extrapolating an older successful write after a fault.
	if len(samples) == 0 || !samples[len(samples)-1].At.Equal(at) || samples[len(samples)-1].Budget == nil {
		return b
	}
	if *b.AllocatedBytes < b.LimitBytes && rate != nil && *rate > 0 {
		days := float64(b.LimitBytes-*b.AllocatedBytes) / *rate
		if days < float64(time.Duration(1<<63-1))/(float64(24*time.Hour)) {
			projected := at.Add(time.Duration(days * float64(24*time.Hour)))
			b.ProjectedLimitAt = &projected
		}
	}
	return b
}

func storageBudgetAlert(b *storageLogBudgetView, now time.Time) *storageAlert {
	if b.AllocatedBytes == nil {
		return nil
	}
	a := storageAlert{Kind: "log_budget", Label: "本机日志预算", Scope: &storageScopeRef{Source: "server"}}
	if *b.AllocatedBytes >= b.LimitBytes*int64(b.WarningPct)/100 {
		a.Detail = "本机日志实占 " + fmtGiB(*b.AllocatedBytes) + "，达到预算的 80%"
	} else if b.ProjectedLimitAt != nil && !b.ProjectedLimitAt.After(now.AddDate(0, 0, b.WarningDays)) {
		a.Detail = "按实测增长预计 30 天内触及本机日志预算"
	} else {
		return nil
	}
	return &a
}

func storageInventoryWithGrowth(scope *serverStorageScope, now time.Time, samples []storageAllocatedSample) *storageInventoryView {
	if scope == nil || scope.Inventory == nil {
		return nil
	}
	out := *scope.Inventory
	out.Stale = scope.Stale || out.Stale || !storageMeasurementFresh(out.At, now)
	out.Groups = append([]storageInventoryGroup{}, out.Groups...)
	for i := range out.Groups {
		out.Groups[i].Growth = storageGrowthFor(samples, now, storageGroupKey(out.Groups[i]))
	}
	return &out
}
