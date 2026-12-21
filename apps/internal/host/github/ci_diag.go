package github

// Read-only diagnosis of a hosted-CI failure, bound to one exact candidate.
// Errors carry the phase and a redacted cause; every limitation comes back
// as a bounded note, never as a failed diagnosis or a guessed evidence
// fetch.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// maxDiagJobs bounds how many failed jobs are diagnosed with evidence
	// per round; every failed job stays listed by name.
	maxDiagJobs = 3
	// maxDiagNoteChars bounds one note line.
	maxDiagNoteChars = 400
)

// CIDiag collects the structured failure diagnosis of one exact candidate.
// The PR's current head must still be pr.Head; an empty head pins nothing
// and is refused before any command. Errors carry the phase and a redacted
// cause; the diagnosis always names its own candidate head.
func (h *Host) CIDiag(ctx context.Context, pr protocol.PR) (protocol.CIDiagnosis, error) {
	ctx, cancel := context.WithTimeout(ctx, diagDeadline)
	defer cancel()
	diag := protocol.CIDiagnosis{Head: pr.Head}
	if pr.ID == "" {
		return diag, &failure{phase: "ci diag state", cause: "PR id is empty"}
	}
	if pr.Head == "" {
		return diag, &failure{phase: "ci diag state", cause: "PR head is empty"}
	}
	out, err := h.diagRead(ctx, "ci diag state",
		"pr", "view", pr.ID, "--repo", h.project.Repo,
		"--json", "headRefOid,statusCheckRollup")
	if err != nil {
		return diag, err
	}
	var view struct {
		HeadRefOid        string          `json:"headRefOid"`
		StatusCheckRollup []ghRollupEntry `json:"statusCheckRollup"`
	}
	if err := json.Unmarshal([]byte(out), &view); err != nil {
		return diag, &failure{phase: "ci diag state", cause: "unparsable PR state"}
	}
	if view.HeadRefOid != pr.Head {
		return diag, &failure{phase: "ci diag state",
			cause: briefNote(fmt.Sprintf("PR head is %s, expected %s", view.HeadRefOid, pr.Head))}
	}

	failed := failedRequiredChecks(view.StatusCheckRollup, h.project.RequiredCI)
	if len(failed) == 0 {
		return diag, nil
	}
	listing := h.diagRuns(ctx, pr.Head)
	if listing.note != "" {
		diag.Note = briefNote(listing.note)
	}
	byName := map[string][]ghRun{}
	for _, r := range listing.runs {
		byName[r.Name] = append(byName[r.Name], r)
	}
	undiagnosed := 0
	for i, job := range failed {
		entry, ambiguous := failedRollup(view.StatusCheckRollup, job)
		f := protocol.CIFailure{Job: briefNote(job), Cause: rollupCause(view.StatusCheckRollup, job)}
		// The rollup's own details URL is the run link the platform pinned
		// for this judged failure; kept only when exactly one entry pins it.
		if !ambiguous && entry.DetailsUrl != "" {
			f.URL = entry.DetailsUrl
		}
		log, note := "", ""
		if i >= maxDiagJobs {
			undiagnosed++
		} else {
			log, note = h.jobEvidence(ctx, job, pr.Head, entry, ambiguous, byName[job], listing.foreign[job])
		}
		if log != "" {
			f.Log = log
		}
		if note != "" {
			diag.Note = briefNote(strings.TrimSpace(diag.Note + "; " + note))
		}
		diag.Failed = append(diag.Failed, f)
	}
	if undiagnosed > 0 {
		diag.Note = briefNote(strings.TrimSpace(diag.Note +
			"; the failure evidence of " + strconv.Itoa(undiagnosed) + " further jobs is not fetched"))
	}
	return diag, nil
}

// failedRequiredChecks lists the required checks whose worst sibling
// verdict failed — the same judgment the merge gate applies.
func failedRequiredChecks(rollup []ghRollupEntry, required []string) []string {
	var failed []string
	for _, r := range required {
		worst := "ok"
		for _, c := range rollup {
			if c.checkName() != r {
				continue
			}
			switch c.verdict() {
			case "failed":
				worst = "failed"
			case "pending":
				if worst != "failed" {
					worst = "pending"
				}
			}
		}
		if worst == "failed" {
			failed = append(failed, r)
		}
	}
	sort.Strings(failed)
	return failed
}

// rollupCause keeps the specific verdict the rollup judged, redacted and
// bounded, instead of a generic completion wording.
func rollupCause(entries []ghRollupEntry, job string) string {
	for _, e := range entries {
		if e.checkName() != job || e.verdict() != "failed" {
			continue
		}
		if e.isStatus() {
			return briefNote("status state " + e.State)
		}
		return briefNote("check conclusion " + e.Conclusion)
	}
	return "completed unsuccessfully"
}

// ghRollupEntry is one raw entry of the PR state rollup: the shared
// ghCheck judgment, plus the details URL that pins which run the gate
// judged.
type ghRollupEntry struct {
	ghCheck
	DetailsUrl string `json:"detailsUrl"`
}

// isStatus reports a commit status entry: it has no check run whose
// evidence could be borrowed.
func (e ghRollupEntry) isStatus() bool { return e.State != "" }

// failedRollup returns the failed rollup entry a required job was judged
// on. Exactly one failed sibling — or several that agree on the details
// URL — pins the entry; several different URLs (or one that pins nothing
// beside one that does) leave the pin ambiguous, which is never treated
// as an absent URL.
func failedRollup(entries []ghRollupEntry, job string) (ghRollupEntry, bool) {
	pinned := ghRollupEntry{}
	found := false
	for _, e := range entries {
		if e.checkName() != job || e.verdict() != "failed" {
			continue
		}
		if !found {
			pinned, found = e, true
			continue
		}
		if e.DetailsUrl != pinned.DetailsUrl {
			return ghRollupEntry{}, true
		}
	}
	return pinned, false
}

// ghRun is one entry of the check-runs listing of an exact head SHA.
type ghRun struct {
	ID         int    `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	HeadSha    string `json:"head_sha"`
	HTMLURL    string `json:"html_url"`
	DetailsURL string `json:"details_url"`
}

// verdict reports ok / failed / pending for one listing entry, with the
// REST API's own casing folded.
func (r ghRun) verdict() string {
	if !strings.EqualFold(r.Status, "COMPLETED") {
		return "pending"
	}
	if strings.EqualFold(r.Conclusion, "SUCCESS") {
		return "ok"
	}
	return "failed"
}

// diagListing carries the failed check runs of one exact head SHA and the
// limitations met while reading them.
type diagListing struct {
	runs    []ghRun         // failed and bound to the head, sorted by id
	foreign map[string]bool // names whose runs were reported for another commit
	note    string          // bounded limitation when the listing is unreadable
}

// diagRuns lists the check runs GitHub reports for the exact head SHA and
// keeps only entries whose head_sha names the candidate and whose verdict
// failed. Best effort: an unreadable listing becomes a note.
func (h *Host) diagRuns(ctx context.Context, head string) diagListing {
	out, err := h.diagRead(ctx, "ci diag runs",
		"api", "repos/"+h.project.Repo+"/commits/"+head+"/check-runs")
	if err != nil {
		return diagListing{note: "check-run listing unreadable: " + brief(err)}
	}
	var body struct {
		CheckRuns []ghRun `json:"check_runs"`
	}
	if err := json.Unmarshal([]byte(out), &body); err != nil {
		return diagListing{note: "check-run listing unreadable: unparsable output"}
	}
	listing := diagListing{foreign: map[string]bool{}}
	for _, r := range body.CheckRuns {
		if !strings.EqualFold(r.HeadSha, head) {
			listing.foreign[r.Name] = true
			continue
		}
		if r.verdict() != "failed" {
			continue
		}
		listing.runs = append(listing.runs, r)
	}
	sort.Slice(listing.runs, func(i, j int) bool { return listing.runs[i].ID < listing.runs[j].ID })
	return listing
}

// ghActionJob is one job of an Actions run as gh reports it: no headSha —
// the run's head is reported at the top level only.
type ghActionJob struct {
	DatabaseID int    `json:"databaseId"`
	Name       string `json:"name"`
	Conclusion string `json:"conclusion"`
}

// resolveRunJob pins the one failed job of an Actions run when only the
// run is known. The run counts only when its top-level headSha names this
// candidate, and a job only when it is this candidate's: the required
// name, failed, with a real database id. Zero or several such jobs cannot
// be pinned: the limitation comes back bounded and the evidence is
// skipped instead of guessed.
func (h *Host) resolveRunJob(ctx context.Context, job, head, runID string) (string, string) {
	out, err := h.diagRead(ctx, "ci diag jobs",
		"run", "view", runID, "--repo", h.project.Repo, "--json", "jobs,headSha")
	if err != nil {
		return "", briefNote("jobs of Actions run " + runID + " unreadable: " + brief(err))
	}
	var view struct {
		HeadSha string        `json:"headSha"`
		Jobs    []ghActionJob `json:"jobs"`
	}
	if err := json.Unmarshal([]byte(out), &view); err != nil {
		return "", briefNote("jobs of Actions run " + runID + " unparsable")
	}
	if view.HeadSha == "" || !strings.EqualFold(view.HeadSha, head) {
		return "", briefNote("Actions run " + runID + " is for another commit: evidence skipped")
	}
	id, found := 0, 0
	for _, j := range view.Jobs {
		if j.Name != job || !strings.EqualFold(j.Conclusion, "failure") || j.DatabaseID == 0 {
			continue
		}
		if found == 0 || j.DatabaseID != id {
			id, found = j.DatabaseID, found+1
		}
	}
	if found == 0 {
		return "", briefNote("no failed job of " + job + " for this commit in Actions run " + runID + ": evidence skipped")
	}
	if found > 1 {
		return "", briefNote("ambiguous failed jobs in Actions run " + runID + ": evidence skipped")
	}
	return strconv.Itoa(id), ""
}

// repoActionsURL parses the Actions run and job IDs out of a details URL.
// Only a URL rooted at this repository's own Actions path is accepted.
// Run and job IDs are compared exactly, never by substring; a run URL
// without a job segment names the run only.
func repoActionsURL(repo, url string) (runID, jobID string) {
	rest, ok := strings.CutPrefix(url, "https://github.com/"+repo+"/actions/runs/")
	if !ok {
		return "", ""
	}
	if i := strings.IndexAny(rest, "?#"); i >= 0 {
		rest = rest[:i]
	}
	run := rest
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		run = rest[:i]
	}
	if !diagDigits(run) {
		return "", ""
	}
	rest = rest[len(run):]
	job, ok := strings.CutPrefix(rest, "/job/")
	if !ok {
		return run, ""
	}
	if i := strings.IndexByte(job, '/'); i >= 0 {
		job = job[:i]
	}
	if !diagDigits(job) {
		return run, ""
	}
	return run, job
}

// diagDigits reports a non-empty ASCII digit run.
func diagDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// jobEvidence fetches the bounded root-cause tail of one failed job.
// Before any log or annotations command runs, the evidence must be the
// unique failed check run the listing confirms for this exact head: same
// name, same run, exact job, real id. A commit status never borrows a
// check run's evidence; a check run the listing cannot uniquely confirm —
// mismatched, foreign, green, ambiguous or missing — fetches nothing; and
// every limitation comes back as a bounded note carrying the literal
// "log unavailable" when no log could be read.
func (h *Host) jobEvidence(ctx context.Context, job, head string, entry ghRollupEntry, urlAmbiguous bool, runs []ghRun, foreign bool) (string, string) {
	if entry.isStatus() {
		return "", ""
	}
	urlRun, urlJob := repoActionsURL(h.project.Repo, entry.DetailsUrl)
	if entry.DetailsUrl != "" && urlRun == "" {
		// A URL that carries an Actions run path — even another
		// repository's — is never evidence: it must not be re-interpreted
		// as an external CI pin, and a non-https URL pins nothing either.
		if !externalCIDetailsURL(entry.DetailsUrl) {
			return "", briefNote("log unavailable: the rollup pins " + job + " outside this repository's Actions path: evidence skipped")
		}
		if urlAmbiguous {
			return "", briefNote("log unavailable: the rollup pins several different failed runs for " + job + ": evidence skipped")
		}
		run, matches := matchExternalRun(runs, entry.DetailsUrl)
		if matches != 1 {
			return "", briefNote("log unavailable: no unique failed check run of " + job + " with the judged details URL on this commit: evidence skipped")
		}
		// The external pin never reaches a log or a run view: only the
		// matched check run's own annotations are evidence.
		return h.checkRunAnnotations(ctx, run.ID)
	}
	if urlAmbiguous {
		return "", briefNote("log unavailable: the rollup pins several different failed runs for " + job + ": evidence skipped")
	}
	run, matches := h.matchRun(runs, urlRun, urlJob)
	if matches != 1 {
		if matches > 1 {
			return "", briefNote("ambiguous failed check runs for " + job + ": evidence skipped")
		}
		if urlRun == "" && foreign {
			return "", briefNote("log unavailable: the failed check run of " + job + " belongs to another commit: evidence skipped")
		}
		if urlRun == "" {
			return "", briefNote("log unavailable: no failed check run of " + job + " on this commit: evidence skipped")
		}
		return "", briefNote("log unavailable: no failed check run of " + job + " matching the judged run " + urlRun + " on this commit: evidence skipped")
	}
	runID, jobID := urlRun, urlJob
	if urlRun == "" {
		runID, jobID = repoActionsURL(h.project.Repo, run.HTMLURL)
	}
	note := ""
	if runID != "" && jobID == "" {
		// The listing's own html_url of the matched run may already carry
		// the exact job id; it is preferred so the run's jobs are never
		// re-listed and a same-named rerun cannot hijack the evidence.
		if _, listedJob := repoActionsURL(h.project.Repo, run.HTMLURL); listedJob != "" {
			jobID = listedJob
		}
	}
	if runID != "" && jobID == "" {
		// A run-only pin resolves to the run's single failed job of this
		// name; the whole run's log is never fetched.
		jobID, note = h.resolveRunJob(ctx, job, head, runID)
		if jobID == "" {
			return "", note
		}
	}
	if runID != "" && jobID != "" {
		log, err := h.diagLog(ctx, "ci diag log",
			"run", "view", runID, "--repo", h.project.Repo, "--job", jobID, "--log-failed")
		if log != "" {
			if err != nil {
				return log, briefNote("failure log truncated: " + brief(err))
			}
			return log, ""
		}
		if err != nil {
			note = "failure log unreadable: " + brief(err)
		}
	}
	if note != "" {
		note += "; "
	}
	annotations, annNote := h.checkRunAnnotations(ctx, run.ID)
	return annotations, note + annNote
}

// externalCIDetailsURL reports a rollup details URL that names a plain
// external CI: an https URL that is not any repository's Actions run
// path. Cross-repo Actions paths and non-https URLs never qualify.
func externalCIDetailsURL(url string) bool {
	return strings.HasPrefix(url, "https://") && !strings.Contains(url, "/actions/runs/")
}

// matchExternalRun picks the listing's failed check runs whose REST
// details_url is exactly the judged external URL, with a real id. Only
// exactly one such run may back the evidence.
func matchExternalRun(runs []ghRun, detailsURL string) (ghRun, int) {
	match, matches := ghRun{}, 0
	for _, r := range runs {
		if r.ID == 0 || r.DetailsURL != detailsURL {
			continue
		}
		match, matches = r, matches+1
	}
	return match, matches
}

// checkRunAnnotations reads one check run's annotations and returns the
// joined messages as the bounded evidence tail.
func (h *Host) checkRunAnnotations(ctx context.Context, id int) (string, string) {
	out, err := h.diagRead(ctx, "ci diag annotations",
		"api", "repos/"+h.project.Repo+"/check-runs/"+strconv.Itoa(id)+"/annotations")
	if err != nil {
		return "", "annotations unreadable: " + brief(err)
	}
	var annotations []struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(out), &annotations); err != nil {
		return "", ""
	}
	lines := make([]string, 0, len(annotations))
	for _, a := range annotations {
		if a.Message != "" {
			lines = append(lines, a.Message)
		}
	}
	if len(lines) == 0 {
		return "", ""
	}
	return tailBounded(strings.Join(lines, "\n")), ""
}

// matchRun picks the listing's failed check runs that may back the
// evidence: pinned to the exact run and job when the rollup pins one,
// otherwise just the same name on this head. It returns how many ran
// match: only exactly one may, with a real id.
func (h *Host) matchRun(runs []ghRun, urlRun, urlJob string) (ghRun, int) {
	match, matches := ghRun{}, 0
	for _, r := range runs {
		if r.ID == 0 {
			continue
		}
		if urlRun != "" {
			rID, jID := repoActionsURL(h.project.Repo, r.HTMLURL)
			if rID != urlRun || (urlJob != "" && jID != urlJob) {
				continue
			}
		}
		match, matches = r, matches+1
	}
	return match, matches
}

// brief bounds one error's cause into a single redacted line for notes.
func brief(err error) string {
	c := diagRedact(lastMeaningful(errString(err)))
	if c == "" {
		c = "command failed"
	}
	if r := []rune(c); len(r) > maxCauseChars {
		c = string(r[:maxCauseChars]) + "…"
	}
	return c
}

// briefNote bounds one note line: notes are diagnostics, never free text.
func briefNote(s string) string {
	s = diagRedact(strings.Join(strings.Fields(s), " "))
	if r := []rune(s); len(r) > maxDiagNoteChars {
		return string(r[:maxDiagNoteChars]) + "…"
	}
	return s
}
