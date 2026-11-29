package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 观测面: 进行中的请求进出、事件序号只取增量、快照字段齐全 (TUI 就靠这些字段画表)。
func TestViewFlowAndEvents(t *testing.T) {
	a, err := newApp(&Config{Listen: "127.0.0.1:0", LogPath: filepath.Join(t.TempDir(), "req.jsonl")})
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	defer func() {
		if a.logW != nil {
			a.logW.Close()
		}
	}()

	id := a.flowStart("m1", "agent-x", "/v1/chat/completions", true)
	a.flowStage(id, "up1", "real-m1", stageSend, "backoff", time.Now().Add(3*time.Second), 2)
	act := a.flowActives()
	if len(act) != 1 {
		t.Fatalf("进行中的请求应有一条, 得到 %d", len(act))
	}
	f := act[0]
	if f.ID != id || f.Logical != "m1" || f.Source != "agent-x" || !f.Stream {
		t.Errorf("进行中请求的字段不对: %+v", f)
	}
	if f.Up != "up1" || f.Model != "real-m1" || f.Attempt != 2 {
		t.Errorf("候选状态不对: %+v", f)
	}
	if len(f.Tries) != 1 || f.Tries[0].Up != "up1" || f.Tries[0].Cur != stageSend {
		t.Errorf("每尝试的阶段数据不对: %+v", f.Tries)
	}
	if f.Tries[0].CurAt == 0 {
		t.Errorf("当前阶段的进入时刻应填进 CurAt: %+v", f.Tries[0])
	}

	// 事件游标: 只取增量, 且序号单调。
	a.evAdd("lock", "", "up1", "", "锁 quota 10m0s")
	since := a.snapshot(0).MaxSeq
	if since != 1 {
		t.Fatalf("游标应为 1, 得到 %d", since)
	}
	a.evAdd("error", "m1", "up1", "", "status 500")
	evs, max := a.eventsSince(since)
	if len(evs) != 1 || evs[0].Kind != "error" || max != 2 {
		t.Fatalf("增量事件不对: %+v max=%d", evs, max)
	}
	if n, _ := a.eventsSince(max); len(n) != 0 {
		t.Fatalf("游标之后不该再有事件: %+v", n)
	}

	// 结束即出表, 事件流不受影响。
	a.flowEnd(id)
	if got := len(a.flowActives()); got != 0 {
		t.Fatalf("结束后进行中应为 0, 得到 %d", got)
	}
}

// 卡住原因的倒计时按快照时刻现算: 同一请求不改阶段, 截止时刻一到, 下一次快照的剩余就变
// (不是冻在阶段上报那一刻的值)。
func TestFlowGateCountdownTicks(t *testing.T) {
	a, err := newApp(&Config{Listen: "127.0.0.1:0", LogPath: filepath.Join(t.TempDir(), "req.jsonl")})
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	defer func() {
		if a.logW != nil {
			a.logW.Close()
		}
	}()

	id := a.flowStart("m1", "", "/v1/chat/completions", false)
	a.flowStage(id, "up1", "real-m1", stageModelWait, "backoff", time.Now().Add(30*time.Second), 1)
	act := a.flowActives()
	if len(act) != 1 {
		t.Fatalf("应有一笔进行中请求, 得到 %d", len(act))
	}
	if !strings.HasPrefix(act[0].Gate, "backoff ") || act[0].Gate == "backoff" {
		t.Fatalf("卡住原因应带倒计时: %q", act[0].Gate)
	}
	// 不改阶段, 只把截止时刻拨到已过期: 剩余归 0, 说明是每拍现算的。
	a.flowMu.Lock()
	a.flows[id].gateUntil = time.Now().Add(-time.Second)
	a.flowMu.Unlock()
	if got := a.flowActives()[0].Gate; got != "backoff 0s" {
		t.Fatalf("过期的卡住原因应为 backoff 0s, 得到 %q", got)
	}
}

// 调度单元快照: 队列 / 锁 / 退避都能被 TUI 看到 (只读, 不改调度状态)。
func TestCandViewSnapshot(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1/v1")
	addTestUp(t, cfg, "u2", "p1", "k1", "m2", "http://127.0.0.1:1/v1", "real-m2")
	cfg.Models["m1"].Name = "real-m1"
	cfg.Groups = map[string][]string{"g-m1": {"u1"}, "g-m2": {"u2"}}
	a := newTestAppCfg(t, cfg)

	c := a.cands["u1"]
	if c == nil {
		t.Fatal("候选没有调度状态")
	}
	c.lockKind(lockQuota, lockQuota, 10*time.Minute, "")
	c.mu.Lock()
	c.inFlight, c.softCap = 2, 3
	// 两层队列各放一笔: 流量队列在调度单元上, 模型队列在候选自己身上。
	c.enqueueLocked(&ticket{c: c, model: "real-m1"}, queueFlow)
	c.enqueueLocked(&ticket{c: c, model: "real-m1"}, queueModel)
	c.mu.Unlock()

	vs := a.candViews()
	if len(vs) != 1 {
		t.Fatalf("同一 (provider, key) 应合成 1 行, 得到 %d", len(vs))
	}
	v := vs[0]
	if v.ID != schedKey("p1", "k1") || v.InFlight != 2 || v.SoftCap != 3 || v.Queue != 1 || v.ModelQueue != 1 {
		t.Errorf("调度单元的计数不对: %+v", v)
	}
	if v.LockMs <= 0 || v.LockWhy != lockQuota {
		t.Errorf("额度锁没被看到: %+v", v)
	}
	// 锁种快照: 当前挡路的锁种各列一条, 带剩余时长。
	if len(v.Groups) != 1 || v.Groups[0].Name != lockQuota || v.Groups[0].LockMs <= 0 {
		t.Errorf("锁种快照不对: %+v", v.Groups)
	}
	// 模型视角: 每条候选一行, 失败数 / 退避 / 熔断锁 / 队列各就各位。
	c.mu.Lock()
	g := c.gate("real-m1")
	g.fails = 2
	g.pausedUntil = time.Now().Add(20 * time.Second)
	c.mu.Unlock()
	c.lockKind(lockBreaker, lockBreaker, 5*time.Minute, "")

	v = a.candViews()[0]
	byModel := map[string]candModelLock{}
	for _, m := range v.Models {
		byModel[m.Model] = m
	}
	m1, ok := byModel["real-m1"]
	if !ok {
		t.Fatalf("real-m1 没出现在模型视角里: %+v", v.Models)
	}
	if m1.Queue != 1 || m1.Fails != 2 || m1.PausedMs <= 0 || m1.LeftMs <= 0 || m1.Why != lockQuota {
		t.Errorf("real-m1 的状态不对: %+v", m1)
	}
	if m2, ok := byModel["real-m2"]; !ok {
		t.Errorf("另一条候选也该出现在模型视角里: %+v", v.Models)
	} else if m2.Fails != 0 || m2.PausedMs != 0 || m2.LeftMs != 0 {
		t.Errorf("没出错的那条候选不该带失败 / 退避 / 锁: %+v", m2)
	}
}

// 终端宽度: ANSI 序列不占列, CJK 占两列 (窄终端丢列与表格对齐都靠它)。
func TestTUIWidthAndTrunc(t *testing.T) {
	if got := tuiWidth("\x1b[32m3\x1b[0m"); got != 1 {
		t.Errorf("ANSI 序列应不占列, 得到 %d", got)
	}
	if got := tuiWidth("正常"); got != 4 {
		t.Errorf("中文应按两列算, 得到 %d", got)
	}
	if got := tuiTrunc("\x1b[31m25\x1b[0m", 4); got != "\x1b[31m25\x1b[0m" {
		t.Errorf("4 列够放 2 字符 + 颜色, 不该截断: %q", got)
	}
	if got := tuiTrunc("abcdef", 4); got != "abc~" {
		t.Errorf("超长应截断并留 ~: %q", got)
	}
	if got := tuiTrunc(tuiRed+"宽宽宽宽"+tuiReset, 4); !strings.HasSuffix(got, tuiReset) {
		t.Errorf("截断带颜色的单元格时要补重置序列, 得到 %q", got)
	}
	// 行总宽不超过画布: 这是"中文不再挤歪表"的守成点。
	// 修饰符用允许集内的 4 (下划线), 不用 1 (加粗)。
	c := &tuiCanvas{cols: 20}
	c.line("\x1b[4m" + strings.Repeat("宽", 30) + "\x1b[0m")
	if w := tuiWidth(strings.SplitN(c.b.String(), "\r\n", 2)[0]); w > 20 {
		t.Errorf("画布行宽超限: %d", w)
	}
}

// routes/events 两页的数据: 归档 + 当前日志一起读, 窗口外的记录不算。
func TestTUIPollLogAcrossArchive(t *testing.T) {
	dir := t.TempDir()
	cur := filepath.Join(dir, "req.jsonl")
	arch := filepath.Join(dir, "req-2020-01-01.jsonl")
	now := time.Now()
	line := func(up, model string, status, ttfb int, ts time.Time) string {
		return `{"ts":"` + ts.Format(time.RFC3339Nano) + `","logical":"m1","upstream":"` + up +
			`","model":"` + model + `","path":"/v1/chat/completions","stream":true,"status":` +
			itoa(status) + `,"fallbacks":1,"ttfb_ms":` + itoa(ttfb) + `,"client":"127.0.0.1:1"}` + "\n"
	}
	if err := os.WriteFile(cur, []byte(line("up1", "real1", 200, 10, now)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(arch, []byte(line("up2", "real2", 500, 12000, now.Add(-time.Hour))), 0o644); err != nil {
		t.Fatal(err)
	}
	// 窗口外: 不该进表
	old := line("up3", "real3", 200, 10, now.Add(-48*time.Hour))
	f, _ := os.OpenFile(cur, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(old)
	f.Close()

	m := newTUIModel("config.json")
	m.logPath, m.window = cur, 6*time.Hour
	m.scannedFiles = map[string]bool{}
	m.logPos, m.logRest = map[string]int64{}, map[string][]byte{}
	m.pollLog()

	if len(m.routes) != 2 {
		t.Fatalf("应有 2 条路由 (当前 + 归档), 得到 %d: %+v", len(m.routes), m.routes)
	}
	var gotArch, gotCur bool
	for _, r := range m.routes {
		switch r.Upstream {
		case "up2":
			gotArch = r.Errs == 1 && len(r.TtfbPts) == 1 && r.TtfbPts[0].ms == 12000
		case "up1":
			gotCur = r.Upstream == "up1" && r.Model == "real1"
		}
	}
	if !gotArch || !gotCur {
		t.Errorf("聚合不对: arch=%v cur=%v", gotArch, gotCur)
	}
	// 事件: 归档里的 500 要在; 仅仅首字节慢 (没有触发锁) 不再单独记事件。
	var hasErr, hasSlow bool
	for _, e := range m.events {
		hasErr = hasErr || e.Kind == "error"
		hasSlow = hasSlow || e.Kind == "slow"
	}
	if !hasErr || hasSlow {
		t.Errorf("事件流应只有 error、不再有 slow: %+v", m.events)
	}
	// 增量: 再追加一行, 只应新增一条记录 (不重复计旧行)
	f, _ = os.OpenFile(cur, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(line("up1", "real1", 200, 10, now))
	f.Close()
	before := m.scanned
	m.pollLog()
	if m.scanned != before+1 {
		t.Errorf("增量读应只多 1 条, 从 %d 到 %d", before, m.scanned)
	}
}

func itoa(n int) string { return itoa64(int64(n)) }

// 供应商与 api_key 各有一套专属色队列: 供应商之间互不重复, 同一家之内的 key 也互不重复,
// 且都不用红 / 黄 / 绿 (状态色)。
func TestUpstreamColors(t *testing.T) {
	m := newTUIModel("cfg")
	m.pulse.Cands = []candView{
		{ID: "a/k1", Provider: "a", Key: "k1"},
		{ID: "a/k2", Provider: "a", Key: "k2"},
		{ID: "b/k1", Provider: "b", Key: "k1"},
		{ID: "c/k1", Provider: "c", Key: "k1"},
	}
	_ = m.draw()
	seen := map[string]bool{}
	for _, p := range []string{"a", "b", "c"} {
		c := m.upColors[p]
		if c == "" {
			t.Fatalf("供应商 %s 没分到颜色", p)
		}
		if c == tuiRed || c == tuiYell || c == tuiGreen {
			t.Errorf("供应商 %s 用了状态色 %q", p, c)
		}
		if seen[c] {
			t.Errorf("供应商 %s 的颜色与别人重复", p)
		}
		seen[c] = true
	}
	// 同一家的两把 key 不同色; 每家的第一把 key 都从队首取色 (两家同色是预期的)。
	if m.keyColors["k1"] == m.keyColors["k2"] {
		t.Errorf("同一家的两把 key 不该同色: %v", m.keyColors)
	}
	for _, k := range []string{"k1", "k2"} {
		c := m.keyColors[k]
		if c == "" || c == tuiRed || c == tuiYell || c == tuiGreen {
			t.Errorf("api_key %s 的颜色不对: %q", k, c)
		}
	}
}

// 供应商名在表格里带上它的专属色 (模型部分不上色), api_key 在括号里另取一色。
func TestUpstreamNameColored(t *testing.T) {
	openTestPTY(t, 60, 120)
	m := newTUIModel("cfg")
	m.tab = tabActive
	m.pulse.Cands = []candView{{ID: "ustc/k1", Provider: "ustc", Key: "k1", SoftCap: 1, KeyCount: 2}}
	raw := m.draw()
	want := m.upColors["ustc"] + "ustc" + tuiReset + "(" + m.keyColors["k1"] + "k1" + tuiReset + ")"
	if !strings.Contains(raw, want) {
		t.Errorf("供应商表首列没带两段专属色 %q", want)
	}
}

// sweepRoutes: 最后一行日志已超出回看窗口的行被删掉, 窗口内的保留; Last 为空的行 (还没
// 消费到日志) 不动。
func TestSweepRoutes(t *testing.T) {
	m := newTUIModel("cfg")
	m.window = time.Hour
	now := time.Now()
	m.routes = map[string]*routeRow{
		"fresh": {Last: now},
		"old":   {Last: now.Add(-2 * time.Hour)},
		"zero":  {},
	}
	m.sweepRoutes()
	if _, ok := m.routes["fresh"]; !ok {
		t.Errorf("窗口内的行不应被删")
	}
	if _, ok := m.routes["zero"]; !ok {
		t.Errorf("Last 为空的行不应被删")
	}
	if _, ok := m.routes["old"]; ok {
		t.Errorf("超窗的行应被删掉")
	}
	if len(m.routes) != 2 {
		t.Errorf("应剩 2 行, 得到 %d: %+v", len(m.routes), m.routes)
	}
}

// 第 2 页的事件回放覆盖当日 + 前一日 (跨天也能看到昨天的结局); 第 1 页的聚合统计
// 仍只算回看窗口 (3h), 与是否跨天无关。
func TestEventReplayRangeAndStatsWindow(t *testing.T) {
	now := time.Now()
	line := func(ts time.Time) []byte {
		return []byte(`{"ts":"` + ts.Format(time.RFC3339Nano) +
			`","logical":"m1","upstream":"u1","model":"r1","path":"/v1/chat/completions","status":200,"queued":true}`)
	}
	cases := []struct {
		name      string
		ts        time.Time
		wantRow   bool
		wantEvent bool
	}{
		{"回看窗口内", now.Add(-2 * time.Hour), true, true},
		{"前一日内但超出回看窗口", now.Add(-4 * time.Hour), false, true},
		{"前一日之前", eventReplayFrom(now).Add(-time.Minute), false, false},
	}
	for _, c := range cases {
		m := newTUIModel("cfg")
		m.window = 3 * time.Hour
		m.absorb(line(c.ts))
		_, hasRow := m.routes["m1\x00u1\x00r1"]
		hasEvent := len(m.events) == 1
		if hasRow != c.wantRow || hasEvent != c.wantEvent {
			t.Errorf("%s: 聚合行 %v (期望 %v), 事件 %v (期望 %v)",
				c.name, hasRow, c.wantRow, hasEvent, c.wantEvent)
		}
	}
}
