package connector

// Thread-scoped history fact-check (#958). A Feishu group's chat-history
// listing (container_id_type=chat) returns only each thread's ROOT message
// and never the replies inside a thread, so a lost interactive-card receipt
// can only be fact-checked against the thread container itself
// (container_id_type=thread). The topic root's message id is not the thread
// id: the thread id is read from the verified root message detail, and the
// thread listing supports no server-side start_time/end_time filter, so the
// reservation window is applied locally against each entry's create time.
//
// Card matching is semantic, not byte-exact: the saved card JSON and the
// history entry's content are both parsed and compared as JSON values, so
// a provably equivalent card body matches regardless of member ordering —
// a stable identity or provable semantics, never raw bytes. Any step that
// cannot prove its answer (root unreadable, no thread id, unparsable
// content or create time, a match outside the reservation window, a page
// cap) is an error, never an absence: the caller keeps the receipt pending
// and never resends on an unprovable basis.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"time"
)

// fsRootDetail is the verified topic-root message detail the thread id is
// resolved from.
type fsRootDetail struct {
	MessageID string
	ThreadID  string
}

// resolveThreadID reads the topic root's message detail from the platform
// and returns its thread id. A root without a thread (or an unreadable
// root) is an error: the thread cannot be addressed, so no card answer is
// provable.
func (c *fsClient) resolveThreadID(ctx context.Context, phase, rootID string) (fsRootDetail, error) {
	tok, err := c.accessToken(ctx)
	if err != nil {
		return fsRootDetail{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.base+"/open-apis/im/v1/messages/"+url.PathEscape(rootID), nil)
	if err != nil {
		return fsRootDetail{}, failf(phase, "构造请求失败")
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := c.http.Do(req)
	if err != nil {
		return fsRootDetail{}, causef(phase, append(c.secrets, tok), err)
	}
	raw, err := func() ([]byte, error) {
		defer res.Body.Close()
		return io.ReadAll(io.LimitReader(res.Body, 1<<20))
	}()
	if err != nil {
		return fsRootDetail{}, causef(phase, append(c.secrets, tok), err)
	}
	if res.StatusCode != http.StatusOK {
		return fsRootDetail{}, failf(phase, "http %d", res.StatusCode)
	}
	var ack struct {
		fsAck
		Data struct {
			Items []struct {
				MessageID string `json:"message_id"`
				ThreadID  string `json:"thread_id"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &ack); err != nil {
		return fsRootDetail{}, failf(phase, "响应不是有效 JSON")
	}
	if err := ack.check(phase); err != nil {
		return fsRootDetail{}, err
	}
	if len(ack.Data.Items) == 0 {
		return fsRootDetail{}, failf(phase, "根消息在平台上不存在")
	}
	d := ack.Data.Items[0]
	if !validFsID(d.ThreadID) {
		return fsRootDetail{}, failf(phase, "根消息不在话题中，无法解析话题 ID")
	}
	return fsRootDetail{MessageID: d.MessageID, ThreadID: d.ThreadID}, nil
}

// fsCardSemantics parses a card JSON body into a comparable value: the
// semantic identity a history entry must provably match.
func fsCardSemantics(raw string) (any, error) {
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return nil, err
	}
	return v, nil
}

// fsCreateTime parses the platform's millisecond create-time field.
func fsCreateTime(ms string) (time.Time, error) {
	n, err := strconv.ParseInt(ms, 10, 64)
	if err != nil || n <= 0 {
		return time.Time{}, failf("feishu history", "创建时间不可解析")
	}
	return time.UnixMilli(n), nil
}

// findThreadCard fact-checks the THREAD of the topic root for an
// interactive card sent by this very bot whose body is semantically the
// card JSON the send carried, created no earlier than since (compared
// locally — the thread container has no server-side time filter). It is
// the fact-check a lost or unknown receipt needs before any resend: a
// found id proves the card was delivered and may be bound; a completed
// scan without a match proves it was not delivered within the window; any
// read failure, cap, unparsable field or out-of-window match is an error
// and proves nothing.
func (c *fsClient) findThreadCard(ctx context.Context, phase, chatID, rootID, want string, since time.Time) (string, error) {
	if !validFsID(chatID) || !validFsID(rootID) || want == "" {
		return "", failf(phase, "非法的消息 ID")
	}
	root, err := c.resolveThreadID(ctx, phase, rootID)
	if err != nil {
		return "", err
	}
	wantCard, err := fsCardSemantics(want)
	if err != nil {
		return "", failf(phase, "核对内容不是可解析的卡片")
	}
	tok, err := c.accessToken(ctx)
	if err != nil {
		return "", err
	}
	for page, pageToken := 0, ""; page < fsHistoryMaxPages; page++ {
		q := url.Values{}
		q.Set("container_id_type", "thread")
		q.Set("container_id", root.ThreadID)
		q.Set("sort", "ByCreateTimeAsc")
		q.Set("page_size", "50")
		if pageToken != "" {
			q.Set("page_token", pageToken)
		}
		// No start_time/end_time: the thread container does not support a
		// server-side time filter; the window is applied locally below.
		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			c.base+"/open-apis/im/v1/messages?"+q.Encode(), nil)
		if err != nil {
			return "", failf(phase, "构造请求失败")
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := c.http.Do(req)
		if err != nil {
			return "", causef(phase, append(c.secrets, tok), err)
		}
		raw, err := func() ([]byte, error) {
			defer res.Body.Close()
			return io.ReadAll(io.LimitReader(res.Body, 1<<20))
		}()
		if err != nil {
			return "", causef(phase, append(c.secrets, tok), err)
		}
		if res.StatusCode != http.StatusOK {
			return "", failf(phase, "http %d", res.StatusCode)
		}
		var ack struct {
			fsAck
			Data struct {
				Items []struct {
					MessageID  string `json:"message_id"`
					RootID     string `json:"root_id"`
					ThreadID   string `json:"thread_id"`
					MsgType    string `json:"msg_type"`
					CreateTime string `json:"create_time"`
					Body       struct {
						Content string `json:"content"`
					} `json:"body"`
					Sender struct {
						ID         string `json:"id"`
						SenderType string `json:"sender_type"`
					} `json:"sender"`
				} `json:"items"`
				HasMore   bool   `json:"has_more"`
				PageToken string `json:"page_token"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &ack); err != nil {
			return "", failf(phase, "响应不是有效 JSON")
		}
		if err := ack.check(phase); err != nil {
			return "", err
		}
		for _, it := range ack.Data.Items {
			if !validFsID(it.MessageID) {
				continue
			}
			if it.MsgType != "interactive" || it.RootID != rootID ||
				it.ThreadID != root.ThreadID || !c.fsSenderIsBot(it.Sender.SenderType, it.Sender.ID) {
				continue
			}
			gotCard, err := fsCardSemantics(it.Body.Content)
			if err != nil {
				// A matching-looking entry with unparsable content proves
				// neither answer; fail closed.
				return "", failf(phase, "平台历史卡片内容不可解析")
			}
			if !reflect.DeepEqual(gotCard, wantCard) {
				continue
			}
			ct, err := fsCreateTime(it.CreateTime)
			if err != nil {
				return "", failf(phase, "平台历史缺少可解析的创建时间")
			}
			if ct.Before(since) {
				// A same-card entry outside the reservation window: the
				// window logic cannot decide this send, so nothing is
				// proven and no resend may rest on the scan.
				return "", failf(phase, "核对命中预留窗口之前的同名卡，无法证明本次发送")
			}
			return it.MessageID, nil
		}
		if !ack.Data.HasMore || ack.Data.PageToken == "" {
			return "", nil
		}
		pageToken = ack.Data.PageToken
	}
	// The bounded scan ran out of pages while the API still reported more:
	// the card may exist but was not proven, so this is not an absence.
	return "", failf(phase, "核对翻页达到上限(%d)", fsHistoryMaxPages)
}
