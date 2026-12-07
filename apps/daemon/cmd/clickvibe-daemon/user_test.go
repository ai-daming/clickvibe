package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/webauth"
)

func TestUserList(t *testing.T) {
	configPath, dbPath := writeUserCLIConfig(t, t.TempDir())
	db := openUserCLIFixture(t, dbPath)
	defer db.Close()
	out, stderr, err := invokeUserCLI([]string{"user", "--config", configPath, "list"}, "")
	if err != nil || out != "[]\n" || stderr != "" {
		t.Fatalf("empty list: stdout = %q, stderr = %q, error = %v", out, stderr, err)
	}

	now := time.Now().UTC()
	session, err := db.SetupWebAuth(t.Context(), "zadmin", "first-secret-verifier", [32]byte{1}, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		_, err := tx.Exec(`INSERT INTO web_users(id,username,password_hash,role,disabled,created_at,updated_at)
			VALUES (2,'aadmin','second-secret-verifier','admin',1,?,?)`, now.UnixNano(), now.UnixNano())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	public, err := json.Marshal([]store.WebUser{session.User, {
		ID: 2, Username: "aadmin", Role: "admin", Disabled: true, CreatedAt: now, UpdatedAt: now,
	}})
	if err != nil {
		t.Fatal(err)
	}

	// List remains readable while another store holds the daemon's state lock.
	for _, args := range [][]string{
		{"--config", configPath, "user", "list"},
		{"user", "--config", configPath, "list"},
		{"user", "list", "--config", configPath},
		{"user", "list", "-config=" + configPath},
	} {
		out, stderr, err := invokeUserCLI(args, "")
		if err != nil || stderr != "" {
			t.Fatalf("list with args %q failed: %v", args, err)
		}
		if out != string(public)+"\n" {
			t.Fatal("list did not return exactly the public account metadata in ID order")
		}
	}
}

func TestUserHelp(t *testing.T) {
	for _, args := range [][]string{{"user", "--help"}, {"user", "reset-password", "-h"}} {
		out, stderr, err := invokeUserCLI(args, "")
		if err != nil || out != "" || !strings.Contains(stderr, "reset-password USERNAME") {
			t.Fatal("expected user help without loading the config")
		}
	}
}

func TestUserResetPassword(t *testing.T) {
	const oldPassword = "old fixture password"
	const newPassword = "  new fixture password  "
	oldHash, err := webauth.HashPassword(oldPassword)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name  string
		args  func(path string) []string
		input string
	}{
		{"CRLF, config before username", func(path string) []string {
			return []string{"user", "reset-password", "--config", path, "  ADMIN  "}
		}, newPassword + "\r\nsecond line ignored\n"},
		{"EOF, config after username", func(path string) []string {
			return []string{"user", "reset-password", "ADMIN", "--config=" + path}
		}, newPassword},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configPath, dbPath := writeUserCLIConfig(t, t.TempDir())
			db := openUserCLIFixture(t, dbPath)
			now := time.Now()
			tokens := [][32]byte{{1}, {2}}
			session, err := db.SetupWebAuth(t.Context(), "admin", oldHash, tokens[0], now)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.CreateWebSession(t.Context(), session.User.ID, oldHash, tokens[1], now); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}

			stdout, stderr, err := invokeUserCLI(tt.args(configPath), tt.input)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(stdout, "sessions revoked") || stderr != "" {
				t.Fatal("expected a reset confirmation on stdout")
			}
			if strings.Contains(stdout, newPassword) || strings.Contains(stdout, oldHash) {
				t.Fatal("reset confirmation disclosed credential material")
			}
			db, err = store.OpenReadOnly(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			creds, err := db.LookupWebCredentials(t.Context(), "admin")
			if err != nil {
				t.Fatal(err)
			}
			if creds.PasswordHash == oldHash || !webauth.VerifyPassword(creds.PasswordHash, newPassword) ||
				webauth.VerifyPassword(creds.PasswordHash, strings.TrimSpace(newPassword)) {
				t.Fatal("reset did not replace the verifier while preserving password spaces")
			}
			for i, token := range tokens {
				if _, err := db.LookupWebSession(t.Context(), token, now); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("session %d was not revoked: %v", i, err)
				}
			}
		})
	}
}

func TestUserCLIFailures(t *testing.T) {
	const secret = "fixtureSecret123"
	configPath, dbPath := writeUserCLIConfig(t, t.TempDir())
	db := openUserCLIFixture(t, dbPath)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	missingConfig, missingDB := writeUserCLIConfig(t, filepath.Join(t.TempDir(), "missing state"))
	badConfig := filepath.Join(t.TempDir(), "invalid.json")
	if err := os.WriteFile(badConfig, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name  string
		args  []string
		input string
		want  string
	}{
		{"missing user", []string{"user", "reset-password", "absent", "--config", configPath}, secret, "user not found"},
		{"extra operand", []string{"user", "reset-password", "admin", secret}, "", "exactly one username"},
		{"unknown flag", []string{"user", "reset-password", "admin", "--" + secret}, "", "unknown flag"},
		{"invalid username", []string{"user", "reset-password", "!" + secret}, "", "username must"},
		{"invalid password", []string{"user", "reset-password", "admin", "--config", configPath}, secret + "\x00", "NUL"},
		{"empty pipe", []string{"user", "reset-password", "admin", "--config", configPath}, "", "at least"},
		{"invalid config", []string{"user", "--config", badConfig, "list"}, "", "invalid JSON"},
		{"missing config path", []string{"user", "list", "--config"}, "", "requires a path"},
		{"missing database list", []string{"user", "list", "--config", missingConfig}, "", "does not exist"},
		{"missing database reset", []string{"user", "reset-password", "admin", "--config", missingConfig}, secret, "does not exist"},
		{"mixed with daemon action", []string{"--status", "user", "list"}, "", "cannot be combined"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdout, stderr, err := invokeUserCLI(tt.args, tt.input)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("expected a diagnostic containing %q", tt.want)
			}
			if stdout != "" || strings.Contains(stderr+err.Error(), secret) {
				t.Fatal("failed command produced stdout or disclosed credential material")
			}
		})
	}
	if _, err := os.Stat(filepath.Dir(missingDB)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("user commands created state for a missing database")
	}
}

func TestUserResetPasswordLocked(t *testing.T) {
	const oldHash = "existing-verifier"
	configPath, dbPath := writeUserCLIConfig(t, t.TempDir())
	db := openUserCLIFixture(t, dbPath)
	defer db.Close()
	token := [32]byte{1}
	now := time.Now()
	if _, err := db.SetupWebAuth(t.Context(), "admin", oldHash, token, now); err != nil {
		t.Fatal(err)
	}

	out, stderr, err := invokeUserCLI([]string{"user", "reset-password", "admin", "--config", configPath}, "credential fixture\n")
	if !errors.Is(err, store.ErrLocked) || !strings.Contains(err.Error(), "Stop the daemon") || out != "" || stderr != "" {
		t.Fatal("expected an actionable lock error and no reset confirmation")
	}
	creds, err := db.LookupWebCredentials(t.Context(), "admin")
	if err != nil || creds.PasswordHash != oldHash {
		t.Fatal("locked reset changed the verifier")
	}
	if _, err := db.LookupWebSession(t.Context(), token, now); err != nil {
		t.Fatalf("locked reset disturbed the existing session: %v", err)
	}
}

func TestUserPasswordLineBound(t *testing.T) {
	max := strings.Repeat("x", webauth.MaxPasswordLen)
	for _, ending := range []string{"", "\n", "\r\n"} {
		if password, err := readPasswordLine(strings.NewReader(max + ending)); err != nil || password != max {
			t.Fatal("a password at the byte limit did not round-trip")
		}
	}
	if password, err := readPasswordLine(strings.NewReader("fixture password\r")); err != nil || password != "fixture password\r" {
		t.Fatal("EOF did not preserve a trailing carriage return")
	}
	input := strings.NewReader(strings.Repeat("x", 1000))
	if _, err := readPasswordLine(input); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatal("overlong line did not fail with a length error")
	}
	if read := 1000 - input.Len(); read != webauth.MaxPasswordLen+2 {
		t.Fatalf("read %d bytes for an overlong line", read)
	}
}

func writeUserCLIConfig(t *testing.T, stateDir string) (configPath, dbPath string) {
	t.Helper()
	t.Setenv(config.ControlTokenEnv, "")
	configPath = filepath.Join(t.TempDir(), "daemon config.json")
	data, err := json.Marshal(map[string]string{"node_id": "cli-test", "state_dir": stateDir})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	return configPath, filepath.Join(stateDir, "daemon.sqlite")
}

func openUserCLIFixture(t *testing.T, dbPath string) *store.Store {
	t.Helper()
	db, err := store.Open(dbPath, eventRetention)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func invokeUserCLI(args []string, input string) (stdout, stderr string, err error) {
	var out, diagnostic bytes.Buffer
	err = runWithUserIO(args, strings.NewReader(input), &out, &diagnostic)
	return out.String(), diagnostic.String(), err
}
