// tui_cursor_test.go: 第 1 页行光标相关的 v1 行为 (锁列 / R 重置并发上限 / 显示名列)。

package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 供应商表首列是调度单元名 (§6 第 1 行): 该供应商有多把 api_key 时写显示名
// provider-1(key-1), 供应商与 api_key 各上各的专属色; 只有一把 key 时只写供应商名;
// 没有显示名时退回表键。
func TestUpstreamRowDisplayName(t *testing.T) {
	m := newTUIModel("cfg")
	m.cols = 120
	cand := candView{ID: "p1/k1", Provider: "p1", Key: "k1", ProviderDisp: "provider-1",
		KeyDisp: "key-1", SoftCap: 2, KeyCount: 2}
	m.pulse.Cands = []candView{cand}
	_ = m.draw() // 画一帧才有专属色

	row := m.upstreamRow(cand, nil)
	want := m.upColors["p1"] + "provider-1" + tuiReset + "(" + m.keyColors["k1"] + "key-1" + tuiReset + ")"
	if row[0] != want {
		t.Errorf("首列应为显示名 %q, 得到 %q", want, row[0])
	}
	plain := candView{ID: "p1/k1", Provider: "p1", Key: "k1", SoftCap: 2, KeyCount: 2}
	got := m.upstreamRow(plain, nil)[0]
	wantPlain := m.upColors["p1"] + "p1" + tuiReset + "(" + m.keyColors["k1"] + "k1" + tuiReset + ")"
	if got != wantPlain {
		t.Errorf("没有显示名时应退回表键 %q, 得到 %q", wantPlain, got)
	}
	// 单 key 的供应商: 省略 key, 只剩供应商名 (带供应商专属色)。
	single := candView{ID: "p2/k3", Provider: "p2", Key: "k3", SoftCap: 1, KeyCount: 1}
	if got, want := m.upstreamRow(single, nil)[0], m.paintProv("p2"); got != want {
		t.Errorf("单 key 的供应商应只写供应商名 %q, 得到 %q", want, got)
	}
	// 老对端没给 key_count (0): 不知道有几把 key, 保留 key, 与升级前一致。
	old := candView{ID: "p2/k3", Provider: "p2", Key: "k3", SoftCap: 1}
	if got, want := m.upstreamRow(old, nil)[0], m.schedCell("p2", "k3"); got != want {
		t.Errorf("没有 key_count 时应保留 key %q, 得到 %q", want, got)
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
