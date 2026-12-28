package server

// The desk receipts log for issue #955: the append-only per-series
// create/release receipt log and the durable per-request create receipt
// lookup, separated from the execution state machine so the execution
// file stays focused on DeskPrepare/DeskRelease. A confirmed receipt
// survives even when the in-memory phase snapshot is lost; a torn final
// append is cut by the next append and reported to the caller.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// deskLoadReceipts reads the valid prefix of the append-only receipt log;
// a torn final line is cut by the next append and reported via torn.
func (s *Server) deskLoadReceipts(project, series string) ([]p.DeskReceipt, bool, error) {
	data, err := os.ReadFile(s.deskReceiptsPath(project, series))
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var out []p.DeskReceipt
	torn := false
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var r p.DeskReceipt
		if e := json.Unmarshal([]byte(line), &r); e != nil {
			torn = true
			break
		}
		out = append(out, r)
	}
	return out, torn, nil
}

// deskReceiptPath is the Server's durable request receipt for one request
// ID: the #951 receipt bound to the item's create.
func deskReceiptPath(root, project, requestID string) string {
	return filepath.Join(root, "requests", hash(project, requestID))
}

// deskAppendReceiptLocked appends one receipt line during a series
// transaction (the caller holds the series lock inside deskTransact). A
// single append write keeps torn appends detectable; the transaction's
// own state save persists the updated ReceiptsCount.
func (s *Server) deskAppendReceiptLocked(st *deskSeriesState, r p.DeskReceipt) {
	b, err := json.Marshal(r)
	if err != nil {
		return
	}
	f, err := os.OpenFile(s.deskReceiptsPath(st.Project, st.Series), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	if _, err := f.Write(append(b, '\n')); err == nil {
		st.ReceiptsCount++
	}
}

// deskReceiptCount is the number of receipts in the valid prefix of the
// receipt log.
func (s *Server) deskReceiptCount(project, series string) int {
	receipts, _, err := s.deskLoadReceipts(project, series)
	if err != nil {
		return 0
	}
	return len(receipts)
}

// appendDeskReceipt appends one confirmed receipt to the receipts log in
// its own short series transaction. Callers running inside a series
// transaction use deskAppendReceiptLocked instead.
func (s *Server) appendDeskReceipt(ctx context.Context, project, series string, r p.DeskReceipt) error {
	return s.deskTransact(ctx, project, series, func(st *deskSeriesState) {
		s.deskAppendReceiptLocked(st, r)
	})
}
