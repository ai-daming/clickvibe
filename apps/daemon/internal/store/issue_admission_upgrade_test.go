package store

import (
	"testing"
	"time"
)

func TestUpgradePreservesWebApprovalBeforeDraft(t *testing.T) {
	path := t.TempDir() + "/state.db"
	db, err := Open(path, 25)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`
		INSERT INTO intake_sessions(id,owner,connector,conversation,repo,status,next_at,data) VALUES
		('button','owner','web','one','acme/app','processing',1,
		 '{"create_only":true,"pending":"summary","approved_id":"yes","messages":[
			{"id":"ask","role":"user","text":"原需求"},{"id":"yes","role":"user","text":"确认建单"},
			{"id":"other","role":"assistant","text":"其他消息"}]}'),
		('typed','owner','web','two','acme/app','paused',0,
		 '{"create_only":true,"pending":"summary","approved_id":"typed","messages":[
			{"id":"typed","role":"user","text":"按刚才的方案，保留导出功能"}]}'),
		('missing','owner','web','four','acme/app','paused',0,
		 '{"create_only":true,"pending":"summary","approved_id":"gone","messages":[
			{"id":"ask","role":"user","text":"原需求"}]}'),
		('normal','owner','web','three','acme/app','processing',1,
		 '{"create_only":false,"pending":"summary","approved_id":"yes","messages":[
			{"id":"yes","role":"user","text":"确认建单"}]}');
		PRAGMA user_version=41;`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path, 25)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for id, want := range map[string]string{
		"button":  "原需求|确认建单\n只建单，暂缓执行|其他消息",
		"typed":   "按刚才的方案，保留导出功能\n只建单，暂缓执行",
		"missing": "原需求",
		"normal":  "确认建单",
	} {
		var got string
		err := db.db.QueryRow(`SELECT group_concat(json_extract(m.value,'$.text'),'|' ORDER BY m.key)
			FROM intake_sessions s, json_each(CAST(s.data AS TEXT),'$.messages') m
			WHERE s.id=? AND json_type(CAST(s.data AS TEXT),'$.create_only') IS NULL`, id).Scan(&got)
		if err != nil || got != want {
			t.Errorf("%s: got %q, want %q: %v", id, got, want, err)
		}
	}
}

func TestUpgradeRechecksUnstartedIssuesAgainstGitHub(t *testing.T) {
	ctx := t.Context()
	path := t.TempDir() + "/state.db"
	db, err := Open(path, 25)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	const repo = "acme/app"
	const key = repo + "#534"
	if _, err = db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err = db.CommitDiscovery(ctx, repo, now, []Task{{Repo: repo, IssueNumber: 534, IssueKey: key, State: Queued, CreatedAt: now}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = db.db.Exec(`ALTER TABLE issue_bindings ADD COLUMN create_only INTEGER NOT NULL DEFAULT 0;
 ALTER TABLE task_specs ADD COLUMN create_only INTEGER NOT NULL DEFAULT 0;`); err != nil {
		t.Fatal(err)
	}
	if _, err = db.db.Exec(`
 INSERT INTO issue_bindings(issue_key,intake_id,admitted,create_only,require_spec) VALUES('acme/app#534','topic',0,1,0);
 INSERT INTO intake_sessions(id,owner,connector,conversation,repo,status,next_at,data) VALUES
 ('topic','','feishu:bot','thread','acme/app','completed',0,'{"issue_key":"acme/app#534","create_only":true}'),
 ('draft','','feishu:bot','pending','acme/app','processing',0,'{"lead_draft":{"title":"pending"},"create_only":true}');
 PRAGMA user_version=41;`); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path, 25)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if held, err := db.GetDeferred(ctx, repo); err != nil || len(held) != 1 || held[0] != key {
		t.Fatalf("legacy issue not scheduled for recheck: %v, %v", held, err)
	}
	if _, ok, err := db.Claim(ctx, 1, []string{repo}); err != nil || ok {
		t.Fatalf("claim before GitHub recheck: %v %v", ok, err)
	}
	var count int
	if err := db.db.QueryRow(`SELECT count(*) FROM pragma_table_info('issue_bindings') WHERE name='create_only'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("legacy binding column %d: %v", count, err)
	}
	if err := db.db.QueryRow(`SELECT count(*) FROM pragma_table_info('task_specs') WHERE name='create_only'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("legacy spec column %d: %v", count, err)
	}
	var label string
	if err := db.db.QueryRow(`SELECT json_extract(CAST(data AS TEXT),'$.lead_draft.labels[0]') FROM intake_sessions WHERE id='draft'`).Scan(&label); err != nil || label != "clickvibe:ignore" {
		t.Fatalf("lost pending write label %q: %v", label, err)
	}
	if err := db.CommitDiscovery(ctx, repo, now.Add(time.Minute), []Task{{Repo: repo, IssueNumber: 534, IssueKey: key, State: Queued, CreatedAt: now}}, nil); err != nil {
		t.Fatal(err)
	}
	if claimed, ok, err := db.Claim(ctx, 1, []string{repo}); err != nil || !ok || claimed.IssueKey != key {
		t.Fatalf("normal admission after recheck: %v %v %v", claimed, ok, err)
	}
}
