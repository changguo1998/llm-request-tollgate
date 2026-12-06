// tui_models_test.go: 第 1 页模型视角的守成测试 (拆分 modelRows 与绘制前的特征测试)。

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 观测面里的队列状态按配置归属补到每个引用它的逻辑名组: 一个候选 (U) 被多个组引用时,
// 每个组各得一行, 都带同样的队列 / 连错状态; 不从别的候选铺开。
func TestModelRowsQueueForAllOwners(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "tollgate.json")
	if err := os.WriteFile(cfg, []byte(`{
	  "providers":{"p1":{"base_url":"http://x"}},
	  "api_keys":{"k1":{"env":"TOLLGATE_MODELROWS_KEY"}},
	  "models":{"m1":{"name":"m1"}},
	  "upstreams":{"u1":{"provider":"p1","key":"k1","model":"m1"}},
	  "groups":{"ga":["u1"],"gb":["u1"]}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	m := newTUIModel(cfg)
	m.pulse.Cands = []candView{{
		ID:     schedKey("p1", "k1"),
		Models: []candModelLock{{Upstream: "u1", Model: "m1", Queue: 2, Fails: 1}},
	}}
	rows := m.modelRows()
	if len(rows) != 2 {
		t.Fatalf("两个组名应各一行, 得到 %d 行: %+v", len(rows), rows)
	}
	seen := map[string]bool{}
	for _, r := range rows {
		if r.logical == "" || r.Queue != 2 || r.Fails != 1 {
			t.Errorf("每行都应归到逻辑名并带上队列状态: %+v", r)
		}
		seen[r.logical] = true
	}
	if !seen["ga"] || !seen["gb"] {
		t.Errorf("两个组名都该出现: %v", seen)
	}
}

// 用过逻辑名的配置候选全部显示: 逻辑名最近用过 (窗口内有非空行) 时, 名下候选链上的
// 上游/模型 无论有没有进过队列都占一行 (未用行 blank 但 forced); 完全没用过的
// 逻辑名仍不出现 (标题与行都没有)。
func TestModelRowsExpandsUsedLogicalCandidates(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "tollgate.json")
	if err := os.WriteFile(cfg, []byte(`{
	  "providers":{"p1":{"base_url":"http://x"},"p2":{"base_url":"http://y"}},
	  "api_keys":{"k1":{"env":"TOLLGATE_MODELROWS_KEY"},"k2":{"env":"TOLLGATE_MODELROWS_KEY2"}},
	  "models":{"m-used":{"name":"m-used"},"m-idle":{"name":"m-idle"},
	            "m-twin":{"name":"m-twin"},"m-other":{"name":"m-other"}},
	  "upstreams":{
	    "u1":{"provider":"p1","key":"k1","model":"m-used"},
	    "u2":{"provider":"p1","key":"k1","model":"m-idle"},
	    "u3":{"provider":"p2","key":"k2","model":"m-twin"},
	    "u4":{"provider":"p2","key":"k2","model":"m-other"}
	  },
	  "groups":{"a":["u1","u2","u3"],"b":["u4"]}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	m := newTUIModel(cfg)
	now := time.Now()
	m.routes = map[string]*routeRow{
		"a\x00u1\x00m-used": {Logical: "a", Upstream: "u1", Model: "m-used",
			Reqs: 1, Last: now},
	}
	m.pulse.Cands = []candView{{
		ID:     schedKey("p1", "k1"),
		Models: []candModelLock{{Upstream: "u1", Model: "m-used"}},
	}}
	rows := m.modelRows()
	if len(rows) != 3 {
		t.Fatalf("逻辑名 a 用过应展开全部 3 个候选, 得到 %d 行: %+v", len(rows), rows)
	}
	// 组内按配置候选链顺序 (与第 3 页分组树同口径): u1/m-used 首选 ->
	// u2/m-idle -> u3/m-twin; 不用过的行靠后与它最近用过无关。
	wantOrder := []string{"u1/m-used", "u2/m-idle", "u3/m-twin"}
	for i, r := range rows {
		if got := r.up + "/" + r.model; got != wantOrder[i] {
			t.Fatalf("组内应按配置优先级排: 第 %d 行 %s != %s", i, got, wantOrder[i])
		}
	}
	seen := map[string]*modelRow{}
	for _, r := range rows {
		seen[r.up+"/"+r.model] = r
	}
	for _, upMod := range []string{"u1/m-used", "u2/m-idle", "u3/m-twin"} {
		r, ok := seen[upMod]
		if !ok {
			t.Errorf("缺少用过逻辑名 a 的候选行 %s: %v", upMod, seen)
			continue
		}
		if r.logical != "a" {
			t.Errorf("%s 应归到 a 组, 得到 logical=%q", upMod, r.logical)
		}
	}
	// 没进过队列的两个候选: blank 但 forced。
	for _, upMod := range []string{"u2/m-idle", "u3/m-twin"} {
		r := seen[upMod]
		if !r.forced || !r.blank() {
			t.Errorf("%s 应是 forced 空行: %+v", upMod, r)
		}
	}
	// 逻辑名 b 没用过: 它的候选不该出现。
	if _, ok := seen["u4/m-other"]; ok {
		t.Errorf("没用过的逻辑名 b 的候选不该出现: %v", seen)
	}
}

// 没用过的模型行: 统计格 (Token / 首字节 / 性能) 留空格对齐, 「最近」占位写 --:--;
// 用过行照常画数值 (含 0/ 与 ---)。
func TestModelTableUnusedRowPlaceholders(t *testing.T) {
	m := flowFixture(t)
	out := stripANSI(m.draw())
	lines := strings.Split(out, "\r\n")
	var unused, used string
	for _, ln := range lines {
		switch {
		case strings.Contains(ln, "u2/real-2b"):
			unused = ln // m2 的未用候选 (forced, 没有请求)
		case strings.Contains(ln, "u1/real-1"):
			used = ln // m1 的用过行
		}
	}
	if used == "" || unused == "" {
		t.Fatalf("应同时有已用与未用行:\n%s", out)
	}
	if !strings.Contains(unused, "--:--") {
		t.Errorf("未用行的「最近」应占位 --:--: %q", unused)
	}
	if strings.Contains(unused, "0/") || strings.Contains(unused, "---") {
		t.Errorf("未用行的统计格应留空 (空格), 不画 0/--- 假数据: %q", unused)
	}
	if !strings.Contains(used, "0/") || !strings.Contains(used, "---") {
		t.Errorf("用过行的统计格应照常画: %q", used)
	}
}

// 模型表统计四列 (Token / 首字节 / 性能 / 最近) 之间用边框竖线分隔; 组名行在
// 同样的列位也画竖线 (穿过分组标题, 不断开)。
func TestModelTableStatsBars(t *testing.T) {
	openTestPTY(t, 60, 140)
	m := flowFixture(t)
	lines := strings.Split(stripANSI(m.draw()), "\r\n")
	barCols := func(s string) []int {
		var idx []int
		for i, r := range s {
			if r == '│' {
				idx = append(idx, i)
			}
		}
		return idx
	}
	var dataIdx, groupIdx []int
	for _, ln := range lines {
		switch {
		case strings.Contains(ln, "u1/real-1"):
			if dataIdx == nil {
				dataIdx = barCols(ln)
			}
		case strings.HasPrefix(strings.TrimSpace(ln), "m1"): // 组名行 (没设粘性, 无倒计时)
			if groupIdx == nil {
				groupIdx = barCols(ln)
			}
		}
	}
	if dataIdx == nil || len(dataIdx) != 3 {
		t.Fatalf("数据行应有 3 条竖线 (Token/首字节/性能 之后): %v\n%s", dataIdx, strings.Join(lines, "\n"))
	}
	if groupIdx == nil || len(groupIdx) != 3 {
		t.Fatalf("组名行也应有 3 条竖线: %v\n%s", groupIdx, strings.Join(lines, "\n"))
	}
	for i := range dataIdx {
		if dataIdx[i] != groupIdx[i] {
			t.Errorf("组名行竖线列位应与数据行一致: data=%v group=%v", dataIdx, groupIdx)
		}
	}
}

// 模型表的格子按同一口径拼: Token = cached/total, 首字节 = 最近/短均/长均/谷 四段,
// 性能 = 最近/短均/长均/峰 四段 (每请求 r*, 无参数时退原始速率); 熔断锁红、退避黄。
func TestDrawModelsRouteCells(t *testing.T) {
	m := newTUIModel("cfg")
	m.cols = 200
	m.rateWin, m.window = time.Hour, 3*time.Hour
	now := time.Now()
	m.routes = map[string]*routeRow{
		"a\x00ustc\x00m1": {
			Logical: "a", Upstream: "ustc", Model: "m1", Reqs: 2,
			Cached: 1000, Total: 2000,
			TtfbPts: []ttfbPoint{{ts: now.Add(-5 * time.Minute), ms: 100},
				{ts: now.Add(-15 * time.Minute), ms: 300}},
			PerfPts: []perfPoint{{ts: now.Add(-time.Minute), c: 500, d: 1000, b: 2000}},
			Last:    now,
		},
	}
	m.pulse.Cands = []candView{{
		ID: "ustc",
		Models: []candModelLock{{
			Model: "m1", Queue: 2, PausedMs: 8000, LeftMs: 300000, Why: "breaker",
		}},
	}}
	c := &tuiCanvas{cols: m.cols}
	m.drawModelsBody(c)
	out := stripANSI(c.b.String())

	if !strings.Contains(out, "ustc/m1") {
		t.Fatalf("模型行没画出来:\n%s", out)
	}
	// Token / 首字节 / 性能三格各自的四段/斜杠串 (首字节与性能的统计在 cell 里现算)。
	gray := func(d string) string { return tuiGray + d + tuiReset }
	// 首字节每段 2 格: 1 位整数 (前景色) + 灰色十分位, 不带单位 (秒)。
	for _, want := range []string{
		humanTokens(1000) + "/" + humanTokens(2000),
		// 首字节四段 (空格分隔): 最近 100ms / 短均 200ms / 长均 200ms / 谷 100ms。
		ttfbNum(100) + " " + ttfbNum(200) + " " + ttfbNum(200) + " " + ttfbNum(100),
		// 性能四段: 单样本 (500 t/s, 无参数退原始速率) 四段同值; 整数 500 + 灰色 0 (500.0)。
		strings.Repeat("500"+gray("0")+" ", 3) + "500" + gray("0"),
		tuiYellBright + "8s" + tuiReset,
		tuiRed + "05:00" + tuiReset,
	} {
		if !strings.Contains(c.b.String(), want) {
			t.Errorf("缺少格子 %q:\n%s", want, out)
		}
	}
}

// 模型表的锁格: 恢复探测中的锁 (LeftMs 为 0, Recover=true) 固定写 00:00,
// 按原因分色; 探测通过后该格才消失。上游表只铺上游粒度锁种, 同一份数据里的熔断锁
// 不在上游表留列。
func TestDrawModelsRouteCellsRecoverLock(t *testing.T) {
	m := newTUIModel("cfg")
	m.cols = 200
	m.rateWin, m.window = time.Hour, 3*time.Hour
	now := time.Now()
	m.routes = map[string]*routeRow{
		"a\x00ustc\x00m1": {Logical: "a", Upstream: "ustc", Model: "m1", Reqs: 1, Last: now},
	}
	m.pulse.Cands = []candView{{
		ID: "ustc", LockRecover: true,
		Groups: []candGroup{{Name: lockQuota, Recover: true}},
		Models: []candModelLock{{Model: "m1", Queue: 2, Recover: true, Why: "breaker"}},
	}}
	c := &tuiCanvas{cols: m.cols}
	m.drawModelsBody(c)
	raw := c.b.String()
	if !strings.Contains(raw, tuiRed+"00:00"+tuiReset) {
		t.Errorf("模型表的熔断锁恢复态应显示红色 00:00:\n%s", stripANSI(raw))
	}
	if !strings.Contains(raw, tuiRedBright+"00:00"+tuiReset) {
		t.Errorf("上游表的额度锁恢复态应显示浅红 00:00:\n%s", stripANSI(raw))
	}
	if !strings.Contains(stripANSI(raw), lockQuota) || strings.Contains(stripANSI(raw), lockBreaker) {
		t.Errorf("上游表应只有 quota 锁列, 不该有 breaker 列:\n%s", stripANSI(raw))
	}
}

// 「最近」格: 组内最近一次完成的请求用的上游上绿; 进行中的请求不影响本表 (不改值不上绿)。
func TestModelsLastCellHighlight(t *testing.T) {
	now := time.Now()
	m := newTUIModel("cfg")
	m.cols = 200
	m.rateWin, m.window = time.Hour, 3*time.Hour
	m.routes = map[string]*routeRow{
		"a\x00ustc\x00m1": {Logical: "a", Upstream: "ustc", Model: "m1",
			Reqs: 1, Total: 10, Last: now.Add(-10 * time.Minute)},
		"a\x00ark\x00m2": {Logical: "a", Upstream: "ark", Model: "m2",
			Reqs: 1, Total: 10, Last: now.Add(-2 * time.Minute)},
	}
	m.pulse.Cands = []candView{
		{ID: "ustc", Models: []candModelLock{{Model: "m1"}}},
		{ID: "ark", Models: []candModelLock{{Model: "m2"}}},
	}
	c := &tuiCanvas{cols: m.cols}
	m.drawModelsBody(c)

	// 组内最近一次完成的是 ark/m2 (Last 最晚): 它的「最近」格上绿; ustc/m1 不是, 不上绿。
	recent := tuiGreen + mages(now.Add(-2*time.Minute)) + tuiReset
	stale := tuiGreen + mages(now.Add(-10*time.Minute)) + tuiReset
	if !strings.Contains(c.b.String(), recent) {
		t.Errorf("最近一次完成的请求用的上游的「最近」格应上绿 %q:\n%s", recent, stripANSI(c.b.String()))
	}
	if strings.Contains(c.b.String(), stale) {
		t.Errorf("非最近一次的行不该上绿: %q", stale)
	}
	// ustc/m1 的「最近」按上一次已结束请求算真实时长, 不画假数据。
	if !strings.Contains(c.b.String(), mages(now.Add(-10*time.Minute))) {
		t.Errorf("「最近」应显示上一次已结束请求的时长:\n%s", stripANSI(c.b.String()))
	}

	// 进行中请求 (已落到候选 / 还在 parse 阶段) 都不影响路由表: 值与颜色都不变。
	for _, f := range []flow{
		{Logical: "a", Up: "ustc", Model: "m1"},
		{Logical: "a", Stage: stageParse},
	} {
		m.pulse.Active = []flow{f}
		c = &tuiCanvas{cols: m.cols}
		m.drawModelsBody(c)
		if !strings.Contains(c.b.String(), recent) {
			t.Errorf("组内最近一次完成的行应上绿 %q:\n%s", recent, stripANSI(c.b.String()))
		}
		if strings.Contains(c.b.String(), stale) {
			t.Errorf("进行中请求不该让非最近的行上绿: %q", stale)
		}
		if strings.Contains(c.b.String(), tuiGreen+"0s"+tuiReset) {
			t.Errorf("进行中请求不该把「最近」置 0")
		}
	}
}

// 第 1 页上游表: 锁列取各行锁着的上游粒度锁种并集 (熔断 / 低性能按候选记账, 不在这里
// 铺列), 同一锁种在所有行占同一列, 没锁的格留空; 队列后面跟下一个发车时刻; 并发列写
// 在飞数与已探测出的上限, 试探中的那笔标黄字 (+1)。
func TestDrawModelsUpstreamTable(t *testing.T) {
	m := newTUIModel("cfg")
	m.cols = 200
	m.pulse.Cands = []candView{
		{ID: "u1", InFlight: 2, SoftCap: 3, Queue: 3, NextMs: 12000,
			Groups: []candGroup{{Name: lockQuota, LockMs: 60000}, {Name: lockRate, LockMs: 30000}},
			Models: []candModelLock{{Model: "m1"}}},
		{ID: "u2", InFlight: 1, SoftCap: 2, Probing: true,
			Groups: []candGroup{{Name: lockLowPerf, LockMs: 120000}}},
		{ID: "u3", LockRecover: true,
			Groups: []candGroup{{Name: lockBreaker, Recover: true}}},
	}
	m.routes = map[string]*routeRow{
		"a\x00u1\x00m1": {Logical: "a", Upstream: "u1", Model: "m1", Reqs: 1, Last: time.Now()},
	}
	c := &tuiCanvas{cols: m.cols}
	m.drawModelsBody(c)
	out := stripANSI(c.b.String())
	for _, want := range []string{"u1", "u2", "2/3", "1(+1)/2", "3/12s", "01:00", "30s",
		"供应商", "并发", "排队", "错误", lockQuota, lockRate} {
		if !strings.Contains(out, want) {
			t.Errorf("上游表缺少 %q:\n%s", want, out)
		}
	}
	// 熔断 / 低性能锁只在模型表那一列: 上游表既不给它们列, 也不写它们的锁格。
	if strings.Contains(out, lockLowPerf) || strings.Contains(out, lockBreaker) {
		t.Errorf("上游表不该铺熔断 / 低性能锁列:\n%s", out)
	}
	// 试探标记用黄字: 不占槽位的那一笔单独标出来。
	if !strings.Contains(c.b.String(), tuiYell+"(+1)"+tuiReset) {
		t.Errorf("试探中的 (+1) 应标黄字:\n%q", c.b.String())
	}
	// 列并集按锁种固定顺序: quota / rate; 每行都补齐到 4+2 格。
	kinds := upstreamLockKinds(m.pulse.Cands)
	if want := []string{lockQuota, lockRate}; strings.Join(kinds, ",") != strings.Join(want, ",") {
		t.Fatalf("锁列应为 %v, 得到 %v", want, kinds)
	}
	row2 := m.upstreamRow(m.pulse.Cands[1], kinds)
	if len(row2) != 4+len(kinds) {
		t.Fatalf("u2 应有 %d 格, 得到 %d 格: %q", 4+len(kinds), len(row2), row2)
	}
	if row2[4] != "" || row2[5] != "" {
		t.Errorf("u2 没有 quota / rate 锁 (只有低性能锁), 这两格应为空: %q", row2)
	}
	row1 := m.upstreamRow(m.pulse.Cands[0], kinds)
	if want := tuiRedBright + "01:00" + tuiReset; row1[4] != want {
		t.Errorf("u1 的 quota 格应为 %q, 得到 %q", want, row1[4])
	}
	if want := tuiMagentaBright + "30s" + tuiReset; row1[5] != want {
		t.Errorf("u1 的 rate 格应为 %q, 得到 %q", want, row1[5])
	}
	// 只有熔断锁的行在上游表没有任何锁格 (恢复态也不写 00:00)。
	row3 := m.upstreamRow(m.pulse.Cands[2], kinds)
	if len(row3) != 4+len(kinds) {
		t.Fatalf("u3 应有 %d 格, 得到 %d 格: %q", 4+len(kinds), len(row3), row3)
	}
	for i := 4; i < len(row3); i++ {
		if row3[i] != "" {
			t.Errorf("u3 只有熔断锁, 上游表第 %d 格应为空: %q", i, row3)
		}
	}
}

// 锁格: 锁着写剩余时间, 恢复探测中固定写 00:00, 没锁留空; 颜色按锁种走统一映射。
func TestLockCell(t *testing.T) {
	cases := []struct {
		name    string
		kind    string
		ms      int64
		recover bool
		want    string
	}{
		{"没锁", lockQuota, 0, false, ""},
		{"额度锁", lockQuota, 300000, false, tuiRedBright + "05:00" + tuiReset},
		{"频率锁", lockRate, 30000, false, tuiMagentaBright + "30s" + tuiReset},
		{"并发锁", lockConcurrency, 60000, false, tuiBlue + "01:00" + tuiReset},
		{"退避", lockBackoff, 8000, false, tuiYellBright + "8s" + tuiReset},
		{"熔断锁", lockBreaker, 300000, false, tuiRed + "05:00" + tuiReset},
		{"低性能锁", lockLowPerf, 300000, false, tuiYell + "05:00" + tuiReset},
		{"恢复探测中", lockQuota, 0, true, tuiRedBright + "00:00" + tuiReset},
		{"有剩余时按剩余显示", lockQuota, 300000, true, tuiRedBright + "05:00" + tuiReset},
	}
	for _, c := range cases {
		if got := lockCell(c.kind, c.ms, c.recover); got != c.want {
			t.Errorf("%s: 期望 %q, 得到 %q", c.name, c.want, got)
		}
	}
}

// 锁色统一映射 (全项目一套): 六种锁各一色, 空串 / 未知锁种按熔断的红。
func TestLockColorMap(t *testing.T) {
	want := map[string]string{
		lockQuota:       tuiRedBright,
		lockRate:        tuiMagentaBright,
		lockConcurrency: tuiBlue,
		lockBreaker:     tuiRed,
		lockBackoff:     tuiYellBright,
		lockLowPerf:     tuiYell,
		"":              tuiRed,
		"unknown":       tuiRed,
	}
	for kind, col := range want {
		if got := lockColor(kind); got != col {
			t.Errorf("lockColor(%q) 应为 %q, 得到 %q", kind, col, got)
		}
	}
}

// 性能窗 (短时) 内没有样本时, 对应段显示 ---, 最近 / 长均 / 峰(谷) 仍照算 (除零防护)。
func TestTtfbPerfCellEmptyShortWindow(t *testing.T) {
	now := time.Now()
	ts := []ttfbPoint{{ts: now.Add(-30 * time.Minute), ms: 400}}
	one := tuiGray + "400" + tuiReset // 0.4 秒 (400ms): 不足 1 秒, 3 位灰色小数全灰
	if got := ttfbCell(ts, now, 5*time.Minute, 3*time.Hour); got != one+" "+ttfbDash+" "+one+" "+one {
		t.Errorf("首字节短窗空应显示 ---: %q", got)
	}
	ps := []perfPoint{{ts: now.Add(-30 * time.Minute), c: 100, d: 1000, b: 1000}}
	v := "100" + tuiGray + "0" + tuiReset // 100.0, 整数前景 + 灰色小数
	if got := perfCell(ps, now, 5*time.Minute, 3*time.Hour, "u", "m", nil); got != v+" "+cellDash+" "+v+" "+v {
		t.Errorf("性能短窗空应显示 --: %q", got)
	}
}

// ttfbNum: 单位恒为秒, 3 位有效数字, 整数前景色 + 灰色小数 (最多 3 位到毫秒); 不足 1 秒
// 时 3 位灰小数补 0; 1 到 99 秒按整数位数减小数位数凑满 3 格; 100 秒以上整数秒撑宽。
func TestTtfbNum(t *testing.T) {
	gray := func(d string) string { return tuiGray + d + tuiReset }
	cases := map[int64]string{
		0:         gray("000"),      // 0.000s
		5:         gray("005"),      // 0.005s
		123:       gray("123"),      // 0.123s 全灰
		400:       gray("400"),      // 0.400s
		999:       gray("999"),      // 0.999s
		1000:      "1" + gray("00"), // 1.00s
		1500:      "1" + gray("50"), // 1.50s
		1_050:     "1" + gray("05"), // 1.05s
		9_999:     "9" + gray("99"), // 9.99s
		12_300:    "12" + gray("3"), // 12.3s
		65_400:    "65" + gray("4"), // 65.4s
		99_900:    "99" + gray("9"), // 99.9s
		100_000:   "100",            // 100s 整数秒
		123_400:   "123",            // 123s, 3 格挤满丢小数
		1_234_000: "1234",           // 1234s, 撑宽
	}
	for in, want := range cases {
		if got := ttfbNum(in); got != want {
			t.Errorf("ttfbNum(%d) 应为 %q, 得到 %q", in, want, got)
		}
	}
}

// 四段统计的多样本: 老样本只在长窗时, 短均只算短窗内的部分; 最近/峰(谷) 按全部样本。
func TestPerfTtfbFourValueStats(t *testing.T) {
	now := time.Now()
	tt := []ttfbPoint{
		{ts: now.Add(-time.Minute), ms: 100},
		{ts: now.Add(-2 * time.Minute), ms: 200},
		{ts: now.Add(-10 * time.Minute), ms: 300}, // 短窗 (5min) 外, 长窗 (1h) 内
	}
	part := func(ms int64) string { return ttfbNum(ms) }
	// 秒为单位 (不带单位): 最近 100ms / 短均 150ms / 长均 200ms / 谷 100ms, 空格分隔。
	want := part(100) + " " + part(150) + " " + part(200) + " " + part(100)
	if got := ttfbCell(tt, now, 5*time.Minute, time.Hour); got != want {
		t.Errorf("首字节四段应为 最近100/短均150/长均200/谷100 ms (%s), 得到 %q", want, got)
	}
	ps := []perfPoint{
		{ts: now.Add(-time.Minute), c: 100, d: 1000, b: 1000},
		{ts: now.Add(-2 * time.Minute), c: 200, d: 1000, b: 1000},
		{ts: now.Add(-10 * time.Minute), c: 300, d: 1000, b: 1000},
	}
	gray := func(d string) string { return tuiGray + d + tuiReset }
	wantPerf := "100" + gray("0") + " " + "150" + gray("0") + " " + "200" + gray("0") + " " + "300" + gray("0")
	if got := perfCell(ps, now, 5*time.Minute, time.Hour, "u", "m", nil); got != wantPerf {
		t.Errorf("性能四段应为 最近100/短均150/长均200/峰300, 得到 %q", got)
	}
}

// 模型表的 上游/模型 格: 配置里查得到候选时按 调度单元标签/模型显示名 画, 供应商与
// api_key 各上各的专属色, 该 provider 只有一把 key 时省略 (key) (§6 第 4 行);
// 配置里查不到 (老日志里的上游 / 热加载后消失的候选) 时退回观测面的显示名。
func TestModelTableRowDisplayName(t *testing.T) {
	cfg := writeFixture(t, fixtureConfigJSON) // g1 = [u1, u2] (p1 两把 key), g2 = [u3] (p2 一把)
	m := newTUIModel(cfg)
	m.upColors = map[string]string{"p1": "\x1b[36m", "p2": "\x1b[35m"}
	m.keyColors = map[string]string{"k1": "\x1b[96m", "k3": "\x1b[94m"}
	prov, key := m.paintProv("p1"), m.paintKey("k1")
	r := &modelRow{up: "u1", model: "m1"}
	if got, want := m.upModelCell(r), prov+"("+key+")/m1"; got != want {
		t.Errorf("多 key 的供应商应写 供应商(key)/模型 %q, 得到 %q", want, got)
	}
	// 单 key 的供应商: 省略 (key), 只写供应商名。
	r = &modelRow{up: "u3", model: "m1"}
	if got, want := m.upModelCell(r), m.paintProv("p2")+"/m1"; got != want {
		t.Errorf("单 key 的供应商应只写供应商名 %q, 得到 %q", want, got)
	}
	// 配置里查不到: 退回观测面的显示名 (调度单元段仍尽量上色)。
	r = &modelRow{up: "gone", model: "x", display: "p1(k1)/x"}
	if got, want := m.upModelCell(r), prov+"("+key+")/x"; got != want {
		t.Errorf("查不到候选时应退回观测面的显示名 %q, 得到 %q", want, got)
	}
	// 观测面明细里的 display 会带进聚合行。
	m.pulse.Cands = []candView{{ID: "p1/k1", Models: []candModelLock{
		{Upstream: "u111", Model: "deepseek-v4", Display: "provider-1(key-1)/model-name-1", Queue: 2},
	}}}
	rows := m.modelRows()
	if len(rows) != 1 || rows[0].display != "provider-1(key-1)/model-name-1" {
		t.Fatalf("观测面的显示名应带进模型行: %+v", rows)
	}
}

// 只因为有锁才出现的候选行不占版面 (§6 第 8 行): 锁信息在上游表的锁种列里看。
func TestModelTableHidesLockOnlyRows(t *testing.T) {
	m := newTUIModel("cfg")
	m.pulse.Cands = []candView{{ID: "p1/k1", Models: []candModelLock{
		{Upstream: "u1", Model: "m1", LeftMs: 300000, Why: "breaker"}, // 只有锁: 不显示
		{Upstream: "u2", Model: "m2", Queue: 1},                       // 有排队: 显示
	}}}
	rows := m.modelRows()
	for _, r := range rows {
		switch r.up {
		case "u1":
			t.Errorf("只有锁的候选行不该进模型表: %+v", r)
		case "u2":
			if r.display != "" && r.Queue != 1 {
				t.Errorf("有排队的行应保留状态: %+v", r)
			}
		}
	}
	if len(rows) != 1 {
		t.Fatalf("应只剩 1 行 (u2), 得到 %d 行: %+v", len(rows), rows)
	}
}
