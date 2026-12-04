package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"syscall"
	"testing"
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
	reload := func(value string) {
		t.Helper()
		config["max_concurrent_tasks"] = json.RawMessage(value)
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
	capacityIs := func(ctx context.Context, want int) bool {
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
		return json.NewDecoder(response.Body).Decode(&node) == nil && node.Slots.Capacity == want
	}

	reload("4")
	child.await(t, func(ctx context.Context) bool { return capacityIs(ctx, 4) })
	reload("0")
	child.await(t, func(ctx context.Context) bool {
		log, err := os.ReadFile(child.log)
		return err == nil && bytes.Contains(log, []byte("config reload skipped")) && capacityIs(ctx, 4)
	})
	if err := child.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	child.wait(t)
	if child.err != nil {
		t.Fatalf("daemon exit: %v", child.err)
	}
}
