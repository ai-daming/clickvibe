package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// LocateLogOriginal expands one event inside its exact hosted scope and
// returns the verified body plus its published artifact/original
// attachments (each with an authenticated download URL).
func (s *Server) LocateLogOriginal(ctx context.Context, ref p.LogOriginalRef) (p.LogOriginal, error) {
	if ref.Project == "" || ref.Issue == "" {
		return p.LogOriginal{}, errors.New("定位原文需要 project 与 issue 范围")
	}
	if _, ok := s.projects[ref.Project]; !ok {
		return p.LogOriginal{}, fmt.Errorf("%w: event not found", os.ErrNotExist)
	}
	if ref.ID == "" && ref.Digest == "" {
		return p.LogOriginal{}, errors.New("定位原文需要事件 id 或 digest")
	}
	if ref.Digest != "" && !artifactDigest(ref.Digest) {
		return p.LogOriginal{}, errors.New("digest 需要小写 64 位十六进制")
	}
	db, err := s.openIndexForRead()
	if err != nil {
		return p.LogOriginal{}, logIndexErr(err)
	}
	defer db.Close()
	var row logIndexRow
	var ok bool
	if ref.ID != "" {
		row, ok, err = queryLogIndexRowByID(ctx, db, ref.Project, ref.Issue, ref.ID)
		if err != nil {
			return p.LogOriginal{}, logIndexErr(err)
		}
	} else {
		row, err = scanLogIndexRow(db.QueryRowContext(ctx, `SELECT `+logRowColumns+` FROM events WHERE project=? AND issue=? AND orig_digest=? ORDER BY time_ns DESC, id DESC LIMIT 1`, ref.Project, ref.Issue, ref.Digest))
		if err == nil {
			ok = true
		} else if errors.Is(err, sql.ErrNoRows) {
			ok = false
		} else {
			return p.LogOriginal{}, logIndexErr(err)
		}
	}
	if !ok {
		if gaps := s.indexDirtyGaps(ref.Project, ref.Issue); len(gaps) > 0 {
			return p.LogOriginal{}, errors.New("索引未覆盖最新变更: " + gaps[0].Reason)
		}
		return p.LogOriginal{}, fmt.Errorf("%w: event not found", os.ErrNotExist)
	}
	e, err := s.expandLogRow(ctx, row)
	if err != nil {
		return p.LogOriginal{}, err
	}
	// #1194: the detail read of an admin-only original shares the
	// event-not-found answer — the boundary hides the journal projection,
	// attachments and their URLs with the bytes, never a partial view. The
	// verdict answers from the row's own stored reference, before the
	// ordinary-caller projection clears it.
	if row.OrigDigest != "" && e.Kind == p.OriginalKind &&
		!s.originalReadable(ctx, s.artifactDir(ref.Project, ref.Issue), row.OrigDigest) {
		return p.LogOriginal{}, fmt.Errorf("%w: event not found", os.ErrNotExist)
	}
	e = s.projectLogEvent(ctx, e, row.Phase)
	journal, err := s.journalProjection(ctx, db, e)
	if err != nil {
		if ctx.Err() != nil {
			return p.LogOriginal{}, ctx.Err()
		}
		return p.LogOriginal{}, logIndexErr(err)
	}
	atts := s.protocolAttachments(e)
	return p.LogOriginal{
		Event:       e,
		Origin:      s.logOriginForRow(row, e, atts),
		Attachments: atts,
		Journal:     journal,
	}, nil
}
