package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/webauth"
	"golang.org/x/term"
)

const userUsage = `usage: clickvibe-daemon user [--config PATH] list
       clickvibe-daemon user [--config PATH] reset-password USERNAME

  list                     print web users as a JSON array
  reset-password USERNAME  with the daemon stopped, read a hidden password
                           from the terminal or one line from stdin and
                           revoke all sessions for the account
`

func runUser(args []string, configPath string, stdin io.Reader, stdout, stderr io.Writer) error {
	path, words, err := parseUserArgs(args, configPath)
	if errors.Is(err, flag.ErrHelp) {
		_, err = fmt.Fprint(stderr, userUsage)
		return err
	}
	if err != nil {
		return err
	}
	if len(words) == 0 {
		return errors.New("user: choose list or reset-password USERNAME (see user --help)")
	}
	var username string
	switch words[0] {
	case "list":
		if len(words) != 1 {
			return errors.New("user list takes no arguments")
		}
	case "reset-password":
		if len(words) != 2 {
			return errors.New("user reset-password requires exactly one username and reads the password from stdin")
		}
		username, err = webauth.NormalizeUsername(words[1])
		if err != nil {
			return err
		}
	default:
		return errors.New("user: unknown operation (see user --help)")
	}
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	if err := requireDatabase(cfg.Database); err != nil {
		return err
	}
	if words[0] == "list" {
		return userList(cfg.Database, stdout)
	}
	return userResetPassword(cfg.Database, username, stdin, stdout, stderr)
}

// Scan flags across positionals. A stray operand or flag may be a password
// supplied by mistake, so usage errors omit the offending argument.
func parseUserArgs(args []string, configPath string) (string, []string, error) {
	var positionals []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-h" || arg == "--help" || arg == "-help":
			return "", nil, flag.ErrHelp
		case arg == "--config" || arg == "-config":
			i++
			if i >= len(args) {
				return "", nil, errors.New("user: --config requires a path")
			}
			configPath = args[i]
		case strings.HasPrefix(arg, "--config="):
			configPath = strings.TrimPrefix(arg, "--config=")
		case strings.HasPrefix(arg, "-config="):
			configPath = strings.TrimPrefix(arg, "-config=")
		case strings.HasPrefix(arg, "-"):
			return "", nil, errors.New("user: unknown flag (see user --help)")
		default:
			positionals = append(positionals, arg)
		}
	}
	if configPath == "" {
		return "", nil, errors.New("user: --config requires a path")
	}
	return configPath, positionals, nil
}

func userList(path string, stdout io.Writer) error {
	db, err := store.OpenReadOnly(path)
	if err != nil {
		return fmt.Errorf("open state database read-only: %w", err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	users, err := db.ListWebUsers(ctx)
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(users)
}

func userResetPassword(path, username string, stdin io.Reader, stdout, stderr io.Writer) error {
	// Collect the password before acquiring the state lock.
	password, err := readUserPassword(stdin, stderr)
	if err != nil {
		return err
	}
	hash, err := webauth.HashPassword(password)
	if err != nil {
		return err
	}
	// The file may have disappeared while waiting for input. Store.Open
	// creates absent databases, so check again before opening for writes.
	if err := requireDatabase(path); err != nil {
		return err
	}
	db, err := store.Open(path, eventRetention)
	if err != nil {
		if errors.Is(err, store.ErrLocked) {
			return fmt.Errorf("%w. Stop the daemon, rerun this command, then start the daemon again", err)
		}
		return fmt.Errorf("open state database: %w", err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.ResetWebPassword(ctx, username, hash, time.Now()); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("web user not found: %w. Run \"user list\" with the same config to see accounts", err)
		}
		return err
	}
	if _, err := fmt.Fprintln(stdout, "Web password reset and all sessions revoked."); err != nil {
		return fmt.Errorf("password reset succeeded, but writing confirmation failed: %w", err)
	}
	return nil
}

func readUserPassword(stdin io.Reader, stderr io.Writer) (string, error) {
	if f, ok := stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		if _, err := fmt.Fprint(stderr, "New web password: "); err != nil {
			return "", fmt.Errorf("write password prompt: %w", err)
		}
		data, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(stderr)
		if errors.Is(err, io.EOF) {
			return "", errors.New("no password read from terminal")
		}
		if err != nil {
			return "", fmt.Errorf("read password from terminal: %w", err)
		}
		return string(data), nil
	}
	return readPasswordLine(stdin)
}

func readPasswordLine(r io.Reader) (string, error) {
	const maxLine = webauth.MaxPasswordLen + len("\r\n")
	reader := bufio.NewReaderSize(io.LimitReader(r, int64(maxLine)), maxLine)
	line, err := reader.ReadSlice('\n')
	switch {
	case err == nil:
		password := strings.TrimSuffix(string(line), "\n")
		return strings.TrimSuffix(password, "\r"), nil
	case errors.Is(err, io.EOF):
		return string(line), nil
	case errors.Is(err, bufio.ErrBufferFull):
		return "", fmt.Errorf("password must be at most %d bytes", webauth.MaxPasswordLen)
	default:
		return "", errors.New("could not read password from stdin")
	}
}

func requireDatabase(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("state database %q does not exist. Check state_dir in the daemon config", path)
		}
		return fmt.Errorf("check state database: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("state database %q must be a nonempty regular file. Check state_dir in the daemon config", path)
	}
	return nil
}
