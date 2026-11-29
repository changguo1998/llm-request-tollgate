// migrate_test.go: 旧配置与旧日志向 v1 迁移的守成测试 (设计 §9.3 / §9.4)。

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// migrateFixture 读 test/migrate/old-config.json (旧格式样例)。
func migrateFixture(t *testing.T) *oldConfig {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "test", "migrate", "old-config.json"))
	if err != nil {
		t.Fatalf("读旧配置样例: %v", err)
	}
	var old oldConfig
	if err := json.Unmarshal(b, &old); err != nil {
		t.Fatalf("旧配置样例解析失败: %v", err)
	}
	return &old
}

// 迁移的表键与生成器同口径: 模型名只被一家 provider 提供时用模型名, 跨 provider 共用时
// 加 provider 前缀 (§3.4)。
func TestMigrateModelKeyPrefix(t *testing.T) {
	old := &oldConfig{Upstreams: []oldUpstream{
		{ID: "p1", BaseURL: "https://p1.example/v1", KeyEnv: "P1_KEY", Models: []oldModel{
			{ID: "shared-model"}, {ID: "only-p1"},
		}},
		{ID: "p2", BaseURL: "https://p2.example/v1", KeyEnv: "P2_KEY", Models: []oldModel{
			{ID: "shared-model"},
		}},
	}}
	cfg, _, err := migrateConfig(old)
	if err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	for _, want := range []string{"p1-shared-model", "only-p1", "p2-shared-model"} {
		if _, ok := cfg.Upstreams[want]; !ok {
			t.Errorf("缺少候选键 %q, 得到 %v", want, sortedKeysOf(cfg.Upstreams))
		}
		if _, ok := cfg.Models[want]; !ok {
			t.Errorf("缺少模型键 %q", want)
		}
	}
}

// 旧配置按 §9.3 的十条转成 v1: 五张表条数、头模板、报错类名、billing 组、候选链顺序、
// 旧组展开、低性能豁免改写, 以及停用候选的丢弃清单。
func TestMigrateConfig(t *testing.T) {
	cfg, rep, err := migrateConfig(migrateFixture(t))
	if err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	if rep.Providers != 3 || rep.Keys != 3 || rep.Upstreams != 5 || rep.Groups != 4 {
		t.Fatalf("条数不对: %+v", rep)
	}
	if rep.Models != 7 { // 停用的模型仍留在 models 表 (只是不进候选)
		t.Errorf("models 应为 7 条, 得到 %d", rep.Models)
	}
	if len(rep.Dropped) != 2 { // 一个停用 provider + 一个停用模型
		t.Errorf("应丢弃 2 项 (停用 provider 与停用模型), 得到 %v", rep.Dropped)
	}

	// §9.3 第 1 行: providers[id] + 报错两档转类名数组。
	p := cfg.Providers["ustc"]
	if p == nil || p.Name != "ustc" || p.BaseURL != "https://ustc.example/v1" {
		t.Fatalf("provider ustc 不对: %+v", p)
	}
	wantErr := []ErrClass{
		{Name: "quota", Codes: []int{400, 402, 429}, Keywords: []string{"insufficient_quota"}},
		{Name: "concurrency", Codes: []int{429}, Keywords: []string{"concurrent limit"}},
	}
	if !reflect.DeepEqual(p.Error, wantErr) {
		t.Errorf("报错类名数组应为 %+v, 得到 %+v", wantErr, p.Error)
	}
	// §9.3 第 2 行: auth_header / key_prefix / headers 合并成头模板。
	if got := p.Headers["Authorization"]; got != "Bearer ${key}" {
		t.Errorf("Authorization 头应为模板 \"Bearer ${key}\", 得到 %q", got)
	}
	ark := cfg.Providers["arkcp"]
	if got := ark.Headers["api-key"]; got != "${key}" {
		t.Errorf("api-key 头应为裸 key 模板, 得到 %q", got)
	}
	if got := ark.Headers["X-Region"]; got != "cn" {
		t.Errorf("旧 headers 应原样并入, 得到 %q", got)
	}
	// include_usage 旧缺省 false: 显式写 false 保留语义。
	if ark.IncludeUsage == nil || *ark.IncludeUsage {
		t.Errorf("arkcp 的 include_usage 应写成 false: %+v", ark.IncludeUsage)
	}

	// §9.3 第 3 / 4 / 5 行: 键、模型、候选键的命名。
	if k := cfg.ApiKeys["ustc-key"]; k == nil || k.Env != "TOLLGATE_USTC_KEY" {
		t.Fatalf("api_keys[ustc-key] 不对: %+v", k)
	}
	if m := cfg.Models["kimi-k3.1-pro"]; m == nil || m.Name != "kimi-k3.1-pro" ||
		!m.Reasoning || m.ContextWindow != 200000 {
		t.Errorf("模型展示参数没带过来: %+v", m)
	}
	if u := cfg.Upstreams["deepseek-v4-1-flash-economy"]; u == nil ||
		u.Provider != "arkcp" || u.Key != "arkcp-key" ||
		u.Model != "deepseek-v4-1-flash-economy" {
		t.Errorf("候选键不对: %+v", u)
	}
	if _, ok := cfg.Upstreams["disabled-model"]; ok {
		t.Error("停用模型不该生成候选")
	}

	// §9.3 第 7 行: 候选链顺序 = 模型 priority 降序 -> provider priority 降序 -> 配置顺序。
	want := []string{
		"deepseek-v4-flash",           // 模型 priority 10
		"deepseek-v4-1-flash-economy", // 模型 priority 1
		"deepseek-v4",                 // 模型 priority 0, provider 5 < 10 不影响这里
	}
	if got := cfg.Groups["deepseek-flash"]; !reflect.DeepEqual(got, want) {
		t.Errorf("deepseek-flash 候选链应为 %v, 得到 %v", want, got)
	}

	// §9.3 第 6 行: 同一旧上游内同名 billing 的 U 合成 locks.quota 的组。
	wantLocks := [][]string{
		{"deepseek-v4-1-flash-economy"},
		{"deepseek-v4-flash", "deepseek-v4"},
	}
	if got := cfg.Locks[lockQuota]; !reflect.DeepEqual(got, wantLocks) {
		t.Errorf("locks.quota 应为 %v, 得到 %v", wantLocks, got)
	}
	if cfg.QuotaLockGroup == nil || *cfg.QuotaLockGroup != lockQuota {
		t.Errorf("quota_lock_group 应显式写成 quota: %v", cfg.QuotaLockGroup)
	}

	// §9.3 第 8 行: 旧组按成员顺序展开成 U 列表。
	wantWorker := []string{
		"deepseek-v4-flash", "deepseek-v4-1-flash-economy",
		"deepseek-v4", "glm-5.3",
	}
	if got := cfg.Groups["worker"]; !reflect.DeepEqual(got, wantWorker) {
		t.Errorf("worker 组应为 %v, 得到 %v", wantWorker, got)
	}
	// §9.3 第 9 行: 低性能豁免的真实模型 id 转成 model:<新模型键>。
	if got := cfg.LowPerfExempt; !reflect.DeepEqual(got, []string{"model:kimi-k3.1-pro"}) {
		t.Errorf("低性能豁免应为 model:kimi-k3.1-pro, 得到 %v", got)
	}
	// §9.3 第 10 行: 顶层参数原样复制, 新增 rate_lock_sec 用缺省 0。
	if cfg.IntervalSec != 0.5 || cfg.QuotaLockSec != 600 || *cfg.AbortTimeoutSec != 60 {
		t.Errorf("顶层参数没原样带过来: %+v", cfg)
	}
	if cfg.RateLockSec != 0 {
		t.Errorf("rate_lock_sec 应为缺省 0, 得到 %v", cfg.RateLockSec)
	}
}

// 迁移结果要能过新格式的同一套校验; 校验不过时不写文件。
func TestMigrateValidate(t *testing.T) {
	cfg, _, err := migrateConfig(migrateFixture(t))
	if err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	out := filepath.Join(t.TempDir(), "migrated.json")
	if err := writeMigratedConfig(cfg, out); err != nil {
		t.Fatalf("迁移结果应过校验: %v", err)
	}
	if _, err := loadConfigOpt(out, true); err != nil {
		t.Fatalf("写出的配置应能加载: %v", err)
	}

	// 明文 key (没有 key_env) 直接报错, 不写文件。
	old := migrateFixture(t)
	old.Upstreams[1].KeyEnv = ""
	badOut := filepath.Join(t.TempDir(), "bad.json")
	if _, _, err := migrateConfig(old); err == nil || !strings.Contains(err.Error(), "key_env") {
		t.Fatalf("缺 key_env 应报错, 得到 %v", err)
	}
	if _, err := os.Stat(badOut); !os.IsNotExist(err) {
		t.Errorf("失败时不该写文件: %v", err)
	}
}

// 旧日志逐笔改写身份字段: upstream 换新 U 键并补 provider / key, 未匹配的行原样保留;
// 输出到 <原文件>.v1, 不覆盖原文件, 归档文件也一起处理。
func TestMigrateLog(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join("..", "test", "migrate", "requests.jsonl")
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("读旧日志样例: %v", err)
	}
	cur := filepath.Join(dir, "requests.jsonl")
	arch := filepath.Join(dir, "requests-2026-01-01.jsonl")
	for _, p := range []string{cur, arch} {
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, rep, err := migrateConfig(migrateFixture(t))
	if err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	lines, files, missed, err := migrateLogs(dir, rep.logNew)
	if err != nil {
		t.Fatalf("日志迁移失败: %v", err)
	}
	if lines != 8 || files != 2 {
		t.Errorf("应处理 2 个文件 8 条, 得到 %d / %d", files, lines)
	}
	if missed != 2 {
		t.Errorf("未匹配应为 2 条 (每份 1 条停用模型), 得到 %d", missed)
	}
	out, err := os.ReadFile(cur + ".v1")
	if err != nil {
		t.Fatalf("应写出 .v1: %v", err)
	}
	rows := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(rows) != 4 {
		t.Fatalf("迁移后的行数应与原文件相同: %d", len(rows))
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(rows[0]), &rec); err != nil {
		t.Fatal(err)
	}
	if rec["upstream"] != "deepseek-v4-flash" || rec["provider"] != "ustc" || rec["key"] != "ustc-key" {
		t.Errorf("身份字段没改写: %v", rec)
	}
	if _, ok := rec["logical"]; !ok {
		t.Errorf("其余字段应原样保留: %v", rec)
	}
	// 未匹配的行保留原值。
	if err := json.Unmarshal([]byte(rows[3]), &rec); err != nil {
		t.Fatal(err)
	}
	if rec["upstream"] != "ustc" || rec["model"] != "disabled-model" {
		t.Errorf("未匹配的行应原样保留: %v", rec)
	}
	// 原文件不动。
	if again, err := os.ReadFile(cur); err != nil || string(again) != string(b) {
		t.Errorf("原日志不该被改写: %v", err)
	}
}
