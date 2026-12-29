package server

import (
	"context"
	"errors"
	"slices"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	archivePreviewLimit = 6
	archivePageLimit    = 10
)

func sharedArtifact(e p.Event) bool {
	return e.Kind == "artifact" && e.Agent != "" &&
		(e.Role == "worker" || e.Role == "lead" || e.Role == "reviewer") &&
		p.ArtifactDigest(e.ID) && p.ArtifactDigest(e.To) && p.ArtifactPath(e.Text)
}

// The reference and the legacy digest read both require a shared publication
// in the issue held by this claim. An uploaded blob alone grants no read.
func (s *Server) findSharedArtifact(ctx context.Context, j p.Job, ref, digest string) (p.Event, error) {
	events, err := s.logsQuery(ctx, p.LogQuery{Project: j.Project.Name, Issue: j.Issue.ID, Limit: 1}, func(e p.Event) bool {
		return e.Project == j.Project.Name && e.Issue == j.Issue.ID && sharedArtifact(e) &&
			(ref == "" || e.ID == ref) && (digest == "" || e.To == digest)
	})
	if err != nil || len(events) == 0 {
		return p.Event{}, err
	}
	return events[0], nil
}

type artifactName struct {
	member, session, path string
}

type artifactPublication struct {
	p.ArchivedArtifact
	name artifactName
}

type artifactVersion struct {
	path, digest string
}

func (s *Server) issueArtifacts(ctx context.Context, j p.Job, reviews []p.Review) ([]artifactPublication, error) {
	events, err := s.logsQuery(ctx, p.LogQuery{Project: j.Project.Name, Issue: j.Issue.ID}, func(e p.Event) bool {
		if e.Project != j.Project.Name || e.Issue != j.Issue.ID {
			return false
		}
		return (workerDone(e) && workerEventSource(e, e.Agent).Valid()) ||
			workerAssign(e) || workerStop(e) || sharedArtifact(e)
	})
	if err != nil {
		return nil, err
	}
	return projectIssueArtifacts(events, reviews), nil
}

func projectIssueArtifacts(events []p.Event, reviews []p.Review) []artifactPublication {
	// Follow only recorded continuation links across member instances.
	// Unlinked claims can have independent members with the same name.
	type memberInstance struct{ session, member string }
	origins := make(map[p.WorkerSource]memberInstance)
	withdrawn := make(map[p.WorkerSource]bool)
	for _, e := range events {
		target := workerEventSource(e, e.To)
		switch e.Kind {
		case "assign":
			if e.WorkerSource != nil {
				origin := origins[*e.WorkerSource]
				if origin.session == "" {
					origin = memberInstance{e.WorkerSource.Session, e.WorkerSource.Member}
				}
				origins[target] = origin
			}
		case "stop":
			withdrawn[target] = true
			if e.WorkerSource != nil {
				withdrawn[*e.WorkerSource] = true
			}
		}
	}

	var files []artifactPublication
	nextHandback := make(map[p.WorkerSource]string)
	type returnedFile struct{ done, path string }
	returned := make(map[returnedFile]bool)
	latest := make(map[artifactName]bool)
	versions := make(map[artifactVersion][]int)
	// Walk newest first. Only the last publication of a path before a
	// handback in that round can be associated with that handback.
	for _, e := range slices.Backward(events) {
		source := workerEventSource(e, e.Agent)
		switch e.Kind {
		case "done":
			nextHandback[source] = e.ID
		case "artifact":
			file := p.ArchivedArtifact{Ref: e.ID, Member: p.Diagnostic(e.Agent), Path: p.Diagnostic(e.Text),
				Session: e.Session, Delegation: e.Delegation, Status: e.ArtifactStatus, Withdrawn: withdrawn[source]}
			origin, ok := origins[source]
			if !ok {
				origin = memberInstance{e.Session, e.Agent}
			}
			name := artifactName{origin.member, origin.session, e.Text}
			handback := returnedFile{nextHandback[source], e.Text}
			if handback.done != "" && !returned[handback] {
				returned[handback] = true
				file.HandedBack = true
				file.LatestHandback = !latest[name]
				latest[name] = true
			}
			v := artifactVersion{e.Text, e.To}
			versions[v] = append(versions[v], len(files))
			files = append(files, artifactPublication{ArchivedArtifact: file, name: name})
		}
	}

	// Historical reviews bind exact path and bytes. Where those facts
	// identify several publications, the old review doesn't select a source.
	for _, r := range slices.Backward(reviews) {
		matches := versions[artifactVersion{r.Object, r.ObjectDigest}]
		if len(matches) != 1 || r.Round <= 0 {
			continue
		}
		file := &files[matches[0]]
		switch r.Decision {
		case p.DecisionInvite:
			if file.ReviewInvite == 0 {
				file.ReviewInvite = r.Round
			}
		case "approve", "changes", "wait":
			if file.ReviewRound == 0 {
				file.ReviewRound = r.Round
				file.ReviewDecision = r.Decision
			}
		}
	}
	return files
}

func (s *Server) offerArchivedArtifacts(ctx context.Context, j *p.Job) {
	files, err := s.issueArtifacts(ctx, *j, j.Rounds)
	if err != nil {
		j.ArchivedArtifacts = &p.ArchivedArtifactRecovery{Error: "The issue artifact history could not be read. Retry discovery through cv_team."}
		s.issueArchNote("artifact discovery", err)
		return
	}
	if len(files) == 0 {
		return
	}
	recent := make([]p.ArchivedArtifact, 0, min(len(files), archivePreviewLimit))
	// Reserve room for the latest reviewed file and any newer handback of
	// that path before a large batch of supporting files fills the preview.
	for _, reviewed := range files {
		if reviewed.ReviewRound == 0 {
			continue
		}
		for _, newer := range files {
			if newer.Ref == reviewed.Ref {
				break
			}
			if newer.LatestHandback && newer.name == reviewed.name {
				recent = append(recent, newer.ArchivedArtifact)
				break
			}
		}
		recent = append(recent, reviewed.ArchivedArtifact)
		break
	}
	shown := make(map[p.WorkerSource]bool)
	for _, f := range recent {
		shown[artifactSource(f)] = true
	}
	for _, f := range files {
		if len(recent) == archivePreviewLimit {
			break
		}
		source := artifactSource(f.ArchivedArtifact)
		if !shown[source] {
			recent = append(recent, f.ArchivedArtifact)
			shown[source] = true
		}
	}
	j.ArchivedArtifacts = &p.ArchivedArtifactRecovery{Recent: recent}
}

func artifactSource(f p.ArchivedArtifact) p.WorkerSource {
	return p.WorkerSource{Session: f.Session, Member: f.Member, Delegation: f.Delegation}
}

func (s *Server) listIssueArtifacts(ctx context.Context, claim string, q p.ArchivedArtifactQuery) (p.ArchivedArtifactPage, error) {
	page := p.ArchivedArtifactPage{}
	j, err := s.current(claim, false)
	if err != nil {
		return page, err
	}
	if (q.Path != "" && !p.ArtifactPath(q.Path)) || (q.Before != "" && !p.ArtifactDigest(q.Before)) ||
		(q.Delegation != nil && *q.Delegation < 0) {
		return page, errors.New("invalid archive path, delegation or page cursor")
	}
	d, err := readDecision(ctx, j.Project, j.Issue.ID)
	if err != nil {
		return page, errors.New("could not read issue review history")
	}
	files, err := s.issueArtifacts(ctx, j, d.Rounds)
	if err != nil {
		return page, errors.New("could not read issue artifact history")
	}
	before := q.Before
	for _, f := range files {
		if (q.Member != "" && q.Member != f.Member) || (q.Path != "" && q.Path != f.name.path && q.Path != f.Path) ||
			(q.Session != "" && q.Session != f.Session) || (q.Delegation != nil && *q.Delegation != f.Delegation) {
			continue
		}
		if before != "" {
			if f.Ref == before {
				before = ""
			}
			continue
		}
		if len(page.Artifacts) == archivePageLimit {
			page.NextBefore = page.Artifacts[archivePageLimit-1].Ref
			break
		}
		page.Artifacts = append(page.Artifacts, f.ArchivedArtifact)
	}
	if before != "" {
		return p.ArchivedArtifactPage{}, errors.New("archive page cursor is unavailable for this query")
	}
	_, err = s.current(claim, false)
	return page, err
}
