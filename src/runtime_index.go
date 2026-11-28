// runtime_index.go: 把 v1 配置折射成运行时视图 —— 候选 (U) 的转发属性、候选链、
// 调度单元 (provider, key) 的节拍, 以及设置页写回配置所需的换算。
//
// 配置的事实来源只有 config.go 的 Config; 这里的 UpstreamCfg / ModelCfg 是热路径用的
// 只读快照 (热加载时整表重建), 不参与 JSON 读写。

package main

import (
	"os"
)

// ModelCfg 是一个候选对应的真实模型 (只对外展示, 不参与路由)。
type ModelCfg struct {
	ID               string             `json:"id"`
	Reasoning        bool               `json:"reasoning,omitempty"`
	ThinkingLevelMap map[string]*string `json:"thinking_level_map,omitempty"`
	ContextWindow    int                `json:"context_window,omitempty"`
	MaxTokens        int                `json:"max_tokens,omitempty"`
}

// UpstreamCfg 是一条可路由候选 (U) 的运行时快照: 转发要的接入点与凭据、上游真实模型名、
// 报错分类规则, 以及界面显示要的三段显示名。
type UpstreamCfg struct {
	ID string // U 键 (日志与观测身份)

	Provider string // providers 表键
	Key      string // api_keys 表键
	Model    string // models 表键

	BaseURL      string            // provider 的 base_url
	Headers      map[string]string // provider 的 header 模板, ${key} 在转发时替换
	KeyValue     string            // 该 key 的真值 (来自环境变量)
	IncludeUsage bool              // 流式请求是否注入 stream_options.include_usage
	ModelName    string            // 上游要的真实模型名
	ModelInfo    *ModelCfg         // 展示参数 (只对外展示, 不参与路由)
	Error        []ErrClass        // 该 provider 的报错分类规则 (按数组顺序判定)

	// 显示名 (有 name 用 name, 否则用表键)
	ProviderDisp string
	KeyDisp      string
	ModelDisp    string

	// IntervalMs 是该 (provider, key) 的出队节拍: 有 rpm_limit 用 60/rpm_limit 秒,
	// 否则用顶层 interval_sec。
	IntervalMs int
}

// schedKey 是调度单元的键 (provider, key)。
func schedKey(provider, key string) string {
	return provider + "/" + key
}

// SchedDisplay 是调度单元 (provider, key) 的显示名: provider-1(key-1)。
func (u *UpstreamCfg) SchedDisplay() string {
	return u.ProviderDisp + "(" + u.KeyDisp + ")"
}

// Display 是候选行的显示名: provider-1(key-1)/model-name-1。
func (u *UpstreamCfg) Display() string {
	return u.SchedDisplay() + "/" + u.ModelDisp
}

// buildUpstreams 把配置里的 upstreams 表折射成运行时快照; 环境变量在这里读一次
// (热加载时重读), 配置层已校验过变量存在 (离线编辑模式可能缺失, 那笔请求会带空 key)。
func (c *Config) buildUpstreams() map[string]*UpstreamCfg {
	out := make(map[string]*UpstreamCfg, len(c.Upstreams))
	for u, up := range c.Upstreams {
		if up == nil {
			continue
		}
		p, k, m := c.Providers[up.Provider], c.ApiKeys[up.Key], c.Models[up.Model]
		if p == nil || k == nil || m == nil {
			continue
		}
		view := &UpstreamCfg{
			ID: u, Provider: up.Provider, Key: up.Key, Model: up.Model,
			BaseURL: p.BaseURL, Headers: p.Headers, IncludeUsage: p.includeUsage(),
			ModelName: m.Name, Error: p.Error,
			ProviderDisp: c.providerName(up.Provider), KeyDisp: c.keyName(up.Key), ModelDisp: c.modelName(up.Model),
			IntervalMs: c.intervalMs(up.Provider, up.Key),
		}
		if v, ok := os.LookupEnv(k.Env); ok {
			view.KeyValue = v
		}
		view.ModelInfo = &ModelCfg{
			ID: m.Name, Reasoning: m.Reasoning, ThinkingLevelMap: m.ThinkingLevelMap,
			ContextWindow: m.ContextWindow, MaxTokens: m.MaxTokens,
		}
		out[u] = view
	}
	return out
}

// intervalMs 是调度单元的出队节拍: 该 key 声明了 rpm_limit 就按它折算, 否则用顶层
// interval_sec。同一 (provider, key) 下所有候选共用同一个节拍。
func (c *Config) intervalMs(provider, key string) int {
	_ = provider
	if k := c.ApiKeys[key]; k != nil {
		if ms := k.intervalMs(); ms > 0 {
			return ms
		}
	}
	return secToMs(c.IntervalSec)
}

// declaredCap 是并发上限的声明值: key 写了 concurrency 就用它, 没写就是 1。
func (c *Config) declaredCap(key string) int {
	if k := c.ApiKeys[key]; k != nil && k.Concurrency != nil && *k.Concurrency >= 1 {
		return *k.Concurrency
	}
	return minSoftCap
}

// expandedAliases 返回逻辑名到候选链的映射, 元素是 (U 键, 上游真实模型名) —— 与旧的
// 「(上游 id, 模型 id)」口径一致, 只是身份换成 v1 的 U 键; 组与自动补组已在加载时
// 合并进 Chains。
func (c *Config) expandedAliases() map[string][][2]string {
	out := make(map[string][][2]string, len(c.Chains))
	for name, chain := range c.Chains {
		pairs := make([][2]string, 0, len(chain))
		for _, u := range chain {
			up := c.Upstreams[u]
			if up == nil {
				continue
			}
			modelName := ""
			if m := c.Models[up.Model]; m != nil {
				modelName = m.Name
			}
			pairs = append(pairs, [2]string{u, modelName})
		}
		out[name] = pairs
	}
	return out
}

// setGate 把内部门控参数写回配置的秒字段 (设置页编辑后落盘用)。
func (c *Config) setGate(g GateCfg) {
	c.IntervalSec, c.SemWaitSec, c.QueueWaitSec = msToSec(g.IntervalMs), msToSec(g.SemWaitMs), msToSec(g.QueueWaitMs)
	c.ConcurrencyLockSec, c.QuotaLockSec, c.BreakerLockSec = msToSec(g.ConcurrencyLockMs), msToSec(g.QuotaLockMs), msToSec(g.BreakerLockMs)
	c.RateLockSec = msToSec(g.RateLockMs)
	c.PerfWindowSec = msToSec(g.PerfWindowMs)
	c.LowPerfPeakMax, c.LowPerfAvgMax, c.LowPerfRelMax = g.LowPerfPeakMax, g.LowPerfAvgMax, g.LowPerfRelMax
	c.LowPerfLockSec, c.LowPerfTtfbMaxSec = msToSec(g.LowPerfLockMs), msToSec(g.LowPerfTtfbMaxMs)
	c.LowPerfExempt = g.LowPerfExempt
	v := msToSec(g.AbortTimeoutMs) // 显式写回 (含 0 = 关闭), 不丢"已显式关闭"这一事实
	c.AbortTimeoutSec = &v
	c.RetryBackoffSec = msListToSec(g.RetryBackoffMs)
	c.StickyTtlSec = msToSec(g.StickyTTLMs)
}

// setTimeouts 把三项网络超时写回配置的秒字段 (设置页编辑后落盘用)。
func (c *Config) setTimeouts(t Timeouts) {
	c.ConnectSec, c.ResponseHeaderSec, c.StreamIdleSec = msToSec(t.ConnectMs), msToSec(t.ResponseHeaderMs), msToSec(t.StreamIdleMs)
}

// defaultGroup 是旧「默认额度组」的空串标记: v1 里没有额度组, 界面与事件文案沿用
// 这个常量表示「没有具名分组」的那一档。
const defaultGroup = ""

// groupLabel 把组名写成事件文案里的短词 (空串是内部键, 不能直出)。
func groupLabel(group string) string {
	if group == defaultGroup {
		return "def"
	}
	return group
}
