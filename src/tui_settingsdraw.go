// tui_settingsdraw.go: settings 页绘制与提示。

package main

import (
	"strconv"
	"strings"
	"time"
)

// drawSettings 画设置页: 三列并排 —— 第 1 列 全局参数 + 调度单元 (只读), 第 2 / 3 列是
// 逻辑分组树的两栏 (组名一行, 组内候选各占一行缩进, 两栏连续铺排), 底部信息区
// (常驻告警 / 瞬时结果 / 临时输入)。各区标题中文, 焦点区用 [ 标题 ] 括起; 标题用 tuiTitle 色。
// 列宽按内容算, 分组两栏平分剩余宽度, 一直顶到终端右边界; 分组列顶到内容区底部 (信息区
// 上方), 不留空白。信息区要占几行已由 draw() 从 body 里扣掉, 没有信息时一行都不占。
func (m *tuiModel) drawSettings(c *tuiCanvas, body int) {
	e := m.prio
	if e == nil {
		c.line(tuiIndent + tuiYell + "设置页未装载" + tuiReset)
		return
	}
	e.vis = 1
	col1 := m.settingsParamsCol(e, body)
	col2, col3 := m.settingsGroupCols(e, body)
	m.settingsGrid(c, col1, m.settingsGroupTitle(e), col2, col3, body)
	m.settingsInfo(c, e)
}

// settingsInfo 画底部信息区, 自上而下位置固定: 常驻告警 (红字, 逐条一行, 不消失) ->
// 瞬时结果 (10 秒后消失, 同一时刻最多一条, 失败红字 / 说明用前景色) -> 临时输入
// (分组列表的 / 过滤)。只占文字本身的宽度, 不整行反显, 也不补齐铺满。
func (m *tuiModel) settingsInfo(c *tuiCanvas, e *tuiEditor) {
	for _, s := range e.alerts() {
		c.line(tuiRed + tuiIndent + s + tuiReset)
	}
	if text, isErr, ok := e.noticeText(time.Now()); ok {
		col := ""
		if isErr {
			col = tuiRed
		}
		c.line(col + tuiIndent + text + tuiReset)
	}
	if e.hasBottomPrompt() {
		c.line(tuiIndent + e.prompt.label + " " + tuiRev + e.prompt.buffer + " " + tuiReset)
	}
}

// settingsParamsCol 画第 1 列: 全局参数 + 调度单元。调度单元区只读 (§6 第 6 行), 列出
// 每个 (provider, key) 的 declared rpm_limit / concurrency; 行数受内容区高度限制。
func (m *tuiModel) settingsParamsCol(e *tuiEditor, body int) []string {
	col1 := m.settingsGateLines(e, body)
	col1 = append(col1, "")
	if !e.usable() {
		return append(col1, tuiYell+e.err+tuiReset)
	}
	return m.settingsUnitLines(e, col1, body)
}

// settingsUnitLines 画只读的调度单元区: 每个 (provider, key) 一行, 带展示名与声明值
// rpm_limit / concurrency (没写写 -)。展示名与各页同一套颜色 (供应商 / api_key 各取各的
// 专属色); 三列各自对齐 (名称左对齐, 两个数值右对齐), 不写列标题, 顺序固定是 rpm 在前、
// 并发在后。行数不超过内容区剩下的高度 (标题也占一行)。
func (m *tuiModel) settingsUnitLines(e *tuiEditor, col1 []string, body int) []string {
	if body-len(col1) < 2 {
		return col1
	}
	col1 = append(col1, settingsTitle("调度单元 (只读)", false))
	w := unitColWidths(e.units)
	for _, u := range e.units {
		if len(col1) >= body {
			break
		}
		col1 = append(col1, m.settingsUnitLine(u, w))
	}
	return col1
}

// unitCols 是调度单元三列的内容宽度: 名称列取最长的展示名, 两个数值列各取最宽的值。
type unitCols struct{ name, rpm, conc int }

// unitGap 是调度单元三列之间的间隔 (字符)。
const unitGap = 2

// unitColWidths 量出调度单元三列的宽度 (按显示宽度算, 中文占两格)。
func unitColWidths(units []tuiUnit) unitCols {
	var w unitCols
	for _, u := range units {
		w.name = max(w.name, tuiWidth(u.disp))
		w.rpm = max(w.rpm, tuiWidth(u.rpm))
		w.conc = max(w.conc, tuiWidth(u.conc))
	}
	return w
}

// settingsUnitLine 是一个调度单元的显示行: 展示名 (左对齐, 供应商段与 api_key 段各上各的
// 专属色) + 声明 rpm + 声明并发 (两个数值右对齐, 同一列的最后一位对齐)。
func (m *tuiModel) settingsUnitLine(u tuiUnit, w unitCols) string {
	return tuiIndent + m.colorSchedLabel(u.disp) +
		strings.Repeat(" ", w.name-tuiWidth(u.disp)) +
		tuiPadLeft(u.rpm, w.rpm+unitGap) + tuiPadLeft(u.conc, w.conc+unitGap)
}

// settingsGateLines 画全局参数区: 标签左对齐; 冒号后补齐到固定数字列, 数字右对齐
// (小数点/最后一位对齐), 单位第一字母对齐; 焦点行反显。按 = 进入原位输入时, 该行只把
// 数值格换成输入缓冲 (反显当光标), 单位照旧跟在后面, 不再整行换底色。
func (m *tuiModel) settingsGateLines(e *tuiEditor, body int) []string {
	col1 := make([]string, 0, body)
	col1 = append(col1, settingsTitle("全局参数", e.focus == 2))
	labelW := 0
	for i := range gateLabels {
		if w := tuiWidth(gateCN[i]); w > labelW {
			labelW = w
		}
	}
	numW := 0
	for i := range gateLabels {
		n, _ := e.gateNumUnit(i)
		if w := tuiWidth(n); w > numW {
			numW = w
		}
	}
	for i := range gateLabels {
		n, u := e.gateNumUnit(i)
		pad := labelW - tuiWidth(gateCN[i])
		val, w := n, numW
		if e.editingGate(i) {
			val = tuiRev + e.prompt.buffer + tuiReset
			if e.prompt.buffer == "" {
				val = tuiRev + " " + tuiReset // 空缓冲也要看得见光标
			}
			if b := tuiWidth(e.prompt.buffer); b > w {
				w = b // 输入比原值长时把数字列撑开, 不截断
			}
		}
		text := tuiIndent + gateCN[i] + ": " + strings.Repeat(" ", pad) + tuiPadLeft(val, w) + " " + u
		if e.focus == 2 && i == e.gateSel && !e.editingGate(i) {
			text = tuiRev + text + tuiReset
		}
		col1 = append(col1, text)
		// 显示分组: 其他 | 锁时长 | 低性能设置 (含打断超时) | 主题, 区之间空一行
		if i == 5 || i == 9 || i == gateIdxAbort {
			col1 = append(col1, "")
		}
	}
	return col1
}

// settingsGroupTitle 是分组树整区的标题 (跨第 2 / 3 两栏只画一次): 过滤条件与组数 /
// 候选条数; 焦点在分组面板时加方括号。
func (m *tuiModel) settingsGroupTitle(e *tuiEditor) string {
	flt := e.filter
	if flt == "" {
		flt = "-"
	}
	ngroup, nmember := e.groupCount()
	t := "逻辑分组 (过滤: " + flt + ", " + strconv.Itoa(ngroup) + " 组 " +
		strconv.Itoa(nmember) + " 条候选)"
	return settingsTitle(t, e.focus == 0)
}

// settingsGroupCols 画第 2 / 3 列: 逻辑分组树按显示行横向分两栏, 连续铺排。标题由
// settingsGrid 单独画 (跨两栏), 这里只出树体 (可滚动), 底部信息区的行数已在 draw() 里扣掉。
// 左栏在组名标题行处断开, 让两栏都从某个组的开头起, 一个组的成员不被拆到两栏。
func (m *tuiModel) settingsGroupCols(e *tuiEditor, body int) ([]string, []string) {
	col2 := make([]string, 0, body)
	col3 := make([]string, 0, body)
	lines := m.settingsGroupLines(e)
	window := settingsScrollWindow(e, len(lines), body)
	left := e.leftColumnRows(window)
	llen := min(e.scrollTop+left, len(lines))
	right := min(window, len(lines)-llen)
	col2 = settingsPane(col2, lines, e.scrollTop, llen)
	col3 = settingsPane(col3, lines, llen, llen+right)
	return col2, col3
}

// settingsGroupLine 是分组树的一显示行: line < 0 是组名标题行, sel 表示光标在这一行。
type settingsGroupLine struct {
	line int // e.lines 下标; -1 = 组名标题行
	text string
}

// settingsGroupLines 把分组树摊成显示行: 组名一行 (逻辑名专属色, 与第 1 页模型表的分组
// 标题同色), 成员各占一行缩进 2 格 (调度单元标签/模型, 两段各上各的专属色); 光标所在
// 成员行反显。组内顺序就是候选链顺序, 这里按 e.groups 里的顺序画。
func (m *tuiModel) settingsGroupLines(e *tuiEditor) []settingsGroupLine {
	lines := make([]settingsGroupLine, 0, len(e.lines))
	for i, ln := range e.lines {
		g := e.groups[ln.group]
		if ln.member < 0 {
			lines = append(lines, settingsGroupLine{line: -1, text: m.logicalName(g.name)})
			continue
		}
		lb := e.labelOf(g.members[ln.member])
		member := m.schedLabel(lb.prov, lb.key, lb.multiKey) + "/" + lb.model
		if e.focus == 0 && i == e.groupSel {
			member = tuiRev + member + tuiReset
		}
		lines = append(lines, settingsGroupLine{line: i, text: "  " + member})
	}
	return lines
}

// leftColumnRows 是左栏的显示行数: 在组名标题行处断在中间附近 (两栏高度接近, 右栏也从
// 某个组的开头起); 一个组就超过整栏高度时只能在 window 处硬断。
func (e *tuiEditor) leftColumnRows(window int) int {
	visible := min(2*window, len(e.lines)-e.scrollTop)
	if visible <= 0 {
		return 0
	}
	target := (visible + 1) / 2
	best, bestDist := 0, window
	for i := 1; i < window && e.scrollTop+i < len(e.lines); i++ {
		if e.lines[e.scrollTop+i].member >= 0 {
			continue
		}
		dist := target - i
		if dist < 0 {
			dist = -dist
		}
		if dist < bestDist {
			best, bestDist = i, dist
		}
	}
	if best == 0 {
		return window
	}
	return best
}

// settingsScrollWindow 按显示行算滚动窗口: body 是已扣除底部信息区与标题行的行数,
// window = max(1, body-1), 两栏合计 2*window 个显示行; 光标始终钉在这屏里 (焦点在
// 分组面板时); 返回每栏行数。
func settingsScrollWindow(e *tuiEditor, nLines, body int) int {
	window := max(1, body-1) // 标题占 1 行, 其余给分组树
	if nLines > 0 {
		window = min(window, nLines)
	}
	e.vis = max(1, window)
	if e.focus == 0 && e.groupSel >= 0 {
		span := 2 * window
		if e.groupSel < e.scrollTop {
			e.scrollTop = e.groupSel
		}
		if e.groupSel >= e.scrollTop+span {
			e.scrollTop = e.groupSel - span + 1
		}
	}
	if e.scrollTop > max(0, nLines-1) {
		e.scrollTop = max(0, nLines-1)
	}
	return window
}

// settingsPane 取显示行的一段拼成列内容: 组名标题行用标题色, 成员行缩进。
func settingsPane(dst []string, lines []settingsGroupLine, from, to int) []string {
	if from < 0 {
		from = 0
	}
	if to > len(lines) {
		to = len(lines)
	}
	if from >= to { // 窗口完全落在显示行之外 (含空列表) 时没有内容
		return dst
	}
	for _, ln := range lines[from:to] {
		if ln.line < 0 {
			dst = append(dst, tuiIndent+tuiTitle+ln.text+tuiReset)
			continue
		}
		dst = append(dst, tuiIndent+ln.text)
	}
	return dst
}

// settingsGrid 三列并排 (分组树占第 2 / 3 两列): 第 1 列按内容宽, 分组两栏平分剩余宽度,
// 顶到终端右边界; 第 1 行是分组标题, 从第 2 列起跨满两栏; 每格先截断到列宽 (超宽写 ~),
// 免得一行顶出屏幕把右边裁掉; 内容区不足的行补空, 让三列贴满整个内容高度 (body 已扣除
// 底部信息区占的行)。
func (m *tuiModel) settingsGrid(c *tuiCanvas, col1 []string, title string, col2, col3 []string, body int) {
	w1 := colWidth(col1)
	w2 := max(6, (m.cols-2-w1-3)/2)
	w3 := max(6, m.cols-2-w1-2-w2-1)
	cell := func(s []string, i, w int) string { return tuiPad(tuiTrunc(atSlice(s, i), w), w) }
	gridH := max(1, body)
	for i := 0; i < gridH; i++ {
		if i == 0 && title != "" {
			// 标题跨两栏: 第 2 列起一直铺到行尾 (留 1 格给缩进)。
			c.line(cell(col1, 0, w1) + " " + tuiTrunc(title, m.cols-2-w1-1))
			continue
		}
		c.line(cell(col1, i, w1) + " " + cell(col2, i-1, w2) + " " + cell(col3, i-1, w3))
	}
}

// atSlice 取切片第 i 项, 越界给空串 (各列行数不同时补空)。
func atSlice(s []string, i int) string {
	if i < len(s) {
		return s[i]
	}
	return ""
}

// colWidth 是切片里最宽一行的显示宽度。
func colWidth(s []string) int {
	w := 0
	for _, l := range s {
		if n := tuiWidth(l); n > w {
			w = n
		}
	}
	return w
}

// settingsTitle 拼区标题: 焦点时加方括号, 一律用标题色。
func settingsTitle(text string, focused bool) string {
	if focused {
		return tuiTitle + "[ " + text + " ]" + tuiReset
	}
	return tuiTitle + text + tuiReset
}
