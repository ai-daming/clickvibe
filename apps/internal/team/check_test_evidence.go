package team

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/google/uuid"
)

const (
	maxCheckTestReport    = 1 << 20
	maxCheckTestArtifacts = 8 << 20
)

// checkTestRun owns a fresh directory for each configured invocation. Give
// the planner and test command separate write roots. The check receives the
// validated plan as input, while the comparison uses the frozen Go value.
type checkTestRun struct {
	id          string
	dir         string
	env         []string
	planFile    string
	resultsRoot *os.Root
	started     time.Time
	bodies      map[string]string
}

func (r *checkTestRun) close() {
	if r.resultsRoot != nil {
		_ = r.resultsRoot.Close()
	}
	_ = os.RemoveAll(r.dir)
}

func (t *team) startCheckTestRun(build isolatedCommand, ctx context.Context, wt string, journal EvidenceJournal, ident EvidenceIdent, meta checkEvidenceRun, commit string, dirty *bool) (*checkTestRun, error) {
	if meta.Baseline == "" || commit == "" || dirty == nil || *dirty {
		return nil, fmt.Errorf("test evidence requires a pinned baseline and a clean candidate")
	}
	dir, err := os.MkdirTemp(t.dir, "check-tests-")
	if err != nil {
		return nil, fmt.Errorf("prepare test evidence directory: %w", err)
	}
	r := &checkTestRun{
		id: uuid.NewString(), dir: dir, bodies: map[string]string{},
		env: []string{"CV_CHECK_BASELINE=" + meta.Baseline, "CV_CHECK_CANDIDATE=" + commit},
	}
	r.env = append(r.env, "CV_CHECK_RUN_ID="+r.id)
	if len(meta.Config.Plan) > 0 {
		if err := t.runCheckTestPlan(build, ctx, wt, journal, ident, meta, r, commit); err != nil {
			return r, err
		}
	}
	if meta.Config.Results {
		root := filepath.Join(dir, "results")
		if err := os.MkdirAll(filepath.Join(root, "artifacts"), 0o700); err != nil {
			return r, fmt.Errorf("prepare test results directory: %w", err)
		}
		r.resultsRoot, err = os.OpenRoot(root)
		if err != nil {
			return r, fmt.Errorf("open test results directory: %w", err)
		}
		r.env = append(r.env, "CV_CHECK_RESULTS_PATH="+filepath.Join(root, "results.json"), "CV_CHECK_ARTIFACT_DIR="+filepath.Join(root, "artifacts"))
	}
	return r, nil
}

func (t *team) runCheckTestPlan(build isolatedCommand, ctx context.Context, wt string, journal EvidenceJournal, ident EvidenceIdent, meta checkEvidenceRun, r *checkTestRun, commit string) error {
	dir := filepath.Join(r.dir, "plan")
	if err := os.Mkdir(dir, 0o700); err != nil {
		return fmt.Errorf("prepare test plan directory: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open test plan directory: %w", err)
	}
	defer root.Close()
	planFile := filepath.Join(dir, "plan.json")
	r.env = append(r.env, "CV_CHECK_PLAN_PATH="+planFile)
	started := time.Now().Truncate(time.Second)
	ident.Seq = t.nextCheckEvidenceSeq(ident.Member)
	planMeta := checkEvidenceRun{Index: meta.Index, Phase: meta.Phase + "-plan", Baseline: meta.Baseline, StageEnv: r.env, StageDir: dir, Env: meta.Env}
	if _, err := t.runCheckEvidenceWith(build, ctx, meta.Config.Plan, wt, journal, ident, planMeta); err != nil {
		return fmt.Errorf("test plan command failed: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("test plan command interrupted: %w", err)
	}
	if head, dirty, _, gaps := t.checkVersionSnapshotWith(build, ctx, wt); head != commit || dirty == nil || *dirty {
		return fmt.Errorf("test plan changed the candidate or its version could not be confirmed: %s", strings.Join(gaps, "; "))
	}
	plan := &protocol.CheckTestPlan{}
	if err := readCheckTestReport(root, "plan.json", "test plan", started, plan); err != nil {
		return err
	}
	if plan.RunID != r.id {
		return fmt.Errorf("test plan belongs to a different check run")
	}
	if plan.Items == nil || strings.TrimSpace(plan.Reason) == "" {
		return fmt.Errorf("test plan requires items and a selection reason, including when zero items are selected")
	}
	selected := make(map[string]bool, len(plan.Items))
	for _, item := range plan.Items {
		switch {
		case !checkTestID(item.ID):
			return fmt.Errorf("invalid planned test ID %q", item.ID)
		case selected[item.ID]:
			return fmt.Errorf("%s: duplicate plan item", item.ID)
		case strings.TrimSpace(item.Reason) == "":
			return fmt.Errorf("%s: missing selection reason", item.ID)
		}
		selected[item.ID] = true
	}
	meta.Tests.Plan = plan
	r.planFile = planFile
	return nil
}

func readCheckTestReport(root *os.Root, name, label string, started time.Time, dst any) error {
	data, err := readCheckTestFile(root, name, started, maxCheckTestReport)
	if err != nil {
		return fmt.Errorf("read %s: %w", label, err)
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("decode %s: %w", label, err)
	}
	return nil
}

// readCheckTestFile reads from the directory handle opened before launch.
// Reject links, special files and preserved timestamps from older runs.
func readCheckTestFile(root *os.Root, name string, started time.Time, limit int64) ([]byte, error) {
	if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\:\x00") {
		return nil, fmt.Errorf("invalid artifact path %q", name)
	}
	before, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, fmt.Errorf("%q must be a regular file", name)
	}
	for parent := filepath.ToSlash(filepath.Dir(name)); parent != "."; parent = filepath.ToSlash(filepath.Dir(parent)) {
		dir, err := root.Lstat(parent)
		if err != nil {
			return nil, err
		}
		if !dir.IsDir() {
			return nil, fmt.Errorf("artifact parent %q must be a directory", parent)
		}
	}
	f, err := root.OpenFile(name, os.O_RDONLY|nonblockFlag, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(before, info) || !checkEvidenceSingleLink(f, info) {
		return nil, fmt.Errorf("%q must be an unlinked regular file", name)
	}
	if info.ModTime().Before(started) {
		return nil, fmt.Errorf("%q predates this check run", name)
	}
	if info.Size() > limit {
		return nil, fmt.Errorf("%q exceeds the evidence size limit", name)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%q exceeds the evidence size limit", name)
	}
	if len(bytes.TrimSpace(data)) == 0 || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, fmt.Errorf("%q must contain nonempty UTF-8 text", name)
	}
	return data, nil
}

func (r *checkTestRun) collect(t *team, evidence *protocol.CheckTestEvidence, stdout, stderr int64, commandErr error) {
	add := func(s string) { evidence.Gaps = append(evidence.Gaps, t.checkDiagnostic(s)) }
	if r.resultsRoot != nil {
		results := &protocol.CheckTestResults{}
		switch err := readCheckTestReport(r.resultsRoot, "results.json", "test results", r.started, results); {
		case err != nil:
			add(err.Error())
		case results.RunID != r.id:
			add("test results belong to a different check run")
		case results.Items == nil:
			add("test results require an items array, including when no tests ran")
		default:
			evidence.Results = results
		}
	}
	if commandErr != nil {
		add("check command failed: " + commandErr.Error())
	}
	planned := map[string]bool{}
	if plan := evidence.Plan; plan != nil {
		for _, unknown := range plan.Unknown {
			add("unknown impact: " + unknown)
		}
		for _, item := range plan.Items {
			planned[item.ID] = true
		}
	}
	if evidence.Results == nil {
		return
	}
	seen := map[string]bool{}
	sourceErrors := map[string]error{}
	remaining := int64(maxCheckTestArtifacts)
	for _, item := range evidence.Results.Items {
		switch {
		case !checkTestID(item.ID):
			add(fmt.Sprintf("invalid result test ID %q", item.ID))
		case seen[item.ID]:
			add(item.ID + ": conflicting or duplicate results")
		}
		seen[item.ID] = true
		switch item.Status {
		case "passed":
		case "failed":
			add(item.ID + ": failed")
		case "skipped":
			if planned[item.ID] {
				add(item.ID + ": skipped")
			}
		default:
			add(item.ID + ": invalid result status " + strconv.Quote(item.Status))
		}
		sourceErr, known := sourceErrors[item.Source]
		if !known {
			sourceErr = r.readSource(t, item.Source, stdout, stderr, &remaining)
			sourceErrors[item.Source] = sourceErr
		}
		if sourceErr != nil {
			add(item.ID + ": " + sourceErr.Error())
		}
	}
	if evidence.Plan != nil {
		for _, item := range evidence.Plan.Items {
			if !seen[item.ID] {
				add(item.ID + ": missing result")
			}
		}
	}
}

func checkTestID(id string) bool {
	return strings.TrimSpace(id) == id && id != "" && strings.IndexFunc(id, unicode.IsControl) < 0
}

func (r *checkTestRun) readSource(t *team, source string, stdout, stderr int64, remaining *int64) error {
	switch source {
	case "stdout":
		if stdout > 0 {
			return nil
		}
		return fmt.Errorf("stdout was empty")
	case "stderr":
		if stderr > 0 {
			return nil
		}
		return fmt.Errorf("stderr was empty")
	}
	if !checkTestID(source) || !fs.ValidPath(source) || source == "." || strings.ContainsAny(source, "\\:\x00") {
		return fmt.Errorf("invalid artifact path %q", source)
	}
	data, err := readCheckTestFile(r.resultsRoot, "artifacts/"+source, r.started, *remaining)
	if err != nil {
		return fmt.Errorf("result source %q: %w", source, err)
	}
	*remaining -= int64(len(data))
	// A positional archive path is unnecessary. Reject source names that
	// change on redaction so an archive never has a credential in its name.
	if t.redactCheckText(source) != source {
		return fmt.Errorf("result source path contains redacted content")
	}
	r.bodies["bodies/test-artifacts/"+source] = string(checkRedactedBytes(t, data))
	return nil
}

func (t *team) redactCheckTestEvidence(e *protocol.CheckTestEvidence) {
	if e.Plan != nil {
		e.Plan.Reason = t.redactCheckText(e.Plan.Reason)
		for i, item := range e.Plan.Items {
			e.Plan.Items[i] = protocol.CheckTestPlanItem{ID: t.redactCheckText(item.ID), Reason: t.redactCheckText(item.Reason)}
		}
		for i, reason := range e.Plan.Unknown {
			e.Plan.Unknown[i] = t.redactCheckText(reason)
		}
	}
	if e.Results != nil {
		for i, item := range e.Results.Items {
			e.Results.Items[i] = protocol.CheckTestResultItem{ID: t.redactCheckText(item.ID), Status: t.redactCheckText(item.Status), Source: t.redactCheckText(item.Source)}
		}
	}
}

func checkTestScope(e *protocol.CheckTestEvidence) string {
	switch e.Scope() {
	case "command_only":
		return "命令退出结果和日志可查，用例范围未核实"
	case "plan_only":
		return fmt.Sprintf("计划含 %d 项，缺少实际测试结果。%s", len(e.Plan.Items), oneLine(e.Plan.Reason))
	case "results_only":
		passed, skipped := 0, 0
		for _, item := range e.Results.Items {
			switch item.Status {
			case "passed":
				passed++
			case "skipped":
				skipped++
			}
		}
		return fmt.Sprintf("实际报告通过 %d 项、跳过 %d 项，必测范围未核实", passed, skipped)
	case "zero":
		return fmt.Sprintf("计划无必测项，本次报告 %d 项结果。%s", len(e.Results.Items), oneLine(e.Plan.Reason))
	case "matched":
		return fmt.Sprintf("计划中 %d 项均有本次通过结果，本次报告 %d 项", len(e.Plan.Items), len(e.Results.Items))
	default:
		return "测试证据缺口。" + strings.Join(e.Gaps, " | ")
	}
}
