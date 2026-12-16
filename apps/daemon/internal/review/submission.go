package review

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	DecisionPattern  = ".cv-review-decision-*.json"
	MaxDecisionBytes = 1 << 20
)

func ValidDecisionName(name string) bool {
	ok, _ := filepath.Match(DecisionPattern, name)
	return ok && len(name) >= len(DecisionPattern) && !strings.ContainsAny(name, `/\`)
}

type submittedFinding struct {
	Summary  string `json:"summary"`
	Severity string `json:"severity,omitempty"`
	Blocking bool   `json:"blocking,omitempty"`
	Path     string `json:"path,omitempty"`
	Line     int    `json:"line,omitempty"`
}

// Submit records one explicit review in the scratch checkout. CLI prose is
// never inspected for intent. The controller independently rechecks HEAD.
func Submit(args []string, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("review requires approve, changes or wait")
	}
	var v Verdict
	switch args[0] {
	case "approve":
		v.Decision = Approve
	case "changes":
		v.Decision = ChangesRequired
	case "wait":
		v.Decision = Wait
	default:
		return errors.New("unknown review action")
	}
	flags := flag.NewFlagSet("review "+args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	to := flags.String("to", "", "receipt provided for this turn")
	report := flags.String("message-file", "", "report in the review directory")
	flags.StringVar(&v.Baseline, "head", "", "reviewed HEAD")
	flags.StringVar(&v.DecisionBrief, "brief", "", "short decision rationale")
	flags.StringVar(&v.BreakerState, "breaker", "", "breaker state")
	flags.StringVar(&v.ScopeAudit, "scope-audit", "", "scope audit status")
	flags.Func("verify", "command or check and observed result", func(value string) error { v.Verification = append(v.Verification, value); return nil })
	findings := []submittedFinding{}
	for _, name := range []string{"finding", "blocking", "critical"} {
		flags.Func(name, "finding summary", func(text string) error {
			f := submittedFinding{Summary: text, Blocking: name != "finding"}
			if name == "critical" {
				f.Severity = "CRITICAL"
			}
			findings = append(findings, f)
			return nil
		})
	}
	flags.Func("path", "path for preceding finding", func(value string) error {
		if len(findings) == 0 {
			return errors.New("missing finding")
		}
		findings[len(findings)-1].Path = value
		return nil
	})
	flags.Func("line", "line for preceding finding", func(value string) error {
		if len(findings) == 0 {
			return errors.New("missing finding")
		}
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 {
			return errors.New("expected positive line")
		}
		findings[len(findings)-1].Line = n
		return nil
	})
	flags.Func("evidence", "name of candidate-specific evidence", func(name string) error {
		v.ManualEvidence = append(v.ManualEvidence, ManualEvidence{Name: name})
		return nil
	})
	for _, key := range []string{"command", "result", "url"} {
		flags.Func(key, "detail for preceding evidence", func(value string) error {
			if len(v.ManualEvidence) == 0 {
				return errors.New("missing evidence name")
			}
			e := &v.ManualEvidence[len(v.ManualEvidence)-1]
			switch key {
			case "command":
				e.Command = value
			case "result":
				e.Result = value
			case "url":
				e.EvidenceURL = value
			}
			return nil
		})
	}
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 || !ValidDecisionName(*to) || *report == "" {
		return errors.New("expected --to RECEIPT --head SHA --message-file REPORT")
	}
	for i := range v.ManualEvidence {
		v.ManualEvidence[i].CandidateSHA = v.Baseline
	}
	root, err := os.OpenRoot(".")
	if err != nil {
		return err
	}
	defer root.Close()
	f, err := root.Open(*report)
	if err != nil {
		return fmt.Errorf("open review report: %w", err)
	}
	content, err := io.ReadAll(io.LimitReader(f, MaxDecisionBytes+1))
	f.Close()
	if err != nil {
		return fmt.Errorf("read review report: %w", err)
	}
	v.Summary = string(content)
	data, err := json.Marshal(struct {
		Verdict
		Findings []submittedFinding `json:"findings"`
		Metadata []submittedFinding `json:"structuredFindings"`
	}{v, findings, findings})
	if err != nil {
		return err
	}
	return SaveDecision(".", *to, data, false)
}

func SaveDecision(dir, name string, data []byte, replay bool) error {
	if !ValidDecisionName(name) {
		return errors.New("invalid review receipt")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if len(data) > MaxDecisionBytes {
		return errors.New("review exceeds receipt limit")
	}
	if _, err := Parse(string(data)); err != nil {
		return err
	}
	info, err := root.Lstat(name)
	if err == nil && info.Mode().IsRegular() && replay && info.Size() == int64(len(data)) {
		existing, err := root.ReadFile(name)
		if err == nil && string(existing) == string(data) {
			return nil
		}
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() != 0 {
		return errors.New("missing or already used review receipt")
	}
	out, err := root.OpenFile(name, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	opened, err := out.Stat()
	if err != nil || !os.SameFile(info, opened) || opened.Size() != 0 {
		out.Close()
		return errors.New("review receipt changed")
	}
	_, err = out.Write(data)
	return errors.Join(err, out.Close())
}
