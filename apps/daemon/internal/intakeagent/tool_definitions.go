package intakeagent

// Availability comes from the session, never from text in a conversation.
var actionTools = map[string]struct{ name, description string }{
	"direct":  {"create_issue", "仅当提出人已给出明确可执行范围并直接要求创建或实施时提交。"},
	"confirm": {"create_issue", "提出人已明确要按展示的当前方案实施或建单时提交。暂缓、询问或修改范围时不要调用。"},
	"reuse":   {"reuse_issue", "提出人选择沿用刚展示的重复单。"},
	"new":     {"new_issue", "提出人明确决定另建新单。"},
	"pause":   {"pause", "提出人要求暂停当前任务。"},
	"resume":  {"resume", "提出人要求恢复暂停的工作。"},
	"cancel":  {"cancel", "提出人明确撤销需求。"},
}

func intakeTools(req Request) []toolDefinition {
	var defs []toolDefinition
	add := func(name, description string, props map[string]any, required ...string) {
		defs = append(defs, toolDefinition{name, description, objectSchema(props, required...)})
	}
	str := map[string]any{"type": "string"}
	list := func(items map[string]any) map[string]any { return map[string]any{"type": "array", "items": items} }
	if len(req.MaterialDirectory) > 0 {
		add("read_materials", "需要补读时请求 1 到 8 个材料编号，由系统提供原件后继续。", map[string]any{"material_ids": list(str)}, "material_ids")
	}
	if req.checkRepo {
		add("already_satisfied", "整个诉求已满足时提交已核实的仓库相对路径及事实，并用正文解释。", map[string]any{"evidence": list(objectSchema(map[string]any{"path": str, "fact": str}, "path", "fact"))}, "evidence")
	}
	if req.phase == phaseSummary {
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
		add("submit_draft", "提交已授权范围内的业务草稿，标题不超过 50 字，验收条件每行一项。系统查重并写入。", props, required...)
		return defs
	}
	if req.LoadOpenIssues != nil {
		add("search_issues", "用户要求查询已有需求时读取本仓库近期开放 Issue，系统会带候选继续询问。", nil)
	}
	if !req.checkRepo {
		add("inspect_repo", "项目事实需要核对时请求只读快照，系统会接着询问。", nil)
	}
	scope := map[string]any{"scope": str}
	if t, ok := currentRequester(req); ok {
		if _, command, _ := ParseTargetBranch(t.Text); !command {
			scope["target_branch"] = map[string]any{"type": "string", "description": "仅当提出人明确要求切换目标分支时填写分支名，恢复默认填空串，其他情况省略。"}
		}
	}
	add("propose_scope", "提出完整、可单独阅读的目标和边界，确认后将保留为 Issue 的目标。正文单独回答用户。", scope, "scope")
	add("keep_scope", "仅解释已有方案，且范围完全不变时保留原提议。不能授权建单。", nil)
	add("attach_artifact", "按需提供离线成品，支持 text/html、text/markdown 或 image/png 标注（source_id 加归一化坐标 boxes）。正文独立说明，区分实测与示意。", map[string]any{"name": str, "content_type": str, "source_id": str, "description": str, "content": str}, "name", "content_type", "description", "content")
	if _, ok := currentRequester(req); ok {
		for _, a := range req.Actions {
			tool, ok := actionTools[a]
			if !ok {
				continue
			}
			var props map[string]any
			if tool.name == "create_issue" && req.CreateOnlyAllowed {
				props = map[string]any{"create_only": map[string]any{"type": "boolean", "description": "提出人只要建单、不实施时为 true"}}
			}
			add(tool.name, tool.description, props)
		}
	}
	return defs
}
