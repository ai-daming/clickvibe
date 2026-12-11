package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/mergequeue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func newGitMergeQueue(db *store.Store, cfg config.Config, cache *runner.Worktrees) *mergequeue.Queue {
	return mergequeue.New(db, mergequeue.Git{
		Root:                filepath.Join(cfg.StateDir, "git-integrations"),
		Proxy:               cfg.Proxy,
		OpenInspectionCache: cache.OpenInspectionCache,
	}, cfg.GitMergeQueueMaxChecks)
}

// runGitDeliver is the standalone entry for an operator or a trusted Issue
// adapter supplying its independently reviewed commit. It can also recover
// an interrupted standalone delivery by taking the same change identity.
func runGitDeliver(ctx context.Context, args []string, out, diagnostics io.Writer) error {
	flags := flag.NewFlagSet("git-deliver", flag.ContinueOnError)
	flags.SetOutput(diagnostics)
	configPath := flags.String("config", defaultConfigPath, "daemon JSON configuration")
	repoName := flags.String("repo", "", "managed repository name")
	taskID := flags.String("task", "", "stable identity of the reviewed change")
	ref := flags.String("ref", "", "reviewed source branch as refs/heads/...")
	head := flags.String("head", "", "full independently reviewed commit SHA")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *repoName == "" || *taskID == "" || *ref == "" || *head == "" {
		return errors.New("git-deliver requires --repo, --task, --ref and --head")
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	for _, repo := range cfg.Repos {
		if !strings.EqualFold(repo.Repo, *repoName) {
			continue
		}
		opt := repo.GitMergeQueue
		if !repo.Enabled || opt == nil {
			return fmt.Errorf("git-deliver requires an enabled Git merge queue for %q", repo.Repo)
		}
		db, err := store.Open(cfg.Database, eventRetention)
		if err != nil {
			return err
		}
		defer db.Close()
		// Local-only worktree scope for the shared inspection cache: same
		// WorkRoot/StateDir as the daemon, no per-repo environment hook.
		cache := &runner.Worktrees{Root: cfg.WorkRoot, StateDir: cfg.StateDir, Proxy: cfg.Proxy}
		queue := newGitMergeQueue(db, cfg, cache)
		result, err := queue.Submit(ctx, mergequeue.Request{
			Repo: repo.Repo,
			Lane: mergequeue.Lane(repo.Repo, repo.BaseBranch, opt.Remote), TaskID: "standalone:" + *taskID,
			Remote: opt.Remote, Branch: repo.BaseBranch, Ref: *ref, Head: *head,
			CheckCommand: opt.CheckCommand, BatchSize: opt.BatchSize, ParallelChecks: opt.ParallelChecks,
			FetchTimeout: opt.FetchTimeoutDuration(),
		})
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(result)
	}
	return fmt.Errorf("git-deliver repository %q is not configured", *repoName)
}
