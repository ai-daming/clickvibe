package app

// The digest scan: one bounded, parallel read-only snapshot pass over every
// configured daemon node (GET /api/v1/tasks — the transport caps the
// response body, so no arbitrary row truncation is applied), then bounded
// GET /api/v1/tasks/{id} detail reads for the route's candidates, matching
// the live open attention and its CreatedAt. The downstream waiting_deps
// index is computed once per pass and shared by every route. Every failure
// is isolated to its node/route and logged as a single redacted line; a
// failing or slow node only degrades the digest into explicit, separate
// partial-visibility disclosures.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// Bounded read budgets for one digest pass.
const (
	// digestSnapshotTimeout bounds one node snapshot GET. Nodes are read in
	// parallel, so one slow or failed node cannot impede healthy routes any
	// longer than this single bounded read.
	digestSnapshotTimeout = 15 * time.Second
	// digestRouteScanTimeout bounds the whole per-route scan (snapshot is
	// shared; this caps the detail-GET loop) so a slow node cannot consume
	// the entire dispatch window.
	digestRouteScanTimeout = 60 * time.Second
	// digestDetailTimeout bounds one live detail GET.
	digestDetailTimeout = 10 * time.Second
	// maxDigestDetailFetches caps live detail GETs per route per pass.
	maxDigestDetailFetches = 200
	// digestMaxMentions caps the mention list; the excess is disclosed.
	digestMaxMentions = 20
)

// digestSnapshot is one node's task list. The HTTP transport bounds the
// response body, so the list is processed in full — no arbitrary truncation.
type digestSnapshot struct {
	nodeID string
	tasks  []daemonclient.Task
}

// digestSnapshots carries every visible node's snapshot plus the pass-level
// visibility caveats.
type digestSnapshots struct {
	byNode map[string]*digestSnapshot
	// failed lists node ids whose snapshot GET failed (invisible this pass).
	failed []string
}

func (s *digestSnapshots) snapshot(nodeID string) *digestSnapshot {
	return s.byNode[nodeID]
}

// partial reports whether any configured node was invisible this pass.
func (s *digestSnapshots) partial() bool {
	return len(s.failed) > 0
}

// digestEntry pairs one digest row with its attention creation instant for
// deterministic oldest-first ordering.
type digestEntry struct {
	since time.Time
	view  digestItemView
}

// digestNodeSnapshots fetches one bounded snapshot per configured node in
// parallel, so a failed or read-slow node costs healthy routes no more than
// a single bounded read. A failing node is logged with a redacted
// single-line cause and stays invisible; other nodes are unaffected.
func (a *App) digestNodeSnapshots(ctx context.Context) *digestSnapshots {
	names := make([]string, 0, len(a.Config.Daemons))
	for _, d := range a.Config.Daemons {
		names = append(names, d.NodeID)
	}
	sort.Strings(names)

	type fetched struct {
		name  string
		snap  *digestSnapshot
		error error
	}
	results := make(chan fetched, len(names))
	for _, name := range names {
		client := a.Nodes[name]
		if client == nil {
			results <- fetched{name: name, error: fmt.Errorf("node client missing")}
			continue
		}
		go func(name string, client *daemonclient.Client) {
			snapCtx, cancel := context.WithTimeout(ctx, digestSnapshotTimeout)
			defer cancel()
			snap, err := client.Snapshot(snapCtx)
			if err != nil {
				results <- fetched{name: name, error: err}
				return
			}
			results <- fetched{name: name, snap: &digestSnapshot{nodeID: name, tasks: snap.Tasks}}
		}(name, client)
	}
	out := &digestSnapshots{byNode: make(map[string]*digestSnapshot, len(names))}
	for range len(names) {
		res := <-results
		if res.error != nil {
			// client.ErrorSummary bounds, redacts and flattens the cause
			// (never URLs, bodies or credentials); the failure only removes
			// this node from the pass's visibility.
			if client := a.Nodes[res.name]; client != nil {
				a.logger().Warn("digest snapshot failed; node invisible this pass",
					"node", res.name, "cause", client.ErrorSummary(res.error))
			} else {
				a.logger().Warn("digest snapshot failed; node invisible this pass",
					"node", res.name, "cause", "node client missing")
			}
			out.failed = append(out.failed, res.name)
			continue
		}
		out.byNode[res.name] = res.snap
	}
	sort.Strings(out.failed)
	return out
}

// digestDownstreamIDs counts, per canonical issue key, the distinct direct
// waiting_deps dependents across every visible node, deduplicated by the
// dependent task's own canonical issue key, and returns the sorted
// dependent keys. The count map and the ID list always agree: digestDownstream
// derives its counts from this single computation.
func digestDownstreamIDs(snapshots *digestSnapshots) map[string][]string {
	seen := make(map[string]map[string]bool)
	for _, node := range snapshots.byNode {
		for _, task := range node.tasks {
			if task.State != "waiting_deps" {
				continue
			}
			dependent, err := store.CanonicalIssueKey(task.IssueKey)
			if err != nil {
				continue
			}
			for _, dep := range task.DependsOn {
				key, err := store.CanonicalIssueKey(dep)
				if err != nil || key == dependent {
					continue
				}
				if seen[key] == nil {
					seen[key] = make(map[string]bool)
				}
				seen[key][dependent] = true
			}
		}
	}
	ids := make(map[string][]string, len(seen))
	for key, dependents := range seen {
		list := make([]string, 0, len(dependents))
		for dependent := range dependents {
			list = append(list, dependent)
		}
		sort.Strings(list)
		ids[key] = list
	}
	return ids
}

// digestDownstream counts, per canonical issue key, the distinct direct
// waiting_deps dependents across every visible node, deduplicated by the
// dependent task's own canonical issue key. Computed once per pass and
// shared by every route.
func digestDownstream(snapshots *digestSnapshots) map[string]int {
	ids := digestDownstreamIDs(snapshots)
	counts := make(map[string]int, len(ids))
	for key, list := range ids {
		counts[key] = len(list)
	}
	return counts
}

// digestAttentionStates maps the digest-eligible task states to their
// expected live attention kinds.
var digestAttentionStates = map[string]string{
	"needs_input":    "needs_input",
	"ready_to_merge": "ready_to_merge",
	"reconcile":      "reconcile_required",
}

// digestStageLabel is the human-readable stage per attention kind.
var digestStageLabel = map[string]string{
	"needs_input":        "等待输入",
	"ready_to_merge":     "待批准合并",
	"reconcile_required": "对账核查",
}

// digestItemView is one digest row. Downstream carries the distinct direct
// waiting_deps dependent count (always rendered, including zero).
type digestItemView struct {
	key        string
	stage      string
	age        string
	issueLink  string
	prLink     string
	downstream int
}

// digestPayload is the in-memory digest content handed to dispatch. Nothing
// is persisted: dispatch never resumes.
type digestPayload struct {
	heading  string
	items    []digestItemView
	notices  []string
	mentions []string
}

// digestRouteItems collects the route's digest items from its owning node's
// snapshot: candidates in attention states are confirmed against the live
// detail's open attention (kind + task identity + canonical issue key, state
// and repo), aged from attention.CreatedAt, and annotated with the
// downstream count. Bounded: at most maxDigestDetailFetches detail GETs
// within digestRouteScanTimeout per pass. All partial-visibility caveats are
// appended as separate, explicit disclosures: task-detail incompleteness and
// snapshot node visibility each get their own notice.
func (a *App) digestRouteItems(ctx context.Context, client *daemonclient.Client, route config.Route,
	snapshots *digestSnapshots, downstream map[string]int, now time.Time, minAge time.Duration) (
	[]digestItemView, []string, []string) {
	if client == nil {
		return nil, []string{"所属节点不可见，本轮跳过该群汇总"}, nil
	}
	node := snapshots.snapshot(client.ID())
	if node == nil {
		// The route's own node is invisible: nothing can be confirmed live.
		return nil, []string{fmt.Sprintf("节点 %s 不可见，本轮跳过该群汇总", client.ID())}, nil
	}
	routeRepo, err := store.CanonicalRepo(route.Repo)
	if err != nil {
		return nil, nil, nil
	}
	// A slow node must not consume the dispatch window: bound the whole
	// per-route detail scan in addition to each GET's own timeout.
	scanCtx, cancelScan := context.WithTimeout(ctx, digestRouteScanTimeout)
	defer cancelScan()

	var entries []digestEntry
	var notices []string
	mentionCandidates := make([]string, 0, 8)
	unconfirmed := 0
	detailBudget := maxDigestDetailFetches
	for _, task := range node.tasks {
		kind, ok := digestAttentionStates[task.State]
		if !ok || !strings.EqualFold(strings.TrimSpace(task.Repo), routeRepo) {
			continue
		}
		if scanCtx.Err() != nil || detailBudget == 0 {
			unconfirmed++
			continue
		}
		detailBudget--
		detailCtx, cancel := context.WithTimeout(scanCtx, digestDetailTimeout)
		detail, err := client.Task(detailCtx, task.ID)
		cancel()
		if err != nil {
			// Failure isolation: skip the task, keep the digest honest about
			// the gap (its own disclosure, separate from node visibility).
			unconfirmed++
			a.logger().Warn("digest detail failed; task skipped",
				"node", client.ID(), "cause", client.ErrorSummary(err))
			continue
		}
		attention := digestLiveAttention(&detail.Task, detail.Attention, kind, task)
		if attention == nil {
			continue
		}
		age := now.Sub(attention.CreatedAt)
		if age < minAge {
			continue
		}
		key, err := store.CanonicalIssueKey(detail.IssueKey)
		if err != nil {
			continue
		}
		issueRepo, issueNumber, _ := strings.Cut(key, "#")
		if issueRepo != routeRepo {
			continue
		}
		entries = append(entries, digestEntry{
			since: attention.CreatedAt,
			view: digestItemView{
				key:        key,
				stage:      digestStageLabel[kind],
				age:        digestAgeLabel(age),
				issueLink:  digestIssueLink(issueRepo, issueNumber),
				prLink:     digestPRLink(detail.Task, routeRepo),
				downstream: downstream[key],
			},
		})
		// Mentions per item: approvals always page the route approvers;
		// other kinds page the requester of a binding that matches this
		// bot/chat/repo (and the bound task/node when populated). When an
		// item resolves no valid mention, the route approvers fall back for
		// that item.
		var resolved []string
		if kind == "ready_to_merge" {
			resolved = route.MergeApprovers
		} else if binding, err := a.Store.BindingByIssue(ctx, key); err == nil && binding != nil && digestBindingScoped(binding, route, &detail.Task, client.ID()) {
			resolved = []string{binding.RequesterOpenID}
		}
		if ids := feishu.ValidMentionOpenIDs(resolved); len(ids) > 0 {
			mentionCandidates = append(mentionCandidates, ids...)
		} else {
			mentionCandidates = append(mentionCandidates, feishu.ValidMentionOpenIDs(route.MergeApprovers)...)
		}
	}
	if len(entries) == 0 {
		return nil, notices, nil
	}
	// Task-detail disclosure first (its own disclosure, separate from node
	// visibility; both appear when both apply).
	if unconfirmed > 0 {
		notices = append(notices, fmt.Sprintf("任务明细核对不完整（%d 个任务未能逐项核对），统计可能不完整", unconfirmed))
	}
	if snapshots.partial() {
		notices = append(notices, fmt.Sprintf("部分 daemon 节点不可见（%d 个），下游阻塞计数可能不完整。", len(snapshots.failed)))
	}
	// Oldest blocked task first, tie-broken by canonical key.
	sort.Slice(entries, func(i, j int) bool {
		if !entries[i].since.Equal(entries[j].since) {
			return entries[i].since.Before(entries[j].since)
		}
		return entries[i].view.key < entries[j].view.key
	})
	items := make([]digestItemView, 0, len(entries))
	for _, entry := range entries {
		items = append(items, entry.view)
	}
	mentions := feishu.ValidMentionOpenIDs(mentionCandidates)
	if len(mentions) > digestMaxMentions {
		notices = append(notices, fmt.Sprintf("另有 %d 位相关人员未逐一提及。", len(mentions)-digestMaxMentions))
		mentions = mentions[:digestMaxMentions]
	}
	return items, notices, mentions
}

// digestBindingScoped reports whether a binding may contribute its
// requester to this digest: the binding must match the route's bot/chat, the
// canonical repo is implied by the issue key, and a populated task or node
// binding must match the live task/node.
func digestBindingScoped(binding *store.Binding, route config.Route, task *daemonclient.Task, nodeID string) bool {
	if binding.Bot != route.Bot || binding.ChatID != route.ChatID {
		return false
	}
	if binding.TaskID != "" && binding.TaskID != task.ID {
		return false
	}
	if binding.DaemonNodeID != "" && binding.DaemonNodeID != nodeID {
		return false
	}
	return true
}

// digestLiveAttention confirms the candidate against the live detail: the
// attention must be open with the expected kind and reference the task id;
// the task identity must match the listed snapshot row on id, canonical
// issue key, state and repo. Anything else (resolved attention, raced state
// change, mismatched task) drops the item.
func digestLiveAttention(task *daemonclient.Task, attention *daemonclient.Attention, kind string, listed daemonclient.Task) *daemonclient.Attention {
	if attention == nil || attention.Status != "open" || attention.Kind != kind {
		return nil
	}
	if attention.CreatedAt.IsZero() {
		return nil
	}
	if attention.TaskID != task.ID {
		return nil
	}
	if task.ID != listed.ID || !strings.EqualFold(strings.TrimSpace(task.Repo), strings.TrimSpace(listed.Repo)) {
		return nil
	}
	taskKey, err := store.CanonicalIssueKey(task.IssueKey)
	if err != nil {
		return nil
	}
	listedKey, err := store.CanonicalIssueKey(listed.IssueKey)
	if err != nil || taskKey != listedKey {
		return nil
	}
	if task.State != listed.State {
		return nil
	}
	return attention
}

func digestIssueLink(repo, number string) string {
	link := "https://github.com/" + repo + "/issues/" + number
	if feishu.AttentionLinkKind(link) == "Issue" {
		return link
	}
	return ""
}

// digestPRLink returns the task's PR URL only when it is a canonical GitHub
// PR link whose repository matches the task's own canonical repo, else "".
func digestPRLink(task daemonclient.Task, routeRepo string) string {
	if feishu.AttentionLinkKind(task.PRURL) != "PR" {
		return ""
	}
	// https://github.com/<owner>/<repo>/pull/<n>
	rest := strings.TrimPrefix(task.PRURL, "https://github.com/")
	rest = rest[:strings.LastIndex(rest, "/pull/")]
	if prRepo, err := store.CanonicalRepo(rest); err != nil || prRepo != routeRepo {
		return ""
	}
	return task.PRURL
}

// digestAgeLabel renders a bounded human duration: days, hours, then
// minutes.
func digestAgeLabel(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d >= 24*time.Hour:
		days := int(d / (24 * time.Hour))
		hours := int((d % (24 * time.Hour)) / time.Hour)
		if hours > 0 {
			return fmt.Sprintf("%d天%d小时", days, hours)
		}
		return fmt.Sprintf("%d天", days)
	case d >= time.Hour:
		hours := int(d / time.Hour)
		minutes := int((d % time.Hour) / time.Minute)
		return fmt.Sprintf("%d小时%02d分", hours, minutes)
	default:
		return fmt.Sprintf("%d分钟", int(d/time.Minute))
	}
}

// digestPayloadHeading is the trusted one-line digest summary.
func digestPayloadHeading(itemCount int, label string) string {
	return fmt.Sprintf("待人工介入汇总 · %d 项 · 触发 %s", itemCount, label)
}

// digestItemLine renders one row: identifier, human stage, bounded age, the
// downstream direction (count always shown, including zero). The links ride
// separately on the item and are rendered by the transport.
func digestItemLine(it digestItemView) string {
	return it.key + " · " + it.stage + " · 滞留 " + it.age +
		fmt.Sprintf(" · 下游 %d 个", it.downstream)
}

// digestCardContentFromPayload converts the payload into card content.
func digestCardContentFromPayload(p digestPayload) feishu.DigestCardContent {
	items := make([]feishu.DigestItem, 0, len(p.items))
	for _, it := range p.items {
		items = append(items, feishu.DigestItem{
			Line:      digestItemLine(it),
			IssueLink: it.issueLink,
			PRLink:    it.prLink,
		})
	}
	return feishu.DigestCardContent{Heading: p.heading, Items: items, Notices: p.notices}
}

// digestTextFromPayload renders the bounded text fallback: numbered whole
// rows each carrying identifier, stage, age, downstream count and — when
// available — the safe issue and PR links on their own lines. Rows are
// dropped whole when the outgoing budget (which reserves room per mention
// tag) runs out, with an explicit overflow row; notices and the closing
// task/topic direction are reserved up front so they always survive.
func digestTextFromPayload(p digestPayload, mentionCount int) string {
	budget := feishu.PlainOutgoingBudget(mentionCount)
	runes := func(s string) int { return len([]rune(s)) }
	tail := make([]string, 0, len(p.notices)+2)
	for _, n := range p.notices {
		if line := strings.TrimSpace(n); line != "" {
			tail = append(tail, line)
		}
	}
	tail = append(tail, feishu.DigestFooter)
	var lines []string
	used := 0
	add := func(s string) {
		lines = append(lines, s)
		used += runes(s) + 1
	}
	add(p.heading)
	reserved := 0
	for _, n := range tail {
		reserved += runes(n) + 1
	}
	overflowReserve := 40
	shown := 0
	for i, it := range p.items {
		line := fmt.Sprintf("%d. %s", shown+1, digestItemLine(it))
		need := runes(line) + 1
		var linkLines []string
		if it.issueLink != "" {
			linkLines = append(linkLines, "   "+it.issueLink)
		}
		if it.prLink != "" {
			linkLines = append(linkLines, "   "+it.prLink)
		}
		for _, link := range linkLines {
			need += runes(link) + 1
		}
		if used+need+reserved+overflowReserve > budget {
			tail = append(tail, fmt.Sprintf("另有 %d 项未展示（共 %d 项）。", len(p.items)-i, len(p.items)))
			break
		}
		add(line)
		for _, link := range linkLines {
			add(link)
		}
		shown++
	}
	lines = append(lines, tail...)
	return strings.Join(lines, "\n")
}

// digestUUIDKey derives the stable idempotency key of one digest dispatch:
// Feishu hashes it into the per bot/chat/repo/window UUID, so the window's
// card always carries the same UUID. The components cannot collide: bot
// names match the identifier grammar (no ':'), canonical repos carry no
// ':', and the identity renders as decimal digits, so the preimage parses
// uniquely right-to-left.
func digestUUIDKey(key store.DigestKey) string {
	return "digest:" + key.Bot + ":" + key.ChatID + ":" + key.Repo + ":" +
		strconv.FormatInt(key.WindowStart.Unix(), 10)
}

// digestTextUUIDKey is the distinct fallback UUID key, permitted only after
// a confirmed card refusal.
func digestTextUUIDKey(key store.DigestKey) string {
	return digestUUIDKey(key) + "/text-fallback"
}

var errDigestClaimBlocked = errors.New("digest already claimed for this window")

// errDigestWindowPassed blocks a POST whose dispatch window is no longer the
// currently active one; the claim (when already inserted) remains and
// suppresses the window.
var errDigestWindowPassed = errors.New("digest window no longer active")
