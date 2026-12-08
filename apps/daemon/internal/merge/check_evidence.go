package merge

import "sort"

// SuccessfulJobs reports names that have a completed successful check run and
// no conflicting check run in this PR snapshot.
func (pr PullRequest) SuccessfulJobs() []string {
	jobs := make(map[string]bool)
	for _, check := range pr.Checks {
		if check.Name == "" {
			continue
		}
		ok, seen := jobs[check.Name]
		jobs[check.Name] = (!seen || ok) && check.Conclusion == "SUCCESS" &&
			(check.Status == "" || check.Status == "COMPLETED")
	}
	var names []string
	for name, ok := range jobs {
		if ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}
