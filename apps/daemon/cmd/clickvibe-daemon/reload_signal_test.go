package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestDaemonReloadsNodeCapacityOnSIGHUP(t *testing.T) {
	fixture := newSmokeConfig(t)
	child := startSmokeDaemon(t, fixture)
	data, err := os.ReadFile(fixture.path)
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]json.RawMessage
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	reload := func(tasks, pi string) {
		t.Helper()
		config["max_concurrent_tasks"] = json.RawMessage(tasks)
		if pi == "" {
			delete(config, "max_concurrent_pi_turns")
		} else {
			config["max_concurrent_pi_turns"] = json.RawMessage(pi)
		}
		data, err := json.Marshal(config)
		if err != nil {
			t.Fatal(err)
		}
		next := fixture.path + ".new"
		if err := os.WriteFile(next, data, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, fixture.path); err != nil {
			t.Fatal(err)
		}
		if err := child.cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
	}
	// A skipped reload names the offending Pi field and the positive
	// integer rule on one line; the invalid node skip never mentions the
	// Pi field, so this can only match the invalid Pi reload.
	skipNamesPi := func() bool {
		log, err := os.ReadFile(child.log)
		if err != nil {
			return false
		}
		for _, line := range bytes.Split(log, []byte("\n")) {
			if bytes.Contains(line, []byte("config reload skipped")) &&
				bytes.Contains(line, []byte("max_concurrent_pi_turns")) &&
				bytes.Contains(line, []byte("positive integer")) {
				return true
			}
		}
		return false
	}
	reload("4", "")
	child.await(t, func(ctx context.Context) bool { return smokeCapacityIs(ctx, fixture, 4) })
	reload("0", "")
	child.await(t, func(ctx context.Context) bool {
		log, err := os.ReadFile(child.log)
		return err == nil && bytes.Contains(log, []byte("config reload skipped")) && smokeCapacityIs(ctx, fixture, 4)
	})
	// An invalid Pi value skips the whole reload even though the node
	// capacity is valid: the diagnostic names the field and the reason, and
	// the previous capacity of 4 stays applied.
	reload("6", "0")
	child.await(t, func(ctx context.Context) bool {
		return skipNamesPi() && smokeCapacityIs(ctx, fixture, 4)
	})
	if err := child.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	child.wait(t)
	if child.err != nil {
		t.Fatalf("daemon exit: %v", child.err)
	}
}

func smokeCapacityIs(ctx context.Context, fixture smokeConfig, want int) bool {
	response, err := smokeGET(ctx, fixture.baseURL+"/api/v1/node/info", smokeToken)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	var node struct {
		Slots struct {
			Capacity int `json:"capacity"`
		} `json:"slots"`
	}
	return response.StatusCode == http.StatusOK && json.NewDecoder(response.Body).Decode(&node) == nil && node.Slots.Capacity == want
}

func TestDaemonRepoCapAPIAndSIGHUP(t *testing.T) {
	fixture := newSmokeConfig(t)
	data, err := os.ReadFile(fixture.path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	writeConfig := func(capMember string, node int) {
		t.Helper()
		doc["max_concurrent_tasks"] = json.RawMessage(fmt.Sprint(node))
		doc["repos"] = json.RawMessage(fmt.Sprintf(`[{"repo":%q,"enabled":false%s}]`, smokeRepo, capMember))
		data, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		next := fixture.path + ".new"
		if err := os.WriteFile(next, data, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, fixture.path); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig(`,"max_active_tasks":2`, 1)
	child := startSmokeDaemon(t, fixture)
	request := func(method, payload, match string, status int) (string, []byte) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, method, fixture.baseURL+"/api/v1/repos/"+smokeRepo+"/config", strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+smokeToken)
		if match != "" {
			req.Header.Set("If-Match", match)
		}
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != status {
			t.Fatalf("%s %s: status = %d, body = %s, err = %v", method, payload, response.StatusCode, body, err)
		}
		return response.Header.Get("ETag"), body
	}
	checkCap := func(method, payload, match, want string) string {
		t.Helper()
		etag, body := request(method, payload, match, http.StatusOK)
		var response struct {
			ETag   string                     `json:"etag"`
			Config map[string]json.RawMessage `json:"config"`
		}
		if err := json.Unmarshal(body, &response); err != nil || etag == "" ||
			etag != response.ETag || string(response.Config["max_active_tasks"]) != want {
			t.Fatalf("cap JSON = %q, ETag = %q, err = %v; want cap JSON %q, response = %s",
				response.Config["max_active_tasks"], etag, err, want, body)
		}
		return etag
	}
	type savedOverride struct {
		store.Override
		updatedAt int64
	}
	row := func() savedOverride {
		t.Helper()
		db, err := store.OpenReadOnly(fixture.database)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var saved savedOverride
		if err := db.Change(t.Context(), func(tx *store.Tx) error {
			var err error
			saved.Override, err = tx.Override(smokeRepo)
			if err != nil {
				return err
			}
			return tx.QueryRow("SELECT updated_at FROM repo_overrides WHERE repo=?", smokeRepo).Scan(&saved.updatedAt)
		}); err != nil {
			t.Fatal(err)
		}
		return saved
	}
	reload := func(capMember string, node int) {
		t.Helper()
		writeConfig(capMember, node)
		if err := child.cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
	}
	stop := func() {
		t.Helper()
		if err := child.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		child.wait(t)
		if child.err != nil {
			t.Fatalf("daemon exit: %v", child.err)
		}
	}

	etag := checkCap("GET", "", "", "2")
	etag = checkCap("PUT", `{"required_label":"ready"}`, etag, "2")
	_, beforeBody := request("GET", "", "", http.StatusOK)
	before := row()
	if bytes.Contains(before.Payload, []byte("max_active_tasks")) {
		t.Fatalf("unrelated PUT materialized inherited cap: %s", before.Payload)
	}
	const marker = "untrusted-secret-marker"
	for _, value := range []string{"-1", "null", "1.5", "1e2", "true", "[]", "{}", `"` + strings.Repeat(marker, 30) + `"`} {
		_, body := request("PUT", `{"required_label":"mutated","max_active_tasks":`+value+`}`, etag, http.StatusBadRequest)
		if len(body) > 300 || bytes.Contains(body, []byte(marker)) || !bytes.Contains(body, []byte("max_active_tasks")) {
			t.Fatalf("expected bounded field-specific error, got %s", body)
		}
	}
	request("PUT", `{"max_active_tasks":`, etag, http.StatusBadRequest)
	if after := row(); after.ETag != before.ETag || after.updatedAt != before.updatedAt || !bytes.Equal(after.Payload, before.Payload) {
		t.Fatalf("invalid PUT changed durable override: before %+v, after %+v", before, after)
	}
	if got, body := request("GET", "", "", http.StatusOK); got != etag || !bytes.Equal(body, beforeBody) {
		t.Fatalf("invalid PUT changed effective configuration from %s to %s", beforeBody, body)
	}

	reload(`,"max_active_tasks":null`, 8)
	child.await(t, func(ctx context.Context) bool {
		log, err := os.ReadFile(child.log)
		return err == nil && bytes.Contains(log, []byte("config reload skipped")) &&
			bytes.Contains(log, []byte("max_active_tasks")) && smokeCapacityIs(ctx, fixture, 1)
	})
	if got := checkCap("GET", "", "", "2"); got != etag {
		t.Fatalf("invalid SIGHUP changed ETag from %s to %s", etag, got)
	}

	reload(`,"max_active_tasks":5`, 4)
	child.await(t, func(ctx context.Context) bool {
		log, err := os.ReadFile(child.log)
		return err == nil && bytes.Contains(log, []byte("config reload applied")) && smokeCapacityIs(ctx, fixture, 4)
	})
	next := checkCap("GET", "", "", "5")
	if next == etag {
		t.Fatal("inherited cap changed without changing the ETag")
	}
	request("PUT", `{"max_active_tasks":0}`, etag, http.StatusConflict)
	etag = checkCap("PUT", `{"max_active_tasks":0}`, next, "")
	etag = checkCap("PUT", `{"required_label":"ship"}`, etag, "")
	if saved := row(); !bytes.Contains(saved.Payload, []byte(`"max_active_tasks":0`)) {
		t.Fatalf("durable row lost explicit zero: %s", saved.Payload)
	}
	reload(`,"max_active_tasks":6`, 7)
	child.await(t, func(ctx context.Context) bool { return smokeCapacityIs(ctx, fixture, 7) })
	if got := checkCap("GET", "", "", ""); got != etag {
		t.Fatalf("SIGHUP changed ETag for explicit cap from %s to %s", etag, got)
	}
	stop()

	child = startSmokeDaemon(t, fixture)
	if got := checkCap("GET", "", "", ""); got != etag {
		t.Fatalf("restart changed ETag for explicit cap from %s to %s", etag, got)
	}
	etag = checkCap("PUT", `{"max_active_tasks":3}`, etag, "3")
	if got := checkCap("GET", "", "", "3"); got != etag {
		t.Fatalf("PUT returned ETag %s, GET returned %s", etag, got)
	}
	stop()
}
