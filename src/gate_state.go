// gate_state.go: 定时锁、并发上限与历史性能样本的落盘与重启恢复。

package main

import (
	"encoding/json"
	"log"
	"os"
	"sort"
	"strconv"
	"time"
)

// gateStateVersion 是状态文件的版本串; 旧版 gate-state.json 直接忽略 (不迁移)。
const gateStateVersion = 3

// gateLockRec 是落盘的一条锁记录: 锁种 + 归属候选 + 是否触发成员 + 到期时刻。
// Patterns 是该锁所属组的原始成员写法 (单条候选的锁为空), 恢复探测与排障都靠它。
type gateLockRec struct {
	Kind     string   `json:"kind"`
	Upstream string   `json:"upstream"`
	Trigger  bool     `json:"trigger,omitempty"`
	UntilMs  int64    `json:"until_unix_ms"`
	Reason   string   `json:"reason,omitempty"`
	Path     string   `json:"path,omitempty"`
	Patterns []string `json:"patterns,omitempty"`
}

// gatePerfRec 是落盘的历史性能值: N 是样本笔数, Sum 是各笔性能值 (r*, 或退化原始解码速率)
// 之和; 历史平均 = Sum/N (各笔性能值的算术平均)。
type gatePerfRec struct {
	Upstream string  `json:"upstream"`
	N        int64   `json:"n"`
	Sum      float64 `json:"sum"`
}

// gateState 是 gate-state-2.json 的内容: 未到期的定时锁、并发上限与历史性能样本。
type gateState struct {
	Version   int                    `json:"version"`
	UpdatedAt string                 `json:"updated_at"`
	Locks     []gateLockRec          `json:"locks"`
	Caps      map[string]int         `json:"caps,omitempty"` // 调度单元 (provider/key) -> 并发上限
	Perf      map[string]gatePerfRec `json:"perf,omitempty"` // 候选 (U) -> 历史性能样本
}

// recordGenericFailure 记一次通用兜底失败: 该候选连续错误计数 +1 并按 retry_backoff_ms
// 暂停它; 到阈值就熔断 (按 breaker 锁种加锁, 恢复时长优先用调用方解析出的恢复时间,
// 解析不到才用 breaker_lock_ms) 并清零计数。返回 true 表示该候选进了熔断锁, 这一笔该
// 换下一个候选; false 表示退避后重试同一候选。recoverDur 是调用方从错误响应 (body /
// 响应头) 解析出的恢复倒计时, 0 = 没解析到。
func (a *App) recordGenericFailure(c *cand, model string, g GateCfg, path string, recoverDur time.Duration) bool {
	if !c.recordOther(model, g) {
		a.evAdd("gate", "", c.id, model, "backoff")
		return false
	}
	dur := g.breakerLock()
	if recoverDur > 0 {
		dur = recoverDur
	}
	a.addLock(c, lockBreaker, dur, path)
	c.recordSuccess(model) // 熔断后重新计数, 锁到期从 0 开始
	return true
}

// addLock 给一条候选加某一种锁: 该锁种在 locks 里配了组就展开成组锁 (每个成员各写一条
// 同到期的记录), 没配就只有这一条。触发成员记 trigger, 同组其它成员跟随它的恢复结果。
// path 是触发锁的请求用的上游路径, 供恢复探测沿用。
func (a *App) addLock(c *cand, kind string, dur time.Duration, path string) {
	members, patterns := a.lockMembers(kind, c.id)
	total := len(members)
	ev := "lock(" + kind + " " + durStr(dur)
	if total > 1 {
		ev += " members=" + strconv.Itoa(total)
	}
	ev += ")"
	a.evAdd("lock", "", c.id, c.primaryModel(), ev)
	until := time.Now().Add(dur)
	for _, u := range members {
		cd := a.cands[u]
		if cd == nil {
			continue
		}
		st := lockState{until: until, reason: kind, path: path, trigger: u == c.id}
		if total > 1 {
			st.members, st.patterns = members, patterns
		}
		cd.applyLock(kind, st)
	}
	if c.recoverProbe && recoverProbeable(kind) {
		a.armLockRecovery(recoverRef{c: c, kind: kind, reason: kind, path: path}, until)
	}
	a.saveGateState()
}

// lockMembers 返回该锁种在候选 u 上要覆盖的成员: 配了组且 u 落在组里就是该组的成员,
// 否则只有 u 自己。patterns 是组的原始成员写法 (落盘与日志用)。
func (a *App) lockMembers(kind, u string) ([]string, []string) {
	if a.cfg == nil {
		return []string{u}, nil
	}
	for _, grp := range a.cfg.lockGroupsOf(kind) {
		for _, m := range grp.Members {
			if m == u {
				return grp.Members, grp.Patterns
			}
		}
	}
	return []string{u}, nil
}

// primaryModel 是这条候选的真实模型名 (锁事件文案里用)。
func (c *cand) primaryModel() string {
	for m := range c.modelGates {
		return m
	}
	return ""
}

// applyLock 写一条锁记录并唤醒排队者; 并发锁另外维护调度单元的抑制计数。
func (c *cand) applyLock(kind string, l lockState) {
	c.mu.Lock()
	c.lockKindLocked(kind, l)
	if kind == lockConcurrency {
		c.setConcLocked(true)
	}
	c.mu.Unlock()
	c.signal()
}

// addLockLowPerf 给候选加低性能锁并落盘。peak/avg 是低吞吐分支的峰值与平均 (tokens/s),
// latAvg 是高延迟分支的平均首字节时延 (ms); 哪个分支命中哪个非 0。path 是触发锁的请求
// 用的上游路径, 供恢复探测沿用。
func (a *App) addLockLowPerf(c *cand, model string, peak, avg, latAvg float64, dur time.Duration, path string) {
	// 重锁时长按观察期递增 (解锁后窗口内又锁 => 翻倍, 封顶 8 倍): 持续低性能的候选
	// 慢慢退成长期死锁, 抖动自衰减; 超过一个窗口没再锁则归零回基础时长。
	dur = c.relockDur(model, dur, a.gate.perfWindow())
	cause := "peak " + ftoa(peak, 1) + " / avg " + ftoa(avg, 1)
	if latAvg > 0 {
		cause = "ttfb " + durStr(time.Duration(latAvg*float64(time.Millisecond)))
	}
	a.evAdd("lock", "", c.id, model, "lock(lowperf "+cause+" "+durStr(dur)+")")
	a.addLock(c, lockLowPerf, dur, path)
}

// lockRecs 取该候选所有未到期的锁 (锁内快照), 供落盘与观测面用。
func (c *cand) lockRecs() (out []gateLockRec) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, kind := range lockKinds {
		l, ok := c.locks[kind]
		if !ok {
			continue
		}
		if left := l.left(now); left > 0 {
			out = append(out, gateLockRec{
				Kind: kind, Upstream: c.id, Trigger: l.trigger,
				UntilMs: now.Add(left).UnixMilli(), Reason: l.reason, Path: l.path, Patterns: l.patterns,
			})
		}
	}
	return out
}

// lockView 是观测面要的一把锁: 锁种 + 剩余时间 + 是否恢复态。
func (c *cand) lockView(now time.Time) []candLockView {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]candLockView, 0, len(c.locks))
	for _, kind := range lockKinds {
		l, ok := c.locks[kind]
		if !ok {
			continue
		}
		if !l.locked(now, c.recoverProbe) {
			continue
		}
		out = append(out, candLockView{Kind: kind, LeftMs: l.lockedLeft(now).Milliseconds(), Recover: l.recover || !l.active(now), Path: l.path})
	}
	return out
}

// capOf 是该候选所属调度单元当前的并发上限 (观测面用)。
func (c *cand) capOf() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.softCap
}

// saveGateState 把未到期的锁、并发上限与历史性能样本落盘 (先写临时文件再改名)。
func (a *App) saveGateState() {
	if a.gatePath == "" {
		return
	}
	a.gateSaveMu.Lock()
	defer a.gateSaveMu.Unlock()
	now := time.Now()
	st := gateState{
		Version:   gateStateVersion,
		UpdatedAt: now.Format(time.RFC3339Nano),
		Locks:     []gateLockRec{},
		Caps:      map[string]int{},
		Perf:      map[string]gatePerfRec{},
	}
	a.mu.RLock()
	cands := make([]*cand, 0, len(a.cands))
	for _, c := range a.cands {
		cands = append(cands, c)
	}
	scheds := make([]*sched, 0, len(a.scheds))
	for _, s := range a.scheds {
		scheds = append(scheds, s)
	}
	a.mu.RUnlock()
	for _, c := range cands {
		st.Locks = append(st.Locks, c.lockRecs()...)
		if p, ok := c.perfStat(); ok {
			st.Perf[p.Upstream] = p
		}
	}
	for _, s := range scheds {
		st.Caps[schedKey(s.provider, s.key)] = s.cap()
	}
	sortGateLocks(st.Locks)
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return
	}
	tmp := a.gatePath + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		log.Printf("gate state write failed: %v", err)
		return
	}
	if err := os.Rename(tmp, a.gatePath); err != nil {
		log.Printf("gate state rename failed: %v", err)
	}
}

// sortGateLocks 让落盘顺序稳定 (候选键 + 锁种), 便于人工比对与 diff。
func sortGateLocks(recs []gateLockRec) {
	sort.SliceStable(recs, func(i, j int) bool {
		a, b := recs[i], recs[j]
		if a.Upstream != b.Upstream {
			return a.Upstream < b.Upstream
		}
		return a.Kind < b.Kind
	})
}

// cap 是该调度单元当前的并发上限 (锁内读取)。
func (s *sched) cap() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.softCap
}

// saveCaps 在并发上限变化后立刻落盘 (试探成功 / 撞并发错误 / 手工重置)。
func (a *App) saveCaps() {
	a.saveGateState()
}

// perfStat 取该候选的历史性能样本 (锁内快照), 供落盘。
func (c *cand) perfStat() (gatePerfRec, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, g := range c.modelGates {
		if g.perfN > 0 {
			return gatePerfRec{Upstream: c.id, N: g.perfN, Sum: g.perfSum}, true
		}
	}
	return gatePerfRec{}, false
}

// perfSaveInterval 是历史性能样本的落盘节流: 成功请求很频繁, 不必每笔都重写状态文件。
const perfSaveInterval = 10 * time.Second

// savePerfState 按节流把历史性能样本写盘 (与锁共用状态文件)。
func (a *App) savePerfState() {
	if a.gatePath == "" {
		return
	}
	a.perfMu.Lock()
	if time.Since(a.perfSaved) < perfSaveInterval {
		a.perfMu.Unlock()
		return
	}
	a.perfSaved = time.Now()
	a.perfMu.Unlock()
	a.saveGateState()
}

// loadGateState 启动时恢复未到期的锁、并发上限与历史性能样本; 过期的锁直接丢掉。
func (a *App) loadGateState() {
	if a.gatePath == "" {
		return
	}
	b, err := os.ReadFile(a.gatePath)
	if err != nil {
		return
	}
	var st gateState
	if json.Unmarshal(b, &st) != nil || st.Version != gateStateVersion {
		return
	}
	now := time.Now()
	a.mu.RLock()
	defer a.mu.RUnlock()
	restored := 0
	for _, rec := range st.Locks {
		c, ok := a.cands[rec.Upstream]
		if !ok {
			continue
		}
		until := time.UnixMilli(rec.UntilMs)
		if !until.After(now) {
			continue
		}
		l := lockState{until: until, reason: rec.Reason, path: rec.Path, trigger: rec.Trigger, patterns: rec.Patterns}
		c.applyLock(rec.Kind, l)
		// 活跃且可探测的锁: 重挂恢复定时器, 让到期后继续走恢复探测。
		if c.recoverProbe && recoverProbeable(rec.Kind) {
			a.armLockRecovery(recoverRef{c: c, kind: rec.Kind, reason: rec.Reason, path: rec.Path}, until)
		}
		restored++
	}
	caps := 0
	for sk, cap := range st.Caps {
		s, ok := a.scheds[sk]
		if !ok || cap < minSoftCap {
			continue
		}
		s.mu.Lock()
		s.softCap = cap
		s.mu.Unlock()
		caps++
	}
	perf := 0
	for u, p := range st.Perf {
		c, ok := a.cands[u]
		if !ok || p.N <= 0 {
			continue
		}
		// 失败状态按真实模型名记 (modelGates); 候选刚建出来时还没有任何 gate, 得用配置
		// 折射出的真实模型名把历史样本挂上去, 否则相对门槛在重启后永远失效。
		model := ""
		if up := a.upstreams[u]; up != nil {
			model = up.ModelName
		}
		c.mu.Lock()
		if model == "" && len(c.modelGates) > 0 {
			for m := range c.modelGates {
				model = m
				break
			}
		}
		if model == "" {
			c.mu.Unlock()
			continue
		}
		mg := c.gate(model)
		mg.perfN, mg.perfSum = p.N, p.Sum
		c.mu.Unlock()
		perf++
	}
	if restored > 0 || perf > 0 || caps > 0 {
		log.Printf("gate: restored %d locks, %d caps and %d perf records from %s",
			restored, caps, perf, a.gatePath)
	}
}

// candLockView 是观测面要的一把锁: 锁种 + 剩余时间 + 是否恢复态 + 触发路径。
type candLockView struct {
	Kind    string
	LeftMs  int64
	Recover bool
	Path    string
}
