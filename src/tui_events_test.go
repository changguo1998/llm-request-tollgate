// tui_events_test.go: 事件流显示合并 —— 同一秒同一请求的阶段切换连成一条链,
// 桥接阶段去重取信息量更多的表达, req=0 的事件不合并, 跨秒拆条。
package main

import (
	"sort"
	"strings"
	"testing"
	"time"
)

// mergeEventChain: 相邻过渡的桥接阶段只留一个; 同词两种写法 (sem 与 sem(u1)) 取带参数
// 的那个; 真正不同的过渡词 (fail / switch / new …) 直接相接。
func TestMergeEventChain(t *testing.T) {
	cases := []struct {
		msgs []string
		want string
	}{
		{[]string{"new(a) → sem(u1)", "sem(u1) → freq(u1)", "freq(u1) → queue(u1/real-1)"},
			"new(a) → sem(u1) → freq(u1) → queue(u1/real-1)"},
		// 桥接阶段两种写法: 取信息量更多的 (sem(u1) 优于 sem)。
		{[]string{"new(a) → sem(u1)", "sem → reject(quota 05:00)"},
			"new(a) → sem(u1) → reject(quota 05:00)"},
		// 不同过渡词直接相接 (fail 之后 switch)。
		{[]string{"send → fail(502)", "switch(u2/real-2) → sem(u2)"},
			"send → fail(502) → switch(u2/real-2) → sem(u2)"},
		{[]string{"send → recv", "recv → ok(200)"},
			"send → recv → ok(200)"},
		// 单独一条原样返回; 空输入给空串。
		{[]string{"switch(u2/real-2) → sem(u2)"},
			"switch(u2/real-2) → sem(u2)"},
		{nil, ""},
	}
	for _, c := range cases {
		if got := mergeEventChain(c.msgs); got != c.want {
			t.Errorf("mergeEventChain(%v) 应为 %q, 得到 %q", c.msgs, c.want, got)
		}
	}
}

// mergedEventRows: 同一秒内同一请求的连续切换并成一条链; 请求间互插也能各归各;
// req=0 的锁事件不合并、原样一行; 跨秒的链拆成两条。
func TestMergedEventRows(t *testing.T) {
	m := newTUIModel("cfg")
	sec := time.Now().Truncate(time.Second)
	m.events = append(m.events,
		routeEvent{Ts: sec, Req: 1, Logical: "a", Kind: "stage", Msg: "new(a) → sem(u1)"},
		routeEvent{Ts: sec, Req: 0, Logical: "", Kind: "lock", Upstream: "ustc", Msg: "lock(quota def 05:00)"},
		routeEvent{Ts: sec, Req: 2, Logical: "b", Kind: "stage", Msg: "new(b) → sem(u2)"},
		routeEvent{Ts: sec, Req: 1, Logical: "a", Kind: "stage", Msg: "sem(u1) → freq(u1)"},
		routeEvent{Ts: sec, Req: 2, Logical: "b", Kind: "stage", Msg: "sem(u2) → freq(u2)"},
		routeEvent{Ts: sec.Add(time.Second), Req: 2, Logical: "b", Kind: "stage", Msg: "freq(u2) → queue(u2/real-2)"},
	)
	rows := m.mergedEventRows()

	got := map[uint64][]struct {
		ts  time.Time
		msg string
	}{}
	lockRows := 0
	for _, r := range rows {
		if r.Req == 0 {
			lockRows++
			if r.Msg != "lock(quota def 05:00)" {
				t.Errorf("锁事件应原样一行, 得到 %q", r.Msg)
			}
			continue
		}
		got[r.Req] = append(got[r.Req], struct {
			ts  time.Time
			msg string
		}{r.Ts, r.Msg})
	}
	if lockRows != 1 {
		t.Errorf("锁事件应占 1 行, 得到 %d", lockRows)
	}
	// 请求 a: 同一秒两段并成一条链。
	if want := []string{"new(a) → sem(u1) → freq(u1)"}; !msgsAt(got[1], want) {
		t.Errorf("请求 a 应为 %v, 得到 %v", want, got[1])
	}
	// 请求 b: 同秒一条 + 跨秒一条 (从断点接着出); 显示按时间倒序, 断言先按时间排好。
	if want := []string{"new(b) → sem(u2) → freq(u2)", "freq(u2) → queue(u2/real-2)"}; !msgsAt(got[2], want) {
		t.Errorf("请求 b 应为 %v, 得到 %v", want, got[2])
	}
	// 时间列按秒: 跨秒的那条带下一秒钟。
	for _, r := range rows {
		if r.Req == 2 && r.Msg == "freq(u2) → queue(u2/real-2)" && !r.Ts.Equal(sec.Add(time.Second)) {
			t.Errorf("跨秒条目的时间应为 %v, 得到 %v", sec.Add(time.Second), r.Ts)
		}
	}
}

// msgsAt 按时间升序取出消息并比对 (mergedEventRows 返回的是最新的在前)。
func msgsAt(rows []struct {
	ts  time.Time
	msg string
}, want []string) bool {
	sorted := append([]struct {
		ts  time.Time
		msg string
	}{}, rows...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ts.Before(sorted[j].ts) })
	got := make([]string, len(sorted))
	for i, r := range sorted {
		got[i] = r.msg
	}
	return eqSlice(got, want)
}

func eqSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// colorEventBody: 失败结局 fail(原因) 红字, 异常过渡词 switch / retry 黄字, 收尾词
// ok(200) 绿字; 阶段词参数里的调度单元 (供应商 + api_key) 各取专属色, queue 的模型段与
// new(逻辑名) 不动, 配置里没有的名字原样保留。
func TestColorEventBody(t *testing.T) {
	m := newTUIModel("cfg")
	m.upColors = map[string]string{"ustc": "\x1b[36m", "ark": "\x1b[35m"}
	m.keyColors = map[string]string{"k1": "\x1b[96m"}
	ustc, key := m.upName("ustc"), m.upName("ark")
	sched := m.colorSchedLabel("ustc(k1)")
	cases := []struct{ in, want string }{
		{"new(gpt-5) → sem(ustc)", "new(gpt-5) → sem(" + m.upName("ustc") + ")"},
		// 多 api_key 的供应商: 括号里的 key 另取一色
		{"sem(ustc(k1)) → freq", "sem(" + sched + ") → freq"},
		// queue 只写模型: 不上色
		{"freq → queue(real-1)", "freq → queue(real-1)"},
		{"queue(real-1) → send", "queue(real-1) → send"},
		// 换候选: 整词黄字, 参数里的调度单元保持专属色 (reset 之后补回黄色)
		{"switch(ark/real-2) → sem(ark)",
			tuiYell + "switch(" + key + tuiYell + "/real-2)" + tuiReset +
				" → sem(" + key + ")"},
		// 同一家的另一把 key: 候选写成 供应商(key)/模型
		{"switch(ustc(k1)/real-2) → sem(ustc(k1))",
			paintOver(tuiYell, "switch("+sched+"/real-2)") + " → sem(" + sched + ")"},
		// 同候选重试: 参数里没有专属色时整词黄字
		{"retry(u1/real-1) → sem(u1)", tuiYell + "retry(u1/real-1)" + tuiReset + " → sem(u1)"},
		{"send → fail(502)", "send → " + tuiRed + "fail(502)" + tuiReset}, // 失败结局红字
		// 发出前被挡: 正文其余文字是前景色, 括号里的锁种按统一锁色
		{"sem → reject(quota 05:00)", "sem → reject(" + tuiRedBright + "quota" + tuiReset + " 05:00)"},
		{"sem → reject(rate 30s)", "sem → reject(" + tuiMagentaBright + "rate" + tuiReset + " 30s)"},
		{"sem → reject(backoff-timeout)", "sem → reject(backoff-timeout)"}, // 带连字符的退避超时不是锁种
		// 锁 / 探测事件的正文: 锁种词按统一锁色, 其余保持前景色
		{"lock(quota 05:00)", "lock(" + tuiRedBright + "quota" + tuiReset + " 05:00)"},
		{"lock(lowperf peak 2.0 / avg 1.0 05:00)",
			"lock(" + tuiYell + "lowperf" + tuiReset + " peak 2.0 / avg 1.0 05:00)"},
		{"probe → fail(timeout) → lock(breaker 05:00)",
			"probe → " + tuiRed + "fail(timeout)" + tuiReset + " → lock(" + tuiRed + "breaker" + tuiReset + " 05:00)"},
		{"backoff", tuiYellBright + "backoff" + tuiReset},                             // 退避事件的裸词
		{"send → fail(quota)", "send → " + paintOver(tuiRed, "fail(quota)")},          // fail 的参数是错误归类, 不是锁
		{"new(gpt-5) → sem(nope)", "new(gpt-5) → sem(nope)"},                          // 配置里没有的上游
		{"send → recv → ok(200)", "send → recv → " + tuiGreen + "ok(200)" + tuiReset}, // 收尾词绿字
		{"probe → ok", "probe → ok"},                                                  // 探测成功不是收尾词, 不上色
	}
	for _, c := range cases {
		if got := m.colorEventBody(c.in); got != c.want {
			t.Errorf("colorEventBody(%q) 应为 %q, 得到 %q", c.in, c.want, got)
		}
	}
	_ = ustc
}

// eventWho: 标识列的请求逻辑名带专属色; 配置里没有的名字不上色。没有排序表时编号不着色。
func TestEventWhoLogicalColor(t *testing.T) {
	m := newTUIModel("cfg")
	m.logicalColors = map[string]string{"gpt-5": "\x1b[36m"}
	want := "12/" + "\x1b[36m" + "gpt-5" + tuiReset
	if got := m.eventWho(routeEvent{Req: 12, Logical: "gpt-5"}, nil); got != want {
		t.Errorf("标识应为 %q, 得到 %q", want, got)
	}
	if got := m.eventWho(routeEvent{Req: 12, Logical: "gone"}, nil); got != "12/gone" {
		t.Errorf("配置里没有的逻辑名应原样输出, 得到 %q", got)
	}
}

// 请求编号后两位按内存记录里的编号排序下标上色: 相邻编号拿到不同颜色, 分钟基数那段保持
// 前景色; 记录乱序也按数值排序取下标。
func TestEventWhoReqColor(t *testing.T) {
	m := newTUIModel("cfg")
	rows := []routeEvent{{Req: 300}, {Req: 102}, {Req: 101}, {}, {Req: 102}}
	ranks := rankNumbers(rows)
	for req, want := range map[uint64]int{101: 0, 102: 1, 300: 2} {
		if got := ranks[req]; got != want {
			t.Errorf("编号 %d 的下标应为 %d, 得到 %d (表 %v)", req, want, got, ranks)
		}
	}
	if _, ok := ranks[0]; ok {
		t.Errorf("req=0 不该进排序表: %v", ranks)
	}
	got := m.eventWho(routeEvent{Req: 102}, ranks)
	want := "1" + numberColor(1) + "02" + tuiReset
	if got != want {
		t.Errorf("编号 102 的标识应为 %q, 得到 %q", want, got)
	}
	if c1, c2 := numberColor(0), numberColor(1); c1 == c2 {
		t.Errorf("相邻下标应拿到不同颜色, 都是 %q", c1)
	}
	// 两位数的编号整串上色; 颜色表里既有红黄绿 (语义色在这里不表意, 只用来看编号)。
	short := m.eventWho(routeEvent{Req: 7}, map[uint64]int{7: 3})
	if want := numberColor(3) + "7" + tuiReset; short != want {
		t.Errorf("两位数编号应整串上色 %q, 得到 %q", want, short)
	}
}

// 排序下标按内存里的事件记录算, 不跟着显示走: 滚动与筛选都不改颜色; 事件记录里没有的
// 编号 (比如时间范围筛选读回来的老记录) 不上色。
func TestReqRanksStableAcrossViews(t *testing.T) {
	m := newTUIModel("cfg")
	m.events = []routeEvent{{Req: 300}, {Req: 101}, {Req: 102}}
	base := m.reqRanks()
	if base[101] != 0 || base[102] != 1 || base[300] != 2 {
		t.Fatalf("内存记录的排序下标不对: %v", base)
	}
	// 时间范围筛选把显示数据换成日志读回的行, 下标表不变。
	m.ev.from = time.Now().Add(-time.Hour)
	m.ev.rows = []routeEvent{{Req: 101}, {Req: 102}}
	if got := m.reqRanks(); !eqRanks(got, base) {
		t.Errorf("切换时间范围后下标表不该变: %v -> %v", base, got)
	}
	// 文本筛选只改显示行, 下标表不变。
	m.ev.text = "ok"
	if got := m.reqRanks(); !eqRanks(got, base) {
		t.Errorf("文本筛选后下标表不该变: %v -> %v", base, got)
	}
	// 第 1 页与第 2 页用同一套下标: 进行中的请求也按同一编号取同一色。
	f := flow{ID: 102, Logical: "g1"}
	m.pulse.Active = []flow{f}
	if got, want := m.flowLines()[0].head[0], reqLabel(102, base); got != want {
		t.Errorf("第 1 页编号应取同一套颜色 %q, 得到 %q", want, got)
	}
}

// eqRanks 比两张「编号 -> 下标」表是否一致。
func eqRanks(a, b map[uint64]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// 逻辑名名单按配置里的逻辑名 (含组名) 字典序缓存; 分色按权重降序, 无请求时按字典序垫底。
func TestLogicalNameColors(t *testing.T) {
	m := newTUIModel(stickyFixture(t))
	names := m.cachedLogicalNames()
	if !eqSlice(names, []string{"m1", "m2"}) {
		t.Fatalf("逻辑名应为字典序的 m1 / m2, 得到 %v", names)
	}
	order := m.weightOrder(names, time.Now())
	colors := make(map[string]string, len(order))
	for i, name := range order {
		colors[name] = logicalPalette[i%len(logicalPalette)]
	}
	if got := logicalPalette[0]; got != "\x1b[34m" || logicalPalette[1] != "\x1b[35m" || logicalPalette[2] != "\x1b[36m" {
		t.Errorf("最先分配的三个颜色应是标准色 (蓝/品红/青), 得到 %v", logicalPalette[:3])
	}
	if colors["m1"] == colors["m2"] {
		t.Errorf("两个逻辑名不该同色: %v", colors)
	}
	if colors["m1"] != logicalPalette[0] || colors["m2"] != logicalPalette[1] {
		t.Errorf("无请求时字典序靠前的逻辑名应先拿标准色, 得到 %v", colors)
	}
}

// 第 2 页: 标识列的逻辑名与正文里的供应商名带专属色; 失败结局红字, 收尾词绿字,
// 其余文字是前景色。
func TestDrawEventsColors(t *testing.T) {
	m := newTUIModel("cfg")
	m.logicalColors = map[string]string{"gpt-5": "\x1b[36m"}
	m.upColors = map[string]string{"ustc": "\x1b[36m"}
	m.events = []routeEvent{
		{Ts: time.Now(), Req: 12, Logical: "gpt-5", Kind: "stage", Msg: "new(gpt-5) → sem(ustc)"},
		{Ts: time.Now().Add(-time.Second), Req: 13, Logical: "gpt-5", Kind: "error",
			Msg: "send → fail(502)"},
		{Ts: time.Now().Add(-2 * time.Second), Req: 14, Logical: "gpt-5", Kind: "ok",
			Msg: "recv → ok(200)"},
	}
	c := &tuiCanvas{cols: 120}
	m.drawEvents(c, 20)
	out := c.b.String()
	// 编号 12 是这一屏最小的编号 (下标 0): 整串两位数都算「后两位」, 按色表上色。
	who := numberColor(0) + "12" + tuiReset + "/" + "\x1b[36m" + "gpt-5" + tuiReset
	if !strings.Contains(out, who) {
		t.Errorf("标识列的编号与逻辑名没带专属色 %q", who)
	}
	body := "sem(" + "\x1b[36m" + "ustc" + tuiReset + ")"
	if !strings.Contains(out, body) {
		t.Errorf("正文里的供应商名没带专属色 %q", body)
	}
	if ok := tuiGreen + "ok(200)" + tuiReset; !strings.Contains(out, ok) {
		t.Errorf("成功收尾词应为绿字 %q, 实际没有", ok)
	}
	if fail := tuiRed + "fail(502)" + tuiReset; !strings.Contains(out, fail) {
		t.Errorf("失败结局应为红字 %q, 实际没有", fail)
	}
}

// wrapEventMsg: 宽度不够时在箭头之前断开 (续行以 "→ " 开头, 比首行少缩进 2 列);
// 回退的转折词 switch / retry 例外: 断在箭头之后, 转折的那一步自成一行;
// 单个阶段词超过可用宽度时才截断 (末尾 ~), 不另找断点。
func TestWrapEventMsg(t *testing.T) {
	cases := []struct {
		msg   string
		width int
		want  []string
	}{
		{"new(a) → sem(u1)", 40, []string{"new(a) → sem(u1)"}},
		{"new(a) → sem(u1) → freq(u1)", 20, []string{"new(a) → sem(u1)", "→ freq(u1)"}},
		{"new(a) → sem(ustc) → freq(ustc) → queue(ustc/real-1) → send", 40,
			[]string{"new(a) → sem(ustc) → freq(ustc)", "→ queue(ustc/real-1) → send"}},
		// 换候选: 转折词另起一行 (放在上一行的箭头之后)。
		{"send → fail(502) → switch(u2/real-2) → sem(u2)", 24,
			[]string{"send → fail(502) →", "switch(u2/real-2)", "→ sem(u2)"}},
		// 上一行放不下箭头时退回老规矩 (断在箭头之前)。
		{"send → fail(502) → retry(u1)", 17, []string{"send → fail(502)", "→ retry(u1)"}},
		// 上一行放得下箭头: 仍是转折词另起一行。
		{"send → fail(502) → retry(u1)", 19, []string{"send → fail(502) →", "retry(u1)"}},
		{"abcdefghijkl", 8, []string{"abcdefg~"}}, // 没有箭头: 整词截断
		{"abcdefghijkl → b", 8, []string{"abcdefg~", "→ b"}},
		{"a → bbbbbbbbbbbbbbbbbbbb", 10, []string{"a", "→ bbbbb~"}},
	}
	for _, c := range cases {
		got := wrapEventMsg(c.msg, c.width)
		if !eqSlice(got, c.want) {
			t.Errorf("wrapEventMsg(%q, %d) 应为 %q, 得到 %q", c.msg, c.width, c.want, got)
		}
		if c.width > eventWrapGap+4 {
			for i, ln := range got {
				if i > 0 && !strings.HasPrefix(ln, "→ ") && !isTurnWord(ln) {
					t.Errorf("续行 %q 应以 \"→ \" 开头 (转折词除外)", ln)
				}
				if tuiWidth(ln) > c.width {
					t.Errorf("第 %d 行超出列宽: %q (%d > %d)", i+1, ln, tuiWidth(ln), c.width)
				}
				if strings.HasSuffix(strings.TrimRight(ln, " "), "→") && !isTurnWord(got[min(i+1, len(got)-1)]) {
					t.Errorf("第 %d 行不该以箭头结尾: %q", i+1, ln)
				}
			}
		}
	}
}

// 第 2 页的事件条目: 终端放不下整条链时换行, 新行相对该条第一行的事件列开头缩进
// 2 字符, 断点只落在箭头之前。
func TestDrawEventsWrapsEventChain(t *testing.T) {
	m := newTUIModel("cfg")
	m.events = []routeEvent{{Ts: time.Now(), Req: 7, Logical: "gpt-5", Kind: "stage",
		Msg: "new(gpt-5) → sem(ustc) → freq(ustc) → queue(ustc/real-1) → send → recv"}}
	c := &tuiCanvas{cols: 60}
	m.drawEvents(c, 20)

	lines := strings.Split(strings.TrimSuffix(stripANSI(c.b.String()), "\r\n"), "\r\n")
	first := -1
	for i, ln := range lines {
		if strings.Contains(ln, "new(gpt-5)") {
			first = i
			break
		}
	}
	if first < 0 {
		t.Fatalf("没画出事件条目: %q", lines)
	}
	evCol := strings.Index(lines[first], "new(gpt-5)")
	if evCol < 0 {
		t.Fatalf("首行找不到事件正文: %q", lines[first])
	}
	if got := strings.TrimRight(lines[first], " "); strings.HasSuffix(got, "→") {
		t.Errorf("首行不该以箭头结尾: %q", got)
	}
	if len(lines[first:]) < 2 {
		t.Fatalf("宽度不够时应折行, 实际只有一行: %q", lines[first])
	}
	for _, ln := range lines[first+1:] {
		ind := len(ln) - len(strings.TrimLeft(ln, " "))
		if ind != evCol+eventWrapGap {
			t.Errorf("续行缩进应为 %d (事件列 %d + %d), 得到 %d: %q",
				evCol+eventWrapGap, evCol, eventWrapGap, ind, ln)
		}
		if rest := ln[ind:]; !strings.HasPrefix(rest, "→ ") {
			t.Errorf("续行应以 \"→ \" 开头: %q", rest)
		}
	}
	if tuiWidth(lines[first]) > 60 {
		t.Errorf("首行超出终端宽度: %q (%d 列)", lines[first], tuiWidth(lines[first]))
	}
}

// 事件页窗口按显示行装: 滚动到底时窗口钉在尾部, 只画得下的条目, 位置行写总条数。
func TestDrawEventsWindowClamps(t *testing.T) {
	m := newTUIModel("cfg")
	now := time.Now()
	for i := 0; i < 10; i++ {
		m.events = append(m.events, routeEvent{
			Ts: now.Add(time.Duration(i) * time.Second), Req: uint64(i + 1),
			Logical: "lg", Kind: "ok", Msg: "ev" + itoa(i),
		})
	}
	m.scroll[tabEvents] = 1 << 20 // G 键式超界滚动, 应被夹到 rows-limit
	m.tab = tabEvents
	c := &tuiCanvas{cols: 120}
	m.drawEvents(c, 6) // limit = body-4 = 2
	out := stripANSI(c.b.String())
	if !strings.Contains(out, "10 行, 当前 9-10") {
		t.Fatalf("位置行应写 10 行与窗口 9-10:\n%s", out)
	}
	for _, want := range []string{"ev0", "ev1"} {
		if !strings.Contains(out, want) {
			t.Errorf("窗口里应看到最早的 %s:\n%s", want, out)
		}
	}
	for _, gone := range []string{"ev9", "ev5"} {
		if strings.Contains(out, gone) {
			t.Errorf("窗口外的 %s 不该出现:\n%s", gone, out)
		}
	}
}
