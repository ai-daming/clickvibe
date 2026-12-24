package server

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type inventoryMetadata struct {
	owners           map[string]storageScopeRef
	native           map[string]inventoryRoot
	logical          map[string]int64
	manifests        map[string]error
	artifactPolicies map[string]p.CleanupEntry
	claimOrigins     map[string]storageScopeRef
	onlineEligible   map[storageScopeRef]time.Time
	runnerRoot       string
}

func newInventoryMetadata() inventoryMetadata {
	return inventoryMetadata{
		owners: map[string]storageScopeRef{}, native: map[string]inventoryRoot{},
		logical: map[string]int64{}, manifests: map[string]error{}, artifactPolicies: map[string]p.CleanupEntry{},
		claimOrigins: map[string]storageScopeRef{}, onlineEligible: map[storageScopeRef]time.Time{},
	}
}

func readInventoryJSON(path string, dest any) error {
	f, _, err := openRegularNoFollow(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewDecoder(f).Decode(dest)
}

func (d *inventoryMetadata) scopeForPath(path string, key inventoryKey) inventoryKey {
	for dir := path; ; dir = filepath.Dir(dir) {
		if scope, ok := d.owners[dir]; ok {
			key.scope = scope
			break
		}
		if filepath.Dir(dir) == dir {
			break
		}
	}
	return key
}

func (d *inventoryMetadata) rememberIssue(s *Server, project, issue string) storageScopeRef {
	scope := storageScopeRef{Source: "server", Project: project, Issue: issue}
	for _, dir := range []string{s.logdir(project, issue), s.iaDir(project, issue), s.artifactDir(project, issue)} {
		d.owners[resolveHostAlias(dir)] = scope
	}
	return scope
}

func (d *inventoryMetadata) addNative(path, project string, directory bool) {
	path = resolveHostAlias(path)
	if prior, ok := d.native[path]; ok && prior.project != project {
		project = "" // a shared Intake object has no single project owner
	}
	d.native[path] = inventoryRoot{
		path: path, project: project, kind: storageKindNativeSessions, retention: storageRetentionPermanent,
		reason: "native_session_original", required: true, file: !directory,
	}
	if directory {
		return
	}
	d.owners[path] = storageScopeRef{Source: "server", Project: project}
}

func (d *inventoryMetadata) nativeRoots() []inventoryRoot {
	list := make([]inventoryRoot, 0, len(d.native))
	for _, root := range d.native {
		list = append(list, root)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].path < list[j].path })
	return list
}

func (d *inventoryMetadata) journal(s *Server, e p.Event) error {
	if e.Kind != p.JournalKind {
		return nil
	}
	var journal p.JournalSummary
	if err := json.Unmarshal([]byte(e.Text), &journal); err != nil {
		return err
	}
	for _, file := range journal.Files {
		if strings.HasPrefix(file.Rel, "native/") && artifactDigest(file.Digest) {
			d.addNative(filepath.Join(s.artifactDir(e.Project, e.Issue), p.OriginalsRoot, file.Digest), e.Project, true)
		}
	}
	return nil
}

func (m *inventoryMeter) classifyFile(path string, info fs.FileInfo, base inventoryKey) (inventoryKey, *int64, error) {
	d, s := &m.metadata, m.server
	key := d.scopeForPath(path, base)
	raw := info.Size()
	switch base.reason {
	case "issue_event_evidence":
		if filepath.Ext(path) == ".json" {
			var event p.Event
			if err := readInventoryJSON(path, &event); err != nil {
				m.markNativeUnknown(key, err)
				return key, &raw, err
			}
			if event.Project == "" || event.Issue == "" || filepath.Dir(path) != resolveHostAlias(s.logdir(event.Project, event.Issue)) {
				err := errors.New("online event identity unavailable")
				m.markNativeUnknown(key, err)
				return key, &raw, err
			}
			key.scope = d.rememberIssue(s, event.Project, event.Issue)
			deadline, seen := d.onlineEligible[key.scope]
			if !seen {
				end, have, err := s.readIssueEndTrust(event.Project, event.Issue)
				_, active := s.activeLease(event.Project, event.Issue)
				if err == nil && have && !active && !end.EndedAt.IsZero() && !end.EndedAt.After(s.now()) {
					deadline = end.EndedAt.Add(issueOnlineWindow)
				}
				d.onlineEligible[key.scope] = deadline
			}
			if !deadline.IsZero() {
				key.retention, key.reason, key.expires = storageRetentionExpiring, "online_copy_until_verified_archive", deadline
			}
			if err := d.journal(s, event); err != nil {
				m.markNativeUnknown(key, err)
				return key, &raw, err
			}
		}
	case "archived_issue_evidence":
		if filepath.Base(path) == issueArchiveFile+".new" {
			key.kind, key.retention, key.reason = storageKindTemporaryCopy, storageRetentionUnknown, "staged_issue_archive"
			return key, nil, nil
		}
		if filepath.Base(path) == issueArchiveFile {
			a, length, err := inventoryArchiveHeader(path)
			if err == nil && (a.Project == "" || a.Issue == "" || filepath.Dir(path) != resolveHostAlias(s.iaDir(a.Project, a.Issue))) {
				err = errors.New("issue archive identity unavailable")
			}
			if err != nil {
				m.markNativeUnknown(key, err)
				return key, nil, err
			}
			key.scope = d.rememberIssue(s, a.Project, a.Issue)
			for _, seg := range a.Segments {
				if segFileNumValid(seg.File) && seg.Original >= 0 {
					d.logical[filepath.Join(filepath.Dir(path), "segments", seg.File)] = seg.Original
				}
			}
			for _, event := range a.Events {
				if event.Kind == p.JournalKind {
					event.Project, event.Issue = a.Project, a.Issue
					if err := d.journal(s, event); err != nil {
						m.markNativeUnknown(key, err)
						return key, &length, err
					}
				}
			}
			return key, &length, nil
		}
		if filepath.Base(filepath.Dir(path)) == "segments" {
			if logical, ok := d.logical[path]; ok {
				return key, &logical, nil
			}
			return key, nil, nil
		}
	case "private_intake_evidence":
		if filepath.Ext(path) == ".json" {
			var rec p.IntakeRecord
			err := readInventoryJSON(path, &rec)
			if err == nil && path != resolveHostAlias(intakeRecordPath(s, rec.Scope, rec.Key)) {
				err = errors.New("intake record identity unavailable")
			}
			if err != nil {
				m.markNativeUnknown(key, err)
				return key, &raw, err
			}
			key.scope.Project = rec.Scope.Project
			if rec.Call != nil {
				for _, file := range rec.Call.Native {
					if strings.HasPrefix(file.Rel, "native/") && p.ValidIntakeDigest(file.Digest) {
						d.addNative(filepath.Join(intakeAttachmentsDir(s.root), file.Digest), key.scope.Project, false)
					}
				}
			}
		}
	case "system_audit_evidence":
		if filepath.Ext(path) == ".json" {
			var event p.Event
			if err := readInventoryJSON(path, &event); err != nil {
				return key, &raw, err
			}
			key.scope.Project, key.scope.Issue = event.Project, event.Issue
		}
	case "audit_pending_supplement":
		if filepath.Ext(path) == ".json" {
			var pending preservedAudit
			err := readInventoryJSON(path, &pending)
			if err == nil && pending.Event.ID == "" {
				err = errors.New("audit supplement identity unavailable")
			}
			if err == nil {
				key.scope.Project, key.scope.Issue = pending.Event.Project, pending.Event.Issue
			}
			m.pending[key]++
			return key, &raw, err
		}
	case "artifact_retention_unconfirmed":
		if filepath.Base(filepath.Dir(path)) == artifactPending {
			digest, suffix, ok := strings.Cut(filepath.Base(path), "-")
			if ok && artifactDigest(digest) && artifactDigest(suffix) {
				key.reason = "artifact_pending_supplement"
				m.pending[key]++
			}
			return key, &raw, nil
		}
		return d.artifactFile(path, raw, key)
	case "native_session_original":
		return d.artifactFile(path, raw, key)
	case "local_runner_runtime":
		if rel, err := filepath.Rel(d.runnerRoot, path); err == nil {
			claim, _, ok := strings.Cut(rel, string(filepath.Separator))
			if owner, found := d.claimOrigins[hash(claim)]; ok && found {
				key.scope.Project, key.scope.Issue = owner.Project, owner.Issue
			}
		}
	}
	return key, &raw, nil
}

func (m *inventoryMeter) markNativeUnknown(key inventoryKey, err error) {
	key.kind = storageKindNativeSessions
	key.retention = storageRetentionPermanent
	key.reason = "native_session_original"
	m.fail(key, err, true)
}

// The archive header and the original serialized length come from the
// same CRC-checked decompression pass. The segments' raw lengths are
// recorded separately in the archive header.
func inventoryArchiveHeader(path string) (issueArchive, int64, error) {
	var a issueArchive
	f, _, err := openRegularNoFollow(path)
	if err != nil {
		return a, 0, err
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		return a, 0, err
	}
	defer z.Close()
	count := &inventoryCountingReader{r: z}
	if err := json.NewDecoder(count).Decode(&a); err != nil {
		return a, 0, err
	}
	_, err = io.Copy(io.Discard, count)
	return a, count.n, err
}

type inventoryCountingReader struct {
	r io.Reader
	n int64
}

func (r *inventoryCountingReader) Read(b []byte) (int, error) {
	n, err := r.r.Read(b)
	r.n += int64(n)
	return n, err
}

func (d *inventoryMetadata) artifactFile(path string, raw int64, key inventoryKey) (inventoryKey, *int64, error) {
	parent := filepath.Dir(path)
	name := filepath.Base(path)
	if filepath.Base(filepath.Dir(parent)) == p.OriginalsRoot && artifactDigest(filepath.Base(parent)) {
		key.retention = storageRetentionPermanent
		if key.kind != storageKindNativeSessions {
			key.reason = "user_original"
		}
		if _, cached := d.manifests[parent]; !cached {
			var manifest p.OriginalManifest
			err := readInventoryJSON(filepath.Join(parent, p.OriginalManifestName), &manifest)
			if err == nil {
				err = manifest.Valid()
			}
			if err == nil && manifest.Digest != filepath.Base(parent) {
				err = errors.New("original manifest scope mismatch")
			}
			d.manifests[parent] = err
			if err == nil {
				for _, seg := range manifest.Segments {
					path := filepath.Join(parent, p.OriginalSegmentFile(seg.Index))
					info, statErr := os.Lstat(path)
					if statErr != nil {
						d.manifests[parent] = statErr
					} else if !info.Mode().IsRegular() {
						d.manifests[parent] = errors.New("original segment is not a regular file")
					} else {
						d.logical[path] = seg.Size
					}
				}
			}
		}
		if name == p.OriginalManifestName {
			if err := d.manifests[parent]; err != nil {
				return key, nil, err
			}
			return key, &raw, nil
		}
		if logical, ok := d.logical[path]; ok {
			return key, &logical, nil
		}
		return key, nil, d.manifests[parent]
	}
	if policy, ok := d.artifactPolicies[path]; ok {
		key.reason = policy.Reason
		switch {
		case policy.EligibleAt != nil:
			key.retention, key.expires = storageRetentionExpiring, *policy.EligibleAt
		case policy.Reason == "pinned" || permanentReasonPriority(policy.Reason) < 99:
			key.retention = storageRetentionPermanent
		}
	}
	if filepath.Base(parent) == artifactArchive && strings.HasSuffix(name, artifactTmpGzExt) {
		logical, err := inventoryGzipLength(path)
		if err != nil {
			return key, nil, err
		}
		return key, &logical, nil
	}
	return key, &raw, nil
}

func inventoryGzipLength(path string) (int64, error) {
	f, _, err := openRegularNoFollow(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		return 0, err
	}
	defer z.Close()
	return io.Copy(io.Discard, z)
}

func (d *inventoryMetadata) loadArtifactPolicies(ctx context.Context, s *Server, m *inventoryMeter) {
	root := resolveHostAlias(filepath.Join(s.root, "artifacts"))
	for _, subdir := range []string{"origins", "ends"} {
		dir := resolveHostAlias(filepath.Join(s.root, subdir))
		if checkInventoryParents(dir) != nil {
			continue
		}
		files, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, file := range files {
			if !file.Type().IsRegular() || ctx.Err() != nil {
				continue
			}
			var owner origin
			if readInventoryJSON(filepath.Join(dir, file.Name()), &owner) != nil || owner.Project == "" || owner.Issue == "" {
				continue
			}
			if subdir == "ends" && file.Name() != hash(owner.Project, owner.Issue)+".json" {
				continue
			}
			scope := d.rememberIssue(s, owner.Project, owner.Issue)
			if subdir == "origins" && artifactDigest(file.Name()) {
				d.claimOrigins[file.Name()] = scope
			}
		}
	}
	if checkInventoryParents(root) != nil {
		return
	}
	for dir, owner := range d.owners {
		if filepath.Dir(dir) != root || ctx.Err() != nil || checkInventoryParents(dir) != nil {
			continue
		}
		if _, ok := s.projects[owner.Project]; !ok {
			continue
		}
		preview, err := s.ArtifactRetentionPreview(ctx, owner.Project, owner.Issue)
		if err != nil {
			m.fail(inventoryKey{scope: owner, kind: storageKindArtifacts}, err, false)
			continue
		}
		for _, entry := range preview.Entries {
			for _, path := range artifactAllocationFootprint(dir, entry.Target) {
				d.artifactPolicies[path] = entry
			}
		}
	}
}

func (m *inventoryMeter) localRunnerRoots(install string) []inventoryRoot {
	if install == "" {
		return nil
	}
	data, ok := readFactFile(filepath.Join(install, "etc", "runner.json"))
	if !ok {
		return nil
	}
	var cfg struct {
		Runtime      string `json:"runtime"`
		GoBuildCache string `json:"go_build_cache"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil || !filepath.IsAbs(cfg.Runtime) {
		return nil
	}
	cleanRuntime := filepath.Clean(cfg.Runtime)
	// A volume root ("/", "C:\\") hosts nothing the inventory may scan;
	// on Unix filepath.Dir(x)==x holds only for "/", so behavior there is
	// unchanged.
	if filepath.Dir(cleanRuntime) == cleanRuntime {
		return nil
	}
	m.metadata.runnerRoot = resolveHostAlias(cleanRuntime)
	source := node.RunnerID(cfg.Runtime)
	roots := []inventoryRoot{
		{path: cfg.Runtime, source: source, kind: storageKindWorkspace, retention: storageRetentionUnknown, reason: "local_runner_runtime", required: true},
		{path: filepath.Join(cfg.Runtime, "repos"), source: source, kind: storageKindCache, retention: storageRetentionRebuildable, reason: "runner_git_cache"},
	}
	if filepath.IsAbs(cfg.GoBuildCache) {
		if cache, err := gocache.Resolve("", cfg.GoBuildCache); err == nil && cache.Owned() == nil {
			roots = append(roots, inventoryRoot{path: cache.Path, source: source, kind: storageKindCache, retention: storageRetentionRebuildable, reason: "runner_go_build_cache"})
		}
	}
	return roots
}
