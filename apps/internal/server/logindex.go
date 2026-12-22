package server

// Rebuildable SQLite metadata projection for the permanent log archive
// (#639). The index never holds full event bodies: it stores filter/order
// columns, a bounded snippet, a body digest/length and a locator back to
// the authoritative original (online JSON, gzip archive, segment store or
// audit log). Every fact can be rebuilt from those originals and the
// archive/manifest headers; the index is never authoritative on its own.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	logIndexSchemaVersion = 1
	logSnippetRunes       = 160
	logIndexDirName       = "index"
	logIndexDBName        = "logs.sqlite3"
	logIndexDirtyName     = "dirty"
)

var (
	// ErrLogIndexMissing is returned when the projection has not been
	// built yet (a fresh upgrade or a lost index file). It is explicit:
	// readers may use the legacy entry instead, but never mistake an
	// absent index for an empty archive.
	ErrLogIndexMissing = errors.New("日志索引缺失，需要重建")
	// ErrLogIndexCorrupt is returned when the index database itself is
	// unreadable or has an incompatible schema.
	ErrLogIndexCorrupt = errors.New("日志索引损坏")
	// ErrLogEventNotFound is returned when a scoped event locator has no
	// matching record. It never distinguishes a foreign issue from a
	// missing one, so it cannot be used to probe another scope.
	ErrLogEventNotFound = errors.New("日志事件不存在")
)

func (s *Server) logIndexPath() string {
	return filepath.Join(s.root, logIndexDirName, logIndexDBName)
}

func (s *Server) logIndexDirtyDir() string {
	return filepath.Join(s.root, logIndexDirName, logIndexDirtyName)
}

func (s *Server) logIndexDirtyPath(project, issue string) string {
	return filepath.Join(s.logIndexDirtyDir(), hash(project, issue)+".json")
}

type logIndexDirty struct {
	Project, Issue, Reason string
	At                     string
}

func (s *Server) markLogIndexDirty(project, issue string, err error) {
	if err == nil {
		return
	}
	dir := s.logIndexDirtyDir()
	if e := os.MkdirAll(dir, 0o700); e != nil {
		return
	}
	reason := Safe(err)
	if len(reason) > 300 {
		reason = reason[:300]
	}
	b, _ := json.Marshal(logIndexDirty{Project: project, Issue: issue, Reason: reason, At: s.now().UTC().Format(time.RFC3339Nano)})
	_ = os.WriteFile(s.logIndexDirtyPath(project, issue), b, 0o600)
}

func (s *Server) clearLogIndexDirty(project, issue string) {
	_ = os.Remove(s.logIndexDirtyPath(project, issue))
}

func (s *Server) clearAllLogIndexDirty() {
	_ = os.RemoveAll(s.logIndexDirtyDir())
}

// indexDirtyGaps returns the bounded dirty-scope diagnostics intersecting
// the query's scope. A query never hides an unrelated scope gap, but
// only reports gaps that can affect its own answer.
func (s *Server) indexDirtyGaps(project, issue string) []logGap {
	ents, err := os.ReadDir(s.logIndexDirtyDir())
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return []logGap{{Scope: logScope(project, issue), Reason: "索引状态标记不可读: " + Safe(err)}}
	}
	var gaps []logGap
	for _, ent := range ents {
		if !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(s.logIndexDirtyDir(), ent.Name()))
		if err != nil {
			gaps = append(gaps, logGap{Scope: logScope(project, issue), Reason: "索引状态标记不可读: " + Safe(err)})
			continue
		}
		var d logIndexDirty
		if err = json.Unmarshal(b, &d); err != nil {
			gaps = append(gaps, logGap{Scope: logScope(project, issue), Reason: "索引状态标记损坏"})
			continue
		}
		if project != "" && d.Project != "" && d.Project != project {
			continue
		}
		if issue != "" && d.Issue != "" && d.Issue != issue {
			continue
		}
		// Do not carry unbounded/raw reasons into a diagnostic.
		reason := d.Reason
		if len(reason) > 240 {
			reason = reason[:240]
		}
		gaps = append(gaps, logGap{Scope: logScope(d.Project, d.Issue), Reason: "索引未覆盖最新变更: " + reason})
	}
	return gaps
}

// logIndexHandleLocked returns the cached open index handle, opening and
// initializing the schema once per server process. The caller holds
// indexMu. A returned handle stays owned by the server; callers must not
// close it, and dropLogIndexLocked releases it after a failed operation
// or an index file swap.
func (s *Server) logIndexHandleLocked() (*sql.DB, *logIndexWriter, error) {
	// The file can disappear out-of-band (a rebuild swap, a removed
	// index); a cached handle would then write into an unlinked inode.
	// One stat is far cheaper than reopening and re-parsing the schema.
	if s.logIndexDB != nil {
		if _, err := os.Stat(s.logIndexPath()); err != nil {
			s.dropLogIndexLocked()
			if !os.IsNotExist(err) {
				return nil, nil, fmt.Errorf("%w: %s", ErrLogIndexCorrupt, Safe(err))
			}
			// A vanished index falls through to the open below, which
			// recreates it: this is the legacy inline behaviour, where the
			// first event after a deletion rebuilt the file and wrote
			// itself. indexOnlineEvent has already marked the legacy gap
			// dirty before calling here, so reads keep reporting the
			// incomplete projection until an explicit rebuild backfills it.
		}
	}
	if s.logIndexDB == nil {
		db, err := openLogIndex(s.logIndexPath(), true)
		if err != nil {
			return nil, nil, err
		}
		// One connection (MaxOpenConns(1)) serves every inline write, so
		// the upsert statements are compiled once here; each transaction
		// binds them through tx.Stmt instead of re-parsing the SQL.
		selRowFP, err := db.Prepare(logSelectSeqFPSQL)
		if err == nil {
			selMeta, e := db.Prepare(logSelectMetaSQL)
			if e == nil {
				setMeta, e := db.Prepare(logSetMetaSQL)
				if e == nil {
					upsert, e := db.Prepare(logUpsertRowSQL)
					if e == nil {
						s.logIndexDB = db
						s.logIndexStmts = &logIndexWriter{selRowFP: selRowFP, selMeta: selMeta, setMetaStmt: setMeta, upsert: upsert}
						return db, s.logIndexStmts, nil
					}
					_ = setMeta.Close()
				}
				_ = selMeta.Close()
			}
			_ = selRowFP.Close()
		}
		// Prepared statements are an optimization; fall back to the
		// raw per-call path when they cannot be compiled.
		s.logIndexDB = db
		return db, nil, nil
	}
	return s.logIndexDB, s.logIndexStmts, nil
}

// dropLogIndexLocked closes and forgets the cached index handle. The
// caller holds indexMu and has already decided the handle is untrusted:
// a failed inline write, or a rebuild that swapped the database file.
func (s *Server) dropLogIndexLocked() {
	if p := s.logIndexStmts; p != nil {
		for _, st := range []*sql.Stmt{p.selRowFP, p.selMeta, p.setMetaStmt, p.upsert} {
			if st != nil {
				_ = st.Close()
			}
		}
		s.logIndexStmts = nil
	}
	if s.logIndexDB != nil {
		_ = s.logIndexDB.Close()
		s.logIndexDB = nil
	}
}

func logScope(project, issue string) string {
	switch {
	case project != "" && issue != "":
		return project + "#" + issue
	case project != "":
		return project
	case issue != "":
		return "issue:" + issue
	default:
		return "*"
	}
}

func openLogIndex(path string, create bool) (*sql.DB, error) {
	if !create {
		if _, err := os.Stat(path); err != nil {
			if os.IsNotExist(err) {
				return nil, ErrLogIndexMissing
			}
			return nil, fmt.Errorf("%w: %s", ErrLogIndexCorrupt, Safe(err))
		}
	}
	if create {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
	}
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrLogIndexCorrupt, Safe(err))
	}
	db.SetMaxOpenConns(1)
	if err = db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("%w: %s", ErrLogIndexCorrupt, Safe(err))
	}
	if err = initLogIndexSchema(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("%w: %s", ErrLogIndexCorrupt, Safe(err))
	}
	return db, nil
}

const logIndexSchema = `
CREATE TABLE IF NOT EXISTS meta (
  k TEXT PRIMARY KEY,
  v TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS events (
  seq INTEGER NOT NULL,
  project TEXT NOT NULL,
  issue TEXT NOT NULL,
  id TEXT NOT NULL,
  time TEXT NOT NULL,
  time_ns INTEGER NOT NULL,
  time_valid INTEGER NOT NULL,
  kind TEXT NOT NULL,
  agent TEXT NOT NULL,
  role TEXT NOT NULL,
  profile TEXT NOT NULL,
  session TEXT NOT NULL,
  call_ids TEXT NOT NULL,
  providers TEXT NOT NULL,
  models TEXT NOT NULL,
  results TEXT NOT NULL,
  pr_ids TEXT NOT NULL,
  candidates TEXT NOT NULL,
  commits TEXT NOT NULL,
  meta TEXT NOT NULL,
  fingerprint TEXT NOT NULL,
  snippet TEXT NOT NULL,
  body_len INTEGER NOT NULL,
  truncated INTEGER NOT NULL,
  body_sha TEXT NOT NULL,
  body_kind TEXT NOT NULL,
  segment TEXT NOT NULL,
  orig_digest TEXT NOT NULL,
  art_path TEXT NOT NULL,
  phase TEXT NOT NULL,
  reduced INTEGER NOT NULL,
  source TEXT NOT NULL,
  source_file TEXT NOT NULL,
  indexed_at TEXT NOT NULL,
  PRIMARY KEY (project, issue, id)
);
CREATE INDEX IF NOT EXISTS events_key ON events(time_ns, project, issue, id);
CREATE INDEX IF NOT EXISTS events_scope_key ON events(project, issue, time_ns, id);
CREATE INDEX IF NOT EXISTS events_seq ON events(seq);
CREATE TABLE IF NOT EXISTS sources (
  project TEXT NOT NULL,
  issue TEXT NOT NULL,
  rel TEXT NOT NULL,
  size INTEGER NOT NULL,
  mtime_ns INTEGER NOT NULL,
  PRIMARY KEY (project, issue, rel)
);
`

func initLogIndexSchema(db *sql.DB) error {
	var v string
	err := db.QueryRow(`SELECT v FROM meta WHERE k='schema'`).Scan(&v)
	if err == nil {
		if v != fmt.Sprintf("%d", logIndexSchemaVersion) {
			return fmt.Errorf("unsupported schema %s", v)
		}
		_, e := db.Exec(`CREATE TABLE IF NOT EXISTS sources (
  project TEXT NOT NULL, issue TEXT NOT NULL, rel TEXT NOT NULL,
  size INTEGER NOT NULL, mtime_ns INTEGER NOT NULL,
  PRIMARY KEY (project, issue, rel))`)
		return e
	}
	if !strings.Contains(err.Error(), "no such table") {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(logIndexSchema); err != nil {
		// A brand new file may have only part of the tables; the schema
		// is idempotent, so re-running is safe when CREATE IF NOT EXISTS
		// was reached. Any real failure is returned.
		return err
	}
	if _, err = tx.Exec(`INSERT OR IGNORE INTO meta(k,v) VALUES ('schema',?),('epoch','1'),('seq','0')`, fmt.Sprintf("%d", logIndexSchemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

func logIndexMeta(db *sql.DB, key string) (string, error) {
	var v string
	err := db.QueryRow(`SELECT v FROM meta WHERE k=?`, key).Scan(&v)
	return v, err
}

func logIndexMetaInt(db *sql.DB, key string) (int64, error) {
	v, err := logIndexMeta(db, key)
	if err != nil {
		return 0, err
	}
	var n int64
	_, err = fmt.Sscan(v, &n)
	return n, err
}

func logIndexSetMeta(tx *sql.Tx, key, val string) error {
	_, err := tx.Exec(`INSERT INTO meta(k,v) VALUES (?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, key, val)
	return err
}

const logSelectSeqFPSQL = `SELECT seq, fingerprint FROM events WHERE project=? AND issue=? AND id=?`
const logSelectMetaSQL = `SELECT v FROM meta WHERE k='seq'`
const logSetMetaSQL = `INSERT INTO meta(k,v) VALUES (?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`
const logUpsertRowSQL = `
INSERT INTO events(seq,project,issue,id,time,time_ns,time_valid,kind,agent,role,profile,session,
 call_ids,providers,models,results,pr_ids,candidates,commits,meta,fingerprint,snippet,body_len,truncated,
 body_sha,body_kind,segment,orig_digest,art_path,phase,reduced,source,source_file,indexed_at)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(project,issue,id) DO UPDATE SET
 seq=events.seq, time=excluded.time, time_ns=excluded.time_ns, time_valid=excluded.time_valid,
 kind=excluded.kind, agent=excluded.agent, role=excluded.role, profile=excluded.profile,
 session=excluded.session, call_ids=excluded.call_ids, providers=excluded.providers,
 models=excluded.models, results=excluded.results, pr_ids=excluded.pr_ids,
 candidates=excluded.candidates, commits=excluded.commits, meta=excluded.meta,
 fingerprint=excluded.fingerprint, snippet=excluded.snippet, body_len=excluded.body_len,
 truncated=excluded.truncated, body_sha=excluded.body_sha, body_kind=excluded.body_kind,
 segment=excluded.segment, orig_digest=excluded.orig_digest, art_path=excluded.art_path,
 phase=excluded.phase, reduced=excluded.reduced, source=excluded.source,
 source_file=excluded.source_file, indexed_at=excluded.indexed_at`

// logIndexWriter supplies the statements of one inline upsert transaction.
// The raw form re-parses its SQL per call (rebuild path); the prepared
// form binds server-cached compiled statements to the transaction, so the
// per-event write does not re-run the SQL parser for every fact.
type logIndexWriter struct {
	tx                                     *sql.Tx
	selRowFP, selMeta, setMetaStmt, upsert *sql.Stmt
}

func (w logIndexWriter) row(args ...any) *sql.Row {
	if w.selRowFP != nil {
		return w.selRowFP.QueryRow(args...)
	}
	return w.tx.QueryRow(logSelectSeqFPSQL, args...)
}

func (w logIndexWriter) metaSeq() (string, error) {
	var v string
	var err error
	if w.selMeta != nil {
		err = w.selMeta.QueryRow().Scan(&v)
	} else {
		err = w.tx.QueryRow(logSelectMetaSQL).Scan(&v)
	}
	return v, err
}

func (w logIndexWriter) setMeta(key, val string) error {
	if w.setMetaStmt != nil {
		_, err := w.setMetaStmt.Exec(key, val)
		return err
	}
	_, err := w.tx.Exec(logSetMetaSQL, key, val)
	return err
}

func (w logIndexWriter) upsertRow(values ...any) error {
	if w.upsert != nil {
		_, err := w.upsert.Exec(values...)
		return err
	}
	_, err := w.tx.Exec(logUpsertRowSQL, values...)
	return err
}

func upsertLogIndexRow(tx *sql.Tx, r *logIndexRow, allocateSeq bool) error {
	return upsertLogIndexRowWith(logIndexWriter{tx: tx}, r, allocateSeq)
}

func upsertLogIndexRowWith(w logIndexWriter, r *logIndexRow, allocateSeq bool) error {
	existingSeq := int64(0)
	var oldFP string
	err := w.row(r.Project, r.Issue, r.ID).Scan(&existingSeq, &oldFP)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		if oldFP != r.Fingerprint && oldFP != "" && r.Fingerprint != "" {
			return fmt.Errorf("event ID conflict: %s", r.ID)
		}
		r.Seq = existingSeq
	} else {
		if allocateSeq {
			seq, err := w.metaSeq()
			if err != nil {
				return err
			}
			var n int64
			if _, err = fmt.Sscan(seq, &n); err != nil {
				return err
			}
			n++
			r.Seq = n
			if err = w.setMeta("seq", fmt.Sprintf("%d", n)); err != nil {
				return err
			}
		}
	}
	reduced := 0
	if r.Reduced {
		reduced = 1
	}
	valid := 0
	if r.TimeValid {
		valid = 1
	}
	trunc := 0
	if r.Truncated {
		trunc = 1
	}
	err = w.upsertRow(
		r.Seq, r.Project, r.Issue, r.ID, r.Time, r.TimeNS, valid, r.Kind, r.Agent, r.Role,
		r.Profile, r.Session, r.CallIDs, r.Providers, r.Models, r.Results, r.PRIDs,
		r.Candidates, r.Commits, r.Meta, r.Fingerprint, r.Snippet, r.BodyLen, trunc,
		r.BodySHA, r.BodyKind, r.Segment, r.OrigDigest, r.ArtPath, r.Phase, reduced,
		r.Source, r.SourceFile, r.IndexedAt)
	if err != nil {
		return err
	}
	return w.setMeta("indexed_at", r.IndexedAt)
}

// indexOnlineEvent records a newly durable online/audit event. It is
// best-effort for callers that already committed the authoritative file:
// a failure leaves a bounded dirty marker so later reads report the gap
// explicitly instead of silently serving a stale projection.
func (s *Server) indexOnlineEvent(e p.Event, source, sourceFile string) {
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	path := s.logIndexPath()
	if _, err := os.Stat(path); os.IsNotExist(err) {
		// A fresh root creates its index directly; a root that already
		// carries other legacy records needs an explicit rebuild, so the
		// new index is marked incomplete for those records.
		if s.hasLegacyLogDataExcept(e.Project, e.Issue, source, sourceFile) {
			s.markLogIndexDirty("", "", errors.New("历史日志尚未回填索引"))
		}
	}
	db, prepared, err := s.logIndexHandleLocked()
	if err != nil {
		s.markLogIndexDirty(e.Project, e.Issue, err)
		return
	}
	tx, err := db.Begin()
	if err != nil {
		s.dropLogIndexLocked()
		s.markLogIndexDirty(e.Project, e.Issue, err)
		return
	}
	defer tx.Rollback()
	row := s.logRowFromEvent(e, source, sourceFile, "inline", "", "online", false)
	w := logIndexWriter{tx: tx}
	if prepared != nil {
		w.selRowFP, w.selMeta, w.setMetaStmt, w.upsert = tx.Stmt(prepared.selRowFP), tx.Stmt(prepared.selMeta), tx.Stmt(prepared.setMetaStmt), tx.Stmt(prepared.upsert)
	}
	if err = upsertLogIndexRowWith(w, &row, true); err != nil {
		s.dropLogIndexLocked()
		s.markLogIndexDirty(e.Project, e.Issue, err)
		return
	}
	if err = tx.Commit(); err != nil {
		s.dropLogIndexLocked()
		s.markLogIndexDirty(e.Project, e.Issue, err)
	}
}
