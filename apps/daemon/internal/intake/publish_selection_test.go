package intake

import (
	"bytes"
	"encoding/base64"
	"errors"
	"image"
	"image/png"
	"os"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func publicationTestPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func mustDecodePNGFile(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if _, err := png.Decode(bytes.NewReader(data)); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
}

func TestPublicationKeysExplicitWhitelist(t *testing.T) {
	s, db := materialService(t)
	inlineSeed := base64.StdEncoding.EncodeToString([]byte("legacy"))
	session := seedFeishu(t, s, "acme/app", "chat/root", []Attachment{{Name: "old.txt", ContentType: "text/plain", DataBase64: inlineSeed}})
	shot := uploadMaterial(t, s, chatScope, session.ID, "shot.png", "opPub1", publicationTestPNG(t))
	row, rec := loadIntakeRecord(t, db, session.ID)
	inlinePNG := base64.StdEncoding.EncodeToString(publicationTestPNG(t))
	row, rec = appendSelectionTurn(t, s, row, []Message{
		selectionMessage(session.ID, rec, "u2", "补充截图", []Attachment{
			{ID: shot.ID},
			{Name: "inline.png", ContentType: "image/png", DataBase64: inlinePNG},
		}),
	})
	inlineKey := legacyMaterialID(rec.ID, "u2", 1)

	if got, err := publicationKeys(rec, nil); got != nil || err != nil {
		t.Fatalf("nil ids = %v, %v", got, err)
	}
	if got, err := publicationKeys(rec, []string{}); got != nil || err != nil {
		t.Fatalf("empty ids = %v, %v", got, err)
	}
	allow, err := publicationKeys(rec, []string{shot.ID, inlineKey, shot.ID})
	if err != nil {
		t.Fatalf("publicationKeys: %v", err)
	}
	if len(allow) != 2 || !allow["u2:0"] || !allow["u2:1"] {
		t.Fatalf("allow = %v", allow)
	}
	if _, err := publicationKeys(rec, []string{"missing-id"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing key err = %v", err)
	}
	if _, err := publicationKeys(rec, []string{"../escape"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("path-like id err = %v", err)
	}
	row, rec = appendSelectionTurn(t, s, row, []Message{
		{ID: "u3", Role: intakeagent.RoleAssistant, Actor: "assistant", Text: "回执", Attachments: []Attachment{{ID: shot.ID}}},
	})
	if _, err := publicationKeys(rec, []string{shot.ID}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("assistant impersonation err = %v", err)
	}
	row, _ = loadIntakeRecord(t, db, session.ID)
	row, rec = appendSelectionTurn(t, s, row, []Message{
		selectionMessage(session.ID, rec, "u4", "他人引用", []Attachment{{Name: "notes.txt", ContentType: "text/plain", DataBase64: "bm90ZXM="}}),
	})
	txtKey := legacyMaterialID(rec.ID, "u4", 0)
	if _, err := publicationKeys(rec, []string{txtKey}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("known non-image err = %v", err)
	}
	row, rec = appendSelectionTurn(t, s, row, []Message{
		selectionMessage(session.ID, rec, "u5", "空附件", []Attachment{{Name: "mystery.bin"}}),
	})
	if _, err := publicationKeys(rec, []string{shot.ID}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("attachment without id and data err = %v", err)
	}
	many := make([]string, 0, maxSelectedMaterials+1)
	for idx := 0; idx <= maxSelectedMaterials; idx++ {
		many = append(many, "id-"+strings.Repeat("a", idx+1))
	}
	if _, err := publicationKeys(rec, many); err == nil {
		t.Fatal("over-limit ids accepted")
	}
}

func TestPreparePublicationPublishesWhitelistedImages(t *testing.T) {
	s, db := materialService(t)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	shot := uploadMaterial(t, s, chatScope, session.ID, "shot.png", "opPub2", publicationTestPNG(t))
	chart := uploadMaterial(t, s, chatScope, session.ID, "chart.png", "opPub3", publicationTestPNG(t))
	inlinePNG := base64.StdEncoding.EncodeToString(publicationTestPNG(t))
	row, rec := loadIntakeRecord(t, db, session.ID)
	row, rec = appendSelectionTurn(t, s, row, []Message{
		selectionMessage(session.ID, rec, "u2", "截图", []Attachment{
			{ID: shot.ID},
			{Name: "inline.png", ContentType: "image/png", DataBase64: inlinePNG},
		}),
		selectionMessage(session.ID, rec, "u3", "图表", []Attachment{{ID: chart.ID}}),
	})
	inlineKey := legacyMaterialID(rec.ID, "u2", 1)
	opts := WorkerOptions{AttachmentDir: t.TempDir()}
	repo := config.Repo{Repo: "acme/app", BaseBranch: "dev"}

	files, cleanup, err := s.preparePublication(t.Context(), opts, row, rec, repo, nil)
	if err != nil || files != nil || cleanup == nil {
		t.Fatalf("empty ids = %v, %v, %v", files, err, cleanup != nil)
	}
	cleanup()

	files, cleanup, err = s.preparePublication(t.Context(), opts, row, rec, repo, []string{shot.ID, inlineKey, shot.ID})
	if err != nil {
		t.Fatalf("preparePublication: %v", err)
	}
	if cleanup == nil {
		t.Fatal("cleanup is nil")
	}
	if len(files) != 2 {
		t.Fatalf("files = %d", len(files))
	}
	seen := make(map[string]bool, len(files))
	for _, file := range files {
		if file.mediaType != "image/png" || file.path == "" {
			t.Fatalf("file = %+v", file)
		}
		if seen[file.path] {
			t.Fatal("duplicate publish file path")
		}
		seen[file.path] = true
		mustDecodePNGFile(t, file.path)
	}
	cleanup()
	assertNoTempLeftovers(t, opts.AttachmentDir)
}

func TestPreparePublicationRejectsUnsafeSelections(t *testing.T) {
	repo := config.Repo{Repo: "acme/app", BaseBranch: "dev"}
	s, db := materialService(t)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	fake := uploadMaterial(t, s, chatScope, session.ID, "fake.png", "opPub4", []byte("png-data"))
	row, rec := loadIntakeRecord(t, db, session.ID)
	row, rec = appendSelectionTurn(t, s, row, []Message{
		selectionMessage(session.ID, rec, "u2", "伪图", []Attachment{{ID: fake.ID}}),
	})
	opts := WorkerOptions{AttachmentDir: t.TempDir()}
	files, cleanup, err := s.preparePublication(t.Context(), opts, row, rec, repo, []string{fake.ID})
	if err == nil || files != nil || cleanup == nil {
		t.Fatalf("fake png = %v, %v, %v", files, err, cleanup != nil)
	}
	cleanup()
	assertNoTempLeftovers(t, opts.AttachmentDir)

	s2, db2 := materialService(t)
	session2 := seedFeishu(t, s2, "acme/app", "chat/root", nil)
	webp := uploadMaterial(t, s2, chatScope, session2.ID, "pic.webp", "opPub5", publicationTestPNG(t))
	original := uploadMaterial(t, s2, chatScope, session2.ID, "origin.png", "opPub6", publicationTestPNG(t))
	derived, err := s2.RegisterMaterial(t.Context(), chatScope, session2.ID, MaterialRegistration{
		Role: MaterialRoleDerived, ParentID: original.ID, Name: "preview.png", ContentType: "image/png",
		OperationID: "opPub7", Data: publicationTestPNG(t),
	})
	if err != nil {
		t.Fatalf("register derived: %v", err)
	}
	row2, rec2 := loadIntakeRecord(t, db2, session2.ID)
	row2, rec2 = appendSelectionTurn(t, s2, row2, []Message{
		selectionMessage(session2.ID, rec2, "u2", "webp", []Attachment{{ID: webp.ID}}),
	})
	files, cleanup, err = s2.preparePublication(t.Context(), opts, row2, rec2, repo, []string{webp.ID})
	if err == nil || files != nil || cleanup == nil {
		t.Fatalf("webp = %v, %v, %v", files, err, cleanup != nil)
	}
	cleanup()
	assertNoTempLeftovers(t, opts.AttachmentDir)

	row2, rec2 = loadIntakeRecord(t, db2, session2.ID)
	row2, rec2 = appendSelectionTurn(t, s2, row2, []Message{
		selectionMessage(session2.ID, rec2, "u3", "预览", []Attachment{{ID: derived.ID}}),
	})
	if _, cleanup, err := s2.preparePublication(t.Context(), opts, row2, rec2, repo, []string{derived.ID}); !errors.Is(err, ErrInvalid) || cleanup == nil {
		t.Fatalf("derived preview = %v, %v", err, cleanup != nil)
	}
	assertNoTempLeftovers(t, opts.AttachmentDir)

	row2, rec2 = loadIntakeRecord(t, db2, session2.ID)
	row2, rec2 = appendSelectionTurn(t, s2, row2, []Message{
		{ID: "u4", Role: intakeagent.RoleUser, Actor: "intruder", Text: "冒充", Attachments: []Attachment{{ID: original.ID}}},
	})
	if _, cleanup, err := s2.preparePublication(t.Context(), opts, row2, rec2, repo, []string{original.ID}); !errors.Is(err, ErrInvalid) || cleanup == nil {
		t.Fatalf("impersonated reference = %v, %v", err, cleanup != nil)
	}
	assertNoTempLeftovers(t, opts.AttachmentDir)

	row2, rec2 = loadIntakeRecord(t, db2, session2.ID)
	row2, rec2 = appendSelectionTurn(t, s2, row2, []Message{
		selectionMessage(session2.ID, rec2, "u5", "非图", []Attachment{{Name: "notes.txt", ContentType: "text/plain", DataBase64: "bm90ZXM="}}),
	})
	txtKey := legacyMaterialID(rec2.ID, "u5", 0)
	if _, cleanup, err := s2.preparePublication(t.Context(), opts, row2, rec2, repo, []string{txtKey}); !errors.Is(err, ErrInvalid) || cleanup == nil {
		t.Fatalf("text attachment = %v, %v", err, cleanup != nil)
	}
	assertNoTempLeftovers(t, opts.AttachmentDir)
}

func TestPreparePublicationRestrictsSelectedMaterials(t *testing.T) {
	repo := config.Repo{Repo: "acme/app", BaseBranch: "dev"}
	s, db := materialService(t)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	png := publicationTestPNG(t)
	shot := uploadMaterial(t, s, chatScope, session.ID, "shot.png", "opPub8", png)
	artifact, err := s.RegisterMaterial(t.Context(), chatScope, session.ID, MaterialRegistration{Role: MaterialRoleArtifact, Name: "prototype.png", ContentType: "image/png", OperationID: "opArtifact", Data: png})
	if err != nil {
		t.Fatal(err)
	}
	voice, err := s.UploadMaterial(t.Context(), chatScope, session.ID, MaterialUpload{Name: "voice.png", ContentType: "audio/mp4", OperationID: "opPub9", Repo: "acme/app", Data: png})
	if err != nil {
		t.Fatalf("upload declared-audio png: %v", err)
	}
	derived, err := s.RegisterMaterial(t.Context(), chatScope, session.ID, MaterialRegistration{
		Role: MaterialRoleDerived, ParentID: shot.ID, Name: "crop.png", ContentType: "image/png", OperationID: "opPub10", Data: png,
	})
	if err != nil {
		t.Fatalf("register derived: %v", err)
	}
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		return tx.InsertMaterial(store.MaterialRow{ID: "m-asst-original", IntakeID: session.ID, Role: MaterialRoleOriginal, Name: "orig.png", ContentType: "image/png", SHA256: "asst-original", Size: int64(len(png)), State: MaterialReady, Data: png, UploadKey: "opPub11", CreatedAt: 1, Author: "assistant"})
	}); err != nil {
		t.Fatalf("insert assistant original: %v", err)
	}
	opts := WorkerOptions{AttachmentDir: t.TempDir()}
	row, rec := loadIntakeRecord(t, db, session.ID)
	row, rec = appendSelectionTurn(t, s, row, []Message{
		selectionMessage(session.ID, rec, "u2", "第一次", []Attachment{{ID: shot.ID}}),
	})
	row, rec = appendSelectionTurn(t, s, row, []Message{
		selectionMessage(session.ID, rec, "u3", "最后一次", []Attachment{{ID: shot.ID}}),
	})
	allow, err := publicationKeys(rec, []string{shot.ID})
	if err != nil || len(allow) != 1 || !allow["u3:0"] {
		t.Fatalf("cross-turn allow = %v, %v", allow, err)
	}
	files, cleanup, err := s.preparePublication(t.Context(), opts, row, rec, repo, []string{shot.ID})
	if err != nil || len(files) != 1 || files[0].key != "u3:0" || files[0].mediaType != "image/png" {
		t.Fatalf("prepare last position = %v, %v", err, files)
	}
	mustDecodePNGFile(t, files[0].path)
	cleanup()
	assertNoTempLeftovers(t, opts.AttachmentDir)

	audioB64 := base64.StdEncoding.EncodeToString([]byte("audio"))
	htmlB64 := base64.StdEncoding.EncodeToString([]byte("<html></html>"))
	rejects := []struct {
		turn string
		att  Attachment
	}{
		{"u4", Attachment{ID: voice.ID}},
		{"u5", Attachment{ID: derived.ID}},
		{"u6", Attachment{ID: "m-asst-original"}},
		{"prototype", Attachment{ID: artifact.ID}},
		{"u7", Attachment{Name: "voice.m4a", ContentType: "audio/mp4", DataBase64: audioB64}},
		{"u8", Attachment{Name: "note.html", ContentType: "text/html", DataBase64: htmlB64}},
	}
	for _, tc := range rejects {
		row, rec = appendSelectionTurn(t, s, row, []Message{
			selectionMessage(session.ID, rec, tc.turn, "引用", []Attachment{tc.att}),
		})
		key := tc.att.ID
		if key == "" {
			key = legacyMaterialID(rec.ID, tc.turn, 0)
			if _, err := publicationKeys(rec, []string{key}); !errors.Is(err, ErrInvalid) {
				t.Fatalf("%s publicationKeys err = %v", tc.turn, err)
			}
		}
		if _, cleanup, err := s.preparePublication(t.Context(), opts, row, rec, repo, []string{key}); !errors.Is(err, ErrInvalid) || cleanup == nil {
			t.Fatalf("%s prepare err = %v, cleanup=%v", tc.turn, err, cleanup != nil)
		}
		cleanup()
	}
	assertNoTempLeftovers(t, opts.AttachmentDir)
}
