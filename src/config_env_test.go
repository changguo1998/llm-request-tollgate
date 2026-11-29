// config_env_test.go: api_keys[].env 的读取口径守成测试: 真 key 只从环境变量进内存
// (候选的运行时快照 KeyValue), 不落进配置结构、也不落盘。

package main

import (
	"os"
	"strings"
	"testing"
)

// env 只存环境变量名; 严格模式缺变量报错, lenient 模式放行 (settings 页离线编辑用),
// 变量存在时写进候选快照的 KeyValue。
func TestLoadConfigKeyEnv(t *testing.T) {
	body := `{
	  "providers": {"p1": {"base_url": "http://x", "headers": {"Authorization": "Bearer ${key}"}}},
	  "api_keys": {"k1": {"env": "TOLLGATE_TEST_KEY"}},
	  "models": {"m1": {"name": "model-1"}},
	  "upstreams": {"u1": {"provider": "p1", "key": "k1", "model": "m1"}},
	  "groups": {"g1": ["u1"]}
	}`
	cfg := writeV1(t, body)
	t.Setenv("TOLLGATE_TEST_KEY", "")
	os.Unsetenv("TOLLGATE_TEST_KEY")
	if _, err := loadConfig(cfg); err == nil || !strings.Contains(err.Error(), "TOLLGATE_TEST_KEY") {
		t.Fatalf("严格模式缺环境变量应报错: %v", err)
	}
	c, err := loadConfigOpt(cfg, true)
	if err != nil {
		t.Fatalf("lenient 模式应放行: %v", err)
	}
	if got := c.buildUpstreams()["u1"].KeyValue; got != "" {
		t.Errorf("变量为空时 KeyValue 应留空, 得到 %q", got)
	}
	// 配置结构里不带明文 key, 只有环境变量名。
	if got := c.ApiKeys["k1"].Env; got != "TOLLGATE_TEST_KEY" {
		t.Errorf("api_keys 只存环境变量名, 得到 %q", got)
	}

	t.Setenv("TOLLGATE_TEST_KEY", "sk-test")
	c, err = loadConfig(cfg)
	if err != nil {
		t.Fatalf("有变量时应加载成功: %v", err)
	}
	if got := c.buildUpstreams()["u1"].KeyValue; got != "sk-test" {
		t.Errorf("KeyValue 应取自环境变量, 得到 %q", got)
	}
}
