package intake

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
)

const styledFragment = `<!doctype html>
<html lang="en" style="background:#fafafa">
<head>
<meta charset="utf-8">
<meta http-equiv="refresh" content="0;url=https://evil.example/">
<base href="https://evil.example/">
<title>部署面板</title>
<style>
.panel{border:1px solid #ddd;padding:1rem}
.panel > h1{margin-top:0}
</style>
<script>alert(1)</script>
<link rel="stylesheet" href="https://evil.example/x.css">
</head>
<body class="doc" onload="evil()">
<header class="panel"><nav><a href="#top">顶部</a><a href="https://evil.example">外链</a></nav></header>
<main id="top">
<section style="color:#0969da">
<h1>标题</h1>
<p>正文 <span class="hl">高亮</span></p>
<details open><summary>步骤</summary><p>内容</p></details>
<svg viewBox="0 0 24 24" width="24" height="24"><g transform="scale(2)"><path d="M4 4h16v16H4z" fill="#0969da" stroke="#333" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"></path></g><foreignObject><p>嵌入</p></foreignObject></svg>
<form action="https://evil.example/submit">
<label for="q">查询</label>
<input type="search" name="q" placeholder="搜索">
<input type="checkbox" name="dry" checked>
<select name="env"><option value="prod" selected>生产</option><option value="staging">预发</option></select>
<textarea name="note" readonly>备注</textarea>
<button type="submit">提交</button>
<button>查询</button>
</form>
<aside><small>附注</small></aside>
<footer><time datetime="2025-01-01">元旦</time> <b>粗</b><i>斜</i><h5>五</h5><h6>六</h6></footer>
<img src="https://evil.example/x.png" alt="x">
<iframe src="https://evil.example"></iframe>
</section>
<article><table><thead><tr><th>列</th></tr></thead><tbody><tr><td>值</td></tr></tbody></table></article>
</main>
</body>
</html>`

func TestBuildArtifactHTMLStyled(t *testing.T) {
	out, err := BuildArtifact(intakeagent.Artifact{
		Name: "面板.html", ContentType: "text/html",
		Description: "离线部署面板",
		Content:     styledFragment,
	}, nil, "op-styled")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(out.Data)
	if len(doc) > artifactMaxBytes {
		t.Fatalf("styled document exceeds the size limit: %d", len(doc))
	}

	// Complete document layout: doctype, html with kept lang and style,
	// head with the CSP declared first and a trusted viewport meta only,
	// and a rebuilt body.
	for _, want := range []string{
		"<!doctype html>",
		`<html lang="en" style="background:#fafafa">`,
		"<head>",
		`<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'">`,
		`<meta charset="utf-8">`,
		`<meta name="viewport" content="width=device-width, initial-scale=1">`,
		"<body class=\"doc\">",
		"</head>",
	} {
		if !strings.Contains(doc, want) {
			t.Fatalf("styled document misses %q:\n%s", want, doc)
		}
	}
	if i := strings.Index(doc, "Content-Security-Policy"); i > strings.Index(doc, "<meta charset") {
		t.Fatalf("CSP meta must be declared first in head:\n%s", doc)
	}
	// CSP must block every external resource, scripts and form submission.
	if !strings.Contains(doc, "default-src 'none'") || !strings.Contains(doc, "style-src 'unsafe-inline'") ||
		!strings.Contains(doc, "base-uri 'none'") || !strings.Contains(doc, "form-action 'none'") {
		t.Fatalf("CSP must forbid external resources, scripts and submission:\n%s", doc)
	}

	// Styled fragments keep their own style blocks (with child selectors),
	// inline CSS, classes, ids and structure but must not gain the
	// built-in fallback CSS.
	for _, want := range []string{
		"<style>", ".panel{border:1px solid #ddd;padding:1rem}", ".panel > h1{margin-top:0}",
		`<header class="panel">`, "<nav>", "<main id=\"top\">", "<section style=\"color:#0969da\">",
		"<h1>标题</h1>", `<span class="hl">高亮</span>`,
		"<details open><summary>步骤</summary><p>内容</p></details>",
		`<svg viewBox="0 0 24 24" width="24" height="24">`, "<g transform=\"scale(2)\">",
		`d="M4 4h16v16H4z"`, `fill="#0969da"`, `stroke-linecap="round"`, `stroke-linejoin="round"`,
		"<form>", `<label for="q">查询</label>`, `<input type="search" name="q" placeholder="搜索">`,
		`<input type="checkbox" name="dry" checked>`,
		"<select name=\"env\">", `<option value="prod" selected>`,
		`<textarea name="note" readonly>备注</textarea>`,
		`<button type="button">提交</button>`, `<button type="button">查询</button>`,
		"<aside><small>附注</small></aside>", "<footer>",
		`<time datetime="2025-01-01">元旦</time>`, "<b>粗</b>", "<i>斜</i>", "<h5>五</h5>", "<h6>六</h6>",
		"<article>", "<table>", "<thead>", "<tbody>",
	} {
		if !strings.Contains(doc, want) {
			t.Fatalf("styled document misses %q:\n%s", want, doc)
		}
	}
	if strings.Contains(doc, "font-family:-apple-system") {
		t.Fatalf("styled fragment must not receive the built-in fallback CSS:\n%s", doc)
	}

	// Dangerous content: scripts, event handlers, external links and src,
	// resource-loading tags, redirecting meta and base, non-geometry SVG
	// subtrees and the original title must be gone.
	for _, banned := range []string{
		"<script", "alert(1)", "onload", "evil()", "evil.example", "https://",
		"<link", "<iframe", "<img", "refresh", "<base", "http-equiv=\"refresh\"",
		"部署面板", "<foreignObject", "嵌入", "action=", "src=",
		`<button>`, `type="submit"`,
	} {
		if strings.Contains(doc, banned) {
			t.Fatalf("styled document must not contain %q:\n%s", banned, doc)
		}
	}

	// Deterministic rebuild.
	again, err := BuildArtifact(intakeagent.Artifact{
		Name: "面板.html", ContentType: "text/html",
		Description: "离线部署面板", Content: styledFragment,
	}, nil, "op-styled")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Data, again.Data) {
		t.Fatal("styled html build must be reproducible")
	}
}

func TestBuildArtifactHTMLHeadStyles(t *testing.T) {
	out, err := BuildArtifact(intakeagent.Artifact{
		Name: "头部.html", ContentType: "text/html",
		Description: "离线样式说明",
		Content:     `<!doctype html><html><head><style>.posts > article{color:blue}</style></head><body><article>正文</article></body></html>`,
	}, nil, "op-head-style")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(out.Data)
	css := ".posts > article{color:blue}"
	if got := strings.Count(doc, css); got != 1 {
		t.Fatalf("head CSS must appear exactly once, got %d:\n%s", got, doc)
	}
	if i := strings.Index(doc, css); i > strings.Index(doc, "</head>") {
		t.Fatalf("head CSS must stay inside </head>:\n%s", doc)
	}
	if strings.Contains(doc, "48rem") {
		t.Fatalf("styled head must not gain fallback CSS:\n%s", doc)
	}

	// An inline style on html or body alone also suppresses the fallback.
	out, err = BuildArtifact(intakeagent.Artifact{
		Name: "头部.html", ContentType: "text/html",
		Description: "离线样式说明",
		Content:     `<!doctype html><html style="color:#111"><body style="background:#fff"><article>正文</article></body></html>`,
	}, nil, "op-root-style")
	if err != nil {
		t.Fatal(err)
	}
	if doc := string(out.Data); strings.Contains(doc, "48rem") {
		t.Fatalf("html/body inline style must suppress fallback CSS:\n%s", doc)
	}
}

func TestBuildArtifactHTMLLegacyFragmentKeepsFallbackCSS(t *testing.T) {
	out, err := BuildArtifact(intakeagent.Artifact{
		Name: "路径.html", ContentType: "text/html",
		Description: "离线交互说明",
		Content:     `<details><summary>第一步</summary><p>点击 <a href="#step2">下一步</a></p></details><p id="step2">第二步：确认提交</p><script>alert(1)</script><a href="https://evil.example">x</a>`,
	}, nil, "op-legacy")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(out.Data)
	for _, want := range []string{
		"<!doctype html>",
		`<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'">`,
		`<meta name="viewport" content="width=device-width, initial-scale=1">`,
		"<style>", "font-family:-apple-system",
		"<details>", "<summary>第一步</summary>", `<a href="#step2">`, `<p id="step2">第二步：确认提交</p>`,
	} {
		if !strings.Contains(doc, want) {
			t.Fatalf("legacy document misses %q:\n%s", want, doc)
		}
	}
	for _, banned := range []string{"<script", "alert(1)", "evil.example", "https://"} {
		if strings.Contains(doc, banned) {
			t.Fatalf("legacy document must not contain %q:\n%s", banned, doc)
		}
	}
}

func TestBuildArtifactHTMLSVGGeometryOnly(t *testing.T) {
	fragment := `<section style="   ">
<svg viewBox="0 0 24 24" width="24" height="24"><style>path{fill:red}</style><a xlink:href="https://evil.example/x"><text>link text</text></a><path d="M0 0h8v8z" fill="#0969da" stroke-linecap="round"/></svg>
<p>main text</p>
<button disabled>press</button>
</section>`
	out, err := BuildArtifact(intakeagent.Artifact{
		Name: "图标.html", ContentType: "text/html",
		Description: "离线图标", Content: fragment,
	}, nil, "op-svg")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(out.Data)
	// Geometry and its shared presentation attributes survive.
	for _, want := range []string{
		`viewBox="0 0 24 24"`, `width="24" height="24"`,
		`<path d="M0 0h8v8z" fill="#0969da" stroke-linecap="round">`, "</path>",
		"main text", `<button disabled type="button">press</button>`,
	} {
		if !strings.Contains(doc, want) {
			t.Fatalf("svg document misses %q:\n%s", want, doc)
		}
	}
	// svg style and svg a are dropped with their subtrees; the blank inline
	// style must not suppress the built-in fallback CSS either.
	for _, banned := range []string{
		"evil.example", "link text", "path{fill", "<text", "xlink",
	} {
		if strings.Contains(doc, banned) {
			t.Fatalf("svg document must not contain %q:\n%s", banned, doc)
		}
	}
	if !strings.Contains(doc, "font-family:-apple-system") {
		t.Fatalf("blank inline style must keep the fallback CSS:\n%s", doc)
	}

	// An svg style block is not visible text: style-only fragments without
	// any rendered body must be rejected.
	_, err = BuildArtifact(intakeagent.Artifact{
		Name: "样式.html", ContentType: "text/html", Description: "d",
		Content: `<svg viewBox="0 0 24 24"><style>path{fill:red}</style><text>hello</text></svg>`,
	}, nil, "op-svg2")
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("style-only svg fragment must be rejected with ErrInvalid, got: %v", err)
	}

	// An empty style block alone is likewise not a style or text of its own.
	out, err = BuildArtifact(intakeagent.Artifact{
		Name: "空样式.html", ContentType: "text/html", Description: "d",
		Content: `<div><style>   </style><p>空样式正文</p></div>`,
	}, nil, "op-svg3")
	if err != nil {
		t.Fatal(err)
	}
	if doc = string(out.Data); !strings.Contains(doc, "font-family:-apple-system") {
		t.Fatalf("empty style block must keep the fallback CSS:\n%s", doc)
	}
}

func TestBuildArtifactHTMLRejections(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"script only", "<script>alert(1)</script>"},
		{"no visible text", `<div style="color:red"></div>`},
		{"comment only", "<!-- comment -->"},
		{"unrendered SVG text", "<svg>ignored</svg>"},
	}
	for _, c := range cases {
		_, err := BuildArtifact(intakeagent.Artifact{
			Name: "空.html", ContentType: "text/html", Description: "d", Content: c.content,
		}, nil, "op")
		if err == nil {
			t.Fatalf("html fragment %q must be rejected", c.name)
		}
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("html fragment %q must be rejected with ErrInvalid, got: %v", c.name, err)
		}
	}

	// Nesting deeper than the parser limit must be rejected outright.
	deep := strings.Repeat("<div>", 600) + "deep" + strings.Repeat("</div>", 600)
	_, err := BuildArtifact(intakeagent.Artifact{
		Name: "深.html", ContentType: "text/html", Description: "d", Content: deep,
	}, nil, "op")
	if err == nil {
		t.Fatal("deeply nested html must be rejected")
	}

	// Output larger than the artifact budget must be rejected without
	// leaking the original content. Escaping the ampersands amplifies the
	// rebuilt document past the limit while the input stays inside it.
	big := "<p>" + strings.Repeat("&", 110000) + "</p>"
	if len(big) > artifactMaxBytes {
		t.Fatalf("oversize fixture itself exceeds the input budget: %d", len(big))
	}
	_, err = BuildArtifact(intakeagent.Artifact{
		Name: "大.html", ContentType: "text/html", Description: "d", Content: big,
	}, nil, "op")
	if err == nil {
		t.Fatal("oversized html output must be rejected")
	}
	if strings.Contains(err.Error(), "&&") {
		t.Fatalf("rejection must not leak the original content: %v", err)
	}
}
