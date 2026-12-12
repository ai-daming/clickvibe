package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/service"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

func loginProxyTestSocket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "cv-proxy-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	// The proxy directory must carry a daemon-owned dedicated group with the
	// setgid bit so the socket inherits it. macOS creates /tmp entries in
	// group wheel (gid 0) and BSD silently drops the setgid bit when the
	// owner is not a member of the owning group, so hand the directory to
	// the current user's own group first. On Linux the gid already matches,
	// making this a no-op.
	if err := os.Chown(dir, -1, os.Getgid()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, os.ModeSetgid|0750); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "control.sock")
}

func TestControlProxyLogin(t *testing.T) {
	for _, test := range []struct {
		provider, header, other string
	}{
		{config.LoginProxyCaddy, "X-Forwarded-For", "CF-Connecting-IP"},
		{config.LoginProxyCloudflare, "CF-Connecting-IP", "X-Forwarded-For"},
	} {
		t.Run(test.provider, func(t *testing.T) {
			socket := loginProxyTestSocket(t)
			db, err := store.Open(filepath.Join(t.TempDir(), "daemon.sqlite"), 100)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			cfg := config.Config{Listen: "127.0.0.1:0", ControlToken: "fixture-token",
				LoginProxy: &config.LoginProxy{Socket: socket, Provider: test.provider}}
			repos := service.Repos{Config: cfg, Store: db}
			server, done, err := controlServer(t.Context(), cfg, repos, service.NewRuntime(repos), nil, nil, func() {}, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = server.Close() })

			tcpTransport := &http.Transport{DisableKeepAlives: true}
			unixTransport := &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", socket)
				},
			}
			tcp := &http.Client{Transport: tcpTransport, Timeout: 5 * time.Second}
			unix := &http.Client{Transport: unixTransport, Timeout: 5 * time.Second}
			tcpURL := "http://" + server.Addr
			const unixURL = "http://console.example.test"
			const good = `{"username":"admin","password":"fixture password 123"}`
			const bad = `{"username":"admin","password":"short"}`

			post := func(client *http.Client, base, endpoint, body string, values []string, alternate string, want int) {
				t.Helper()
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/api/v1/auth/"+endpoint, strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Forwarded-Proto", "https")
				req.Header.Set("X-Real-IP", alternate)
				req.Header.Set(test.other, alternate)
				for _, value := range values {
					req.Header.Add(test.header, value)
				}
				res, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()

				var payload struct {
					Error struct{ Code string }
				}
				if err := json.NewDecoder(res.Body).Decode(&payload); err != nil {
					t.Fatal(err)
				}
				if res.StatusCode != want {
					t.Fatalf("%s status = %d (%s), want %d", endpoint, res.StatusCode, payload.Error.Code, want)
				}
				if want == http.StatusTooManyRequests {
					retry, err := strconv.Atoi(res.Header.Get("Retry-After"))
					if payload.Error.Code != "rate_limited" || err != nil || retry < 1 || retry > 60 || len(res.Cookies()) != 0 {
						t.Fatal("blocked login missing rate-limit guidance or issued a session")
					}
				}
			}

			post(tcp, tcpURL, "setup", good, nil, "192.0.2.9", http.StatusCreated)
			for n := range 10 {
				// A different unselected header on every attempt must not move the bucket.
				post(unix, unixURL, "login", bad, []string{"192.0.2.1"}, fmt.Sprintf("203.0.113.%d", n+1), http.StatusUnauthorized)
			}
			post(unix, unixURL, "login", good, []string{"::ffff:192.0.2.1"}, "192.0.2.2", http.StatusTooManyRequests)
			post(unix, unixURL, "login", good, []string{"2001:db8::2"}, "192.0.2.1", http.StatusOK)

			invalid := [][]string{
				nil, {"192.0.2.2", "192.0.2.2"}, {"192.0.2.3, 192.0.2.4"},
				{"192.0.2.5:123"}, {"fe80::1%eth0"},
				{""}, {"invalid"}, {"[2001:db8::3]"}, nil, {"192.0.2.6,192.0.2.7"},
			}
			for n, values := range invalid {
				post(unix, unixURL, "login", bad, values, fmt.Sprintf("203.0.113.%d", n+1), http.StatusUnauthorized)
			}
			post(unix, unixURL, "login", good, nil, "192.0.2.9", http.StatusTooManyRequests)
			post(unix, unixURL, "login", good, []string{"192.0.2.9"}, "192.0.2.1", http.StatusOK)

			for n := range 10 {
				post(tcp, tcpURL, "login", bad, []string{fmt.Sprintf("198.51.100.%d", n+1)},
					fmt.Sprintf("203.0.113.%d", n+1), http.StatusUnauthorized)
			}
			post(tcp, tcpURL, "login", good, []string{"198.51.100.99"}, "203.0.113.99", http.StatusTooManyRequests)
			post(unix, unixURL, "login", good, []string{"127.0.0.1"}, "192.0.2.9", http.StatusTooManyRequests)
			post(unix, unixURL, "login", good, []string{"198.51.100.99"}, "203.0.113.99", http.StatusOK)

			info, err := os.Lstat(socket)
			if err != nil || info.Mode().Perm() != 0660 {
				t.Fatalf("socket permissions: %v, %v", info, err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			if err := server.drain(ctx); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				case <-ctx.Done():
					t.Fatal("listener did not stop")
				}
			}
			if _, err := os.Lstat(socket); !os.IsNotExist(err) {
				t.Fatalf("Unix socket still present after drain: %v", err)
			}
		})
	}
}

func TestControlProxyStartupFailureClosesTCP(t *testing.T) {
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := tcp.Addr().String()
	if err := tcp.Close(); err != nil {
		t.Fatal(err)
	}
	socket := loginProxyTestSocket(t)
	active, err := sysproc.ListenUnix(socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = active.Close() })
	cfg := config.Config{Listen: addr, LoginProxy: &config.LoginProxy{Socket: socket, Provider: config.LoginProxyCaddy}}

	server, done, err := controlServer(t.Context(), cfg, service.Repos{}, nil, nil, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), sysproc.ErrSocketActive.Error()) || server != nil || done != nil {
		t.Fatalf("expected startup failure preserving active socket cause, got %v", err)
	}
	tcp, err = net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("TCP listener leaked: %v", err)
	}
	_ = tcp.Close()
	conn, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		t.Fatalf("active socket was removed: %v", err)
	}
	_ = conn.Close()
}

func TestControlProxyRejectsUnsafeDirectory(t *testing.T) {
	for _, mode := range []os.FileMode{0750, os.ModeSetgid | 0755, os.ModeSetgid | 0770} {
		t.Run(fmt.Sprintf("%#o", mode), func(t *testing.T) {
			socket := loginProxyTestSocket(t)
			if err := os.Chmod(filepath.Dir(socket), mode); err != nil {
				t.Fatal(err)
			}
			if _, _, err := listenLoginProxy(config.LoginProxy{Socket: socket, Provider: config.LoginProxyCaddy}); err == nil ||
				!strings.Contains(err.Error(), "mode 2750") {
				t.Fatalf("expected directory permission error, got %v", err)
			}
			if _, err := os.Lstat(socket); !os.IsNotExist(err) {
				t.Fatalf("unexpected socket at rejected path: %v", err)
			}
		})
	}
	t.Run("symlink ancestor", func(t *testing.T) {
		socket := loginProxyTestSocket(t)
		link := filepath.Join(filepath.Dir(socket), "linked")
		if err := os.Symlink(filepath.Dir(socket), link); err != nil {
			t.Fatal(err)
		}
		alias := filepath.Join(link, "subdir", "control.sock")
		if _, _, err := listenLoginProxy(config.LoginProxy{Socket: alias, Provider: config.LoginProxyCaddy}); err == nil ||
			!strings.Contains(err.Error(), "unsafe login proxy directory component") {
			t.Fatalf("expected symlink rejection, got %v", err)
		}
	})
}
