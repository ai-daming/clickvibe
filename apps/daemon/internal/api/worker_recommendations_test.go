package api

import (
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestWorkerRecommendationsRequireHumanDecision(t *testing.T) {
	ctx := t.Context()
	db := openStore(t, 100)
	task := insertTask(t, db)
	actor := store.Actor{TaskID: task.ID, ID: "w-one", Role: "worker", WorkerIdentity: "W-one"}
	if err := db.Change(ctx, func(tx *store.Tx) error { return tx.CreateActor(&actor) }); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)
	h := New(Options{Store: db, Token: "test-token", Now: func() time.Time { return now }})
	cookie := authSessionCookie(t, authHTTP(h, "POST", "setup", authLoginBody, nil), false, now.Add(store.WebSessionTTL))
	const path = "/api/v1/worker-recommendations"
	if err := db.RecommendWorker(ctx, task.ID, actor.WorkerIdentity, "独立定位问题"); err != nil {
		t.Fatal(err)
	}
	requireCode(t, authHTTP(h, "GET", path, "", nil), 401)
	requireCode(t, authHTTP(h, "POST", path+"/1/approved", "", nil, "Authorization", "Bearer test-token"), 403)
	requireCode(t, authHTTP(h, "POST", path+"/1/approved", "", cookie), 403)
	list := authHTTP(h, "GET", path, "", cookie)
	requireCode(t, list, 200)
	if rec := authHTTP(h, "GET", path+"/1/history", "", cookie); !strings.Contains(rec.Body.String(), "test issue") {
		t.Fatal(rec.Body.String())
	}
	if !strings.Contains(list.Body.String(), "独立定位问题") {
		t.Fatal(list.Body.String())
	}
	decide := func(action string, status int) {
		t.Helper()
		requireCode(t, authHTTP(h, "POST", path+action, "", cookie, "Sec-Fetch-Site", "same-origin"), status)
	}
	decide("/1/declined", 200)
	decide("/1/approved", 409)
	if err := db.EditWorkerProfile(ctx, task.ID, actor.ID, "name", "early"); err == nil {
		t.Fatal("rejected intern named")
	}
	if err := db.RecommendWorker(ctx, task.ID, actor.WorkerIdentity, "再次合作"); err != nil {
		t.Fatal(err)
	}
	decide("/2/approved", 200)
	decide("/2/approved", 200)
	if err := db.EditWorkerProfile(ctx, task.ID, actor.ID, "name", "林川"); err != nil {
		t.Fatal(err)
	}
	if rec := authHTTP(h, "GET", path+"?status=approved", "", cookie); !strings.Contains(rec.Body.String(), "林川") {
		t.Fatal(rec.Body.String())
	}
}
