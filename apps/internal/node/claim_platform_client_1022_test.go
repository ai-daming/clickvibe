package node

// #1022 wave 2: real Client request-layer coverage for the optional runner
// platform declaration on the ordinary claim entry points. Every
// ClaimAny/ClaimWork/ClaimQueue poll carries ClaimPlatformHeader with the
// Runner process's actual runtime.GOOS/GOARCH. A legacy Server's 404 on a
// restricted claim keeps its existing decision flow, and the standalone
// platform-verify transport stays free of the declaration header.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestClaimPollsDeclareRuntimePlatform(t *testing.T) {
	want, ok := p.ParseRunnerPlatform(runtime.GOOS + "/" + runtime.GOARCH)
	if !ok {
		t.Fatalf("test process platform %s/%s is not a valid declaration", runtime.GOOS, runtime.GOARCH)
	}
	requests := make(chan [2]string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- [2]string{r.URL.Path, r.Header.Get(p.ClaimPlatformHeader)}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	c := NewClient(server.URL, "token", "", t.TempDir())
	for _, op := range []string{p.ClaimAny, p.ClaimWork, p.ClaimQueue} {
		if _, err := c.Claim(t.Context(), op, true); err != nil {
			t.Fatalf("%s: %v", op, err)
		}
		got := <-requests
		declared, ok := p.ParseRunnerPlatform(got[1])
		if !ok {
			t.Fatalf("%s: header %q is not a usable declaration", op, got[1])
		}
		if declared != want {
			t.Fatalf("%s: declared %+v, want actual runtime %+v", op, declared, want)
		}
	}
}

func TestMixedSlotsDeclareRuntimePlatform(t *testing.T) {
	want, ok := p.ParseRunnerPlatform(runtime.GOOS + "/" + runtime.GOARCH)
	if !ok {
		t.Fatalf("test process platform %s/%s is not a valid declaration", runtime.GOOS, runtime.GOARCH)
	}
	var paths []string
	c, cfg := slotClient(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		declared, ok := p.ParseRunnerPlatform(r.Header.Get(p.ClaimPlatformHeader))
		if !ok || declared != want {
			t.Errorf("%s: declared %+v ok %t, want %+v", r.URL.Path, declared, ok, want)
		}
		_, _ = w.Write([]byte(`{}`))
	})
	if j, lock, err := c.claimSlot(t.Context(), cfg, 0); err != nil || j.Claim != "" || lock != nil {
		t.Fatalf("mixed slot poll: %+v %v %v", j, lock, err)
	}
	if len(paths) != 1 || (paths[0] != "/api/v1/exec/claim" && paths[0] != "/api/v1/exec/claim/work" && paths[0] != "/api/v1/exec/claim/queue") {
		t.Fatalf("unexpected slot poll path %v", paths)
	}
}

func TestLegacyServerRestrictedClaimKeepsFlow(t *testing.T) {
	var declared string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		declared = r.Header.Get(p.ClaimPlatformHeader)
		if r.URL.Path != "/api/v1/exec/claim" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()
	c := NewClient(server.URL, "token", "", t.TempDir())
	if _, err := c.Claim(t.Context(), p.ClaimWork, true); err != nil {
		t.Fatalf("legacy 404 on restricted claim must keep the existing flow: %v", err)
	}
	if declared == "" {
		t.Fatal("restricted claim sent no platform declaration")
	}
}

func TestPlatformVerifyTransportIndependentOfClaimDeclaration(t *testing.T) {
	var claimHeader, bodyHost string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claimHeader = r.Header.Get(p.ClaimPlatformHeader)
		var poll p.PlatformVerifyClaimPoll
		if err := json.NewDecoder(r.Body).Decode(&poll); err != nil {
			t.Errorf("platform-verify poll body: %v", err)
		}
		bodyHost = poll.HostOS + "/" + poll.HostArch
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	c := NewClient(server.URL, "token", "", t.TempDir())
	found, err := c.verifyPost(t.Context(), p.PlatformVerifyClaimPath, nil,
		p.PlatformVerifyClaimPoll{HostOS: runtime.GOOS, HostArch: runtime.GOARCH}, &p.PlatformVerifyClaim{})
	if err != nil || found {
		t.Fatalf("verifyPost: found %t err %v", found, err)
	}
	if claimHeader != "" {
		t.Fatalf("platform-verify poll carried %s: %q", p.ClaimPlatformHeader, claimHeader)
	}
	if bodyHost != runtime.GOOS+"/"+runtime.GOARCH {
		t.Fatalf("platform-verify poll body host %q, want %s/%s", bodyHost, runtime.GOOS, runtime.GOARCH)
	}
}
