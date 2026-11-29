// tui_groups_test.go: 第 3 页逻辑分组树 —— 组树装载、光标只走成员行、组内调序、过滤与存盘。

package main

import (
	"os"
	"strings"
	"testing"
)

// 组树按配置建: 组名字典序, 组内按配置顺序; 光标落在第一条成员行上 (组名标题行不进光标)。
func TestLoadGroupsTree(t *testing.T) {
	e := newTuiEditor(writeFixture(t, fixtureConfigJSON))
	if !e.usable() {
		t.Fatalf("编辑器装载失败: %v", e.err)
	}
	if len(e.groups) != 2 || e.groups[0].name != "g1" || e.groups[1].name != "g2" {
		t.Fatalf("应有两个组 (g1/g2), 得到 %+v", e.groups)
	}
	if got := strings.Join(e.groups[0].members, ","); got != "u1,u2" {
		t.Errorf("g1 成员应按配置顺序 u1,u2, 得到 %q", got)
	}
	// lines: g1 标题 + 两条成员 + g2 标题 + 一条成员
	if len(e.lines) != 5 {
		t.Fatalf("应有 5 条显示行, 得到 %d: %+v", len(e.lines), e.lines)
	}
	gi, mi, ok := e.selMemberIdx()
	if !ok || e.groups[gi].name != "g1" || e.groups[gi].members[mi] != "u1" {
		t.Errorf("光标应落在 g1 的第一条成员上, 得到 group=%d member=%d ok=%v", gi, mi, ok)
	}
	// j / k 只在成员行之间走, G 到最后一条成员。
	e.moveGroupSel(1)
	if gi, mi, _ := e.selMemberIdx(); e.groups[gi].members[mi] != "u2" {
		t.Errorf("j 应走到 u2, 得到 %+v", e.lines[e.groupSel])
	}
	e.moveGroupSel(1)
	if gi, mi, _ := e.selMemberIdx(); e.groups[gi].name != "g2" || e.groups[gi].members[mi] != "u3" {
		t.Errorf("再按 j 应走到 g2 的成员 u3, 得到 %+v", e.lines[e.groupSel])
	}
	e.moveGroupSel(1) // 到底不动
	if gi, mi, _ := e.selMemberIdx(); e.groups[gi].members[mi] != "u3" {
		t.Errorf("越过末尾应停在最后一条成员, 得到 %+v", e.lines[e.groupSel])
	}
	e.jumpGroupSel(1 << 30)
	if gi, mi, _ := e.selMemberIdx(); e.groups[gi].members[mi] != "u3" {
		t.Errorf("G 应跳到末尾, 得到 %+v", e.lines[e.groupSel])
	}
	e.jumpGroupSel(0)
	if gi, mi, _ := e.selMemberIdx(); e.groups[gi].members[mi] != "u1" {
		t.Errorf("jump 0 应回到第一条成员, 得到 %+v", e.lines[e.groupSel])
	}
}

// 组内 +/- 调序: 上移靠近候选链首位; 到边界不动; 光标跟着被移动的那条成员走; 标脏。
func TestMoveMemberOrder(t *testing.T) {
	e := newTuiEditor(writeFixture(t, fixtureConfigJSON))
	if e.dirty {
		t.Fatal("刚装载不该标脏")
	}
	e.adjust(1) // 已经在第一位: 再上移没有动作
	if got := strings.Join(e.groups[0].members, ","); got != "u1,u2" || e.dirty {
		t.Fatalf("边界上移应无动作: %q dirty=%v", got, e.dirty)
	}
	e.moveGroupSel(1) // 光标到 u2
	e.adjust(1)       // u2 上移
	if got := strings.Join(e.groups[0].members, ","); got != "u2,u1" {
		t.Fatalf("u2 应上移到首位, 得到 %q", got)
	}
	if !e.dirty {
		t.Error("调序后应标脏")
	}
	if gi, mi, _ := e.selMemberIdx(); e.groups[gi].members[mi] != "u2" {
		t.Errorf("光标应跟着被移动的成员 (u2), 得到 %+v", e.lines[e.groupSel])
	}
	if !strings.Contains(e.message, "组 g1") || !strings.Contains(e.message, "第 1 位") {
		t.Errorf("应提示移到第几位: %q", e.message)
	}
	e.adjust(-1) // 再下移回原位
	if got := strings.Join(e.groups[0].members, ","); got != "u1,u2" {
		t.Fatalf("下移应回到 u1,u2, 得到 %q", got)
	}
	// 单成员的组: 没有可调的顺序, 只提示。
	e.moveGroupSel(1 << 30)
	e.dirty = false
	e.adjust(1)
	if !strings.Contains(e.message, "只有一条候选") {
		t.Errorf("单成员组应提示没有可调的顺序: %q", e.message)
	}
	if e.dirty {
		t.Error("单成员组调序不该标脏")
	}
}

// 过滤: 组名命中列全部成员, 否则只列命中的成员; 一个都不命中的组整组不列; c 清过滤。
func TestGroupFilter(t *testing.T) {
	e := newTuiEditor(writeFixture(t, fixtureConfigJSON))
	e.filter = "k2" // 只有 u2 (p1(k2)/m2) 命中
	e.rebuildLines()
	if len(e.lines) != 2 { // g1 标题 + 一条成员
		t.Fatalf("过滤 k2 应只剩 g1 与 u2, 得到 %d 行: %+v", len(e.lines), e.lines)
	}
	if gi, mi, ok := e.selMemberIdx(); !ok || e.groups[gi].members[mi] != "u2" {
		t.Errorf("光标应落到命中的成员上, 得到 %+v", e.lines[e.groupSel])
	}
	e.filter = "g2" // 组名命中: 列该组全部成员
	e.rebuildLines()
	if len(e.lines) != 2 {
		t.Fatalf("过滤 g2 应只剩 g2 与 u3, 得到 %d 行: %+v", len(e.lines), e.lines)
	}
	e.filter = "nope"
	e.rebuildLines()
	if len(e.lines) != 0 || e.groupSel != -1 {
		t.Fatalf("没有命中时不该有显示行与光标: lines=%+v sel=%d", e.lines, e.groupSel)
	}
	// c 清过滤 (经按键路径)。
	e.panelKey('c')
	if e.filter != "" || len(e.lines) != 5 {
		t.Errorf("c 应清除过滤并恢复 5 行, 得到 filter=%q lines=%d", e.filter, len(e.lines))
	}
}

// 按键: g / m 在两个面板之间切, l 仍留给切页; 分组面板的 +/- 调组内顺序, 参数面板的
// +/- 调数值 (互不影响)。
func TestSettingsPanelKeys(t *testing.T) {
	e := newTuiEditor(writeFixture(t, fixtureConfigJSON))
	if e.focus != 0 {
		t.Fatalf("初始焦点应在逻辑分组面板, 得到 %d", e.focus)
	}
	if _, handled := e.key('g'); !handled || e.focus != 2 {
		t.Fatalf("g 应切到全局参数面板, 得到 focus=%d handled=%v", e.focus, handled)
	}
	interval := e.gate.IntervalMs
	e.adjust(1)
	if e.gate.IntervalMs == interval || !e.gateDirty {
		t.Errorf("参数面板的 + 应调数值: %d -> %d dirty=%v", interval, e.gate.IntervalMs, e.gateDirty)
	}
	if _, handled := e.key('m'); !handled || e.focus != 0 {
		t.Fatalf("m 应切回逻辑分组面板, 得到 focus=%d handled=%v", e.focus, handled)
	}
	// 分组面板的 +: 光标在 g1 第一条成员 (u1), 已在首位, 没有动作; 挪到第二条再上移。
	e.adjust(1)
	if e.dirty {
		t.Error("首位成员再上移不该标脏")
	}
	e.moveGroupSel(1)
	e.adjust(1)
	if !e.dirty {
		t.Error("分组面板的 + 应调组内顺序并标脏")
	}
	// l 交给切页 (不在编辑器里处理), 免得和 Tab 冲突。
	if _, handled := e.key('l'); handled {
		t.Error("l 应由切页处理, 编辑面板不该吃掉")
	}
}

// 存盘: 组内顺序写回配置的 groups, 其余顶层键原样保留 (含小数参数与不参与编辑的表)。
func TestSaveGroupsOrder(t *testing.T) {
	body := strings.Replace(fixtureConfigJSON, `"listen": "127.0.0.1:8787",`,
		`"listen": "127.0.0.1:8787", "sticky_ttl_sec": 300.5,`, 1)
	cfg := writeFixture(t, body)
	e := newTuiEditor(cfg)
	if !e.usable() {
		t.Fatalf("编辑器装载失败: %v", e.err)
	}
	e.moveGroupSel(1) // u2
	e.adjust(1)       // u2 上移
	if err := e.saveGroups(); err != nil {
		t.Fatalf("保存失败: %v", err)
	}
	if e.dirty {
		t.Error("保存后应清脏")
	}
	// 重读: 组内顺序已换, 文件仍是合法 v1 配置 (能通过同一套加载)。
	c, err := loadConfigOpt(cfg, true)
	if err != nil {
		t.Fatalf("存盘后配置应仍可加载: %v", err)
	}
	if got := strings.Join(c.Groups["g1"], ","); got != "u2,u1" {
		t.Errorf("g1 的顺序应写成 u2,u1, 得到 %q", got)
	}
	raw, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"listen"`, `"api_keys"`, `"sticky_ttl_sec": 300.5`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("保存不该丢掉或改形 %q:\n%s", want, raw)
		}
	}
}
