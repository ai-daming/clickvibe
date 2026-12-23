package server

import (
	"errors"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestIntakeArchiveMissingAttachmentGapMarker(t *testing.T) {
	t.Parallel()
	s := intakeEnvFor(t)
	ctx := t.Context()
	scope := intakeScope("gap-conv")
	gap := p.IntakeRecord{
		Scope: scope, Key: "att-gone", Kind: p.IntakeKindAttachment, Seq: 5,
		Missing: "附件原件在归档前已缺失",
	}
	if err := s.ArchiveIntake(ctx, gap); err != nil {
		t.Fatalf("missing attachment marker must be accepted: %v", err)
	}
	rows, err := s.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: scope, Kind: p.IntakeKindAttachment})
	if err != nil || len(rows) != 1 || rows[0].Missing == "" || rows[0].Attachment != nil {
		t.Fatalf("gap marker round trip: %v %+v", err, rows)
	}
	// A direct attachment payload must still be rejected: only the byte
	// store can mint an attachment reference.
	bad := p.IntakeRecord{
		Scope: scope, Key: "att-mint", Kind: p.IntakeKindAttachment, Seq: 6,
		Attachment: &p.IntakeAttachment{Digest: strings.Repeat("a", 64), Size: 1},
	}
	if err := s.ArchiveIntake(ctx, bad); !errors.Is(err, p.ErrIntakeRecord) {
		t.Fatalf("direct attachment payload must stay rejected: %v", err)
	}
	if _, err := s.IntakeAttachment(ctx, scope, strings.Repeat("a", 64)); !errors.Is(err, p.ErrIntakeForbidden) {
		t.Fatalf("minted digest must remain inaccessible: %v", err)
	}
}
