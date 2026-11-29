// tui_groups.go: 第 3 页逻辑分组树 —— 组的装载、过滤、光标与组内顺序调整。

package main

import (
	"strconv"
	"strings"
)

// tuiGroup 是一个逻辑分组: 组名 + 成员候选 (U 键), 成员顺序即候选链顺序。
type tuiGroup struct {
	name     string
	members  []string // U 键, 按配置 groups 里的顺序
	editable bool     // 显式组 (配置 groups 里写了) 才能调序; 自动补组只有一个成员
}

// groupLine 是分组面板的一显示行: member < 0 = 组名标题行 (不可选), 否则 = 该组里第
// member 个成员 (可选, +/- 在组内上下移)。
type groupLine struct {
	group  int
	member int
}

// loadGroups 按配置建分组树 (组名字典序, 组内按配置顺序), 再重建显示行, 并把光标钉回
// 原来那一条成员上 (调序后行序会变, 不钉住光标会跳到别人身上)。
func (e *tuiEditor) loadGroups() {
	keep := e.selectedMember()
	e.groups = nil
	for _, name := range e.groupNames() {
		e.groups = append(e.groups, tuiGroup{
			name:     name,
			members:  append([]string(nil), e.v1.Chains[name]...),
			editable: e.isExplicitGroup(name),
		})
	}
	e.rebuildLines()
	e.selectMember(keep)
}

// labelOf 是成员候选的三段标签; 配置里查不到时把 U 键当供应商名显示。
func (e *tuiEditor) labelOf(u string) upLabel {
	if lb, ok := e.labels[u]; ok {
		return lb
	}
	return upLabel{prov: u}
}

// selectedMember 是光标当前所在的成员 (组名 \x00 U 键); 没有光标时返回空串。
func (e *tuiEditor) selectedMember() string {
	gi, mi, ok := e.selMemberIdx()
	if !ok {
		return ""
	}
	g := e.groups[gi]
	return g.name + "\x00" + g.members[mi]
}

// selMemberIdx 是光标所在的 (组下标, 组内成员下标); 光标不在成员行上时 ok=false。
func (e *tuiEditor) selMemberIdx() (group, member int, ok bool) {
	if e.groupSel < 0 || e.groupSel >= len(e.lines) {
		return 0, 0, false
	}
	ln := e.lines[e.groupSel]
	if ln.member < 0 || ln.group >= len(e.groups) {
		return 0, 0, false
	}
	if ln.member >= len(e.groups[ln.group].members) {
		return 0, 0, false
	}
	return ln.group, ln.member, true
}

// selectMember 把光标挪到指定成员上; key 为空或找不到时落到第一条成员行。
func (e *tuiEditor) selectMember(key string) {
	e.groupSel = -1
	for i, ln := range e.lines {
		if ln.member < 0 {
			continue
		}
		if key != "" && e.groups[ln.group].name+"\x00"+e.groups[ln.group].members[ln.member] == key {
			e.groupSel = i
			return
		}
		if e.groupSel < 0 {
			e.groupSel = i
		}
	}
}

// rebuildLines 按过滤条件重建显示行: 组名命中就列出该组全部成员, 否则只列命中的成员;
// 一个成员都没命中的组整组不列。
func (e *tuiEditor) rebuildLines() {
	e.lines = nil
	for gi, g := range e.groups {
		kept := make([]int, 0, len(g.members))
		nameHit := e.filter == "" || strings.Contains(g.name, e.filter)
		for mi, u := range g.members {
			if nameHit || e.memberHit(u) {
				kept = append(kept, mi)
			}
		}
		if len(kept) == 0 {
			continue
		}
		e.lines = append(e.lines, groupLine{group: gi, member: -1})
		for _, mi := range kept {
			e.lines = append(e.lines, groupLine{group: gi, member: mi})
		}
	}
	e.clampGroupSel()
}

// memberHit 报告成员行是否命中过滤 (U 键与三段显示名都算)。
func (e *tuiEditor) memberHit(u string) bool {
	if e.filter == "" {
		return true
	}
	lb := e.labelOf(u)
	return strings.Contains(u, e.filter) || strings.Contains(lb.prov, e.filter) ||
		strings.Contains(lb.key, e.filter) || strings.Contains(lb.model, e.filter)
}

// memberLines 是全部可选行的下标 (成员行; 组名标题行不参与光标)。
func (e *tuiEditor) memberLines() []int {
	out := make([]int, 0, len(e.lines))
	for i, ln := range e.lines {
		if ln.member >= 0 {
			out = append(out, i)
		}
	}
	return out
}

// clampGroupSel 把光标夹进可选行范围; 一条可选行都没有时置 -1。
func (e *tuiEditor) clampGroupSel() {
	rows := e.memberLines()
	if len(rows) == 0 {
		e.groupSel = -1
		return
	}
	for _, i := range rows {
		if i == e.groupSel {
			return
		}
	}
	e.groupSel = rows[0]
}

// moveGroupSel 把光标在可选行之间移动 d 行 (j / k / 翻页); 到边界不动。
func (e *tuiEditor) moveGroupSel(d int) {
	rows := e.memberLines()
	if len(rows) == 0 {
		e.groupSel = -1
		return
	}
	pos := 0
	for i, ln := range rows {
		if ln == e.groupSel {
			pos = i
		}
	}
	e.groupSel = rows[clampInt(pos+d, 0, len(rows)-1)]
}

// jumpGroupSel 把光标移到第 to 条可选行 (G 用 1<<30 = 末尾)。
func (e *tuiEditor) jumpGroupSel(to int) {
	rows := e.memberLines()
	if len(rows) == 0 {
		e.groupSel = -1
		return
	}
	e.groupSel = rows[clampInt(to, 0, len(rows)-1)]
}

// moveMember 把光标所在成员在组内上移 (delta > 0, 更靠近候选链首位) 或下移一位。
// 组内顺序就是候选链顺序, 改完标脏, 按 s 才落盘。到边界、组不是显式组、组里只有一个
// 成员时都没有动作 (不改配置, 不标脏)。
func (e *tuiEditor) moveMember(delta int) {
	gi, mi, ok := e.selMemberIdx()
	if !ok {
		return
	}
	g := &e.groups[gi]
	if !g.editable || len(g.members) < 2 {
		e.notice("组 " + g.name + " 只有一条候选, 没有可调的顺序")
		return
	}
	step := 1
	if delta < 0 {
		step = -1
	}
	to := mi - step
	if to < 0 || to >= len(g.members) {
		return // 边界: 再按没有反应
	}
	g.members[mi], g.members[to] = g.members[to], g.members[mi]
	e.dirty, e.asked = true, false
	e.rebuildLines()
	e.selectMember(g.name + "\x00" + g.members[to])
	e.notice("组 " + g.name + ": " + e.labelOf(g.members[to]).model + " 移到第 " + strconv.Itoa(to+1) + " 位")
}

// groupCount 是分组面板的组数与候选条数 (标题行的计数)。
func (e *tuiEditor) groupCount() (groups, members int) {
	for _, g := range e.groups {
		members += len(g.members)
	}
	return len(e.groups), members
}

// clampInt 把 v 夹进 [lo, hi]。
func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
