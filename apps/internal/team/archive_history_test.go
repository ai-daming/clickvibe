package team

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type legacyArchiveSink struct{ memSink }

func (*legacyArchiveSink) ListArchivedArtifacts(context.Context, protocol.ArchivedArtifactQuery) (protocol.ArchivedArtifactPage, error) {
	return protocol.ArchivedArtifactPage{}, errors.New("the Server does not support archived artifact discovery")
}

func (*legacyArchiveSink) FetchArchivedArtifact(context.Context, string, io.Writer) error {
	return errors.New("shared archive reference not found in this claim")
}

func TestTeamArchiveQueryKeepsLegacyLocalReads(t *testing.T) {
	tm, _, sess := newQuerySession(t)
	tm.sink = &legacyArchiveSink{}
	path := filepath.Join(mustMkdir(t, filepath.Join(tm.dir, "artifacts", "dev")), "report")
	if err := os.WriteFile(path, []byte("local working copy"), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := sess.invoke("cv_team", []byte(`{"member":"dev","artifact":"report"}`))
	if err != nil || !strings.Contains(out, "local working copy") {
		t.Fatalf("legacy local read: %q, %v", out, err)
	}
	if _, err := sess.invoke("cv_team", []byte(`{"archive":true,"member":"historical-dev"}`)); err == nil || !strings.Contains(err.Error(), "does not support") {
		t.Fatalf("legacy discovery result: %v", err)
	}
	ref := protocol.ArchiveEventID("old", "report")
	args := `{"ref":"` + ref + `","artifact":"report","member":"dev"}`
	if out, err := sess.invoke("cv_team", []byte(args)); err == nil || out != "" {
		t.Fatalf("reference request fell back to a local file: %q, %v", out, err)
	}
	if out, err := sess.invoke("cv_team", []byte(`{"ref":"`+ref+`"}`)); err == nil || out != "" {
		t.Fatalf("missing referenced file returned content: %q, %v", out, err)
	}
}
