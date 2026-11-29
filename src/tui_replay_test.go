// tui_replay_test.go: 日志回放的阶段词参数与引擎侧同一口径 (sem 写调度单元 供应商(api_key),
// freq 不带参数, queue 只写模型, switch 写 候选)。

package main

import (
	"testing"
	"time"
)

// 队列闸门行: sem(调度单元) → freq; 单 key 的供应商只写供应商名。
func TestReplayEventLabelsSingleKey(t *testing.T) {
	m := newTUIModel(writeFixture(t, fixtureConfigJSON)) // g2 = [u3] = p2(k3)/m1, p2 只有一把 key
	r := logRec{Req: 100, Logical: "g2", Upstream: "u3", Model: "m1", Queued: true}
	e, ok := m.replayEventOf(r, time.Now())
	if !ok {
		t.Fatal("排队行应还原成事件")
	}
	if want := "sem(p2)" + stageSep + "freq"; e.Msg != want {
		t.Errorf("排队事件应为 %q, 得到 %q", want, e.Msg)
	}
}

// 换候选行: switch(候选) —— 多 key 的供应商写 供应商(key)/模型。
func TestReplayEventLabelsMultiKey(t *testing.T) {
	m := newTUIModel(writeFixture(t, fixtureConfigJSON)) // g1 的 u2 = p1(k2)/m2, p1 有两把 key
	r := logRec{Req: 101, Logical: "g1", Upstream: "u2", Model: "m2", Fallbacks: 1}
	e, ok := m.replayEventOf(r, time.Now())
	if !ok {
		t.Fatal("换候选行应还原成事件")
	}
	if want := "switch(p1(k2)/m2)"; e.Msg != want {
		t.Errorf("换候选事件应为 %q, 得到 %q", want, e.Msg)
	}
}

// 配置里查不到的老候选: 退回 U 键与真实模型名, 不让文案空着。
func TestReplayEventLabelsUnknownCandidate(t *testing.T) {
	m := newTUIModel(writeFixture(t, fixtureConfigJSON))
	r := logRec{Req: 102, Logical: "gone", Upstream: "old-up", Model: "old-model", Queued: true}
	e, ok := m.replayEventOf(r, time.Now())
	if !ok {
		t.Fatal("排队行应还原成事件")
	}
	if want := "sem(old-up)" + stageSep + "freq"; e.Msg != want {
		t.Errorf("查不到候选时应退回 U 键 %q, 得到 %q", want, e.Msg)
	}
}
