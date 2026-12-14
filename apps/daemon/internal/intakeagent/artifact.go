package intakeagent

// Artifact is one optional on-demand deliverable the model may attach to a
// Result. SourceID references a material registered in this session only
// (the annotated image source); it is omitted when the artifact has none.
type Artifact struct {
	Name        string `json:"name"`
	ContentType string `json:"content_type"`
	SourceID    string `json:"source_id,omitempty"`
	Description string `json:"description"`
	Content     string `json:"content"`
}

// ArtifactPrompt is the shared contract text for the optional artifacts
// array, embedded by the callers into the discussion and spec prompts.
// The runnable examples are indented so they never collide with the
// line-start spec shape examples.
const ArtifactPrompt = `成品（可选）：只有当用户问具体位置、点击路径或复杂规则，正文一句话确实不够时，才在结果 JSON 顶层追加 artifacts 数组；数组每项为 {"name":"文件名（含扩展名）","content_type":"见下例三选一","source_id":"可选：image/png 标注填本会话已登记材料的 ID；text/html、text/markdown 引用前版材料时也可填，无则省略","description":"一句话图例与用途，并写明是实测现状还是示意建议","content":"成品内容字符串"}。每种成品各举一个可直接运行的短例：
  {"artifacts":[{"name":"标注.png","content_type":"image/png","source_id":"mat_01","description":"实测标注：登录入口红框为当前实际位置","content":"{\"boxes\":[{\"x\":100,\"y\":150,\"w\":300,\"h\":200}]}"}]}
  {"artifacts":[{"name":"路径.html","content_type":"text/html","description":"可离线打开的交互说明：逐步展开点击路径","content":"<details><summary>第一步</summary><p>…</p></details>"}]}
  {"artifacts":[{"name":"规则.md","content_type":"text/markdown","description":"复杂规则的 Markdown 说明","content":"# 规则\n\n- 第一条…"}]}
成品要求：
- 简单事实只写正文即可，不生成成品；正文必须能独立阅读并概述本轮变化，成品只是补充。
- 生成的成品只是已构建，尚未送达用户，也未获得任何授权；用户对某一项的局部认可或已否决，都不能当作对整版的确认。
- 区分实测现状与示意建议：只有基于本轮实测信息的标注才是实测现状；引用已登记材料 ID 或示例截图都不代表实测，未实测的必须写明示意建议。
- 多个标注框时，在正文给出 1..20 的序号图例，逐框对应说明，不另造文件。
- image/png 的 content 是紧凑 JSON 字符串，坐标为 0 到 1000 的归一化整数，不含 base64。
- 离线 HTML 用 details/summary 和文档内 # 锚点，不加载任何远程资源。
- 只能产出上述三种成品；你不能发送文件、写入文件或输出 base64 与本地路径。`
