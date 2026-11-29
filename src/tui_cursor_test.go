// tui_cursor_test.go: 第 1 页行光标相关的 v1 行为 (锁列 / R 重置并发上限 / 显示名列)。

package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 上游表首列是显示名 provider-1(key-1) (§6 第 1 行), 老对端没给 display 时退回表键。
func TestUpstreamRowDisplayName(t *testing.T) {
	m := newTUIModel("cfg")
	m.cols = 120
	cand := candView{ID: "p1/k1", Provider: "p1", Key: "k1", SoftCap: 2}
	m.pulse.Cands = []candView{cand}
	_ = m.draw() // 画一帧才有专属色

	cand.Display = "provider-1(key-1)"
	row := m.upstreamRow(cand, nil)
	if want := m.upColors[cand.ID] + "provider-1(key-1)" + tuiReset; row[0] != want {
		t.Errorf("首列应为显示名 %q, 得到 %q", want, row[0])
	}
	cand.Display = ""
	if got, want := m.upstreamRow(cand, nil)[0], m.upColors[cand.ID]+"p1/k1"+tuiReset; got != want {
		t.Errorf("没有显示名时应退回表键 %q, 得到 %q", want, got)
	}
}

// R 只在上游表行生效 (§6 按键表第 3 行): 按 provider / key 重置该调度单元的并发上限;
// 光标在模型行时不发请求, 也不写反馈。
func TestFlowCapResetKey(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.RawQuery)
		_, _ = w.Write([]byte(`{"provider":"p1","key":"k1","cap":2}`))
	}))
	defer srv.Close()

	m := flowFixture(t)
	m.stateURL = srv.URL
	m.pulse.Cands[0].Provider, m.pulse.Cands[0].Key = "p1", "k1"
	pending := []byte{}
	send := func() {
		if quit := m.handleKey('R', &pending); quit {
			t.Fatalf("不该退出")
		}
	}

	m.cur = flowCursor{table: 1, logical: "m1", up: "u1", model: "real-1"}
	send()
	if len(got) != 0 {
		t.Fatalf("光标在模型行时 R 不该发请求, 实为 %v", got)
	}
	if m.flowMsg != "" {
		t.Errorf("光标在模型行时 R 不该写反馈: %q", m.flowMsg)
	}

	m.cur = flowCursor{table: 0, up: "u1", name: true}
	send()
	if len(got) != 1 || got[0] != "key=k1&provider=p1" {
		t.Fatalf("R 应按 provider / key 发 POST /cap/reset, 实为 %v", got)
	}
	if !strings.Contains(m.flowMsg, "已重置") || !strings.Contains(m.flowMsg, "p1(k1)") {
		t.Errorf("成功应写反馈行 (带显示名): %q", m.flowMsg)
	}
}

// R 的键位提示只在上游表行出现; 没选行或在模型行时不显示。
func TestHintResetonUpstreamRow(t *testing.T) {
	m := flowFixture(t)
	m.cols = 200
	if got := m.hint(); strings.Contains(got, "R 重置并发") {
		t.Errorf("没选行时不该提示 R: %q", got)
	}
	m.cur = flowCursor{table: 1, logical: "m1", up: "u1", model: "real-1"}
	if got := m.hint(); strings.Contains(got, "R 重置并发") {
		t.Errorf("模型行不该提示 R: %q", got)
	}
	m.cur = flowCursor{table: 0, up: "u1", name: true}
	if got := m.hint(); !strings.Contains(got, "R 重置并发") {
		t.Errorf("上游表行应提示 R: %q", got)
	}
}
