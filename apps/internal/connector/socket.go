package connector

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkcallback "github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
)

// One authenticated connection routes each explicitly enrolled group to its
// project. A group's approval list and conversations never follow a reroute.
type SocketConfig struct {
	AppID  string                 `json:"app_id"`
	OpenID string                 `json:"open_id"`
	Groups map[string]SocketGroup `json:"groups"`
}
type SocketGroup struct {
	Project   string   `json:"project"`
	Approvers []string `json:"approvers"`
}

func socketRoutes(desk protocol.Desk, cfg Config, c SocketConfig, secret string) (map[string]*feishuHub, error) {
	if c.AppID == "" || secret == "" || c.OpenID == "" || len(c.Groups) == 0 || cfg.Feishu.enabled() {
		return nil, fmt.Errorf("invalid Feishu socket configuration or conflicting webhook")
	}
	hubs := map[string]*feishuHub{}
	for chat, g := range c.Groups {
		if chat == "" || !slices.Contains(desk.Projects(), g.Project) {
			return nil, fmt.Errorf("invalid Feishu group or project")
		}
		group := cfg
		if cfg.DataDir != "" {
			id := sha256.Sum256([]byte(c.AppID + "\x00" + chat + "\x00" + g.Project))
			group.DataDir = filepath.Join(cfg.DataDir, "groups", fmt.Sprintf("%x", id))
		}
		group.Feishu = FeishuConfig{socketChat: chat, BaseURL: cfg.Feishu.BaseURL, AppID: c.AppID, AppSecret: secret, Project: g.Project, Approvers: g.Approvers}
		eng, err := newEngine(desk, group)
		if err != nil {
			return nil, err
		}
		var hub *feishuHub
		group.OnRoundUpdate = func(convID string, rs RoundState) {
			if hub != nil {
				hub.onRoundUpdate(convID, rs)
			}
		}
		hubs[chat] = newFeishuHub(eng, group.Feishu)
		hub = hubs[chat]
		// #958 startup recovery, same as the standalone handler entry: a
		// restart settles still-unsettled groups through the persisted
		// facts and re-dispatches settled groups once for the channel's
		// version gate to deduplicate.
		go eng.RecoverDeliveries(context.Background())
	}
	return hubs, nil
}

func val(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (c SocketConfig) socketAudit(routes map[string]*feishuHub, chat string, f auditFact) {
	if h := routes[chat]; h != nil {
		h.audit(f)
		return
	}
	// No hub is bound to the chat: pick a deterministic hub's sink so the
	// ignored fact still reaches the global audit log without attributing
	// a project or issue (the fact carries neither).
	keys := make([]string, 0, len(routes))
	for k := range routes {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if len(keys) > 0 {
		routes[keys[0]].audit(f)
	}
}

func (c SocketConfig) deliver(routes map[string]*feishuHub, ev *larkim.P2MessageReceiveV1) error {
	if ev == nil || ev.EventV2Base == nil || ev.EventV2Base.Header == nil || ev.EventV2Base.Header.AppID != c.AppID || ev.EventV2Base.Header.EventType != fsEventBase || ev.Event == nil {
		c.socketAudit(routes, "", auditFact{Entry: auditEntryWebhook, Outcome: auditRejected,
			Reason: "socket 回调头校验失败"})
		return nil
	}
	m, s := ev.Event.Message, ev.Event.Sender
	if m == nil || s == nil || s.SenderId == nil || val(s.SenderType) != fsUserPre || val(m.ChatType) != fsChatGrp {
		msgID, actor := "", ""
		if m != nil {
			msgID = val(m.MessageId)
		}
		if s != nil && s.SenderId != nil {
			actor = feishuActor(val(s.SenderId.OpenId))
		}
		chat := ""
		if m != nil {
			chat = val(m.ChatId)
		}
		c.socketAudit(routes, chat, auditFact{Entry: auditEntryWebhook, Outcome: auditIgnored,
			Actor: actor, RequestID: ev.EventV2Base.Header.EventID, MessageID: msgID,
			Reason: "non_user_or_unsupported_chat"})
		return nil
	}
	chat, id, uid := val(m.ChatId), val(m.MessageId), val(s.SenderId.OpenId)
	h := routes[chat]
	if h == nil || uid == "" || uid == c.OpenID || id == "" || ev.EventV2Base.Header.EventID == "" {
		reason := "unknown_chat"
		if uid == c.OpenID {
			reason = "self_or_missing_sender"
		} else if h != nil {
			reason = "malformed_message"
		}
		c.socketAudit(routes, chat, auditFact{Entry: auditEntryWebhook, Outcome: auditRejected,
			Actor: feishuActor(uid), RequestID: ev.EventV2Base.Header.EventID, MessageID: id,
			Reason: reason})
		return nil
	}
	root := val(m.RootId)
	if root == "" {
		root = val(m.ParentId)
	}
	if root == "" {
		root = id
	}
	who := fsIdentity(fsChatGrp, chat, root, uid)
	mentioned := false
	for _, v := range m.Mentions {
		if v != nil && v.Id != nil && val(v.Id.OpenId) == c.OpenID {
			mentioned = true
		}
	}
	if !mentioned {
		if root == id {
			h.audit(auditFact{Project: h.cfg.Project, Entry: auditEntryWebhook, Outcome: auditIgnored,
				Actor: feishuActor(uid), RequestID: ev.EventV2Base.Header.EventID,
				MessageID: id, Reason: "unmentioned_root", Effect: "chat=" + chat + " root=" + root})
			return nil
		}
		h.eng.mu.Lock()
		bound := false
		if id := h.eng.st.st.Feishu[chat+"\x00"+who]; id != "" {
			if c := h.eng.st.st.Convs[id]; c != nil && h.eng.fsBotMatch(c) {
				bound = true
			}
		}
		if !bound {
			bound = h.eng.topicBinding(chat, root, who) != nil
		}
		h.eng.mu.Unlock()
		if !bound {
			h.audit(auditFact{Project: h.cfg.Project, Entry: auditEntryWebhook, Outcome: auditIgnored,
				Actor: feishuActor(uid), RequestID: ev.EventV2Base.Header.EventID,
				MessageID: id, Reason: "unknown_topic", Effect: "chat=" + chat + " root=" + root})
			return nil
		}
	}
	text, resources := fsContent(val(m.MessageType), val(m.Content))
	if strings.TrimSpace(text) == "" && len(resources) == 0 {
		h.audit(auditFact{Project: h.cfg.Project, Entry: auditEntryWebhook, Outcome: auditIgnored,
			Actor: feishuActor(uid), RequestID: ev.EventV2Base.Header.EventID,
			MessageID: id, Reason: "empty_content", Effect: "chat=" + chat + " root=" + root})
		return nil
	}
	first, err := h.enqueue(fsJob{AppID: c.AppID, Project: h.cfg.Project, Chat: chat, Root: root, User: uid, Who: who, Kind: fsChatGrp, MsgID: id, ParentID: val(m.ParentId), Text: text, Resources: resources}, ev.EventV2Base.Header.EventID)
	if err != nil {
		h.audit(auditFact{Project: h.cfg.Project, Entry: auditEntryWebhook, Outcome: auditFailed,
			Actor: feishuActor(uid), RequestID: ev.EventV2Base.Header.EventID,
			MessageID: id, Reason: errMessage(err, h.secrets),
			Effect: "chat=" + chat + " root=" + root})
		return err
	}
	if !first {
		h.audit(auditFact{Project: h.cfg.Project, Entry: auditEntryWebhook, Outcome: auditDedup,
			Actor: feishuActor(uid), RequestID: ev.EventV2Base.Header.EventID,
			MessageID: id, Reason: "event_or_message_already_seen",
			Effect: "chat=" + chat + " root=" + root})
		return nil
	}
	return nil
}

// deliverCard routes one card.action.trigger callback to the hub bound to
// the callback's chat; other chats and other apps are refused.
func (c SocketConfig) deliverCard(routes map[string]*feishuHub, ev *larkcallback.CardActionTriggerEvent) *larkcallback.CardActionTriggerResponse {
	if ev == nil || ev.EventV2Base == nil || ev.EventV2Base.Header == nil || ev.Event == nil || ev.Event.Context == nil || ev.Event.Action == nil || ev.Event.Operator == nil {
		return cardToast("error", "卡片回调内容不完整")
	}
	if ev.EventV2Base.Header.AppID == "" || ev.EventV2Base.Header.AppID != c.AppID {
		c.socketAudit(routes, "", auditFact{Entry: auditEntryCardCallback, Outcome: auditRejected,
			Reason: "回调应用不匹配"})
		return cardToast("error", "回调应用不匹配")
	}
	h := routes[ev.Event.Context.OpenChatID]
	if h == nil {
		c.socketAudit(routes, "", auditFact{Entry: auditEntryCardCallback, Outcome: auditRejected,
			Actor: feishuActor(ev.Event.Operator.OpenID), RequestID: ev.EventV2Base.Header.EventID,
			MessageID: ev.Event.Context.OpenMessageID, Reason: "当前群未绑定工单操作",
			Effect: "chat=" + ev.Event.Context.OpenChatID})
		return cardToast("error", "当前群未绑定工单操作")
	}
	return h.handleCardAction(ev)
}

func (c SocketConfig) Listen(ctx context.Context, web *Handler, secret string) error {
	health := web.cfg.health
	health.socket("connecting")
	defer health.socket("disconnected")
	hubs, err := socketRoutes(web.eng.desk, web.cfg, c, secret)
	if err != nil {
		return err
	}
	for _, h := range hubs {
		h.restore()
		go h.loop()
	}
	cli := c.socketClient(hubs, secret, health)
	if err := cli.Start(ctx); err != nil && ctx.Err() == nil {
		return causef("feishu socket", []string{secret}, err)
	}
	return nil
}

func (c SocketConfig) socketClient(hubs map[string]*feishuHub, secret string, health *channelHealth) *larkws.Client {
	return larkws.NewClient(c.AppID, secret, larkws.WithEventHandler(c.dispatcher(hubs)), larkws.WithLogLevel(larkcore.LogLevelError),
		larkws.WithOnReady(func() {
			health.socket("connected")
			log.Printf("feishu connected groups=%d", len(hubs))
		}),
		larkws.WithOnReconnecting(func() { health.socket("disconnected") }),
		larkws.WithOnDisconnected(func() {
			health.socket("disconnected")
			log.Print("feishu disconnected")
		}),
		larkws.WithOnReconnected(func() {
			health.socket("connected")
			log.Print("feishu reconnected")
		}))
}

func (c SocketConfig) dispatcher(hubs map[string]*feishuHub) *dispatcher.EventDispatcher {
	d := dispatcher.NewEventDispatcher("", "")
	d.OnP2MessageReceiveV1(func(_ context.Context, ev *larkim.P2MessageReceiveV1) error {
		return c.deliver(hubs, ev)
	})
	d.OnP2CardActionTrigger(func(ctx context.Context, ev *larkcallback.CardActionTriggerEvent) (*larkcallback.CardActionTriggerResponse, error) {
		return c.deliverCard(hubs, ev), nil
	})
	return d
}
