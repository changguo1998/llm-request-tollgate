// gate_lock.go: 六种锁 (quota / rate / concurrency / breaker / backoff / lowperf)、
// 失败计数与锁恢复探测。
//
// 锁的默认粒度是候选 (U): 每条 cand 各存一张 locks 表, 键是锁种。要放大范围就由
// locks 里的组表达 —— 加锁时把组展开成成员, 给每个成员各写一条同样的记录 (到期时刻
// 相同), 其中触发那一笔记 trigger, 恢复探测只对它发起, 同组其它成员跟随它的结果。

package main

import (
	"time"
)

// lockState 是一条锁记录: 到期时间戳 + 锁种 + 恢复探测的瞬态。
// recover = 锁已到期, 进入恢复探测 (仍视为锁定, 直到探测通过才解锁);
// probing = 正有一笔探测在飞 (同一目标同时只允许一笔, 不落盘);
// nextProbeAt = 上一次探测失败后最早再探的时刻 (不落盘): 轮询到点才发下一笔,
// 失败因此不会落成倒计时锁, 锁一直按恢复态挡路;
// path = 触发锁的那笔真实请求用的上游路径 (chat 或 responses), 恢复探测沿用同一条
// 路径与请求格式; 空串 = 未记录 (旧锁 / 单元测试), 探测兜底 chat/completions。
// trigger 标记组锁的触发成员; members 是组锁展开后的成员 (恢复失败时要一起续锁);
// patterns 是组锁的原始成员写法 (落盘用, 单条候选的锁为空)。
type lockState struct {
	until       time.Time
	reason      string
	recover     bool
	probing     bool
	nextProbeAt time.Time
	path        string
	trigger     bool
	members     []string
	patterns    []string
}

func (l lockState) active(now time.Time) bool { return now.Before(l.until) }

func (l lockState) left(now time.Time) time.Duration {
	if !l.active(now) {
		return 0
	}
	return l.until.Sub(now)
}

// locked 判断该锁此刻是否挡路: 到期内、或处于恢复态; 已到期但该目标开着恢复探测时也
// 视为锁定 (待探测通过才放行, 免得真实请求直接冲进可能仍坏的候选)。
func (l lockState) locked(now time.Time, recoverProbe bool) bool {
	if l.active(now) || l.recover {
		return true
	}
	return recoverProbe && recoverProbeable(l.reason)
}

// lockedLeft 返回关闭该锁还需要多久 (恢复态已到期, 剩余 0)。
func (l lockState) lockedLeft(now time.Time) time.Duration {
	if l.active(now) {
		return l.left(now)
	}
	return 0
}

// recoverProbeable 是哪些锁会进入恢复探测; 并发试探锁与退避不在此列。
func recoverProbeable(kind string) bool {
	switch kind {
	case lockQuota, lockRate, lockBreaker, lockLowPerf:
		return true
	}
	return false
}

// gate 拿该候选的失败状态 (没有就建); 调用方持有 c.mu。
func (c *cand) gate(model string) *modelGate {
	if c.modelGates == nil {
		c.modelGates = map[string]*modelGate{}
	}
	g := c.modelGates[model]
	if g == nil {
		g = &modelGate{}
		c.modelGates[model] = g
	}
	return g
}

// peekGate 只读地拿失败状态 (没有就返回 nil); 调用方持有 c.mu。
func (c *cand) peekGate(model string) *modelGate {
	return c.modelGates[model]
}

// pauseOf 是该候选的退避截止时刻 (从没退避过就是零值); 调用方持有 c.mu。
func (c *cand) pauseOf(model string) time.Time {
	if g := c.peekGate(model); g != nil {
		return g.pausedUntil
	}
	return time.Time{}
}

// paused 报告该候选是否在退避中, 以及还剩多久。
func (c *cand) paused(model string) (bool, time.Duration) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if left := c.pauseOf(model).Sub(now); left > 0 {
		return true, left
	}
	return false, 0
}

// lockedIn 是锁查询的加锁版实现: 按锁种固定顺序找第一把挡路的锁。调用方必须持有
// c.mu (acquire 与队列里的检查都走它)。
// concurrency 锁不算挡路的锁: 它只抑制调度单元的试探笔, 请求本身照常按当前上限排队
// (设计 §4.4 第 6 条), 由 acquireSlot 读 sched.concLocked 判断。
func (c *cand) lockedIn(now time.Time) (bool, time.Duration, string) {
	for _, kind := range lockKinds {
		if kind == lockConcurrency {
			continue
		}
		l, ok := c.locks[kind]
		if !ok {
			continue
		}
		if l.locked(now, c.recoverProbe) {
			return true, l.lockedLeft(now), kind
		}
	}
	return false, 0, ""
}

// locked 报告该候选现在能不能真发 (自己加锁)。
func (c *cand) locked() (bool, time.Duration, string) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lockedIn(now)
}

// lockKind 给这条候选加一把锁 (同种锁取更晚的到期时间) 并唤醒排队者。
func (c *cand) lockKind(kind, reason string, dur time.Duration, path string) {
	until := time.Now().Add(dur)
	c.mu.Lock()
	c.lockKindLocked(kind, lockState{until: until, reason: reason, path: path})
	c.mu.Unlock()
	c.signal()
}

// lockKindLocked 写一条锁记录 (调用方持有 c.mu); 同种锁取更晚的到期时间。
func (c *cand) lockKindLocked(kind string, l lockState) {
	old := c.locks[kind]
	if l.until.After(old.until) || old.until.IsZero() {
		if c.locks == nil {
			c.locks = map[string]lockState{}
		}
		c.locks[kind] = l
	}
}

// lockConcurrency 锁掉超发试探: 候选本身照常用, 但该调度单元不再发行试探笔。
func (c *cand) lockConcurrency(reason string, dur time.Duration) {
	until := time.Now().Add(dur)
	c.mu.Lock()
	c.lockKindLocked(lockConcurrency, lockState{until: until, reason: reason})
	c.setConcLocked(true)
	c.mu.Unlock()
	c.signal()
}

// setConcLocked 记下本候选是否持有 concurrency 锁, 并同步调度单元的计数
// (调度单元据此判断要不要发行试探笔); 调用方持有 c.mu。
func (c *cand) setConcLocked(on bool) {
	if c.concLock == on {
		return
	}
	c.concLock = on
	if s := c.sched; s != nil {
		if on {
			s.concLocked++
		} else if s.concLocked > 0 {
			s.concLocked--
		}
	}
}

// unlockConcurrency 清掉并发试探锁 (探测通过 / 手工解锁时用)。
func (c *cand) unlockConcurrency() {
	c.mu.Lock()
	delete(c.locks, lockConcurrency)
	c.setConcLocked(false)
	c.mu.Unlock()
	c.signal()
}

// recordSuccess 清掉连续错误计数。
func (c *cand) recordSuccess(model string) {
	c.mu.Lock()
	if g := c.peekGate(model); g != nil {
		g.fails = 0
	}
	c.mu.Unlock()
}

// recordOther 记一次通用兜底失败: 连续计数 +1, 并按 retry_backoff_ms 暂停该候选;
// 计数超过退避序列长度时报告该熔断。退避是候选级的: 一条候选退避时同单元的其它候选
// 照常出队。
func (c *cand) recordOther(model string, g GateCfg) (breaker bool) {
	c.mu.Lock()
	mg := c.gate(model)
	mg.fails++
	n := mg.fails
	if pause := g.backoff(n); pause > 0 {
		if until := time.Now().Add(pause); until.After(mg.pausedUntil) {
			mg.pausedUntil = until
		}
	}
	c.mu.Unlock()
	c.signal()
	return n > len(g.RetryBackoffMs)
}

// --- 锁恢复探测 ---

// recoverRef 指向一条候选上某把锁的值槽, 恢复探测经它读写。
type recoverRef struct {
	c      *cand
	kind   string
	reason string
	path   string
}

func (r recoverRef) read() lockState {
	return r.c.locks[r.kind]
}

func (r recoverRef) write(l lockState) {
	if r.c.locks == nil {
		r.c.locks = map[string]lockState{}
	}
	r.c.locks[r.kind] = l
}

// probeOwner 判定这把锁是不是该自己发探测: 组锁只对触发成员发起, 同组其它成员跟随结果;
// 单条候选的锁 (没有成员表) 由它自己负责。
func (l lockState) probeOwner() bool { return l.trigger || len(l.members) == 0 }

// claimRecovery 认领一笔恢复探测 (只由轮询线程调用, 所以不存在并发认领):
// 按锁种顺序找第一把「锁时间已到、该自己负责、没在探测中、已过再探时刻」的锁, 标记
// recover+probing 并返回引用; 没有可认领的返回 claimed=false, 轮询下一拍再看。
func (c *cand) claimRecovery(now time.Time) (recoverRef, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.recoverProbe {
		return recoverRef{}, false
	}
	for _, kind := range lockKinds {
		l, ok := c.locks[kind]
		if !ok || !recoverProbeable(kind) || l.active(now) || l.probing || !l.probeOwner() {
			continue
		}
		if now.Before(l.nextProbeAt) {
			continue // 上一次探测失败后还没到再探时刻
		}
		l.recover, l.probing = true, true
		c.locks[kind] = l
		c.signal()
		return recoverRef{c: c, kind: kind, reason: l.reason, path: l.path}, true
	}
	return recoverRef{}, false
}

// settleRecovery 结束一笔恢复探测 (唯一结算点):
//   - 通过: 清掉这把锁 (组锁的其它成员由调用方跟随清除);
//   - 失败: 锁留在恢复态 (仍挡路, 界面继续按恢复态显示), 只复位探测在飞, 并把再探时刻
//     记成 now + 该锁种的重锁时长 —— 轮询到点再探, 失败不会落成倒计时锁。
func (c *cand) settleRecovery(r recoverRef, ok bool, g GateCfg) {
	now := time.Now()
	c.mu.Lock()
	if ok {
		// 直接删掉这条锁记录: 留一条零值记录会被轮询当成「到期且该探」的锁反复探测。
		delete(c.locks, r.kind)
		if r.kind == lockConcurrency {
			c.setConcLocked(false)
		}
		// 低性能锁解锁即观察期起点: 之后窗口内再锁就算一次「解锁 -> 重锁」轮。
		if r.kind == lockLowPerf {
			c.gate(c.id).unlockAt = now
		}
		c.mu.Unlock()
		c.signal()
		return
	}
	l := r.read()
	l.recover, l.probing = true, false
	l.nextProbeAt = now.Add(recoverLockDur(r.kind, g))
	r.write(l)
	c.mu.Unlock()
	c.signal()
}

// recoverLockDur 是探测失败后重新加锁的时长, 按锁种取各自的配置。
func recoverLockDur(kind string, g GateCfg) time.Duration {
	switch kind {
	case lockQuota:
		return g.quotaLock()
	case lockRate:
		return g.rateLock()
	case lockLowPerf:
		return g.lowPerfLock()
	case lockConcurrency:
		return g.concurrencyLock()
	case lockBackoff:
		if len(g.RetryBackoffMs) > 0 {
			return time.Duration(g.RetryBackoffMs[0]) * time.Millisecond
		}
		return g.breakerLock()
	default: // breaker
		return g.breakerLock()
	}
}

// denyRecovery 关闭恢复探测时清除所有恢复态, 让已到期的锁恢复成普通时间锁 (热加载调用)。
func (c *cand) denyRecovery() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for kind, l := range c.locks {
		l.recover, l.probing, l.nextProbeAt = false, false, time.Time{}
		c.locks[kind] = l
	}
}

// clearLocks 强制解锁 (调试用): 清掉该候选的全部锁与失败计数。
// 同时清掉恢复探测标记与连续错误计数 (避免刚解开又立刻被旧计数再熔断)。返回清掉的锁数。
func (c *cand) clearLocks() int {
	c.mu.Lock()
	n := len(c.locks)
	c.locks = map[string]lockState{}
	c.setConcLocked(false)
	for _, g := range c.modelGates {
		g.fails = 0
		g.pausedUntil = time.Time{}
	}
	c.mu.Unlock()
	c.signal()
	return n
}

// clearKind 只清该候选的某一种锁 (界面按锁种解锁用); 返回清掉的锁数。
func (c *cand) clearKind(kind string) int {
	c.mu.Lock()
	n := 0
	if _, ok := c.locks[kind]; ok {
		n = 1
		delete(c.locks, kind)
		if kind == lockConcurrency {
			c.setConcLocked(false)
		}
	}
	c.mu.Unlock()
	c.signal()
	return n
}
