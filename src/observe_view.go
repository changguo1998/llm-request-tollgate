// observe_view.go: 观测面快照 (GET /state) 与推送循环。

package main

import (
	"encoding/json"
	"net/http"
	"os"
	"sort"
	"strconv"
	"time"
)

// flowActives 拷贝当前进行中的请求 (按开始时间升序): 每段尝试的 Segs 已是秒, 已结算;
// 当前阶段的进入时刻填进 CurAt (JSON 里的 stageAt 是内部记账, 不出原始时刻)。卡住原因
// (Gate) 带上按本拍时刻现算的剩余时长 —— 与模型表的锁倒计时同口径, 链尾的倒计时每拍都走。
func (a *App) flowActives() []flow {
	a.flowMu.Lock()
	now := time.Now()
	out := make([]flow, 0, len(a.flows))
	for _, f := range a.flows {
		v := *f
		v.Tries = make([]flowTry, len(f.Tries))
		copy(v.Tries, f.Tries)
		for i := range v.Tries {
			v.Tries[i].Segs = append([]float64(nil), f.Tries[i].Segs...)
		}
		if n := len(v.Tries); n > 0 && v.Tries[n-1].Cur >= 0 && !f.stageAt.IsZero() {
			v.Tries[n-1].CurAt = f.stageAt.UnixMilli()
		}
		if !v.gateUntil.IsZero() {
			v.Gate += " " + durStr(v.gateUntil.Sub(now))
		}
		out = append(out, v)
	}
	a.flowMu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].StartTime.Before(out[j].StartTime) })
	return out
}

// candViews 读每个调度单元 (provider, key) 的瞬时状态, 每行带上它下面各候选 (U) 的
// 锁与队列明细。调度单元与候选共用一个互斥量, 所以整行一次短锁读完, 不嵌套。
func (a *App) candViews() []candView {
	a.mu.RLock()
	scheds := make([]*sched, 0, len(a.scheds))
	for _, s := range a.scheds {
		scheds = append(scheds, s)
	}
	bySched := make(map[*sched][]*cand, len(a.scheds))
	for _, c := range a.cands {
		bySched[c.sched] = append(bySched[c.sched], c)
	}
	ups, cfg := a.upstreams, a.cfg
	a.mu.RUnlock()
	now := time.Now()
	out := make([]candView, 0, len(scheds))
	for _, s := range scheds {
		out = append(out, s.view(bySched[s], ups, cfg, now))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// view 读一个调度单元的瞬时状态: 队列与并发上限来自调度单元, 锁与退避按候选汇总。
// 每一项是 (provider, key) 一行, 明细挂在该行下面的候选上。身份由配置折射: 表键
// (provider / key) 供控制接口与日志沿用, 显示名供界面 (§6)。
func (s *sched) view(cands []*cand, ups map[string]*UpstreamCfg, cfg *Config, now time.Time) candView {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := candView{
		ID: schedKey(s.provider, s.key), Provider: s.provider, Key: s.key,
		Queue: len(s.flow), ModelQueue: 0,
		InFlight: s.inFlight, SoftCap: s.softCap, Probing: s.probing,
	}
	// 显示名: 有 name 用 name, 否则回落表键; 配置缺失时 (理论上不会) 也回落表键。
	v.ProviderDisp, v.KeyDisp = s.provider, s.key
	if cfg != nil {
		v.ProviderDisp, v.KeyDisp = cfg.providerName(s.provider), cfg.keyName(s.key)
		v.KeyCount = cfg.KeyCount[s.provider]
	}
	v.Display = v.ProviderDisp + "(" + v.KeyDisp + ")"
	if left := s.nextSend.Sub(now); left > 0 {
		v.NextMs = msCeil(left)
	}
	lockLeft := map[string]int64{}
	lockRecover := map[string]bool{}
	models := make([]candModelLock, 0, len(cands))
	for _, c := range cands {
		up := ups[c.id]
		modelName := ""
		display := c.id
		if up != nil {
			modelName, display = up.ModelName, up.Label()
		}
		v.ModelQueue += c.queued()
		// 每个候选只对应一个真实模型: 退避与连续错误合成一行。
		row := candModelLock{Model: modelName, Queue: c.queued()}
		if row.Model == "" {
			row.Model = c.id
		}
		row.Upstream, row.Display = c.id, display
		for model, g := range c.modelGates {
			_ = model
			if g.fails > row.Fails {
				row.Fails = g.fails
			}
			if g.fails > v.ErrStrk {
				v.ErrStrk = g.fails
			}
			if left := g.pausedUntil.Sub(now); left > 0 {
				row.PausedMs = msCeil(left)
				if row.PausedMs > v.PausedMs {
					v.PausedMs = row.PausedMs
				}
			}
		}
		var longest int64
		var longestWhy string
		var recoverWhy string
		// 候选与调度单元共用一把互斥量, 这里已经在 s.mu 内, 直接读锁表 (不再调会加锁的辅助)。
		for _, kind := range lockKinds {
			l, ok := c.locks[kind]
			if !ok || !l.locked(now, c.recoverProbe) {
				continue
			}
			left := l.lockedLeft(now).Milliseconds()
			// 到期待恢复探测 (恢复态或开着探测却还没到期锁定): 剩余固定按 00:00 显示。
			recovering := left <= 0
			if left > lockLeft[kind] {
				lockLeft[kind] = left
			}
			if recovering {
				lockRecover[kind] = true
				if recoverWhy == "" {
					recoverWhy = kind
				}
			}
			if left > longest {
				longest, longestWhy = left, kind
			}
			if kind == lockConcurrency && left > v.ConcMs {
				v.ConcMs = left
			}
		}
		if longest > row.LeftMs {
			row.LeftMs, row.Why = longest, longestWhy
		}
		// 没有活跃剩余时间但锁仍在挡路 = 恢复探测中: 记恢复态, 界面显示 00:00。
		if row.LeftMs <= 0 && recoverWhy != "" {
			row.Recover, row.Why = true, recoverWhy
		}
		models = append(models, row)
	}
	seen := map[string]bool{}
	names := make([]string, 0, len(lockLeft)+len(lockRecover))
	for kind := range lockLeft {
		if !seen[kind] {
			seen[kind] = true
			names = append(names, kind)
		}
	}
	for kind := range lockRecover {
		if !seen[kind] {
			seen[kind] = true
			names = append(names, kind)
		}
	}
	sort.Strings(names)
	for _, kind := range names {
		rec := lockRecover[kind]
		// 有活跃剩余时间就按剩余时间显示; 只剩恢复态时 LockMs 为 0, Recover 让界面写 00:00。
		v.Groups = append(v.Groups, candGroup{Name: kind, LockMs: lockLeft[kind], Recover: rec && lockLeft[kind] <= 0})
		if lockLeft[kind] > v.LockMs {
			v.LockMs, v.LockWhy = lockLeft[kind], kind
		}
		if rec && lockLeft[kind] <= 0 {
			v.LockRecover = true
			if v.LockWhy == "" {
				v.LockWhy = kind
			}
		}
	}
	sort.Slice(models, func(i, j int) bool { return models[i].Model < models[j].Model })
	v.Models = models
	return v
}

func (a *App) listenAddr() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.cfg == nil {
		return ""
	}
	return a.cfg.Listen
}

// stickySnapshot 返回各逻辑名当前的粘性偏好候选 (观测面展示用, TUI 第 1 页标记
// 每组的 *)。aliases 取引用后在锁外读 (applyConfig 整体换新 map), 与 candViews 同口径。
// 有请求进行中的逻辑名倒计时按设定值满显 (窗口从请求结束才起算); 锁序: flowMu 与
// a.mu 先后各自取用不嵌套, 再进 sticky 的锁, 与 applyConfig 的 a.mu -> sticky.mu 一致。
func (a *App) stickySnapshot() map[string]stickyView {
	a.mu.RLock()
	aliases := a.aliases
	a.mu.RUnlock()
	if a.sticky == nil {
		return nil
	}
	return a.sticky.pairs(aliases, a.gate.stickyTTL(), time.Now(), a.inflightLogicals())
}

// inflightLogicals 返回当前有进行中请求的逻辑名集合: 这些逻辑名的粘性失效窗口还没开始
// (最近一次请求尚未结束), pairs 里它们的倒计时按设定值 (TTL) 满显, 不动也不递减。
func (a *App) inflightLogicals() map[string]bool {
	a.flowMu.Lock()
	defer a.flowMu.Unlock()
	out := make(map[string]bool, len(a.flows))
	for _, f := range a.flows {
		out[f.Logical] = true
	}
	return out
}

// snapshot 组装一份观测载荷 (since = TUI 上次拿到的 MaxSeq)。
func (a *App) snapshot(since uint64) pulse {
	evs, max := a.eventsSince(since)
	now := time.Now()
	p := pulse{
		Ver:    viewVer,
		Listen: a.listenAddr(), Now: now.Format(time.RFC3339Nano),
		Active: a.flowActives(), Cands: a.candViews(), Events: evs, MaxSeq: max,
		Sticky: a.stickySnapshot(),
	}
	if !a.born.IsZero() {
		p.StartedAt = a.born.UTC().Format(time.RFC3339Nano)
	}
	// 速度参考参数表每小时整体替换 (swap 指针), 锁外读旧表是安全的。
	a.perfRefMu.RLock()
	if a.perfRef != nil {
		p.Perf = a.perfRef.byModel
	}
	a.perfRefMu.RUnlock()
	return p
}

// serveState 是只读观测面 (GET /state): 进行中的请求 + 候选调度状态 + 新增事件。
// 不给客户端用, 给运维面 (TUI) 看。
func (a *App) serveState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "only GET /state")
		return
	}
	since, _ := strconv.ParseUint(r.URL.Query().Get("since"), 10, 64)
	w.Header().Set("Content-Type", "application/json")
	b, err := json.Marshal(a.snapshot(since))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	w.Write(b)
}

// startPulseLoop 每秒把观测载荷写到日志同目录的 tui-pulse.json: -tui 同进程时
// TUI 直接读文件, 不起 HTTP 轮询。原子替换 (临时文件 + rename), 读侧永远看到完整 JSON。
func (a *App) startPulseLoop(path string) {
	if path == "" {
		return
	}
	go func() {
		var last uint64
		seen := map[string]bool{} // 候选 -> 上一拍是否处于锁/退避中 (检测恢复用)
		for {
			p := a.snapshot(last)
			if b, err := json.Marshal(p); err == nil {
				tmp := path + ".tmp"
				if os.WriteFile(tmp, b, 0o644) == nil {
					os.Rename(tmp, path)
				}
			}
			// 锁/退避到期是"没有请求也可能发生"的状态变化, 只能靠轮询发现。
			// seen 里存的是"上一拍是否处于锁/退避中", 从有到无=恢复。恢复探测中的锁
			// (LockRecover) 仍算"忙", 探测通过或重锁后才算真的从有到无。
			for _, c := range p.Cands {
				busy := c.LockMs > 0 || c.LockRecover || c.PausedMs > 0
				if prev, ok := seen[c.ID]; ok && prev && !busy {
					a.evAdd("unlock", "", c.ID, "", "unlock")
				}
				seen[c.ID] = busy
			}
			last = p.MaxSeq
			time.Sleep(time.Second)
		}
	}()
}
