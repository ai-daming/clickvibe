package intake

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func TestLeadMaterialReads(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/test", []Attachment{
		{Name: "first.md", ContentType: "text/markdown", DataBase64: base64.StdEncoding.EncodeToString([]byte("第一份材料内容"))},
		{Name: "second.md", ContentType: "text/markdown", DataBase64: base64.StdEncoding.EncodeToString([]byte("第二份材料内容"))},
	})
	row, rec := loadIntakeRecord(t, db, session.ID)
	repo, err := testResolve(t.Context(), "acme/app")
	if err != nil {
		t.Fatalf("resolve repo: %v", err)
	}

	evidence, req, err := s.readLeadMaterials(t.Context(), WorkerOptions{AttachmentDir: t.TempDir()}, row, rec, repo, []string{legacyMaterialID(session.ID, "original", 1)})
	if err != nil {
		t.Fatalf("read lead materials: %v", err)
	}
	if !strings.Contains(evidence, "第二份材料内容") {
		t.Fatalf("evidence missing second material: %q", evidence)
	}
	if strings.Contains(evidence, "第一份材料内容") {
		t.Fatalf("evidence includes first material: %q", evidence)
	}
	if strings.Contains(evidence, "消息 ") || strings.Contains(evidence, "chat/test") || strings.Contains(evidence, session.ID) {
		t.Fatalf("evidence leaks header or platform id: %q", evidence)
	}
	if len(req.Turns) == 0 {
		t.Fatalf("expected original request turns")
	}

	if _, _, err := s.readLeadMaterials(t.Context(), WorkerOptions{AttachmentDir: t.TempDir()}, row, rec, repo, []string{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty ids error = %v, want ErrInvalid", err)
	}
	if _, _, err := s.readLeadMaterials(t.Context(), WorkerOptions{AttachmentDir: t.TempDir()}, row, rec, repo, []string{legacyMaterialID(session.ID, "original", 99)}); err == nil {
		t.Fatalf("out of range id should fail")
	}
}
