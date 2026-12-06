// tui_events.go: events 页与路由历史汇总。

package main

import (
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// raw 贴一行已经画好的内容 (整页滚动取窗口用): 行尾的清除序列由内容自己带着。
func (c *tuiCanvas) raw(line string) {
	c.b.WriteString(line)
	c.b.WriteString("\r\n")
}

// splitLines 把画布切成一行行 (每行含行尾的清除序列), 供整页滚动取窗口。
func (c *tuiCanvas) splitLines() []string {
	s := strings.TrimSuffix(c.b.String(), "\r\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\r\n")
}

// drawEvents: 事件流 (最新在前), 三列: 时间 / 编号/逻辑名 / 事件。
// 标识列一套格式对应三类主体: 请求 编号/逻辑名, 模型 供应商/模型, 供应商 供应商。
// 同一秒内同一请求的阶段切换在显示时合成一条链; 锁 / 探测这类不挂请求的事件 (req=0)
// 原样一行。正文用终端的前景色, 只给语义词上色: 失败结局 fail(原因) 红字, 异常过渡词
// switch / retry 黄字, 成功收尾词 ok(200) 绿字; 标识列的逻辑名与正文里的供应商名另带
// 专属色 (见 logicalName / colorEventBody)。
func (m *tuiModel) drawEvents(c *tuiCanvas, body int) {
	rows := m.mergedEventRows()
	ranks := m.reqRanks()
	out := make([][]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, []string{
			r.Ts.Format("15:04:05"),
			m.eventWho(r, ranks),
			r.Msg,
		})
	}
	cols := []tuiCol{
		{"时间", 8, false, false, 4}, {"编号/逻辑名", 12, true, false, 2},
		{"事件", 40, true, false, 0},
	}
	cols, vis := tableLayout(cols, out, c.cols)
	tableTop(c, m.eventsTitle(len(rows)), cols, vis)
	if len(rows) == 0 {
		m.drawEventsEmpty(c)
		return
	}
	limit := max(1, body-4)
	lines, total := m.wrapEventRows(out, cols[eventMsgCol].w)
	top := m.scrollWindow(len(rows), limit)
	end, used := eventWindow(lines, top, limit)
	top = eventFillBack(lines, top, end, used, limit)
	tablePosLine(c, len(rows), top, end, total > limit)
	drawEventWindow(c, out, cols, vis, lines, top, end)
}

// eventMsgCol 是事件表里正文列的下标 (折行与续行缩进都按它)。
const eventMsgCol = 2

// wrapEventRows 把每条事件的正文按事件列宽折行: 首段写回 out (仍走表格对齐), 续行
// 单独返回; 返回折行后的行数组与总显示行数。续行以 "→ " 开头, 断点只落在箭头之前。
func (m *tuiModel) wrapEventRows(out [][]string, width int) ([][]string, int) {
	lines := make([][]string, len(out))
	total := 0
	for i := range out {
		lines[i] = wrapEventMsg(m.colorEventBody(out[i][eventMsgCol]), width)
		total += len(lines[i])
		out[i][eventMsgCol] = lines[i][0]
	}
	return lines, total
}

// eventWindow 按显示行数装窗口: 滚动仍按条目 (一段链 = 一条), 装不下下一条就停,
// 至少装一条。返回窗口末尾 (不含) 与已占用的显示行数。
func eventWindow(lines [][]string, top, limit int) (int, int) {
	end, used := top, 0
	for end < len(lines) {
		n := len(lines[end])
		if end > top && used+n > limit {
			break
		}
		used += n
		end++
	}
	return end, used
}

// eventFillBack 把窗口往上撑: 折行让条目占的行数不一, 到了表尾还没占满窗口时
// 把前面的条目补进来, 别在底部留一片空白。返回新的窗口起点。
func eventFillBack(lines [][]string, top, end, used, limit int) int {
	for top > 0 && end == len(lines) {
		n := len(lines[top-1])
		if used+n > limit {
			break
		}
		top, used = top-1, used+n
	}
	return top
}

// drawEventWindow 画窗口内的条目: 首段走表格对齐, 续行相对事件列开头缩进
// (colOffset + eventWrapGap) 列。
func drawEventWindow(c *tuiCanvas, out [][]string, cols []tuiCol, vis []bool, lines [][]string, top, end int) {
	cont := strings.Repeat(" ", colOffset(cols, vis, eventMsgCol)+eventWrapGap)
	for i := top; i < end; i++ {
		c.line(tuiIndent + strings.Join(alignRow(cols, out[i], vis), tuiColSep))
		for _, s := range lines[i][1:] {
			c.line(cont + s)
		}
	}
}

// eventWrapGap 是事件条目续行相对该条第一行事件列开头的缩进 (字符)。
const eventWrapGap = 2

// wrapEventMsg 把事件正文按列宽 (width) 折行: 宽度不够时断在箭头之前 (续行以 "→ "
// 开头), 但换候选 / 同候选重试的转折词 (switch / retry) 放在箭头之后另起一行,
// 让回退的那一步自成一行。续行比首行少 eventWrapGap 列 (缩进); 贪心地往一行里接阶段词,
// 单词本身超过可用宽度时截断 (末尾留 ~, 与同列其余截断同一写法), 不另找断点。
func wrapEventMsg(msg string, width int) []string {
	toks := strings.Split(msg, stageSep)
	if len(toks) == 1 {
		return []string{tuiTrunc(msg, width)}
	}
	// 断在箭头前: 上一行以 " →" 收尾; 断在箭头后: 续行以 "→ " 开头 (两者都是 2 列)。
	trail, lead := stageSep[:len(stageSep)-1], stageSep[1:]
	avail := width
	cur := toks[0]
	if tuiWidth(cur) > avail {
		cur = tuiTrunc(cur, avail)
	}
	out := make([]string, 0, 2)
	for _, tok := range toks[1:] {
		if cand := cur + stageSep + tok; tuiWidth(cand) <= avail {
			cur = cand
			continue
		}
		prev := avail
		avail = max(1, width-eventWrapGap)
		if isTurnWord(tok) && tuiWidth(cur+trail) <= prev {
			out = append(out, cur+trail)
			cur = tok
		} else {
			out = append(out, cur)
			cur = lead + tok
		}
		if tuiWidth(cur) > avail {
			cur = tuiTrunc(cur, avail)
		}
	}
	return append(out, cur)
}

// isTurnWord 判断阶段词是不是回退的转折词 (换候选 switch / 同候选重试 retry)。
func isTurnWord(tok string) bool {
	return strings.HasPrefix(tok, "switch") || strings.HasPrefix(tok, "retry")
}

// eventMergeKey 是显示合并的键: 秒 + 请求编号 + 逻辑名。
type eventMergeKey struct {
	sec     time.Time
	req     uint64
	logical string
}

// mergedEventRows 把原始事件流折成显示行。规则: 同一秒内同一请求 (req>0) 的阶段切换
// 连成一条链 (跨秒的链自然拆成多条, 下一秒从断点接着出); req=0 的事件 (锁 / 探测 /
// 退避 / 启动) 不合并, 一行一条, 仍按时间倒序。
// 时间范围筛选生效时数据换成日志回读的结果 (ev.rows, 不受 256 条上限约束); 文本筛选
// 叠在合并后的链上 (链里任一段命中就保留), 编号 / 逻辑名按原值匹配。
func (m *tuiModel) mergedEventRows() []routeEvent {
	evs := m.events
	if !m.ev.from.IsZero() && m.logPath != "" {
		evs = m.ev.rows
	}
	var keys []eventMergeKey
	buckets := map[eventMergeKey][]routeEvent{}
	for _, e := range evs {
		if !m.ev.inRange(e.Ts) {
			continue
		}
		k := eventMergeKey{sec: e.Ts.Truncate(time.Second), req: e.Req, logical: e.Logical}
		if _, ok := buckets[k]; !ok {
			keys = append(keys, k)
		}
		buckets[k] = append(buckets[k], e)
	}
	rows := make([]routeEvent, 0, len(keys))
	for _, k := range keys {
		b := buckets[k]
		if k.req == 0 || len(b) == 1 {
			rows = append(rows, b...)
			continue
		}
		msgs := make([]string, len(b))
		for i, e := range b {
			msgs[i] = e.Msg
		}
		last := b[len(b)-1]
		rows = append(rows, routeEvent{Ts: k.sec, Req: k.req, Logical: k.logical,
			Kind: last.Kind, Msg: mergeEventChain(msgs)})
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Ts.After(rows[j].Ts) })
	if m.ev.q == "" {
		return rows
	}
	keep := rows[:0]
	for _, r := range rows {
		if m.ev.matchText(r) {
			keep = append(keep, r)
		}
	}
	return keep
}

// mergeEventChain 把同一请求同一秒内的事件正文连成一条过渡链。相邻条目里同一个阶段
// 既是前一条的尾也是后一条的头时只留一个; 前后写法不同 (如 sem 与 sem(u1)) 取信息量
// 更多的那个; 真正不同的过渡词 (fail / switch / new / reject …) 直接接在后面。
func mergeEventChain(msgs []string) string {
	toks := make([]string, 0, 16)
	for _, msg := range msgs {
		for _, p := range strings.Split(msg, stageSep) {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if n := len(toks); n > 0 && stageBase(toks[n-1]) == stageBase(p) {
				if stageInfo(p) > stageInfo(toks[n-1]) {
					toks[n-1] = p
				}
				continue
			}
			toks = append(toks, p)
		}
	}
	return strings.Join(toks, stageSep)
}

// stageBase 取过渡词括号前的部分 (new / sem / fail …), 判断两个表达是不是同一个阶段。
func stageBase(tok string) string {
	if i := strings.IndexByte(tok, '('); i >= 0 {
		return tok[:i]
	}
	return tok
}

// stageInfo 是过渡词的信息量: 带参数的比裸词多一层信息。
func stageInfo(tok string) int {
	if strings.Contains(tok, "(") {
		return 1
	}
	return 0
}

// eventWho 是标识格: 请求写 编号/逻辑名, 模型写 供应商/模型, 供应商写 供应商;
// 锁 / 探测 / 启动这类不挂请求的事件没有编号, 也不再显示逻辑名。
// 逻辑名与供应商名各自带专属色 (供应商部分由 schedLabel 负责); 请求编号的后两位按 ranks
// 里的排序下标上色 (见 reqLabel)。
func (m *tuiModel) eventWho(e routeEvent, ranks map[uint64]int) string {
	switch {
	case e.Req > 0:
		who := reqLabel(e.Req, ranks)
		if e.Logical != "" {
			return who + "/" + m.logicalName(e.Logical)
		}
		return who
	case e.Logical != "":
		return "-/" + m.logicalName(e.Logical) // 日志回放的事件: 没有请求编号
	case e.Upstream != "" || e.Model != "":
		return m.candLabel(e.Upstream, e.Model)
	}
	return "-"
}

// reqRanks 是内存里记录的事件算出的「编号 -> 排序下标」查表: 编号后两位的颜色按这个下标取。
// 基准是内存里的事件记录而不是当前显示的行, 所以滚动、文本筛选、时间范围筛选都不改颜色;
// 新事件进来把老记录挤出缓冲区时, 下标才会跟着变 (每帧重算, 不落盘)。
func (m *tuiModel) reqRanks() map[uint64]int {
	return rankNumbers(m.events)
}

// rankNumbers 把一串事件里的请求编号去重后从小到大排序, 给出「编号 -> 下标」:
// req=0 (不挂请求的锁 / 探测 / 启动事件) 不进表, 重复编号只占一个下标。
func rankNumbers(evs []routeEvent) map[uint64]int {
	seen := make(map[uint64]bool, len(evs))
	nums := make([]uint64, 0, len(evs))
	for _, e := range evs {
		if e.Req == 0 || seen[e.Req] {
			continue
		}
		seen[e.Req] = true
		nums = append(nums, e.Req)
	}
	sort.Slice(nums, func(i, j int) bool { return nums[i] < nums[j] })
	ranks := make(map[uint64]int, len(nums))
	for i, n := range nums {
		ranks[n] = i
	}
	return ranks
}

// reqLabel 是标识列里的请求编号: 分钟基数那一段用前景色, 后两位 (该分钟内的序号) 按排序
// 下标查色表上色; 排序表里查不到 (单测或没给排序表的老路径) 时整串原样输出。
func reqLabel(req uint64, ranks map[uint64]int) string {
	s := strconv.FormatUint(req, 10)
	idx, ok := ranks[req]
	if !ok {
		return s
	}
	col := numberColor(idx)
	if len(s) <= 2 {
		return col + s + tuiReset
	}
	return s[:len(s)-2] + col + s[len(s)-2:] + tuiReset
}

// candLabel 是候选在标识列里的写法 (锁 / 探测这类不挂请求的事件): 配置里有这条候选时
// 按调度单元标签 + 模型显示名, 查不到时退回 U 键 / 真实模型名。
func (m *tuiModel) candLabel(up, model string) string {
	if lb, ok := m.upLabelOf(up); ok {
		return m.schedLabel(lb.prov, lb.key, lb.multiKey) + "/" + lb.model
	}
	return m.upModel(up, model)
}

// upName 给供应商名上它的专属色; 空串原样返回。
func (m *tuiModel) upName(up string) string {
	return paint(m.upColors, up)
}

// upModel 把上游与真实模型拼成一格 (`上游/模型`), 上游部分用专属色; 有一边为空时不留
// 那个斜杠。只在配置里查不到候选 (老日志 / 已删候选) 时作为兜底写法。
func (m *tuiModel) upModel(up, model string) string {
	switch {
	case up == "":
		return model
	case model == "":
		return m.upName(up)
	}
	return m.upName(up) + "/" + model
}

// colorize 把一段名字的专属色登记进色表: 表键与显示名各登一次 (不同才登), 表格按表键查,
// 事件文案只有拼好的显示名。
func colorize(colors map[string]string, key, disp, color string) {
	if key != "" {
		colors[key] = color
	}
	if disp != "" && disp != key {
		colors[disp] = color
	}
}

// paint 给一段名字上它在色表里的专属色; 没分到色时原样返回。
func paint(colors map[string]string, name string) string {
	if name == "" {
		return ""
	}
	if c := colors[name]; c != "" {
		return c + name + tuiReset
	}
	return name
}

// paintProv / paintKey 给供应商名与 api_key 名上各自队列的专属色 (两套色队列分开取色)。
func (m *tuiModel) paintProv(name string) string { return paint(m.upColors, name) }
func (m *tuiModel) paintKey(name string) string  { return paint(m.keyColors, name) }

// schedCell 是调度单元带 api_key 的写法: 供应商(key), 两段各上各的色。第 1 页供应商表
// 只在供应商有多把 api_key 时用它 (省略 key 会让两行同名); 单 key 的供应商见表 schedLabel。
func (m *tuiModel) schedCell(provDisp, keyDisp string) string {
	return m.paintProv(provDisp) + "(" + m.paintKey(keyDisp) + ")"
}

// schedLabel 是调度单元在表 2 / 第 3 页 / 事件文案里的写法: 该供应商有多把 api_key 时写
// 供应商(key), 只有一把就只写供应商名 (key 没有区分作用)。两段各上各的色。
func (m *tuiModel) schedLabel(provDisp, keyDisp string, multiKey bool) string {
	if !multiKey {
		return m.paintProv(provDisp)
	}
	return schedLabelText(m.paintProv(provDisp), m.paintKey(keyDisp), true)
}

// colorSchedLabel 给已经拼好的调度单元标签上色 (事件正文里只剩拼好的串儿: "ustc(ustc1)"
// 或 "ustc"): 括号前是供应商, 括号内是 api_key, 各取自己的色。
func (m *tuiModel) colorSchedLabel(s string) string {
	if s == "" {
		return ""
	}
	if i := strings.IndexByte(s, '('); i > 0 && strings.HasSuffix(s, ")") {
		return m.paintProv(s[:i]) + "(" + m.paintKey(s[i+1:len(s)-1]) + ")"
	}
	return m.paintProv(s)
}

// logicalName 给逻辑名上它的专属色; 配置里没有的名字 (如已删掉的别名) 原样返回。
func (m *tuiModel) logicalName(name string) string {
	if name == "" {
		return ""
	}
	if c := m.logicalColors[name]; c != "" {
		return c + name + tuiReset
	}
	return name
}

// eventOKRe 匹配正文里的成功收尾词 ok(200): 只给这一个词上绿字。
var eventOKRe = regexp.MustCompile(`\b(ok)(\([^)]*\))`)

// eventFailRe 匹配失败结局 fail(原因): 整个词上红字。
var eventFailRe = regexp.MustCompile(`\bfail\([^)]*\)`)

// eventAbortRe 匹配打断结局 abort(参数): 与失败同色红字 (打断不是正常收尾)。
var eventAbortRe = regexp.MustCompile(`\babort\([^)]*\)`)

// paintOver 把一层语义色叠到已经带专属色的片段上: 片段内嵌的 reset 会清掉颜色,
// 这里在每个 reset 之后补回语义色, 末尾再收一次。
func paintOver(color, s string) string {
	return color + strings.ReplaceAll(s, tuiReset, tuiReset+color) + tuiReset
}

// eventLockKindRe 匹配 lock(...) / reject(...) 里紧跟的锁种词: 只认这两种位置
// (fail(quota) 的 quota 是错误归类, 不是锁, 不上锁种色), 且要求前面是词边界 (unlock(
// 这类不算)、锁种后面是空格或右括号 (reject(backoff-timeout) 这类带连字符的词不算锁种)。
var eventLockKindRe = regexp.MustCompile(`\b(?:lock|reject)\((?:quota|rate|concurrency|breaker|backoff|lowperf)[)\s]`)

// paintLockKindTokens 给事件正文 / 请求表结局词里的锁种上统一锁种色 (lockColor):
// 只给锁种词本身换色, 括号、时长与后面的词保持原样。
func paintLockKindTokens(s string) string {
	return eventLockKindRe.ReplaceAllStringFunc(s, func(tok string) string {
		i := strings.IndexByte(tok, '(')
		kind := strings.TrimRight(tok[i+1:], ") ")
		return tok[:i+1] + lockColor(kind) + kind + tuiReset + tok[i+1+len(kind):]
	})
}

// paintBareLockWord 给不带括号的裸锁词上锁种色: 退避事件的正文只有 backoff 一个词。
func paintBareLockWord(s string) string {
	if isLockKind(s) {
		return lockColor(s) + s + tuiReset
	}
	return s
}

// colorEventBody 给事件正文上色: 锁种词按统一映射 (lockColor), 失败结局 fail(原因) 红字,
// 异常过渡词 switch / retry 黄字, 成功收尾词 ok(200) 绿字; 阶段词参数里的调度单元
// (供应商 + api_key) 取各页同款专属色 (queue 只写模型、new 写逻辑名、reject 写原因,
// 都不上色), 其余文字保持终端前景色。
func (m *tuiModel) colorEventBody(s string) string {
	s = m.colorStageWords(s)
	s = paintLockKindTokens(s)
	s = paintBareLockWord(s)
	s = eventFailRe.ReplaceAllStringFunc(s, func(tok string) string { return paintOver(tuiRed, tok) })
	s = eventAbortRe.ReplaceAllStringFunc(s, func(tok string) string { return paintOver(tuiRed, tok) })
	return eventOKRe.ReplaceAllString(s, tuiGreen+"$1$2"+tuiReset)
}

// colorStageWords 给过渡词里的调度单元上专属色: 正文按阶段分隔符拆成一个个过渡词, 逐个
// 判断该不该上色 (参数里有括号嵌套, 用正则不好切, 拆词后按词处理).
func (m *tuiModel) colorStageWords(s string) string {
	if len(m.upColors) == 0 && len(m.keyColors) == 0 {
		return s
	}
	toks := strings.Split(s, stageSep)
	for i, t := range toks {
		toks[i] = m.colorStageToken(t)
	}
	return strings.Join(toks, stageSep)
}

// colorStageToken 给一个过渡词上色: sem 的参数是调度单元 (供应商 + api_key 各取自己的
// 专属色), switch / retry 的参数是候选 (调度单元段上专属色, 整词再上黄字), queue 只写
// 模型、new 写逻辑名, 都不上色。
func (m *tuiModel) colorStageToken(t string) string {
	word, param, ok := splitCall(t)
	if !ok {
		// 不带参数的转折词 (老文案 / 收尾形态) 整词黄字。
		if base := stageBase(t); base == "switch" || base == "retry" {
			return paintOver(tuiYell, t)
		}
		return t
	}
	switch word {
	case "sem":
		return word + "(" + m.colorSchedLabel(param) + ")"
	case "switch", "retry":
		head, tail := param, ""
		if i := strings.IndexByte(param, '/'); i >= 0 {
			head, tail = param[:i], param[i:]
		}
		return paintOver(tuiYell, word+"("+m.colorSchedLabel(head)+tail+")")
	}
	return t
}

// splitCall 把 "sem(ustc(ustc1))" 拆成词名与括号里的参数; 不是「词(参数)」形状时 ok=false。
func splitCall(t string) (word, param string, ok bool) {
	open := strings.IndexByte(t, '(')
	if open <= 0 || !strings.HasSuffix(t, ")") {
		return "", "", false
	}
	return t[:open], t[open+1 : len(t)-1], true
}

// routeRows 按最后使用时间降序 (最近用过的排最上面); 同一时刻的按请求数兜底。
func (m *tuiModel) routeRows() []*routeRow {
	out := make([]*routeRow, 0, len(m.routes))
	for _, r := range m.routes {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Last.Equal(out[j].Last) {
			return out[i].Last.After(out[j].Last)
		}
		return out[i].Reqs > out[j].Reqs
	})
	return out
}

// routeAgg 是窗口内所有路由聚合后的计数, 顶栏的实时行与统计行共用这一次遍历。
type routeAgg struct {
	reqs, errs, fb, total int
	ttfbPts               []ttfbPoint
	cache                 string // 缓存占比 ("-" = 窗口内没有请求)
}

// aggRoutes 遍历路由行, 聚合请求计数、token 与首字节样本 (顶栏统计行用)。
func aggRoutes(rows []*routeRow) routeAgg {
	var a routeAgg
	var cached int
	for _, r := range rows {
		a.reqs += r.Reqs
		a.errs += r.Errs
		a.fb += r.Fallbacks
		a.total += r.Total
		cached += r.Cached
		a.ttfbPts = append(a.ttfbPts, r.TtfbPts...)
	}
	a.cache = "-"
	if a.total > 0 {
		a.cache = ftoa(float64(cached)*100/float64(a.total), 0) + "%"
	}
	return a
}

// ttfbCell 首字节汇总: 最近一次/平均 (平均 = rateWin 内算术平均)。
func (m *tuiModel) ttfbCell(a routeAgg) string {
	if len(a.ttfbPts) == 0 {
		return "-"
	}
	if avg, ok := ttfbAvg(a.ttfbPts, time.Now(), m.rateWin); ok {
		if last, ok2 := ttfbLast(a.ttfbPts); ok2 {
			return durStr(time.Duration(last)*time.Millisecond) + "/" +
				durStr(time.Duration(avg)*time.Millisecond)
		}
	}
	return "-"
}

// mages 是"最近一次"列的写法: 距现在多久 (与其它时长同一口径)。
func mages(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return durStr(time.Since(t))
}

// padLeft 把 s 左补空格到 n 字宽 (表格列内数字对齐靠它 + 列自身的右对齐);
// 比 n 宽的极端大值原样返回, 不截断。
func padLeft(s string, n int) string {
	if len(s) >= n {
		return s
	}
	return strings.Repeat(" ", n-len(s)) + s
}

// numUnits 是数值缩写的单位 (1000 进制), 下标 = 除过的次数; 数字位最多 3 格, 再大就进位。
var numUnits = [...]string{"", "K", "M", "G", "T", "P"}

// scaled 把量缩到 1000 以内并给出单位: 不到 1000 不缩 (单位空串, 千以内的十分位还能
// 挤进 4 格); 已经缩过的量四舍五入后满 1000 时再进一级 (999999 -> 1M)。负数与 NaN 按 0
// 处理 (计数与速率都不该出现), 超过最大单位 P 之后不再缩, 数字位自然变宽。
func scaled(v float64) (float64, string) {
	if math.IsNaN(v) || v < 0 {
		return 0, ""
	}
	i := 0
	for v >= 1000 && i < len(numUnits)-1 {
		v /= 1000
		i++
	}
	if i > 0 && int(math.Round(v)) >= 1000 && i < len(numUnits)-1 {
		v /= 1000
		i++
	}
	return v, numUnits[i]
}

// humanTokens 是 Token 列的写法: 固定 4 字符 —— 3 位数字 + 单位 (K/M/G/T/P), 四舍五入
// 不保留小数; 千以内没有单位, 左补空格 (512 写成 " 512")。
func humanTokens(n int) string {
	v, unit := scaled(float64(n))
	if unit == "" {
		return padLeft(strconv.Itoa(int(math.Round(v))), 4)
	}
	return padLeft(strconv.Itoa(int(math.Round(v))), 3) + unit
}

func ftoa(f float64, prec int) string { return strconv.FormatFloat(f, 'f', prec, 64) }

// humanRate 把字节速率写成带单位的字符串 (1024 进制): 4 MB/s / 31 KB/s / 969 B/s,
// 大单位不保留小数 (四舍五入成整数)。
func humanRate(bps float64) string {
	switch {
	case bps >= 1<<20:
		return strconv.Itoa(int(math.Round(bps/(1<<20)))) + " MB/s"
	case bps >= 1<<10:
		return strconv.Itoa(int(math.Round(bps/(1<<10)))) + " KB/s"
	}
	return strconv.Itoa(int(math.Round(bps))) + " B/s"
}

func itoa64(v int64) string { return strconv.FormatInt(v, 10) }

// humanTPS 是性能列的写法: 千以上固定 3 位数字 + 单位 (K/M/G/T/P, 四舍五入); 千以内的
// 小数用灰色、整数用前景色, 凑满 4 格 —— 不足 1 时省略整数 0, 4 位全灰小数 (万分位精度,
// 0.01 -> 灰0100); 其余按整数位数分配灰小数位数 (8.4 -> 8 + 灰400, 12.34 -> 12 + 灰34,
// 512.5 -> 512 + 灰5)。
func humanTPS(v float64) string {
	n, unit := scaled(v)
	if unit != "" {
		return padLeft(strconv.Itoa(int(math.Round(n))), 3) + unit
	}
	if n < 1 { // 不足 1: 4 位全灰小数 (万分位)
		f := int(math.Round(n * 10000))
		if f >= 10000 { // 进位到 1
			return "1" + tuiGray + "000" + tuiReset
		}
		fs := strconv.Itoa(f)
		for len(fs) < 4 {
			fs = "0" + fs
		}
		return tuiGray + fs + tuiReset
	}
	s := int(math.Round(n * 1000)) // 1 到 999: 保留 3 位小数
	if s >= 1000000 {              // 999.9995 以上进位成 1000
		return padLeft("1", 3) + numUnits[1]
	}
	iv := s / 1000 // 整数部分
	ints := strconv.Itoa(iv)
	prec := 4 - len(ints) // 灰小数位数 (最多 3)
	frac := (s % 1000) / int(math.Pow10(3-prec))
	fracStr := strconv.Itoa(frac)
	for len(fracStr) < prec {
		fracStr = "0" + fracStr
	}
	return ints + tuiGray + fracStr + tuiReset
}

// plainTPS 是纯文本写法 (阶段链尾的实时速率用): 千以内保留一位小数, 千以上缩写,
// 不补空格也不上色 —— 它夹在句子中间, 补齐与灰色位会被读成整数。
func plainTPS(v float64) string {
	n, unit := scaled(v)
	if unit == "" {
		return ftoa(n, 1)
	}
	return strconv.Itoa(int(math.Round(n))) + unit
}
