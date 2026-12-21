package intake

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
)

func f32(v float64) *float64 { return &v }

// errText 返回工具级错误文本；期望成功而收到错误时直接失败。
func errText(t *testing.T, res modeltools.Result) string {
	t.Helper()
	if res.IsError {
		t.Fatalf("意外返回错误: %s", res.Content[0]["text"])
	}
	return res.Content[0]["text"]
}

func wantErr(t *testing.T, res modeltools.Result, substr string) {
	t.Helper()
	if !res.IsError {
		t.Fatalf("应返回错误，实际成功: %+v", res.Content)
	}
	if text := res.Content[0]["text"]; !strings.Contains(text, substr) {
		t.Fatalf("错误应包含 %q: %s", substr, text)
	}
}

func TestMaterialCategory(t *testing.T) {
	cases := map[string]string{
		"image/png": "image", "image/jpeg": "image", "image/webp": "image",
		"audio/mpeg": "audio", "audio/wav": "audio", "video/mp4": "video",
		"text/plain": "document", "text/markdown": "document", "text/csv": "document",
		"text/html": "document", "application/pdf": "document", "application/json": "document",
		"application/vnd.openxmlformats-officedocument.wordprocessingml.document": "document",
		"application/octet-stream": "", "": "",
	}
	for ct, want := range cases {
		if got := materialCategory(ct); got != want {
			t.Errorf("materialCategory(%q)=%q, want %q", ct, got, want)
		}
	}
}

func TestParseLocateRejectsUnknownFields(t *testing.T) {
	if _, err := parseLocate(json.RawMessage(`{"kind":"image"}`)); err == nil {
		t.Fatal("未知字段应被拒绝")
	}
	loc, err := parseLocate(json.RawMessage(`{"x":1,"y":2,"w":3,"h":4}`))
	if err != nil {
		t.Fatalf("合法定位被拒绝: %v", err)
	}
	if loc.X != 1 || loc.W != 3 || loc.H != 4 {
		t.Fatalf("字段值错误: %+v", loc)
	}
}

func TestValidateLocate(t *testing.T) {
	cases := []struct {
		cat    string
		loc    materialLocate
		wantOK bool
	}{
		{"image", materialLocate{X: 1, Y: 2, W: 3, H: 4}, true},
		{"image", materialLocate{X: 1, Y: 2}, false},             // 缺 w/h
		{"image", materialLocate{X: 1, Y: 2, W: 0, H: 4}, false}, // w<=0
		{"image", materialLocate{X: -1, Y: 0, W: 3, H: 4}, false},
		{"image", materialLocate{X: 1, Y: 2, W: 3, H: 4, Page: 1}, false},
		{"audio", materialLocate{Start: f32(1.5)}, true},
		{"audio", materialLocate{}, false},
		{"audio", materialLocate{Start: f32(2), End: f32(1)}, false},
		{"audio", materialLocate{Start: f32(-1)}, false},
		{"audio", materialLocate{Start: f32(1), Page: 2}, false},
		{"video", materialLocate{Start: f32(0), End: f32(5)}, true},
		{"document", materialLocate{Page: 2}, true},
		{"document", materialLocate{Section: "背景"}, true},
		{"document", materialLocate{Lines: "10-40"}, true},
		{"document", materialLocate{Sheet: "Sheet1", Cells: "A1:B9"}, true},
		{"document", materialLocate{}, false},
		{"document", materialLocate{Sheet: "Sheet1"}, false},        // 缺 cells
		{"document", materialLocate{Cells: "A1"}, false},            // 缺 sheet
		{"document", materialLocate{Page: 1, Lines: "1"}, false},    // 混用
		{"document", materialLocate{Page: 1, Start: f32(1)}, false}, // 跨类字段
	}
	for _, c := range cases {
		msg := validateLocate(c.cat, c.loc)
		if c.wantOK && msg != "" {
			t.Errorf("validateLocate(%s,%+v) 意外拒绝: %s", c.cat, c.loc, msg)
		}
		if !c.wantOK && msg == "" {
			t.Errorf("validateLocate(%s,%+v) 应拒绝", c.cat, c.loc)
		}

	}
}

func TestLocateKeyAndCacheKey(t *testing.T) {
	if k := locateKey(materialLocate{X: 1, Y: 2, W: 3, H: 4}); k != "region(1,2,3,4)" {
		t.Errorf("region key: %q", k)
	}
	if k := locateKey(materialLocate{Start: f32(1.5), End: f32(4)}); k != "time(1.5–4 秒)" {
		t.Errorf("time key: %q", k)
	}
	if k := locateKey(materialLocate{Start: f32(2)}); k != "time(2 秒–末尾)" {
		t.Errorf("open time key: %q", k)
	}
	if k := locateKey(materialLocate{Page: 3}); k != "page(3)" {
		t.Errorf("page key: %q", k)
	}
	if k := locateKey(materialLocate{Lines: "10-40"}); k != "lines(10-40)" {
		t.Errorf("lines key: %q", k)
	}
	if k := locateKey(materialLocate{Sheet: "S", Cells: "A1"}); k != "sheet(S!A1)" {
		t.Errorf("sheet key: %q", k)
	}
	a := derivationCacheKey("image", "v1", "k", "fp")
	b := derivationCacheKey("image", "v2", "k", "fp")
	if a == b {
		t.Error("解析器版本不同缓存键必须不同")
	}
}

// stubSegment 临时替换类别读取器，测试结束后恢复原注册，避免污染
// 全局注册表影响后续测试。
func stubSegment(t *testing.T, cat string, r segmentReader) {
	t.Helper()
	orig, had := materialSegment[cat]
	materialSegment[cat] = r
	t.Cleanup(func() {
		if had {
			materialSegment[cat] = orig
		} else {
			delete(materialSegment, cat)
		}
	})
}

func TestReadLocatedUnknownCategory(t *testing.T) {
	turn := &materialTurn{inputs: map[string]Attachment{"x": {ID: "x", Name: "bin", ContentType: "application/octet-stream", Size: 1}},
		readFile: func(a Attachment) ([]byte, error) { return []byte{0}, nil }}
	wantErr(t, turn.readLocated("x", json.RawMessage(`{}`)), "不支持定位读取")
}

func TestReadLocatedNoReaderReportsCapabilityGap(t *testing.T) {
	// 媒体与文档读取器注册后，内置类别均已有实现；此路径作为防御性
	// 兜底保留，测试直接摘除一个类别验证缺口如实透传。
	orig, had := materialSegment["audio"]
	delete(materialSegment, "audio")
	defer func() {
		if had {
			materialSegment["audio"] = orig
		}
	}()
	turn := &materialTurn{inputs: map[string]Attachment{"a": {ID: "a", Name: "clip.wav", ContentType: "audio/wav", Size: 4}},
		readFile: func(Attachment) ([]byte, error) { return []byte("RIFF"), nil }}
	text := errText(t, turn.readLocated("a", json.RawMessage(`{"start":1}`)))
	if !strings.Contains(text, "暂无该类片段解析能力") || !strings.Contains(text, locateFields["audio"]) {
		t.Fatalf("应如实说明能力缺口: %q", text)
	}
}

func TestReadLocatedValidatesBeforeReading(t *testing.T) {
	calls := 0
	turn := &materialTurn{inputs: map[string]Attachment{"a": {ID: "a", ContentType: "audio/wav", Size: 4}},
		readFile: func(Attachment) ([]byte, error) { calls++; return nil, nil }}
	wantErr(t, turn.readLocated("a", json.RawMessage(`{"page":1}`)), "定位支持字段")
	if calls != 0 {
		t.Fatalf("校验失败不应读取文件，读取 %d 次", calls)
	}
}

func TestReadLocatedDispatchesAndEnvelopes(t *testing.T) {
	calls := 0
	stubSegment(t, "document", segmentReader{Version: "test-1", Read: func(a Attachment, loc materialLocate, _ *speechTranscriber) (locateResult, error) {
		calls++
		if loc.Page != 2 {
			t.Errorf("定位未透传: %+v", loc)
		}
		return locateResult{Covered: "第 2/5 页", Text: "页面内容"}, nil
	}})
	turn := &materialTurn{inputs: map[string]Attachment{"d": {ID: "d", Name: "r.pdf", ContentType: "application/pdf", Size: 9}},
		readFile: func(Attachment) ([]byte, error) { return []byte("%PDF-data"), nil }}
	text := errText(t, turn.readLocated("d", json.RawMessage(`{"page":2}`)))
	for _, want := range []string{"材料 d《r.pdf》", "application/pdf", "page(2)", "第 2/5 页", "页面内容"} {
		if !strings.Contains(text, want) {
			t.Fatalf("信封缺少 %q:\n%s", want, text)
		}
	}
	// 同材料同定位第二次直接复用派生结果，不重复解析。
	_ = turn.readLocated("d", json.RawMessage(`{"page":2}`))
	if calls != 1 {
		t.Fatalf("派生应复用，解析器被调用 %d 次", calls)
	}
}

func TestReadLocatedCacheInvalidatedByVersionAndContent(t *testing.T) {
	calls := 0
	stubSegment(t, "document", segmentReader{Version: "test-1", Read: func(_ Attachment, _ materialLocate, _ *speechTranscriber) (locateResult, error) {
		calls++
		return locateResult{Text: "x"}, nil
	}})
	data := []byte("v1")
	turn := &materialTurn{inputs: map[string]Attachment{"d": {ID: "d", ContentType: "text/plain", Size: 2}},
		readFile: func(Attachment) ([]byte, error) { return data, nil }}
	_ = turn.readLocated("d", json.RawMessage(`{"lines":"1"}`))
	// 解析器版本变化：重算。
	stubSegment(t, "document", segmentReader{Version: "test-2", Read: materialSegment["document"].Read})
	_ = turn.readLocated("d", json.RawMessage(`{"lines":"1"}`))
	// 材料内容更正：重算。
	data = []byte("v2corrected")
	_ = turn.readLocated("d", json.RawMessage(`{"lines":"1"}`))
	// 不同定位：重算。
	_ = turn.readLocated("d", json.RawMessage(`{"lines":"2"}`))
	if calls != 4 {
		t.Fatalf("版本/内容/定位任一变化都应重算，实际调用 %d 次", calls)
	}
}

func TestReadLocatedImageContent(t *testing.T) {
	stubSegment(t, "image", segmentReader{Version: "test-1", Read: func(a Attachment, loc materialLocate, _ *speechTranscriber) (locateResult, error) {
		return locateResult{Covered: "裁剪 120,80,300,200", Images: []locateImage{{Data: []byte("png"), Mime: "image/png", Note: "裁剪区域"}}}, nil
	}})
	turn := &materialTurn{inputs: map[string]Attachment{"p": {ID: "p", Name: "shot.png", ContentType: "image/png", Size: 3}},
		readFile: func(Attachment) ([]byte, error) { return []byte("abc"), nil }}
	res := turn.readLocated("p", json.RawMessage(`{"x":120,"y":80,"w":300,"h":200}`))
	if res.IsError {
		t.Fatalf("图片定位失败: %s", res.Content[0]["text"])
	}
	if len(res.Content) != 2 || res.Content[0]["type"] != "image" || res.Content[0]["data"] == "" {
		t.Fatalf("应返回图像内容+信封: %+v", res.Content)
	}
	if !strings.Contains(res.Content[1]["text"], "裁剪 120,80,300,200") {
		t.Fatalf("信封应带实际覆盖: %q", res.Content[1]["text"])
	}
}

func TestReadLocatedReaderErrorPassthrough(t *testing.T) {
	stubSegment(t, "audio", segmentReader{Version: "test-1", Read: func(_ Attachment, _ materialLocate, _ *speechTranscriber) (locateResult, error) {
		return locateResult{}, errTestDecode
	}})
	turn := &materialTurn{inputs: map[string]Attachment{"a": {ID: "a", ContentType: "audio/mpeg", Size: 1}},
		readFile: func(Attachment) ([]byte, error) { return []byte("x"), nil }}
	res := turn.readLocated("a", json.RawMessage(`{"start":0}`))
	if !res.IsError || !strings.Contains(res.Content[0]["text"], "mp3 无可用解码器") {
		t.Fatalf("读取器错误应透传脱敏原因: %+v", res.Content)
	}
}

var errTestDecode error = &decodeTestError{}

type decodeTestError struct{}

func (*decodeTestError) Error() string {
	return "解码失败：mp3 无可用解码器（未读范围：整段音频）"
}

func TestReadLocatedFetchFailureKeepsToolError(t *testing.T) {
	stubSegment(t, "document", segmentReader{Version: "test-1", Read: func(_ Attachment, _ materialLocate, _ *speechTranscriber) (locateResult, error) {
		return locateResult{Text: "y"}, nil
	}})
	turn := &materialTurn{inputs: map[string]Attachment{"a": {ID: "a", ContentType: "text/plain", Size: 1}},
		readFile: func(Attachment) ([]byte, error) { return nil, errTestDecode }}
	res := turn.readLocated("a", json.RawMessage(`{"lines":"1"}`))
	if !res.IsError || !strings.Contains(res.Content[0]["text"], "未读范围") {
		t.Fatalf("原件读取失败应作为工具级错误返回，不中断轮次: %+v", res.Content)
	}
}

// 测试 locate 定义进工具列表且不带 locate 时保持旧读取行为。
func TestToolDefinitionKeepsLegacyRead(t *testing.T) {
	if !strings.Contains(readMaterialTool.Description, "locate") {
		t.Fatal("工具描述应说明 locate 定位读取")
	}
	var schema map[string]any
	if err := json.Unmarshal(readMaterialTool.Schema, &schema); err != nil {
		t.Fatalf("schema 无效: %v", err)
	}
	props := schema["properties"].(map[string]any)
	if _, ok := props["locate"]; !ok {
		t.Fatal("schema 应含 locate")
	}
	turn := &materialTurn{inputs: map[string]Attachment{"t": {ID: "t", Name: "n.txt", ContentType: "text/plain", Size: 5}},
		readFile: func(Attachment) ([]byte, error) { return []byte("hello"), nil }}
	res := turn.read("t")
	if len(res.Content) != 1 || res.Content[0]["text"] != "hello" {
		t.Fatalf("旧全量读取应保持原样: %+v", res)
	}
}
