package intake

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func appendSelectionTurn(t *testing.T, s *Service, row store.IntakeRow, messages []Message) (store.IntakeRow, record) {
	t.Helper()
	updated, err := s.mutate(t.Context(), row, func(_ *store.IntakeRow, rec *record) error {
		rec.Messages = append(rec.Messages, messages...)
		return nil
	})
	if err != nil {
		t.Fatalf("append selection turns: %v", err)
	}
	return loadIntakeRecord(t, s.DB, updated.ID)
}

func selectionMessage(sessionID string, rec record, messageID, text string, attachments []Attachment) Message {
	return Message{ID: messageID, Role: intakeagent.RoleUser, Actor: rec.Origin.Requester, Text: text, Attachments: attachments}
}

func countExpandedRefs(req intakeagent.Request) int {
	expanded := 0
	for _, turn := range req.Turns {
		for _, ref := range turn.Attachments {
			if ref.Path != "" {
				expanded++
			}
		}
	}
	return expanded
}

func assertNoTempLeftovers(t *testing.T, attachmentDir string) {
	t.Helper()
	leftover, err := os.ReadDir(attachmentDir)
	if err != nil {
		t.Fatalf("read attachment dir: %v", err)
	}
	if len(leftover) != 0 {
		t.Fatalf("temp leftovers in %s: %d entries", attachmentDir, len(leftover))
	}
}

func TestMaterialDirectoryListsLedgerInOrder(t *testing.T) {
	s, db := materialService(t)
	inline := base64.StdEncoding.EncodeToString([]byte("old-bytes"))
	session := seedFeishu(t, s, "acme/app", "chat/root", []Attachment{{Name: "old.txt", ContentType: "text/plain", DataBase64: inline}})
	shot := uploadMaterial(t, s, chatScope, session.ID, "shot.png", "opMS1", []byte("png-data"))
	doc := uploadMaterial(t, s, chatScope, session.ID, "doc.pdf", "opMS2", []byte("pdf-data"))
	row, rec := loadIntakeRecord(t, db, session.ID)
	row, rec = appendSelectionTurn(t, s, row, []Message{
		selectionMessage(session.ID, rec, "u2", "更多", []Attachment{
			{ID: shot.ID},
			{Name: "only\nname.png", ContentType: "image/png"},
		}),
		selectionMessage(session.ID, rec, "u3", "仅引用", []Attachment{
			{ID: doc.ID},
		}),
	})
	lines := materialDirectory(rec)
	if len(lines) != 4 {
		t.Fatalf("directory lines = %d", len(lines))
	}
	var entries []materialDirEntry
	for _, line := range lines {
		if strings.Contains(line, "\n") {
			t.Fatalf("directory line not single-line: %q", line)
		}
		var entry materialDirEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("decode directory line: %v", err)
		}
		entries = append(entries, entry)
	}
	legacy := legacyMaterialID(session.ID, "original", 0)
	if entries[0].ID != legacy || entries[0].MessageID != "original" || entries[0].Ordinal != 1 ||
		entries[0].Name != "old.txt" || entries[0].ContentType != "text/plain" || entries[0].Kind != intakeagent.AttachmentKindFile {
		t.Fatalf("legacy entry = %+v", entries[0])
	}
	if entries[1].ID != shot.ID || entries[1].MessageID != "u2" || entries[1].Ordinal != 1 ||
		entries[1].Name != shot.ID || entries[1].ContentType != "" || entries[1].Kind != intakeagent.AttachmentKindFile {
		t.Fatalf("referenced entry = %+v", entries[1])
	}
	if entries[2].ID != legacyMaterialID(session.ID, "u2", 1) || entries[2].MessageID != "u2" || entries[2].Ordinal != 2 ||
		entries[2].Name != "only\nname.png" || entries[2].ContentType != "image/png" || entries[2].Kind != intakeagent.AttachmentKindImage {
		t.Fatalf("placeholder entry = %+v", entries[2])
	}
	if !strings.Contains(lines[2], `only\nname.png`) {
		t.Fatalf("newline not escaped: %q", lines[2])
	}
	if entries[3].ID != doc.ID || entries[3].MessageID != "u3" || entries[3].Ordinal != 1 ||
		entries[3].Name != doc.ID || entries[3].Kind != intakeagent.AttachmentKindFile {
		t.Fatalf("last entry = %+v", entries[3])
	}
}

func TestSelectMaterialsExpandsSelectedMixedLedger(t *testing.T) {
	s, db := materialService(t)
	inline := base64.StdEncoding.EncodeToString([]byte("old-bytes"))
	session := seedFeishu(t, s, "acme/app", "chat/root", []Attachment{{Name: "old.txt", ContentType: "text/plain", DataBase64: inline}})
	shot := uploadMaterial(t, s, chatScope, session.ID, "shot.png", "opSE1", []byte("png-data"))
	row, rec := loadIntakeRecord(t, db, session.ID)
	if _, err := s.mutate(t.Context(), row, func(_ *store.IntakeRow, rec *record) error {
		rec.Messages = append(rec.Messages, selectionMessage(session.ID, *rec, "u2", "看图", []Attachment{
			{ID: shot.ID},
			{Name: "inline2.txt", ContentType: "text/plain", DataBase64: base64.StdEncoding.EncodeToString([]byte("inline-two"))},
		}))
		rec.Branch = "feature"
		rec.ExplicitBranch = true
		rec.DuplicateNumber = 12
		rec.DuplicateChoice = intakeagent.DupChoiceReuse
		return nil
	}); err != nil {
		t.Fatalf("mutate mixed ledger: %v", err)
	}
	row, rec = loadIntakeRecord(t, db, session.ID)
	before, _ := json.Marshal(rec)
	opts := WorkerOptions{AttachmentDir: t.TempDir()}
	legacyTwo := legacyMaterialID(session.ID, "u2", 1)
	req, cleanup, err := s.selectMaterials(t.Context(), opts, row, rec, config.Repo{Repo: "acme/app", BaseBranch: "dev"}, []string{shot.ID, legacyTwo})
	if err != nil {
		t.Fatalf("selectMaterials: %v", err)
	}
	if req.Repo != "acme/app" || req.BaseBranch != "feature" || !req.ExplicitBranch ||
		req.RequesterOpenID != "requester" || !strings.Contains(req.PendingQuestion, "#12") {
		t.Fatalf("request meta = %+v", req)
	}
	if len(req.Turns) != 2 || req.Turns[0].MessageID != "original" || req.Turns[1].MessageID != "u2" ||
		!req.Turns[0].Handled || req.Turns[1].Handled {
		t.Fatalf("turns = %+v", req.Turns)
	}
	first := req.Turns[0].Attachments[0]
	if first.Path != "" || first.Name != "old.txt" || first.Kind != intakeagent.AttachmentKindFile {
		t.Fatalf("unselected inline ref = %+v", first)
	}
	shotRef := req.Turns[1].Attachments[0]
	if shotRef.Path == "" || filepath.Base(shotRef.Path) != shot.ID+"_shot.png" ||
		shotRef.Name != "shot.png" || shotRef.Kind != intakeagent.AttachmentKindImage || shotRef.Size != int64(len("png-data")) {
		t.Fatalf("shot ref = %+v", shotRef)
	}
	inlineRef := req.Turns[1].Attachments[1]
	if inlineRef.Path == "" || filepath.Base(inlineRef.Path) != legacyTwo+"_inline2.txt" ||
		inlineRef.Name != "inline2.txt" || inlineRef.Kind != intakeagent.AttachmentKindFile || inlineRef.Size != int64(len("inline-two")) {
		t.Fatalf("inline ref = %+v", inlineRef)
	}
	if shotData, readErr := os.ReadFile(shotRef.Path); readErr != nil || string(shotData) != "png-data" {
		t.Fatalf("shot file = %q %v", shotData, readErr)
	}
	if inlineData, readErr := os.ReadFile(inlineRef.Path); readErr != nil || string(inlineData) != "inline-two" {
		t.Fatalf("inline file = %q %v", inlineData, readErr)
	}
	if shotRef.Path == inlineRef.Path {
		t.Fatal("distinct materials shared one temp file")
	}
	lines := materialDirectory(rec)
	if len(lines) != 3 {
		t.Fatalf("directory lines = %d", len(lines))
	}
	var second, third materialDirEntry
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatalf("decode second line: %v", err)
	}
	if err := json.Unmarshal([]byte(lines[2]), &third); err != nil {
		t.Fatalf("decode third line: %v", err)
	}
	if second.ID != shot.ID || third.ID != legacyTwo || second.MessageID != "u2" || third.MessageID != "u2" ||
		second.Ordinal != 1 || third.Ordinal != 2 {
		t.Fatalf("directory inconsistent with selection: %+v %+v", second, third)
	}
	cleanup()
	if _, statErr := os.Stat(shotRef.Path); !os.IsNotExist(statErr) {
		t.Fatal("shot temp file not cleaned")
	}
	if _, statErr := os.Stat(inlineRef.Path); !os.IsNotExist(statErr) {
		t.Fatal("inline temp file not cleaned")
	}
	after, _ := json.Marshal(rec)
	if string(before) != string(after) {
		t.Fatal("selectMaterials modified the input record")
	}
}

func TestSelectMaterialsUnselectedStayPreciselyRetrievable(t *testing.T) {
	s, db := materialService(t)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	var ids []string
	for idx, name := range []string{"alpha.png", "beta.png", "gamma.png"} {
		view := uploadMaterial(t, s, chatScope, session.ID, name, fmt.Sprintf("opU%d", idx), []byte(strings.TrimSuffix(name, ".png")))
		ids = append(ids, view.ID)
	}
	row, rec := loadIntakeRecord(t, db, session.ID)
	row, rec = appendSelectionTurn(t, s, row, []Message{
		selectionMessage(session.ID, rec, "uA", "a", []Attachment{{ID: ids[0]}}),
		selectionMessage(session.ID, rec, "uB", "b", []Attachment{{ID: ids[1]}}),
		selectionMessage(session.ID, rec, "uC", "c", []Attachment{{ID: ids[2]}}),
	})
	opts := WorkerOptions{AttachmentDir: t.TempDir()}
	req, cleanup, err := s.selectMaterials(t.Context(), opts, row, rec, config.Repo{Repo: "acme/app", BaseBranch: "dev"}, []string{ids[2]})
	if err != nil {
		t.Fatalf("selectMaterials: %v", err)
	}
	if countExpandedRefs(req) != 1 || req.Turns[3].Attachments[0].Path == "" {
		t.Fatalf("expanded refs = %d", countExpandedRefs(req))
	}
	alpha := req.Turns[1].Attachments[0]
	if alpha.Path != "" || alpha.Name != "alpha.png" || alpha.Kind != intakeagent.AttachmentKindImage || alpha.Size != int64(len("alpha")) {
		t.Fatalf("unselected alpha ref = %+v", alpha)
	}
	beta := req.Turns[2].Attachments[0]
	if beta.Path != "" || beta.Name != "beta.png" || beta.Size != int64(len("beta")) {
		t.Fatalf("unselected beta ref = %+v", beta)
	}
	cleanup()
	req2, cleanup2, err := s.selectMaterials(t.Context(), opts, row, rec, config.Repo{Repo: "acme/app", BaseBranch: "dev"}, []string{ids[0]})
	if err != nil {
		t.Fatalf("second selection: %v", err)
	}
	alphaData, readErr := os.ReadFile(req2.Turns[1].Attachments[0].Path)
	if readErr != nil || string(alphaData) != "alpha" {
		t.Fatalf("deferred retrieval = %q %v", alphaData, readErr)
	}
	cleanup2()
}

func TestSelectMaterialsRejectsForeignForgedAndPathReferences(t *testing.T) {
	s, db := materialService(t)
	mine := seedFeishu(t, s, "acme/app", "chat/root", nil)
	other := seedFeishu(t, s, "acme/app", "chat/other", nil)
	bound := uploadMaterial(t, s, chatScope, mine.ID, "bound.png", "opX1", []byte("bound"))
	foreign := uploadMaterial(t, s, MaterialScope{Origin: Origin{Connector: "feishu:bot", Conversation: "chat/other", Requester: "requester"}}, other.ID, "foreign.png", "opX2", []byte("foreign"))
	loose := uploadMaterial(t, s, chatScope, mine.ID, "loose.png", "opX3", []byte("loose"))
	row, rec := loadIntakeRecord(t, db, mine.ID)
	row, rec = appendSelectionTurn(t, s, row, []Message{
		selectionMessage(mine.ID, rec, "uX", "用", []Attachment{{ID: bound.ID}}),
	})
	_, otherRec := loadIntakeRecord(t, db, other.ID)
	repo := config.Repo{Repo: "acme/app", BaseBranch: "dev"}
	cases := []struct {
		name string
		rec  record
		ids  []string
		want error
	}{
		{"cross-session material", rec, []string{foreign.ID}, store.ErrNotFound},
		{"unreferenced same-session upload", rec, []string{loose.ID}, store.ErrNotFound},
		{"unknown id", rec, []string{"mat_zzz"}, store.ErrNotFound},
		{"empty id", rec, []string{""}, ErrInvalid},
		{"empty selection", rec, nil, ErrInvalid},
		{"parent path id", rec, []string{"../escape.png"}, ErrInvalid},
		{"slash id", rec, []string{"a/b"}, ErrInvalid},
		{"backslash id", rec, []string{`a\b`}, ErrInvalid},
		{"session mismatch", otherRec, []string{bound.ID}, ErrInvalid},
	}
	for _, testCase := range cases {
		opts := WorkerOptions{AttachmentDir: t.TempDir()}
		req, cleanup, err := s.selectMaterials(t.Context(), opts, row, testCase.rec, repo, testCase.ids)
		if !errors.Is(err, testCase.want) {
			t.Fatalf("%s: err = %v", testCase.name, err)
		}
		if len(req.Turns) != 0 {
			t.Fatalf("%s: returned a partial request", testCase.name)
		}
		assertNoTempLeftovers(t, opts.AttachmentDir)
		cleanup()
	}
	forged := rec
	forged.Messages = append(append([]Message{}, rec.Messages...), selectionMessage(mine.ID, rec, "forged", "伪", []Attachment{{ID: foreign.ID}}))
	opts := WorkerOptions{AttachmentDir: t.TempDir()}
	req, cleanup, err := s.selectMaterials(t.Context(), opts, row, forged, repo, []string{foreign.ID})
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("forged rec reference err = %v", err)
	}
	if len(req.Turns) != 0 {
		t.Fatal("forged rec produced a request")
	}
	assertNoTempLeftovers(t, opts.AttachmentDir)
	cleanup()
}

func TestSelectMaterialsLimitEightAndBudgetTwentyMiB(t *testing.T) {
	s, db := materialService(t)
	repo := config.Repo{Repo: "acme/app", BaseBranch: "dev"}
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	var ids []string
	for idx := 0; idx < 9; idx++ {
		view := uploadMaterial(t, s, chatScope, session.ID, fmt.Sprintf("shot%d.png", idx), fmt.Sprintf("opL%d", idx), []byte(strings.Repeat("x", 1<<20)))
		ids = append(ids, view.ID)
	}
	row, rec := loadIntakeRecord(t, db, session.ID)
	var messages []Message
	for idx, id := range ids {
		messages = append(messages, selectionMessage(session.ID, rec, fmt.Sprintf("u%d", idx), "材料", []Attachment{{ID: id}}))
	}
	row, rec = appendSelectionTurn(t, s, row, messages)
	opts := WorkerOptions{AttachmentDir: t.TempDir()}
	req, cleanup, err := s.selectMaterials(t.Context(), opts, row, rec, repo, ids)
	if err == nil || !strings.Contains(err.Error(), "limit is 8") {
		t.Fatalf("nine selections err = %v", err)
	}
	if len(req.Turns) != 0 {
		t.Fatal("over-limit selection returned a request")
	}
	assertNoTempLeftovers(t, opts.AttachmentDir)
	cleanup()
	req, cleanup, err = s.selectMaterials(t.Context(), opts, row, rec, repo, ids[:8])
	if err != nil {
		t.Fatalf("eight selections: %v", err)
	}
	if countExpandedRefs(req) != 8 {
		t.Fatalf("expanded refs = %d", countExpandedRefs(req))
	}
	cleanup()
	req9, cleanup9, err := s.selectMaterials(t.Context(), opts, row, rec, repo, []string{ids[8]})
	if err != nil {
		t.Fatalf("deferred ninth selection: %v", err)
	}
	if countExpandedRefs(req9) != 1 || req9.Turns[9].Attachments[0].Path == "" {
		t.Fatalf("deferred ninth expansion = %d", countExpandedRefs(req9))
	}
	if data, readErr := os.ReadFile(req9.Turns[9].Attachments[0].Path); readErr != nil || int64(len(data)) != 1<<20 {
		t.Fatalf("deferred ninth file = %d bytes %v", len(data), readErr)
	}
	cleanup9()
	budgetScope := MaterialScope{Origin: Origin{Connector: "feishu:bot", Conversation: "chat/budget", Requester: "requester"}}
	budget := seedFeishu(t, s, "acme/app", "chat/budget", nil)
	var big []string
	for idx := 0; idx < 4; idx++ {
		view := uploadMaterial(t, s, budgetScope, budget.ID, fmt.Sprintf("big%d.png", idx), fmt.Sprintf("opB%d", idx), []byte(strings.Repeat("y", 5<<20)))
		big = append(big, view.ID)
	}
	extra := uploadMaterial(t, s, budgetScope, budget.ID, "extra.png", "opB10", []byte(strings.Repeat("z", 1<<20)))
	row, rec = loadIntakeRecord(t, db, budget.ID)
	var budgetMessages []Message
	for _, id := range big {
		budgetMessages = append(budgetMessages, selectionMessage(budget.ID, rec, "b"+id, "大图", []Attachment{{ID: id}}))
	}
	budgetMessages = append(budgetMessages, selectionMessage(budget.ID, rec, "bextra", "加一张", []Attachment{{ID: extra.ID}}))
	row, rec = appendSelectionTurn(t, s, row, budgetMessages)
	budgetOpts := WorkerOptions{AttachmentDir: t.TempDir()}
	req, cleanup, err = s.selectMaterials(t.Context(), budgetOpts, row, rec, repo, big)
	if err != nil {
		t.Fatalf("exactly 20MiB selection: %v", err)
	}
	if countExpandedRefs(req) != 4 {
		t.Fatalf("expanded refs = %d", countExpandedRefs(req))
	}
	cleanup()
	req, cleanup, err = s.selectMaterials(t.Context(), budgetOpts, row, rec, repo, append(append([]string{}, big...), extra.ID))
	if err == nil || !strings.Contains(err.Error(), "20971520") || !strings.Contains(err.Error(), "20 MiB") {
		t.Fatalf("over-budget selection err = %v", err)
	}
	if len(req.Turns) != 0 {
		t.Fatal("over-budget selection returned a request")
	}
	assertNoTempLeftovers(t, budgetOpts.AttachmentDir)
	cleanup()
}

func TestSelectMaterialsRepeatedIDSinglesAndDoesNotCrowd(t *testing.T) {
	s, db := materialService(t)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	repeat := uploadMaterial(t, s, chatScope, session.ID, "repeat.png", "opR1", []byte(strings.Repeat("r", 1<<20)))
	single := uploadMaterial(t, s, chatScope, session.ID, "single.png", "opR2", []byte(strings.Repeat("s", 1<<20)))
	halfOne := uploadMaterial(t, s, chatScope, session.ID, "half1.png", "opR3", []byte(strings.Repeat("1", 10<<20)))
	halfTwo := uploadMaterial(t, s, chatScope, session.ID, "half2.png", "opR4", []byte(strings.Repeat("2", 10<<20)))
	row, rec := loadIntakeRecord(t, db, session.ID)
	row, rec = appendSelectionTurn(t, s, row, []Message{
		selectionMessage(session.ID, rec, "u1", "一", []Attachment{{ID: repeat.ID}}),
		selectionMessage(session.ID, rec, "u2", "二", []Attachment{{ID: single.ID}, {ID: repeat.ID}}),
		selectionMessage(session.ID, rec, "u3", "三", []Attachment{{ID: repeat.ID}}),
		selectionMessage(session.ID, rec, "u4", "四", []Attachment{{ID: halfOne.ID}}),
		selectionMessage(session.ID, rec, "u5", "五", []Attachment{{ID: halfTwo.ID}}),
	})
	repo := config.Repo{Repo: "acme/app", BaseBranch: "dev"}
	opts := WorkerOptions{AttachmentDir: t.TempDir()}
	req, cleanup, err := s.selectMaterials(t.Context(), opts, row, rec, repo, []string{repeat.ID, single.ID, repeat.ID})
	if err != nil {
		t.Fatalf("duplicate selection: %v", err)
	}
	if countExpandedRefs(req) != 2 {
		t.Fatalf("expanded refs = %d", countExpandedRefs(req))
	}
	repeatPath := req.Turns[3].Attachments[0].Path
	if repeatPath == "" {
		t.Fatal("last repeated reference was not expanded")
	}
	if data, readErr := os.ReadFile(repeatPath); readErr != nil || int64(len(data)) != 1<<20 {
		t.Fatalf("repeat file = %d bytes %v", len(data), readErr)
	}
	firstRepeat := req.Turns[1].Attachments[0]
	if firstRepeat.Path != "" || firstRepeat.Name != "repeat.png" || firstRepeat.Kind != intakeagent.AttachmentKindImage || firstRepeat.Size != 1<<20 {
		t.Fatalf("first repeat ref lost metadata = %+v", firstRepeat)
	}
	midRepeat := req.Turns[2].Attachments[1]
	if midRepeat.Path != "" || midRepeat.Name != "repeat.png" || midRepeat.Kind != intakeagent.AttachmentKindImage || midRepeat.Size != 1<<20 {
		t.Fatalf("middle repeat ref lost metadata = %+v", midRepeat)
	}
	singlePath := req.Turns[2].Attachments[0].Path
	if singlePath == "" || singlePath == repeatPath {
		t.Fatalf("other target crowded out: %q", singlePath)
	}
	unique := map[string]bool{repeatPath: true, singlePath: true}
	if len(unique) != 2 {
		t.Fatal("unexpected file count")
	}
	cleanup()
	req, cleanup, err = s.selectMaterials(t.Context(), opts, row, rec, repo, []string{halfOne.ID, halfTwo.ID, halfOne.ID})
	if err != nil {
		t.Fatalf("duplicate-heavy selection counted twice: %v", err)
	}
	if countExpandedRefs(req) != 2 {
		t.Fatalf("expanded refs = %d", countExpandedRefs(req))
	}
	cleanup()
	assertNoTempLeftovers(t, opts.AttachmentDir)
}

func TestSelectMaterialsFailureLeavesNoPartialState(t *testing.T) {
	s, db := materialService(t)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	good := uploadMaterial(t, s, chatScope, session.ID, "good.png", "opF1", []byte("good"))
	corrupt := uploadMaterial(t, s, chatScope, session.ID, "corrupt.png", "opF2", []byte("corrupt"))
	gone := uploadMaterial(t, s, chatScope, session.ID, "gone.png", "opF3", []byte("gone"))
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE intake_materials SET data=? WHERE id=?", []byte("tampered"), corrupt.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		_, err := tx.Exec("DELETE FROM intake_materials WHERE id=?", gone.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	row, rec := loadIntakeRecord(t, db, session.ID)
	row, rec = appendSelectionTurn(t, s, row, []Message{
		selectionMessage(session.ID, rec, "u1", "好", []Attachment{{ID: good.ID}}),
		selectionMessage(session.ID, rec, "u2", "坏", []Attachment{{ID: corrupt.ID}}),
		selectionMessage(session.ID, rec, "u3", "丢", []Attachment{{ID: gone.ID}}),
		selectionMessage(session.ID, rec, "u4", "烂", []Attachment{{Name: "bad.txt", ContentType: "text/plain", DataBase64: "!!not-base64!!"}}),
	})
	repo := config.Repo{Repo: "acme/app", BaseBranch: "dev"}
	badLegacy := legacyMaterialID(session.ID, "u4", 0)
	opts := WorkerOptions{AttachmentDir: t.TempDir()}
	req, cleanup, err := s.selectMaterials(t.Context(), opts, row, rec, repo, []string{good.ID, corrupt.ID})
	if !errors.Is(err, ErrMaterialDigest) {
		t.Fatalf("corrupt selection err = %v", err)
	}
	if len(req.Turns) != 0 {
		t.Fatal("corrupt selection returned a partial request")
	}
	assertNoTempLeftovers(t, opts.AttachmentDir)
	cleanup()
	cleanup()
	req, cleanup, err = s.selectMaterials(t.Context(), opts, row, rec, repo, []string{good.ID, gone.ID})
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing selection err = %v", err)
	}
	if len(req.Turns) != 0 {
		t.Fatal("missing selection returned a partial request")
	}
	assertNoTempLeftovers(t, opts.AttachmentDir)
	cleanup()
	req, cleanup, err = s.selectMaterials(t.Context(), opts, row, rec, repo, []string{badLegacy})
	if err == nil || !strings.Contains(err.Error(), "unreadable") {
		t.Fatalf("corrupt inline selection err = %v", err)
	}
	if len(req.Turns) != 0 {
		t.Fatal("corrupt inline selection returned a request")
	}
	assertNoTempLeftovers(t, opts.AttachmentDir)
	cleanup()
	blocked := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocked, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	blockedOpts := WorkerOptions{AttachmentDir: blocked}
	req, cleanup, err = s.selectMaterials(t.Context(), blockedOpts, row, rec, repo, []string{good.ID})
	if err == nil || !strings.Contains(err.Error(), "prepare private intake attachments") {
		t.Fatalf("write failure err = %v", err)
	}
	if len(req.Turns) != 0 {
		t.Fatal("write failure returned a request")
	}
	cleanup()
}

func TestSelectMaterialsRejectsNilOriginAndSizeDrift(t *testing.T) {
	s, db := materialService(t)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	view := uploadMaterial(t, s, chatScope, session.ID, "drift.png", "opN1", []byte("drift-data"))
	row, rec := loadIntakeRecord(t, db, session.ID)
	row, rec = appendSelectionTurn(t, s, row, []Message{
		selectionMessage(session.ID, rec, "u1", "选它", []Attachment{{ID: view.ID}}),
	})
	repo := config.Repo{Repo: "acme/app", BaseBranch: "dev"}
	opts := WorkerOptions{AttachmentDir: t.TempDir()}
	noOrigin := rec
	noOrigin.Origin = nil
	req, cleanup, err := s.selectMaterials(t.Context(), opts, row, noOrigin, repo, []string{view.ID})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil request origin err = %v", err)
	}
	if len(req.Turns) != 0 {
		t.Fatal("nil request origin returned a request")
	}
	assertNoTempLeftovers(t, opts.AttachmentDir)
	cleanup()
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		_, execErr := tx.Exec("UPDATE intake_materials SET size=1 WHERE id=?", view.ID)
		return execErr
	}); err != nil {
		t.Fatal(err)
	}
	req, cleanup, err = s.selectMaterials(t.Context(), opts, row, rec, repo, []string{view.ID})
	if !errors.Is(err, ErrMaterialDigest) {
		t.Fatalf("size drift err = %v", err)
	}
	if len(req.Turns) != 0 {
		t.Fatal("size drift returned a request")
	}
	assertNoTempLeftovers(t, opts.AttachmentDir)
	cleanup()
	ledgerNil := rec
	ledgerNil.Origin = nil
	nilData, marshalErr := json.Marshal(ledgerNil)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		_, execErr := tx.Exec("UPDATE intake_sessions SET data=? WHERE id=?", nilData, session.ID)
		return execErr
	}); err != nil {
		t.Fatal(err)
	}
	bareRow, _ := loadIntakeRecord(t, db, session.ID)
	req, cleanup, err = s.selectMaterials(t.Context(), opts, bareRow, rec, repo, []string{view.ID})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil ledger origin err = %v", err)
	}
	if len(req.Turns) != 0 {
		t.Fatal("nil ledger origin returned a request")
	}
	assertNoTempLeftovers(t, opts.AttachmentDir)
	cleanup()
}

func TestConversationEvidenceUsesTurnNumbers(t *testing.T) {
	s, db := materialService(t)
	session := seedFeishu(t, s, "acme/app", "chat/root", []Attachment{{Name: "note.txt", ContentType: "text/plain", DataBase64: base64.StdEncoding.EncodeToString([]byte("业务说明"))}})
	row, rec := loadIntakeRecord(t, db, session.ID)
	rec.Messages = append(rec.Messages, Message{Role: intakeagent.RoleAssistant, ID: "offer-id", Text: "可以按此方案建单"}, Message{Role: intakeagent.RoleUser, Actor: "requester", ID: "new-id", Text: "好", ParentMessageID: "platform-id", ReplacesMessageID: "original"})
	rec.Decisions = []DecisionRecord{{Actor: "requester", Kind: decisionReceipt, DeliveryID: "offer-id", DeliveredMessageID: "platform-id", Basis: "receipt-id"}}
	req, cleanup, err := s.prepareModelRequest(t.Context(), WorkerOptions{AttachmentDir: t.TempDir()}, row, rec, config.Repo{Repo: "acme/app", BaseBranch: "dev"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	evidence := strings.Join(req.RecordEvidence, "\n")
	directory := strings.Join(req.MaterialDirectory, "\n")
	for _, id := range []string{"original", "offer-id", "new-id", "platform-id", "requester", "receipt-id"} {
		if strings.Contains(evidence+directory, id) {
			t.Fatal("raw evidence id", id)
		}
	}
	offer := fmt.Sprintf("消息%d", len(req.Turns)-1)
	if !strings.Contains(evidence, `"parent_message_id":"`+offer+`"`) || !strings.Contains(evidence, `"replaces_message_id":"消息1"`) || !strings.Contains(directory, `"message_id":"消息1"`) || req.Turns[0].MessageID != "original" {
		t.Fatal(evidence, directory)
	}
}
