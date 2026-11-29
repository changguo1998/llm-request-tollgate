// tui_settings_v1_test.go: v1 配置下设置页供应商面板的只读声明值 (§6 第 6 行)。

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// v1 配置下供应商区换成只读的调度单元声明值: 每个 (provider, key) 一行,
// rpm_limit / concurrency 没写的写 "-"; 旧 store 的 priority 行不再占版面。
func TestDrawSettingsV1UnitDecls(t *testing.T) {
	dir := t.TempDir()
	store := `{"providers": {"ustc": {"baseUrl": "https://u.invalid/v1", "models": []}}}`
	cfg := `{
	  "listen": "127.0.0.1:8787", "log_path": "",
	  "providers": {"p1": {"base_url": "https://a.invalid/v1"}},
	  "api_keys": {
	    "k1": {"env": "TOLLGATE_SETTINGS_V1_KEY_1", "rpm_limit": 20, "concurrency": 3},
	    "k2": {"env": "TOLLGATE_SETTINGS_V1_KEY_2"}
	  },
	  "models": {"m1": {"name": "m1"}},
	  "upstreams": {"u1": {"provider": "p1", "key": "k1", "model": "m1"},
	                "u2": {"provider": "p1", "key": "k2", "model": "m1"}},
	  "groups": {"g": ["u1", "u2"]}
	}`
	for name, body := range map[string]string{"llm-models.json": store, "tollgate.json": cfg} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfgPath := filepath.Join(dir, "tollgate.json")
	m := newTUIModel(cfgPath)
	m.cols = 120
	m.prio = newTuiEditor(cfgPath)
	m.tab = tabSettings
	e := m.prio
	if len(e.units) != 2 {
		t.Fatalf("应列出 2 个调度单元, 得到 %d: %+v (err=%q)", len(e.units), e.units, e.err)
	}
	e.message, e.msgAt = "", time.Time{}
	c := &tuiCanvas{cols: m.cols}
	m.drawSettings(c, 40)
	plain := stripANSI(c.b.String())
	for _, want := range []string{
		"调度单元 (只读)", "p1(k1)", "p1(k2)", "rpm=20", "并发=3", "rpm=-", "并发=-",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("供应商区缺少 %q:\n%s", want, plain)
		}
	}
	if strings.Contains(plain, "priority=") {
		t.Error("v1 配置下不该再画旧 store 的 priority 行")
	}
	// 只读: s 不改写配置文件, +/- 不记改动。
	before, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	e.dirty = true
	m.saveSettings()
	after, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Error("v1 配置下 s 不该改写配置文件")
	}
	if !strings.Contains(e.message, "只读") {
		t.Errorf("v1 配置下保存应给出只读提示: %q", e.message)
	}
	e.dirty = false
	e.focus = 0
	e.adjust(1)
	if e.dirty {
		t.Error("v1 配置下 +/- 不该记权重改动")
	}
}
