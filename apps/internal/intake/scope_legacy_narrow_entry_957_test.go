package intake

import (
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
)

// legacyScopeVerifierScript builds a model script like the existing
// legacy-narrow fixtures: the isolated verifier's grant/deny decision is
// scripted by whether the work-intent prompt names the dropped items, and
// the ordinary path performs the legacy prepare + single create.
func legacyScopeVerifierScript(t *testing.T, grant bool) string {
	var b strings.Builder
	b.WriteString(`prompt=$(cat)
case "$prompt" in
  *"Determine only whether"*)
    case "$prompt" in
      *"would drop"*)
`)
	if grant {
		b.WriteString(`        curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '
` + issueTestRPC(t, 9, "cv_authorize_issue", `{}`) + `' "$CLICKVIBE_MCP" >/dev/null || exit 23
`)
	} else {
		b.WriteString(`        printf '%s' '没有明确要求只做这一项。'
`)
	}
	b.WriteString(`        ;;
      *) printf '%s' '没有明确要求。'
    esac ;;
  *)
`)
	for i, c := range []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: issueTestDraftJSON},
	} {
		p := issueTestRPC(t, i+1, c.name, c.args)
		b.WriteString("    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " + issueTestShellQuote(p) + " \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n")
	}
	b.WriteString(`    printf '%s' '已提交。'
esac
`)
	return issueTestWriteScript(t, "model.sh", b.String())
}

// A verifier-confirmed legacy single-item narrowing retires the old
// multi-item scope: the capable handoff must carry the typed invalidation
// so the Connector's old start entry becomes inexecutable (#957 — the
// executed single write must never leave the old group entry live).
func TestLegacyNarrowedWriteRetiresScopeEntry(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	h := issueTestHandler(t, srv, legacyScopeVerifierScript(t, true))
	scope := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{jsonItem(t, scopeWorkbenchItem("", "")), jsonItem(t, scopeOpsItem(""))}}
	q := capableRequest("scope-legacy-narrow-entry",
		dialog.Message{ID: "m-narrow-entry", Role: "user", Text: "这次明确只建修复登录超时，运维区先不做"})
	q.ProposalScope = &scope
	resp := issueTestPostOK(t, h, issueTestToken, q)
	creates := backend.createLog()
	if len(creates) != 1 || creates[0].Title != "修复登录超时" {
		t.Fatalf("the verifier-confirmed narrowing must still write the single item: %+v resp=%+v", creates, resp)
	}
	if resp.Scope == nil || resp.Scope.Disposition != dialog.ScopeInvalid || resp.Scope.Authorized {
		t.Fatalf("a narrowed legacy write must hand back the typed invalidation without authorization: %+v", resp.Scope)
	}
}

// The same legacy single-item write without a verifier-confirmed narrowing
// is still refused with no write; the refusal keeps the existing typed
// outcome instead of inheriting the narrowing invalidation.
func TestLegacyUnverifiedNarrowRefusedKeepsOutcome(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	h := issueTestHandler(t, srv, legacyScopeVerifierScript(t, false))
	scope := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{jsonItem(t, scopeWorkbenchItem("", "")), jsonItem(t, scopeOpsItem(""))}}
	q := capableRequest("scope-legacy-narrow-denied",
		dialog.Message{ID: "m-narrow-denied", Role: "user", Text: "开工吧，就建修复登录超时那张"})
	q.ProposalScope = &scope
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("an unverified narrowing must not write: %+v", creates)
	}
	if resp.Question != "我们继续讨论，暂时没有建单。" {
		t.Fatalf("the denied legacy create must keep the truthful no-write reply: %+v", resp)
	}
	if resp.Scope == nil || resp.Scope.Disposition != dialog.ScopeKept || resp.Scope.Authorized {
		t.Fatalf("the unverified attempt must keep the agreed scope without authorization: %+v", resp.Scope)
	}
}
