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
	}
	return hubs, nil
}

func val(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (c SocketConfig) deliver(routes map[string]*feishuHub, ev *larkim.P2MessageReceiveV1) error {
	if ev == nil || ev.EventV2Base == nil || ev.EventV2Base.Header == nil || ev.EventV2Base.Header.AppID != c.AppID || ev.EventV2Base.Header.EventType != fsEventBase || ev.Event == nil {
		return nil
	}
	m, s := ev.Event.Message, ev.Event.Sender
	if m == nil || s == nil || s.SenderId == nil || val(s.SenderType) != fsUserPre || val(m.ChatType) != fsChatGrp {
		return nil
	}
	chat, id, uid := val(m.ChatId), val(m.MessageId), val(s.SenderId.OpenId)
	h := routes[chat]
	if h == nil || uid == "" || uid == c.OpenID || id == "" || ev.EventV2Base.Header.EventID == "" {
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
			return nil
		}
	}
	text, resources := fsContent(val(m.MessageType), val(m.Content))
	if strings.TrimSpace(text) == "" && len(resources) == 0 {
		return nil
	}
	_, err := h.enqueue(fsJob{AppID: c.AppID, Project: h.cfg.Project, Chat: chat, Root: root, User: uid, Who: who, Kind: fsChatGrp, MsgID: id, Text: text, Resources: resources}, ev.EventV2Base.Header.EventID)
	return err
}

// deliverCard routes one card.action.trigger callback to the hub bound to
// the callback's chat; other chats and other apps are refused.
func (c SocketConfig) deliverCard(routes map[string]*feishuHub, ev *larkcallback.CardActionTriggerEvent) *larkcallback.CardActionTriggerResponse {
	if ev == nil || ev.EventV2Base == nil || ev.EventV2Base.Header == nil || ev.Event == nil || ev.Event.Context == nil || ev.Event.Action == nil || ev.Event.Operator == nil {
		return cardToast("error", "卡片回调内容不完整")
	}
	if ev.EventV2Base.Header.AppID == "" || ev.EventV2Base.Header.AppID != c.AppID {
		return cardToast("error", "回调应用不匹配")
	}
	h := routes[ev.Event.Context.OpenChatID]
	if h == nil {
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
