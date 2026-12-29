package connector

// Issue #958 thread-fact-check tests. The real platform contract being
// pinned here:
//
//   - the chat history listing (container_id_type=chat) of a normal group
//     returns ONLY thread roots and never thread replies, so a lost card
//     receipt is fact-checked against the thread container itself;
//   - the thread id is read from the verified root message detail (a
//     message id is not a thread id), and the thread container supports no
//     server-side start_time/end_time filter — the reservation window is
//     applied locally against each entry's create time;
//   - every unprovable outcome (root without a thread, unparsable create
//     time, a match outside the reservation window, a page cap) fails
//     closed: an error, never an absence, so the reserved slot stays and
//     nothing is resent.

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const threadCard958Content = `{"schema":"2.0","body":{"elements":[{"tag":"markdown","content":"交付总结测试"}]},"header":{"template":"green"}}`

func threadClient958(t *testing.T, fake *cardFake) *fsClient {
	t.Helper()
	return newFSClient(FeishuConfig{BaseURL: fake.server(t).URL, AppID: "cli_card", AppSecret: "card-secret"})
}

func TestFindThreadCard958ThreadContainerContract(t *testing.T) {
	fake := newCardFake()
	cli := threadClient958(t, fake)
	ctx := context.Background()
	// The platform itself binds the root to a conversation: the detail's
	// real chat_id field must match the conversation the check asks about.
	fake.setRootChatID("oc_chat958t")

	// The card is delivered as a thread reply under the topic root — the
	// chat listing never shows it (the fake returns roots only).
	if _, err := cli.post(ctx, "feishu 交付总结", "om_root958t", "k1", "interactive", threadCard958Content); err != nil {
		t.Fatalf("post: %v", err)
	}

	since := time.Now().Add(-time.Minute)
	id, err := cli.findThreadCard(ctx, "feishu 交付总结核对", "oc_chat958t", "om_root958t", threadCard958Content, since)
	if err != nil || id == "" {
		t.Fatalf("findThreadCard = %q, %v; want the delivered message id", id, err)
	}
	if !strings.HasPrefix(id, "om_card") {
		t.Fatalf("the found id must be the delivered message id: %q", id)
	}

	// The scan addressed the THREAD container of the verified root's
	// thread id — not the chat container, not the message id — and passed
	// no server-side time filter.
	threadQ, chatQ := fake.historyQueries()
	if len(chatQ) != 0 {
		t.Fatalf("the thread fact-check must never scan the chat history for replies: %v", chatQ)
	}
	if len(threadQ) == 0 {
		t.Fatal("the thread fact-check must read the thread container")
	}
	q := threadQ[len(threadQ)-1]
	if q.Get("container_id_type") != "thread" || q.Get("container_id") != "ot_om_root958t" {
		t.Fatalf("thread query must address the root's thread id: %v", q)
	}
	// Official contract: the listing parameter is sort_type, and the
	// ORIGINAL card body must be requested — the default answer is the
	// platform's converted content, against which the saved card can
	// never match and a delivered card would be misread as an absence.
	if q.Get("sort_type") != "ByCreateTimeAsc" || q.Has("sort") {
		t.Fatalf("thread query must use the documented sort_type parameter: %v", q)
	}
	if q.Get("card_msg_content_type") != "user_card_content" {
		t.Fatalf("the fact-check must request the original card content: %v", q)
	}
	if q.Has("start_time") || q.Has("end_time") {
		t.Fatalf("the thread container supports no server-side time filter: %v", q)
	}

	// A different card body in the same thread is a proven absence.
	id, err = cli.findThreadCard(ctx, "feishu 交付总结核对", "oc_chat958t", "om_root958t",
		`{"schema":"2.0","body":{"elements":[{"tag":"markdown","content":"另一张卡"}]}}`, since)
	if err != nil || id != "" {
		t.Fatalf("absent scan = %q, %v; want a clean absence", id, err)
	}
}

// TestFindThreadCard958OriginalVsConvertedContent: the fake models the real
// interface's content rule — the DEFAULT listing answer carries converted
// content that can never semantically match the card the send carried;
// only the explicitly requested original body matches. A caller that
// forgets the parameter would misread every delivered card as absent and
// resend — the exact defect this contract pins.
func TestFindThreadCard958OriginalVsConvertedContent(t *testing.T) {
	fake := newCardFake()
	cli := threadClient958(t, fake)
	ctx := context.Background()
	fake.setRootChatID("oc_chat958t")
	if _, err := cli.post(ctx, "feishu 交付总结", "om_root958t", "k1", "interactive", threadCard958Content); err != nil {
		t.Fatalf("post: %v", err)
	}

	// The fake's default listing answer (no parameter) is converted
	// content, never the original card body.
	res, err := http.Get(fake.server(t).URL + "/open-apis/im/v1/messages?container_id_type=thread&container_id=ot_om_root958t")
	if err != nil {
		t.Fatalf("raw listing: %v", err)
	}
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	res.Body.Close()
	if strings.Contains(string(raw), threadCard958Content) {
		t.Fatalf("the default listing answer must not carry the original card body: %s", raw)
	}

	// With the parameter, the original body is served and the check finds
	// the delivered card.
	id, err := cli.findThreadCard(ctx, "feishu 交付总结核对", "oc_chat958t", "om_root958t", threadCard958Content, time.Now().Add(-time.Minute))
	if err != nil || id == "" {
		t.Fatalf("findThreadCard = %q, %v; want the delivered message id", id, err)
	}
}

// TestFindThreadCard958HasMoreWithoutTokenFailsClosed: a response reporting
// has_more=true without a page_token proves nothing about completeness —
// the scan cannot be finished, so this is an error, never a clean absence.
func TestFindThreadCard958HasMoreWithoutTokenFailsClosed(t *testing.T) {
	fake := newCardFake()
	cli := threadClient958(t, fake)
	ctx := context.Background()
	fake.setRootChatID("oc_chat958t")
	if _, err := cli.post(ctx, "feishu 交付总结", "om_root958t", "k1", "interactive", threadCard958Content); err != nil {
		t.Fatalf("post: %v", err)
	}
	fake.setHasMoreNoToken(true)
	defer fake.setHasMoreNoToken(false)

	id, err := cli.findThreadCard(ctx, "feishu 交付总结核对", "oc_chat958t", "om_root958t",
		`{"schema":"2.0","body":{"elements":[{"tag":"markdown","content":"另一张卡"}]}}`, time.Now().Add(-time.Minute))
	if err == nil || id != "" {
		t.Fatalf("has_more=true without page_token must fail closed, got %q, %v", id, err)
	}
	if !strings.Contains(errMessage(err, nil), "page_token") {
		t.Fatalf("the cause must name the missing page_token: %v", err)
	}
}

// TestFindThreadCard958FollowsRealPaging: with the server capping each page
// below the client's request, the listing really paginates — and the check
// follows page_token through to a card that only appears on a later page.
func TestFindThreadCard958FollowsRealPaging(t *testing.T) {
	fake := newCardFake()
	cli := threadClient958(t, fake)
	ctx := context.Background()
	fake.setRootChatID("oc_chat958t")
	fake.setForcePageSize(1)
	defer fake.setForcePageSize(0)
	first := `{"schema":"2.0","body":{"elements":[{"tag":"markdown","content":"第一页的卡"}]}}`
	if _, err := cli.post(ctx, "feishu 交付总结", "om_root958t", "k1", "interactive", first); err != nil {
		t.Fatalf("post: %v", err)
	}
	if _, err := cli.post(ctx, "feishu 交付总结", "om_root958t", "k2", "interactive", threadCard958Content); err != nil {
		t.Fatalf("post: %v", err)
	}

	// The wanted card is the second entry: it is only reachable by
	// following the first page's page_token.
	id, err := cli.findThreadCard(ctx, "feishu 交付总结核对", "oc_chat958t", "om_root958t", threadCard958Content, time.Now().Add(-time.Minute))
	if err != nil || id == "" {
		t.Fatalf("findThreadCard = %q, %v; want the card found across real pages", id, err)
	}
	q, _ := fake.historyQueries()
	if len(q) < 2 {
		t.Fatalf("the scan must have followed at least two pages: %v", q)
	}
}

// TestFindThreadCard958SuspectMatchFailsClosed: an entry whose body matches
// the saved card but which lacks the message id or the sender identity
// proves neither "delivered" nor "absent" — the check fails closed instead
// of manufacturing a certain absence out of an incomplete entry.
func TestFindThreadCard958SuspectMatchFailsClosed(t *testing.T) {
	ctx := context.Background()
	since := time.Now().Add(-time.Minute)
	t.Run("missing sender identity", func(t *testing.T) {
		fake := newCardFake()
		cli := threadClient958(t, fake)
		fake.setRootChatID("oc_chat958t")
		if _, err := cli.post(ctx, "feishu 交付总结", "om_root958t", "k1", "interactive", threadCard958Content); err != nil {
			t.Fatalf("post: %v", err)
		}
		fake.setStripSender(true)
		defer fake.setStripSender(false)
		id, err := cli.findThreadCard(ctx, "feishu 交付总结核对", "oc_chat958t", "om_root958t", threadCard958Content, since)
		if err == nil || id != "" {
			t.Fatalf("a suspect entry without sender must fail closed, got %q, %v", id, err)
		}
	})
	t.Run("missing message id", func(t *testing.T) {
		fake := newCardFake()
		cli := threadClient958(t, fake)
		fake.setRootChatID("oc_chat958t")
		if _, err := cli.post(ctx, "feishu 交付总结", "om_root958t", "k1", "interactive", threadCard958Content); err != nil {
			t.Fatalf("post: %v", err)
		}
		fake.setBlankMessageID(true)
		defer fake.setBlankMessageID(false)
		id, err := cli.findThreadCard(ctx, "feishu 交付总结核对", "oc_chat958t", "om_root958t", threadCard958Content, since)
		if err == nil || id != "" {
			t.Fatalf("a suspect entry without message id must fail closed, got %q, %v", id, err)
		}
	})
}

func TestFindThreadCard958FailClosed(t *testing.T) {
	fake := newCardFake()
	cli := threadClient958(t, fake)
	ctx := context.Background()
	fake.setRootChatID("oc_chat958f")
	if _, err := cli.post(ctx, "feishu 交付总结", "om_root958f", "k1", "interactive", threadCard958Content); err != nil {
		t.Fatalf("post: %v", err)
	}
	since := time.Now().Add(-time.Minute)

	t.Run("root without a thread", func(t *testing.T) {
		fake.setRootWithoutThread(true)
		defer fake.setRootWithoutThread(false)
		id, err := cli.findThreadCard(ctx, "feishu 交付总结核对", "oc_chat958f", "om_root958f", threadCard958Content, since)
		if err == nil || id != "" {
			t.Fatalf("an unresolvable thread must fail closed, got %q, %v", id, err)
		}
		if !strings.Contains(errMessage(err, nil), "话题") {
			t.Fatalf("the cause must name the unresolvable thread: %v", err)
		}
		if q, _ := fake.historyQueries(); len(q) != 0 {
			t.Fatalf("no thread scan may run without a resolved thread: %v", q)
		}
	})

	t.Run("match outside the reservation window", func(t *testing.T) {
		fake.ageHistory(-10 * time.Minute)
		defer fake.ageHistory(10 * time.Minute)
		id, err := cli.findThreadCard(ctx, "feishu 交付总结核对", "oc_chat958f", "om_root958f", threadCard958Content, since)
		if err == nil || id != "" {
			t.Fatalf("an out-of-window match must fail closed, got %q, %v", id, err)
		}
	})

	t.Run("unparsable create time", func(t *testing.T) {
		fake.setCorruptCreateTime(true)
		defer fake.setCorruptCreateTime(false)
		id, err := cli.findThreadCard(ctx, "feishu 交付总结核对", "oc_chat958f", "om_root958f", threadCard958Content, since)
		if err == nil || id != "" {
			t.Fatalf("an unparsable create time must fail closed, got %q, %v", id, err)
		}
	})

	t.Run("page cap", func(t *testing.T) {
		fake.setForceHasMore(true)
		defer fake.setForceHasMore(false)
		// A non-matching body: the scan runs through all pages and hits the
		// cap while the API still reports more — never a clean absence.
		id, err := cli.findThreadCard(ctx, "feishu 交付总结核对", "oc_chat958f", "om_root958f",
			`{"schema":"2.0","body":{"elements":[{"tag":"markdown","content":"不存在的卡"}]}}`, since)
		if err == nil || id != "" {
			t.Fatalf("a page cap must fail closed, got %q, %v", id, err)
		}
		if !strings.Contains(errMessage(err, nil), "翻页达到上限") {
			t.Fatalf("the cause must name the page cap: %v", err)
		}
	})

	t.Run("unreadable history", func(t *testing.T) {
		fake.setHistDenied(true)
		defer fake.setHistDenied(false)
		id, err := cli.findThreadCard(ctx, "feishu 交付总结核对", "oc_chat958f", "om_root958f", threadCard958Content, since)
		if err == nil || id != "" {
			t.Fatalf("a denied history read must fail closed, got %q, %v", id, err)
		}
	})
}

// TestDelivery958SentinelWindowOutNoResend: the lost receipt's card sits in
// the platform thread but its create time falls OUTSIDE the reservation
// window, so the scan cannot prove which send it belongs to. The hub must
// neither bind it nor resend: the slot stays reserved and nothing is sent.
func TestDelivery958SentinelWindowOutNoResend(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	desk.addItem("demo", deliveryItem958("demo", "951", "closed", true, "h951"))

	g := startGroup958("sg-oldcard", []ScopeItemOutcome{
		{LocalID: "a", Title: "甲", State: protocol.DeskItemReleased, IssueID: "951"},
	})
	convID := deliveryConv958(t, h, "chat958old", "om_root958old", g)
	fake.setRootChatID("chat958old")

	fake.setDeliverThenFail(true)
	if newly := h.eng.SettleDeliveries(t.Context(), convID); len(newly) != 1 {
		t.Fatalf("settlement = %v", newly)
	}
	fake.setDeliverThenFail(false)
	// The platform entry predates the reservation window: it cannot be
	// attributed to this send.
	fake.ageHistory(-10 * time.Minute)

	h.NotifyDeliverySummary(convID, "om_root958old", "sg-oldcard")
	fake.assertNoCard(t)
	h.eng.mu.Lock()
	slot := h.eng.st.st.Convs[convID].deliveryCardFor("sg-oldcard")
	h.eng.mu.Unlock()
	if slot.ID != deliveryCardSentinel || slot.At == "" {
		t.Fatalf("an unattributable history card must keep the slot reserved: %+v", slot)
	}
}
