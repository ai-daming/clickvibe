package feishu

import (
	"encoding/json"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

// mentionKeyRe matches only the canonical Feishu-generated mention placeholder
// key format (@_user_N). Raw human text containing "@_user_1" as part of
// "@_user_10" etc. is only stripped when the exact key is reported in the
// authoritative mentions list and matches this format.
var mentionKeyRe = regexp.MustCompile(`^@_user_\d+$`)

// atTagRe finds native at-markup inside post text runs.
var atTagRe = regexp.MustCompile(`<at user_id="(ou_[0-9a-zA-Z]{32})"`)

// parseEvent converts a raw im.message.receive_v1 event into a Message.
// It returns nil for events outside the transport's scope: self/app messages,
// non-group chats, and events missing mandatory identifiers (EventID,
// MessageID, ChatID, SenderOpenID). Malformed payloads degrade to an
// Unsupported message instead of errors, so a bad event can neither panic nor
// trigger unbounded replay.
func (c *Client) parseEvent(event *larkim.P2MessageReceiveV1) *Message {
	if event == nil || event.Event == nil || event.Event.Sender == nil || event.Event.Message == nil {
		return nil
	}
	sender := event.Event.Sender
	msg := event.Event.Message

	senderType := ptrStr(sender.SenderType)
	senderOpenID := ""
	if sender.SenderId != nil {
		senderOpenID = ptrStr(sender.SenderId.OpenId)
	}

	// Anti self-loop: drop anything from an app or from ourselves before any
	// content parsing.
	if senderType == "app" || (c.openID != "" && senderOpenID == c.openID) {
		return nil
	}

	// Group scope only (actual ChatType=group in the SDK event format).
	chatType := strings.TrimSpace(ptrStr(msg.ChatType))
	if chatType != "group" {
		return nil
	}

	out := &Message{
		EventID:      strings.TrimSpace(eventID(event)),
		MessageID:    strings.TrimSpace(ptrStr(msg.MessageId)),
		SenderOpenID: strings.TrimSpace(senderOpenID),
		SenderType:   senderType,
		ChatID:       strings.TrimSpace(ptrStr(msg.ChatId)),
		ChatType:     chatType,
		RootID:       strings.TrimSpace(ptrStr(msg.RootId)),
		ParentID:     strings.TrimSpace(ptrStr(msg.ParentId)),
		ThreadID:     strings.TrimSpace(ptrStr(msg.ThreadId)),
		Kind:         strings.TrimSpace(ptrStr(msg.MessageType)),
	}
	// CreateTime is a millisecond timestamp string; malformed/missing values
	// degrade to the zero time instead of poisoning sorting or staleness
	// checks upstream.
	if ms, err := strconv.ParseInt(strings.TrimSpace(ptrStr(msg.CreateTime)), 10, 64); err == nil && ms > 0 {
		out.CreatedAt = time.UnixMilli(ms)
	}

	// Mandatory identifiers; without them no callback is made at all.
	if out.EventID == "" || out.MessageID == "" || out.ChatID == "" || out.SenderOpenID == "" {
		return nil
	}

	bot, others, botKeys := c.classifyMentions(msg.Mentions)
	out.MentionedBot = bot
	out.MentionsOthers = others

	text, resources, unsupported := parseContent(out.Kind, ptrStr(msg.Content))
	// Post at-tags referencing someone other than this bot also count.
	if out.Kind == "post" && hasForeignAtTag(text, c.openID) {
		out.MentionsOthers = true
	}
	text = stripMentionPlaceholders(text, msg.Mentions, botKeys, out.MentionsOthers)
	out.Text = text
	out.Resources = dedupeResources(resources)
	out.Unsupported = unsupported
	return out
}

// classifyMentions splits the authoritative top-level mentions list into
// (mentions this bot, mentions anyone else). Only an exact match against the
// configured bot OpenID identifies the bot; when OpenID is not configured no
// bot inference is done and only user/all mentions count as "others".
func (c *Client) classifyMentions(mentions []*larkim.MentionEvent) (bot bool, others bool, botKeys []string) {
	for _, m := range mentions {
		if m == nil {
			continue
		}
		id := ""
		if m.Id != nil {
			id = ptrStr(m.Id.OpenId)
		}
		mtype := ptrStr(m.MentionedType)
		if c.openID != "" {
			if id == c.openID {
				bot = true
				if m.Key != nil {
					botKeys = append(botKeys, *m.Key)
				}
			} else {
				// Different id, or unknown/aggregate target (@all and
				// unknown types carry no matching id): someone else.
				others = true
			}
			continue
		}
		// Bot identity unknown: never infer bot mentions; only explicit
		// user/all mentions prove someone else was addressed.
		if mtype == "user" || mtype == "all" {
			others = true
		}
	}
	return bot, others, botKeys
}

// hasForeignAtTag reports whether post text contains an at-tag naming a
// valid open_id other than the configured bot.
func hasForeignAtTag(text, botOpenID string) bool {
	for _, m := range atTagRe.FindAllStringSubmatch(text, -1) {
		if len(m) == 2 && m[1] != botOpenID {
			return true
		}
	}
	return false
}

// parseContent parses the serialized message content JSON by kind.
// It never panics on malformed input; unknown kinds are marked Unsupported
// and their payload is not echoed anywhere.
func parseContent(kind, content string) (string, []Resource, bool) {
	var raw any
	if err := json.Unmarshal([]byte(content), &raw); err != nil {
		return "", nil, true
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return "", nil, true
	}
	switch kind {
	case "text":
		return objStr(obj, "text"), nil, false
	case "image":
		key := objStr(obj, "image_key")
		if key == "" {
			return "", nil, true
		}
		return "", []Resource{{Key: key, Kind: "image"}}, false
	case "file":
		key := objStr(obj, "file_key")
		if key == "" {
			return "", nil, true
		}
		return "", []Resource{{Key: key, Kind: "file", Name: objStr(obj, "file_name")}}, false
	case "audio":
		key := objStr(obj, "file_key")
		if key == "" {
			return "", nil, true
		}
		// A voice note carries no display name; it is named at download time.
		return "", []Resource{{Key: key, Kind: "audio"}}, false
	case "media":
		key := objStr(obj, "file_key")
		if key == "" {
			return "", nil, true
		}
		// image_key is the poster frame of a screen recording, never an
		// attachment of its own, so it does not become a resource.
		return "", []Resource{{Key: key, Kind: "media", Name: objStr(obj, "file_name")}}, false
	case "post":
		return parsePost(obj)
	default:
		// Merged-forward, cards, anything else: unsupported. Payload is
		// deliberately not surfaced.
		return "", nil, true
	}
}

// parsePost walks a rich-text (post) payload and captures the title, all
// body/link text runs (with href fallback for links) and every inline image
// key. It accepts both the receive shape {"title":...,"content":[[...]]} and
// locale-nested shapes like {"zh_cn":{"title":...,"content":[[...]]}}; the
// locale key selection is deterministic (en_us preferred, otherwise the
// lexicographically smallest key), so parsing is stable across runs.
func parsePost(obj map[string]any) (string, []Resource, bool) {
	body := obj
	// Locale-nested shape: pick exactly one deterministic locale.
	if _, hasContent := obj["content"]; !hasContent {
		locales := sortedLocaleKeys(obj)
		if len(locales) > 0 {
			chosen := ""
			for _, k := range locales { // prefer en_us, else first sorted
				if _, ok := obj[k].(map[string]any); ok {
					chosen = k
					if k == "en_us" {
						break
					}
				}
			}
			if chosen == "" {
				chosen = locales[0]
			}
			if inner, ok := obj[chosen].(map[string]any); ok {
				body = inner
			}
		}
	}

	// The title lives on the body object, not in the content tree; capture it
	// before walking so nested nodes can neither shadow nor duplicate it.
	title := objStr(body, "title")

	var b strings.Builder
	var resources []Resource
	seenKeys := map[string]bool{} // collect all images, but dedupe repeated keys
	seenFiles := map[string]bool{}

	var walk func(node any)
	walk = func(node any) {
		switch t := node.(type) {
		case []any:
			paragraphs := false
			for _, e := range t {
				if _, ok := e.([]any); ok {
					paragraphs = true
					break
				}
			}
			for i, e := range t {
				walk(e)
				if paragraphs && i < len(t)-1 {
					b.WriteString("\n")
				}
			}
		case map[string]any:
			switch tag := str(t["tag"]); tag {
			case "text", "md":
				b.WriteString(str(t["text"]))
			case "a":
				if s := str(t["text"]); s != "" {
					b.WriteString(s)
				} else {
					b.WriteString(str(t["href"])) // fallback: link href
				}
			case "code_block":
				b.WriteString(str(t["text"]))
			case "at":
				if id := str(t["user_id"]); id != "" {
					b.WriteString(`<at user_id="` + id + `"></at>`)
				}
			case "img", "image":
				if key := str(t["image_key"]); key != "" && !seenKeys[key] {
					seenKeys[key] = true
					resources = append(resources, Resource{Key: key, Kind: "image"})
				}
			case "file":
				if key := str(t["file_key"]); key != "" && !seenFiles[key] {
					seenFiles[key] = true
					resources = append(resources, Resource{Key: key, Kind: "file", Name: str(t["file_name"])})
				}
			case "media", "audio":
				// Inline voice notes and video blocks carry the payload under
				// file_key; their image_key (when present) is only the poster
				// frame and never becomes a resource of its own.
				if key := str(t["file_key"]); key != "" && !seenFiles[key] {
					seenFiles[key] = true
					kind := "media"
					if tag == "audio" {
						kind = "audio"
					}
					resources = append(resources, Resource{Key: key, Kind: kind, Name: str(t["file_name"])})
				}
			}
			for _, k := range sortedMapKeys(t) {
				walk(t[k])
			}
		}
	}
	walk(body["content"])

	text := strings.TrimSpace(b.String())
	if title != "" {
		if text != "" {
			text = title + "\n" + text
		} else {
			text = title
		}
	}
	return text, resources, false
}

// sortedMapKeys returns the keys of a JSON object in sorted order, so map
// iteration order can never make parsing non-deterministic.
func sortedMapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// sortedLocaleKeys returns sorted locale keys whose values are objects.
func sortedLocaleKeys(obj map[string]any) []string {
	var keys []string
	for k, v := range obj {
		if _, ok := v.(map[string]any); ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// stripMentionPlaceholders removes each Feishu-generated @-mention placeholder
// (e.g. @_user_1) from the text. A placeholder is only stripped when it is
// reported in the authoritative mentions list, matches the canonical key
// format exactly, and either names this bot or MentionsOthers is true (the
// message's intent is preserved for the bot; other-mention stripping keeps
// the text readable). This never turns "@_user_10" into "0" unless "@_user_1"
// is an exact reported key — in which case Feishu generated both keys and the
// whole @_user_10 token would also be stripped by its own exact key.
func stripMentionPlaceholders(text string, mentions []*larkim.MentionEvent, botKeys []string, mentionsOthers bool) string {
	botKeySet := map[string]bool{}
	for _, k := range botKeys {
		if mentionKeyRe.MatchString(k) {
			botKeySet[k] = true
		}
	}
	for _, m := range mentions {
		if m == nil || m.Key == nil {
			continue
		}
		key := *m.Key
		if key == "" || !mentionKeyRe.MatchString(key) {
			continue
		}
		if botKeySet[key] || mentionsOthers {
			text = strings.ReplaceAll(text, key, "")
		}
	}
	return text
}

// dedupeResources drops repeated resource keys so a key appearing twice in a
// post never causes duplicated asset downloads.
func dedupeResources(rs []Resource) []Resource {
	seen := map[string]bool{}
	out := make([]Resource, 0, len(rs))
	for _, r := range rs {
		k := r.Kind + "|" + r.Key
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, r)
	}
	return out
}

func ptrStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func objStr(obj map[string]any, key string) string {
	return str(obj[key])
}
