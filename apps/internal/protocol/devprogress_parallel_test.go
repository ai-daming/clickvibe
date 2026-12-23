package protocol

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func progressTestOID(d string) string { return strings.Repeat(d, 40) }

func parallelProgressFixture() ProgressCommitMeta {
	return ProgressCommitMeta{
		Start:  progressTestOID("1"),
		Base:   progressTestOID("1"),
		Digest: Digest(Issue{ID: "801"}),
		Workers: []ProgressWorker{
			{Session: RunSession("first"), Member: "one", Delegation: 1, Start: progressTestOID("1"), Head: progressTestOID("2")},
			{Session: RunSession("first"), Member: "two", Delegation: 1, Start: progressTestOID("1"), Head: progressTestOID("3"), HandedBack: true},
			{Session: RunSession("second"), Member: "two", Delegation: 1, Start: progressTestOID("1"), Head: progressTestOID("3"), HandedBack: true},
		},
	}
}

func TestParallelProgressClaimWire(t *testing.T) {
	ref, err := ProgressRef("801")
	if err != nil {
		t.Fatal(err)
	}
	m := parallelProgressFixture()
	progress := &JobProgress{Ref: ref, Version: progressTestOID("4"), Start: m.Start, Base: m.Base, Digest: m.Digest}
	legacy := &JobProgress{
		Ref: ref, Version: progress.Version, Candidate: progressTestOID("2"),
		Base: m.Base, Digest: m.Digest, Sources: []string{progressTestOID("2")},
	}
	for _, tc := range []struct {
		name     string
		job      Job
		format   bool
		progress bool
	}{
		{"legacy", Job{}, false, false},
		{"supported without progress", Job{ProgressFormat: ProgressFormatV2}, true, false},
		{"supported with progress", Job{ProgressFormat: ProgressFormatV2, Progress: progress}, true, true},
		{"legacy with v1 progress", Job{Progress: legacy}, false, true},
		{"supported with v1 progress", Job{ProgressFormat: ProgressFormatV2, Progress: legacy}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.job)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil {
				t.Fatal(err)
			}
			if (string(fields["progress_format"]) == `"v2"`) != tc.format || (fields["progress"] != nil) != tc.progress {
				t.Fatalf("unexpected progress fields in %s", raw)
			}
			var got Job
			if err := json.Unmarshal(raw, &got); err != nil || got.ProgressFormat != tc.job.ProgressFormat || !reflect.DeepEqual(got.Progress, tc.job.Progress) {
				t.Fatalf("claim round trip: %+v, %v", got, err)
			}
			if got.Progress != nil {
				if err := got.Progress.Valid(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestParallelProgressRejectsInvalidSummary(t *testing.T) {
	ref, err := ProgressRef("801")
	if err != nil {
		t.Fatal(err)
	}
	m := parallelProgressFixture()
	valid := JobProgress{Ref: ref, Start: m.Start, Base: m.Base, Digest: m.Digest, Version: progressTestOID("4"), Expect: progressTestOID("5")}
	if err := valid.Valid(); err != nil {
		t.Fatalf("valid v2 upload: %v", err)
	}
	for name, mutate := range map[string]func(*JobProgress){
		"invalid ref":            func(j *JobProgress) { j.Ref += "/topic" },
		"zero version":           func(j *JobProgress) { j.Version = progressTestOID("0") },
		"invalid expected value": func(j *JobProgress) { j.Expect = "main" },
		"invalid issue version":  func(j *JobProgress) { j.Digest = "edited" },
		"candidate is baseline":  func(j *JobProgress) { j.Candidate = j.Base },
		"missing base":           func(j *JobProgress) { j.Base = "" },
		"mixed sources":          func(j *JobProgress) { j.Sources = []string{m.Start} },
	} {
		t.Run(name, func(t *testing.T) {
			j := valid
			mutate(&j)
			if err := j.Valid(); err == nil {
				t.Fatal("invalid v2 summary accepted")
			}
		})
	}
}

func TestParallelProgressRoundTripAndParents(t *testing.T) {
	m := parallelProgressFixture()
	assertMessage := func(wantParents ...string) string {
		t.Helper()
		msg := ProgressCommitMessage(m)
		got, ok := ParseProgressCommitMessage(msg)
		if !ok || !reflect.DeepEqual(got, m) {
			t.Fatalf("parse progress = %+v, %t\n%s", got, ok, msg)
		}
		if parents := got.Parents(); !slices.Equal(parents, wantParents) {
			t.Fatalf("parents = %v, want %v", parents, wantParents)
		}
		return msg
	}
	original := assertMessage(m.Start, m.Workers[0].Head, m.Workers[1].Head)
	m.Workers[0].HandedBack = true
	if original == assertMessage(m.Start, m.Workers[0].Head, m.Workers[1].Head) {
		t.Fatal("handback alone must change the commit message")
	}
	m.Candidate = progressTestOID("5")
	m.Workers[0].AdoptedBy = m.Candidate
	assertMessage(m.Candidate, m.Workers[1].Head)
	m.Candidate = m.Workers[1].Head
	m.Workers = m.Workers[1:]
	assertMessage(m.Candidate) // the resume head and two sources can share one OID
	m.Candidate = ""
	m.Workers = nil
	assertMessage(m.Start)
}

func TestParallelProgressRejectsInvalidMetadata(t *testing.T) {
	for name, mutate := range map[string]func(*ProgressCommitMeta){
		"missing start":              func(m *ProgressCommitMeta) { m.Start = "" },
		"legacy sources":             func(m *ProgressCommitMeta) { m.Sources = []string{m.Start} },
		"duplicate source":           func(m *ProgressCommitMeta) { m.Workers = append(m.Workers, m.Workers[0]) },
		"invalid session":            func(m *ProgressCommitMeta) { m.Workers[0].Session = "claim credential" },
		"new header in member":       func(m *ProgressCommitMeta) { m.Workers[0].Member = "one\nClickVibe-Progress-Base: " + m.Base },
		"missing delegation":         func(m *ProgressCommitMeta) { m.Workers[0].Delegation = 0 },
		"invalid worker start":       func(m *ProgressCommitMeta) { m.Workers[0].Start = "HEAD" },
		"invalid worker head":        func(m *ProgressCommitMeta) { m.Workers[0].Head = progressTestOID("0") },
		"adoption without candidate": func(m *ProgressCommitMeta) { m.Workers[1].AdoptedBy = m.Workers[1].Head },
		"adoption before handback": func(m *ProgressCommitMeta) {
			m.Candidate = m.Workers[0].Head
			m.Workers[0].AdoptedBy = m.Candidate
		},
		"too many workers": func(m *ProgressCommitMeta) {
			worker := m.Workers[0]
			m.Workers = nil
			for i := 1; i <= ProgressMaxSources+1; i++ {
				worker.Delegation = i
				m.Workers = append(m.Workers, worker)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := parallelProgressFixture()
			mutate(&m)
			if err := ProgressCommitMetaValid(m); err == nil {
				t.Fatal("invalid metadata accepted")
			}
			if _, ok := ParseProgressCommitMessage(ProgressCommitMessage(m)); ok {
				t.Fatal("invalid metadata rendered as valid progress")
			}
		})
	}
}

func TestParallelProgressStrictMessage(t *testing.T) {
	msg := ProgressCommitMessage(parallelProgressFixture())
	for name, bad := range map[string]string{
		"unknown version":              strings.Replace(msg, " v2\n", " v3\n", 1),
		"v2 fields in v1":              strings.Replace(msg, " v2\n", " v1\n", 1),
		"missing start":                strings.Replace(msg, "ClickVibe-Progress-Start: "+progressTestOID("1")+"\n", "", 1),
		"duplicate start":              msg + "ClickVibe-Progress-Start: " + progressTestOID("1") + "\n",
		"empty candidate":              msg + "ClickVibe-Progress-Candidate: \n",
		"unknown trailer":              msg + "ClickVibe-Progress-Unknown: x\n",
		"unknown handback state":       strings.Replace(msg, " false\n", " maybe\n", 1),
		"extra worker field":           strings.Replace(msg, " false\n", " false extra extra\n", 1),
		"malformed metadata separator": strings.Replace(msg, "\n\n", "\n", 1),
		"blank line inside trailers":   strings.Replace(msg, "\nClickVibe-Progress-Worker:", "\n\nClickVibe-Progress-Worker:", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if bad == msg {
				t.Fatal("test did not modify the message")
			}
			if _, ok := ParseProgressCommitMessage(bad); ok {
				t.Fatalf("invalid progress message parsed:\n%s", bad)
			}
		})
	}
}
