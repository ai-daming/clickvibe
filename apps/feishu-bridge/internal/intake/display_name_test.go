package intake

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// ---------------------------------------------------------------------------
// Offline display-name regression: the nonblank Feishu resource name is
// captured separately from the hash-prefixed, length-bounded local FileName
// and drives the sender-visible manual listings — in the normal promotion
// receipt and in the durable ordered journal that --issue reconciliation
// renders. Everything runs through the PRODUCTION Feishu downloader over
// httptest with real SQLite. No external requests, no network.
// ---------------------------------------------------------------------------

// reviewDisplayName is a long multibyte sender-visible file name: far beyond
// the local safeFilename bound, so it can never collide with the stored
// local FileName.
func reviewDisplayName() string {
	return strings.Repeat("需求", 20) + "-最终签字版.pdf"
}

// reviewHashPrefix matches the transport's digest-prefixed local names.
var reviewHashPrefix = regexp.MustCompile(`^[0-9a-f]{12}-`)

// newReviewDownloaderEnv starts the shared fixture: a promotion env whose
// Download option is the production Feishu client talking to a local
// httptest server (token + one file resource). Returns the server (for
// closing) and the env.
func newReviewDownloaderEnv(t *testing.T) *promotionEnv {
	t.Helper()
	env := newPromotionEnv(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"tenant_access_token":"fixture","expire":3600}`)
	})
	mux.HandleFunc("/open-apis/im/v1/messages/om_confirm/resources/file1", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "local PDF fixture")
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	client := feishu.New(feishu.Options{Domain: server.URL, AppID: "cli_fixture", AppSecret: "fixture", HTTPClient: server.Client()})
	env.svc.opts.Download = func(ctx context.Context, _, id string, res feishu.Resource, dir string, limit int64) (feishu.Attachment, error) {
		return client.Download(ctx, id, res, dir, limit)
	}
	return env
}

// submitReviewConfirmation sends the confirmation message carrying the given
// file resource and drives the promotion to its settled outcome.
func submitReviewConfirmation(t *testing.T, env *promotionEnv, res feishu.Resource) {
	t.Helper()
	env.ag.results = []Result{completeResult("om_confirm")}
	if err := env.svc.Submit(context.Background(), testRoute, feishu.Message{
		MessageID: "om_confirm", RootID: env.intake.RootMessageID,
		ChatID: testRoute.ChatID, SenderOpenID: attRequester, Text: "请新建 Issue：修复附件中描述的显示问题",
		Resources: []feishu.Resource{res},
	}); err != nil {
		t.Fatal(err)
	}
	env.process()
}

// TestReviewDownloadedFileRetainsNameInPromotionReceipt pins the normal
// path: a file resource with a long multibyte Feishu name is flagged
// manual_required (files never upload), the row keeps the sender-visible
// name separately from the hash-prefixed local FileName, and the promotion
// receipt lists the original name in full next to the actual Issue URL.
func TestReviewDownloadedFileRetainsNameInPromotionReceipt(t *testing.T) {
	env := newReviewDownloaderEnv(t)
	displayName := reviewDisplayName()
	submitReviewConfirmation(t, env, feishu.Resource{Key: "file1", Kind: "file", Name: displayName})

	rows := env.attachmentRows()
	if env.intake.State != StatePromoted || env.gh.createCount() != 1 || env.gh.uploadCount() != 0 ||
		len(rows) != 1 || rows[0].UploadState != store.AttachmentManualRequired {
		t.Fatalf("unexpected promotion state=%s rows=%+v", env.intake.State, rows)
	}
	// The names stay separated: the sender-visible name is preserved and
	// the local disk name stays hash-prefixed and bounded (never the
	// original name, never used beyond the message attachment directory).
	if rows[0].DisplayName != displayName || rows[0].FileName == displayName {
		t.Fatalf("display name not preserved separately: %+v", rows[0])
	}
	if !reviewHashPrefix.MatchString(rows[0].FileName) || len(rows[0].FileName) > 128 {
		t.Fatalf("local FileName must stay hash-prefixed and bounded: %q", rows[0].FileName)
	}
	if !strings.HasPrefix(rows[0].LocalPath, env.attDir+"/") {
		t.Fatalf("local path escaped the attachment workspace: %q", rows[0].LocalPath)
	}
	// Uploads keep the local FileName as the API filename; nothing uploaded
	// here, but the listing name must be the sender-visible one either way.
	if name := rows[0].ManualListName(); name != displayName {
		t.Fatalf("manual listing lost the display name: %q", name)
	}
	receipt := env.receiptText()
	if !strings.Contains(receipt, "/issues/101") || !strings.Contains(receipt, displayName) {
		t.Fatalf("receipt lost the sender-visible filename %q: %s", displayName, receipt)
	}
	if strings.Contains(receipt, rows[0].FileName) {
		t.Fatalf("receipt must not leak the hash-prefixed local name: %s", receipt)
	}
}

// TestDisplayNamePopulatesRecoveryJournalForReconciliation pins the durable
// ordered journal: when the create outcome becomes unknown AFTER the
// issue-create marker, the manual snapshot committed with the marker carries
// the sender-visible display name, so --issue reconciliation renders the
// same name the live receipt would have shown.
func TestDisplayNamePopulatesRecoveryJournalForReconciliation(t *testing.T) {
	env := newReviewDownloaderEnv(t)
	displayName := reviewDisplayName()
	env.gh.createErr = errors.New("gh issue create: transport error")
	submitReviewConfirmation(t, env, feishu.Resource{Key: "file1", Kind: "file", Name: displayName})

	if env.intake.State != StatePromotionUnknwn {
		t.Fatalf("intake state = %s, want promotion_unknown", env.intake.State)
	}
	rows := env.attachmentRows()
	if len(rows) != 1 || rows[0].UploadState != store.AttachmentManualRequired || rows[0].DisplayName != displayName {
		t.Fatalf("attachment rows = %+v, want one manual_required row keeping the display name", rows)
	}
	if !reflect.DeepEqual(env.intake.ManualAttachmentNames, []string{displayName}) {
		t.Fatalf("recovery journal = %v, want exactly the display name", env.intake.ManualAttachmentNames)
	}
}

// TestUnnamedResourceReceiptFallsBackToLocalFileName pins the unnamed
// fallback: a resource with a blank Feishu name stores an empty display
// name and the receipt falls back to the stored local FileName.
func TestUnnamedResourceReceiptFallsBackToLocalFileName(t *testing.T) {
	env := newReviewDownloaderEnv(t)
	submitReviewConfirmation(t, env, feishu.Resource{Key: "file1", Kind: "file", Name: ""})

	rows := env.attachmentRows()
	if env.intake.State != StatePromoted || len(rows) != 1 || rows[0].UploadState != store.AttachmentManualRequired {
		t.Fatalf("unexpected promotion state=%s rows=%+v", env.intake.State, rows)
	}
	if rows[0].DisplayName != "" {
		t.Fatalf("blank resource name must store an empty display name: %+v", rows[0])
	}
	if !reviewHashPrefix.MatchString(rows[0].FileName) {
		t.Fatalf("local FileName must stay hash-prefixed: %q", rows[0].FileName)
	}
	if rows[0].ManualListName() != rows[0].FileName {
		t.Fatalf("unnamed row must fall back to the local file name: %q", rows[0].ManualListName())
	}
	receipt := env.receiptText()
	if !strings.Contains(receipt, "/issues/101") || !strings.Contains(receipt, rows[0].FileName) {
		t.Fatalf("receipt lost the fallback local filename %q: %s", rows[0].FileName, receipt)
	}
}
