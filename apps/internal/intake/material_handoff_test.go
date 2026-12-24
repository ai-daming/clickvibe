package intake

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestLocatorCitationsForms 锁定交接读取入口引用核对接受的记号形式。
func TestLocatorCitationsForms(t *testing.T) {
	cases := map[string]string{
		`{"lines":"10-40"}`:              "lines=10-40",
		`{"page":2}`:                     "page=2",
		`{"section":"登录"}`:               "section=登录",
		`{"sheet":"S1","cells":"A1:B2"}`: "sheet=S1!cells=A1:B2",
		`{"x":1,"y":2,"w":3,"h":4}`:      "x=1,y=2,w=3,h=4",
		`{"start":1.5,"end":9}`:          "start=1.5,end=9",
	}
	for raw, want := range cases {
		cites, err := LocatorCitations(json.RawMessage(raw))
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		ok := false
		for _, c := range cites {
			if strings.Contains(c, want) || c == want {
				ok = true
			}
		}
		if !ok {
			t.Fatalf("%s: citations %v miss %q", raw, cites, want)
		}
	}
	if _, err := LocatorCitations(nil); err == nil {
		t.Fatal("empty locate must not cite")
	}
}

// TestEvidenceContract 锁定交接读取入口的契约：不带定位拒绝、未知类别拒绝、
// 读取器缺失如实说明缺口。
func TestEvidenceContract(t *testing.T) {
	a := Attachment{ID: "m1", Name: "x.log", ContentType: "text/plain", Data: []byte("l1\nl2\n")}
	if _, _, err := Evidence(a, nil); err == nil {
		t.Fatal("no locate must be refused")
	}
	bin := Attachment{ID: "m2", ContentType: "application/octet-stream", Data: []byte{0}}
	if _, _, err := Evidence(bin, json.RawMessage(`{"lines":"1"}`)); err == nil {
		t.Fatal("uncategorized material must be refused")
	}
	// 未注册读取器：如实说明能力缺口，不伪造内容。
	save := materialSegment["document"]
	delete(materialSegment, "document")
	defer func() { materialSegment["document"] = save }()
	a2 := Attachment{ID: "m3", Name: "d.md", ContentType: "text/markdown", Data: []byte("# t\n")}
	text, imgs, err := Evidence(a2, json.RawMessage(`{"lines":"1"}`))
	if err != nil || imgs != nil || !strings.Contains(text, "暂无该类片段解析能力") {
		t.Fatalf("capability gap text=%q imgs=%v err=%v", text, imgs, err)
	}
}
