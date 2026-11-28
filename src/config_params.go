// config_params.go: 运行时共用的超时与门控参数 (与配置文件的读写形状无关)。
// 配置层见 config.go (v1 格式); 这里只放内部单位 (毫秒) 的参数与缺省值。

package main

import (
	"time"
)

// Timeouts 是三项网络超时的内部单位 (毫秒)。
type Timeouts struct {
	ConnectMs        int `json:"connect_ms"`
	ResponseHeaderMs int `json:"response_header_ms"`
	StreamIdleMs     int `json:"stream_idle_ms"`
}

// gateIntervalMs 是出队节拍的缺省值 (0.5 秒)。
const gateIntervalMs = 500

// defaultLowPerfRelMax 是低吞吐相对门槛的缺省值 (当前平均 / 历史平均 < 20%)。
const defaultLowPerfRelMax = 0.2

// defaultAbortTimeoutSec 是流式打断超时的缺省值 (秒); 显式 0 = 关闭打断。
const defaultAbortTimeoutSec = 60.0

// GateCfg 是所有调度单元共用的门控参数 (内部单位: 毫秒)。
type GateCfg struct {
	IntervalMs        int `json:"interval_ms"`
	SemWaitMs         int `json:"sem_wait_ms"`
	QueueWaitMs       int `json:"queue_wait_ms"`
	ConcurrencyLockMs int `json:"concurrency_lock_ms"`
	QuotaLockMs       int `json:"quota_lock_ms"`
	BreakerLockMs     int `json:"breaker_lock_ms"`
	// RateLockMs 是频率类锁的时长 (新增锁种 rate); 响应里解析到重置时间时优先用解析值。
	RateLockMs int `json:"rate_lock_ms"`
	// 低性能锁: 覆盖两种「慢到没有实用价值」—— 低吞吐 (峰值与平均低于绝对门槛, 且
	// 当前平均 / 历史平均低于 lowperf_rel_max) 或 高延迟 (窗口内平均首字节时延超过阈值),
	// 任一命中即锁该候选。
	PerfWindowMs     int     `json:"perf_window_ms"`
	LowPerfPeakMax   int     `json:"lowperf_peak_max"`    // 低吞吐峰值上限 (r* 绝对值)
	LowPerfAvgMax    int     `json:"lowperf_avg_max"`     // 低吞吐平均上限 (r* 绝对值)
	LowPerfRelMax    float64 `json:"lowperf_rel_max"`     // 低吞吐相对门槛: 当前平均 / 历史平均 < 它
	LowPerfTtfbMaxMs int     `json:"lowperf_ttfb_max_ms"` // 高延迟阈值 (平均首字节时延, ms); 0 = 关闭该项
	LowPerfLockMs    int     `json:"lowperf_lock_ms"`
	// LowPerfExempt 是低性能锁豁免名单 (解析与匹配在配置层, 这里只留原始条目供展示)。
	LowPerfExempt []string `json:"lowperf_exempt,omitempty"`
	// AbortTimeoutMs 是流式打断超时 (ms): 解码时长 (从首字节起算) 超过它、且实时性能
	// 低于低性能锁的绝对与相对门槛时, 打断这条流并打低性能锁; 0 = 关闭打断。与高延迟
	// 阈值 (lowperf_ttfb_max_ms, 那是 TTFB) 不是同一个量。
	AbortTimeoutMs int   `json:"abort_timeout_ms"`
	RetryBackoffMs []int `json:"retry_backoff_ms"`
	// StickyTTLMs 是粘性失效窗口: 逻辑名空闲超过它, 偏好作废重选。缺省 5min。
	StickyTTLMs int `json:"sticky_ttl_ms"`
}

// 秒 <-> 毫秒换算 (配置文件为秒可小数, 代码内部毫秒取整)。
func secToMs(s float64) int {
	return int(s*1000 + 0.5)
}

func msToSec(ms int) float64 {
	return float64(ms) / 1000
}

func secListToMs(ls []float64) []int {
	out := make([]int, len(ls))
	for i, v := range ls {
		out[i] = secToMs(v)
	}
	return out
}

func msListToSec(ls []int) []float64 {
	out := make([]float64, len(ls))
	for i, v := range ls {
		out[i] = msToSec(v)
	}
	return out
}

// normGate 按缺省值补齐门控参数 (热加载与单测都可能给零值)。
func normGate(g GateCfg) GateCfg {
	if g.IntervalMs <= 0 {
		g.IntervalMs = gateIntervalMs
	}
	if g.SemWaitMs <= 0 {
		g.SemWaitMs = 5000
	}
	if g.QueueWaitMs <= 0 {
		g.QueueWaitMs = 10000
	}
	if g.ConcurrencyLockMs <= 0 {
		g.ConcurrencyLockMs = 3600000
	}
	if g.QuotaLockMs <= 0 {
		g.QuotaLockMs = 600000
	}
	if g.BreakerLockMs <= 0 {
		g.BreakerLockMs = 300000
	}
	if g.RateLockMs <= 0 {
		g.RateLockMs = 60000
	}
	if g.PerfWindowMs <= 0 {
		g.PerfWindowMs = 300000 // 5min
	}
	if g.LowPerfPeakMax <= 0 {
		g.LowPerfPeakMax = 5
	}
	if g.LowPerfAvgMax <= 0 {
		g.LowPerfAvgMax = 1
	}
	if g.LowPerfRelMax <= 0 {
		g.LowPerfRelMax = defaultLowPerfRelMax
	}
	if g.LowPerfRelMax > 1 {
		g.LowPerfRelMax = 1
	}
	if g.LowPerfLockMs <= 0 {
		g.LowPerfLockMs = 300000
	}
	// AbortTimeoutMs 与 LowPerfTtfbMaxMs 不在 normGate 补缺省: 0 是有意义的「关闭」。
	if g.StickyTTLMs <= 0 {
		g.StickyTTLMs = 300000 // 5min
	}
	if len(g.RetryBackoffMs) == 0 {
		g.RetryBackoffMs = []int{10000, 20000, 30000}
	}
	return g
}

// 调度里用 Duration。
func (g GateCfg) interval() time.Duration { return time.Duration(g.IntervalMs) * time.Millisecond }
func (g GateCfg) semWait() time.Duration  { return time.Duration(g.SemWaitMs) * time.Millisecond }
func (g GateCfg) queueWait() time.Duration {
	return time.Duration(g.QueueWaitMs) * time.Millisecond
}
func (g GateCfg) concurrencyLock() time.Duration {
	return time.Duration(g.ConcurrencyLockMs) * time.Millisecond
}
func (g GateCfg) quotaLock() time.Duration {
	return time.Duration(g.QuotaLockMs) * time.Millisecond
}
func (g GateCfg) rateLock() time.Duration {
	return time.Duration(g.RateLockMs) * time.Millisecond
}
func (g GateCfg) breakerLock() time.Duration {
	return time.Duration(g.BreakerLockMs) * time.Millisecond
}

// 性能窗 (低性能锁样本与 TUI 展示共用)。
func (g GateCfg) perfWindow() time.Duration {
	return time.Duration(g.PerfWindowMs) * time.Millisecond
}
func (g GateCfg) lowPerfLock() time.Duration {
	return time.Duration(g.LowPerfLockMs) * time.Millisecond
}

// lowPerfTtfbMax 是高延迟阈值; 0 = 关闭该项。
func (g GateCfg) lowPerfTtfbMax() time.Duration {
	return time.Duration(g.LowPerfTtfbMaxMs) * time.Millisecond
}

// stickyTTL 是粘性失效窗口 (0 = 关闭, 但 normGate 缺省补 5min, 实际恒开启)。
func (g GateCfg) stickyTTL() time.Duration {
	return time.Duration(g.StickyTTLMs) * time.Millisecond
}

// backoff 返回第 n 次连续失败该暂停多久; 超出序列长度返回 0 (那一次该进熔断)。
func (g GateCfg) backoff(n int) time.Duration {
	if n < 1 || n > len(g.RetryBackoffMs) {
		return 0
	}
	return time.Duration(g.RetryBackoffMs[n-1]) * time.Millisecond
}
