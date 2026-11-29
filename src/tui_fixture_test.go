// tui_fixture_test.go: 设置页测试用的最小 v1 配置。

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// fixtureConfigJSON 是两份 provider、三把 key、两个模型、三个候选与两个逻辑分组的最小
// v1 配置: g1 里两条候选同属 p1 (多 key), g2 一条候选属 p2 (单 key), 用来验标签省略与
// 组内调序。
const fixtureConfigJSON = `{
  "listen": "127.0.0.1:8787",
  "log_path": "",
  "providers": {
    "p1": {"base_url": "https://p1.invalid/v1"},
    "p2": {"base_url": "https://p2.invalid/v1"}
  },
  "api_keys": {
    "k1": {"env": "TOLLGATE_TUI_FIXTURE_KEY_1"},
    "k2": {"env": "TOLLGATE_TUI_FIXTURE_KEY_2"},
    "k3": {"env": "TOLLGATE_TUI_FIXTURE_KEY_3"}
  },
  "models": {"m1": {"name": "m1"}, "m2": {"name": "m2"}},
  "upstreams": {
    "u1": {"provider": "p1", "key": "k1", "model": "m1"},
    "u2": {"provider": "p1", "key": "k2", "model": "m2"},
    "u3": {"provider": "p2", "key": "k3", "model": "m1"}
  },
  "groups": {"g1": ["u1", "u2"], "g2": ["u3"]}
}`

// prioFixture 写一份最小 v1 配置到临时目录, 返回 (临时目录, 配置文件路径)。
// 历史上叫 prioFixture 的调用点 (gate 编辑、主题、窗口) 只需要一个能装载的配置文件。
func prioFixture(t *testing.T) (dir, cfgPath string) {
	t.Helper()
	dir = t.TempDir()
	cfgPath = filepath.Join(dir, "tollgate.json")
	if err := os.WriteFile(cfgPath, []byte(fixtureConfigJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, cfgPath
}

// writeFixture 把一段配置正文写进临时目录, 返回路径 (需要自定义配置的测试用)。
func writeFixture(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "tollgate.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}
