package intake

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

var webScope = MaterialScope{Owner: "web:1"}
var chatScope = MaterialScope{Origin: Origin{Connector: "feishu:bot", Conversation: "chat/root", Requester: "requester"}}

func materialService(t *testing.T) (*Service, *store.Store) {
	t.Helper()
	db, _ := openIntakeStore(t)
	s := New(db, func(_ context.Context, name string) (config.Repo, error) {
		return config.Repo{Repo: name, BaseBranch: "dev", Enabled: true}, nil
	})
	return s, db
}

func uploadMaterial(t *testing.T, s *Service, scope MaterialScope, sessionID, name, op string, data []byte) MaterialView {
	t.Helper()
	v, err := s.UploadMaterial(t.Context(), scope, sessionID, MaterialUpload{Name: name, ContentType: "image/png", OperationID: op, Repo: "acme/app", Data: data})
	if err != nil {
		t.Fatalf("upload %s: %v", name, err)
	}
	return v
}

func digestOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func sessionOrigin(t *testing.T, db *store.Store, id string) Origin {
	t.Helper()
	_, r := loadIntakeRecord(t, db, id)
	return *r.Origin
}

func TestUploadMaterialIdempotentReplayAndConflicts(t *testing.T) {
	s, _ := materialService(t)
	webUpload := func(name, op string, data []byte) MaterialView {
		v, err := s.UploadMaterial(t.Context(), webScope, "", MaterialUpload{Name: name, ContentType: "image/png", OperationID: op, CreateKey: "k1", Repo: "acme/app", Data: data})
		if err != nil {
			t.Fatalf("upload %s: %v", name, err)
		}
		return v
	}
	first := webUpload("a.png", "op1", []byte("alpha"))
	if first.SHA256 != digestOf([]byte("alpha")) || first.State != MaterialReceived || first.Size != 5 {
		t.Fatalf("view = %+v", first)
	}
	if first.Version != 1 || first.Source != "web" || first.Author != "web:1" || first.Visibility != "session" {
		t.Fatalf("web provenance = %+v", first)
	}
	replay := webUpload("a.png", "op1", []byte("alpha"))
	if replay.ID != first.ID {
		t.Fatalf("replay produced %s != %s", replay.ID, first.ID)
	}
	_, err := s.UploadMaterial(t.Context(), webScope, "", MaterialUpload{Name: "a.png", ContentType: "image/png", OperationID: "op1", CreateKey: "k1", Repo: "acme/app", Data: []byte("beta")})
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("same operation different content = %v", err)
	}
	beta := webUpload("a.png", "op2", []byte("beta"))
	if beta.ID == first.ID || beta.SHA256 == first.SHA256 {
		t.Fatal("same-name different-content materials were confused")
	}
	one, data, err := s.ReadMaterial(t.Context(), webScope, "", first.ID)
	if err != nil || string(data) != "alpha" || one.Name != "a.png" {
		t.Fatalf("read = %+v %q %v", one, data, err)
	}
	if _, err := s.UploadMaterial(t.Context(), MaterialScope{}, "", MaterialUpload{Name: "x", OperationID: "op9", Data: []byte("x")}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty scope = %v", err)
	}
	if _, err := s.UploadMaterial(t.Context(), MaterialScope{Origin: Origin{Connector: "web", Conversation: "w", Requester: "w"}}, "", MaterialUpload{Name: "x", CreateKey: "k", OperationID: "op9", Data: []byte("x")}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("web connector origin = %v", err)
	}
	if _, err := s.UploadMaterial(t.Context(), webScope, "", MaterialUpload{Name: "../esc.png", OperationID: "op10", Data: []byte("x")}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad name = %v", err)
	}
}

func TestSessionMaterialScopeAndIsolation(t *testing.T) {
	s, _ := materialService(t)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	one := uploadMaterial(t, s, chatScope, session.ID, "shot.png", "opA", []byte("png-data"))
	if one.IntakeID != session.ID {
		t.Fatalf("session upload not bound: %+v", one)
	}
	if one.Version != 1 || one.Author != "requester" || one.Source != "connector" || one.Visibility != "session" {
		t.Fatalf("channel provenance = %+v", one)
	}
	replay := uploadMaterial(t, s, chatScope, session.ID, "shot.png", "opA", []byte("png-data"))
	if replay.ID != one.ID {
		t.Fatalf("session replay produced %s", replay.ID)
	}
	other := seedFeishu(t, s, "acme/app", "chat/other", nil)
	if _, err := s.UploadMaterial(t.Context(), chatScope, other.ID, MaterialUpload{Name: "x.png", OperationID: "opB", Data: []byte("x")}); err == nil {
		t.Fatal("foreign channel scope accepted")
	}
	if _, _, err := s.ReadMaterial(t.Context(), MaterialScope{Origin: Origin{Connector: "feishu:bot", Conversation: "chat/other", Requester: "requester"}}, other.ID, one.ID); err == nil {
		t.Fatal("cross-session read allowed")
	}
	if _, err := s.ListMaterials(t.Context(), webScope, session.ID); err == nil {
		t.Fatal("web scope read a channel session")
	}
	if _, err := s.MaterialInfo(t.Context(), chatScope, session.ID, one.ID); err != nil {
		t.Fatalf("info: %v", err)
	}
	rows, err := s.ListMaterials(t.Context(), chatScope, session.ID)
	if err != nil || len(rows) != 1 || rows[0].ID != one.ID {
		t.Fatalf("list = %+v %v", rows, err)
	}
	if err := s.SetMaterialState(t.Context(), chatScope, session.ID, one.ID, MaterialParsing, ""); err != nil {
		t.Fatalf("state parsing: %v", err)
	}
	if err := s.SetMaterialState(t.Context(), chatScope, session.ID, one.ID, MaterialFragment, "p3/c2"); err != nil {
		t.Fatalf("state fragment: %v", err)
	}
	if err := s.SetMaterialState(t.Context(), chatScope, session.ID, one.ID, "nonsense", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad state = %v", err)
	}
	if err := s.SetMaterialState(t.Context(), webScope, session.ID, one.ID, MaterialReady, ""); err == nil {
		t.Fatal("web scope mutated channel material")
	}
	derived, err := s.RegisterMaterial(t.Context(), chatScope, session.ID, MaterialRegistration{Name: "crop.png", Role: MaterialRoleDerived, ParentID: one.ID, Locator: "rect:1,2", OperationID: "reg1", Data: []byte("crop"), State: MaterialReady})
	if err != nil {
		t.Fatalf("register derived: %v", err)
	}
	if derived.Version != 2 || derived.Author != "assistant" {
		t.Fatalf("derived provenance = %+v", derived)
	}
	if _, err := s.RegisterMaterial(t.Context(), chatScope, session.ID, MaterialRegistration{Name: "evil.png", Role: MaterialRoleDerived, ParentID: "m-foreign", OperationID: "reg2", Data: []byte("x")}); err == nil {
		t.Fatal("foreign parent accepted")
	}
	if _, err := s.RegisterMaterial(t.Context(), chatScope, session.ID, MaterialRegistration{Name: "orig.png", Role: "", OperationID: "reg3", Data: []byte("x")}); err == nil {
		t.Fatal("registering an original accepted")
	}
	rows, err = s.ListMaterials(t.Context(), chatScope, session.ID)
	if err != nil || len(rows) != 2 {
		t.Fatalf("list after register = %+v %v", rows, err)
	}
}

func TestMaterialDigestSurvivesRestartAndRejectsCorruption(t *testing.T) {
	s, db := materialService(t)
	one, err := s.UploadMaterial(t.Context(), webScope, "", MaterialUpload{Name: "doc.txt", ContentType: "text/plain", OperationID: "opC", CreateKey: "k1", Repo: "acme/app", Data: []byte("steady bytes")})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE intake_materials SET data=? WHERE id=?", []byte("tampered"), one.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ReadMaterial(t.Context(), webScope, "", one.ID); !errors.Is(err, ErrMaterialDigest) {
		t.Fatalf("corrupt read = %v", err)
	}
}

func TestBindMaterialRefsValidatesAndReparents(t *testing.T) {
	s, db := materialService(t)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	bound := uploadMaterial(t, s, chatScope, session.ID, "bound.png", "opD", []byte("b"))
	pending := uploadMaterial(t, s, chatScope, "", "fresh.png", "opE", []byte("f"))
	row, _ := loadIntakeRecord(t, db, session.ID)
	origin := sessionOrigin(t, db, session.ID)
	in := Input{ID: "n1", Kind: "message", Text: "看这张", Attachments: []Attachment{{ID: pending.ID, Name: "fresh.png"}, {ID: bound.ID}}}
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		return bindMaterialRefs(tx, row, origin, &in)
	}); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if in.Attachments[0].Name != "fresh.png" || in.Attachments[1].Name != "" {
		t.Fatalf("bind mutated the input slice: %+v", in.Attachments)
	}
	if _, err := s.MaterialInfo(t.Context(), chatScope, session.ID, pending.ID); err != nil {
		t.Fatalf("reparent failed: %v", err)
	}
	if _, err := s.MaterialOperation(t.Context(), chatScope, session.ID, "", "", "opE"); err != nil {
		t.Fatalf("session operation lookup after bind: %v", err)
	}
	forged := Input{ID: "n2", Kind: "message", Attachments: []Attachment{{ID: bound.ID, Name: "other.png"}}}
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		return bindMaterialRefs(tx, row, origin, &forged)
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("forged metadata = %v", err)
	}
	mixed := Input{ID: "n3", Kind: "message", Attachments: []Attachment{{ID: bound.ID, DataBase64: "aGk="}}}
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		return bindMaterialRefs(tx, row, origin, &mixed)
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("id+data = %v", err)
	}
	alien := Input{ID: "n4", Kind: "message", Attachments: []Attachment{{ID: "mat_missing"}}}
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		return bindMaterialRefs(tx, row, origin, &alien)
	}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing id = %v", err)
	}
}

func TestBindMaterialRefsWebCreateKey(t *testing.T) {
	s, db := materialService(t)
	session, err := s.Start(t.Context(), "web:1", "k9", Create{Repo: "acme/app", Input: Input{ID: "w1", Kind: "message", Text: "需求"}})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := s.UploadMaterial(t.Context(), webScope, "", MaterialUpload{Name: "pre.png", ContentType: "image/png", OperationID: "opI", CreateKey: "k9", Repo: "acme/app", Data: []byte("p")})
	if err != nil {
		t.Fatal(err)
	}
	row, _ := loadIntakeRecord(t, db, session.ID)
	origin := sessionOrigin(t, db, session.ID)
	in := Input{ID: "w2", Kind: "message", Attachments: []Attachment{{ID: pending.ID}}}
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		return bindMaterialRefs(tx, row, origin, &in)
	}); err != nil {
		t.Fatalf("web bind: %v", err)
	}
	rows, err := s.ListMaterials(t.Context(), webScope, session.ID)
	if err != nil || len(rows) != 1 || rows[0].ID != pending.ID {
		t.Fatalf("web reparent = %+v %v", rows, err)
	}
}

func TestMakeAgentRequestCatalogAndBudget(t *testing.T) {
	s, db := materialService(t)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	var ids []string
	for i := 0; i < 9; i++ {
		v := uploadMaterial(t, s, chatScope, session.ID, fmt.Sprintf("shot%d.png", i), fmt.Sprintf("opF%d", i), []byte(strings.Repeat("x", 1<<20)))
		ids = append(ids, v.ID)
	}
	row, r := loadIntakeRecord(t, db, session.ID)
	if _, err := s.mutate(t.Context(), row, func(_ *store.IntakeRow, rec *record) error {
		for i, id := range ids {
			rec.Messages = append(rec.Messages, Message{ID: fmt.Sprintf("u%d", i), Role: "user", Actor: rec.Origin.Requester, Text: "材料", Attachments: []Attachment{{ID: id}}})
		}
		rec.Messages = append(rec.Messages, Message{ID: "u9", Role: "user", Actor: rec.Origin.Requester, Text: "最新", Attachments: []Attachment{{ID: ids[0]}, {ID: "mat_gone"}}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	row, r = loadIntakeRecord(t, db, session.ID)
	o := WorkerOptions{AttachmentDir: t.TempDir()}
	req, cleanup, err := s.makeAgentRequest(t.Context(), o, row, r, config.Repo{Repo: "acme/app", BaseBranch: "dev", Enabled: true})
	if err != nil {
		t.Fatalf("makeAgentRequest: %v", err)
	}
	var refs []intakeagent.AttachmentRef
	for _, turn := range req.Turns {
		refs = append(refs, turn.Attachments...)
	}
	if len(refs) != 11 {
		t.Fatalf("directory incomplete: %d entries", len(refs))
	}
	var expanded []intakeagent.AttachmentRef
	for _, ref := range refs {
		if ref.Path != "" {
			expanded = append(expanded, ref)
			if _, err := os.Stat(ref.Path); err != nil {
				t.Fatalf("expanded file missing: %v", err)
			}
		}
	}
	if len(expanded) != 8 {
		t.Fatalf("expanded %d files, want 8 within model budget", len(expanded))
	}
	latest := req.Turns[len(req.Turns)-1].Attachments
	if latest[0].Path == "" || filepath.Base(latest[0].Path) != ids[0]+"_shot0.png" {
		t.Fatalf("current newest reference not expanded first with material id: %+v", latest[0])
	}
	if latest[1].Path != "" || latest[1].Name != "" {
		t.Fatalf("missing material not isolated as name-only entry: %+v", latest[1])
	}
	if refs[0].Path != "" {
		t.Fatal("oldest beyond budget was expanded over newer ones")
	}
	if refs[0].Kind != intakeagent.AttachmentKindImage || refs[0].Size != 1<<20 {
		t.Fatalf("unexpanded directory entry lost kind and size: %+v", refs[0])
	}
	for _, ref := range expanded {
		if ref.Kind != intakeagent.AttachmentKindImage || ref.Size != 1<<20 {
			t.Fatalf("expanded entry kind and size wrong: %+v", ref)
		}
	}
	cleanup()
	if _, err := os.Stat(expanded[0].Path); !os.IsNotExist(err) {
		t.Fatal("temp files not cleaned")
	}
}

func TestMaterialCleanupKeepsBound(t *testing.T) {
	s, _ := materialService(t)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	keep := uploadMaterial(t, s, chatScope, session.ID, "keep.png", "opG", []byte("k"))
	uploadMaterial(t, s, MaterialScope{Origin: Origin{Connector: "feishu:bot", Conversation: "chat/stale", Requester: "requester"}}, "", "old.png", "opH", []byte("o"))
	n, err := s.CleanupMaterials(t.Context(), time.Now().Add(time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("cleanup = %d %v", n, err)
	}
	if _, err := s.MaterialOperation(t.Context(), MaterialScope{Origin: Origin{Connector: "feishu:bot", Conversation: "chat/stale", Requester: "requester"}}, "", "acme/app", "", "opH"); err == nil {
		t.Fatal("stale unbound material kept")
	}
	if _, err := s.MaterialInfo(t.Context(), chatScope, session.ID, keep.ID); err != nil {
		t.Fatalf("bound material lost: %v", err)
	}
}

func TestPublishFilesDefaultPublishesNothing(t *testing.T) {
	req := intakeagent.Request{Turns: []intakeagent.Turn{{MessageID: "u0", Attachments: []intakeagent.AttachmentRef{{Name: "first.png", Path: "p", Kind: "image"}}}}}
	if files := publishFiles(req); len(files) != 0 {
		t.Fatalf("default publish list = %+v", files)
	}
	files := publishFiles(req, map[string]bool{"u0:0": true, "u0:1": true})
	if len(files) != 1 || files[0].key != "u0:0" || files[0].mediaType != "image/png" {
		t.Fatalf("authorized list = %+v", files)
	}
	if _, _, err := makeAgentRequest(WorkerOptions{}, record{}, config.Repo{}); err == nil {
		t.Fatal("legacy signature changed")
	}
}

func TestLegacyInlineAttachmentDigestStable(t *testing.T) {
	payload := base64.StdEncoding.EncodeToString([]byte("z"))
	legacy := Input{ID: "i", Kind: "message", Text: "hi", Attachments: []Attachment{{Name: "a.png", ContentType: "image/png", DataBase64: payload}}}
	legacyJSON, _ := json.Marshal(legacy.Attachments)
	if !bytes.Contains(legacyJSON, []byte(payload)) || bytes.Contains(legacyJSON, []byte(`"id"`)) {
		t.Fatal("legacy digest input changed shape")
	}
	referenced := legacy
	referenced.Attachments = []Attachment{{ID: "mat_x"}}
	if digest(referenced) == digest(legacy) {
		t.Fatal("id not part of digest")
	}
}

func TestUnboundMaterialParentSourceAndReplayPrecision(t *testing.T) {
	s, db := materialService(t)
	parent, err := s.UploadMaterial(t.Context(), chatScope, "", MaterialUpload{Name: "p.png", ContentType: "image/png", OperationID: "opP", Repo: "acme/app", Data: []byte("p")})
	if err != nil {
		t.Fatal(err)
	}
	if parent.Role != "original" || parent.ParentID != "" {
		t.Fatalf("parent view = %+v", parent)
	}
	child, err := s.UploadMaterial(t.Context(), chatScope, "", MaterialUpload{Name: "c.png", ContentType: "image/png", ParentID: parent.ID, OperationID: "opC", Repo: "acme/app", Data: []byte("c")})
	if err != nil {
		t.Fatal(err)
	}
	if child.ParentID != parent.ID {
		t.Fatalf("pre-upload lost parent_id: %+v", child)
	}
	if parent.Version != 1 || child.Version != 2 {
		t.Fatalf("pre-upload versions = %d/%d", parent.Version, child.Version)
	}
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	bound := uploadMaterial(t, s, chatScope, session.ID, "b.png", "opB", []byte("b"))
	if bound.Role != "original" {
		t.Fatalf("session upload role = %q", bound.Role)
	}
	origin := sessionOrigin(t, db, session.ID)
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		m, err := tx.Material(bound.ID)
		if err != nil {
			return err
		}
		if m.Connector != origin.Connector || m.Conversation != origin.Conversation || m.Requester != origin.Requester {
			return fmt.Errorf("source not persisted: %+v", m)
		}
		return nil
	}); err != nil {
		t.Fatalf("session upload source: %v", err)
	}
	if _, err := s.RegisterMaterial(t.Context(), chatScope, session.ID, MaterialRegistration{Name: "d.png", Role: MaterialRoleDerived, ParentID: bound.ID, OperationID: "opR", Locator: "rect:1", Data: []byte("d"), State: MaterialReady}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := s.RegisterMaterial(t.Context(), chatScope, session.ID, MaterialRegistration{Name: "d.png", Role: MaterialRoleDerived, ParentID: bound.ID, OperationID: "opR", Locator: "rect:2", Data: []byte("d"), State: MaterialReady}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("replay with changed locator = %v", err)
	}
}

func TestWebOperationLookupRequiresCreateKeyAndRepo(t *testing.T) {
	s, _ := materialService(t)
	k1, err := s.UploadMaterial(t.Context(), webScope, "", MaterialUpload{Name: "a.png", ContentType: "image/png", OperationID: "op1", CreateKey: "k1", Repo: "acme/app", Data: []byte("one")})
	if err != nil {
		t.Fatal(err)
	}
	k2, err := s.UploadMaterial(t.Context(), webScope, "", MaterialUpload{Name: "a.png", ContentType: "image/png", OperationID: "op1", CreateKey: "k2", Repo: "acme/app", Data: []byte("two")})
	if err != nil {
		t.Fatalf("same operation id under another create key rejected: %v", err)
	}
	if k2.ID == k1.ID {
		t.Fatal("operation lookup ignored create key")
	}
	one, err := s.MaterialOperation(t.Context(), webScope, "", "acme/app", "k1", "op1")
	if err != nil || one.ID != k1.ID {
		t.Fatalf("k1 lookup = %+v %v", one, err)
	}
	two, err := s.MaterialOperation(t.Context(), webScope, "", "acme/app", "k2", "op1")
	if err != nil || two.ID != k2.ID {
		t.Fatalf("k2 lookup = %+v %v", two, err)
	}
	if _, err := s.MaterialOperation(t.Context(), webScope, "", "acme/other", "k1", "op1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("wrong repo lookup = %v", err)
	}
}

func TestBindMaterialRefsBindsOnlyReferencedChain(t *testing.T) {
	s, db := materialService(t)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	parent, err := s.UploadMaterial(t.Context(), chatScope, "", MaterialUpload{Name: "p.png", ContentType: "image/png", OperationID: "opP", Repo: "acme/app", Data: []byte("p")})
	if err != nil {
		t.Fatal(err)
	}
	child, err := s.UploadMaterial(t.Context(), chatScope, "", MaterialUpload{Name: "c.png", ContentType: "image/png", ParentID: parent.ID, OperationID: "opC", Repo: "acme/app", Data: []byte("c")})
	if err != nil {
		t.Fatal(err)
	}
	unref, err := s.UploadMaterial(t.Context(), chatScope, "", MaterialUpload{Name: "u.png", ContentType: "image/png", OperationID: "opU", Repo: "acme/app", Data: []byte("u")})
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := s.UploadMaterial(t.Context(), MaterialScope{Origin: Origin{Connector: "feishu:bot", Conversation: "chat/root", Requester: "intruder"}}, "", MaterialUpload{Name: "f.png", ContentType: "image/png", OperationID: "opF", Repo: "acme/app", Data: []byte("f")})
	if err != nil {
		t.Fatal(err)
	}
	row, _ := loadIntakeRecord(t, db, session.ID)
	origin := sessionOrigin(t, db, session.ID)
	in := Input{ID: "n1", Kind: "message", Attachments: []Attachment{{ID: child.ID}, {ID: child.ID}}}
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		return bindMaterialRefs(tx, row, origin, &in)
	}); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if in.Attachments[0].Name != "" || in.Attachments[1].Name != "" {
		t.Fatalf("bind mutated the input slice: %+v", in.Attachments)
	}
	if _, err := s.MaterialInfo(t.Context(), chatScope, session.ID, child.ID); err != nil {
		t.Fatalf("referenced child not bound: %v", err)
	}
	if _, err := s.MaterialInfo(t.Context(), chatScope, session.ID, parent.ID); err != nil {
		t.Fatalf("same-domain parent chain not bound: %v", err)
	}
	if _, err := s.MaterialOperation(t.Context(), chatScope, "", "acme/app", "", "opU"); err != nil {
		t.Fatalf("unreferenced pre-upload was bulk-bound: %v", err)
	}
	if _, err := s.MaterialOperation(t.Context(), MaterialScope{Origin: Origin{Connector: "feishu:bot", Conversation: "chat/root", Requester: "intruder"}}, "", "acme/app", "", "opF"); err != nil {
		t.Fatalf("foreign pre-upload vanished: %v", err)
	}
	in2 := Input{ID: "n2", Kind: "message", Attachments: []Attachment{{ID: foreign.ID}}}
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		return bindMaterialRefs(tx, row, origin, &in2)
	}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("foreign reference = %v", err)
	}
	in3 := Input{ID: "n3", Kind: "message", Attachments: []Attachment{{ID: unref.ID}}}
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		if err := bindMaterialRefs(tx, row, origin, &in3); err != nil {
			return err
		}
		return errors.New("boom")
	}); err == nil {
		t.Fatal("rollback harness did not fail")
	}
	if _, err := s.MaterialOperation(t.Context(), chatScope, "", "acme/app", "", "opU"); err != nil {
		t.Fatalf("bind survived rollback: %v", err)
	}
	if _, err := s.CleanupMaterials(t.Context(), time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("cleanup with bound chain: %v", err)
	}
	if _, err := s.MaterialInfo(t.Context(), chatScope, session.ID, parent.ID); err != nil {
		t.Fatalf("bound chain lost to cleanup: %v", err)
	}
}

func TestMakeAgentRequestNineRefsSingleMessage(t *testing.T) {
	s, db := materialService(t)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	var ids []string
	for i := 0; i < 8; i++ {
		v := uploadMaterial(t, s, chatScope, session.ID, fmt.Sprintf("shot%d.png", i), fmt.Sprintf("opN%d", i), []byte(strings.Repeat("x", 3<<20)))
		ids = append(ids, v.ID)
	}
	last := uploadMaterial(t, s, chatScope, session.ID, "最后一张.png", "opN8", []byte("tail"))
	ids = append(ids, last.ID)
	row, r := loadIntakeRecord(t, db, session.ID)
	atts := make([]Attachment, 0, 9)
	for _, id := range ids {
		atts = append(atts, Attachment{ID: id})
	}
	if _, err := s.mutate(t.Context(), row, func(_ *store.IntakeRow, rec *record) error {
		rec.Messages = append(rec.Messages, Message{ID: "u9", Role: "user", Actor: rec.Origin.Requester, Text: "九张", Attachments: atts})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	row, r = loadIntakeRecord(t, db, session.ID)
	o := WorkerOptions{AttachmentDir: t.TempDir()}
	req, cleanup, err := s.makeAgentRequest(t.Context(), o, row, r, config.Repo{Repo: "acme/app", BaseBranch: "dev", Enabled: true})
	if err != nil {
		t.Fatalf("makeAgentRequest: %v", err)
	}
	defer cleanup()
	turn := req.Turns[len(req.Turns)-1]
	if len(turn.Attachments) != 9 {
		t.Fatalf("turn refs = %d", len(turn.Attachments))
	}
	newest := turn.Attachments[8]
	if newest.Path == "" || !strings.Contains(newest.Path, ids[8]) {
		t.Fatalf("ninth reference not usable: %+v", newest)
	}
	if len(filepath.Base(newest.Path)) > 255 {
		t.Fatalf("temp name exceeds 255 bytes: %d", len(filepath.Base(newest.Path)))
	}
	for i := 0; i < 8; i++ {
		if turn.Attachments[i].Name == "" {
			t.Fatalf("directory entry %d vanished", i)
		}
		if turn.Attachments[i].Path != "" {
			if _, err := os.Stat(turn.Attachments[i].Path); err != nil {
				t.Fatalf("entry %d expanded but missing: %v", i, err)
			}
		}
	}
}

func TestLegacyInlineAttachmentsRegisterStableIDs(t *testing.T) {
	db, path := openIntakeStore(t)
	s := New(db, testResolve)
	encoded := base64.StdEncoding.EncodeToString([]byte("old-bytes"))
	session := seedFeishu(t, s, "acme/app", "chat/root", []Attachment{{Name: "old.txt", ContentType: "text/plain", DataBase64: encoded}})
	rows, err := s.ListMaterials(t.Context(), chatScope, session.ID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("legacy list = %+v %v", rows, err)
	}
	legacy := rows[0]
	if legacy.SHA256 != digestOf([]byte("old-bytes")) || legacy.Role != "original" {
		t.Fatalf("legacy view = %+v", legacy)
	}
	if legacy.Author != "requester" || legacy.Size != int64(len("old-bytes")) {
		t.Fatalf("legacy author/size = %+v", legacy)
	}
	if _, r := loadIntakeRecord(t, db, session.ID); r.Messages[0].Attachments[0].DataBase64 == "" || r.Messages[0].Attachments[0].ID != "" {
		t.Fatal("materialization changed the legacy session JSON")
	}
	if _, data, err := s.ReadMaterial(t.Context(), chatScope, session.ID, legacy.ID); err != nil || string(data) != "old-bytes" {
		t.Fatalf("legacy read = %q %v", data, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	s2 := New(reopened, testResolve)
	if _, data, err := s2.ReadMaterial(t.Context(), chatScope, session.ID, legacy.ID); err != nil || string(data) != "old-bytes" {
		t.Fatalf("reopen read = %q %v", data, err)
	}
}

func TestUploadMaterialRequiresRepoForStandalone(t *testing.T) {
	s, _ := materialService(t)
	if _, err := s.UploadMaterial(t.Context(), webScope, "", MaterialUpload{Name: "a.png", ContentType: "image/png", OperationID: "opR1", CreateKey: "k1", Data: []byte("a")}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("web standalone upload without repo = %v", err)
	}
	if _, err := s.UploadMaterial(t.Context(), chatScope, "", MaterialUpload{Name: "a.png", ContentType: "image/png", OperationID: "opR2", Data: []byte("a")}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("channel standalone upload without repo = %v", err)
	}
	if _, err := s.MaterialOperation(t.Context(), webScope, "", "", "k1", "opR1"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("web operation without repo = %v", err)
	}
	if _, err := s.MaterialOperation(t.Context(), chatScope, "", "", "", "opR2"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("channel operation without repo = %v", err)
	}
}

func TestBindMaterialRefsSharedAncestorsAndForgedDupes(t *testing.T) {
	s, db := materialService(t)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	parent, err := s.UploadMaterial(t.Context(), chatScope, "", MaterialUpload{Name: "p.png", ContentType: "image/png", OperationID: "opSP", Repo: "acme/app", Data: []byte("p")})
	if err != nil {
		t.Fatal(err)
	}
	child1, err := s.UploadMaterial(t.Context(), chatScope, "", MaterialUpload{Name: "c1.png", ContentType: "image/png", ParentID: parent.ID, OperationID: "opSC1", Repo: "acme/app", Data: []byte("c1")})
	if err != nil {
		t.Fatal(err)
	}
	child2, err := s.UploadMaterial(t.Context(), chatScope, "", MaterialUpload{Name: "c2.png", ContentType: "image/png", ParentID: parent.ID, OperationID: "opSC2", Repo: "acme/app", Data: []byte("c2")})
	if err != nil {
		t.Fatal(err)
	}
	row, _ := loadIntakeRecord(t, db, session.ID)
	origin := sessionOrigin(t, db, session.ID)
	sameTurn := Input{ID: "s1", Kind: "message", Attachments: []Attachment{{ID: child1.ID}, {ID: parent.ID}}}
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		return bindMaterialRefs(tx, row, origin, &sameTurn)
	}); err != nil {
		t.Fatalf("same-turn child and parent bind: %v", err)
	}
	siblings := Input{ID: "s2", Kind: "message", Attachments: []Attachment{{ID: child2.ID}, {ID: child1.ID}}}
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		return bindMaterialRefs(tx, row, origin, &siblings)
	}); err != nil {
		t.Fatalf("shared parent bind: %v", err)
	}
	dupes := Input{ID: "s3", Kind: "message", Attachments: []Attachment{{ID: child2.ID}, {ID: child2.ID, DataBase64: "aGk="}}}
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		return bindMaterialRefs(tx, row, origin, &dupes)
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("forged duplicate data = %v", err)
	}
	noRefs := Input{ID: "s4", Kind: "message", Attachments: []Attachment{{Name: "old.txt", DataBase64: "aGk="}}}
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		return bindMaterialRefs(tx, row, Origin{}, &noRefs)
	}); err != nil {
		t.Fatalf("legacy inline-only input must skip binding: %v", err)
	}
	found, err := s.MaterialOperation(t.Context(), chatScope, "", "acme/app", "", "opSC2")
	if err != nil || found.ID != child2.ID {
		t.Fatalf("operation lookup after bind = %+v %v", found, err)
	}
	replayed, err := s.UploadMaterial(t.Context(), chatScope, "", MaterialUpload{Name: "c2.png", ContentType: "image/png", ParentID: parent.ID, OperationID: "opSC2", Repo: "acme/app", Data: []byte("c2")})
	if err != nil || replayed.ID != child2.ID {
		t.Fatalf("replay after bind = %+v %v", replayed, err)
	}
	if err := s.SetMaterialState(t.Context(), chatScope, session.ID, child2.ID, MaterialParsing, "p1/c2"); err != nil {
		t.Fatalf("state after bind: %v", err)
	}
	replayed, err = s.UploadMaterial(t.Context(), chatScope, "", MaterialUpload{Name: "c2.png", ContentType: "image/png", ParentID: parent.ID, OperationID: "opSC2", Repo: "acme/app", Data: []byte("c2")})
	if err != nil || replayed.ID != child2.ID {
		t.Fatalf("replay after locator update = %+v %v", replayed, err)
	}
	rows, err := s.ListMaterials(t.Context(), chatScope, session.ID)
	if err != nil || len(rows) != 3 {
		t.Fatalf("replays created extra rows: %d %v", len(rows), err)
	}
	forged := origin
	forged.Requester = "stranger"
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		return bindMaterialRefs(tx, row, forged, &sameTurn)
	}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("forged origin requester = %v", err)
	}
	sameTurn.Actor = "stranger"
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		return bindMaterialRefs(tx, row, origin, &sameTurn)
	}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("forged input actor = %v", err)
	}
}
