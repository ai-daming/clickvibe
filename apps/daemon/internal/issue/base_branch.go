package issue

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	baseBranchBlankDiag     = "Base Branch metadata is blank"
	baseBranchDuplicateDiag = "Base Branch metadata is declared more than once"
	baseBranchMalformedDiag = "Base Branch metadata must use a colon and a single branch name"
)

var (
	baseBranchLabel = regexp.MustCompile(`(?i)^base[ \t]+branch\b`)
	fenceMarker     = regexp.MustCompile("^(?:`{3,}|~{3,})")
)

// ParseBaseBranch reads one standalone Base Branch metadata line. An empty
// pair means omission. Blank, duplicate or malformed declarations return a
// fixed diagnostic safe to show without including Issue content. Execution
// checks Git ref syntax and branch existence.
func ParseBaseBranch(body string) (branch, diagnostic string) {
	var fence string
	var inComment, malformed bool
	declarations := 0

	for raw := range strings.SplitSeq(body, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		if inComment {
			_, rest, closed := strings.Cut(line, "-->")
			if !closed {
				continue
			}
			line, inComment = rest, false
		}

		content := strings.TrimLeft(line, " ")
		if len(line)-len(content) >= 4 || strings.HasPrefix(content, "\t") {
			continue
		}
		marker := fenceMarker.FindString(content)
		if fence != "" {
			if strings.HasPrefix(marker, fence) && strings.TrimSpace(content[len(marker):]) == "" {
				fence = ""
			}
			continue
		}
		if marker != "" {
			fence = marker
			continue
		}

		content, inComment = withoutHTMLComments(content)
		content = strings.TrimSpace(content)
		label := baseBranchLabel.FindString(content)
		if label == "" {
			continue
		}

		declarations++
		value, hasColon := strings.CutPrefix(strings.TrimLeft(content[len(label):], " \t"), ":")
		value = strings.TrimSpace(value)
		if !hasColon || !utf8.ValidString(value) || strings.ContainsFunc(value, invalidMetadataRune) {
			malformed = true
			continue
		}
		branch = value
	}

	switch {
	case malformed:
		return "", baseBranchMalformedDiag
	case declarations > 1:
		return "", baseBranchDuplicateDiag
	case declarations == 1 && branch == "":
		return "", baseBranchBlankDiag
	default:
		return branch, ""
	}
}

func invalidMetadataRune(value rune) bool {
	return unicode.IsSpace(value) || unicode.IsControl(value)
}

func withoutHTMLComments(line string) (string, bool) {
	var plain strings.Builder
	for {
		before, comment, found := strings.Cut(line, "<!--")
		if !found {
			if plain.Len() == 0 {
				return line, false
			}
			plain.WriteString(line)
			return plain.String(), false
		}
		plain.WriteString(before)
		plain.WriteByte(' ')
		_, rest, closed := strings.Cut(comment, "-->")
		if !closed {
			return plain.String(), true
		}
		line = rest
	}
}
