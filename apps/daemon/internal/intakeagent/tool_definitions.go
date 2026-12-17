package intakeagent

import "github.com/ai-daming/clickvibe/apps/daemon/internal/issue"

// Availability comes from the session, never from text in a conversation.
var actionTools = map[string]struct{ name, description string }{
	"direct":  {"create_issue", "根据整段讨论确定范围。仅当提出人当前明确要求建单或动手实施时提交，普通问答不提交。"},
	"confirm": {"create_issue", "提出人已明确要按展示的当前方案实施或建单时提交。暂缓建单、询问或修改范围时不要调用。"},
	"reuse":   {"reuse_issue", "提出人选择沿用刚展示的重复单。"},
	"new":     {"new_issue", "提出人明确决定另建新单。"},
	"pause":   {"pause", "提出人要求暂停当前任务。"},
	"resume":  {"resume", "提出人要求恢复暂停的工作。"},
	"cancel":  {"cancel", "提出人明确撤销需求。"},
}

func intakeTools(req Request) []toolDefinition {
	if req.Design != nil {
		return leadDesignTools(req)
	}
	var defs []toolDefinition
	add := func(name, description string, props map[string]any, required ...string) {
		defs = append(defs, toolDefinition{name, description, objectSchema(props, required...)})
	}
	str := map[string]any{"type": "string"}
	list := func(items map[string]any) map[string]any { return map[string]any{"type": "array", "items": items} }
	if len(req.MaterialDirectory) > 0 {
		add("read_materials", "需要补读时请求 1 到 8 个材料编号，可多次使用，同轮由系统提供实际原件内容后继续。", map[string]any{"material_ids": list(str)}, "material_ids")
	}
	if req.LoadOpenIssues != nil {
		add("search_issues", "用户要求查询已有需求时读取本仓库近期开放 Issue，可多次使用，同轮返回实际候选结果后继续询问。", nil)
	}
	if !req.checkRepo {
		add("inspect_repo", "项目事实需要核对时请求只读快照，可多次使用，同轮由系统返回实际快照结果后继续。", nil)
	}
	// A correction can read context and submit files, never change state.
	if req.ArtifactFeedback != "" {
		return append(defs, attachArtifactTool())
	}
	if req.checkRepo || leadDiscussion(req) {
		add("already_satisfied", "整个诉求已满足时提交已核实的仓库相对路径及事实，并用正文解释。", map[string]any{"evidence": list(objectSchema(map[string]any{"path": str, "fact": str}, "path", "fact"))}, "evidence")
	}
	scope := map[string]any{"scope": str}
	if t, ok := currentRequester(req); ok {
		if _, command, _ := ParseTargetBranch(t.Text); !command {
			scope["target_branch"] = map[string]any{"type": "string", "description": "仅当提出人明确要求切换目标分支时填写分支名，恢复默认填空串，其他情况省略。"}
		}
	}
	add("propose_scope", "提出完整、可单独阅读的目标和边界，确认后将保留为 Issue 的目标。正文单独回答用户。", scope, "scope")
	defs = append(defs, attachArtifactTool())
	if _, ok := currentRequester(req); ok {
		for _, a := range req.Actions {
			tool, ok := actionTools[a]
			if !ok {
				continue
			}
			var props map[string]any
			var required []string
			if tool.name == "create_issue" {
				props, required = draftSchema(req)
				props["duplicate_issue"] = map[string]any{"type": "integer", "description": "0 表示无重复；非零填写实际相似候选编号。"}
				required = append(required, "duplicate_issue")
				props["labels"] = map[string]any{
					"type": "array", "maxItems": 1,
					"items":       map[string]any{"type": "string", "enum": []string{issue.IgnoreLabel}},
					"description": "建单后默认按项目规则自动处理，省略 labels。只有提出人明确要求建单后暂缓执行时才添加 " + issue.IgnoreLabel + "。",
				}
				add(tool.name, tool.description+" 同时提交完整业务草稿。", props, required...)
				continue
			}
			add(tool.name, tool.description, props, required...)
		}
	}
	return defs
}

func attachArtifactTool() toolDefinition {
	str := map[string]any{"type": "string"}
	return toolDefinition{
		Name:        "attach_artifact",
		Description: "提交一份离线成品（text/html、text/markdown 或 image/png 标注）。可只交付附件，正文可留空。",
		InputSchema: objectSchema(map[string]any{
			"name": str, "content_type": str, "source_id": str, "description": str, "content": str,
			"display": map[string]any{"type": "string", "enum": []string{"file", "preview", "both"}, "description": "HTML 成品的交付形态：file 完整离线文件（默认，可含样式），preview 仅 PNG 预览，both 两者都给。按用户意愿选择。"},
		}, "name", "content_type", "description", "content"),
	}
}

func draftSchema(req Request) (map[string]any, []string) {
	str := map[string]any{"type": "string"}
	props := map[string]any{"title": str, "goal": str, "problem_evidence": str, "non_goals": str, "acceptance_criteria": str, "dependencies": map[string]any{
		"type": "array", "description": "仅列直接依赖的 Issue 引用，无依赖时省略此参数或传空数组。系统负责渲染正文。",
		"items": map[string]any{"type": "string", "pattern": `^([^/ ]+/[^/ ]+)?#[1-9][0-9]*$`},
	}}
	required := []string{"title", "problem_evidence", "non_goals", "acceptance_criteria"}
	if req.ConfirmedScope != "" {
		delete(props, "goal")
	} else {
		required = append(required, "goal")
	}
	if req.PendingPreflight {
		props["difference"] = str
		props["source_turn"] = map[string]any{"type": "integer", "description": "提出人看到预检后说明具体业务差异的消息序号"}
		required = append(required, "difference", "source_turn")
	}
	return props, required
}
