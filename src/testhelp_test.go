// testhelp_test.go: 集成测试共用的夹具 (造 v1 配置 / 起 App / 造候选 / 发请求 / 读日志),
// 各用例文件只放断言。配置一律走加载器同一套补缺省与校验流程 (prepare), 免得测试里的
// Config 和真实加载出来的不一致。
package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testEnvKey 是单候选夹具用的环境变量名; 值固定为 "k" (认证头模板 Bearer ${key})。
const testEnvKey = "TOLLGATE_TEST_KEY"

// testConfig 造一份最小 v1 配置: provider p1 指向 baseURL, key k1 用环境变量
// TOLLGATE_TEST_KEY, 模型 m1 的真实名是 real-1, 候选 u1 = p1/k1/m1, 组 m1 只含 u1。
func testConfig(t *testing.T, baseURL string) *Config {
	t.Helper()
	t.Setenv(testEnvKey, "k")
	return &Config{
		Providers: map[string]*Provider{"p1": {
			BaseURL: baseURL, Headers: map[string]string{"Authorization": "Bearer ${key}"},
		}},
		ApiKeys:   map[string]*ApiKey{"k1": {Env: testEnvKey}},
		Models:    map[string]*Model{"m1": {Name: "real-1"}},
		Upstreams: map[string]*Upstream{"u1": {Provider: "p1", Key: "k1", Model: "m1"}},
		Groups:    map[string][]string{"m1": {"u1"}},
	}
}

// addTestUp 往配置里加一条候选: provider / key / model 各一条 (provider 已存在就复用),
// 环境变量按 key 键单独取 (一把 key 只能隶属一个 provider), 值统一是 "k"。
func addTestUp(t *testing.T, c *Config, u, provider, key, model, baseURL, modelName string) {
	t.Helper()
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
	if _, ok := c.Providers[provider]; !ok {
		c.Providers[provider] = &Provider{
			BaseURL: baseURL, Headers: map[string]string{"Authorization": "Bearer ${key}"},
		}
	}
	env := "TOLLGATE_T_" + strings.ToUpper(strings.ReplaceAll(key, "-", "_"))
	t.Setenv(env, "k")
	c.ApiKeys[key] = &ApiKey{Env: env}
	c.Models[model] = &Model{Name: modelName}
	c.Upstreams[u] = &Upstream{Provider: provider, Key: key, Model: model}
}

// prepareTest 走加载器同一套流程 (补缺省 / 校验 / 锁组展开 / 候选链), 让直接搭出来的
// Config 与从文件加载的一样可用。
func prepareTest(t *testing.T, c *Config) *Config {
	t.Helper()
	c.applyDefaults()
	if err := c.prepare(true); err != nil {
		t.Fatalf("测试配置应通过校验: %v", err)
	}
	return c
}

// newTestCand 造一条独立候选 (自带一个调度单元); 可选参数给并发上限起点。
// 出队节拍取缺省 500ms; 要别的节拍用 newTestCandPace。
func newTestCand(caps ...int) *cand {
	cap := minSoftCap
	if len(caps) > 0 && caps[0] > 0 {
		cap = caps[0]
	}
	return newCand(newSched("p1", "k1", gateIntervalMs, cap), "u1")
}

// newTestCandPace 造一条独立候选, 调度单元的出队节拍取 intervalMs (毫秒)。
func newTestCandPace(intervalMs, cap int) *cand {
	if cap < minSoftCap {
		cap = minSoftCap
	}
	return newCand(newSched("p1", "k1", intervalMs, cap), "u1")
}

// newTestAppCfg 用现成的 Config 起 App: 补上日志路径、监听地址与超时 (测试里必备的非零值)。
func newTestAppCfg(t *testing.T, cfg *Config) *App {
	t.Helper()
	// 日志路径要在补缺省之前定好: 否则 applyDefaults 会把它指到仓库的 var/ 目录。
	if cfg.LogPath == "" {
		cfg.LogPath = filepath.Join(t.TempDir(), "requests.jsonl")
	}
	prepareTest(t, cfg)
	cfg.Listen = "127.0.0.1:0"
	if cfg.StreamIdleSec == 0 {
		// 超时不能留零值: 连接包装器会把每次读的死线设成 "现在", 读立刻超时。
		cfg.setTimeouts(Timeouts{ConnectMs: 5000, ResponseHeaderMs: 5000, StreamIdleMs: 5000})
	}
	if cfg.ProbeEnabled == nil {
		// 测试默认关掉锁恢复探测: 否则到期锁会去假上游发探测, 干扰既有用例的锁断言。
		off := false
		cfg.ProbeEnabled = &off
	}
	app, err := newApp(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return app
}

// appWithGate 起 App 后用运行时毫秒 gate 覆盖配置里的门控参数 —— 测试常要毫秒级
// (如 interval=5ms), 而配置文件的 gate 是秒制, 不能经 setGate 取整。
// 出队节拍在新实现里挂在调度单元上 (按 rpm_limit / interval_sec 算好), 所以这里连
// sched.intervalMs 一起改; 用例要的「节拍」始终是 gate.IntervalMs。
func appWithGate(t *testing.T, cfg *Config, gate GateCfg) *App {
	t.Helper()
	app := newTestAppCfg(t, cfg)
	app.mu.Lock()
	app.gate = normGate(gate)
	for _, s := range app.scheds {
		s.mu.Lock()
		s.intervalMs = app.gate.IntervalMs
		s.mu.Unlock()
	}
	app.mu.Unlock()
	return app
}

// newTestApp 起一个指向假上游的单候选 App (逻辑名 m1 -> u1/real-1), 日志写在临时目录里。
// classes 是该 provider 的报错分类规则数组 (v1 写法)。
func newTestApp(t *testing.T, upstreamURL string, gate GateCfg, classes []ErrClass) *App {
	t.Helper()
	cfg := testConfig(t, upstreamURL)
	cfg.Providers["p1"].Error = classes
	return appWithGate(t, cfg, gate)
}

// newBareAppCands 造一个没有日志与连接的裸 App: 给定 U 键各一条候选 (共享一个调度单元),
// gatePath 非空时可以落盘锁状态。models 给出 U 键 -> 真实模型名, 重启恢复历史性能样本
// 要靠它 (没有快照就无法把样本挂回 modelGates), 不关心时可以传 nil。
func newBareAppCands(gatePath string, models map[string]string, ids ...string) *App {
	s := newSched("p1", "k1", gateIntervalMs, minSoftCap)
	a := &App{
		cands:     map[string]*cand{},
		scheds:    map[string]*sched{schedKey("p1", "k1"): s},
		upstreams: map[string]*UpstreamCfg{},
		gatePath:  gatePath,
	}
	for _, id := range ids {
		a.cands[id] = newCand(s, id)
		a.upstreams[id] = &UpstreamCfg{ID: id, Provider: "p1", Key: "k1", ModelName: models[id]}
	}
	return a
}

// postJSON 发一个 JSON POST, 返回状态码与响应体。
func postJSON(t *testing.T, url, body string) (int, []byte) {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp.StatusCode, b
}

// readLastLog 读最后一行请求日志, 读到可解析记录返回 true (空文件/尾部空行不算)。
func readLastLog(app *App) (logRec, bool) {
	app.logMu.Lock()
	path := app.logW.Name()
	app.logMu.Unlock()
	b, err := os.ReadFile(path)
	if err != nil {
		return logRec{}, false
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		s := strings.TrimSpace(lines[i])
		if s == "" {
			continue
		}
		var rec logRec
		if json.Unmarshal([]byte(s), &rec) == nil {
			return rec, true
		}
	}
	return logRec{}, false
}

// readAllLog 读全部请求日志记录 (测试内核对同一笔请求的多条记录时用)。
func readAllLog(app *App) []logRec {
	app.logMu.Lock()
	path := app.logW.Name()
	app.logMu.Unlock()
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var recs []logRec
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec logRec
		if json.Unmarshal([]byte(line), &rec) == nil {
			recs = append(recs, rec)
		}
	}
	return recs
}

// lastLogRec 立即读最后一行请求日志 (非流式请求在返回前已写日志, 可直接读)。
func lastLogRec(t *testing.T, app *App) logRec {
	t.Helper()
	rec, ok := readLastLog(app)
	if !ok {
		t.Fatal("日志为空或最后一行不可解析")
	}
	return rec
}

// waitLogRec 轮询直到日志能读出最后一行 (处理流式请求收尾后才写日志的时序)。
func waitLogRec(t *testing.T, app *App, timeout time.Duration) logRec {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if rec, ok := readLastLog(app); ok {
			return rec
		}
		if time.Now().After(deadline) {
			t.Fatal("等待请求日志超时 (仍未写出行)")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
