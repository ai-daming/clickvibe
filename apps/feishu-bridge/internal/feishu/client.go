// Package feishu is the ClickVibe Feishu bridge transport adapter: WebSocket
// listen, text send/reply, emoji reactions and bounded attachment download.
// It is a pure transport layer: no outbox, no business state.
package feishu

import (
	"context"
	"net/http"
	"time"

	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
)

// Message is a normalized inbound Feishu group message.
type Message struct {
	EventID      string
	MessageID    string
	SenderOpenID string
	SenderType   string
	ChatID       string
	ChatType     string
	RootID       string
	ThreadID     string
	Text         string
	// CreatedAt is the normalized message creation time (millisecond
	// CreateTime); zero when missing or malformed. Callers use it to reject
	// stale messages.
	CreatedAt    time.Time
	Kind         string // msg_type: text / post / image / file / ...
	MentionedBot bool
	// MentionsOthers is true when authoritative top-level event metadata
	// (the mentions list) or an in-content at-tag references anyone other
	// than this bot, including unknown-type or @all mentions.
	MentionsOthers bool
	Unsupported    bool
	Resources      []Resource
}

// Resource is one downloadable attachment referenced by a message.
type Resource struct {
	Key  string // image_key / file_key
	Kind string // "image" or "file"
	Name string // display name (file only, may be empty)
}

// SentMessage is the server-acknowledged result of a send. It is only
// returned on success; failures are returned as errors.
type SentMessage struct {
	MessageID string
	RootID    string
	ThreadID  string
}

// Attachment is a downloaded attachment file on local disk.
type Attachment struct {
	Path string
	Name string
	Kind string
	Size int64
}

// Options configures a Feishu transport Client.
type Options struct {
	AppID      string
	AppSecret  string
	Domain     string // e.g. https://open.feishu.cn; empty = official default
	OpenID     string // the bot's own open_id, used for self-loop filtering
	HTTPClient *http.Client
}

// defaultBaseURL mirrors the SDK root package's FeishuBaseUrl constant
// (github.com/larksuite/oapi-sdk-go/v3.FeishuBaseUrl = "https://open.feishu.cn"),
// duplicated here so the root client (and its full service tree) need not be
// imported just for a base URL string.
const defaultBaseURL = "https://open.feishu.cn"

// Client is a Feishu bridge transport client.
type Client struct {
	appID      string
	appSecret  string
	domain     string
	openID     string
	httpClient *http.Client
	api        *larkim.V1 // im/v1 service for text sends and SDK reactions (SDK's own token cache)
	// cardAPI is a scoped im/v1 service for all card writes (create, update,
	// strict execution PATCH): built from a clone of cfg with the SDK token
	// cache disabled, so card calls receive the shared strict-write credential
	// explicitly (see ReplyIntakeCard) and the SDK's doRequest loop can never
	// auto-replay a card write on a token-invalid semantic code.
	cardAPI  *larkim.V1
	tokens   *tokenCache
	dlClient *http.Client // download client: bounded timeout + redirect policy
}

// New builds a Client from Options. Only the generated im/v1 service set is
// instantiated (larkim.New on a hand-built larkcore.Config), mirroring what
// the SDK's own lark.NewClient does, so no unused service tree is allocated.
func New(opts Options) *Client {
	domain := opts.Domain
	if domain == "" {
		domain = defaultBaseURL
	}
	cfg := &larkcore.Config{
		BaseUrl:          domain,
		AppId:            opts.AppID,
		AppSecret:        opts.AppSecret,
		EnableTokenCache: true,
		AppType:          larkcore.AppTypeSelfBuilt,
		LogLevel:         larkcore.LogLevelError, // never log raw user content
		LogReqAtDebug:    false,
		ReqTimeout:       30 * time.Second, // finite REST timeout, never default-hang
	}
	if opts.HTTPClient != nil {
		cfg.HttpClient = opts.HTTPClient
	}
	larkcore.NewLogger(cfg)
	larkcore.NewCache(cfg)
	larkcore.NewSerialization(cfg)
	larkcore.NewHttpClient(cfg)

	// Scoped card service: a shallow clone of the fully initialized config
	// (logger/cache/serialization/http client pointers are shared) with the
	// SDK token cache disabled. Its calls must be given a credential via
	// larkcore.WithTenantAccessToken and stay off the SDK's global token
	// cache — one credential source (tokens) for every card write, and no
	// SDK auto replay of a card write when Feishu answers token-invalid.
	cardCfg := *cfg
	cardCfg.EnableTokenCache = false

	return &Client{
		appID:      opts.AppID,
		appSecret:  opts.AppSecret,
		domain:     domain,
		openID:     opts.OpenID,
		httpClient: opts.HTTPClient,
		api:        larkim.New(cfg),
		cardAPI:    larkim.New(&cardCfg),
		tokens:     newTokenCache(opts.AppID, opts.AppSecret, domain, opts.HTTPClient),
		dlClient:   newDownloadHTTPClient(opts.HTTPClient, domain),
	}
}

// Listen blocks until ctx is cancelled or the WebSocket connection fails
// terminally. Every deduplicated-by-Feishu group message event that passes the
// self-loop filter is handed to receive; durable receive errors propagate to
// the SDK dispatcher, so transient failures can be surfaced as transport
// errors. Malformed events are skipped, never panicked on or replayed.
func (c *Client) Listen(ctx context.Context, receive func(context.Context, Message) error) error {
	handler := dispatcher.NewEventDispatcher("", "")
	handler.OnP2MessageReceiveV1(func(ctx context.Context, event *larkim.P2MessageReceiveV1) error {
		msg := c.parseEvent(event)
		if msg == nil {
			return nil
		}
		return receive(ctx, *msg)
	})

	wsOpts := []larkws.ClientOption{
		larkws.WithEventHandler(handler),
		larkws.WithLogLevel(larkcore.LogLevelError), // keep verbosity low, no payloads
	}
	if c.httpClient != nil {
		wsOpts = append(wsOpts, larkws.WithHttpClient(c.httpClient))
	}
	if c.domain != defaultBaseURL {
		wsOpts = append(wsOpts, larkws.WithDomain(c.domain))
	}
	wsCli := larkws.NewClient(c.appID, c.appSecret, wsOpts...)
	return wsCli.Start(ctx)
}

// handleEvent parses one SDK event and invokes receive; used by tests.
func (c *Client) handleEvent(ctx context.Context, receive func(context.Context, Message) error, event *larkim.P2MessageReceiveV1) error {
	msg := c.parseEvent(event)
	if msg == nil {
		return nil
	}
	return receive(ctx, *msg)
}

// eventID extracts the event id from the v2 event header, defensively.
func eventID(event *larkim.P2MessageReceiveV1) string {
	if event == nil || event.EventV2Base == nil || event.EventV2Base.Header == nil {
		return ""
	}
	return event.EventV2Base.Header.EventID
}
