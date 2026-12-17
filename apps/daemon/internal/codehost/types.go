// Package codehost holds provider-neutral projections shared by code-host
// adapters (currently GitHub) and their daemon consumers.
package codehost

import "time"

// CreatedIssue contains the issue fields confirmed by the code host after creation.
type CreatedIssue struct {
	Number int
	URL    string
	Title  string
	Labels []string
}

// IntakeIssue is the bounded view needed to detect and confirm reuse.
type IntakeIssue struct {
	Number int
	Title  string
	URL    string
	Body   string
	State  string
	Labels []string
}

// Comment is a single issue/PR comment as seen through the code host.
type Comment struct {
	ID        int64
	Author    string
	Body      string
	CreatedAt time.Time
}

// ChangeReviewRequest is one review publication request for a change (PR).
type ChangeReviewRequest struct {
	Head, Event, Body, Marker string
	Findings                  []ChangeReviewFinding
}

// ChangeReviewFinding is one finding inside a change review.
type ChangeReviewFinding struct {
	Path string
	Line int
	Body string
}

// ChangeReviewResult is the outcome of a change review publication.
type ChangeReviewResult struct {
	ID   int64
	Note error
}
