package server

// #1080: the Server's global prompt snippet library (PromptSnippet, §2.2 of
// docs/design/team-identities-and-capabilities.zh-CN.md).
//
// One library for the whole deployment — snippets are never scoped to a
// project and optional Tags are only classification. The library is stored
// in one durable JSON file under the Server root and loaded once on first
// use; the first initialization seeds the factory defaults from the design
// examples and issue context (#1024): no-physical-device, Go test discipline
// (targeted checks + pipefail/tee logging) and browser/Vitest acceptance.
// Initialization happens exactly once: an empty catalog, an edited
// built-in and a deleted built-in all survive a restart.
//
// Writes are serialized under the library mutex, validated through the protocol
// rules, and committed with the shared atomicWrite so a failed disk write
// leaves the previous state and the on-disk file untouched and reports a
// bounded cause. The HTTP layer is /api/snippets behind the Server's console
// gate: reads are gated like /api/status, while writes additionally require
// the verified console admin (Basic credentials or, with console login
// enabled, the server-minted site session).

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// snippetFile is the single durable catalog: the global library.
	snippetFile = "snippets.json"
	// snippetMaxBody bounds one admin write request body: the snippet body
	// cap plus generous headroom for fields and JSON escaping.
	snippetMaxBody = p.MaxSnippetBodyBytes + (64 << 10)
	// snippetTimeFormat is the stored updated_at timestamp shape: RFC 3339
	// UTC with second precision, the same shape the other Server records use.
	snippetTimeFormat = "2006-01-02T15:04:05Z07:00"
)

// snippetRecord is the stored authoring record of one snippet.
type snippetRecord struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Body        string   `json:"body"`
	Version     string   `json:"version"`
	UpdatedAt   string   `json:"updated_at"`
}

// snippetCatalog is the on-disk form. Initialized records that first
// initialization already happened, so an intentionally empty catalog is
// distinguishable from a never-initialized one.
type snippetCatalog struct {
	Initialized bool                     `json:"initialized"`
	Snippets    map[string]snippetRecord `json:"snippets"`
}

// snippetDefault is one factory default. The bodies are the confirmed
// design/issue guidance, not project-specific policy; all are editable and
// deletable like any snippet.
type snippetDefault struct {
	ID          string
	Name        string
	Description string
	Tags        []string
	Body        string
}

// snippetDefaults is the shipped factory catalog, in deterministic ID order.
// It seeds only the first initialization; afterwards the stored catalog is
// the single source of truth.
func snippetDefaults() []snippetDefault {
	return []snippetDefault{
		{
			ID:          "browser-vitest-acceptance",
			Name:        "前端浏览器与 Vitest 验收",
			Description: "前端改动以 Vitest 与真实浏览器验收为准，不以静态检查代替",
			Tags:        []string{"通用", "前端"},
			Body: "前端改动必须以产品真实入口的验收结果作为交付依据：\n\n" +
				"- 运行相关 Vitest 用例，覆盖改动涉及的组件与交互；\n" +
				"- 在真实浏览器中走通受影响的用户路径并核对结果；\n" +
				"- 静态检查、类型检查或构建成功不能单独作为通过依据；\n" +
				"- 在交付说明中如实列出已运行的检查与未执行的验收项，以及环境缺口。",
		},
		{
			ID:          "go-test-discipline",
			Name:        "Go 定向测试与日志留存",
			Description: "Go 改动运行定向测试并留存原始命令与日志",
			Tags:        []string{"通用", "Go"},
			Body: "Go 改动遵守以下测试纪律：\n\n" +
				"- 运行与改动相关的定向测试（`go test ./internal/<pkg>/... -run <TestName> -v`），不只依赖全量构建；\n" +
				"- 需要留存输出时使用 `set -o pipefail` 并通过 `tee` 保存完整日志，确保管道失败能被发现；\n" +
				"- 保留原始命令、退出码与结果，区分实际运行、未执行与失败原因；\n" +
				"- 不因环境缺口把未执行的检查报为通过。",
		},
		{
			ID:          "no-physical-device",
			Name:        "无真机默认验收纪律",
			Description: "默认验收不使用真实物理设备，仅用可复现的软件环境验证",
			Tags:        []string{"通用"},
			Body: "默认验收不依赖真实物理设备：\n\n" +
				"- 使用模拟器、浏览器、单元测试或本地可复现的软件环境完成验收；\n" +
				"- 不要求、不假设存在真机或人工设备操作；\n" +
				"- 确需真机验证的部分如实列为未验证项，并说明所需环境，不阻塞其他已完成的验收。",
		},
	}
}

func (s *Server) snippetsPath() string {
	return filepath.Join(s.root, snippetFile)
}

// snippetLibrary is the lazily-loaded in-memory state of the global
// library, protected by mu. Every snippet read and write goes through this
// one lock; a slow write blocks other snippet operations only — never
// claims, heartbeats or delivery.
type snippetLibrary struct {
	mu      sync.Mutex
	loaded  bool
	catalog snippetCatalog
}

// loadSnippetsLocked reads the catalog from disk, seeding and persisting the
// factory defaults on first initialization. The caller holds snippets.mu.
// A corrupt or unreadable file is an error, never silently overwritten.
func (s *Server) loadSnippetsLocked() (snippetCatalog, error) {
	if s.snippets.loaded {
		return s.snippets.catalog, nil
	}
	data, err := os.ReadFile(s.snippetsPath())
	if errors.Is(err, os.ErrNotExist) {
		cat := s.seedSnippetCatalog()
		if err := s.saveSnippetsLocked(cat); err != nil {
			return snippetCatalog{}, err
		}
		s.snippets.catalog, s.snippets.loaded = cat, true
		return cat, nil
	}
	if err != nil {
		return snippetCatalog{}, fmt.Errorf("read snippet library: %s", Safe(err))
	}
	var cat snippetCatalog
	if err := json.Unmarshal(data, &cat); err != nil {
		return snippetCatalog{}, fmt.Errorf("parse snippet library: %s", Safe(err))
	}
	if cat.Snippets == nil {
		cat.Snippets = map[string]snippetRecord{}
	}
	if !cat.Initialized {
		// A catalog without the initialization mark never came from this
		// writer; refuse to guess rather than re-seeding over admin data.
		return snippetCatalog{}, errors.New("parse snippet library: missing initialized marker")
	}
	s.snippets.catalog, s.snippets.loaded = cat, true
	return cat, nil
}

// saveSnippetsLocked commits cat through the shared atomicWrite. The caller
// holds snippets.mu. A failure leaves the caller's in-memory state and the
// on-disk file as they were.
func (s *Server) saveSnippetsLocked(cat snippetCatalog) error {
	if err := s.atomicWrite(s.snippetsPath(), cat); err != nil {
		return fmt.Errorf("write snippet library: %s", Safe(err))
	}
	return nil
}

// seedSnippetCatalog builds the first-initialization catalog from the
// factory defaults stamped with the Server clock.
func (s *Server) seedSnippetCatalog() snippetCatalog {
	cat := snippetCatalog{Initialized: true, Snippets: map[string]snippetRecord{}}
	for _, d := range snippetDefaults() {
		cat.Snippets[d.ID] = s.newSnippetRecord(d.ID, p.SnippetInput{
			Name: d.Name, Description: d.Description, Tags: d.Tags, Body: d.Body,
		})
	}
	return cat
}

func (s *Server) newSnippetRecord(id string, in p.SnippetInput) snippetRecord {
	return snippetRecord{
		ID:          id,
		Name:        in.Name,
		Description: in.Description,
		Tags:        in.Tags,
		Body:        in.Body,
		Version:     p.SnippetVersion(in.Body),
		UpdatedAt:   s.now().UTC().Format(snippetTimeFormat),
	}
}

// snippetView projects a stored record for display.
func snippetView(rec snippetRecord) p.PromptSnippet {
	return p.PromptSnippet{
		ID: rec.ID, Name: rec.Name, Description: rec.Description,
		Tags: append([]string(nil), rec.Tags...), Body: rec.Body,
		Version: rec.Version, UpdatedAt: rec.UpdatedAt,
	}
}

// liveSnippets returns the records of cat in the stable ID order.
func liveSnippets(cat snippetCatalog) []p.PromptSnippet {
	ids := make([]string, 0, len(cat.Snippets))
	for id := range cat.Snippets {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]p.PromptSnippet, 0, len(ids))
	for _, id := range ids {
		out = append(out, snippetView(cat.Snippets[id]))
	}
	return out
}

// ListSnippets answers the whole global library in stable ID order. The
// answer is read-only: it never initializes or rewrites the catalog on a
// read-only filesystem unless first initialization is still owed.
func (s *Server) ListSnippets() ([]p.PromptSnippet, error) {
	s.snippets.mu.Lock()
	defer s.snippets.mu.Unlock()
	cat, err := s.loadSnippetsLocked()
	if err != nil {
		return nil, err
	}
	return liveSnippets(cat), nil
}

// GetSnippet answers one snippet by ID. A malformed ID is ErrSnippetInvalid
// and a well-formed ID that is absent is ErrSnippetNotFound.
func (s *Server) GetSnippet(id string) (p.PromptSnippet, error) {
	if !p.ValidID(id) {
		return p.PromptSnippet{}, fmt.Errorf("%w: invalid id %q", p.ErrSnippetInvalid, id)
	}
	s.snippets.mu.Lock()
	defer s.snippets.mu.Unlock()
	cat, err := s.loadSnippetsLocked()
	if err != nil {
		return p.PromptSnippet{}, err
	}
	rec, ok := cat.Snippets[id]
	if !ok {
		return p.PromptSnippet{}, fmt.Errorf("%w: %q", p.ErrSnippetNotFound, id)
	}
	return snippetView(rec), nil
}

// CreateSnippet validates and adds one snippet. The ID must satisfy ValidID
// and must not already exist. The body is normalized and hashed before
// the atomic commit; a failed write leaves the library unchanged.
func (s *Server) CreateSnippet(id string, in p.SnippetInput) (p.PromptSnippet, error) {
	if !p.ValidID(id) {
		return p.PromptSnippet{}, fmt.Errorf("%w: invalid id %q", p.ErrSnippetInvalid, id)
	}
	norm, err := p.NormalizeSnippetInput(in)
	if err != nil {
		return p.PromptSnippet{}, err
	}
	s.snippets.mu.Lock()
	defer s.snippets.mu.Unlock()
	cat, err := s.loadSnippetsLocked()
	if err != nil {
		return p.PromptSnippet{}, err
	}
	// The ID must be free.
	if _, ok := cat.Snippets[id]; ok {
		return p.PromptSnippet{}, fmt.Errorf("%w: %q", p.ErrSnippetExists, id)
	}
	rec := s.newSnippetRecord(id, norm)
	next := cloneSnippetCatalog(cat)
	next.Snippets[id] = rec
	if err := s.saveSnippetsLocked(next); err != nil {
		return p.PromptSnippet{}, err
	}
	s.snippets.catalog = next
	return snippetView(rec), nil
}

// UpdateSnippet replaces the mutable fields of an existing snippet. The
// version is always recomputed from the stored body, so an unchanged body
// keeps the version while a changed body yields a new one. A no-op update
// keeps the stored updated_at and writes nothing; any other change stamps
// updated_at with the Server clock. A missing ID is ErrSnippetNotFound;
// a failed write leaves the library unchanged.
func (s *Server) UpdateSnippet(id string, in p.SnippetInput) (p.PromptSnippet, error) {
	if !p.ValidID(id) {
		return p.PromptSnippet{}, fmt.Errorf("%w: invalid id %q", p.ErrSnippetInvalid, id)
	}
	norm, err := p.NormalizeSnippetInput(in)
	if err != nil {
		return p.PromptSnippet{}, err
	}
	s.snippets.mu.Lock()
	defer s.snippets.mu.Unlock()
	cat, err := s.loadSnippetsLocked()
	if err != nil {
		return p.PromptSnippet{}, err
	}
	rec, ok := cat.Snippets[id]
	if !ok {
		return p.PromptSnippet{}, fmt.Errorf("%w: %q", p.ErrSnippetNotFound, id)
	}
	version := p.SnippetVersion(norm.Body)
	if rec.Name == norm.Name && rec.Description == norm.Description &&
		slices.Equal(rec.Tags, norm.Tags) && rec.Body == norm.Body && rec.Version == version {
		return snippetView(rec), nil
	}
	next := cloneSnippetCatalog(cat)
	updated := rec
	updated.Name, updated.Description = norm.Name, norm.Description
	updated.Tags = norm.Tags
	updated.Body = norm.Body
	updated.Version = version
	updated.UpdatedAt = s.now().UTC().Format(snippetTimeFormat)
	next.Snippets[id] = updated
	if err := s.saveSnippetsLocked(next); err != nil {
		return p.PromptSnippet{}, err
	}
	s.snippets.catalog = next
	return snippetView(updated), nil
}

// DeleteSnippet removes one snippet. A missing ID is ErrSnippetNotFound.
// A snippet still referenced by any identity (global, project local or
// project overlay) is refused with ErrSnippetReferenced so identity writes
// and previews can never mount a missing snippet. The reference check and
// the delete happen under one lock order (identities.mu -> snippets.mu), so
// an identity write cannot interleave between the check and the delete. A
// failed write leaves the library unchanged.
func (s *Server) DeleteSnippet(id string) error {
	if !p.ValidID(id) {
		return fmt.Errorf("%w: invalid id %q", p.ErrSnippetInvalid, id)
	}
	s.identities.mu.Lock()
	defer s.identities.mu.Unlock()
	s.snippets.mu.Lock()
	defer s.snippets.mu.Unlock()
	cat, err := s.loadSnippetsLocked()
	if err != nil {
		return err
	}
	if _, ok := cat.Snippets[id]; !ok {
		return fmt.Errorf("%w: %q", p.ErrSnippetNotFound, id)
	}
	idcat, err := s.loadIdentitiesLocked()
	if err != nil {
		return err
	}
	if refs := identitySnippetRefsLocked(idcat, id); len(refs) > 0 {
		return fmt.Errorf("%w: %q is mounted by %s", ErrSnippetReferenced, id, strings.Join(refs, ", "))
	}
	next := cloneSnippetCatalog(cat)
	delete(next.Snippets, id)
	if err := s.saveSnippetsLocked(next); err != nil {
		return err
	}
	s.snippets.catalog = next
	return nil
}

// SnippetReferences answers which identities currently mount snippet id:
// global identities ("global:<id>"), project-exclusive identities
// ("project:<project>:<id>") and project overlays
// ("project:<project>:<id>:overlay"), sorted. It validates the ID and that
// the snippet exists. The result is never nil, so the JSON stays a list.
//
// The identity catalog is read first (identities.mu -> snippets.mu), the same
// lock order as identity writes and snippet deletes, so a returned reference
// list is consistent with the library at the time it was read.
func (s *Server) SnippetReferences(id string) (p.SnippetReferences, error) {
	if !p.ValidID(id) {
		return p.SnippetReferences{}, fmt.Errorf("%w: invalid id %q", p.ErrSnippetInvalid, id)
	}
	s.identities.mu.Lock()
	defer s.identities.mu.Unlock()
	idcat, err := s.loadIdentitiesLocked()
	if err != nil {
		return p.SnippetReferences{}, err
	}
	s.snippets.mu.Lock()
	cat, err := s.loadSnippetsLocked()
	s.snippets.mu.Unlock()
	if err != nil {
		return p.SnippetReferences{}, err
	}
	rec, ok := cat.Snippets[id]
	if !ok {
		return p.SnippetReferences{}, fmt.Errorf("%w: %q", p.ErrSnippetNotFound, id)
	}
	refs := identitySnippetRefsLocked(idcat, id)
	if refs == nil {
		refs = []string{} // the wire shape stays a JSON array, never null
	}
	return p.SnippetReferences{SnippetID: id, Version: rec.Version, Refs: refs}, nil
}

func cloneSnippetCatalog(cat snippetCatalog) snippetCatalog {
	next := snippetCatalog{Initialized: cat.Initialized, Snippets: maps.Clone(cat.Snippets)}
	if next.Snippets == nil {
		next.Snippets = map[string]snippetRecord{}
	}
	// Tags slices are shared by value in the clone; every write replaces
	// whole records, never mutates the shared slice in place.
	return next
}
