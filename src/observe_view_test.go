// observe_view_test.go: 调度单元快照的汇总口径 (拆分 candViews 前的特征测试)。

package main

import (
	"testing"
	"time"
)

// 候选快照按调度单元 (provider/key) 排序; 汇总的锁取该单元下所有候选里最久的一把
// (原因跟着它走); 模型视角按真实模型名排序, 每条候选带上自己的队列数。
func TestCandViewsLongestGroupLockAndOrder(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1/v1")
	addTestUp(t, cfg, "u2", "p1", "k1", "m2", "http://127.0.0.1:1/v1", "real-b")
	cfg.Models["m1"].Name = "real-a"
	cfg.Groups = map[string][]string{"g1": {"u1"}, "g2": {"u2"}}
	a := newTestAppCfg(t, cfg)

	c1, c2 := a.cands["u1"], a.cands["u2"]
	c1.lockKind(lockQuota, lockQuota, 5*time.Minute, "")
	c2.lockKind(lockBreaker, lockBreaker, 10*time.Minute, "")
	c1.mu.Lock()
	c1.enqueueLocked(&ticket{c: c1, model: "real-a"}, queueModel)
	c1.mu.Unlock()
	c2.mu.Lock()
	c2.enqueueLocked(&ticket{c: c2, model: "real-b"}, queueModel)
	c2.mu.Unlock()

	vs := a.candViews()
	if len(vs) != 1 {
		t.Fatalf("同一 (provider, key) 下的候选应合成一行, 得到 %d: %+v", len(vs), vs)
	}
	v := vs[0]
	// 注: candView.Display 目前没赋值 (设计 §7.1 第 2 条要求下游行带显示名, 属遗留缺口),
	// 这里只核对身份键。
	if v.ID != schedKey("p1", "k1") {
		t.Fatalf("调度单元的身份键不对: %+v", v)
	}
	if v.LockMs < int64(9*time.Minute/time.Millisecond) || v.LockWhy != lockBreaker {
		t.Errorf("汇总锁应取最久的一把 (10min / breaker): %+v", v)
	}
	// 模型视角: 每条候选一行, 按真实模型名排序, 队列数各就各位。
	if len(v.Models) != 2 || v.Models[0].Model != "real-a" || v.Models[1].Model != "real-b" {
		t.Fatalf("模型视角应按真实模型名排序: %+v", v.Models)
	}
	for _, md := range v.Models {
		if md.Queue != 1 {
			t.Errorf("%s 的队列数应为 1: %+v", md.Model, md)
		}
		if md.Upstream == "" || md.Display == "" {
			t.Errorf("%s 的行应带候选键与显示名: %+v", md.Model, md)
		}
	}
	if v.ModelQueue != 2 {
		t.Errorf("调度单元的模型队列合计应为 2, 得到 %d", v.ModelQueue)
	}
	// 这家只有一把 key: 界面省略 api_key (只写供应商名)。
	if v.KeyCount != 1 {
		t.Errorf("单 key 供应商的调度单元 key_count 应为 1: %+v", v)
	}
}

// 锁到期待恢复探测期间 (剩余 0ms, 仍算锁定) 也要出现在观测面: 锁种进 groups 并带
// recover 标记 (界面据此固定显示 00:00), 不在探测期间从界面上消失。
func TestCandViewsRecoveringLockVisible(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1/v1")
	on := true
	cfg.ProbeEnabled = &on
	cfg.Models["m1"].Name = "real-a"
	a := appWithGate(t, cfg, GateCfg{})

	c := a.cands["u1"]
	c.mu.Lock()
	// 到期 (until 在过去) 且已认领探测: 恢复态, lockedLeft 为 0 但仍算锁定。
	c.locks[lockBreaker] = lockState{reason: lockBreaker, until: time.Now().Add(-time.Second), recover: true, probing: true}
	c.mu.Unlock()

	vs := a.candViews()
	if len(vs) != 1 {
		t.Fatalf("应合成 1 行, 得到 %d", len(vs))
	}
	v := vs[0]
	if !v.LockRecover {
		t.Errorf("恢复态锁应让 LockRecover 为 true: %+v", v)
	}
	if v.LockMs != 0 || v.LockWhy != lockBreaker {
		t.Errorf("恢复态没有剩余时间, 原因应记 breaker: %+v", v)
	}
	if len(v.Groups) != 1 || v.Groups[0].Name != lockBreaker || !v.Groups[0].Recover || v.Groups[0].LockMs != 0 {
		t.Errorf("锁种快照应带 recover 标记且剩余为 0: %+v", v.Groups)
	}
	if len(v.Models) != 1 || !v.Models[0].Recover || v.Models[0].LeftMs != 0 || v.Models[0].Why != lockBreaker {
		t.Errorf("模型视角应带恢复标记: %+v", v.Models)
	}
}

// 调度单元快照带上「该 provider 有几把 api_key」: 多 key 的供应商 key_count 为 2, 界面
// 据此保留 (key); 同一家的两个调度单元各占一行。
func TestCandViewsMultiKey(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1/v1")
	addTestUp(t, cfg, "u2", "p1", "k2", "m2", "http://127.0.0.1:1/v1", "real-b")
	cfg.Groups = map[string][]string{"g1": {"u1", "u2"}}
	a := newTestAppCfg(t, cfg)

	vs := a.candViews()
	if len(vs) != 2 {
		t.Fatalf("同一家的两把 key 应是两个调度单元, 得到 %d: %+v", len(vs), vs)
	}
	for _, v := range vs {
		if v.KeyCount != 2 {
			t.Errorf("p1 有两把 key, 调度单元 %s 的 key_count 应为 2: %+v", v.ID, v)
		}
	}
}
