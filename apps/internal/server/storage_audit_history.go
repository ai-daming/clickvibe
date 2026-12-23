package server

import (
	"encoding/json"
	"time"
)

func (s *Server) recordPendingAuditGap(path string) {
	var rec preservedAudit
	if data, ok := readFactFile(path); ok && json.Unmarshal(data, &rec) == nil {
		s.recordStorageAuditGap(rec)
	}
}

func (s *Server) recordStorageAuditGap(rec preservedAudit) bool {
	at, err := time.Parse(time.RFC3339Nano, rec.PreservedAt)
	if err != nil || rec.Event.ID == "" {
		return false
	}
	return s.recordStorageEvent(rec.Event.ID, storageHistoryEvent{
		At: at, Scope: s.storageFactScope(rec.Event.Project, rec.Event.Issue),
		Kind: storageHistoryArchiveGap, Outcome: "pending", Detail: "审计归档未确认，已有待补送副本",
	})
}

func (s *Server) recordRecoveredAudit(path string, rec preservedAudit) bool {
	if !s.recordStorageAuditGap(rec) {
		return false
	}
	if rec.RecoveredAt == "" {
		rec.RecoveredAt = s.now().UTC().Format(time.RFC3339Nano)
		if err := s.atomicWrite(path, rec); err != nil {
			return false
		}
	}
	at, err := time.Parse(time.RFC3339Nano, rec.RecoveredAt)
	if err != nil {
		return false
	}
	return s.recordStorageEvent(rec.Event.ID, storageHistoryEvent{
		At: at, Scope: s.storageFactScope(rec.Event.Project, rec.Event.Issue),
		Kind: storageHistorySupplement, Outcome: "completed", Detail: "待补送审计已写入并确认归档",
	})
}
