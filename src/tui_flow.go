// tui_flow.go: active 页的列定义与阶段链。

package main

import (
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// 第 1 页一张表: 前两列是请求标识 (编号 / 逻辑名; 流式请求的逻辑名后标 ~, 非流式不带),
// 最后一列是阶段网格 (到过的阶段一格一阶段, 格宽按阶段位统一, 各请求的第 n 个阶段纵向
// 对齐; 列放不下时折行, 折出的新显示行接着往下排)。换候选 / 同候选重试另起一行, 前两列
// 留空, 链从并发池重新开始 (与上一行的链首左对齐)。
// 列宽下限: 编号 7 / 逻辑名 6, 阶段网格列沿用事件列的 40; 有内容或有空间时再按内容涨。
var activeCols = []tuiCol{
	{"编号", 7, true, true, 2}, {"逻辑名", 6, true, false, 0},
	{"阶段", 40, true, false, 0},
}

// flowLine 是请求表的一显示行 (一次尝试): 前两列标识 + 各阶段格 + 链尾附加。
// 阶段格单独存是为了对齐: 网格渲染时按阶段位统一格宽, 各请求的第 n 阶段能纵向对齐。
type flowLine struct {
	head   []string // 编号 / 逻辑名 (流式请求逻辑名后带 ~; 回退行为空串)
	stages []string // 各阶段显示串 (如 "sem(u1) 3s")
	tail   []string // 链尾: 卡住原因 / 接收中的实时性能 / 结局词
}

// flowRows 把进行中的请求摊成显示行: 每笔请求的每一次尝试一行, 最新的请求在最上面,
// 同一笔请求内按尝试先后从上到下排 (回退另起一行, 前三列留空)。阶段链列 = 阶段格用
// " → " 连起再挂链尾 (供列宽计算与对齐, 网格画法见 flowGrid)。
func (m *tuiModel) flowRows() [][]string {
	return flowRowsFromLines(m.flowLines())
}

// flowLines 是 flowRows 的结构化版本: 阶段与链尾分开, 供对齐网格渲染用。
func (m *tuiModel) flowLines() []flowLine {
	flows := append([]flow(nil), m.pulse.Active...)
	sort.Slice(flows, func(i, j int) bool { return flows[i].ID > flows[j].ID })
	ranks := m.reqRanks() // 编号后两位的颜色: 与第 2 页同一套排序下标 (按内存记录算)
	out := make([]flowLine, 0, len(flows))
	for _, f := range flows {
		tries := f.Tries
		if len(tries) == 0 { // 对端没给每尝试数据时, 按当前阶段画一行
			tries = []flowTry{{Up: f.Up, Model: f.Model, Cur: f.Stage, Segs: make([]float64, stageCount)}}
		}
		for i, tr := range tries {
			ln := flowLine{stages: m.stageTokens(f, tr), tail: m.stageTail(f, tr)}
			if i == 0 {
				// 逻辑名带专属色, 与事件页标识列同一写法; 流式请求在逻辑名后标 ~,
				// 非流式不带 — 原来的独立「流式」列并入逻辑名这一格。
				name := m.logicalName(f.Logical)
				if f.Stream {
					name += "~"
				}
				ln.head = []string{reqLabel(f.ID, ranks), name}
			} else {
				ln.head = []string{"", ""} // 回退行: 标识列留空
			}
			out = append(out, ln)
		}
	}
	return out
}

// stageChain 把一次尝试写成一条阶段链的平铺串 (与 flowRowsFromLines / 列宽口径同一形状;
// 屏幕显示走 flowGrid 的对齐网格, 这里供测试核对): 到过的阶段按流程顺序用 " → " 连起,
// 每段写「短词 耗时」; 没到过的阶段不出现在链里。当前阶段实时走, 卡住原因 / 接收中的实时
// 吞吐 / 该段的结局词写在链尾 (链尾就是这条尝试走到的地方)。
func (m *tuiModel) stageChain(f flow, tr flowTry) string {
	chain := strings.Join(m.stageTokens(f, tr), stageSep)
	tail := m.stageTail(f, tr)
	if len(tail) == 0 {
		return chain
	}
	if chain == "" {
		return strings.Join(tail, " ")
	}
	return chain + " " + strings.Join(tail, " ")
}

// stageTokens 把到过的阶段按流程顺序拼成链首, 每段写「短词 耗时」: 当前段实时走
// (不满 1s 也写), 已结束且不满 1s 的段不写耗时; 没到过的阶段不出现。
func (m *tuiModel) stageTokens(f flow, tr flowTry) []string {
	reach := func(st int) bool {
		return tr.Cur == st || (st < len(tr.Segs) && tr.Segs[st] > 0)
	}
	secOf := func(st int) float64 {
		sec := 0.0
		if st < len(tr.Segs) {
			sec = tr.Segs[st]
		}
		if tr.Cur == st && tr.CurAt > 0 {
			sec += time.Since(time.UnixMilli(tr.CurAt)).Seconds()
		}
		return sec
	}
	dur := func(st int) string {
		sec := secOf(st)
		if tr.Cur != st && sec < 1 {
			return ""
		}
		return " " + segStr(sec)
	}
	var toks []string
	// 解析段只在还没取信号量时单独出现: 取了信号量就由 sem 那一段代表。
	if reach(stageParse) && !reach(stageSem) {
		toks = append(toks, "new("+f.Logical+")"+dur(stageParse))
	}
	if reach(stageSem) {
		// sem 属调度单元: 写 供应商(api_key), 单 key 的供应商只写供应商名 (与事件页一致)。
		toks = append(toks, "sem("+m.colorSchedLabel(m.moveLabels(tr.Up, tr.Model).sched)+")"+dur(stageSem))
	}
	if reach(stageQueue) { // 频率队列不带参数 (哪个调度单元由 sem 那一段说明)
		toks = append(toks, "freq"+dur(stageQueue))
	}
	if reach(stageModelWait) { // 状态锁只写模型, 不写供应商
		w := "queue"
		if tr.Model != "" {
			w += "(" + tr.Model + ")"
		}
		toks = append(toks, w+dur(stageModelWait))
	}
	if reach(stageSend) {
		toks = append(toks, "send"+colorStage(f.SlowTTFB, dur(stageSend)))
	}
	if reach(stageRecv) {
		toks = append(toks, "recv"+colorStage(f.SlowDecode, dur(stageRecv)))
	}
	return toks
}

// colorStage 给阶段耗时部分上黄 (命中对应低性能阈值时), 否则原样返回。TTFB 上在 send
// 格, 解码时长上在 recv 格 —— 只给耗时上色, 不改阶段单词; 网格宽度照常按可见字符算。
func colorStage(yes bool, s string) string {
	if !yes {
		return s
	}
	return tuiYell + s + tuiReset
}

// stageTail 是链尾 (这条尝试走到的地方): 卡住原因 / 接收中的实时性能 / 结局词。
// 实时性能平时青色 (tuiLive, 只表示正在收); 这笔命中低吞吐的绝对或相对门槛 (flow.SlowPerf)
// 时才改黄色警示 (只变色, 不触发锁)。TTFB 与解码时长两类阈值不在这里上色, 分别改
// 阶段链里 send / recv 那格的耗时 (见 stageTokens)。
func (m *tuiModel) stageTail(f flow, tr flowTry) []string {
	var tail []string
	if tr.Cur >= 0 && isGateDetail(f.Gate) {
		tail = append(tail, paintGateWord(f.Gate))
	}
	if tr.Cur == stageRecv {
		if s := m.livePerf(f); s != "" {
			col := tuiLive
			if f.SlowPerf {
				col = tuiYell
			}
			tail = append(tail, col+s+tuiReset)
		}
	}
	if tr.Fail != "" {
		tail = append(tail, colorTryFail(paintLockKindTokens(tr.Fail)))
	}
	return tail
}

// livePerf 是接收中这一笔的实时性能 (r*): 用已收到的输出 token / 首字节到现在的毫秒 /
// 已收到的字节, 按当前参数表现算 perf = m*(c/d)*(c/b)^(-g); 缺参数时退原始解码速率。
// 样本不齐 (token / 字节 / 接收窗口任一缺失) 时为空。
func (m *tuiModel) livePerf(f flow) string {
	if f.Stage != stageRecv || f.RecvStart <= 0 || f.RecvTok <= 0 || f.RecvBytes <= 0 {
		return ""
	}
	elMs := time.Since(time.UnixMilli(f.RecvStart)).Milliseconds()
	if elMs <= 0 {
		return ""
	}
	var v float64
	if m.perfIdx == nil {
		v = float64(f.RecvTok) / float64(elMs) * 1000 // 无参数: 退原始解码速率
	} else {
		v = m.perfIdx(f.Up, f.Model, int64(f.RecvTok), elMs, f.RecvBytes)
	}
	// 请求表链尾的性能只写数字, 不带 t/s 单位。
	return plainTPS(v)
}

// colorTryFail 给链尾的结局词上色: fail(...) 红字 (失败), reject(...) 黄字 (被挡)。
// 用 paintOver 叠色, 词内已经上好的锁种色 (reject(quota 05:00) 里的 quota) 不被覆盖。
func colorTryFail(s string) string {
	if strings.HasPrefix(s, "fail") {
		return paintOver(tuiRed, s)
	}
	return paintOver(tuiYell, s)
}

// segStr 只决定耗时怎么显示 (内部仍按秒的小数算): 不足 1s 精确到 0.1s (整 0 写 0s),
// 1s 及以上精确到 1s (四舍五入), 超过一分钟走 durStr 的 mm:ss 写法。
func segStr(sec float64) string {
	if sec < 60 {
		if sec < 1 {
			v := math.Round(max(0, sec)*10) / 10
			if v == math.Trunc(v) {
				return strconv.Itoa(int(v)) + "s"
			}
			return strconv.FormatFloat(v, 'f', 1, 64) + "s"
		}
		return strconv.Itoa(int(math.Round(sec))) + "s"
	}
	return durStr(time.Duration(sec * float64(time.Second)))
}
