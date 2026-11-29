// migrate.go: 旧配置与旧请求日志向 v1 格式的一次性迁移 (-migrate-config / -migrate-log)。
//
// 旧结构体只在这条路径上用, 常驻加载路径不引用 (设计 §9.2): 迁移完就把旧形状留在这里,
// 以后可以整体删除。映射规则见设计 §9.3 / §9.4, 代码里按条目编号注释。

package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ---------- 旧配置结构 (迁移专用) ----------

// oldErrRule 是旧的一条分类规则: 状态码列表 + body 关键词列表。
type oldErrRule struct {
	Status   []int    `json:"status,omitempty"`
	Contains []string `json:"contains,omitempty"`
}

// oldErrRules 是旧的报错规则两档: 额度与并发。
type oldErrRules struct {
	Quota       []oldErrRule `json:"quota,omitempty"`
	Concurrency []oldErrRule `json:"concurrency,omitempty"`
}

// oldModel 是旧配置里上游声明的一个真实模型 (含额度组 / 逻辑名 / 权重)。
type oldModel struct {
	ID               string             `json:"id"`
	Billing          string             `json:"billing,omitempty"`
	Alias            string             `json:"alias,omitempty"`
	Priority         int                `json:"priority,omitempty"`
	Reasoning        bool               `json:"reasoning,omitempty"`
	ThinkingLevelMap map[string]*string `json:"thinking_level_map,omitempty"`
	ContextWindow    int                `json:"context_window,omitempty"`
	MaxTokens        int                `json:"max_tokens,omitempty"`
	LegacyAlias      string             `json:"group,omitempty"`
	LegacyBilling    string             `json:"billing_group,omitempty"`
}

// oldUpstream 是旧配置的一条上游 (自带 models 列表与认证头)。
type oldUpstream struct {
	ID           string            `json:"id"`
	BaseURL      string            `json:"base_url"`
	AuthHeader   string            `json:"auth_header"`
	Key          string            `json:"key"`
	KeyEnv       string            `json:"key_env,omitempty"`
	KeyPrefix    *string           `json:"key_prefix,omitempty"`
	Headers      map[string]string `json:"headers"`
	IncludeUsage *bool             `json:"include_usage,omitempty"`
	Priority     int               `json:"priority,omitempty"`
	Models       []oldModel        `json:"models,omitempty"`
	Errors       *oldErrRules      `json:"errors,omitempty"`
}

// oldConfig 是旧格式配置: 顶层扁平参数 + upstreams 列表 + groups (别名的别名)。
type oldConfig struct {
	Listen  string `json:"listen"`
	LogPath string `json:"log_path"`

	ConnectSec        float64 `json:"connect_sec"`
	ResponseHeaderSec float64 `json:"response_header_sec"`
	StreamIdleSec     float64 `json:"stream_idle_sec"`

	IntervalSec        float64   `json:"interval_sec"`
	SemWaitSec         float64   `json:"sem_wait_sec"`
	QueueWaitSec       float64   `json:"queue_wait_sec"`
	ConcurrencyLockSec float64   `json:"concurrency_lock_sec"`
	QuotaLockSec       float64   `json:"quota_lock_sec"`
	BreakerLockSec     float64   `json:"breaker_lock_sec"`
	PerfWindowSec      float64   `json:"perf_window_sec"`
	LowPerfPeakMax     int       `json:"lowperf_peak_max"`
	LowPerfAvgMax      int       `json:"lowperf_avg_max"`
	LowPerfRelMax      float64   `json:"lowperf_rel_max"`
	LowPerfTtfbMaxSec  float64   `json:"lowperf_ttfb_max_sec"`
	LowPerfLockSec     float64   `json:"lowperf_lock_sec"`
	LowPerfExempt      []string  `json:"lowperf_exempt,omitempty"`
	AbortTimeoutSec    *float64  `json:"abort_timeout_sec,omitempty"`
	RetryBackoffSec    []float64 `json:"retry_backoff_sec"`
	StickyTtlSec       float64   `json:"sticky_ttl_sec"`
	ProbeEnabled       *bool     `json:"probe_enabled,omitempty"`

	Upstreams []oldUpstream       `json:"upstreams"`
	Groups    map[string][]string `json:"groups"`
}

// ---------- 迁移 ----------

// migrateReport 是迁移报告: 各处条数与丢弃项清单 (打印与测试共用)。
type migrateReport struct {
	Providers, Keys, Models, Upstreams, Groups int
	Dropped                                    []string
	// logOld 到 logNew 是日志身份字段的映射 (旧上游 id + 真实模型 id -> 新 U 键),
	// 迁移日志时用; 只含迁移后仍然存在的候选。
	logNew map[[2]string]string
}

// report 把统计与丢弃项拼成可打印的行。
func (r *migrateReport) report() []string {
	out := []string{fmt.Sprintf("providers=%d api_keys=%d models=%d upstreams=%d groups=%d",
		r.Providers, r.Keys, r.Models, r.Upstreams, r.Groups)}
	for _, d := range r.Dropped {
		out = append(out, "丢弃: "+d)
	}
	return out
}

// migrateConfig 按设计 §9.3 的十条规则把旧配置转成 v1 配置。
// 明文 key 不迁移: 旧上游没有 key_env 时报错, 让用户先补环境变量名。
// oldModelKeys 是迁移后 models / upstreams 的表键 (两张表同名, 与生成器同一口径):
// 同一个真实模型名只被一家 provider 提供时, 表键就是模型名; 被多家共用时写成
// <provider>-<模型名> (§3.4)。
func oldModelKeys(old *oldConfig) map[[2]string]string {
	providersOf := map[string]map[string]bool{}
	for _, u := range old.Upstreams {
		id := strings.TrimSpace(u.ID)
		set := providersOf[id]
		if set == nil {
			set = map[string]bool{}
			providersOf[id] = set
		}
		for _, m := range u.Models {
			if mid := strings.TrimSpace(m.ID); mid != "" {
				set[mid] = true
			}
		}
	}
	count := map[string]int{}
	for _, set := range providersOf {
		for mid := range set {
			count[mid]++
		}
	}
	out := map[[2]string]string{}
	for id, set := range providersOf {
		for mid := range set {
			if count[mid] == 1 {
				out[[2]string{id, mid}] = mid
				continue
			}
			out[[2]string{id, mid}] = id + "-" + mid
		}
	}
	return out
}

func migrateConfig(old *oldConfig) (*Config, *migrateReport, error) {
	c := &Config{
		Listen: old.Listen, LogPath: old.LogPath,
		ConnectSec: old.ConnectSec, ResponseHeaderSec: old.ResponseHeaderSec,
		StreamIdleSec:      old.StreamIdleSec,
		IntervalSec:        old.IntervalSec,
		SemWaitSec:         old.SemWaitSec,
		QueueWaitSec:       old.QueueWaitSec,
		ConcurrencyLockSec: old.ConcurrencyLockSec,
		QuotaLockSec:       old.QuotaLockSec,
		BreakerLockSec:     old.BreakerLockSec,
		PerfWindowSec:      old.PerfWindowSec,
		LowPerfPeakMax:     old.LowPerfPeakMax,
		LowPerfAvgMax:      old.LowPerfAvgMax,
		LowPerfRelMax:      old.LowPerfRelMax,
		LowPerfTtfbMaxSec:  old.LowPerfTtfbMaxSec,
		LowPerfLockSec:     old.LowPerfLockSec,
		AbortTimeoutSec:    old.AbortTimeoutSec,
		RetryBackoffSec:    old.RetryBackoffSec,
		StickyTtlSec:       old.StickyTtlSec,
		ProbeEnabled:       old.ProbeEnabled,
		Providers:          map[string]*Provider{},
		ApiKeys:            map[string]*ApiKey{},
		Models:             map[string]*Model{},
		Upstreams:          map[string]*Upstream{},
		Groups:             map[string][]string{},
	}
	rep := &migrateReport{logNew: map[[2]string]string{}}
	// cand 是排序用的候选条目: 旧 priority 与配置顺序决定候选链。
	type cand struct {
		logical             string
		upKey               string
		modelPrio, provPrio int
		upOrder, modelOrder int
		modelID             string
	}
	var cands []cand
	billing := map[string][][]string{} // 每个上游 -> 额度组成员列表 (按 billing 名聚合)
	// 旧真实模型 id -> 新模型键 (低性能豁免名单按真实模型 id 声明, §9.3 第 9 条)。
	modelKeyOf := map[string][]string{}
	keys := oldModelKeys(old)
	for ui, u := range old.Upstreams {
		id := strings.TrimSpace(u.ID)
		if id == "" {
			return nil, nil, fmt.Errorf("upstreams[%d]: 没有 id", ui)
		}
		if strings.TrimSpace(u.BaseURL) == "" {
			return nil, nil, fmt.Errorf("upstream %s: 没有 base_url", id)
		}
		if strings.TrimSpace(u.KeyEnv) == "" {
			return nil, nil, fmt.Errorf("upstream %s: 没有 key_env (明文 key 不迁移, 请改成环境变量名)", id)
		}
		keyID := id + "-key"
		// §9.3 第 1 行: providers[id], name 取旧 id; 报错两档转成类名数组。
		c.Providers[id] = &Provider{Name: id, BaseURL: u.BaseURL, Error: oldErrClasses(u.Errors)}
		// §9.3 第 2 行: auth_header + key_prefix + headers 合并成头模板。
		c.Providers[id].Headers = oldHeaderTemplates(u)
		// include_usage 旧缺省 false (bool), 新缺省 true: 显式写出旧值保留语义。
		inc := u.IncludeUsage != nil && *u.IncludeUsage
		c.Providers[id].IncludeUsage = &inc
		// §9.3 第 3 行: api_keys[<旧 id>-key]。
		c.ApiKeys[keyID] = &ApiKey{Env: strings.TrimSpace(u.KeyEnv)}
		if u.Priority < 0 {
			rep.Dropped = append(rep.Dropped, "provider "+id+" 负优先级 (停用), 未生成候选")
		}
		byBilling := map[string][]string{}
		for mi, m := range u.Models {
			mid := strings.TrimSpace(m.ID)
			if mid == "" {
				return nil, nil, fmt.Errorf("upstream %s: models[%d] 没有 id", id, mi)
			}
			modelKey := keys[[2]string{id, mid}]
			// §9.3 第 4 行: models[<模型键>], 表键口径见 oldModelKeys; 展示参数原样复制。
			c.Models[modelKey] = &Model{
				Name: mid, Reasoning: m.Reasoning,
				ThinkingLevelMap: m.ThinkingLevelMap,
				ContextWindow:    m.ContextWindow, MaxTokens: m.MaxTokens,
			}
			modelKeyOf[mid] = append(modelKeyOf[mid], modelKey)
			if u.Priority < 0 {
				continue // 整家停用: 报告里已经有一条 provider 级记录
			}
			if m.Priority < 0 {
				rep.Dropped = append(rep.Dropped, "候选 "+modelKey+" (模型负优先级, 停用)")
				continue
			}
			// §9.3 第 5 行: upstreams[<旧 id>-<模型 id>]。
			c.Upstreams[modelKey] = &Upstream{Provider: id, Key: keyID, Model: modelKey}
			rep.logNew[[2]string{id, mid}] = modelKey
			logical := strings.TrimSpace(m.Alias)
			if logical == "" {
				logical = strings.TrimSpace(m.LegacyAlias)
			}
			if logical == "" {
				logical = mid
			}
			cands = append(cands, cand{
				logical: logical, upKey: modelKey,
				modelPrio: m.Priority, provPrio: u.Priority,
				upOrder: ui, modelOrder: mi, modelID: mid,
			})
			// §9.3 第 6 行: 同一上游内同名 billing 的 U 合成 locks.quota 的一个组。
			bill := strings.TrimSpace(m.Billing)
			if bill == "" {
				bill = strings.TrimSpace(m.LegacyBilling)
			}
			if bill != "" {
				byBilling[bill] = append(byBilling[bill], modelKey)
			}
		}
		if len(byBilling) > 0 {
			names := make([]string, 0, len(byBilling))
			for name := range byBilling {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				billing[name] = append(billing[name], byBilling[name])
			}
		}
	}
	// §9.3 第 7 行: 候选链顺序 = 模型 priority 降序 -> provider priority 降序 ->
	// 配置顺序 -> 模型 id (与旧 rebuildAliases 同一口径)。
	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if a.modelPrio != b.modelPrio {
			return a.modelPrio > b.modelPrio
		}
		if a.provPrio != b.provPrio {
			return a.provPrio > b.provPrio
		}
		if a.upOrder != b.upOrder {
			return a.upOrder < b.upOrder
		}
		if a.modelOrder != b.modelOrder {
			return a.modelOrder < b.modelOrder
		}
		return a.modelID < b.modelID
	})
	for _, it := range cands {
		c.Groups[it.logical] = append(c.Groups[it.logical], it.upKey)
	}
	// billing 组按名字并成 locks.quota 的成员组 (组名与 quota_lock_group 缺省值同名);
	// 显式写上 quota_lock_group, 让加载时的「组名没被引用」告警不再出现。
	if len(billing) > 0 {
		c.Locks = map[string][][]string{}
		names := make([]string, 0, len(billing))
		for name := range billing {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			c.Locks[lockQuota] = append(c.Locks[lockQuota], billing[name]...)
		}
		quotaGroup := lockQuota
		c.QuotaLockGroup = &quotaGroup
	}
	// §9.3 第 8 行: 旧 groups (别名的别名) 按成员顺序展开成 U 列表, 展开后去重。
	for _, gname := range sortedKeysOf(old.Groups) {
		if _, dup := c.Groups[gname]; dup {
			return nil, nil, fmt.Errorf("group %s: 与逻辑名重名", gname)
		}
		var chain []string
		seen := map[string]bool{}
		for _, member := range old.Groups[gname] {
			member = strings.TrimSpace(member)
			targets, ok := c.Groups[member]
			if !ok {
				rep.Dropped = append(rep.Dropped, "组 "+gname+" 的成员 "+member+" 没有对应逻辑名")
				continue
			}
			for _, u := range targets {
				if seen[u] {
					continue
				}
				seen[u] = true
				chain = append(chain, u)
			}
		}
		if len(chain) > 0 {
			c.Groups[gname] = chain
		}
	}
	// §9.3 第 9 行: 低性能豁免的真实模型 id 转成 model:<新模型键>。
	for _, id := range old.LowPerfExempt {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		keys := modelKeyOf[id]
		if len(keys) == 0 {
			rep.Dropped = append(rep.Dropped, "低性能豁免 "+id+" 没有对应模型")
			continue
		}
		for _, k := range keys {
			c.LowPerfExempt = append(c.LowPerfExempt, "model:"+k)
		}
	}
	// §9.3 第 10 行: 顶层默认参数已原样复制, rate_lock_sec 用缺省 (0)。
	rep.Providers, rep.Keys = len(c.Providers), len(c.ApiKeys)
	rep.Models, rep.Upstreams, rep.Groups = len(c.Models), len(c.Upstreams), len(c.Groups)
	return c, rep, nil
}

// oldErrClasses 把旧的两档规则转成 v1 的类名数组 (§9.3 第 1 行):
// 类名与锁种同名 (quota / concurrency) 即上对应锁, 状态码与关键词原样复制。
func oldErrClasses(r *oldErrRules) []ErrClass {
	if r == nil {
		return nil
	}
	var out []ErrClass
	for _, one := range []struct {
		name string
		list []oldErrRule
	}{{lockQuota, r.Quota}, {lockConcurrency, r.Concurrency}} {
		for _, rule := range one.list {
			out = append(out, ErrClass{Name: one.name, Codes: rule.Status, Keywords: rule.Contains})
		}
	}
	return out
}

// oldHeaderTemplates 合并旧的三处认证配置 (§9.3 第 2 行): auth_header 对应的头写成
// key_prefix + "${key}" (缺省前缀: Authorization 用 "Bearer ", 其余头放裸 key,
// 与旧 keyPrefix 一致); 旧 headers 原样并入并覆盖同名头 (旧实现里 headers 后写)。
func oldHeaderTemplates(u oldUpstream) map[string]string {
	out := map[string]string{}
	if h := strings.TrimSpace(u.AuthHeader); h != "" {
		prefix := ""
		if u.KeyPrefix != nil {
			prefix = *u.KeyPrefix
		} else if strings.EqualFold(h, "Authorization") {
			prefix = "Bearer "
		}
		out[h] = prefix + keyPlaceholder
	}
	for k, v := range u.Headers {
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ---------- 落盘 ----------

// writeMigratedConfig 把迁移结果写到 out: 先写 <out>.tmp, 用同一套校验过一遍, 通过才
// 改名。校验走离线模式 (lenient): 迁移不需要真 key 已导出, 结构合法即可。
func writeMigratedConfig(cfg *Config, out string) error {
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := out + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if _, err := loadConfigOpt(tmp, true); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("迁移结果未通过校验: %w", err)
	}
	return os.Rename(tmp, out)
}

// runMigrateConfig 是 -migrate-config 的实现: 读旧配置, 迁移, 打印报告, 写新配置;
// 同时给了 -migrate-log 就把该目录下的旧日志一起迁移。
func runMigrateConfig(oldPath, outPath, logDir string) error {
	if outPath == "" {
		return fmt.Errorf("-migrate-config 需要 -out 指定输出路径")
	}
	b, err := os.ReadFile(oldPath)
	if err != nil {
		return err
	}
	var old oldConfig
	if err := json.Unmarshal(b, &old); err != nil {
		return fmt.Errorf("旧配置解析失败: %w", err)
	}
	cfg, rep, err := migrateConfig(&old)
	if err != nil {
		return err
	}
	if err := writeMigratedConfig(cfg, outPath); err != nil {
		return err
	}
	for _, line := range rep.report() {
		fmt.Println(line)
	}
	fmt.Println("已写入 " + outPath)
	if logDir != "" {
		lines, files, missed, err := migrateLogs(logDir, rep.logNew)
		if err != nil {
			return err
		}
		fmt.Printf("日志: %d 个文件 %d 条, 未匹配 %d 条 (输出 *.v1)\n", files, lines, missed)
	}
	return nil
}

// ---------- 日志迁移 ----------

// migrateLogs 把目录下的 requests*.jsonl 逐笔改写身份字段 (§9.4): upstream 换成新 U 键,
// 补上 provider / key; 查不到映射的行原样保留并计数。输出到同名的 <原文件>.v1, 不覆盖原文件。
func migrateLogs(dir string, logNew map[[2]string]string) (lines, files, missed int, err error) {
	paths, err := filepath.Glob(filepath.Join(dir, "requests*.jsonl"))
	if err != nil {
		return 0, 0, 0, err
	}
	sort.Strings(paths)
	for _, path := range paths {
		if strings.HasSuffix(path, ".v1") {
			continue // 上次迁移的产物: 不重复处理
		}
		n, m, err := migrateLogFile(path, logNew)
		if err != nil {
			return lines, files, missed, err
		}
		lines, missed, files = lines+n, missed+m, files+1
	}
	return lines, files, missed, nil
}

// migrateLogFile 迁移一个日志文件: 逐行改写后写到 <path>.v1, 返回条数与未匹配条数。
func migrateLogFile(path string, logNew map[[2]string]string) (lines, missed int, err error) {
	in, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer in.Close()
	out, err := os.Create(path + ".v1")
	if err != nil {
		return 0, 0, err
	}
	defer out.Close()
	w := bufio.NewWriter(out)
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for sc.Scan() {
		raw := strings.TrimSpace(sc.Text())
		if raw == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(raw), &rec); err != nil {
			return lines, missed, fmt.Errorf("%s: 第 %d 行不是 JSON: %w", path, lines+1, err)
		}
		up, _ := rec["upstream"].(string)
		model, _ := rec["model"].(string)
		if u, ok := logNew[[2]string{up, model}]; ok {
			rec["upstream"], rec["provider"], rec["key"] = u, up, up+"-key"
		} else {
			missed++
		}
		b, err := json.Marshal(rec)
		if err != nil {
			return lines, missed, err
		}
		if _, err := w.Write(append(b, '\n')); err != nil {
			return lines, missed, err
		}
		lines++
	}
	if err := sc.Err(); err != nil {
		return lines, missed, err
	}
	return lines, missed, w.Flush()
}
