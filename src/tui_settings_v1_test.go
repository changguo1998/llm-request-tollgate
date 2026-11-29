// tui_settings_v1_test.go: v1 配置下设置页三列的内容 —— 第 1 列只读的调度单元声明值,
// 第 2 / 3 列逻辑分组树。

package main

import (
	"strings"
	"testing"
	"time"
)

// 第 1 列: 供应商区换成只读的调度单元声明值 (每个 (provider, key) 一行, rpm_limit /
// concurrency 没写的写 "-"); 第 2 / 3 列: 逻辑分组树, 组名一行 + 成员各占一行缩进,
// 标题跨两栏只画一次, 组数与候选条数写在标题里。
func TestDrawSettingsV1Groups(t *testing.T) {
	cfg := writeFixture(t, fixtureConfigJSON)
	m := newTUIModel(cfg)
	m.cols = 132
	m.prio = newTuiEditor(cfg)
	m.tab = tabSettings
	e := m.prio
	if !e.usable() {
		t.Fatalf("编辑器装载失败: %v", e.err)
	}
	if len(e.units) != 3 {
		t.Fatalf("应列出 3 个调度单元 (p1 两把 key + p2 一把), 得到 %d: %+v", len(e.units), e.units)
	}
	e.message, e.msgAt = "", time.Time{}
	c := &tuiCanvas{cols: m.cols}
	m.drawSettings(c, 40)
	plain := stripANSI(c.b.String())
	for _, want := range []string{
		"调度单元 (只读)", "p1(k1)", "p1(k2)", "rpm=-", "并发=-",
		"逻辑分组 (过滤: -, 2 组 3 条候选)",
		"g1", "g2",
		"p1(k1)/m1", "p1(k2)/m2", // g1 的两条成员: 同一家两把 key, 带 (key)
		"p2/m1", // g2 的成员: 单 key 的供应商只写供应商名
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("设置页缺少 %q:\n%s", want, plain)
		}
	}
	// 跨两栏一个标题: 只出现一次。
	if n := strings.Count(plain, "逻辑分组"); n != 1 {
		t.Errorf("逻辑分组标题应只画一次, 实际 %d 次", n)
	}
	// 旧面板 (模型权重 / 优先级) 不再出现。
	for _, gone := range []string{"M 0", "priority=", "模型+组", "黑名单"} {
		if strings.Contains(plain, gone) {
			t.Errorf("v1 设置页不该再出现 %q:\n%s", gone, plain)
		}
	}
}

// 组名标题行用逻辑名专属色 (与第 1 页模型表分组标题同色), 成员行的供应商段与 api_key 段
// 各上各的专属色。
func TestDrawSettingsGroupColors(t *testing.T) {
	cfg := writeFixture(t, fixtureConfigJSON)
	m := newTUIModel(cfg)
	m.cols = 132
	m.prio = newTuiEditor(cfg)
	m.tab = tabSettings
	m.prio.message, m.prio.msgAt = "", time.Time{}
	_ = m.draw() // 画一帧才有供应商 / api_key 与逻辑名的专属色
	c := &tuiCanvas{cols: m.cols}
	m.drawSettings(c, 40)
	raw := c.b.String()
	if name, col := "g2", m.logicalColors["g2"]; col != "" && !strings.Contains(raw, col+name+tuiReset) {
		t.Errorf("组名 %q 应带逻辑名专属色 %q", name, col)
	}
	prov, key := m.upColors["p1"], m.keyColors["k1"]
	if prov != "" && !strings.Contains(raw, prov+"p1"+tuiReset+"("+key+"k1"+tuiReset+")") {
		t.Errorf("成员行的 供应商(key) 段没带两段专属色 (prov=%q key=%q)", prov, key)
	}
}
