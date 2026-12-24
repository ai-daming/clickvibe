package intake

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func callRecheckTool(t *testing.T, r *recheckCapture, name, args string) modeltools.Result {
	t.Helper()
	return r.call("c1", name, json.RawMessage(args))
}

// 复核工具只接受明确的编号数组：空数组是无重复，缺失或 null 是无效回答。
func TestRecheckCaptureDistinguishesEmptyFromMissing(t *testing.T) {
	t.Run("explicit empty list answers none", func(t *testing.T) {
		var r recheckCapture
		res := callRecheckTool(t, &r, "cv_recheck_duplicates", `{"duplicates":[]}`)
		if res.IsError {
			t.Fatalf("empty list rejected: %+v", res)
		}
		if !r.answered || len(r.duplicates) != 0 {
			t.Fatalf("answered=%v duplicates=%v", r.answered, r.duplicates)
		}
	})
	t.Run("matching IDs are collected", func(t *testing.T) {
		var r recheckCapture
		res := callRecheckTool(t, &r, "cv_recheck_duplicates", `{"duplicates":[" 12 ","12","d7"]}`)
		if res.IsError {
			t.Fatalf("rejected: %+v", res)
		}
		// 去重在 validateDuplicates 统一处理，采集层只裁剪空白。
		if len(r.duplicates) != 3 || r.duplicates[0] != "12" || r.duplicates[1] != "12" || r.duplicates[2] != "d7" {
			t.Fatalf("duplicates=%v", r.duplicates)
		}
	})
	for name, args := range map[string]string{
		"missing field":  `{}`,
		"null field":     `{"duplicates":null}`,
		"empty id":       `{"duplicates":[" "]}`,
		"unknown field":  `{"duplicates":[],"title":"复核草稿","body":"复核正文"}`,
		"wrong type":     `{"duplicates":"12"}`,
		"other tool":     `{"duplicates":[]}`,
		"create request": `{"duplicates":[],"create":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			var r recheckCapture
			tool := "cv_recheck_duplicates"
			if name == "other tool" {
				tool = "cv_draft"
			}
			res := callRecheckTool(t, &r, tool, args)
			if !res.IsError {
				t.Fatalf("invalid answer %q accepted", args)
			}
			if r.answered {
				t.Fatalf("invalid answer recorded: %v", r.duplicates)
			}
		})
	}
}

func TestRecheckDuplicatesWithoutAnswerFails(t *testing.T) {
	items := []protocol.Item{{Issue: protocol.Issue{ID: "12"}}}
	for name, body := range map[string]string{
		"no tool call":    "cat >/dev/null\nprintf '无重复。'\n",
		"draft instead":   "cat >/dev/null\nprintf '%s' '" + testDraftJSON + "'\n",
		"null duplicates": "cat >/dev/null\ncurl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"cv_recheck_duplicates\",\"arguments\":{\"duplicates\":null}}}' \"$CLICKVIBE_MCP\" >/dev/null\nprintf '无重复。'\n",
	} {
		t.Run(name, func(t *testing.T) {
			m := &modelRunner{argv: []string{writeScript(t, "recheck.sh", body)}, timeout: 10 * time.Second}
			_, err := m.recheckDuplicates(context.Background(), "demo", "标题", "正文", items)
			if err == nil || !strings.Contains(err.Error(), "复核未收到有效的查重结果") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestRecheckDuplicatesReturnsIDs(t *testing.T) {
	items := []protocol.Item{{Issue: protocol.Issue{ID: "12", Title: "已有工单", Body: "正文"}}}
	body := "cat >/dev/null\ncurl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"cv_recheck_duplicates\",\"arguments\":{\"duplicates\":[\"12\"]}}}' \"$CLICKVIBE_MCP\" >/dev/null\nprintf '有重复。'\n"
	m := &modelRunner{argv: []string{writeScript(t, "recheck.sh", body)}, timeout: 10 * time.Second}
	ids, err := m.recheckDuplicates(context.Background(), "demo", "标题", "正文", items)
	if err != nil || len(ids) != 1 || ids[0] != "12" {
		t.Fatalf("ids=%v err=%v", ids, err)
	}
}

func TestValidateDuplicatesRejectsClosedAndForeignIssues(t *testing.T) {
	items := []protocol.Item{
		{Issue: protocol.Issue{ID: "12", Title: "开放"}},
		{Issue: protocol.Issue{ID: "13", Title: "已关闭", Closed: true}},
	}
	if _, err := validateDuplicates(items, []string{"13"}); err == nil || !strings.Contains(err.Error(), "已关闭") {
		t.Fatalf("closed accepted: %v", err)
	}
	if _, err := validateDuplicates(items, []string{"99"}); err == nil || !strings.Contains(err.Error(), "不属于当前项目") {
		t.Fatalf("cross-project accepted: %v", err)
	}
	dups, err := validateDuplicates(items, []string{"12", "12"})
	if err != nil || len(dups) != 1 || dups[0].ID != "12" {
		t.Fatalf("dups=%v err=%v", dups, err)
	}
}

// 复核提示不再要求模型复抄标题和正文，只要求提交编号。
func TestRecheckPromptAsksForIDsOnly(t *testing.T) {
	items := []protocol.Item{
		{Issue: protocol.Issue{ID: "12", Title: "开放", Body: "正文"}},
		{Issue: protocol.Issue{ID: "13", Title: "已关闭", Closed: true}},
	}
	p := recheckPrompt("demo", "标题", "正文", items)
	if !strings.Contains(p, "cv_recheck_duplicates") || strings.Contains(p, "verbatim") || strings.Contains(p, "Copy the new requirement") {
		t.Fatalf("prompt still asks for title/body copy: %s", p)
	}
	if !strings.Contains(p, "### Issue 12") || strings.Contains(p, "### Issue 13") {
		t.Fatalf("prompt must list only open issues: %s", p)
	}
	for _, def := range []modeltools.Definition{recheckTool} {
		if !strings.Contains(string(def.Schema), `"duplicates"`) || strings.Contains(string(def.Schema), `"title"`) {
			t.Fatalf("recheck schema exposes title/body: %s", def.Schema)
		}
	}
}
