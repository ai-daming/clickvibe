package intake

import "strings"

// followup_958.go renders the post-delivery follow-up guidance section
// (#958) that hangs on every round carrying system-provided associated
// issues. It is pure prompt/route layer: no reads, writes or model calls.
// The #952 association section states what the model may read; this section
// states how a follow-up after delivery must be answered: evidence read at
// answer time belongs to the version it names, feedback alone creates
// nothing, and only the user's explicit authorization opens exactly one
// linked fix issue while the old issue stays untouched.

// followupContext renders the follow-up section for the given system-
// supplied issue IDs. An empty set renders nothing: rounds without
// associated issues keep their prompt unchanged.
func followupContext(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n# Follow-up After Delivery\n\n")
	b.WriteString("本节适用于交付之后用户在同一对话里继续追问测试、模型、异常或要求修复的场景。\n")
	b.WriteString("追问时的一切工单事实以 cv_issues / cv_issue_version 此刻读到的内容为准，并说明证据所属版本：引用工单里记录的交付版本锚点（pr_head / pr_base / pr_merged，来自交付轮的 PR 记录）、评审 digest、模型观测 occurred_at 等版本标识。历史消息或总结曾报告的版本与当前读取不一致时（例如用户问几天前那次交付的测试或模型），用 cv_issue_version 传入工单 ID 与该版本标识回查，由当前持久证据核对：锚点一致就引用当前记录并说明是同一版本；锚点不一致或没有锚点就如实说明当前记录属于另一版本/无法对比，请求版本的测试/模型事实不在当前记录中，不得把现在读到的最新证据冒充为当时交付版本的证据，也不得把旧版本的结论当作现状复述。\n")
	b.WriteString("关联工单来自多次开工（多个组）时，逐个工单分别回答并引用各自工单号；不得把多张工单折叠成「最新一个」，也不得用其中一张的状态代表其他工单。\n")
	b.WriteString("用户报障或反馈异常时：先如实记录现象、复现信息、受影响的工单号和版本，这本身只是答复——不新建工单、不发评论、不改工单；然后询问是否授权建一张修复工单。\n")
	b.WriteString("只有用户本条消息明确授权修复时才建单：先 cv_prepare_issue 取契约与查重快照，再用 cv_create_issue 提交一张必要的修复工单，正文引用原工单号说明关联。同一授权的重试或追问要先按查重快照和 cv_issues 核对修复工单是否已存在，已存在就指给用户看，不重复建单；被授权范围外的内容不建单。旧工单保持原状：不评论、不改正文、不重开。\n")
	return b.String()
}
