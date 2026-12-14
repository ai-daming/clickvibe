package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intake"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type materialHTTP struct {
	t      *testing.T
	server *httptest.Server
	cookie *http.Cookie
	token  string
	svc    *intake.Service
}

func newMaterialHTTP(t *testing.T) *materialHTTP {
	t.Helper()
	db := openStore(t, 100)
	now := time.Unix(1700000000, 0)
	service := intake.New(db, func(_ context.Context, name string) (config.Repo, error) {
		return config.Repo{Repo: name, BaseBranch: "dev", Enabled: true}, nil
	})
	h := New(Options{Store: db, Token: "test-token", Intake: service, Now: func() time.Time { return now }})
	cookie := authSessionCookie(t, authHTTP(h, "POST", "setup", authLoginBody, nil), false, now.Add(store.WebSessionTTL))
	m := &materialHTTP{t: t, server: httptest.NewServer(h), cookie: cookie, token: "test-token", svc: service}
	t.Cleanup(m.server.Close)
	return m
}

func (m *materialHTTP) do(method, path, contentType, body string, web bool, headers ...string) (*http.Response, string) {
	m.t.Helper()
	req, err := http.NewRequest(method, m.server.URL+path, strings.NewReader(body))
	if err != nil {
		m.t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if web {
		req.AddCookie(m.cookie)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Origin", m.server.URL)
	} else {
		req.Header.Set("Authorization", "Bearer "+m.token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := m.server.Client().Do(req)
	if err != nil {
		m.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<16))
	if err != nil {
		m.t.Fatal(err)
	}
	return res, string(raw)
}

func TestIntakeWebOriginalAndQuoteReadback(t *testing.T) {
	harness := newMaterialHTTP(t)
	res, raw := harness.do("POST", "/api/v1/intake-materials?repo=acme%2Fapp&create_key=web-key&name=sample.txt", "text/plain", "web-only", true, "Idempotency-Key", "upload-original")
	var material intake.MaterialView
	if res.StatusCode != 200 || json.Unmarshal([]byte(raw), &material) != nil || material.ID == "" {
		t.Fatal(res.Status, raw)
	}
	payload := `{"repo":"acme/app","input":{"id":"web-original","kind":"message","attachments":[{"id":"` + material.ID + `"}]}}`
	res, raw = harness.do("POST", "/api/v1/intakes", "application/json", payload, true, "Idempotency-Key", "web-key")
	var scene intake.Session
	if res.StatusCode != 200 || json.Unmarshal([]byte(raw), &scene) != nil || scene.ID == "" {
		t.Fatal(res.Status, raw)
	}
	path := "/api/v1/intakes/" + scene.ID
	res, raw = harness.do("POST", path+"/inputs", "application/json", `{"id":"quote","kind":"message","text":"只改右栏","parent_message_id":"web-original"}`, true)
	if res.StatusCode != 200 {
		t.Fatal(res.Status, raw)
	}
	res, raw = harness.do("GET", path, "", "", true)
	if res.StatusCode != 200 || json.Unmarshal([]byte(raw), &scene) != nil || len(scene.Messages) != 2 || scene.Messages[1].ParentMessageID != "web-original" {
		t.Fatal("lost quote", raw)
	}
	res, raw = harness.do("POST", path+"/inputs", "application/json", `{"id":"fake","kind":"artifact_receipt","delivery_state":"delivered","delivered_message_id":"platform"}`, true)
	if res.StatusCode != 400 {
		t.Fatal("web receipt", res.Status, raw)
	}
}

func TestIntakeMaterialHTTPLifecycle(t *testing.T) {
	m := newMaterialHTTP(t)
	res, body := m.do("POST", "/api/v1/intake-materials?name=a.png&repo=acme/app&create_key=k1", "image/png", "hello-bytes", true, "Idempotency-Key", "op1")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("standalone upload status %d body %s", res.StatusCode, body)
	}
	var view intake.MaterialView
	if err := json.Unmarshal([]byte(body), &view); err != nil || view.Name != "a.png" || view.Size != 11 || view.State != "received" || view.ID == "" {
		t.Fatalf("upload view = %s %v", body, err)
	}
	if res.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("upload response missing no-store")
	}
	replayRes, replayBody := m.do("POST", "/api/v1/intake-materials?name=a.png&repo=acme/app&create_key=k1", "image/png", "hello-bytes", true, "Idempotency-Key", "op1")
	var replay intake.MaterialView
	if replayRes.StatusCode != http.StatusOK || json.Unmarshal([]byte(replayBody), &replay) != nil || replay.ID != view.ID {
		t.Fatalf("replay = %d %s", replayRes.StatusCode, replayBody)
	}
	conflictRes, _ := m.do("POST", "/api/v1/intake-materials?name=a.png&repo=acme/app&create_key=k1", "image/png", "other-bytes", true, "Idempotency-Key", "op1")
	if conflictRes.StatusCode != http.StatusConflict {
		t.Fatalf("conflict status %d", conflictRes.StatusCode)
	}
	opRes, opBody := m.do("GET", "/api/v1/intake-materials?operation_id=op1&repo=acme/app&create_key=k1", "", "", true)
	var operation intake.MaterialView
	if opRes.StatusCode != http.StatusOK || json.Unmarshal([]byte(opBody), &operation) != nil || operation.ID != view.ID {
		t.Fatalf("operation = %d %s", opRes.StatusCode, opBody)
	}
	if missing := m.do2("GET", "/api/v1/intake-materials?operation_id=opX&repo=acme/app&create_key=k1", "", "", true); missing != http.StatusNotFound {
		t.Fatalf("unknown operation status %d", missing)
	}
	if noKey := m.do2("POST", "/api/v1/intake-materials?name=a.png&repo=acme/app&create_key=k1", "image/png", "x", true); noKey != http.StatusBadRequest {
		t.Fatalf("missing idempotency key status %d", noKey)
	}
	sessRes, sessBody := m.do("POST", "/api/v1/intakes", "", `{"repo":"acme/app","input":{"id":"1","kind":"message","text":"需求"}}`, true, "Idempotency-Key", "k1")
	if sessRes.StatusCode != http.StatusOK {
		t.Fatalf("create intake %d %s", sessRes.StatusCode, sessBody)
	}
	var session intake.Session
	if err := json.Unmarshal([]byte(sessBody), &session); err != nil {
		t.Fatal(err)
	}
	upRes, upBody := m.do("POST", "/api/v1/intakes/"+session.ID+"/materials?name=b.txt", "text/plain", "session-bytes", true, "Idempotency-Key", "op2")
	if upRes.StatusCode != http.StatusOK {
		t.Fatalf("session upload %d %s", upRes.StatusCode, upBody)
	}
	var bound intake.MaterialView
	if err := json.Unmarshal([]byte(upBody), &bound); err != nil || bound.IntakeID != session.ID || bound.ContentType != "text/plain" {
		t.Fatalf("bound view = %s", upBody)
	}
	listRes, listBody := m.do("GET", "/api/v1/intakes/"+session.ID+"/materials", "", "", true)
	var list struct {
		Materials []intake.MaterialView `json:"materials"`
	}
	if listRes.StatusCode != http.StatusOK || json.Unmarshal([]byte(listBody), &list) != nil || len(list.Materials) != 1 || list.Materials[0].ID != bound.ID {
		t.Fatalf("list = %d %s", listRes.StatusCode, listBody)
	}
	metaRes, _ := m.do("GET", "/api/v1/intakes/"+session.ID+"/materials/"+bound.ID, "", "", true)
	if metaRes.StatusCode != http.StatusOK {
		t.Fatalf("meta status %d", metaRes.StatusCode)
	}
	fullRes, fullBody := m.do("GET", "/api/v1/intakes/"+session.ID+"/materials/"+bound.ID+"/content", "", "", true)
	if fullRes.StatusCode != http.StatusOK || fullBody != "session-bytes" ||
		fullRes.Header.Get("X-Content-Type-Options") != "nosniff" ||
		fullRes.Header.Get("Cache-Control") != "no-store" ||
		!strings.HasPrefix(fullRes.Header.Get("Content-Disposition"), "attachment") ||
		fullRes.Header.Get("Accept-Ranges") != "bytes" ||
		fullRes.Header.Get("Content-Type") != "text/plain" {
		t.Fatalf("content headers = %v body %q", fullRes.Header, fullBody)
	}
	partRes, partBody := m.do("GET", "/api/v1/intakes/"+session.ID+"/materials/"+bound.ID+"/content", "", "", true, "Range", "bytes=2-5")
	if partRes.StatusCode != http.StatusPartialContent || partBody != "ssio" || partRes.Header.Get("Content-Range") != "bytes 2-5/13" || partRes.Header.Get("Content-Length") != "4" {
		t.Fatalf("range = %d %q %s", partRes.StatusCode, partBody, partRes.Header.Get("Content-Range"))
	}
	badRes, _ := m.do("GET", "/api/v1/intakes/"+session.ID+"/materials/"+bound.ID+"/content", "", "", true, "Range", "bytes=99-")
	if badRes.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("bad range status %d", badRes.StatusCode)
	}
	if bearerNoOrigin := m.do2bearer("GET", "/api/v1/intakes/"+session.ID+"/materials"); bearerNoOrigin != http.StatusBadRequest {
		t.Fatalf("bearer list without origin status %d", bearerNoOrigin)
	}
	wrongRes, _ := m.do("GET", fmt.Sprintf("/api/v1/intakes/%s/materials?connector=feishu:bot&conversation=chat/root&requester=other", session.ID), "", "", false)
	if wrongRes.StatusCode != http.StatusNotFound {
		t.Fatalf("wrong origin triple status %d", wrongRes.StatusCode)
	}
	if oversize := m.do2("POST", "/api/v1/intake-materials?name="+strings.Repeat("n", 300)+"&repo=acme/app&create_key=k1", "image/png", "x", true); oversize != http.StatusBadRequest {
		t.Fatalf("bad name status %d", oversize)
	}
}

func (m *materialHTTP) do2(method, path, contentType, body string, web bool) int {
	res, _ := m.do(method, path, contentType, body, web)
	return res.StatusCode
}

func (m *materialHTTP) do2bearer(method, path string) int {
	res, _ := m.do(method, path, "", "", false)
	return res.StatusCode
}

func TestIntakeMaterialScopeIsolationSameDB(t *testing.T) {
	m := newMaterialHTTP(t)
	res, body := m.do("POST", "/api/v1/intakes", "", `{"repo":"acme/app","origin":{"connector":"feishu:bot","conversation":"chat/root","requester":"requester"},"input":{"id":"1","kind":"message","text":"需求"}}`, false, "Idempotency-Key", "iso-key")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("create intake %d %s", res.StatusCode, body)
	}
	var session intake.Session
	if err := json.Unmarshal([]byte(body), &session); err != nil {
		t.Fatal(err)
	}
	origin := "connector=feishu:bot&conversation=chat/root&requester=requester"
	upRes, upBody := m.do("POST", "/api/v1/intakes/"+session.ID+"/materials?"+origin+"&name=iso.png", "image/png", "iso-bytes", false, "Idempotency-Key", "iso-op")
	if upRes.StatusCode != http.StatusOK {
		t.Fatalf("origin upload %d %s", upRes.StatusCode, upBody)
	}
	var view intake.MaterialView
	if err := json.Unmarshal([]byte(upBody), &view); err != nil {
		t.Fatal(err)
	}
	preRes, preBody := m.do("POST", "/api/v1/intake-materials?name=pre.png&repo=acme/app&"+origin, "image/png", "pre-bytes", false, "Idempotency-Key", "iso-op")
	var pre intake.MaterialView
	if preRes.StatusCode != http.StatusOK || json.Unmarshal([]byte(preBody), &pre) != nil || pre.ID == "" {
		t.Fatalf("pre standalone upload = %d %s", preRes.StatusCode, preBody)
	}
	preOpRes, preOpBody := m.do("GET", "/api/v1/intake-materials?operation_id=iso-op&repo=acme/app&"+origin, "", "", false)
	var preOp intake.MaterialView
	if preOpRes.StatusCode != http.StatusOK || json.Unmarshal([]byte(preOpBody), &preOp) != nil || preOp.ID != pre.ID {
		t.Fatalf("pre standalone operation = %d %s", preOpRes.StatusCode, preOpBody)
	}
	for _, swapped := range []string{
		"connector=feishu:bot&conversation=chat/root&requester=intruder",
		"connector=feishu:other&conversation=chat/root&requester=requester",
		"connector=feishu:bot&conversation=chat/other&requester=requester",
	} {
		if deniedRes, _ := m.do("POST", "/api/v1/intakes/"+session.ID+"/materials?"+swapped+"&name=iso.png", "image/png", "x", false, "Idempotency-Key", "op-swap"); deniedRes.StatusCode != http.StatusNotFound {
			t.Fatalf("swapped write %s status %d", swapped, deniedRes.StatusCode)
		}
		if denied := m.do2("GET", "/api/v1/intakes/"+session.ID+"/materials?"+swapped, "", "", false); denied != http.StatusNotFound {
			t.Fatalf("swapped list %s status %d", swapped, denied)
		}
		if denied := m.do2("GET", "/api/v1/intakes/"+session.ID+"/materials/"+view.ID+"/content?"+swapped, "", "", false); denied != http.StatusNotFound {
			t.Fatalf("swapped read %s status %d", swapped, denied)
		}
		if denied := m.do2("GET", "/api/v1/intake-materials?operation_id=iso-op&repo=acme/app&"+swapped, "", "", false); denied != http.StatusNotFound {
			t.Fatalf("swapped standalone operation %s status %d", swapped, denied)
		}
		if denied := m.do2("GET", "/api/v1/intakes/"+session.ID+"/materials?operation_id=iso-op&"+swapped, "", "", false); denied != http.StatusNotFound {
			t.Fatalf("swapped session operation %s status %d", swapped, denied)
		}
		if denied := m.do2("GET", "/api/v1/intakes/"+session.ID+"/materials/"+view.ID+"?"+swapped, "", "", false); denied != http.StatusNotFound {
			t.Fatalf("swapped single material %s status %d", swapped, denied)
		}
	}
	operationRes, operationBody := m.do("GET", "/api/v1/intakes/"+session.ID+"/materials?operation_id=iso-op&"+origin, "", "", false)
	var byOperation intake.MaterialView
	if operationRes.StatusCode != http.StatusOK || json.Unmarshal([]byte(operationBody), &byOperation) != nil || byOperation.ID != view.ID {
		t.Fatalf("origin operation lookup = %d %s", operationRes.StatusCode, operationBody)
	}
	singleRes, singleBody := m.do("GET", "/api/v1/intakes/"+session.ID+"/materials/"+view.ID+"?"+origin, "", "", false)
	var single intake.MaterialView
	if singleRes.StatusCode != http.StatusOK || json.Unmarshal([]byte(singleBody), &single) != nil || single.ID != view.ID {
		t.Fatalf("origin single metadata = %d %s", singleRes.StatusCode, singleBody)
	}
	contentRes, contentBody := m.do("GET", "/api/v1/intakes/"+session.ID+"/materials/"+view.ID+"/content?"+origin, "", "", false)
	if contentRes.StatusCode != http.StatusOK || contentBody != "iso-bytes" {
		t.Fatalf("origin content = %d %q", contentRes.StatusCode, contentBody)
	}
	if ok := m.do2("GET", "/api/v1/intakes/"+session.ID+"/materials?"+origin, "", "", false); ok != http.StatusOK {
		t.Fatalf("origin list status %d", ok)
	}
	// A different web owner on the same database cannot touch web:1 material.
	if _, err := m.svc.UploadMaterial(context.Background(), intake.MaterialScope{Owner: "web:2"}, "", intake.MaterialUpload{Name: "w2.png", ContentType: "image/png", OperationID: "w2-op", CreateKey: "k1", Repo: "acme/app", Data: []byte("w2")}); err != nil {
		t.Fatalf("web:2 upload: %v", err)
	}
	if _, _, err := m.svc.ReadMaterial(context.Background(), intake.MaterialScope{Owner: "web:2"}, "", view.ID); err == nil {
		t.Fatal("web:2 read web:1 session material")
	}
	if _, _, err := m.svc.ReadMaterial(context.Background(), intake.MaterialScope{Owner: "web:2"}, "", "mat_nowhere"); err == nil {
		t.Fatal("web:2 unknown read must still be not found")
	}
}

func TestIntakeMaterialOperationLookupPrecisionAndLimits(t *testing.T) {
	m := newMaterialHTTP(t)
	if need := m.do2("GET", "/api/v1/intake-materials?operation_id=op1", "", "", true); need != http.StatusBadRequest {
		t.Fatalf("operation query without repo status %d", need)
	}
	if need := m.do2("GET", "/api/v1/intake-materials?operation_id=op1&repo=acme/app", "", "", true); need != http.StatusBadRequest {
		t.Fatalf("web operation query without create_key status %d", need)
	}
	firstRes, firstBody := m.do("POST", "/api/v1/intake-materials?name=a.png&repo=acme/app&create_key=k1", "image/png", "one", true, "Idempotency-Key", "op1")
	if firstRes.StatusCode != http.StatusOK {
		t.Fatalf("upload k1 %d %s", firstRes.StatusCode, firstBody)
	}
	var first intake.MaterialView
	if err := json.Unmarshal([]byte(firstBody), &first); err != nil {
		t.Fatal(err)
	}
	secondRes, secondBody := m.do("POST", "/api/v1/intake-materials?name=a.png&repo=acme/app&create_key=k2", "image/png", "two", true, "Idempotency-Key", "op1")
	if secondRes.StatusCode != http.StatusOK {
		t.Fatalf("upload k2 %d %s", secondRes.StatusCode, secondBody)
	}
	var second intake.MaterialView
	if err := json.Unmarshal([]byte(secondBody), &second); err != nil || second.ID == first.ID {
		t.Fatalf("same operation id under another create key replayed: %s", secondBody)
	}
	var one intake.MaterialView
	res1, body1 := m.do("GET", "/api/v1/intake-materials?operation_id=op1&repo=acme/app&create_key=k1", "", "", true)
	if res1.StatusCode != http.StatusOK || json.Unmarshal([]byte(body1), &one) != nil || one.ID != first.ID {
		t.Fatalf("k1 operation = %d %s", res1.StatusCode, body1)
	}
	var two intake.MaterialView
	res2, body2 := m.do("GET", "/api/v1/intake-materials?operation_id=op1&repo=acme/app&create_key=k2", "", "", true)
	if res2.StatusCode != http.StatusOK || json.Unmarshal([]byte(body2), &two) != nil || two.ID != second.ID {
		t.Fatalf("k2 operation = %d %s", res2.StatusCode, body2)
	}
	if wrongRepo := m.do2("GET", "/api/v1/intake-materials?operation_id=op1&repo=acme/other&create_key=k1", "", "", true); wrongRepo != http.StatusNotFound {
		t.Fatalf("operation query with wrong repo status %d", wrongRepo)
	}
	sessRes, sessBody := m.do("POST", "/api/v1/intakes", "", `{"repo":"acme/app","input":{"id":"1","kind":"message","text":"需求"}}`, true, "Idempotency-Key", "prec-key")
	if sessRes.StatusCode != http.StatusOK {
		t.Fatalf("create intake %d %s", sessRes.StatusCode, sessBody)
	}
	var session intake.Session
	if err := json.Unmarshal([]byte(sessBody), &session); err != nil {
		t.Fatal(err)
	}
	m.do("POST", "/api/v1/intakes/"+session.ID+"/materials?name=b.txt", "text/plain", "bound", true, "Idempotency-Key", "op2")
	singleRes, singleBody := m.do("GET", "/api/v1/intakes/"+session.ID+"/materials?operation_id=op2", "", "", true)
	var single intake.MaterialView
	if singleRes.StatusCode != http.StatusOK || json.Unmarshal([]byte(singleBody), &single) != nil || single.ID == "" || strings.Contains(singleBody, `"materials"`) {
		t.Fatalf("session operation lookup = %d %s", singleRes.StatusCode, singleBody)
	}
}

func TestIntakeMaterialLegacyAttachmentsOverHTTP(t *testing.T) {
	m := newMaterialHTTP(t)
	payload := base64.StdEncoding.EncodeToString([]byte("legacy-bytes"))
	res, body := m.do("POST", "/api/v1/intakes", "", fmt.Sprintf(`{"repo":"acme/app","input":{"id":"1","kind":"message","text":"需求","attachments":[{"name":"legacy.txt","content_type":"text/plain","data_base64":"%s"},{"name":"需求图.png","content_type":"image/png","data_base64":"%s"}]}}`, payload, base64.StdEncoding.EncodeToString([]byte("png"))), true, "Idempotency-Key", "legacy-key")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("legacy create %d %s", res.StatusCode, body)
	}
	var session intake.Session
	if err := json.Unmarshal([]byte(body), &session); err != nil {
		t.Fatal(err)
	}
	listRes, listBody := m.do("GET", "/api/v1/intakes/"+session.ID+"/materials", "", "", true)
	var list struct {
		Materials []intake.MaterialView `json:"materials"`
	}
	if listRes.StatusCode != http.StatusOK || json.Unmarshal([]byte(listBody), &list) != nil || len(list.Materials) != 2 {
		t.Fatalf("legacy list = %d %s", listRes.StatusCode, listBody)
	}
	var legacy intake.MaterialView
	for _, item := range list.Materials {
		if item.Name == "legacy.txt" {
			legacy = item
		}
	}
	if legacy.ID == "" {
		t.Fatal("legacy attachment missing from list")
	}
	if legacy.Name != "legacy.txt" || legacy.SHA256 != digestSHA256("legacy-bytes") || legacy.Size != int64(len("legacy-bytes")) {
		t.Fatalf("legacy view = %+v", legacy)
	}
	replayRes, replayBody := m.do("GET", "/api/v1/intakes/"+session.ID+"/materials", "", "", true)
	var replay struct {
		Materials []intake.MaterialView `json:"materials"`
	}
	if replayRes.StatusCode != http.StatusOK || json.Unmarshal([]byte(replayBody), &replay) != nil || len(replay.Materials) != 2 {
		t.Fatalf("legacy list not stable = %d %s", replayRes.StatusCode, replayBody)
	}
	for _, item := range replay.Materials {
		if item.Name == "legacy.txt" && item.ID != legacy.ID {
			t.Fatalf("legacy id not stable: %s vs %s", item.ID, legacy.ID)
		}
	}
	contentRes, contentBody := m.do("GET", "/api/v1/intakes/"+session.ID+"/materials/"+legacy.ID+"/content", "", "", true)
	if contentRes.StatusCode != http.StatusOK || contentBody != "legacy-bytes" {
		t.Fatalf("legacy content = %d %q", contentRes.StatusCode, contentBody)
	}
	var cjk intake.MaterialView
	for _, item := range list.Materials {
		if item.Name == "需求图.png" {
			cjk = item
		}
	}
	if cjk.ID == "" {
		t.Fatal("chinese-named legacy attachment missing")
	}
	cjkRes, _ := m.do("GET", "/api/v1/intakes/"+session.ID+"/materials/"+cjk.ID+"/content", "", "", true)
	disposition := cjkRes.Header.Get("Content-Disposition")
	if cjkRes.StatusCode != http.StatusOK || !strings.Contains(disposition, "attachment") ||
		!strings.Contains(disposition, "filename*=UTF-8''%E9%9C%80%E6%B1%82%E5%9B%BE.png") {
		t.Fatalf("chinese content disposition = %d %q", cjkRes.StatusCode, disposition)
	}
}

func digestSHA256(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestReadMaterialBodyRejectsEmptyTruncatedAndOversize(t *testing.T) {
	rec := httptest.NewRecorder()
	empty := httptest.NewRequest("POST", "/x", strings.NewReader(""))
	if _, ok := readMaterialBody(rec, empty); ok {
		t.Fatal("empty body accepted")
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty body status %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	truncated := httptest.NewRequest("POST", "/x", &errReader{})
	if _, ok := readMaterialBody(rec, truncated); ok {
		t.Fatal("interrupted body accepted")
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("interrupted body status %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	oversize := httptest.NewRequest("POST", "/x", strings.NewReader(strings.Repeat("a", intake.MaxMaterialBytes+1)))
	if _, ok := readMaterialBody(rec, oversize); ok {
		t.Fatal("oversize body accepted")
	}
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize body status %d", rec.Code)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
