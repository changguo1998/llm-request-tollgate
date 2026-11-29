// tui_draw.go: 整屏绘制、页头与页签。

package main

import (
	"bytes"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func (m *tuiModel) draw() string {
	m.cols, m.rows = tuiSize()
	if m.cols < 60 {
		m.cols = 60
	}
	c := &tuiCanvas{cols: m.cols}
	// 版式: 标题 / 实时状态 / 统计状态 / 页签 / 内容 / (第 1 页的操作反馈行) / (设置页的
	// 底部信息区, 0 到 N 行) / 键位 (贴底); 反馈行只有第 1 页有 (解锁与粘性的结果),
	// 信息区只有设置页有, 两者占的行都在 body 里预先扣掉。
	// 上游状态并进第 1 页正文。专属色分两套队列: 供应商一色 (同一家的调度单元同色),
	// api_key 一色 (同一家之内各 key 不同色, 每家从队首取起)。红黄绿的正色留给状态。
	// 颜色表同时登记表键与显示名: 表格按表键查, 事件文案只有拼好的显示名。
	cands := m.sortedCands()
	m.upColors = make(map[string]string, len(cands)*2)
	m.keyColors = make(map[string]string, len(cands)*2)
	provSeen := map[string]bool{}
	keySeen := map[string]int{} // provider -> 该家已分到几个 key 色 (每家从队首取起)
	for _, cand := range cands {
		if cand.Provider != "" && !provSeen[cand.Provider] {
			provSeen[cand.Provider] = true
			col := provPalette[(len(provSeen)-1)%len(provPalette)]
			colorize(m.upColors, cand.Provider, cand.ProviderDisp, col)
		}
		if cand.Key != "" {
			if _, ok := m.keyColors[cand.Key]; !ok {
				n := keySeen[cand.Provider]
				keySeen[cand.Provider] = n + 1
				colorize(m.keyColors, cand.Key, cand.KeyDisp, keyPalette[n%len(keyPalette)])
			}
		}
	}
	// 逻辑名专属色: 配置里的逻辑名 (含组名) 按窗口内请求的衰减权重降序分色 (同权重按
	// 字典序), 与上游的分配互不影响, 留给各页的名称单元格 (目前是 events 页的标识列)。
	names := m.weightOrder(m.cachedLogicalNames(), time.Now())
	m.logicalColors = make(map[string]string, len(names))
	for i, name := range names {
		m.logicalColors[name] = logicalPalette[i%len(logicalPalette)]
	}
	m.drawHeader(c)
	m.drawTabs(c)
	body := m.bodyRows()
	// 第 1 页的操作反馈 (解锁 / 粘性) 单独占键位提示上方一行: 屏幕底部从此是
	// 内容 / 反馈 / 键位, 反馈不挤进本来就长的键位行。有反馈时内容区让出一行。
	msg := m.flowMsgLine()
	if msg != "" {
		body = max(3, body-1)
	}
	// 设置页底部信息区 (常驻告警 + 瞬时结果 + 临时输入) 同样随内容动态占行: 有几行扣
	// 几行, 没有信息时一行都不占。
	if m.tab == tabSettings && m.prio != nil {
		if info := m.prio.infoRows(time.Now()); info > 0 {
			body = max(3, body-info)
		}
	}
	switch m.tab {
	case tabActive:
		m.drawFlow(c, body)
	case tabEvents:
		m.drawEvents(c, body)
	case tabSettings:
		m.drawSettings(c, body)
	}
	// 补空行把键位提示压到最后一行 (有反馈行时把反馈压在键位行上面)。注意别把
	// countLines() 写进循环条件: 它每轮都在长, 条件会自己收紧, 循环提前结束 (屏幕上
	// 就是"提示浮在中间")。
	last := m.rows - 1
	if msg != "" {
		last--
	}
	for c.countLines() < last {
		c.line("")
	}
	if msg != "" {
		c.line(msg)
	}
	c.last(m.hint())
	// 万一体内容本身高过终端 (极小的窗口), 按行裁掉尾部, 别让提示被顶出屏幕。
	return "\x1b[H" + c.clip(m.rows)
}

// bodyRows 是内容区行数上限: 固定区占 标题 + 实时状态 + 统计状态 + 页签 + 键位, 这里
// 尚未扣第 1 页的操作反馈行与设置页的底部信息区 —— 调用方 draw() 按 flowMsgLine 与
// infoRows 逐行扣除, 剩下的才是三列表格能用到的行数。布局不用空行做分隔, 屏幕上每一行
// 都是内容、反馈、信息区或键位。
func (m *tuiModel) bodyRows() int {
	if body := m.rows - 3 - m.statusRows; body >= 3 {
		return body
	}
	return 3
}

func (c *tuiCanvas) countLines() int { return bytes.Count(c.b.Bytes(), []byte("\n")) }

// clip 最多保留 n 行 (第 n 行的换行也去掉)。只在内容高过终端时才会真的裁。
func (c *tuiCanvas) clip(n int) string {
	b := c.b.Bytes()
	count, cut := 0, len(b)
	for i, ch := range b {
		if ch != '\n' {
			continue
		}
		count++
		if count == n {
			cut = i
			break
		}
	}
	if count < n {
		return string(b)
	}
	end := cut
	if end < len(b) && b[end-1] == '\r' {
		end--
	}
	return string(b[:end]) + "\x1b[K"
}

// last 画最后一行: 不带换行。整屏最后再换行会把光标顶出屏幕触发滚动, 屏幕上移一行,
// 于是贴着底部的键位提示看起来跑到了中间 (TUI 最常见的坑)。
func (c *tuiCanvas) last(s string) {
	if tuiWidth(s) > c.cols {
		s = tuiTrunc(s, c.cols)
	}
	c.b.WriteString(s)
	c.b.WriteString("\x1b[K")
}

func (m *tuiModel) hint() string {
	if m.tab == tabEvents && m.evPrompt != nil {
		return tuiEditBg + tuiPad(tuiIndent+m.evPrompt.label+" "+m.evPrompt.buffer+" ", m.cols-1) + tuiReset
	}
	if m.tab == tabSettings {
		plus := "调值"
		eqHint := "= 输入" // 全局参数面板: = 在原数值处原位输入
		if e := m.prio; e != nil && e.focus == 0 {
			plus, eqHint = "组内移成员", "= 提示" // 分组面板: +/- 调组内顺序, = 只提示
		}
		return "  g/m 换面板  j/k 移动  +/- " + plus + "  " + eqHint + "  s 保存" +
			"  h 热加载  q 退出  (" + m.prioHint() + ")"
	}
	base := "  1-3 或 Tab 切页   up/down/PgUp/PgDn 滚动   r 重读日志   q 退出"
	switch m.tab {
	case tabActive:
		// 80 列终端里也要保住末尾的 q 退出, 所以用 2 空格分隔; 窗口信息放尾巴。
		base = "  hjkl 光标  Esc 清光标  u 解锁  Enter 置偏好  c 清除  r 重读  Tab 切页  q 退出"
		// R 只在上游表行生效 (§6 按键表第 3 行): 光标不在上游行时既不显示提示, 按键也无动作。
		if m.onUpstreamRow() {
			base = "  hjkl 光标  Esc 清光标  u 解锁  R 重置并发  Enter 置偏好  c 清除" +
				"  r 重读  Tab 切页  q 退出"
		}
		base += "   ("
		if m.pageTotal > 0 {
			win := m.pageWin
			if win <= 0 {
				win = m.bodyRows()
			}
			base += "行 " + strconv.Itoa(m.pageTop+1) + "-" +
				strconv.Itoa(min(m.pageTop+win, m.pageTotal)) + "/" + strconv.Itoa(m.pageTotal) + ", "
		}
		base += "窗口 " + durStr(m.window) + ")"
	case tabEvents:
		base = "  f 筛选   t 时间范围   c 清除筛选   up/down/PgUp/PgDn 滚动   r 重读日志   q 退出"
		if m.evMsg != "" {
			base = tuiYell + tuiIndent + m.evMsg + tuiReset + base
		}
		base += "   (events: 最新的在最上面)"
	}
	return base
}

// flowMsgLine 是第 1 页的操作反馈行 (解锁 / 置偏好 / 清除偏好): 成功黄字, 失败红字;
// 没有反馈时返回空串 (不占行)。它单独占键位提示上方一行。
func (m *tuiModel) flowMsgLine() string {
	if m.tab != tabActive || m.flowMsg == "" {
		return ""
	}
	col := tuiYell
	if m.flowErr {
		col = tuiRed
	}
	return col + tuiIndent + m.flowMsg + tuiReset
}

// prioHint 是 settings 页提示行右侧那句: 改的是哪份配置文件。
func (m *tuiModel) prioHint() string {
	if m.prio == nil {
		return "未装载"
	}
	if m.prio.err != "" {
		return "配置读不到"
	}
	return filepath.Base(m.prio.config)
}

// uptime 是顶栏「运行」的时长: 观测面带服务启动时刻 (started_at) 时用服务端的,
// 否则退回 TUI 自己的启动时刻 (老对端 / 无观测面)。
func (m *tuiModel) uptime() string {
	if ts, err := time.Parse(time.RFC3339Nano, m.pulse.StartedAt); err == nil && !ts.IsZero() {
		return durStr(time.Since(ts))
	}
	return durStr(time.Since(m.start))
}

func (m *tuiModel) drawHeader(c *tuiCanvas) {
	src := "同进程"
	if m.stateURL != "" {
		src = m.stateURL
	}
	live := tuiGreen + "live" + tuiReset
	if !m.live {
		live = tuiRed + "no-state" + tuiReset
	}
	// 第 1 行整行都用前景色: 灰字在深色终端上太弱。
	// 版本号 (buildVersion) 跟着程序名, 用灰字弱化, 不抢观测信息。
	c.line(tuiIndent + "tollgate tui" +
		" " + tuiGray + buildVersion() + tuiReset +
		"  观测 " + src +
		"   监听 " + m.listen + "   日志 " + m.logPath)
	// 第 2 行实时状态: 此刻正在发生什么 (连接 / 路由 / 首字节 / 字节速率 / 运行 / 窗口)。
	// 第 3 行统计状态: 窗口内的累计计数 (读日志 / 请求 / 错误 / 换候选 / token), 报错放行末。
	// 两行各固定一行, 超宽由 line 截断 (不再折行)。
	rows := m.routeRows()
	a := aggRoutes(rows)
	c.line(tuiIndent + "状态 " + live +
		"   进行中 " + strconv.Itoa(len(m.pulse.Active)) +
		"   路由 " + strconv.Itoa(len(rows)) + " 条" +
		"   首字节 " + m.ttfbCell(a) +
		"   流量 " + humanRate(m.flowRate) +
		"   运行 " + m.uptime() +
		"   窗口 " + durStr(m.window))
	stats := "已读日志 " + strconv.Itoa(m.scanned) + " 条   " +
		strconv.Itoa(a.reqs) + " 请求   " + strconv.Itoa(a.errs) + " 错误   " +
		strconv.Itoa(a.fb) + " 次换候选   " + strings.TrimLeft(humanTokens(a.total), " ") +
		" token (缓存 " + a.cache + ")"
	if e := m.lastError(); e != "" {
		stats += "   " + tuiYell + e + tuiReset
	}
	c.line(tuiIndent + stats)
	m.statusRows = 2
}

// drawTabs 画页签行; 上游状态不放在顶端, 并进第 1 页正文。
func (m *tuiModel) drawTabs(c *tuiCanvas) {
	var b strings.Builder
	b.WriteString(tuiIndent)
	for i, name := range tuiTabs {
		if i == m.tab {
			b.WriteString(tuiRev + " " + name + " " + tuiReset)
		} else {
			b.WriteString(" " + strconv.Itoa(i+1) + " " + name + " ")
		}
		b.WriteString(" ")
	}
	c.line(b.String())
}
