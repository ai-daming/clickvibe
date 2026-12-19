package intake

// Adapted from the former daemon internal/intake/artifact_html.go.

import (
	"fmt"
	"html"
	"strings"

	htmlnode "golang.org/x/net/html"
)

// artifactHTMLCSP is the single Content-Security-Policy that every rebuilt
// document carries in head, declared before any other tag: no external
// resources at all, inline CSS only, no base or form submission.
const artifactHTMLCSP = "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'"

// artifactHTMLAllow whitelists rebuilt elements and, per element, the
// attributes copied over. id, class and style are allowed on every
// whitelisted element; href is restricted to fragment-internal anchors and
// every form of src is never copied.
var artifactHTMLAllow = map[string]map[string]bool{
	"p": {}, "br": {}, "hr": {}, "h1": {}, "h2": {}, "h3": {}, "h4": {},
	"h5": {}, "h6": {}, "ul": {}, "ol": {}, "li": {}, "strong": {},
	"b": {}, "em": {}, "i": {}, "small": {}, "code": {}, "pre": {},
	"blockquote": {}, "span": {}, "div": {}, "section": {}, "article": {},
	"aside": {}, "header": {}, "footer": {}, "nav": {}, "main": {},
	"label": {"for": true}, "time": {"datetime": true},
	"table": {}, "thead": {}, "tbody": {}, "tr": {}, "th": {}, "td": {},
	"details": {"open": true}, "summary": {},
	"a":     {"href": true},
	"style": {},
	"form":  {},
	"input": {"type": true, "name": true, "value": true, "placeholder": true,
		"checked": true, "disabled": true, "readonly": true},
	"select": {"name": true, "disabled": true},
	"option": {"value": true, "selected": true, "disabled": true},
	"textarea": {"name": true, "placeholder": true, "rows": true, "cols": true,
		"readonly": true, "disabled": true},
	"button": {"disabled": true},
}

// artifactSVGAllow whitelists the geometry-only SVG elements rebuilt in
// the svg namespace; any other svg-namespaced element, including style
// and a, is dropped with its whole subtree.
var artifactSVGAllow = map[string]map[string]bool{
	"svg":      {"viewBox": true, "width": true, "height": true},
	"g":        {},
	"path":     {"d": true},
	"rect":     {"x": true, "y": true, "width": true, "height": true, "rx": true, "ry": true},
	"circle":   {"cx": true, "cy": true, "r": true},
	"line":     {"x1": true, "y1": true, "x2": true, "y2": true},
	"polyline": {"points": true},
	"polygon":  {"points": true},
}

// artifactSVGGeometryAttrs are the presentation attributes every SVG
// element may carry.
var artifactSVGGeometryAttrs = map[string]bool{
	"fill": true, "stroke": true, "stroke-width": true,
	"stroke-linecap": true, "stroke-linejoin": true, "transform": true,
}

// artifactHTMLDangerous tags are dropped with their whole subtree: they
// carry scripts, event logic or externally loaded resources.
var artifactHTMLDangerous = map[string]bool{
	"script": true, "iframe": true, "object": true, "embed": true,
	"link": true, "meta": true, "base": true, "noscript": true,
	"template": true, "img": true, "video": true, "audio": true,
	"source": true, "track": true, "picture": true, "math": true,
	"frame": true, "frameset": true, "applet": true, "title": true,
}

// artifactHTMLBoolAttrs are serialized as bare names even without a value.
var artifactHTMLBoolAttrs = map[string]bool{
	"open": true, "selected": true, "checked": true, "disabled": true, "readonly": true,
}

// artifactHTMLInputTypes limits input to common display controls; every
// other type (submit, file, image, ...) is dropped.
var artifactHTMLInputTypes = map[string]bool{
	"text": true, "search": true, "checkbox": true, "radio": true,
	"password": true, "email": true, "number": true, "date": true,
	"time": true, "range": true, "color": true, "tel": true, "url": true,
	"hidden": true,
}

// buildInteractiveHTML rebuilds the model fragment from a whitelist using
// the real HTML5 parser (x/net/html), wrapping it in an offline,
// self-contained document whose head declares the CSP first and carries
// only the trusted charset, viewport and rebuilt style blocks. Style
// blocks, inline CSS, classes and ids survive; scripts, event handlers,
// non-# links and every src are dropped; forms render but cannot submit.
// A fragment without any style of its own keeps the built-in fallback CSS.
// Fragments that cannot be parsed, carry no visible text (including text
// inside SVG, which is never rendered), nest deeper than the renderer limit
// or rebuild past the size budget are rejected with a fixed errInvalidArtifact
// cause that never echoes the original content.
// The output is deterministic.
func buildInteractiveHTML(fragment string) ([]byte, error) {
	doc, err := htmlnode.Parse(strings.NewReader(fragment))
	if err != nil || artifactHTMLTooDeep(doc, 0) {
		return nil, fmt.Errorf("%w: html artifact fragment could not be parsed", errInvalidArtifact)
	}
	root := artifactHTMLFind(doc, "html")
	body := artifactHTMLFind(doc, "body")
	head := artifactHTMLFind(doc, "head")
	if body == nil {
		return nil, fmt.Errorf("%w: html artifact fragment could not be parsed", errInvalidArtifact)
	}
	if root == nil {
		root = doc
	}
	lang := "zh-CN"
	for _, a := range root.Attr {
		if a.Key == "lang" && strings.TrimSpace(a.Val) != "" {
			lang = a.Val
		}
	}
	r := &artifactHTMLBuilder{}
	r.renderChildren(body)
	if !r.hasText {
		return nil, fmt.Errorf("%w: html artifact fragment has no visible text", errInvalidArtifact)
	}
	var b strings.Builder
	b.WriteString(`<!doctype html>
<html lang="` + html.EscapeString(lang) + `"`)
	r.writeAttrs(&b, root)
	b.WriteString(`>
<head>
<meta http-equiv="Content-Security-Policy" content="` + artifactHTMLCSP + `">
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>ClickVibe 附件</title>
`)
	if head != nil {
		for c := head.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == htmlnode.ElementNode && c.Data == "style" && c.Namespace == "" &&
				strings.TrimSpace(artifactHTMLStyleText(c)) != "" {
				b.WriteString("<style")
				r.writeAttrs(&b, c)
				b.WriteString(">")
				b.WriteString(artifactHTMLStyleText(c))
				b.WriteString("</style>\n")
				r.hasStyle = true
			}
		}
	}
	// The fallback CSS is added only when neither the head styles, the
	// rebuilt body, nor the html/body elements carry any style of their own.
	if !r.hasStyle && strings.TrimSpace(artifactHTMLAttrValue(root, "style")) == "" &&
		strings.TrimSpace(artifactHTMLAttrValue(body, "style")) == "" {
		b.WriteString(artifactHTMLFallbackCSS)
	}
	b.WriteString("</head>\n")
	b.WriteString("<body")
	r.writeAttrs(&b, body)
	b.WriteString(">\n")
	b.WriteString(r.b.String())
	b.WriteString("\n</body>\n</html>")
	out := []byte(b.String())
	if len(out) > artifactMaxBytes {
		return nil, fmt.Errorf("%w: html artifact exceeds the size limit", errInvalidArtifact)
	}
	return out, nil
}

// Keep the 512-element limit of the original renderer on the standalone
// module's x/net version before rebuilding the tree.
func artifactHTMLTooDeep(node *htmlnode.Node, depth int) bool {
	if depth > 512 {
		return true
	}
	for c := node.FirstChild; c != nil; c = c.NextSibling {
		d := depth
		if c.Type == htmlnode.ElementNode {
			d++
		}
		if artifactHTMLTooDeep(c, d) {
			return true
		}
	}
	return false
}

// artifactHTMLFind returns the first descendant element with the tag.
func artifactHTMLFind(n *htmlnode.Node, tag string) *htmlnode.Node {
	if n.Type == htmlnode.ElementNode && n.Data == tag {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if hit := artifactHTMLFind(c, tag); hit != nil {
			return hit
		}
	}
	return nil
}

// artifactHTMLStyleText returns the raw CSS text of a style element.
func artifactHTMLStyleText(n *htmlnode.Node) string {
	var b strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == htmlnode.TextNode {
			b.WriteString(c.Data)
		}
	}
	return b.String()
}

// artifactHTMLBuilder accumulates the rebuilt body while tracking whether
// it produced visible text and any style of its own.
type artifactHTMLBuilder struct {
	b        strings.Builder
	hasText  bool
	hasStyle bool
}

// allowFor returns the attribute whitelist of one element: nil means the
// element is unknown and only its children are rebuilt, dropped means the
// whole subtree is discarded.
func (r *artifactHTMLBuilder) allowFor(n *htmlnode.Node) (allow map[string]bool, ok bool) {
	if artifactHTMLDangerous[n.Data] {
		return nil, false
	}
	if n.Namespace == "svg" {
		return artifactSVGAllow[n.Data], artifactSVGAllow[n.Data] != nil
	}
	if n.Namespace != "" {
		return nil, false
	}
	return artifactHTMLAllow[n.Data], true
}

// attrAllowed decides whether one attribute survives: the global
// attributes plus whatever the element's dictionary whitelists.
func (r *artifactHTMLBuilder) attrAllowed(n *htmlnode.Node, a htmlnode.Attribute, allow map[string]bool) bool {
	switch {
	case a.Key == "id" || a.Key == "class" || a.Key == "style":
		return true
	case n.Namespace == "svg" && artifactSVGGeometryAttrs[a.Key]:
		return true
	default:
		return allow[a.Key]
	}
}

// attrValueAllowed rejects attribute values that could reintroduce
// behaviour the whitelist forbids.
func attrValueAllowed(tag, key, val string) bool {
	if tag == "a" && key == "href" {
		return strings.HasPrefix(val, "#")
	}
	if tag == "input" && key == "type" {
		return artifactHTMLInputTypes[val]
	}
	return true
}

// writeAttrs serializes the whitelisted attributes of one element; button
// always gains an explicit non-submitting type.
func (r *artifactHTMLBuilder) writeAttrs(b *strings.Builder, n *htmlnode.Node) {
	allow, _ := r.allowFor(n)
	for _, a := range n.Attr {
		if a.Namespace != "" {
			continue
		}
		if !r.attrAllowed(n, a, allow) || !attrValueAllowed(n.Data, a.Key, a.Val) {
			continue
		}
		if a.Val == "" && !artifactHTMLBoolAttrs[a.Key] {
			continue
		}
		if a.Val == "" {
			b.WriteString(" " + a.Key)
			continue
		}
		b.WriteString(" " + a.Key + `="` + html.EscapeString(a.Val) + `"`)
	}
	if n.Data == "button" {
		b.WriteString(` type="button"`)
	}
}

// render writes the rebuilt node and tracks visible text and styles.
// buildInteractiveHTML already checked the tree depth.
func (r *artifactHTMLBuilder) render(n *htmlnode.Node) {
	switch n.Type {
	case htmlnode.TextNode:
		if n.Parent != nil && n.Parent.Namespace == "" && n.Parent.Data == "style" {
			r.b.WriteString(n.Data) // CSS stays raw; it cannot close the tag
			return
		}
		if n.Parent != nil && n.Parent.Namespace != "" {
			return // SVG text is not rendered
		}
		r.b.WriteString(html.EscapeString(n.Data))
		if strings.TrimSpace(n.Data) != "" {
			r.hasText = true
		}
		return
	case htmlnode.ElementNode:
		allow, ok := r.allowFor(n)
		if !ok {
			return // drop the subtree entirely
		}
		if n.Namespace == "" && n.Data == "style" && strings.TrimSpace(artifactHTMLStyleText(n)) != "" {
			r.hasStyle = true
		}
		if strings.TrimSpace(artifactHTMLAttrValue(n, "style")) != "" {
			r.hasStyle = true
		}
		if allow == nil {
			// Unknown HTML tags are rebuilt as their children only.
			r.renderChildren(n)
			return
		}
		r.b.WriteString("<" + n.Data)
		r.writeAttrs(&r.b, n)
		r.b.WriteString(">")
		r.renderChildren(n)
		if n.Data != "br" && n.Data != "hr" && n.Data != "input" {
			r.b.WriteString("</" + n.Data + ">")
		}
		return
	default:
		// comments, doctype and directives are dropped
		return
	}
}

func (r *artifactHTMLBuilder) renderChildren(n *htmlnode.Node) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		r.render(c)
	}
}

// artifactHTMLAttrValue returns one attribute value or the empty string.
func artifactHTMLAttrValue(n *htmlnode.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

// artifactHTMLFallbackCSS is the built-in stylesheet kept only for
// fragments that bring no styles of their own.
const artifactHTMLFallbackCSS = `<style>
body{font-family:-apple-system,"PingFang SC","Microsoft YaHei",sans-serif;margin:2rem auto;max-width:48rem;padding:0 1rem;line-height:1.6;color:#1f2328}
h1,h2,h3,h4{margin:1.2rem 0 .6rem}
a{color:#0969da}
pre,code{background:#f6f8fa;border-radius:4px;font-size:.95em}
pre{padding:.75rem;overflow:auto}
blockquote{border-left:3px solid #d0d7de;margin:0;padding-left:1rem;color:#57606a}
table{border-collapse:collapse}
th,td{border:1px solid #d0d7de;padding:.35rem .6rem}
details{border:1px solid #d0d7de;border-radius:6px;padding:.5rem .75rem;margin:.5rem 0}
summary{cursor:pointer;font-weight:600}
</style>
`
