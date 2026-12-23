package usage

// The merge boundary: how per-request facts from replay, incremental
// rescan and dual observation channels collapse into one set without
// double counting (#645: 累计与增量、输入含缓存、重放及双来源均不重复).

// Merge folds incoming facts into existing, dropping duplicates by Key
// and returning the deduplicated set. Rules:
//
//   - Two facts with the same non-empty key are one request. The copy
//     from the higher-ranked origin wins on conflicts; fields the winner
//     does not carry are filled from the loser. Values are never summed.
//   - A reported value — including a reported zero — is never overwritten
//     by an absent one.
//   - A fact with an empty key cannot be proven duplicate; it is kept.
//   - Ordering of existing facts is preserved; newly distinct incoming
//     facts are appended in order.
//
// deduped reports how many incoming facts were duplicates of a fact
// already present (in existing or earlier in incoming).
func Merge(existing, incoming []Fact) (merged []Fact, deduped int) {
	merged = append([]Fact(nil), existing...)
	byKey := make(map[string]*Fact, len(merged))
	for i := range merged {
		if k := merged[i].Key(); k != "" {
			byKey[k] = &merged[i]
		}
	}
	for _, in := range incoming {
		k := in.Key()
		if k == "" {
			merged = append(merged, in)
			continue
		}
		if at, ok := byKey[k]; ok {
			*at = reconcile(*at, in)
			deduped++
			continue
		}
		merged = append(merged, in)
		byKey[k] = &merged[len(merged)-1]
	}
	return merged, deduped
}

// reconcile merges two observations of the same request. The fact from
// the higher-ranked origin is the base; absent fields of the base are
// filled from the other observation. Nothing is summed.
func reconcile(a, b Fact) Fact {
	base, other := a, b
	if originRank(b.Origin) < originRank(a.Origin) {
		base, other = b, a
	}
	if base.Origin == "" && other.Origin != "" {
		base, other = other, base
	}
	if base.OccurredAt == "" {
		base.OccurredAt = other.OccurredAt
	}
	if base.Model == "" {
		base.Model = other.Model
	}
	if base.Provider == "" {
		base.Provider = other.Provider
	}
	if base.API == "" {
		base.API = other.API
	}
	if base.StopReason == "" {
		base.StopReason = other.StopReason
	}
	if base.IsError == nil {
		base.IsError = other.IsError
	}
	if base.ErrorKind == "" {
		base.ErrorKind = other.ErrorKind
	}
	if len(base.RawUsage) == 0 {
		base.RawUsage = other.RawUsage
	}
	if base.File == "" {
		base.File = other.File
	}
	if base.Line == 0 {
		base.Line = other.Line
	}
	if base.Index == 0 {
		base.Index = other.Index
	}
	if base.InputTokens == nil {
		base.InputTokens = other.InputTokens
	}
	if base.OutputTokens == nil {
		base.OutputTokens = other.OutputTokens
	}
	if base.CacheReadTokens == nil {
		base.CacheReadTokens = other.CacheReadTokens
	}
	if base.CacheWriteTokens == nil {
		base.CacheWriteTokens = other.CacheWriteTokens
	}
	if base.Cost == nil {
		base.Cost = other.Cost
	}
	if base.Attempt == 0 {
		base.Attempt = other.Attempt
	}
	if base.PreviousModel == "" {
		base.PreviousModel = other.PreviousModel
	}
	if base.PreviousProvider == "" {
		base.PreviousProvider = other.PreviousProvider
	}
	if base.SwitchReason == "" {
		base.SwitchReason = other.SwitchReason
	}
	return base
}

// MissingReports counts the facts whose request ran without a verifiable
// usage record. Existing records with no usage evidence contribute to
// this count (#645: 既有无用量记录贡献缺报次数); they never contribute zero
// tokens.
func MissingReports(facts []Fact) int {
	n := 0
	for _, f := range facts {
		if f.State() == StateMissing {
			n++
		}
	}
	return n
}

// SumTokens sums one token item across distinct facts. Deduplication is
// the caller's responsibility via Merge; SumTokens deliberately refuses
// to guess and simply adds what it is given, so double counting can only
// enter through skipping Merge.
func SumTokens(facts []Fact, pick func(Fact) *int64) (total int64, known bool) {
	for _, f := range facts {
		v := pick(f)
		if v == nil {
			continue
		}
		total += *v
		known = true
	}
	return total, known
}
