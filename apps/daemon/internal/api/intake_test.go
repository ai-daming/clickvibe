package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intake"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestIntakeHTTPVerifiedBrowserIdentityAndChannelIsolation(t *testing.T) {
	db := openStore(t, 100)
	now := time.Unix(1700000000, 0)
	service := intake.New(db, func(_ context.Context, name string) (config.Repo, error) {
		return config.Repo{Repo: name, BaseBranch: "dev", Enabled: true}, nil
	})
	h := New(Options{Store: db, Token: "test-token", Intake: service, Now: func() time.Time { return now }})
	cookie := authSessionCookie(t, authHTTP(h, "POST", "setup", authLoginBody, nil), false, now.Add(store.WebSessionTTL))
	same := []string{"Sec-Fetch-Site", "same-origin", "Origin", "http://example.com", "Idempotency-Key", "intake-web-key"}
	const path = "/api/v1/intakes"
	const browser = `{"repo":"acme/app","input":{"id":"1","kind":"message","text":"需求"}}`
	// Older clients must not silently turn an opt-out into ordinary work.
	const staleInput = `{"repo":"acme/app","input":{"id":"stale","kind":"message","text":"建","create_only":true}}`
	requireCode(t, authHTTP(h, "POST", path, staleInput, cookie, same...), http.StatusBadRequest)
	const actorSpoof = `{"repo":"acme/app","input":{"id":"1","kind":"message","text":"需求","actor":"other"}}`
	const feishu = `{"repo":"acme/app","origin":{"connector":"feishu:bot","conversation":"chat/root","requester":"requester"},"input":{"id":"original","kind":"message","text":"需求","actor":"requester"}}`
	if res := authHTTP(h, "POST", path, actorSpoof, cookie, same...); res.Code != http.StatusBadRequest {
		t.Fatalf("browser spoof status %d", res.Code)
	}
	const mentionSpoof = `{"repo":"acme/app","input":{"id":"1","kind":"message","text":"需求","mentions_others":true}}`
	requireCode(t, authHTTP(h, "POST", path, mentionSpoof, cookie, same...), http.StatusBadRequest)
	var web intake.Session
	if res := authHTTP(h, "POST", path, browser, cookie, same...); res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &web) != nil {
		t.Fatalf("web create failed: %d %s", res.Code, res.Body)
	}
	if web.Origin == nil || web.Origin.Requester != "web:1" {
		t.Fatalf("browser identity came from supplied fields: %+v", web)
	}
	replay := authHTTP(h, "POST", path, browser, cookie, same...)
	var duplicate intake.Session
	if replay.Code != http.StatusOK || json.Unmarshal(replay.Body.Bytes(), &duplicate) != nil || duplicate.ID != web.ID {
		t.Fatalf("browser replay created another conversation: %d %s", replay.Code, replay.Body)
	}
	bearer := []string{"Authorization", "Bearer test-token"}
	res := authHTTP(h, "POST", path, feishu, nil, bearer...)
	var channel intake.Session
	if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &channel) != nil {
		t.Fatalf("channel create failed: %d %s", res.Code, res.Body)
	}
	requireCode(t, authHTTP(h, "GET", path+"/"+channel.ID, "", cookie), http.StatusNotFound)
	requireCode(t, authHTTP(h, "GET", path+"/"+web.ID, "", nil, bearer...), http.StatusNotFound)
	const reconcile = `{"revision":1,"issue_number":42}`
	requireCode(t, authHTTP(h, "POST", path+"/"+web.ID+"/reconcile", reconcile, cookie, same...), http.StatusForbidden)
	requireCode(t, authHTTP(h, "POST", path+"/"+web.ID+"/reconcile", reconcile, nil, bearer...), http.StatusConflict)
	res = authHTTP(h, "GET", path+"?connector=feishu:bot&active=true", "", nil, bearer...)
	if res.Code != http.StatusOK || res.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("scoped channel listing status, cache = %d, %q", res.Code, res.Header().Get("Cache-Control"))
	}
	var list struct {
		Intakes []intake.Session `json:"intakes"`
	}
	if json.Unmarshal(res.Body.Bytes(), &list) != nil || len(list.Intakes) != 1 || list.Intakes[0].ID != channel.ID {
		t.Fatalf("channel listing returned foreign session: %s", res.Body)
	}
}
