// tui_gate.go: settings 页的调度参数 (gate) 统一编辑。

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// gateLabels 是设置页里 gate 参数的顺序与名字, 与 GateCfg 的字段一一对应 (最后一项
// theme 例外: 它是只在本进程生效的浅色主题开关, 不进配置, 见 gateIdxTheme);
// 同类配置归到一起: 其他 (调度等待 + 粘性失效窗口 + 恢复探测) -> 各锁时长 -> 低性能判定 -> 主题,
// 区之间空一行。
// 时间字段与配置文件的顶层键一致用秒 (`*_sec`, 可小数), 单位见各 gateText;
// 退避序列只能用 = 按逗号输入 (秒); probe_enabled 是开关 (0/1 = 关/开)。
var gateLabels = []string{
	"interval_sec", "sem_wait_sec", "queue_wait_sec", "retry_backoff_sec",
	"sticky_ttl_sec", "probe_enabled",
	"concurrency_lock_sec", "quota_lock_sec", "breaker_lock_sec", "lowperf_lock_sec",
	"perf_window_sec", "lowperf_peak_max", "lowperf_avg_max", "lowperf_rel_max", "lowperf_ttfb_max_sec",
	"abort_timeout_sec",
	"theme", // 主题 (深/浅): 只在内存里, 不写配置
}

// gateCN 与 gateLabels 一一对应的中文显示名 (设置页用)。
var gateCN = []string{
	"出队间隔", "等并发槽位", "排队上限", "退避序列",
	"粘性失效窗口", "恢复探测",
	"并发锁时长", "额度锁时长", "熔断锁时长", "低性能锁时长",
	"性能窗口", "低吞吐峰值", "低吞吐平均", "低吞吐历史比", "高延迟阈值",
	"打断超时",
	"主题",
}

// 特殊字段的下标 (code 里按下标分支, 集中在这些常量上, 重排顺序只改 gateLabels/gateCN)。
const (
	gateIdxRetry   = 3  // 退避序列: 逗号秒串, 只能 = 输入
	gateIdxPerfWin = 10 // 性能窗 (低性能样本 + TUI 展示共用)
	gateIdxPeak    = 11 // 低吞吐峰值门槛 (套在 r* 性能上, 显示不带单位)
	gateIdxAvg     = 12 // 低吞吐平均门槛 (套在 r* 性能上, 显示不带单位)
	gateIdxRel     = 13 // 低吞吐历史比门槛 (百分比)
	gateIdxTtfb    = 14 // 高延迟阈值 (0 = 关闭该项)
	gateIdxProbe   = 5  // 恢复探测开关
	gateIdxAbort   = 15 // 流式打断超时 (0 = 关闭打断)
	gateIdxTheme   = 16 // 主题开关 (深/浅): 只在内存里, 不写配置, 必须是 gateLabels 末项
)

// themeHint 是主题行的编辑提示: 它只有深/浅两态, 用 +/- 翻转, 不开口子输入。
const themeHint = "主题用 +/- 切换 (只在内存, 不写配置)"

// gateStep 是 +/- 一次调整的步长 (退避序列返回 0 = 不用加减键)。
func gateStep(i int) int {
	switch i {
	case 0:
		return 100
	case 1, 2:
		return 500
	case 3:
		return 0 // retry: 用 = 按逗号输入
	case 4:
		return 60000 // sticky_ttl: 每次 1 分钟
	case 5:
		return 1 // probe_enabled: 每次翻转 0/1
	case 6, 7, 8, 9, 10:
		return 60000 // 四把锁 + 性能窗
	case 11, 12, 13:
		return 1 // 低吞吐门槛套在 r* 上 / 历史比 1%
	case 14:
		return 1000 // 高延迟阈值
	case 15:
		return 1000 // 打断超时 (1s 步进; 0 = 关闭)
	case gateIdxTheme:
		return 1 // 主题: 每次翻转深/浅
	}
	return 0
}

// gateField 取一个 gate 参数 (i 是 gateLabels 的下标);
// 全部字段都从 GateCfg 取; probe 是顶层开关。
func (e *tuiEditor) gateField(i int) int {
	g := e.gate
	switch i {
	case 0:
		return g.IntervalMs
	case 1:
		return g.SemWaitMs
	case 2:
		return g.QueueWaitMs
	case 4:
		return g.StickyTTLMs
	case 5:
		if e.probeOn {
			return 1
		}
		return 0
	case 6:
		return g.ConcurrencyLockMs
	case 7:
		return g.QuotaLockMs
	case 8:
		return g.BreakerLockMs
	case 9:
		return g.LowPerfLockMs
	case 10:
		return g.PerfWindowMs
	case 11:
		return g.LowPerfPeakMax
	case 12:
		return g.LowPerfAvgMax
	case 13:
		return int(math.Round(g.LowPerfRelMax * 100)) // 百分比显示
	case 14:
		return g.LowPerfTtfbMaxMs
	case 15:
		return g.AbortTimeoutMs
	case gateIdxTheme: // 主题开关: 全局显示状态, 不在编辑器快照里
		if tuiLightTheme {
			return 1
		}
		return 0
	}
	return 0
}

// gateText 是设置页里那一行的值+单位: 时间字段与配置一致按秒 (可小数, 单位 s),
// 退避序列写成逗号秒串; 两个低吞吐门槛是 r* 性能阈值, 显示不带单位, 历史比按百分比,
// 开关写 开/关, 主题写 深色/浅色。
func (e *tuiEditor) gateText(i int) string {
	if i == gateIdxRetry {
		parts := make([]string, 0, len(e.gate.RetryBackoffMs))
		for _, v := range e.gate.RetryBackoffMs {
			parts = append(parts, fsec(v))
		}
		return strings.Join(parts, ",") + " s"
	}
	if i == gateIdxPeak || i == gateIdxAvg {
		return strconv.Itoa(e.gateField(i))
	}
	if i == gateIdxRel {
		return strconv.Itoa(e.gateField(i)) + "%"
	}
	if i == gateIdxProbe {
		if e.probeOn {
			return "开"
		}
		return "关"
	}
	if i == gateIdxTheme {
		return themeCN()
	}
	return fsec(e.gateField(i)) + " s" // 秒, 可小数
}

// fsec 把内部毫秒按配置口径写成秒的显示串 (去尾零, 保留小数)。
func fsec(ms int) string {
	return strconv.FormatFloat(msToSec(ms), 'f', -1, 64)
}

// gateNumUnit 把一行的值拆成「数字」与「单位」: 数字列右对齐 (小数点/最后一位对齐),
// 单位跟在后面成列。开关行没有数字, 开/关本身当单位摆进单位列。
func (e *tuiEditor) gateNumUnit(i int) (num, unit string) {
	if i == gateIdxRetry {
		parts := make([]string, 0, len(e.gate.RetryBackoffMs))
		for _, v := range e.gate.RetryBackoffMs {
			parts = append(parts, fsec(v))
		}
		return strings.Join(parts, ","), "s"
	}
	if i == gateIdxPeak || i == gateIdxAvg {
		return strconv.Itoa(e.gateField(i)), ""
	}
	if i == gateIdxRel {
		return strconv.Itoa(e.gateField(i)), "%"
	}
	if i == gateIdxProbe {
		if e.probeOn {
			return "", "开"
		}
		return "", "关"
	}
	if i == gateIdxTheme {
		return "", themeCN() // 主题没有数字, 深色/浅色直接摆进单位列
	}
	return fsec(e.gateField(i)), "s"
}

// isSecField 是否时间类字段 (显示/输入都用秒)。
func isSecField(i int) bool {
	switch i {
	case 0, 1, 2, 4, 6, 7, 8, 9, 10, 14, 15:
		return true
	}
	return false
}

// parseSec 把"秒"(可小数) 解析成内部毫秒; 负数一律报错 (不允许负时长, 0 由调用方按字段决定)。
func parseSec(text string) (int, error) {
	f, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
	if err != nil {
		return 0, err
	}
	if f < 0 {
		return 0, fmt.Errorf("negative duration")
	}
	return secToMs(f), nil
}

// loadGate 读配置文件 (扁平顶层键, 时间为秒); 内部转为毫秒的 GateCfg 显示用。
// 只解析门控与开关字段: 设置页不关心实体表, 而实体表在 v1 里换了形状 —— 整份
// 反序列化进 Config 会因为旧形状的 upstreams 直接失败, 连带读不到门控参数。
func (e *tuiEditor) loadGate() {
	b, err := os.ReadFile(e.config)
	if err != nil {
		e.gateErr = err.Error()
		return
	}
	var flat struct {
		IntervalSec        float64   `json:"interval_sec"`
		SemWaitSec         float64   `json:"sem_wait_sec"`
		QueueWaitSec       float64   `json:"queue_wait_sec"`
		ConcurrencyLockSec float64   `json:"concurrency_lock_sec"`
		QuotaLockSec       float64   `json:"quota_lock_sec"`
		BreakerLockSec     float64   `json:"breaker_lock_sec"`
		RateLockSec        float64   `json:"rate_lock_sec"`
		PerfWindowSec      float64   `json:"perf_window_sec"`
		LowPerfPeakMax     int       `json:"lowperf_peak_max"`
		LowPerfAvgMax      int       `json:"lowperf_avg_max"`
		LowPerfRelMax      float64   `json:"lowperf_rel_max"`
		LowPerfTtfbMaxSec  float64   `json:"lowperf_ttfb_max_sec"`
		LowPerfLockSec     float64   `json:"lowperf_lock_sec"`
		AbortTimeoutSec    *float64  `json:"abort_timeout_sec"`
		RetryBackoffSec    []float64 `json:"retry_backoff_sec"`
		StickyTtlSec       float64   `json:"sticky_ttl_sec"`
		ProbeEnabled       *bool     `json:"probe_enabled"`
	}
	if err := json.Unmarshal(b, &flat); err != nil {
		e.gateErr = err.Error()
		return
	}
	c := Config{
		IntervalSec: flat.IntervalSec, SemWaitSec: flat.SemWaitSec, QueueWaitSec: flat.QueueWaitSec,
		ConcurrencyLockSec: flat.ConcurrencyLockSec, QuotaLockSec: flat.QuotaLockSec,
		BreakerLockSec: flat.BreakerLockSec, RateLockSec: flat.RateLockSec,
		PerfWindowSec: flat.PerfWindowSec, LowPerfPeakMax: flat.LowPerfPeakMax,
		LowPerfAvgMax: flat.LowPerfAvgMax, LowPerfRelMax: flat.LowPerfRelMax,
		LowPerfTtfbMaxSec: flat.LowPerfTtfbMaxSec, LowPerfLockSec: flat.LowPerfLockSec,
		AbortTimeoutSec: flat.AbortTimeoutSec, RetryBackoffSec: flat.RetryBackoffSec,
		StickyTtlSec: flat.StickyTtlSec, ProbeEnabled: flat.ProbeEnabled,
	}
	e.gate = normGate(c.gate())
	e.probeOn = c.probeEnabled() // 未写缺省开; 显式 false 为关
	e.gateErr = ""
}

// adjustGate 用 +/- 改一个参数; 退避序列只走 = 输入。主题行是开关: 切了不标脏
// (它只在内存里, 不写配置, 也不参与保存)。
func (e *tuiEditor) adjustGate(delta int) {
	i := e.gateSel
	if i == gateIdxTheme {
		setTuiTheme(!tuiLightTheme)
		e.notice("主题 = " + themeCN() + " (只在内存, 不写配置)")
		return
	}
	step := gateStep(i)
	if step == 0 {
		e.notice("退避序列用 = 按逗号输入")
		return
	}
	lo, hi := gateBounds(i)
	v := clampInt(e.gateField(i)+delta*step, lo, hi)
	switch {
	case isSecField(i):
		e.setSecField(i, v)
	case i == gateIdxProbe:
		e.probeOn = v == 1
	case i == gateIdxPeak:
		e.gate.LowPerfPeakMax = v
	case i == gateIdxAvg:
		e.gate.LowPerfAvgMax = v
	case i == gateIdxRel:
		e.gate.LowPerfRelMax = float64(v) / 100
	}
	e.gateDirty = true
	e.notice(gateCN[i] + " = " + e.gateText(i))
}

// gateBounds 是 +/- 调整时的取值范围 (毫秒 / r* 门槛 / 百分比 / 0-1 开关)。
func gateBounds(i int) (lo, hi int) {
	switch i {
	case 0:
		return 100, 60000
	case 1, 2:
		return 100, 600000
	case 4:
		return 1000, 86400000
	case 5:
		return 0, 1
	case 6, 7, 8, 9, 10:
		return 1000, 86400000
	case 11, 12:
		return 1, 100000
	case 13:
		return 1, 100
	case 14:
		return 0, 86400000
	case 15:
		return 0, 86400000 // 打断超时: 0 = 关闭打断
	case gateIdxTheme:
		return 0, 1 // 主题开关 (深 / 浅)
	}
	return 0, 0
}

// setGatePrompt 处理 = 输入: 时间字段与退避序列都用秒 (可小数, 与配置文件一致),
// 两个 r* 门槛 / 历史比 (百分比) / 开关用 0/1 / on/off / 开/关。
func (e *tuiEditor) setGatePrompt(i int, text string) {
	switch {
	case i == gateIdxRetry:
		e.setRetrySeq(text)
	case i == gateIdxProbe:
		e.setProbeSwitch(text)
	case i == gateIdxTheme:
		// 主题不接受输入: 只有深/浅两态, 用 +/- 翻转就够了。
		e.notice(themeHint)
	case i == gateIdxRel:
		e.setRelInput(text)
	case isSecField(i):
		e.setSecInput(i, text)
	default:
		e.setRateLimit(i, text)
	}
}

// setRetrySeq 解析退避序列: 逗号分隔的正秒数 (可小数)。
func (e *tuiEditor) setRetrySeq(text string) {
	parts := strings.Split(text, ",")
	seq := make([]int, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		ms, err := parseSec(p)
		if err != nil || ms <= 0 {
			e.fail("退避序列要逗号分隔的正秒数 (可小数)")
			return
		}
		seq = append(seq, ms)
	}
	if len(seq) == 0 {
		e.fail("退避序列不能为空")
		return
	}
	e.gate.RetryBackoffMs = seq
	e.gateDirty = true
	e.notice("retry_backoff_sec = " + text)
}

// setProbeSwitch 解析恢复探测开关。
func (e *tuiEditor) setProbeSwitch(text string) {
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "0", "false", "off", "关":
		e.probeOn = false
	case "1", "true", "on", "开":
		e.probeOn = true
	default:
		e.fail("probe_enabled 要用 0/1 / on/off / 开/关")
		return
	}
	e.gateDirty = true
	if e.probeOn {
		e.notice("probe_enabled = 开")
	} else {
		e.notice("probe_enabled = 关")
	}
}

// setSecInput 解析时间字段 (非负秒数, 可小数); 高延迟阈值与打断超时允许 0 (= 关闭判定)。
func (e *tuiEditor) setSecInput(i int, text string) {
	ms, err := parseSec(text)
	if err != nil || (ms == 0 && i != gateIdxTtfb && i != gateIdxAbort) {
		e.fail(gateCN[i] + " 要非负秒数 (可小数)")
		return
	}
	e.setSecField(i, ms)
	e.gateDirty = true
	e.notice(gateCN[i] + " = " + fsec(ms))
}

// setRateLimit 解析低吞吐门槛 (正整数, 套在 r* 性能上显示不带单位)。
func (e *tuiEditor) setRateLimit(i int, text string) {
	n, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil || n < 1 {
		e.fail(gateCN[i] + " 要正整数")
		return
	}
	if i == gateIdxPeak {
		e.gate.LowPerfPeakMax = n
	} else if i == gateIdxAvg {
		e.gate.LowPerfAvgMax = n
	}
	e.gateDirty = true
	e.notice(gateCN[i] + " = " + strconv.Itoa(n))
}

// setSecField 把一个时间字段 (毫秒) 写回, i 是 gateLabels 下标 (isSecField 内的那些)。
func (e *tuiEditor) setSecField(i, ms int) {
	switch i {
	case 0:
		e.gate.IntervalMs = ms
	case 1:
		e.gate.SemWaitMs = ms
	case 2:
		e.gate.QueueWaitMs = ms
	case 4:
		e.gate.StickyTTLMs = ms
	case 6:
		e.gate.ConcurrencyLockMs = ms
	case 7:
		e.gate.QuotaLockMs = ms
	case 8:
		e.gate.BreakerLockMs = ms
	case 9:
		e.gate.LowPerfLockMs = ms
	case 10:
		e.gate.PerfWindowMs = ms
	case 14:
		e.gate.LowPerfTtfbMaxMs = ms // 0 = 关闭高延迟判定
	case 15:
		e.gate.AbortTimeoutMs = ms // 0 = 关闭打断
	}
}

// setRelInput 解析低吞吐历史比门槛 (整数百分比, 1-100)。
func (e *tuiEditor) setRelInput(text string) {
	n, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil || n < 1 || n > 100 {
		e.fail(gateCN[gateIdxRel] + " 要 1-100 的整数百分比")
		return
	}
	e.gate.LowPerfRelMax = float64(n) / 100
	e.gateDirty = true
	e.notice(gateCN[gateIdxRel] + " = " + strconv.Itoa(n) + "%")
}

// marshalConfig 按字典序重排顶层键 (与 store 保存同一格式口径): 2 空格缩进,
// 值原样保留 (RawMessage, 密钥等不认识的字段不丢)。
func marshalConfig(top map[string]json.RawMessage) ([]byte, error) {
	keys := make([]string, 0, len(top))
	for k := range top {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b bytes.Buffer
	b.WriteString("{")
	for i, k := range keys {
		var body bytes.Buffer
		if err := json.Indent(&body, top[k], "  ", "  "); err != nil {
			return nil, err
		}
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString("\n  ")
		b.WriteString(strconv.Quote(k))
		b.WriteString(": ")
		b.Write(body.Bytes())
	}
	b.WriteString("\n}\n")
	return b.Bytes(), nil
}

// saveGate 只改配置文件里的 gate 段, 其余内容原样保留 (密钥不会写回)。
// config.local.json 通常是软链: 写到软链的真实目标, 别把软链本身换成普通文件。
func (e *tuiEditor) saveGate() error {
	target := e.config
	if real, err := filepath.EvalSymlinks(e.config); err == nil {
		target = real
	}
	b, err := os.ReadFile(target)
	if err != nil {
		return err
	}
	top := map[string]json.RawMessage{}
	if err := json.Unmarshal(b, &top); err != nil {
		return err
	}
	for k, v := range e.gateFlat(normGate(e.gate)) {
		if w, err := json.Marshal(v); err == nil {
			top[k] = w
		}
	}
	out, err := marshalConfig(top)
	if err != nil {
		return err
	}
	if err := writeConfigAtomic(target, out); err != nil {
		return err
	}
	e.gateDirty = false
	return nil
}

// gateFlat 是写回配置的调度参数扁平键 (顶层, 秒; 开关写 bool)。
// 主题 (gateIdxTheme) 不在这里: 它只在内存里, 不落盘, 也不参与保存。
func (e *tuiEditor) gateFlat(g GateCfg) map[string]any {
	return map[string]any{
		"interval_sec":         msToSec(g.IntervalMs),
		"sem_wait_sec":         msToSec(g.SemWaitMs),
		"queue_wait_sec":       msToSec(g.QueueWaitMs),
		"concurrency_lock_sec": msToSec(g.ConcurrencyLockMs),
		"quota_lock_sec":       msToSec(g.QuotaLockMs),
		"breaker_lock_sec":     msToSec(g.BreakerLockMs),
		"perf_window_sec":      msToSec(g.PerfWindowMs),
		"lowperf_peak_max":     g.LowPerfPeakMax,
		"lowperf_avg_max":      g.LowPerfAvgMax,
		"lowperf_rel_max":      g.LowPerfRelMax,
		"lowperf_ttfb_max_sec": msToSec(g.LowPerfTtfbMaxMs),
		"lowperf_lock_sec":     msToSec(g.LowPerfLockMs),
		"abort_timeout_sec":    msToSec(g.AbortTimeoutMs),
		"retry_backoff_sec":    msListToSec(g.RetryBackoffMs),
		"sticky_ttl_sec":       msToSec(g.StickyTTLMs),
		"probe_enabled":        e.probeOn,
	}
}

// writeConfigAtomic 按目标现有权限原子写回 (临时文件 + rename)。
func writeConfigAtomic(target string, out []byte) error {
	mode := os.FileMode(0o644)
	if st, err := os.Stat(target); err == nil {
		mode = st.Mode().Perm()
	}
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, out, mode); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}

// saveSettings 一条龙保存: 调度参数写配置文件, 权重有改动时重生成配置
// (tollgate.json 的 aliases/upstreams 与权重 + 模型列表保持一致, 含停用模型剔除), 最后热加载。
// 任一环节失败即停, 不把不一致的半套推给运行中的代理。
func (m *tuiModel) saveSettings() {
	e := m.prio
	if e == nil {
		return
	}
	weightChanged := e.usable() && e.dirty
	gateChanged := e.gateDirty
	if !weightChanged && !gateChanged {
		return // 没有改动, 无事可做
	}
	// v1 配置: 只写顶层扁平调度参数 (它们是 v1 的字段); 权重与实体表由生成器写 (§9),
	// 设置页不往配置文件里写旧形状的 upstreams / aliases, 免得把运行中的配置写成加载不了
	// 的样子。
	if e.v1 != nil {
		if !gateChanged {
			e.notice("v1 配置: 权重与实体表由生成器写, 设置页只读")
			return
		}
		if err := e.saveGate(); err != nil {
			e.fail("调度参数保存失败: " + err.Error())
			return
		}
		m.prioHup()
		if weightChanged {
			e.notice("v1 配置: 权重与实体表由生成器写, 本次只保存了调度参数")
		}
		return
	}
	if gateChanged {
		if err := e.saveGate(); err != nil {
			e.fail("调度参数保存失败: " + err.Error())
			return
		}
	}
	if weightChanged {
		if err := e.regenerate(); err != nil { // 内部先把权重写回配置再跑生成器
			return // 失败原因已写进 message
		}
	}
	m.prioHup()
}
