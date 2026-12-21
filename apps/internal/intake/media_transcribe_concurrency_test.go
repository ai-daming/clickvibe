package intake

import (
	"encoding/json"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// TestHandlerConcurrentTranscriberConfigIsolation 回归候选 530cf13f 的并发
// 崩溃（fatal error: concurrent map writes，栈 registerMediaReaders ←
// setSpeechTranscriber ← intake.Handler）：此前每次 Handler 调用都按转写配
// 置改写全局读取器注册与全局转写器，两个 goroutine 同时进 Handler 即并发
// 写 map。现在片段读取器只在 init 注册一次、进程内只读，转写后端随
// Handler 实例显式传递。本测试并发构造不同配置的 Handler、并发用不同转写
// 后端读取同一语音材料，在 -race 下验证无数据竞争，且各配置互不串扰：
// 每个轮次的信封只带自己的后端版本，派生键互不覆盖；全局注册不变。
func TestHandlerConcurrentTranscriberConfigIsolation(t *testing.T) {
	audio := twoUtteranceOpus(t)

	before := map[string]string{}
	for k, r := range materialSegment {
		before[k] = r.Version
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// 并发 Handler 装配：有转写配置与无配置交替，此前此处在
			// -race 下即触发并发写注册。
			_ = Handler(Config{Transcribe: []string{"cat"}}, "tok")
			_ = Handler(Config{}, "tok")

			// 同一材料、两个不同后端并发读取：各轮次信封只带自己的
			// 后端版本，派生键不同互不覆盖，后端缺失轮次如实记缺口。
			trA := &speechTranscriber{version: "stub-a", run: func([]byte) (string, error) { return "后端A文本", nil }}
			trB := &speechTranscriber{version: "stub-b", run: func([]byte) (string, error) { return "后端B文本", nil }}
			ta := speechTurn(audio, trA)
			tb := speechTurn(audio, trB)
			tn := speechTurn(audio, nil)
			textA := allText(t, ta.readLocated("a", json.RawMessage(`{"start":0,"end":2}`)))
			textB := allText(t, tb.readLocated("a", json.RawMessage(`{"start":0,"end":2}`)))
			textN := allText(t, tn.readLocated("a", json.RawMessage(`{"start":0,"end":2}`)))
			for _, pair := range [][2]string{{textA, "stub-a"}, {textB, "stub-b"}} {
				if !strings.Contains(pair[0], pair[1]) {
					t.Errorf("轮次信封缺本配置版本 %q:\n%s", pair[1], pair[0])
				}
			}
			for _, pair := range [][2]string{{textA, "后端B文本"}, {textB, "后端A文本"}, {textA, "stub-b"}, {textB, "stub-a"}} {
				if strings.Contains(pair[0], pair[1]) {
					t.Errorf("配置串扰：信封出现其他后端的内容 %q:\n%s", pair[1], pair[0])
				}
			}
			if !strings.Contains(textN, "无语音转写能力") {
				t.Errorf("无配置轮次应如实记缺口:\n%s", textN)
			}
		}(i)
	}
	wg.Wait()

	after := map[string]string{}
	for k, r := range materialSegment {
		after[k] = r.Version
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("Handler 装配不得改动全局读取器注册:\n前 %v\n后 %v", before, after)
	}
}
