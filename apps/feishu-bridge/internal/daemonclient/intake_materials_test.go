package daemonclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

var testOrigin = &IntakeOrigin{Connector: "feishu:bot", Conversation: "chat/root", Requester: "ou_owner"}

func notFoundJSON(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	fmt.Fprint(w, `{"error":{"code":"not_found","message":"no such operation"}}`)
}

func TestUploadIntakeMaterialVerifiesThenSendsRawBytes(t *testing.T) {
	var calls []string
	var gotBody []byte
	var gotKey, gotCT string
	var gotQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		requireBearer(t, r)
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/v1/intake-materials":
			q := r.URL.Query()
			if q.Get("operation_id") != "op1" || q.Get("repo") != "acme/app" || q.Has("create_key") {
				t.Errorf("lookup query = %s", r.URL.RawQuery)
			}
			if q.Get("connector") == "" || q.Get("conversation") == "" || q.Get("requester") == "" {
				t.Errorf("lookup missing origin triple: %s", r.URL.RawQuery)
			}
			notFoundJSON(w)
		case r.Method == "POST" && r.URL.Path == "/api/v1/intake-materials":
			gotKey = r.Header.Get("Idempotency-Key")
			gotCT = r.Header.Get("Content-Type")
			gotQuery = r.URL.Query()
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read body: %v", err)
			}
			gotBody = body
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"mat_1","name":"a.png","content_type":"image/png","size":11,"state":"received"}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := newNodeClient(t, srv)

	view, err := c.UploadIntakeMaterial(context.Background(), testOrigin, "acme/app", "op1", "a.png", "image/png", []byte("hello-bytes"))
	if err != nil {
		t.Fatalf("UploadIntakeMaterial: %v", err)
	}
	if len(calls) != 2 || calls[0] != "GET /api/v1/intake-materials" || calls[1] != "POST /api/v1/intake-materials" {
		t.Fatalf("calls = %v, want verify-then-upload", calls)
	}
	if !bytes.Equal(gotBody, []byte("hello-bytes")) {
		t.Fatalf("upload body = %q, want raw bytes (not base64)", gotBody)
	}
	if gotKey != "op1" || gotCT != "image/png" {
		t.Fatalf("key/content-type = %q/%q", gotKey, gotCT)
	}
	if gotQuery.Get("name") != "a.png" || gotQuery.Get("repo") != "acme/app" || gotQuery.Has("create_key") {
		t.Fatalf("upload query = %s", gotQuery.Encode())
	}
	if gotQuery.Get("connector") != testOrigin.Connector || gotQuery.Get("conversation") != testOrigin.Conversation || gotQuery.Get("requester") != testOrigin.Requester {
		t.Fatalf("upload query missing origin triple: %s", gotQuery.Encode())
	}
	if view.ID != "mat_1" || view.Name != "a.png" || view.ContentType != "image/png" || view.Size != 11 || view.State != "received" {
		t.Fatalf("view = %+v", view)
	}
}

func TestIntakeMaterialReplayRejectsDifferentBytes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != "GET" {
			t.Error("must not upload a different file on the same operation")
		}
		writer.Header().Set("Content-Type", "application/json")
		fmt.Fprint(writer, `{"id":"old","name":"a.png","content_type":"image/png","size":4,"sha256":"0000000000000000000000000000000000000000000000000000000000000000"}`)
	}))
	defer server.Close()
	client := newNodeClient(t, server)
	if _, err := client.UploadIntakeMaterial(t.Context(), testOrigin, "acme/app", "op1", "a.png", "image/png", []byte("data")); err == nil {
		t.Error("changed first upload was silently adopted")
	}
	if _, err := client.UploadSessionMaterial(t.Context(), "session", testOrigin, "op2", "a.png", "image/png", []byte("data")); err == nil {
		t.Error("changed session upload was silently adopted")
	}
}

func TestUploadIntakeMaterialReplaysKnownOperationWithoutResending(t *testing.T) {
	var posts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			posts++
		}
		requireBearer(t, r)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"mat_kept","name":"a.png","content_type":"image/png","size":4,"state":"received"}`)
	}))
	defer srv.Close()
	c := newNodeClient(t, srv)

	view, err := c.UploadIntakeMaterial(context.Background(), testOrigin, "acme/app", "op1", "a.png", "image/png", []byte("data"))
	if err != nil {
		t.Fatalf("reconciling replay: %v", err)
	}
	if posts != 0 {
		t.Fatalf("known operation was re-uploaded (%d POSTs)", posts)
	}
	if view.ID != "mat_kept" {
		t.Fatalf("view = %+v", view)
	}
}

func TestUploadIntakeMaterialUnknownOutcomeNeverBlindRetries(t *testing.T) {
	var posts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			posts++
		}
		requireBearer(t, r)
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"error":{"code":"internal_error","message":"boom"}}`)
	}))
	defer srv.Close()
	c := newNodeClient(t, srv)

	_, err := c.UploadIntakeMaterial(context.Background(), testOrigin, "acme/app", "op1", "a.png", "image/png", []byte("data"))
	if err == nil {
		t.Fatal("unknown outcome must surface as error")
	}
	errMustNotLeakToken(t, err)
	if posts != 0 {
		t.Fatalf("upload POSTed past an unverifiable lookup (%d POSTs)", posts)
	}
	var apiErr *Error
	if !strings.Contains(err.Error(), "500") {
		t.Fatalf("error = %v, want typed status", err)
	}
	_ = apiErr
}

func TestUploadIntakeMaterialValidationWithoutRequest(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		fmt.Fprint(w, `{"id":"known","name":"a.png","content_type":"image/png","size":1,"sha256":"2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881"}`)
	}))
	defer srv.Close()
	c := newNodeClient(t, srv)
	data := []byte("x")
	cases := []struct {
		name       string
		origin     *IntakeOrigin
		repo       string
		operation  string
		material   string
		content    string
		data       []byte
		wantErrors bool
	}{
		{"ok", testOrigin, "acme/app", "op1", "a.png", "image/png", data, false},
		{"nil origin", nil, "acme/app", "op1", "a.png", "image/png", data, true},
		{"partial origin", &IntakeOrigin{Connector: "feishu:bot", Requester: "ou_owner"}, "acme/app", "op1", "a.png", "image/png", data, true},
		{"bad repo", testOrigin, "acme", "op1", "a.png", "image/png", data, true},
		{"empty operation", testOrigin, "acme/app", "", "a.png", "image/png", data, true},
		{"empty name", testOrigin, "acme/app", "op1", "", "image/png", data, true},
		{"oversize name", testOrigin, "acme/app", "op1", strings.Repeat("n", 300), "image/png", data, true},
		{"empty data", testOrigin, "acme/app", "op1", "a.png", "image/png", nil, true},
		{"oversize data", testOrigin, "acme/app", "op1", "a.png", "image/png", make([]byte, maxIntakeMaterialBytes+1), true},
	}
	for _, tc := range cases {
		baseline := hits
		_, err := c.UploadIntakeMaterial(context.Background(), tc.origin, tc.repo, tc.operation, tc.material, tc.content, tc.data)
		if (err != nil) != tc.wantErrors {
			t.Fatalf("%s: err = %v, wantErrors %v", tc.name, err, tc.wantErrors)
		}
		errMustNotLeakToken(t, err)
		// A valid case legitimately reaches the verify lookup; a rejected
		// case must fail before any request.
		if tc.wantErrors && hits != baseline {
			t.Fatalf("%s: validation failure issued %d requests", tc.name, hits-baseline)
		}
	}
}

func TestUploadSessionMaterialUsesSessionOriginWithoutCreateKey(t *testing.T) {
	var uploadQuery url.Values
	var uploadBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireBearer(t, r)
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/v1/intakes/sess-1/materials":
			if r.URL.Query().Get("operation_id") != "op2" {
				t.Errorf("session lookup query = %s", r.URL.RawQuery)
			}
			notFoundJSON(w)
		case r.Method == "POST" && r.URL.Path == "/api/v1/intakes/sess-1/materials":
			uploadQuery = r.URL.Query()
			if r.Header.Get("Idempotency-Key") != "op2" {
				t.Errorf("Idempotency-Key = %q", r.Header.Get("Idempotency-Key"))
			}
			uploadBody, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"mat_2","intake_id":"sess-1","name":"voice-note.opus","content_type":"audio/ogg","size":5,"state":"received"}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := newNodeClient(t, srv)

	view, err := c.UploadSessionMaterial(context.Background(), "sess-1", testOrigin, "op2", "voice-note.opus", "audio/ogg", []byte("bytes"))
	if err != nil {
		t.Fatalf("UploadSessionMaterial: %v", err)
	}
	if uploadQuery.Get("create_key") != "" {
		t.Fatalf("session upload carried create_key: %s", uploadQuery.Encode())
	}
	if uploadQuery.Get("connector") == "" || uploadQuery.Get("conversation") == "" || uploadQuery.Get("requester") == "" {
		t.Fatalf("session upload missing origin triple: %s", uploadQuery.Encode())
	}
	if !bytes.Equal(uploadBody, []byte("bytes")) {
		t.Fatalf("session upload body = %q", uploadBody)
	}
	if view.ID != "mat_2" || view.IntakeID != "sess-1" {
		t.Fatalf("view = %+v", view)
	}

	// Session-scoped reads use the same session origin (the original
	// requester), not the caller-side actor.
	var listQuery url.Values
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireBearer(t, r)
		if r.Method != "GET" || r.URL.Path != "/api/v1/intakes/sess-1/materials" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		listQuery = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"materials":[{"id":"mat_2","intake_id":"sess-1","name":"voice-note.opus"}]}`)
	}))
	defer srv2.Close()
	c2 := newNodeClient(t, srv2)
	list, err := c2.ListIntakeMaterials(context.Background(), "sess-1", testOrigin)
	if err != nil || len(list) != 1 || list[0].ID != "mat_2" {
		t.Fatalf("list = %v %v", list, err)
	}
	if listQuery.Get("requester") != testOrigin.Requester || listQuery.Get("connector") == "" || listQuery.Get("conversation") == "" {
		t.Fatalf("list query missing origin triple: %s", listQuery.Encode())
	}
}

func TestReadIntakeMaterialContentIsBoundedAndSanitized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireBearer(t, r)
		if r.Method != "GET" || r.URL.Path != "/api/v1/intakes/sess-1/materials/mat_9/content" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("requester") != testOrigin.Requester {
			t.Errorf("content query missing origin: %s", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write([]byte("raw-material-bytes"))
	}))
	defer srv.Close()
	c := newNodeClient(t, srv)

	data, err := c.ReadIntakeMaterialContent(context.Background(), "sess-1", testOrigin, "mat_9", 1024)
	if err != nil || string(data) != "raw-material-bytes" {
		t.Fatalf("content = %q %v", data, err)
	}

	// Oversize reads stop at the caller bound instead of buffering forever.
	oversize := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(make([]byte, 2048))
	}))
	defer oversize.Close()
	c2 := newNodeClient(t, oversize)
	if _, err := c2.ReadIntakeMaterialContent(context.Background(), "sess-1", testOrigin, "mat_9", 100); err == nil || !strings.Contains(err.Error(), "100") {
		t.Fatalf("oversize read err = %v", err)
	}

	// Invalid bounds are rejected before any request.
	if _, err := c.ReadIntakeMaterialContent(context.Background(), "sess-1", testOrigin, "mat_9", 0); err == nil {
		t.Fatal("zero bound accepted")
	}
	if _, err := c.ReadIntakeMaterialContent(context.Background(), "sess-1", testOrigin, "mat_9", maxIntakeMaterialBytes+1); err == nil {
		t.Fatal("bound above the protocol cap accepted")
	}

	// Daemon error bodies stay bounded and redacted.
	leak := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, `{"error":{"code":"forbidden","message":"token %s rejected"}}`, testToken)
	}))
	defer leak.Close()
	c3 := newNodeClient(t, leak)
	_, err = c3.ReadIntakeMaterialContent(context.Background(), "sess-1", testOrigin, "mat_9", 1024)
	if err == nil {
		t.Fatal("forbidden read must fail")
	}
	errMustNotLeakToken(t, err)
	var apiErr *Error
	if _, ok := err.(*Error); !ok {
		t.Fatalf("err = %T, want *Error", err)
	}
	_ = apiErr
}

func TestIntakeProtocolCarriesSpecAndMaterialFields(t *testing.T) {
	var createPayload map[string]any
	var inputPayload map[string]any
	var listPayload string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireBearer(t, r)
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/v1/intakes":
			body, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(body, &createPayload); err != nil {
				t.Errorf("create payload: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"sess-1","repo":"acme/app","status":"processing","create_only":true,"spec_status":"asking","spec_summary":"draft","spec_question":"哪里?","spec_revision":2,"scope_revision":5,"messages":[{"id":"m1","role":"user","text":"需求","attachments":[{"id":"mat_1","name":"a.png","content_type":"image/png"}]}]}`)
		case r.Method == "POST" && r.URL.Path == "/api/v1/intakes/sess-1/inputs":
			body, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(body, &inputPayload); err != nil {
				t.Errorf("input payload: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"sess-1","repo":"acme/app","status":"processing","revision":4}`)
		case r.Method == "GET" && r.URL.Path == "/api/v1/intakes":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"intakes":[{"id":"sess-2","repo":"acme/app","status":"spec_wait","spec_question":"which screen?","create_only":false,"spec_revision":7,"scope_revision":9}]}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := newNodeClient(t, srv)

	session, err := c.CreateIntake(context.Background(), "acme/app", testOrigin, IntakeInput{
		ID: "om_first", Kind: "message", Actor: "ou_owner", Text: "需求",
		CreateOnly: true,
		Attachments: []IntakeAttachment{
			{ID: "mat_1", Name: "a.png", ContentType: "image/png"},
		},
	})
	if err != nil {
		t.Fatalf("CreateIntake: %v", err)
	}
	if session.SpecStatus != "asking" || session.SpecSummary != "draft" || session.SpecQuestion != "哪里?" ||
		session.SpecRevision != 2 || session.ScopeRevision != 5 || !session.CreateOnly {
		t.Fatalf("session spec fields = %+v", session)
	}
	if len(session.Messages) != 1 || len(session.Messages[0].Attachments) != 1 || session.Messages[0].Attachments[0].ID != "mat_1" {
		t.Fatalf("session messages = %+v", session.Messages)
	}
	atts, _ := createPayload["input"].(map[string]any)["attachments"].([]any)
	if len(atts) != 1 {
		t.Fatalf("create payload attachments = %v", createPayload["input"])
	}
	first, _ := atts[0].(map[string]any)
	if first["id"] != "mat_1" || first["data_base64"] != nil {
		t.Fatalf("wire attachment = %v, want id without inline bytes", first)
	}
	if createPayload["input"].(map[string]any)["create_only"] != true {
		t.Fatalf("create_only missing on wire: %v", createPayload["input"])
	}

	// approve_issue_edit requires a positive revision before any request.
	if _, err := c.SubmitIntake(context.Background(), "sess-1", IntakeInput{ID: "om_edit", Kind: "approve_issue_edit", Actor: "ou_owner", Revision: 0}); err == nil {
		t.Fatal("approve_issue_edit without positive revision accepted")
	}
	if _, err := c.SubmitIntake(context.Background(), "sess-1", IntakeInput{ID: "om_edit", Kind: "approve_issue_edit", Actor: "ou_owner", Revision: -1}); err == nil {
		t.Fatal("approve_issue_edit with negative revision accepted")
	}
	if _, err := c.SubmitIntake(context.Background(), "sess-1", IntakeInput{ID: "om_edit", Kind: "approve_issue_edit", Actor: "ou_owner", Revision: 3}); err != nil {
		t.Fatalf("approve_issue_edit with revision 3: %v", err)
	}
	if inputPayload["kind"] != "approve_issue_edit" || inputPayload["revision"] != float64(3) {
		t.Fatalf("input payload = %v", inputPayload)
	}

	sessions, err := c.Intakes(context.Background(), "", "", false)
	if err != nil {
		t.Fatalf("Intakes: %v", err)
	}
	if len(sessions) != 1 || sessions[0].SpecQuestion != "which screen?" || sessions[0].SpecRevision != 7 || sessions[0].ScopeRevision != 9 {
		t.Fatalf("listed sessions = %+v", sessions)
	}
	_ = listPayload
}

func TestArtifactReceiptInputValidation(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer srv.Close()
	c := newNodeClient(t, srv)
	cases := []struct {
		name        string
		input       IntakeInput
		wantFailure bool
	}{
		{"delivered receipt", IntakeInput{ID: "om_receipt1", Kind: "artifact_receipt", Actor: "ou_owner", ArtifactID: "mat_1", DeliveryState: "delivered", DeliveredMessageID: "om_msg9"}, false},
		{"failed receipt", IntakeInput{ID: "om_receipt2", Kind: "artifact_receipt", Actor: "ou_owner", ArtifactID: "mat_1", DeliveryState: "failed"}, false},
		{"unknown receipt", IntakeInput{ID: "om_receipt3", Kind: "artifact_receipt", Actor: "ou_owner", ArtifactID: "mat_1", DeliveryState: "unknown"}, false},
		{"missing artifact id", IntakeInput{ID: "om_receipt4", Kind: "artifact_receipt", Actor: "ou_owner", DeliveryState: "failed"}, true},
		{"missing delivery state", IntakeInput{ID: "om_receipt5", Kind: "artifact_receipt", Actor: "ou_owner", ArtifactID: "mat_1"}, true},
		{"foreign delivery state", IntakeInput{ID: "om_receipt6", Kind: "artifact_receipt", Actor: "ou_owner", ArtifactID: "mat_1", DeliveryState: "sent"}, true},
		{"delivered without message id", IntakeInput{ID: "om_receipt7", Kind: "artifact_receipt", Actor: "ou_owner", ArtifactID: "mat_1", DeliveryState: "delivered"}, true},
	}
	for _, tc := range cases {
		baseline := hits
		_, err := c.SubmitIntake(context.Background(), "sess-1", tc.input)
		if (err != nil) != tc.wantFailure {
			t.Fatalf("%s: err = %v, wantFailure %v", tc.name, err, tc.wantFailure)
		}
		errMustNotLeakToken(t, err)
		// Valid receipts legitimately reach the daemon; rejected receipts
		// must fail before any request.
		if tc.wantFailure && hits != baseline {
			t.Fatalf("%s: validation failure issued %d requests", tc.name, hits-baseline)
		}
	}
}
