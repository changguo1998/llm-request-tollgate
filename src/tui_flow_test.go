// tui_flow_test.go: 第 1 页阶段链拼装的守成测试 (拆分 stageChain 前的特征测试)。

package main

import (
	"strings"
	"testing"
	"time"
)

// 阶段链: 到过的阶段按流程顺序用 " → " 连起, 每段带耗时; 当前段实时走 (不足 1s 也写),
// 已结束且不足 1s 的段不写耗时; 链尾按需追加卡住原因与结局词。
func TestStageChainBuild(t *testing.T) {
	m := newTUIModel("cfg")
	f := flow{Logical: "lg", Gate: "quota 05:00", Stage: stageRecv}
	tr := flowTry{Up: "u1", Model: "mm", Cur: stageRecv, Segs: make([]float64, stageCount)}
	tr.Segs[stageParse] = 2
	tr.Segs[stageSem] = 3
	tr.Segs[stageQueue] = 5
	tr.Segs[stageModelWait] = 10
	tr.Segs[stageSend] = 0.5 // 已结束且不足 1s: 不写耗时
	tr.Segs[stageRecv] = 4
	got := stripANSI(m.stageChain(f, tr))
	// 已取过信号量: 解析段由 sem 代表, new 不再单独出现。
	want := "sem(u1) 3s → freq 5s → queue(mm) 10s → send → recv 4s quota 05:00"
	if got != want {
		t.Fatalf("阶段链应为 %q, 得到 %q", want, got)
	}

	// 耗时仍用前景色, 青色只给接收中的实时性能。
	raw := m.stageChain(f, tr)
	if strings.Contains(raw, tuiLive) {
		t.Errorf("耗时不该带进行中色: %q", raw)
	}

	// 还没取信号量时解析段单独出现, 不写 sem。
	takeParse := flowTry{Cur: stageParse, Segs: make([]float64, stageCount)}
	takeParse.Segs[stageParse] = 2
	if got := stripANSI(m.stageChain(flow{Logical: "lg"}, takeParse)); got != "new(lg) 2s" {
		t.Errorf("只有解析段时应为 %q, 得到 %q", "new(lg) 2s", got)
	}

	// 结局词与卡住原因都在链尾; fail 红字。
	fail := flow{Logical: "lg"}
	trf := flowTry{Up: "u1", Cur: stageSend, Fail: "fail(502)", Segs: make([]float64, stageCount)}
	trf.Segs[stageSem] = 1
	failRaw := m.stageChain(fail, trf)
	if !strings.Contains(failRaw, tuiRed+"fail(502)"+tuiReset) {
		t.Errorf("失败结局应红字: %q", failRaw)
	}
	if got := stripANSI(failRaw); !strings.HasSuffix(got, "send 0s fail(502)") {
		t.Errorf("链尾应为 send 0s fail(502), 得到 %q", got)
	}
}

// 阶段网格的对齐: 各显示行的第 n 阶段从同一列起 (位宽按位取各显示行的最大内容宽)。
func TestFlowGridAlign(t *testing.T) {
	lines := []flowLine{
		{stages: []string{"sem(u1) 3s", "freq 5s", "send"}},
		{stages: []string{"queue(real1) 0.5s", "recv 4s"}, tail: []string{"quota 05:00"}},
	}
	w := flowPosWidth(lines)
	if w[0] != 17 || w[1] != 7 || w[2] != 4 { // 位 0 = max(10,17), 位 1 = 7, 位 2 = 4
		t.Fatalf("位宽应按位取最大: %v", w)
	}
	blocks := flowBlocks(w, 80)
	if len(blocks) != 1 || blocks[0] != [2]int{0, 3} {
		t.Fatalf("宽列应一行放下: %v", blocks)
	}
	g0 := stripANSI(flowGrid(lines[0].stages, lines[0].tail, w, blocks, 80)[0])
	g1 := stripANSI(flowGrid(lines[1].stages, lines[1].tail, w, blocks, 80)[0])
	// 第 2 阶段的格子 (freq / recv) 应落在同一列。
	i0 := strings.Index(g0, "freq")
	i1 := strings.Index(g1, "recv")
	if i0 < 0 || i1 < 0 {
		t.Fatalf("两行都应显示第 2 阶段: %q / %q", g0, g1)
	}
	if i0 != i1 {
		t.Errorf("第 2 阶段应同一列: 行0 在 %d, 行1 在 %d\n%q\n%q", i0, i1, g0, g1)
	}
	if !strings.HasPrefix(g0, "sem(") || !strings.HasPrefix(g1, "queue(") {
		t.Errorf("格子应直接以阶段词起头, 不带序号: %q / %q", g0, g1)
	}
	if !strings.HasSuffix(g1, "quota 05:00") {
		t.Errorf("链尾应挂最后: %q", g1)
	}
	// 短行只出到自己的阶段数。
	if strings.Contains(g0, "recv") || strings.Contains(g1, "send") {
		t.Errorf("短行不该多出没走过的阶段: %q / %q", g0, g1)
	}
}

// 链尾颜色: 卡住词整词按锁种上统一锁色; reject(...) 整词黄字但括号里的锁种保持锁色;
// fail(quota) 里的 quota 是错误归类, 不上锁色; 进了链尾但不是锁种的词 (interval) 原样。
func TestFlowTailLockColor(t *testing.T) {
	m := newTUIModel("cfg")
	seg := make([]float64, stageCount)
	for _, tc := range []struct{ gate, want string }{
		{"quota 05:00", tuiRedBright + "quota 05:00" + tuiReset},
		{"breaker 05:00", tuiRed + "breaker 05:00" + tuiReset},
		{"backoff 8s", tuiYellBright + "backoff 8s" + tuiReset},
		{"lowperf 05:00", tuiYell + "lowperf 05:00" + tuiReset},
	} {
		tail := m.stageTail(flow{Gate: tc.gate}, flowTry{Cur: stageSem, Segs: seg})
		if len(tail) != 1 || tail[0] != tc.want {
			t.Errorf("卡住词 %q 应为 %q, 得到 %v", tc.gate, tc.want, tail)
		}
	}
	// 频率 / 并发锁不是链尾的卡住细节 (isGateDetail 只认 quota / breaker / lowperf / backoff)。
	for _, gate := range []string{"rate 30s", "concurrency 01:00", "interval 2s"} {
		if tail := m.stageTail(flow{Gate: gate}, flowTry{Cur: stageSem, Segs: seg}); len(tail) != 0 {
			t.Errorf("%q 不该进链尾, 得到 %v", gate, tail)
		}
	}
	// 结局词 reject(...) 黄字, 里面的锁种保持锁色。
	tr := flowTry{Cur: stageSem, Segs: seg, Fail: "reject(rate 30s)"}
	want := paintOver(tuiYell, "reject("+tuiMagentaBright+"rate"+tuiReset+" 30s)")
	if tail := m.stageTail(flow{}, tr); len(tail) != 1 || tail[0] != want {
		t.Errorf("reject 结局应为 %q, 得到 %v", want, tail)
	}
	// fail(quota) 的 quota 是错误归类, 不上锁色 (整词红)。
	tr = flowTry{Cur: stageSend, Segs: seg, Fail: "fail(quota)"}
	if tail := m.stageTail(flow{}, tr); len(tail) != 1 || tail[0] != paintOver(tuiRed, "fail(quota)") {
		t.Errorf("fail 归类词不该上锁色, 得到 %v", tail)
	}
}

// 阶段网格折行: 位排不下时折行, 折出的新显示行接着往下排; 每块总宽不超阶段列宽;
// 链尾挂在最后一行末尾; 阶段词折行后仍按序齐全。
func TestFlowGridWrap(t *testing.T) {
	lines := []flowLine{{
		stages: []string{"new(m1) 2s", "sem(u1) 3s", "freq 5s", "queue(mm) 10s", "send", "recv 4s"},
	}}
	w := flowPosWidth(lines)
	if len(w) != 6 {
		t.Fatalf("应有 6 个阶段位: %v", w)
	}
	colW := 30 // 窄列强制折行
	blocks := flowBlocks(w, colW)
	for _, blk := range blocks {
		width := 0
		for j, p := 0, blk[0]; p < blk[0]+blk[1]; p++ {
			if j > 0 {
				width += flowSepW
			}
			width += w[p]
			j++
		}
		if width > colW {
			t.Errorf("块宽超过列宽: %d > %d (块 %v)", width, colW, blk)
		}
	}
	grid := flowGrid(lines[0].stages, []string{"fail(502)"}, w, blocks, colW)
	if len(grid) < 2 {
		t.Fatalf("窄列应折成多行: %v", grid)
	}
	flat := stripANSI(strings.Join(grid, " "))
	for _, tok := range []string{"new(", "sem(", "freq", "queue(", "send", "recv"} {
		if !strings.Contains(flat, tok) {
			t.Errorf("折行后阶段应仍按序齐全, 缺 %q: %q", tok, flat)
		}
	}
	for i, g := range grid {
		if strings.TrimSpace(stripANSI(g)) == "" {
			t.Errorf("第 %d 显示行不应为空: %q", i+1, g)
		}
	}
	if !strings.HasSuffix(stripANSI(grid[len(grid)-1]), "fail(502)") {
		t.Errorf("链尾应挂最后一行: %q", grid[len(grid)-1])
	}
}

// 整页画出来也按位对齐: 两个请求的第 2 阶段 (freq) 落在同一列, 且不带序号前缀。
func TestFlowGridDrawnAligned(t *testing.T) {
	openTestPTY(t, 40, 140)
	m := newTUIModel("cfg")
	m.tab = tabActive
	now := time.Now()
	m.pulse.Active = []flow{
		{ID: 2, Logical: "m2", Up: "ustc", Model: "deepseek", Stage: stageQueue, StartTime: now,
			Tries: []flowTry{{Up: "ustc", Model: "d1", Cur: stageQueue,
				Segs: []float64{2, 0.3, 0.2, 0, 0, 0}}}},
		{ID: 1, Logical: "m1", Up: "ustc", Model: "deepseek", Stage: stageRecv, StartTime: now,
			Tries: []flowTry{{Up: "ustc", Model: "d2", Cur: stageRecv,
				Segs: []float64{2, 3, 5, 10, 0.5, 4}}}},
	}
	out := stripANSI(m.draw())
	if !strings.Contains(out, "sem(ustc)") {
		t.Fatal("阶段列应有阶段词")
	}
	var colF []int
	for _, ln := range strings.Split(out, "\r\n") {
		if i := strings.Index(ln, "freq"); i >= 0 {
			colF = append(colF, i)
		}
	}
	if len(colF) < 2 {
		t.Fatalf("至少两行应显示第 2 阶段 freq: %v", colF)
	}
	for _, c := range colF[1:] {
		if c != colF[0] {
			t.Errorf("第 2 阶段列应一致: %v", colF)
		}
	}
}

// 阶段链的 sem 与事件页同一口径: 写调度单元 供应商(api_key), 该供应商只有一把 key 时
// 只写供应商名; 模型队列那一段只写模型。
func TestStageChainSchedLabel(t *testing.T) {
	m := newTUIModel(writeFixture(t, fixtureConfigJSON))
	mk := func(up, model string) string {
		tr := flowTry{Up: up, Model: model, Cur: stageQueue, Segs: []float64{0, 1, 0, 0, 0, 0}}
		return stripANSI(m.stageChain(flow{Logical: "g"}, tr))
	}
	if got, want := mk("u1", "m1"), "sem(p1(k1)) 1s → freq 0s"; got != want { // p1 有两把 key
		t.Errorf("多 key 供应商的阶段链应为 %q, 得到 %q", want, got)
	}
	if got, want := mk("u3", "m1"), "sem(p2) 1s → freq 0s"; got != want { // p2 只有一把 key
		t.Errorf("单 key 供应商的阶段链应为 %q, 得到 %q", want, got)
	}
	tr := flowTry{Up: "u1", Model: "m1", Cur: stageModelWait, Segs: []float64{0, 1, 1, 0, 0, 0}}
	if got, want := stripANSI(m.stageChain(flow{Logical: "g"}, tr)), "sem(p1(k1)) 1s → freq 1s → queue(m1) 0s"; got != want {
		t.Errorf("模型队列段应只写模型: %q, 得到 %q", want, got)
	}
}

// 链尾只留「为什么卡住」的四个短词; interval (排队必然在等) 与 sent (发送阶段已说明)
// 不进链尾。
func TestGateDetailShortWords(t *testing.T) {
	cases := []struct {
		gate string
		want bool
	}{
		{"quota 05:00", true},
		{"breaker 05:00", true},
		{"lowperf 05:00", true},
		{"backoff 8s", true},
		{"interval 1s", false},
		{"sent", false},
	}
	for _, c := range cases {
		if got := isGateDetail(c.gate); got != c.want {
			t.Errorf("isGateDetail(%q) 应为 %v, 得到 %v", c.gate, c.want, got)
		}
	}
}
