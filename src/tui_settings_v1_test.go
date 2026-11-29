// tui_settings_v1_test.go: v1 配置下设置页三列的内容 —— 第 1 列只读的调度单元声明值,
// 第 2 / 3 列逻辑分组树。

package main

import (
	"strings"
	"testing"
	"time"
)

// 第 1 列: 调度单元区只读 (§6 第 6 行), 每个 (provider, key) 一行, 展示名后跟声明值
// rpm 与并发 (没写的写 "-", 不写列标题); 第 2 / 3 列: 逻辑分组树, 组名一行 + 成员各占
// 一行缩进, 标题跨两栏只画一次, 组数与候选条数写在标题里。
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
		"调度单元 (只读)", "p1(k1)  -  -", "p1(k2)  -  -", "p2      -  -",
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
	// 旧面板 (模型权重 / 优先级) 不再出现; 声明值也不再带 rpm= / 并发= 这种行内标签。
	for _, gone := range []string{"M 0", "priority=", "模型+组", "黑名单", "rpm=", "并发="} {
		if strings.Contains(plain, gone) {
			t.Errorf("v1 设置页不该再出现 %q:\n%s", gone, plain)
		}
	}
}

// 调度单元的三列各自对齐: 名称左对齐, 声明的 rpm 与并发右对齐 (同一列的最后一位对齐)。
func TestDrawSettingsUnitColumns(t *testing.T) {
	body := strings.NewReplacer(
		`"k1": {"env": "TOLLGATE_TUI_FIXTURE_KEY_1"}`,
		`"k1": {"env": "TOLLGATE_TUI_FIXTURE_KEY_1", "rpm_limit": 60, "concurrency": 8}`,
		`"k2": {"env": "TOLLGATE_TUI_FIXTURE_KEY_2"}`,
		`"k2": {"env": "TOLLGATE_TUI_FIXTURE_KEY_2", "rpm_limit": 5}`,
	).Replace(fixtureConfigJSON)
	cfg := writeFixture(t, body)
	m := newTUIModel(cfg)
	m.cols = 132
	m.prio = newTuiEditor(cfg)
	m.tab = tabSettings
	if !m.prio.usable() {
		t.Fatalf("编辑器装载失败: %v", m.prio.err)
	}
	m.prio.message, m.prio.msgAt = "", time.Time{}
	c := &tuiCanvas{cols: m.cols}
	m.drawSettings(c, 40)
	plain := stripANSI(c.b.String())
	// k1: 60 / 8; k2: 5 / -; k3 没写: - / -。数值右对齐 (两列各自最后一位对齐)。
	for _, want := range []string{
		"p1(k1)  60  8",
		"p1(k2)   5  -",
		"p2       -  -",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("调度单元列没对齐, 缺少 %q:\n%s", want, plain)
		}
	}
}

// 组名标题行用逻辑名专属色 (与第 1 页模型表分组标题同色), 成员行的供应商段与 api_key 段
// 各上各的专属色。
func TestDrawSettingsGroupColors(t *testing.T) {
	cfg := writeFixture(t, fixtureConfigJSON)
	m := settingsColorModel(t, cfg)
	c := &tuiCanvas{cols: m.cols}
	m.drawSettings(c, 40)
	raw := c.b.String()
	if name, col := "g2", m.logicalColors["g2"]; col == "" || !strings.Contains(raw, col+name+tuiReset) {
		t.Errorf("组名 %q 应带逻辑名专属色 %q", name, col)
	}
	prov, key := m.upColors["p1"], m.keyColors["k1"]
	if prov == "" || key == "" || !strings.Contains(raw, prov+"p1"+tuiReset+"("+key+"k1"+tuiReset+")") {
		t.Errorf("成员行的 供应商(key) 段没带两段专属色 (prov=%q key=%q)", prov, key)
	}
}

// 调度单元行与各页同一套配色: 供应商段与 api_key 段各取各的专属色; 单 key 的供应商只有
// 供应商色, 不出现 (key)。
func TestDrawSettingsUnitColors(t *testing.T) {
	cfg := writeFixture(t, fixtureConfigJSON)
	m := settingsColorModel(t, cfg)
	c := &tuiCanvas{cols: m.cols}
	m.drawSettings(c, 40)
	raw := c.b.String()
	prov, key := m.upColors["p1"], m.keyColors["k1"]
	want := tuiIndent + prov + "p1" + tuiReset + "(" + key + "k1" + tuiReset + ")"
	if prov == "" || key == "" || !strings.Contains(raw, want) {
		t.Errorf("调度单元行没带两段专属色 %q (prov=%q key=%q)", want, prov, key)
	}
	p2 := m.upColors["p2"]
	if p2 == "" || !strings.Contains(raw, tuiIndent+p2+"p2"+tuiReset) {
		t.Errorf("单 key 的调度单元应只带供应商色 %q", p2)
	}
}

// settingsColorModel 造一个第 3 页的模型, 并画一帧让供应商 / api_key 的专属色就位:
// 色按第 1 页供应商表的调度单元顺序分配, 所以先把 pulse.Cands 填成夹具里的三个调度单元。
func settingsColorModel(t *testing.T, cfg string) *tuiModel {
	t.Helper()
	m := newTUIModel(cfg)
	m.cols = 132
	m.prio = newTuiEditor(cfg)
	m.tab = tabSettings
	if !m.prio.usable() {
		t.Fatalf("编辑器装载失败: %v", m.prio.err)
	}
	m.prio.message, m.prio.msgAt = "", time.Time{}
	m.pulse.Cands = []candView{
		{ID: "p1/k1", Provider: "p1", Key: "k1", ProviderDisp: "p1", KeyDisp: "k1", KeyCount: 2, SoftCap: 1},
		{ID: "p1/k2", Provider: "p1", Key: "k2", ProviderDisp: "p1", KeyDisp: "k2", KeyCount: 2, SoftCap: 1},
		{ID: "p2/k3", Provider: "p2", Key: "k3", ProviderDisp: "p2", KeyDisp: "k3", KeyCount: 1, SoftCap: 1},
	}
	_ = m.draw() // 画一帧才有专属色
	return m
}
