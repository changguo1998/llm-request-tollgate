// config_v1_test.go: 配置格式 v1 的加载 / 锁组展开 / 校验 / 显示名 / 顶层参数测试。

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// v1Base 是一份能通过校验的最小 v1 配置, 各条校验的反例在它的基础上改一处。
const v1Base = `{
  "providers": {"p1": {"base_url": "https://p1.example/v1", "headers": {"Authorization": "Bearer ${key}"}}},
  "api_keys": {"k1": {"env": "TOLLGATE_V1_KEY_1"}},
  "models": {"m1": {"name": "model-1"}},
  "upstreams": {"u1": {"provider": "p1", "key": "k1", "model": "m1"}},
  "groups": {"g1": ["u1"]}
}`

// writeV1 把配置内容写进临时文件并返回路径。
func writeV1(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cfg.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// loadV1Lenient 以离线编辑模式 (放行环境变量缺失) 加载配置。
func loadV1Lenient(t *testing.T, body string) (*Config, error) {
	t.Helper()
	return loadConfigOpt(writeV1(t, body), true)
}

// mustLoadV1 加载配置并要求成功。
func mustLoadV1(t *testing.T, body string) *Config {
	t.Helper()
	c, err := loadV1Lenient(t, body)
	if err != nil {
		t.Fatalf("配置应加载成功: %v", err)
	}
	return c
}

// v1Sample 加载仓库里的 v1 样例配置 (环境变量在这里补齐)。
func v1Sample(t *testing.T) *Config {
	t.Helper()
	t.Setenv("TOLLGATE_V1_KEY_1", "sk-1")
	t.Setenv("TOLLGATE_V1_KEY_2", "sk-2")
	c, err := loadConfig("../test/config-v1.sample.json")
	if err != nil {
		t.Fatalf("样例配置应加载成功: %v", err)
	}
	return c
}

// TestV1Load 覆盖 T2: 五张表条数、候选链、自动补组、缺省值与告警。
func TestV1Load(t *testing.T) {
	c := v1Sample(t)
	s := c.summary()
	if s.Providers != 1 || s.ApiKeys != 2 || s.Models != 3 || s.Upstreams != 5 || s.Groups != 3 {
		t.Fatalf("表条数不对: %+v", s)
	}
	want := map[string][]string{
		"g1": {"u111", "u121"},
		"g2": {"u112", "u122"},
		// u131 (p1/k2/m3) 没进任何显式组, 自动补组名为三段显示名的 - 连接
		"provider-1-key-2-model-name-3": {"u131"},
	}
	for name, chain := range want {
		got := c.Chains[name]
		if len(got) != len(chain) {
			t.Fatalf("组 %s 的候选链应为 %v, 得到 %v", name, chain, got)
		}
		for i := range chain {
			if got[i] != chain[i] {
				t.Fatalf("组 %s 的候选链应为 %v, 得到 %v", name, chain, got)
			}
		}
	}
	if len(c.AutoGroups) != 1 || c.AutoGroups[0] != "provider-1-key-2-model-name-3" {
		t.Fatalf("自动补组清单不对: %v", c.AutoGroups)
	}
	if len(c.Warnings) != 0 {
		t.Fatalf("样例配置不该有告警: %v", c.Warnings)
	}
	// 缺省值
	if c.Listen != "127.0.0.1:8787" || c.LogPath != "var/requests.jsonl" {
		t.Fatalf("监听 / 日志缺省值不对: %q %q", c.Listen, c.LogPath)
	}
	if !c.Providers["p1"].includeUsage() {
		t.Errorf("include_usage 显式 true 应为 true")
	}
	if got := c.ApiKeys["k1"].intervalMs(); got != 3000 {
		t.Errorf("rpm_limit=20 的出队节拍应为 3000ms, 得到 %d", got)
	}
	if got := c.ApiKeys["k2"].intervalMs(); got != 0 {
		t.Errorf("没写 rpm_limit 时应返回 0 (用顶层 interval_sec), 得到 %d", got)
	}
	if !c.probeEnabled() {
		t.Errorf("probe_enabled 缺省应为 true")
	}
}

// TestV1LoadDefaults 覆盖缺省值: 最小配置也要补齐监听 / 超时 / 门控 / 锁组缺省。
func TestV1LoadDefaults(t *testing.T) {
	c := mustLoadV1(t, v1Base)
	if c.IntervalSec != 0.5 || c.RateLockSec != 60 || c.PerfWindowSec != 300 {
		t.Fatalf("门控缺省值不对: interval=%v rate=%v perf=%v", c.IntervalSec, c.RateLockSec, c.PerfWindowSec)
	}
	// 高延迟阈值: 未写即关闭, 没有缺省阈值
	if c.LowPerfTtfbMaxSec != 0 {
		t.Errorf("lowperf_ttfb_max_sec 未写时应为 0, 得到 %v", c.LowPerfTtfbMaxSec)
	}
	if got := c.gate().LowPerfTtfbMaxMs; got != 0 {
		t.Errorf("高延迟阈值未写应关闭 (0ms), 得到 %d", got)
	}
	if got := c.gate().AbortTimeoutMs; got != 60000 {
		t.Errorf("流式打断超时缺省应为 60000ms, 得到 %d", got)
	}
	// 显式 0 与负值都表示关闭
	for _, v := range []string{"0", "-5"} {
		c0 := mustLoadV1(t, strings.Replace(v1Base, `"groups": {"g1": ["u1"]}`,
			`"groups": {"g1": ["u1"]}, "lowperf_ttfb_max_sec": `+v+`, "abort_timeout_sec": 0`, 1))
		if got := c0.gate().LowPerfTtfbMaxMs; got != 0 {
			t.Errorf("lowperf_ttfb_max_sec=%s 应关闭高延迟阈值 (0ms), 得到 %d", v, got)
		}
		if got := c0.gate().AbortTimeoutMs; got != 0 {
			t.Errorf("显式 0 应关闭流式打断, 得到 %d", got)
		}
	}
	// 正常阈值照常换算
	c30 := mustLoadV1(t, strings.Replace(v1Base, `"groups": {"g1": ["u1"]}`,
		`"groups": {"g1": ["u1"]}, "lowperf_ttfb_max_sec": 45`, 1))
	if got := c30.gate().LowPerfTtfbMaxMs; got != 45000 {
		t.Errorf("lowperf_ttfb_max_sec=45 应为 45000ms, 得到 %d", got)
	}
	// 显式 false
	cf := mustLoadV1(t, strings.Replace(v1Base, `"groups": {"g1": ["u1"]}`,
		`"groups": {"g1": ["u1"]}, "probe_enabled": false`, 1))
	if cf.probeEnabled() {
		t.Errorf("probe_enabled 显式 false 应为 false")
	}
}

// TestV1Locks 覆盖 T3: 组展开、*_lock_group 引用、组名缺省与不放大。
func TestV1Locks(t *testing.T) {
	c := v1Sample(t)
	cases := []struct {
		kind string
		want []string
	}{
		{"quota", []string{"u111", "u121"}},   // p1(*)/m1
		{"rate", []string{"u111", "u112"}},    // p1(k1)/*
		{"breaker", []string{"u112", "u122"}}, // 指向 perf: p1(*)/m2
		{"backoff", []string{"u112", "u122"}},
		{"lowperf", []string{"u112", "u122"}},
		{"concurrency", nil}, // 缺省同名, locks 里没有 concurrency -> 不放大
	}
	for _, tc := range cases {
		groups := c.lockGroupsOf(tc.kind)
		if tc.want == nil {
			if len(groups) != 0 {
				t.Errorf("锁 %s 不该放大, 得到 %v", tc.kind, groups)
			}
			continue
		}
		if len(groups) != 1 {
			t.Fatalf("锁 %s 应为 1 个组, 得到 %d", tc.kind, len(groups))
		}
		got := groups[0].Members
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("锁 %s 展开结果应为 %v, 得到 %v", tc.kind, tc.want, got)
		}
	}
	if name, explicit := c.lockGroupName("quota"); name != "quota" || !explicit {
		t.Errorf("quota_lock_group 显式写了 quota, 得到 %q explicit=%v", name, explicit)
	}
	if name, explicit := c.lockGroupName("concurrency"); name != "concurrency" || explicit {
		t.Errorf("concurrency_lock_group 未写应回落同名, 得到 %q explicit=%v", name, explicit)
	}
}

// TestV1LocksErrors 覆盖校验第 14, 15, 16 条的反例。
func TestV1LocksErrors(t *testing.T) {
	cases := []struct {
		name   string
		locks  string
		extras string
		want   string
	}{
		{"空组", `"locks": {"quota": [[]]}`, "", "组不能为空数组"},
		{"成员重复", `"locks": {"quota": [["u1", "u1"]]}`, "", "成员 \"u1\" 重复"},
		{"成员不存在", `"locks": {"quota": [["u9"]]}`, "", "不是 upstreams 的键"},
		{"模式缺括号", `"locks": {"quota": [["p1/m1"]]}`, "", "缺少括号段"},
		{"模式缺段", `"locks": {"quota": [["p1(k1)"]]}`, "", "缺少 /model 段"},
		{"部分通配", `"locks": {"quota": [["p1(k*)/m1"]]}`, "", "只能整段通配"},
		{"provider 不存在", `"locks": {"quota": [["p9(*)/m1"]]}`, "", "provider \"p9\" 未定义"},
		{"组合不存在", `"locks": {"quota": [["p1(k1)/m9"]]}`, "", "model \"m9\" 未定义"},
		{"一个 U 落两组", `"locks": {"quota": [["u1"], ["p1(*)/m1"]]}`, "", "同时落进第 0 与第 1 组"},
		{"引用缺失", `"locks": {"perf": [["u1"]]}`, `"quota_lock_group": "quota"`, `locks 里没有组名 "quota"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			extras := tc.extras
			if extras != "" {
				extras = ", " + extras
			}
			body := strings.Replace(v1Base, `"groups": {"g1": ["u1"]}`,
				`"groups": {"g1": ["u1"]}, `+tc.locks+extras, 1)
			_, err := loadV1Lenient(t, body)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("应报错 %q, 得到 %v", tc.want, err)
			}
		})
	}
	// 显式空串 = 不放大, 不报错
	body := strings.Replace(v1Base, `"groups": {"g1": ["u1"]}`,
		`"groups": {"g1": ["u1"]}, "quota_lock_group": ""`, 1)
	if c := mustLoadV1(t, body); len(c.lockGroupsOf("quota")) != 0 {
		t.Errorf("显式空串应表示不放大")
	}
}

// TestV1LockGroupWarning 覆盖校验第 21 条: 没被引用的组名只告警。
func TestV1LockGroupWarning(t *testing.T) {
	body := strings.Replace(v1Base, `"groups": {"g1": ["u1"]}`,
		`"groups": {"g1": ["u1"]}, "locks": {"unused": [["u1"]]}`, 1)
	c := mustLoadV1(t, body)
	if len(c.Warnings) != 1 || !strings.Contains(c.Warnings[0], "locks.unused") {
		t.Fatalf("应有一条未引用组名的告警, 得到 %v", c.Warnings)
	}
}

// TestV1Validate 覆盖校验清单 (第 1 至 19 条) 的反例: 每条都要报错且带关键信息。
func TestV1Validate(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"providers 为空", `{"providers": {}, "api_keys": {"k1": {"env": "TOLLGATE_V1_KEY_1"}},
			"models": {"m1": {"name": "model-1"}}, "upstreams": {"u1": {"provider": "p1", "key": "k1", "model": "m1"}},
			"groups": {"g1": ["u1"]}}`, "providers: 表为空"},
		{"upstream 引用 provider 不存在", strings.Replace(v1Base, `"provider": "p1"`, `"provider": "p9"`, 1), `provider "p9" 未定义`},
		{"upstream 引用 key 不存在", strings.Replace(v1Base, `"key": "k1"`, `"key": "k9"`, 1), `key "k9" 未定义`},
		{"upstream 引用 model 不存在", strings.Replace(v1Base, `"model": "m1"`, `"model": "m9"`, 1), `model "m9" 未定义`},
		{"groups 成员不存在", strings.Replace(v1Base, `["u1"]`, `["u9"]`, 1), `成员 "u9" 不是 upstreams 的键`},
		{"groups 成员重复", strings.Replace(v1Base, `["u1"]`, `["u1", "u1"]`, 1), `成员 "u1" 重复`},
		{"groups 链为空", strings.Replace(v1Base, `["u1"]`, `[]`, 1), "候选链不能为空"},
		{"base_url 不合法", strings.Replace(v1Base, `https://p1.example/v1`, `p1.example/v1`, 1), "必须以 http:// 或 https:// 开头"},
		{"hop-by-hop 头", strings.Replace(v1Base, `"Authorization"`, `"Connection"`, 1), "hop-by-hop"},
		{"models name 为空", strings.Replace(v1Base, `"name": "model-1"`, `"name": ""`, 1), "name 不能为空"},
		{"rpm_limit 为 0", strings.Replace(v1Base, `{"env": "TOLLGATE_V1_KEY_1"}`, `{"env": "TOLLGATE_V1_KEY_1", "rpm_limit": 0}`, 1), "rpm_limit 必须大于 0"},
		{"concurrency 为 0", strings.Replace(v1Base, `{"env": "TOLLGATE_V1_KEY_1"}`, `{"env": "TOLLGATE_V1_KEY_1", "concurrency": 0}`, 1), "concurrency 不得小于 1"},
		{"env 为空", strings.Replace(v1Base, `"env": "TOLLGATE_V1_KEY_1"`, `"env": ""`, 1), "env 不能为空"},
		{"同一 env 两把 key", strings.Replace(v1Base, `"api_keys": {"k1": {"env": "TOLLGATE_V1_KEY_1"}}`,
			`"api_keys": {"k1": {"env": "TOLLGATE_V1_KEY_1"}, "k2": {"env": "TOLLGATE_V1_KEY_1"}}`, 1), "已被 api_keys.k1 使用"},
		{"同一把 key 跨 provider", `{"providers": {"p1": {"base_url": "https://p1.example/v1"}, "p2": {"base_url": "https://p2.example/v1"}},
			"api_keys": {"k1": {"env": "TOLLGATE_V1_KEY_1"}}, "models": {"m1": {"name": "model-1"}},
			"upstreams": {"u1": {"provider": "p1", "key": "k1", "model": "m1"}, "u2": {"provider": "p2", "key": "k1", "model": "m1"}},
			"groups": {"g1": ["u1", "u2"]}}`, "一把 key 只能隶属一个 provider"},
		{"同一 (provider,key,model) 两行", `{"providers": {"p1": {"base_url": "https://p1.example/v1"}},
			"api_keys": {"k1": {"env": "TOLLGATE_V1_KEY_1"}}, "models": {"m1": {"name": "model-1"}},
			"upstreams": {"u1": {"provider": "p1", "key": "k1", "model": "m1"}, "u2": {"provider": "p1", "key": "k1", "model": "m1"}},
			"groups": {"g1": ["u1"]}}`, "同一个 (provider, key, model) 组合"},
		{"error 状态码越界", strings.Replace(v1Base, `"headers": {"Authorization": "Bearer ${key}"}`,
			`"headers": {"Authorization": "Bearer ${key}"}, "error": [{"name": "quota", "codes": [999]}]`, 1), "不在 100 到 599"},
		{"error 两段都为空", strings.Replace(v1Base, `"headers": {"Authorization": "Bearer ${key}"}`,
			`"headers": {"Authorization": "Bearer ${key}"}, "error": [{"name": "quota"}]`, 1), "不能同时为空"},
		{"时间参数为负", strings.Replace(v1Base, `"groups": {"g1": ["u1"]}`, `"groups": {"g1": ["u1"]}, "interval_sec": -1`, 1), "interval_sec: 不能为负"},
		{"退避序列为负", strings.Replace(v1Base, `"groups": {"g1": ["u1"]}`, `"groups": {"g1": ["u1"]}, "retry_backoff_sec": [1, -2]`, 1), "retry_backoff_sec[1]: 不能为负"},
		{"自动补组撞显式组名", `{"providers": {"p1": {"base_url": "https://p1.example/v1"}},
			"api_keys": {"k1": {"env": "TOLLGATE_V1_KEY_1"}},
			"models": {"m1": {"name": "model-1"}, "m2": {"name": "model-1"}},
			"upstreams": {"u1": {"provider": "p1", "key": "k1", "model": "m1"}, "u2": {"provider": "p1", "key": "k1", "model": "m2"}},
			"groups": {"g1": ["u1"], "p1-k1-model-1": ["u1"]}}`, "自动补出的组名与显式组撞名"},
		{"锁组展开零匹配", `{"providers": {"p1": {"base_url": "https://p1.example/v1"}},
			"api_keys": {"k1": {"env": "TOLLGATE_V1_KEY_1"}},
			"models": {"m1": {"name": "model-1"}, "m2": {"name": "model-2"}},
			"upstreams": {"u1": {"provider": "p1", "key": "k1", "model": "m1"}},
			"groups": {"g1": ["u1"]}, "locks": {"quota": [["p1(*)/m2"]]}}`, "展开后一个 upstreams 都没匹配上"},
		{"豁免前缀非法", strings.Replace(v1Base, `"groups": {"g1": ["u1"]}`, `"groups": {"g1": ["u1"]}, "lowperf_exempt": ["billing:x"]`, 1), "层级前缀 \"billing\" 不合法"},
		{"豁免引用不存在", strings.Replace(v1Base, `"groups": {"g1": ["u1"]}`, `"groups": {"g1": ["u1"]}, "lowperf_exempt": ["upstream:u9"]`, 1), "展开后零匹配"},
		{"豁免组名不存在", strings.Replace(v1Base, `"groups": {"g1": ["u1"]}`, `"groups": {"g1": ["u1"]}, "lowperf_exempt": ["group:g9"]`, 1), `组名 "g9" 未定义`},
		{"未知配置键", strings.Replace(v1Base, `"groups": {"g1": ["u1"]}`, `"groups": {"g1": ["u1"]}, "aliases": {}`, 1), "unknown field"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadV1Lenient(t, tc.body)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("应报错 %q, 得到 %v", tc.want, err)
			}
		})
	}
}

// TestV1ValidateEnv 覆盖校验第 7 条: 严格模式缺环境变量报错, 离线编辑模式放行。
func TestV1ValidateEnv(t *testing.T) {
	t.Setenv("TOLLGATE_V1_MISSING", "")
	body := strings.Replace(v1Base, `"env": "TOLLGATE_V1_KEY_1"`, `"env": "TOLLGATE_V1_MISSING"`, 1)
	if _, err := loadConfig(writeV1(t, body)); err == nil || !strings.Contains(err.Error(), "TOLLGATE_V1_MISSING") {
		t.Fatalf("严格模式缺环境变量应报错, 得到 %v", err)
	}
	if _, err := loadV1Lenient(t, body); err != nil {
		t.Fatalf("离线编辑模式应放行, 得到 %v", err)
	}
}

// TestV1NameWarning 覆盖校验第 20 条: name 重复只告警。models 例外 —— 同一个真实模型名
// 由多家 provider 提供是常态, 由生成器用 <provider>-<模型名> 的表键区分, 不再告警。
func TestV1NameWarning(t *testing.T) {
	// providers 的 name 重复仍然告警
	body := `{"providers": {
		"p1": {"name": "same", "base_url": "https://p1.example/v1"},
		"p2": {"name": "same", "base_url": "https://p2.example/v1"}},
		"api_keys": {"k1": {"env": "TOLLGATE_V1_KEY_1"}, "k2": {"env": "TOLLGATE_V1_KEY_2"}},
		"models": {"m1": {"name": "model-1"}},
		"upstreams": {
			"u1": {"provider": "p1", "key": "k1", "model": "m1"},
			"u2": {"provider": "p2", "key": "k2", "model": "m1"}},
		"groups": {"g1": ["u1", "u2"]}}`
	c := mustLoadV1(t, body)
	found := false
	for _, w := range c.Warnings {
		if strings.Contains(w, "name 都是") {
			found = true
		}
	}
	if !found {
		t.Fatalf("providers 的 name 重复应产生告警, 得到 %v", c.Warnings)
	}

	// models 的 name 重复不告警
	body = strings.Replace(v1Base, `"models": {"m1": {"name": "model-1"}}`,
		`"models": {"m1": {"name": "model-1"}, "m2": {"name": "model-1"}}`, 1)
	c = mustLoadV1(t, body)
	for _, w := range c.Warnings {
		if strings.Contains(w, "name 都是") {
			t.Fatalf("models 的 name 重复不该告警, 得到 %v", c.Warnings)
		}
	}
}

// TestV1Exempt 覆盖 §4.8: 单层前缀、组前缀与全链路写法的命中判定。
func TestV1Exempt(t *testing.T) {
	cases := []struct {
		entry string
		u     string
		want  bool
	}{
		{"provider:p1", "u1", true},
		{"key:k1", "u1", true},
		{"model:m1", "u1", true},
		{"upstream:u1", "u1", true},
		{"group:g1", "u1", true},
		{"group:g1:p1(*)/m1", "u1", true},
		{"group:g1:p1(k1)/m1", "u1", true},
	}
	for _, tc := range cases {
		body := strings.Replace(v1Base, `"groups": {"g1": ["u1"]}`,
			`"groups": {"g1": ["u1"]}, "lowperf_exempt": ["`+tc.entry+`"]`, 1)
		c := mustLoadV1(t, body)
		if got := c.lowPerfExempt(tc.u); got != tc.want {
			t.Errorf("豁免 %q 对 %s 应为 %v, 得到 %v", tc.entry, tc.u, tc.want, got)
		}
	}
	// 单层前缀只对匹配的 U 生效: model:m2 只豁免用到 m2 的那条 U
	body := `{"providers": {"p1": {"base_url": "https://p1.example/v1"}},
		"api_keys": {"k1": {"env": "TOLLGATE_V1_KEY_1"}},
		"models": {"m1": {"name": "model-1"}, "m2": {"name": "model-2"}},
		"upstreams": {"u1": {"provider": "p1", "key": "k1", "model": "m1"}, "u2": {"provider": "p1", "key": "k1", "model": "m2"}},
		"groups": {"g1": ["u1"], "g2": ["u2"]}, "lowperf_exempt": ["model:m2"]}`
	c := mustLoadV1(t, body)
	if c.lowPerfExempt("u1") {
		t.Errorf("不匹配的 U 不应被豁免")
	}
	if !c.lowPerfExempt("u2") {
		t.Errorf("命中 model:m2 的 U 应被豁免")
	}
	// 全链路写法在组候选链里展开零匹配要报错 (m2 存在但 g1 里没有这条候选)
	body = `{"providers": {"p1": {"base_url": "https://p1.example/v1"}},
		"api_keys": {"k1": {"env": "TOLLGATE_V1_KEY_1"}},
		"models": {"m1": {"name": "model-1"}, "m2": {"name": "model-2"}},
		"upstreams": {"u1": {"provider": "p1", "key": "k1", "model": "m1"}},
		"groups": {"g1": ["u1"]}, "lowperf_exempt": ["group:g1:p1(*)/m2"]}`
	if _, err := loadV1Lenient(t, body); err == nil || !strings.Contains(err.Error(), "展开后零匹配") {
		t.Fatalf("全链路豁免展开零匹配应报错, 得到 %v", err)
	}
}

// TestV1Display 覆盖 T5: 显示名与三段模式的界面写法。
func TestV1Display(t *testing.T) {
	c := v1Sample(t)
	if got := c.providerName("p1"); got != "provider-1" {
		t.Errorf("provider 显示名应为 provider-1, 得到 %q", got)
	}
	if got := c.keyName("k2"); got != "key-2" {
		t.Errorf("key 显示名应为 key-2, 得到 %q", got)
	}
	if got := c.modelName("m3"); got != "model-name-3" {
		t.Errorf("model 显示名应为 model-name-3, 得到 %q", got)
	}
	if got := c.schedDisplay("p1", "k1"); got != "provider-1(key-1)" {
		t.Errorf("调度单元显示名应为 provider-1(key-1), 得到 %q", got)
	}
	if got := c.upstreamDisplay("u111"); got != "provider-1(key-1)/model-name-1" {
		t.Errorf("候选行显示名不对: %q", got)
	}
	pat, err := parseUpstreamPattern("p1(*)/m2")
	if err != nil {
		t.Fatal(err)
	}
	if got := c.patternDisplay(pat); got != "provider-1(*)/model-name-2" {
		t.Errorf("模式显示名不对: %q", got)
	}
	// 没写 name 时回落表键
	base := mustLoadV1(t, v1Base)
	if got := base.providerName("p1"); got != "p1" {
		t.Errorf("没写 name 时应回落表键, 得到 %q", got)
	}
}

// TestV1Params 覆盖 T6: 秒到毫秒换算、rate_lock_sec、六个锁组的缺省同名规则。
func TestV1Params(t *testing.T) {
	c := v1Sample(t)
	to := c.timeouts()
	if to.ConnectMs != 10000 || to.ResponseHeaderMs != 120000 || to.StreamIdleMs != 240000 {
		t.Fatalf("超时换算不对: %+v", to)
	}
	g := c.gate()
	if g.IntervalMs != 500 || g.SemWaitMs != 5000 || g.QueueWaitMs != 10000 {
		t.Fatalf("门控换算不对: %+v", g)
	}
	if g.ConcurrencyLockMs != 3600000 || g.QuotaLockMs != 600000 || g.BreakerLockMs != 300000 {
		t.Fatalf("锁时长换算不对: %+v", g)
	}
	if g.PerfWindowMs != 300000 || g.LowPerfPeakMax != 5 || g.LowPerfAvgMax != 1 || g.LowPerfRelMax != 0.2 {
		t.Fatalf("性能窗参数不对: %+v", g)
	}
	if g.LowPerfLockMs != 300000 || g.LowPerfTtfbMaxMs != 30000 || g.AbortTimeoutMs != 60000 {
		t.Fatalf("低性能 / 打断参数不对: %+v", g)
	}
	if len(g.RetryBackoffMs) != 3 || g.RetryBackoffMs[2] != 30000 {
		t.Fatalf("退避序列换算不对: %v", g.RetryBackoffMs)
	}
	if g.StickyTTLMs != 300000 {
		t.Fatalf("粘性窗口换算不对: %d", g.StickyTTLMs)
	}
	if got := c.rateLock().String(); got != "1m0s" {
		t.Errorf("rate_lock_sec=60 应为 1m0s, 得到 %s", got)
	}
	// 六个锁组: 三个指向 perf, 三个用缺省同名
	wantGroups := map[string]string{"quota": "quota", "rate": "rate", "breaker": "perf", "backoff": "perf", "lowperf": "perf", "concurrency": "concurrency"}
	for kind, want := range wantGroups {
		if got, _ := c.lockGroupName(kind); got != want {
			t.Errorf("锁 %s 的组名应为 %s, 得到 %s", kind, want, got)
		}
	}
}

// TestV1CheckSummary 覆盖 T7: -check 概要的口径。
func TestV1CheckSummary(t *testing.T) {
	s := v1Sample(t).summary()
	if got := s.String(); got != "providers=1 api_keys=2 models=3 upstreams=5 groups=3 auto_groups=1" {
		t.Fatalf("概要行不对: %s", got)
	}
	if s.ChainLens["g1"] != 2 || s.ChainLens["g2"] != 2 || s.ChainLens["provider-1-key-2-model-name-3"] != 1 {
		t.Fatalf("每组候选链长度不对: %v", s.ChainLens)
	}
	if len(s.AutoGroups) != 1 || s.AutoGroups[0] != "provider-1-key-2-model-name-3" {
		t.Fatalf("自动补组清单不对: %v", s.AutoGroups)
	}
	if len(s.Warnings) != 0 {
		t.Fatalf("样例配置不该有告警: %v", s.Warnings)
	}
}
