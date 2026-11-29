// config_v1.go: 配置格式 v1 —— providers / api_keys / models / upstreams / groups 五张
// 实体表, 加 locks 锁分组与六个 *_lock_group 引用; 设计见 docs/design-config-v1.md §3 至 §5。
//
// 本文件是第 1 批新增的配置层: 类型与函数名统一带 V1 后缀, 避免与旧 Config 冲突。
// 第 2 批把运行时切过来时会删掉旧层, 同时去掉这里的 V1 后缀 (纯机械改名)。

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
)

// 六种锁 (locks 的键也就是锁种名)。
const (
	lockQuota       = "quota"
	lockRate        = "rate"
	lockConcurrency = "concurrency"
	lockBreaker     = "breaker"
	lockBackoff     = "backoff"
	lockLowPerf     = "lowperf"
)

// lockKinds 是六种锁的固定顺序 (界面与标签用它输出稳定结果)。
var lockKinds = []string{lockQuota, lockRate, lockConcurrency, lockBreaker, lockBackoff, lockLowPerf}

// ErrClass 是一条报错分类规则: 类名 + 状态码 + 关键词。
// 类内是「或」: 状态码命中任一, 或匹配文本里出现任一关键词, 即归入该类;
// 类名与锁种同名 (quota / rate / concurrency) 时上那把锁, 其它类名只做分类。
type ErrClass struct {
	Name     string   `json:"name"`
	Codes    []int    `json:"codes,omitempty"`
	Keywords []string `json:"keywords,omitempty"`
}

// Provider 是一家上游接入点: base_url 自带路径前缀 (含 /v1), headers 里的 ${key}
// 在选定 key 之后替换成真值, error 是按数组顺序判定的报错分类规则。
type Provider struct {
	Name         string            `json:"name,omitempty"`
	BaseURL      string            `json:"base_url"`
	Headers      map[string]string `json:"headers,omitempty"`
	IncludeUsage *bool             `json:"include_usage,omitempty"`
	Error        []ErrClass        `json:"error,omitempty"`
}

// includeUsage 是流式请求是否注入 stream_options.include_usage: 缺省 true,
// 不认该参数的网关显式写 false。
func (p *Provider) includeUsage() bool {
	return p.IncludeUsage == nil || *p.IncludeUsage
}

// ApiKey 是一把凭据: 真 key 只在环境变量里 (env), 不落盘。
// RpmLimit 有值时该 key 的出队节拍 = 60 / rpm_limit 秒; Concurrency 是并发上限的
// 初始/参考值, 也是探顶起点 (运行时上限可以探到它以上)。
type ApiKey struct {
	Name        string `json:"name,omitempty"`
	Env         string `json:"env"`
	RpmLimit    *int   `json:"rpm_limit,omitempty"`
	Concurrency *int   `json:"concurrency,omitempty"`
}

// interval 是按 rpm_limit 折算出的出队节拍; 没写 rpm_limit 时返回 0 (调用方用顶层
// interval_sec)。校验保证 RpmLimit 大于 0。
func (k *ApiKey) intervalMs() int {
	if k == nil || k.RpmLimit == nil || *k.RpmLimit <= 0 {
		return 0
	}
	return 60000 / *k.RpmLimit
}

// Model 是一个真实模型: name 是上游要的模型名 (请求改写用), 其余字段只展示。
type Model struct {
	Name             string             `json:"name"`
	Reasoning        bool               `json:"reasoning,omitempty"`
	ThinkingLevelMap map[string]*string `json:"thinking_level_map,omitempty"`
	ContextWindow    int                `json:"context_window,omitempty"`
	MaxTokens        int                `json:"max_tokens,omitempty"`
}

// Upstream 是一条可路由候选 (U = provider + key + model); 默认锁粒度就是它。
type Upstream struct {
	Provider string `json:"provider"`
	Key      string `json:"key"`
	Model    string `json:"model"`
}

// LockGroup 是一个展开后的锁组: 组内成员是 concrete 的 upstreams 键, 按字典序
// 排列 (落盘与日志都要稳定的顺序); Patterns 是组里写的原始成员写法 (落盘不展开成员用)。
type LockGroup struct {
	Name     string   // locks 里的组名 (仅用于日志与说明)
	Members  []string // 展开后的 upstreams 键
	Patterns []string // 原始成员写法 (具体键或 provider(key)/model 模式)
}

// Config 是配置格式 v1 的全部内容: 顶层扁平参数 + 五张实体表 + groups + locks。
// 时间字段在配置文件里以秒表达 (允许小数), 内部经 gate()/timeouts() 换成毫秒。
type Config struct {
	Listen  string `json:"listen"`
	LogPath string `json:"log_path"`
	// timeouts (扁平, 秒, 可小数)
	ConnectSec        float64 `json:"connect_sec"`
	ResponseHeaderSec float64 `json:"response_header_sec"`
	StreamIdleSec     float64 `json:"stream_idle_sec"`
	// gate 门控参数 (扁平; 时间为秒可小数, 非时间项原单位)
	IntervalSec        float64 `json:"interval_sec"`
	SemWaitSec         float64 `json:"sem_wait_sec"`
	QueueWaitSec       float64 `json:"queue_wait_sec"`
	ConcurrencyLockSec float64 `json:"concurrency_lock_sec"`
	QuotaLockSec       float64 `json:"quota_lock_sec"`
	BreakerLockSec     float64 `json:"breaker_lock_sec"`
	RateLockSec        float64 `json:"rate_lock_sec"`   // 频率类锁时长 (解析到重置时间时优先用解析值)
	PerfWindowSec      float64 `json:"perf_window_sec"` // 性能窗 (低性能锁样本与展示共用)
	LowPerfPeakMax     int     `json:"lowperf_peak_max"`
	LowPerfAvgMax      int     `json:"lowperf_avg_max"`
	LowPerfRelMax      float64 `json:"lowperf_rel_max"`
	// LowPerfTtfbMaxSec 是高延迟阈值 (秒): 未写或任何非正值都表示关闭该项判定。
	LowPerfTtfbMaxSec float64 `json:"lowperf_ttfb_max_sec,omitempty"`
	LowPerfLockSec    float64 `json:"lowperf_lock_sec"`
	// AbortTimeoutSec 是流式打断超时 (秒): 未写 = 缺省 60, 显式 0 = 关闭打断。
	AbortTimeoutSec *float64 `json:"abort_timeout_sec,omitempty"`
	// LowPerfExempt 是低性能锁豁免名单, 写法见 §4.8 (带层级前缀, 支持通配)。
	LowPerfExempt   []string  `json:"lowperf_exempt,omitempty"`
	RetryBackoffSec []float64 `json:"retry_backoff_sec"`
	StickyTtlSec    float64   `json:"sticky_ttl_sec"`
	ProbeEnabled    *bool     `json:"probe_enabled,omitempty"`

	// 六个锁组引用: 未写 = 用锁种同名; 写空串 = 不放大; 写了别的名字必须在 locks 里存在。
	QuotaLockGroup       *string `json:"quota_lock_group,omitempty"`
	RateLockGroup        *string `json:"rate_lock_group,omitempty"`
	ConcurrencyLockGroup *string `json:"concurrency_lock_group,omitempty"`
	BreakerLockGroup     *string `json:"breaker_lock_group,omitempty"`
	BackoffLockGroup     *string `json:"backoff_lock_group,omitempty"`
	LowPerfLockGroup     *string `json:"lowperf_lock_group,omitempty"`

	Providers map[string]*Provider  `json:"providers"`
	ApiKeys   map[string]*ApiKey    `json:"api_keys"`
	Models    map[string]*Model     `json:"models"`
	Upstreams map[string]*Upstream  `json:"upstreams"`
	Groups    map[string][]string   `json:"groups"`
	Locks     map[string][][]string `json:"locks,omitempty"`

	// 以下都是加载后算出来的运行时索引, 不参与 JSON 读写。
	Chains     map[string][]string    `json:"-"` // 逻辑名 -> 候选链 (含自动补组)
	AutoGroups []string               `json:"-"` // 自动补出的组名 (字典序)
	KeyCount   map[string]int         `json:"-"` // provider 表键 -> 被多少把 api_key 引用 (界面省略单 key 用)
	Warnings   []string               `json:"-"` // 加载时的告警 (不阻塞启动)
	lockGroups map[string][]LockGroup `json:"-"` // 组名 -> 展开后的锁组
	exempts    []exempt               `json:"-"` // 解析后的低性能豁免名单
}

// ---------- 加载 ----------

// loadConfig 读 v1 格式配置 (严格模式: 环境变量缺失即报错)。
func loadConfig(path string) (*Config, error) {
	return loadConfigOpt(path, false)
}

// loadConfigOpt 读 v1 格式配置。lenient=true 只放宽「环境变量未设置」这一条
// (设置页离线编辑配置时不需要真 key)。
func loadConfigOpt(path string, lenient bool) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, err
	}
	c.applyDefaults()
	if err := c.prepare(lenient); err != nil {
		return nil, err
	}
	return &c, nil
}

// applyDefaults 按 §3.1 的表补顶层缺省值; 集合类字段补成空表, 免得后面到处判 nil。
func (c *Config) applyDefaults() {
	if c.Listen == "" {
		c.Listen = "127.0.0.1:8787"
	}
	if c.LogPath == "" {
		c.LogPath = "var/requests.jsonl"
	}
	defFloat(&c.ConnectSec, 10)
	defFloat(&c.ResponseHeaderSec, 120)
	defFloat(&c.StreamIdleSec, 240)
	defFloat(&c.IntervalSec, 0.5)
	defFloat(&c.SemWaitSec, 5)
	defFloat(&c.QueueWaitSec, 10)
	defFloat(&c.ConcurrencyLockSec, 3600)
	defFloat(&c.QuotaLockSec, 600)
	defFloat(&c.BreakerLockSec, 300)
	defFloat(&c.RateLockSec, 60)
	defFloat(&c.PerfWindowSec, 300)
	defInt(&c.LowPerfPeakMax, 5)
	defInt(&c.LowPerfAvgMax, 1)
	defFloat(&c.LowPerfRelMax, defaultLowPerfRelMax)
	if c.LowPerfRelMax > 1 {
		c.LowPerfRelMax = 1
	}
	defFloat(&c.LowPerfLockSec, 300)
	defFloat(&c.StickyTtlSec, 300)
	if len(c.RetryBackoffSec) == 0 {
		c.RetryBackoffSec = []float64{10, 20, 30}
	}
	if c.Providers == nil {
		c.Providers = map[string]*Provider{}
	}
	if c.ApiKeys == nil {
		c.ApiKeys = map[string]*ApiKey{}
	}
	if c.Models == nil {
		c.Models = map[string]*Model{}
	}
	if c.Upstreams == nil {
		c.Upstreams = map[string]*Upstream{}
	}
	if c.Groups == nil {
		c.Groups = map[string][]string{}
	}
	if c.Locks == nil {
		c.Locks = map[string][][]string{}
	}
}

// defFloat / defInt 只把「没写」(零值) 补成缺省; 负数原样留给 checkParams 报错,
// 免得把显式写错的负值悄悄抹成缺省。
func defFloat(p *float64, v float64) {
	if *p == 0 {
		*p = v
	}
}

func defInt(p *int, v int) {
	if *p == 0 {
		*p = v
	}
}

// prepare 依次做引用校验、候选链与自动补组、locks 展开、豁免名单解析, 最后汇总
// 告警。所有「报错」级问题一次性收集成多行错误, 便于 -check 一次看全。
func (c *Config) prepare(lenient bool) error {
	var errs []string
	errs = append(errs, c.checkTables()...)
	errs = append(errs, c.checkUpstreams()...)
	errs = append(errs, c.checkProviders()...)
	errs = append(errs, c.checkApiKeys(lenient)...)
	errs = append(errs, c.checkModels()...)
	errs = append(errs, c.checkParams()...)
	errs = append(errs, c.buildChains()...)
	c.KeyCount = c.countKeys()
	errs = append(errs, c.expandLocks()...)
	errs = append(errs, c.parseExempts()...)
	c.collectWarnings()
	if len(errs) > 0 {
		return fmt.Errorf("config invalid:\n%s", strings.Join(errs, "\n"))
	}
	return nil
}

// checkTables 是校验第 1 条: providers / api_keys / models / upstreams 必须非空。
// groups 允许留空 —— 没进组的 U 会自动补组 (第 18 条), 所以只要 upstreams 非空,
// 自动补组后 groups 必然非空。
func (c *Config) checkTables() []string {
	var errs []string
	for _, t := range []struct {
		name string
		n    int
	}{
		{"providers", len(c.Providers)},
		{"api_keys", len(c.ApiKeys)},
		{"models", len(c.Models)},
		{"upstreams", len(c.Upstreams)},
	} {
		if t.n == 0 {
			errs = append(errs, fmt.Sprintf("%s: 表为空 (五张实体表都必须非空)", t.name))
		}
	}
	return errs
}

// checkUpstreams 是校验第 2, 4, 12 条: U 的三段引用存在、同一 (provider, key, model)
// 只有一行、同一把 key 不得被多个 provider 引用 (否则一把凭据跨家, 冷却范围说不清)。
func (c *Config) checkUpstreams() []string {
	var errs []string
	triples := map[string]string{} // "p\x00k\x00m" -> 第一个用到它的 U 键
	keyProv := map[string]string{} // key 键 -> 用它的 provider 键
	for _, u := range sortedKeysOf(c.Upstreams) {
		up := c.Upstreams[u]
		if up == nil {
			errs = append(errs, fmt.Sprintf("upstreams.%s: 值为空", u))
			continue
		}
		up.Provider, up.Key, up.Model = strings.TrimSpace(up.Provider), strings.TrimSpace(up.Key), strings.TrimSpace(up.Model)
		if _, ok := c.Providers[up.Provider]; !ok {
			errs = append(errs, fmt.Sprintf("upstreams.%s: provider %q 未定义", u, up.Provider))
		}
		if _, ok := c.ApiKeys[up.Key]; !ok {
			errs = append(errs, fmt.Sprintf("upstreams.%s: key %q 未定义", u, up.Key))
		}
		if _, ok := c.Models[up.Model]; !ok {
			errs = append(errs, fmt.Sprintf("upstreams.%s: model %q 未定义", u, up.Model))
		}
		triple := up.Provider + "\x00" + up.Key + "\x00" + up.Model
		if prev, dup := triples[triple]; dup {
			errs = append(errs, fmt.Sprintf("upstreams.%s: 与 %s 是同一个 (provider, key, model) 组合", u, prev))
		} else {
			triples[triple] = u
		}
		if prev, dup := keyProv[up.Key]; dup && prev != up.Provider {
			errs = append(errs, fmt.Sprintf("api_keys.%s: 同时被 provider %q 与 %q 引用 (一把 key 只能隶属一个 provider)",
				up.Key, prev, up.Provider))
		} else {
			keyProv[up.Key] = up.Provider
		}
	}
	return errs
}

// checkProviders 是校验第 5, 6, 9 条: base_url 形如 http(s)://, 头名不得是 hop-by-hop
// 头, error 里状态码落在 100 到 599 且 codes 与 keywords 不同时为空。
func (c *Config) checkProviders() []string {
	var errs []string
	for _, name := range sortedKeysOf(c.Providers) {
		p := c.Providers[name]
		if p == nil {
			errs = append(errs, fmt.Sprintf("providers.%s: 值为空", name))
			continue
		}
		p.Name = strings.TrimSpace(p.Name)
		if !strings.HasPrefix(p.BaseURL, "http://") && !strings.HasPrefix(p.BaseURL, "https://") {
			errs = append(errs, fmt.Sprintf("providers.%s: base_url %q 必须以 http:// 或 https:// 开头", name, p.BaseURL))
		}
		for _, h := range sortedKeysOf(p.Headers) {
			if isHopHeader(h) {
				errs = append(errs, fmt.Sprintf("providers.%s: headers 里的 %q 是 hop-by-hop 头", name, h))
			}
		}
		for i := range p.Error {
			cls := &p.Error[i]
			cls.Name = strings.TrimSpace(cls.Name)
			if len(cls.Codes) == 0 && len(cls.Keywords) == 0 {
				errs = append(errs, fmt.Sprintf("providers.%s: error[%d] 的 codes 与 keywords 不能同时为空", name, i))
			}
			for _, code := range cls.Codes {
				if code < 100 || code > 599 {
					errs = append(errs, fmt.Sprintf("providers.%s: error[%d] 的状态码 %d 不在 100 到 599", name, i, code))
				}
			}
		}
	}
	return errs
}

// checkApiKeys 是校验第 7, 8, 11 条: env 非空且环境变量已设置 (离线编辑放行),
// rpm_limit 大于 0, concurrency 不小于 1, 同一 env 不得被多把 key 引用。
func (c *Config) checkApiKeys(lenient bool) []string {
	var errs []string
	envOwner := map[string]string{}
	for _, name := range sortedKeysOf(c.ApiKeys) {
		k := c.ApiKeys[name]
		if k == nil {
			errs = append(errs, fmt.Sprintf("api_keys.%s: 值为空", name))
			continue
		}
		k.Name, k.Env = strings.TrimSpace(k.Name), strings.TrimSpace(k.Env)
		if k.Env == "" {
			errs = append(errs, fmt.Sprintf("api_keys.%s: env 不能为空", name))
		} else {
			if prev, dup := envOwner[k.Env]; dup {
				errs = append(errs, fmt.Sprintf("api_keys.%s: env %s 已被 api_keys.%s 使用", name, k.Env, prev))
			} else {
				envOwner[k.Env] = name
			}
			if v, ok := os.LookupEnv(k.Env); ok && v != "" {
				// 变量在环境里就够了, 真 key 只在发请求时读
			} else if !lenient {
				errs = append(errs, fmt.Sprintf("api_keys.%s: 环境变量 %s 未设置", name, k.Env))
			}
		}
		if k.RpmLimit != nil && *k.RpmLimit <= 0 {
			errs = append(errs, fmt.Sprintf("api_keys.%s: rpm_limit 必须大于 0 (省略表示不限)", name))
		}
		if k.Concurrency != nil && *k.Concurrency < 1 {
			errs = append(errs, fmt.Sprintf("api_keys.%s: concurrency 不得小于 1 (省略表示用 1 起步)", name))
		}
	}
	return errs
}

// checkModels 是校验第 10 条: models 的 name (上游真实模型名) 必须非空。
func (c *Config) checkModels() []string {
	var errs []string
	for _, name := range sortedKeysOf(c.Models) {
		m := c.Models[name]
		if m == nil {
			errs = append(errs, fmt.Sprintf("models.%s: 值为空", name))
			continue
		}
		m.Name = strings.TrimSpace(m.Name)
		if m.Name == "" {
			errs = append(errs, fmt.Sprintf("models.%s: name 不能为空", name))
		}
	}
	return errs
}

// checkParams 是校验第 17 条: 顶层时间参数与 retry_backoff_sec 的元素不得为负。
func (c *Config) checkParams() []string {
	var errs []string
	seen := map[string]float64{}
	add := func(name string, v float64) { seen[name] = v }
	add("connect_sec", c.ConnectSec)
	add("response_header_sec", c.ResponseHeaderSec)
	add("stream_idle_sec", c.StreamIdleSec)
	add("interval_sec", c.IntervalSec)
	add("sem_wait_sec", c.SemWaitSec)
	add("queue_wait_sec", c.QueueWaitSec)
	add("concurrency_lock_sec", c.ConcurrencyLockSec)
	add("quota_lock_sec", c.QuotaLockSec)
	add("breaker_lock_sec", c.BreakerLockSec)
	add("rate_lock_sec", c.RateLockSec)
	add("perf_window_sec", c.PerfWindowSec)
	add("lowperf_lock_sec", c.LowPerfLockSec)
	add("sticky_ttl_sec", c.StickyTtlSec)
	for _, name := range sortedKeysOf(seen) {
		if seen[name] < 0 {
			errs = append(errs, fmt.Sprintf("%s: 不能为负 (得到 %g)", name, seen[name]))
		}
	}
	// 流式打断超时用指针区分「未写」(缺省 60 秒) 与「显式 0」(关闭), 只拦负数;
	// 高延迟阈值不走这里 —— 它未写或任何非正值都表示关闭, 不报错。
	if c.AbortTimeoutSec != nil && *c.AbortTimeoutSec < 0 {
		errs = append(errs, fmt.Sprintf("abort_timeout_sec: 不能为负 (得到 %g)", *c.AbortTimeoutSec))
	}
	for i, v := range c.RetryBackoffSec {
		if v < 0 {
			errs = append(errs, fmt.Sprintf("retry_backoff_sec[%d]: 不能为负 (得到 %g)", i, v))
		}
	}
	return errs
}

// buildChains 是校验第 2, 3, 18, 19 条: 组装 groups 的候选链 (每个 U 必须存在,
// 同组不得重复), 给没进任何组的 U 自动补一个只含它的组, 自动补出的组名与显式组
// 或彼此撞名都算报错。
func (c *Config) buildChains() []string {
	var errs []string
	chains := make(map[string][]string, len(c.Groups)+len(c.Upstreams))
	used := make(map[string]bool, len(c.Upstreams))
	for _, gname := range sortedKeysOf(c.Groups) {
		members := c.Groups[gname]
		if gname == "" {
			errs = append(errs, "groups: 组名不能为空")
			continue
		}
		if len(members) == 0 {
			errs = append(errs, fmt.Sprintf("groups.%s: 候选链不能为空", gname))
			continue
		}
		seen := make(map[string]bool, len(members))
		chain := make([]string, 0, len(members))
		for _, member := range members {
			u := strings.TrimSpace(member)
			if u == "" {
				errs = append(errs, fmt.Sprintf("groups.%s: 成员名不能为空", gname))
				continue
			}
			if _, ok := c.Upstreams[u]; !ok {
				errs = append(errs, fmt.Sprintf("groups.%s: 成员 %q 不是 upstreams 的键", gname, u))
				continue
			}
			if seen[u] {
				errs = append(errs, fmt.Sprintf("groups.%s: 成员 %q 重复", gname, u))
				continue
			}
			seen[u] = true
			used[u] = true
			chain = append(chain, u)
		}
		chains[gname] = chain
	}
	// 自动补组: 没进任何显式组的 U 单独成组, 组名 = 三段的显示名用 - 连接 (§3.6 第 3 条)。
	autos := make([]string, 0, len(c.Upstreams))
	for _, u := range sortedKeysOf(c.Upstreams) {
		if used[u] {
			continue
		}
		name := c.autoGroupName(u)
		if name == "" {
			continue // U 本身无效, 上面已经报过错
		}
		if _, dup := c.Groups[name]; dup {
			errs = append(errs, fmt.Sprintf("groups.%s: 自动补出的组名与显式组撞名 (upstreams.%s 没进任何组)", name, u))
			continue
		}
		if _, dup := chains[name]; dup {
			errs = append(errs, fmt.Sprintf("groups.%s: 自动补出的组名与另一个自动组撞名 (upstreams.%s)", name, u))
			continue
		}
		chains[name] = []string{u}
		autos = append(autos, name)
	}
	c.Chains, c.AutoGroups = chains, autos
	return errs
}

// countKeys 数每个 provider 被多少把 api_key 引用 (只数 upstreams 表里真用到的组合):
// 界面据此决定调度单元名要不要带 (key) —— 只有一把 key 的 provider 只写供应商名。
func (c *Config) countKeys() map[string]int {
	seen := make(map[[2]string]bool, len(c.Upstreams))
	out := map[string]int{}
	for _, u := range c.Upstreams {
		if u == nil {
			continue
		}
		pair := [2]string{u.Provider, u.Key}
		if seen[pair] {
			continue
		}
		seen[pair] = true
		out[u.Provider]++
	}
	return out
}

// autoGroupName 拼自动补组名: provider 显示名 - key 显示名 - model 显示名。
func (c *Config) autoGroupName(u string) string {
	up := c.Upstreams[u]
	if up == nil {
		return ""
	}
	p, k, m := c.Providers[up.Provider], c.ApiKeys[up.Key], c.Models[up.Model]
	if p == nil || k == nil || m == nil {
		return ""
	}
	return c.providerName(up.Provider) + "-" + c.keyName(up.Key) + "-" + c.modelName(up.Model)
}

// collectWarnings 是校验第 20, 21 条 (只告警): providers / api_keys 的 name 重复;
// locks 里有组名没被任何 *_lock_group 引用。models 不在此列 —— 同一个真实模型名由多家
// provider 提供是常态, 生成器会把它写到 <provider>-<模型名> 的表键上, 不必再告警。
func (c *Config) collectWarnings() {
	c.Warnings = nil
	nameSeen := map[string]string{} // 显示名 -> 第一次出现的表键
	for _, t := range []struct {
		table string
		names map[string]string
	}{
		{"providers", c.providerNames()},
		{"api_keys", c.keyNames()},
	} {
		nameSeen = map[string]string{}
		for _, key := range sortedKeysOf(t.names) {
			disp := t.names[key]
			if prev, dup := nameSeen[disp]; dup {
				c.Warnings = append(c.Warnings, fmt.Sprintf("%s: %s 与 %s 的 name 都是 %q (显示会重名)",
					t.table, prev, key, disp))
			} else {
				nameSeen[disp] = key
			}
		}
	}
	referenced := map[string]bool{}
	for _, kind := range lockKinds {
		if name, explicit := c.lockGroupName(kind); explicit && name != "" {
			referenced[name] = true
		}
	}
	for _, name := range sortedKeysOf(c.Locks) {
		if !referenced[name] {
			c.Warnings = append(c.Warnings, fmt.Sprintf("locks.%s: 组名没有被任何 *_lock_group 引用", name))
		}
	}
}

// ---------- locks ----------

// lockGroupName 返回某把锁实际用的组名, 第二个返回值表示顶层字段是否显式写过。
// 未写 = 用锁种同名; 显式空串 = 不放大 (返回空串)。
func (c *Config) lockGroupName(kind string) (string, bool) {
	var p *string
	switch kind {
	case lockQuota:
		p = c.QuotaLockGroup
	case lockRate:
		p = c.RateLockGroup
	case lockConcurrency:
		p = c.ConcurrencyLockGroup
	case lockBreaker:
		p = c.BreakerLockGroup
	case lockBackoff:
		p = c.BackoffLockGroup
	case lockLowPerf:
		p = c.LowPerfLockGroup
	}
	if p == nil {
		return kind, false
	}
	return strings.TrimSpace(*p), true
}

// lockGroupsOf 返回某种锁放大后的锁组; 空 = 该锁全部按默认粒度 (单条 U) 加锁。
func (c *Config) lockGroupsOf(kind string) []LockGroup {
	name, explicit := c.lockGroupName(kind)
	if explicit && name == "" {
		return nil
	}
	return c.lockGroups[name]
}

// expandLocks 是校验第 14, 15, 16 条: 逐个组名展开成员, 检查组非空、成员不重复、
// 模式三段写全且引用存在、展开后零匹配、同一组名里一个 U 不得落进两个组;
// 最后检查六个 *_lock_group 写了值就必须在 locks 里存在。
func (c *Config) expandLocks() []string {
	var errs []string
	c.lockGroups = make(map[string][]LockGroup, len(c.Locks))
	for _, name := range sortedKeysOf(c.Locks) {
		if name == "" {
			errs = append(errs, "locks: 组名不能为空")
			continue
		}
		groups := c.Locks[name]
		expanded := make([]LockGroup, 0, len(groups))
		owner := map[string]int{} // U 键 -> 落在第几个组
		for gi, members := range groups {
			if len(members) == 0 {
				errs = append(errs, fmt.Sprintf("locks.%s[%d]: 组不能为空数组", name, gi))
				continue
			}
			seen := make(map[string]bool, len(members))
			matched := make(map[string]bool, len(members))
			for _, member := range members {
				m := strings.TrimSpace(member)
				if m == "" {
					errs = append(errs, fmt.Sprintf("locks.%s[%d]: 成员不能为空", name, gi))
					continue
				}
				if seen[m] {
					errs = append(errs, fmt.Sprintf("locks.%s[%d]: 成员 %q 重复", name, gi, m))
					continue
				}
				seen[m] = true
				ups, err := c.matchLockMember(m)
				if err != nil {
					errs = append(errs, fmt.Sprintf("locks.%s[%d]: %v", name, gi, err))
					continue
				}
				for _, u := range ups {
					matched[u] = true
				}
			}
			ups := sortedKeysOf(matched)
			if len(ups) == 0 {
				errs = append(errs, fmt.Sprintf("locks.%s[%d]: 展开后一个 upstreams 都没匹配上", name, gi))
				continue
			}
			for _, u := range ups {
				if prev, dup := owner[u]; dup {
					errs = append(errs, fmt.Sprintf("locks.%s: upstreams.%s 同时落进第 %d 与第 %d 组 (同一组名下一个 U 只能进一个组)",
						name, u, prev, gi))
					continue
				}
				owner[u] = gi
			}
			expanded = append(expanded, LockGroup{Name: name, Members: ups, Patterns: groups[gi]})
		}
		c.lockGroups[name] = expanded
	}
	for _, kind := range lockKinds {
		name, explicit := c.lockGroupName(kind)
		if !explicit || name == "" {
			continue
		}
		if _, ok := c.Locks[name]; !ok {
			errs = append(errs, fmt.Sprintf("%s_lock_group: locks 里没有组名 %q", kind, name))
		}
	}
	return errs
}

// matchLockMember 把 locks 里的一个成员展开成 U 键列表: 成员要么是具体的 upstreams
// 键, 要么是 provider(key)/model 三段模式 (每段可写 * 表示整段通配)。
func (c *Config) matchLockMember(m string) ([]string, error) {
	if !strings.Contains(m, "(") && !strings.Contains(m, "/") {
		if _, ok := c.Upstreams[m]; !ok {
			return nil, fmt.Errorf("成员 %q 不是 upstreams 的键", m)
		}
		return []string{m}, nil
	}
	pat, err := parseUpstreamPattern(m)
	if err != nil {
		return nil, err
	}
	if err := c.checkPatternRefs(pat); err != nil {
		return nil, err
	}
	var out []string
	for u, up := range c.Upstreams {
		if up != nil && pat.match(up) {
			out = append(out, u)
		}
	}
	sort.Strings(out)
	return out, nil
}

// upstreamPattern 是 provider(key)/model 三段模式。
type upstreamPattern struct {
	Provider string
	Key      string
	Model    string
}

// parseUpstreamPattern 解析三段模式: 三段必须写全, * 只能整段通配 (不支持 m*)。
func parseUpstreamPattern(s string) (upstreamPattern, error) {
	open := strings.Index(s, "(")
	if open < 0 {
		return upstreamPattern{}, fmt.Errorf("模式 %q 缺少括号段 (写成 provider(key)/model)", s)
	}
	closeRel := strings.Index(s[open:], ")")
	if closeRel < 0 {
		return upstreamPattern{}, fmt.Errorf("模式 %q 的括号没有闭合", s)
	}
	closeAt := open + closeRel
	rest := s[closeAt+1:]
	if !strings.HasPrefix(rest, "/") {
		return upstreamPattern{}, fmt.Errorf("模式 %q 缺少 /model 段", s)
	}
	pat := upstreamPattern{Provider: s[:open], Key: s[open+1 : closeAt], Model: rest[1:]}
	if pat.Provider == "" || pat.Key == "" || pat.Model == "" {
		return upstreamPattern{}, fmt.Errorf("模式 %q 的三段必须写全", s)
	}
	if strings.Contains(pat.Model, "/") {
		return upstreamPattern{}, fmt.Errorf("模式 %q 的 model 段多余 /", s)
	}
	for _, seg := range []string{pat.Provider, pat.Key, pat.Model} {
		if seg != "*" && strings.Contains(seg, "*") {
			return upstreamPattern{}, fmt.Errorf("模式 %q 里的 * 只能整段通配", s)
		}
	}
	return pat, nil
}

// match 判定一条 U 是否命中模式。
func (p upstreamPattern) match(up *Upstream) bool {
	return segMatch(p.Provider, up.Provider) && segMatch(p.Key, up.Key) && segMatch(p.Model, up.Model)
}

func segMatch(pat, v string) bool {
	return pat == "*" || pat == v
}

// checkPatternRefs 校验模式里写死的段都引用存在: provider / key / model 的键必须在
// 对应表里; 三段都写死时, 这个 (provider, key, model) 组合也必须真有一条 U。
func (c *Config) checkPatternRefs(pat upstreamPattern) error {
	if pat.Provider != "*" {
		if _, ok := c.Providers[pat.Provider]; !ok {
			return fmt.Errorf("provider %q 未定义", pat.Provider)
		}
	}
	if pat.Key != "*" {
		if _, ok := c.ApiKeys[pat.Key]; !ok {
			return fmt.Errorf("key %q 未定义", pat.Key)
		}
	}
	if pat.Model != "*" {
		if _, ok := c.Models[pat.Model]; !ok {
			return fmt.Errorf("model %q 未定义", pat.Model)
		}
	}
	if pat.Provider == "*" || pat.Key == "*" || pat.Model == "*" {
		return nil
	}
	for _, up := range c.Upstreams {
		if up != nil && pat.match(up) {
			return nil
		}
	}
	return fmt.Errorf("(provider, key, model) 组合 %q 没有对应的 upstreams 记录", pat.Provider+"("+pat.Key+")/"+pat.Model)
}

// ---------- 低性能豁免 ----------

// exempt 是解析后的豁免条目: 层级前缀 + 取值; 带 group 前缀时还可以再跟一段
// provider(key)/model 全链路模式。
type exempt struct {
	Raw   string
	Kind  string           // provider / key / model / upstream / group
	Value string           // 单层前缀的取值, 或 group 前缀的组名
	Pat   *upstreamPattern // 只有 group:<组名>:<模式> 这种全链路写法才有
}

// parseExempts 是校验第 13 条: 前缀合法、单层引用存在、三段模式合法且引用存在、
// 全链路写法的组名存在、展开后零匹配。
func (c *Config) parseExempts() []string {
	var errs []string
	c.exempts = nil
	for _, raw := range c.LowPerfExempt {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		kind, rest, ok := strings.Cut(s, ":")
		if !ok {
			errs = append(errs, fmt.Sprintf("lowperf_exempt: %q 缺少层级前缀 (provider/key/model/upstream/group)", s))
			continue
		}
		kind = strings.TrimSpace(kind)
		rest = strings.TrimSpace(rest)
		ex := exempt{Raw: s, Kind: kind, Value: rest}
		switch kind {
		case "provider", "key", "model", "upstream":
			if rest == "" {
				errs = append(errs, fmt.Sprintf("lowperf_exempt: %q 的取值为空", s))
				continue
			}
			if strings.Contains(rest, "*") {
				errs = append(errs, fmt.Sprintf("lowperf_exempt: %q 的单层前缀不支持通配 (通配只写在全链路写法里)", s))
				continue
			}
			if n := c.exemptSingleCount(kind, rest); n == 0 {
				errs = append(errs, fmt.Sprintf("lowperf_exempt: %q 引用不存在或展开后零匹配", s))
				continue
			}
		case "group":
			gname, patText, full := strings.Cut(rest, ":")
			gname = strings.TrimSpace(gname)
			if _, ok := c.Chains[gname]; !ok {
				errs = append(errs, fmt.Sprintf("lowperf_exempt: %q 里的组名 %q 未定义", s, gname))
				continue
			}
			if !full {
				ex.Value = gname
				c.exempts = append(c.exempts, ex)
				continue
			}
			pat, err := parseUpstreamPattern(strings.TrimSpace(patText))
			if err != nil {
				errs = append(errs, fmt.Sprintf("lowperf_exempt: %q: %v", s, err))
				continue
			}
			if err := c.checkPatternRefs(pat); err != nil {
				errs = append(errs, fmt.Sprintf("lowperf_exempt: %q: %v", s, err))
				continue
			}
			ex.Value = gname
			ex.Pat = &pat
			if !c.exemptChainHit(gname, pat) {
				errs = append(errs, fmt.Sprintf("lowperf_exempt: %q 在组 %q 的候选链里展开后零匹配", s, gname))
				continue
			}
		default:
			errs = append(errs, fmt.Sprintf("lowperf_exempt: %q 的层级前缀 %q 不合法 (只认 provider/key/model/upstream/group)", s, kind))
			continue
		}
		c.exempts = append(c.exempts, ex)
	}
	return errs
}

// exemptSingleCount 数单层豁免条目能匹配上多少条 U。
func (c *Config) exemptSingleCount(kind, value string) int {
	n := 0
	for u, up := range c.Upstreams {
		if up != nil && exemptSingleHit(kind, value, u, up) {
			n++
		}
	}
	return n
}

// exemptSingleHit 判定单层豁免条目是否命中某条 U (upstream 前缀直接比 U 键)。
func exemptSingleHit(kind, value, u string, up *Upstream) bool {
	switch kind {
	case "provider":
		return up.Provider == value
	case "key":
		return up.Key == value
	case "model":
		return up.Model == value
	case "upstream":
		return u == value
	}
	return false
}

// exemptChainHit 数 group:<组名>:<模式> 在组候选链里能匹配上多少条 U。
func (c *Config) exemptChainHit(gname string, pat upstreamPattern) bool {
	for _, u := range c.Chains[gname] {
		if up := c.Upstreams[u]; up != nil && pat.match(up) {
			return true
		}
	}
	return false
}

// lowPerfExempt 判定某条 U 触发的低性能锁是否被豁免 (§4.8): 命中任一豁免条目即豁免。
func (c *Config) lowPerfExempt(u string) bool {
	up := c.Upstreams[u]
	if up == nil {
		return false
	}
	for _, ex := range c.exempts {
		switch ex.Kind {
		case "provider", "key", "model", "upstream":
			if exemptSingleHit(ex.Kind, ex.Value, u, up) {
				return true
			}
		case "group":
			for _, member := range c.Chains[ex.Value] {
				if member != u {
					continue
				}
				if ex.Pat == nil || ex.Pat.match(up) {
					return true
				}
			}
		}
	}
	return false
}

// ---------- 顶层参数 ----------

// timeouts 把扁平秒字段装成内部 Timeouts (毫秒)。
func (c *Config) timeouts() Timeouts {
	return Timeouts{
		ConnectMs:        secToMs(c.ConnectSec),
		ResponseHeaderMs: secToMs(c.ResponseHeaderSec),
		StreamIdleMs:     secToMs(c.StreamIdleSec),
	}
}

// gate 把扁平门控字段装成内部 GateCfg (毫秒)。缺省值已由 applyDefaults 补齐,
// 这里只做单位换算与两个「未写 vs 显式 0」字段的解析。
func (c *Config) gate() GateCfg {
	return GateCfg{
		IntervalMs: secToMs(c.IntervalSec), SemWaitMs: secToMs(c.SemWaitSec), QueueWaitMs: secToMs(c.QueueWaitSec),
		ConcurrencyLockMs: secToMs(c.ConcurrencyLockSec), QuotaLockMs: secToMs(c.QuotaLockSec),
		BreakerLockMs: secToMs(c.BreakerLockSec),
		PerfWindowMs:  secToMs(c.PerfWindowSec), LowPerfPeakMax: c.LowPerfPeakMax, LowPerfAvgMax: c.LowPerfAvgMax,
		LowPerfRelMax:    c.LowPerfRelMax,
		LowPerfLockMs:    secToMs(c.LowPerfLockSec),
		LowPerfTtfbMaxMs: secToMs(nonNegativeSec(c.LowPerfTtfbMaxSec)),
		AbortTimeoutMs:   secToMs(c.abortTimeoutSec()),
		RetryBackoffMs:   secListToMs(c.RetryBackoffSec),
		StickyTTLMs:      secToMs(c.StickyTtlSec),
	}
}

// rateLock 是频率锁时长; 上游响应里解析出重置时间时优先用解析值。
func (c *Config) rateLock() time.Duration {
	return time.Duration(secToMs(c.RateLockSec)) * time.Millisecond
}

// nonNegativeSec 把「未写或不合法的非正值」折成 0: 对高延迟阈值来说 0 就是关闭,
// 所以负值不必报错, 直接当关闭处理。
func nonNegativeSec(v float64) float64 {
	if v < 0 {
		return 0
	}
	return v
}

// abortTimeoutSec 是流式打断超时的实际值: 未写取缺省 60 秒, 显式 0 = 关闭打断。
func (c *Config) abortTimeoutSec() float64 {
	if c.AbortTimeoutSec == nil {
		return defaultAbortTimeoutSec
	}
	return *c.AbortTimeoutSec
}

// probeEnabled 是锁恢复探测开关: 未写即开。
func (c *Config) probeEnabled() bool {
	return c.ProbeEnabled == nil || *c.ProbeEnabled
}

// ---------- 显示名与引用 ----------

// providerName / keyName / modelName 是显示名: 有 name 用 name, 否则用表键 (§6)。
func (c *Config) providerName(key string) string {
	if p := c.Providers[key]; p != nil && p.Name != "" {
		return p.Name
	}
	return key
}

func (c *Config) keyName(key string) string {
	if k := c.ApiKeys[key]; k != nil && k.Name != "" {
		return k.Name
	}
	return key
}

func (c *Config) modelName(key string) string {
	if m := c.Models[key]; m != nil && m.Name != "" {
		return m.Name
	}
	return key
}

// schedDisplay 是调度单元 (provider, key) 的完整显示名: provider-1(key-1)。第 1 页供应商表
// 用它 —— 那张表一行就是一个调度单元, 省略 key 会让两行同名。其余界面用 schedLabel。
func (c *Config) schedDisplay(provider, key string) string {
	return c.providerName(provider) + "(" + c.keyName(key) + ")"
}

// schedLabel 是调度单元在界面文案里的写法: 该 provider 有多把 api_key 时写
// provider-1(key-1), 只有一把就只写 provider-1 (省略没有区分作用的 key)。
func (c *Config) schedLabel(provider, key string) string {
	return schedLabelText(c.providerName(provider), c.keyName(key), c.multiKey(provider))
}

// multiKey 报告该 provider 在 upstreams 表里被多把 api_key 引用过。
func (c *Config) multiKey(provider string) bool {
	return c.KeyCount[provider] > 1
}

// upstreamDisplay 是候选行的完整显示名: provider-1(key-1)/model-name-1。
func (c *Config) upstreamDisplay(u string) string {
	up := c.Upstreams[u]
	if up == nil {
		return u
	}
	return c.schedDisplay(up.Provider, up.Key) + "/" + c.modelName(up.Model)
}

// patternDisplay 把三段模式翻成显示名 (界面用); * 段原样保留。
func (c *Config) patternDisplay(pat upstreamPattern) string {
	p, k, m := pat.Provider, pat.Key, pat.Model
	if p != "*" {
		p = c.providerName(p)
	}
	if k != "*" {
		k = c.keyName(k)
	}
	if m != "*" {
		m = c.modelName(m)
	}
	return p + "(" + k + ")/" + m
}

// ---------- -check 概要 ----------

// checkSummary 是 -check 输出的口径: 五张表条数、每个逻辑名的候选链长度、自动补出
// 的组名清单、告警。
type checkSummary struct {
	Providers  int
	ApiKeys    int
	Models     int
	Upstreams  int
	Groups     int
	ChainLens  map[string]int
	AutoGroups []string
	Warnings   []string
}

// summary 汇总 -check 要打印的内容 (链长按逻辑名字典序)。
func (c *Config) summary() checkSummary {
	s := checkSummary{
		Providers: len(c.Providers), ApiKeys: len(c.ApiKeys), Models: len(c.Models),
		Upstreams: len(c.Upstreams), Groups: len(c.Chains),
		ChainLens:  make(map[string]int, len(c.Chains)),
		AutoGroups: append([]string(nil), c.AutoGroups...),
		Warnings:   append([]string(nil), c.Warnings...),
	}
	for name, chain := range c.Chains {
		s.ChainLens[name] = len(chain)
	}
	sort.Strings(s.AutoGroups)
	return s
}

// String 是 -check 的一行概要 (自动补组只报条数, 明细由调用方另起一行)。
func (s checkSummary) String() string {
	return fmt.Sprintf("providers=%d api_keys=%d models=%d upstreams=%d groups=%d auto_groups=%d",
		s.Providers, s.ApiKeys, s.Models, s.Upstreams, s.Groups, len(s.AutoGroups))
}

// sortedKeysOf 返回 map 的键并按字典序排列 —— 配置校验与输出都要稳定顺序。
func sortedKeysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// providerNames / keyNames / modelNames 把三张表翻成「表键 -> 显示名」, 告警用。
func (c *Config) providerNames() map[string]string {
	out := make(map[string]string, len(c.Providers))
	for k := range c.Providers {
		out[k] = c.providerName(k)
	}
	return out
}

func (c *Config) keyNames() map[string]string {
	out := make(map[string]string, len(c.ApiKeys))
	for k := range c.ApiKeys {
		out[k] = c.keyName(k)
	}
	return out
}

func (c *Config) modelNames() map[string]string {
	out := make(map[string]string, len(c.Models))
	for k := range c.Models {
		out[k] = c.modelName(k)
	}
	return out
}
