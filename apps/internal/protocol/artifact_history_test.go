package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestJobArchivedArtifactsOptional(t *testing.T) {
	var old Job
	if err := json.Unmarshal([]byte(`{"claim":"old"}`), &old); err != nil || old.ArchivedArtifacts != nil {
		t.Fatalf("old job: %+v, %v", old.ArchivedArtifacts, err)
	}
	data, err := json.Marshal(old)
	if err != nil || strings.Contains(string(data), "archived_artifacts") {
		t.Fatalf("empty archive recovery was sent: %s, %v", data, err)
	}

	job := Job{Claim: "new", ArchivedArtifacts: &ArchivedArtifactRecovery{Recent: []ArchivedArtifact{
		{Ref: ArchiveEventID("old", "report"), Member: "author", Path: "delivery/report", LatestHandback: true},
	}}}
	data, err = json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	var oldRunner struct{ Claim string }
	var newRunner Job
	if err := json.Unmarshal(data, &oldRunner); err != nil || oldRunner.Claim != job.Claim {
		t.Fatalf("legacy decode: %+v, %v", oldRunner, err)
	}
	if err := json.Unmarshal(data, &newRunner); err != nil || newRunner.ArchivedArtifacts == nil ||
		len(newRunner.ArchivedArtifacts.Recent) != 1 || newRunner.ArchivedArtifacts.Recent[0] != job.ArchivedArtifacts.Recent[0] {
		t.Fatalf("archive recovery round trip: %+v, %v", newRunner.ArchivedArtifacts, err)
	}
}

func TestArtifactPath(t *testing.T) {
	for _, path := range []string{"", ".", "../file", "a/../file", "/tmp/file", `C:\tmp\file`, "C:/tmp/file", "a//b", "line\nbreak"} {
		if ArtifactPath(path) {
			t.Errorf("accepted unsafe path %q", path)
		}
	}
	if !ArtifactPath("delivery/验收.md") {
		t.Fatal("rejected a valid archive path")
	}
}
