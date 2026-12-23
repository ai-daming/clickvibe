package protocol

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	// Runners that can fetch, validate and consume v2 progress send
	// ProgressCapabilityHeader on claim polls for ordinary work. The value
	// must be ProgressFormatV2. An older Server ignores it and leaves
	// Job.ProgressFormat empty. A supporting Server checks capability before
	// assigning a lease that has v2 progress to recover.
	ProgressCapabilityHeader = "X-ClickVibe-Progress"
	ProgressFormatV2         = "v2"
)

// ProgressWorker describes one Worker delegation, identified by the
// original (Session, Member, Delegation), even when saved by a later Team.
// Session is the RunSession marker. Start and Head are actual code commits.
// HandedBack records that the Worker formally handed back this exact Head.
// AdoptedBy names the real integrated commit that incorporated this Head.
// A handed-back Head remains pending until adopted.
//
// The Git/lease layer verifies that a new source belongs to the active run
// and delegation, or preserves the confirmed origin and commits from an older
// run. It verifies Worker Start is an ancestor of or equal to Head. Adoption
// additionally requires Head to be contained by AdoptedBy and AdoptedBy by
// Candidate. A later snapshot carries forward still-pending sources even when
// the new Team produced no changes. Formal delivery only consumes sources
// whose work is covered by the formal head.
type ProgressWorker struct {
	Session    string `json:"session"`
	Member     string `json:"member"`
	Delegation int    `json:"delegation"`
	Start      string `json:"start"`
	Head       string `json:"head"`
	HandedBack bool   `json:"handed_back"`
	AdoptedBy  string `json:"adopted_by,omitempty"`
}

// ResumeHead is the code commit the next Team starts at. For v1 this is
// always Candidate.
func (m ProgressCommitMeta) ResumeHead() string {
	if m.Candidate != "" {
		return m.Candidate
	}
	return m.Start
}

// Parents returns the ordered direct Git parents for validated metadata.
// The resume head comes first, followed by pending Worker heads in metadata
// order with each OID included once. An adopted head is reachable through
// Candidate. The Git layer verifies that these are code commits and compares
// this list with the actual commit's parents.
func (m ProgressCommitMeta) Parents() []string {
	head := m.ResumeHead()
	parents := []string{head}
	seen := map[string]bool{head: true}
	for _, worker := range m.Workers {
		if worker.AdoptedBy == "" && !seen[worker.Head] {
			parents = append(parents, worker.Head)
			seen[worker.Head] = true
		}
	}
	return parents
}

func (m ProgressCommitMeta) parallelValid() error {
	for _, revision := range []struct {
		name string
		oid  string
	}{{"start", m.Start}, {"base", m.Base}} {
		if !progressOID(revision.oid) {
			return fmt.Errorf("progress commit: invalid %s revision", revision.name)
		}
	}
	if m.Candidate != "" && (!progressOID(m.Candidate) || m.Candidate == m.Base) {
		return errors.New("progress commit: invalid integrated candidate")
	}
	if m.Target != "" && !progressOID(m.Target) {
		return errors.New("progress commit: invalid target revision")
	}
	if !progressHex(m.Digest, 64) {
		return errors.New("progress commit: invalid issue digest")
	}
	if len(m.Sources) != 0 {
		return errors.New("progress commit: v2 cannot carry v1 sources")
	}
	if len(m.Workers) > ProgressMaxSources {
		return fmt.Errorf("progress commit: more than %d Worker sources", ProgressMaxSources)
	}
	type source struct {
		session, member string
		delegation      int
	}
	seen := make(map[source]bool, len(m.Workers))
	for i, worker := range m.Workers {
		if !progressHex(worker.Session, 32) || !ValidID(worker.Member) || worker.Delegation <= 0 {
			return fmt.Errorf("progress commit: invalid Worker %d source", i)
		}
		key := source{worker.Session, worker.Member, worker.Delegation}
		if seen[key] {
			return fmt.Errorf("progress commit: duplicate Worker %d source", i)
		}
		seen[key] = true
		if !progressOID(worker.Start) || !progressOID(worker.Head) {
			return fmt.Errorf("progress commit: invalid Worker %d revisions", i)
		}
		if worker.AdoptedBy != "" && (!worker.HandedBack || m.Candidate == "" || !progressOID(worker.AdoptedBy)) {
			return fmt.Errorf("progress commit: invalid Worker %d adoption", i)
		}
	}
	return nil
}

func progressOID(oid string) bool {
	if !progressHex(oid, 40) && !progressHex(oid, 64) {
		return false
	}
	return strings.TrimLeft(oid, "0") != ""
}

func progressHex(s string, size int) bool {
	if len(s) != size {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func parallelProgressMessage(m ProgressCommitMeta) string {
	if m.parallelValid() != nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s\n\n", ProgressMessageType, ProgressFormatV2)
	fmt.Fprintf(&b, "ClickVibe-Progress-Start: %s\n", m.Start)
	if m.Candidate != "" {
		fmt.Fprintf(&b, "ClickVibe-Progress-Candidate: %s\n", m.Candidate)
	}
	fmt.Fprintf(&b, "ClickVibe-Progress-Base: %s\n", m.Base)
	if m.Target != "" {
		fmt.Fprintf(&b, "ClickVibe-Progress-Target: %s\n", m.Target)
	}
	fmt.Fprintf(&b, "ClickVibe-Progress-Digest: %s\n", m.Digest)
	for _, worker := range m.Workers {
		fmt.Fprintf(&b, "ClickVibe-Progress-Worker: %s %s %d %s %s %t",
			worker.Session, worker.Member, worker.Delegation, worker.Start, worker.Head, worker.HandedBack)
		if worker.AdoptedBy != "" {
			fmt.Fprintf(&b, " %s", worker.AdoptedBy)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func parseProgressWorker(value string) (ProgressWorker, bool) {
	fields := strings.SplitN(value, " ", 8)
	if len(fields) != 6 && len(fields) != 7 {
		return ProgressWorker{}, false
	}
	delegation, err := strconv.Atoi(fields[2])
	if err != nil || strconv.Itoa(delegation) != fields[2] || fields[5] != "true" && fields[5] != "false" {
		return ProgressWorker{}, false
	}
	worker := ProgressWorker{
		Session: fields[0], Member: fields[1], Delegation: delegation,
		Start: fields[3], Head: fields[4], HandedBack: fields[5] == "true",
	}
	if len(fields) == 7 {
		if fields[6] == "" {
			return ProgressWorker{}, false
		}
		worker.AdoptedBy = fields[6]
	}
	return worker, true
}
