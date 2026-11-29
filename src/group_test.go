// group_test.go: groups 表 (逻辑名 -> 候选链) —— 配置校验 / 按组名路由 / 组名进 /v1/models /
// 组粘性。

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// v1TwoUp 是一份两条候选的 v1 配置文本: p1/k1 下的 m1 (真实名 a) 与 m2 (真实名 b),
// 组 g1 的候选链顺序是 [u2, u1]。
const v1TwoUp = `{
  "providers": {"p1": {"base_url": "http://127.0.0.1:1/v1", "headers": {"Authorization": "Bearer ${key}"}}},
  "api_keys": {"k1": {"env": "TOLLGATE_V1_KEY_1"}},
  "models": {"m1": {"name": "a"}, "m2": {"name": "b"}},
  "upstreams": {"u1": {"provider": "p1", "key": "k1", "model": "m1"},
                "u2": {"provider": "p1", "key": "k1", "model": "m2"}},
  "groups": {"g1": ["u2", "u1"]}
}`

// 配置校验 (第 2, 3 条): 组成员必须是 upstreams 的键, 同组不得重复, 组不能为空;
// 合法配置保留候选链的配置顺序。
func TestGroupConfigValidation(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"空组", strings.Replace(v1TwoUp, `"groups": {"g1": ["u2", "u1"]}`, `"groups": {"g1": []}`, 1), "候选链不能为空"},
		{"成员不是 U", strings.Replace(v1TwoUp, `"groups": {"g1": ["u2", "u1"]}`, `"groups": {"g1": ["u9"]}`, 1), `成员 "u9" 不是 upstreams 的键`},
		{"成员重复", strings.Replace(v1TwoUp, `"groups": {"g1": ["u2", "u1"]}`, `"groups": {"g1": ["u1", "u1"]}`, 1), `成员 "u1" 重复`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadV1Lenient(t, tc.body)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("应报错 %q, 得到 %v", tc.want, err)
			}
		})
	}
	c := mustLoadV1(t, v1TwoUp)
	if got := c.Chains["g1"]; len(got) != 2 || got[0] != "u2" || got[1] != "u1" {
		t.Fatalf("候选链顺序应保留配置顺序, 实为 %#v", got)
	}
	if len(c.Chains) != 1 || len(c.AutoGroups) != 0 {
		t.Fatalf("两条候选都进了显式组, 不该再有自动补组: %#v auto=%v", c.Chains, c.AutoGroups)
	}
}

// 端到端: 按组名请求 -> 落到链首候选, 上游收到真实模型名, 响应 model 改回组名,
// 日志 logical 记组名。
func TestGroupRequestRoutesAndRewrites(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"a","choices":[{"message":{"role":"assistant",`+
			`"content":"pong"}}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
	}))
	defer up.Close()
	cfg := testConfig(t, up.URL)
	addTestUp(t, cfg, "u2", "p1", "k1", "m2", up.URL, "b")
	cfg.Groups = map[string][]string{"g1": {"u1", "u2"}}
	app := newTestAppCfg(t, cfg)
	proxy := httptest.NewServer(app)
	defer proxy.Close()

	code, body := postJSON(t, proxy.URL+"/v1/chat/completions",
		`{"model":"g1","messages":[{"role":"user","content":"hi"}]}`)
	if code != http.StatusOK {
		t.Fatalf("按组名请求应成功, 实为 %d %s", code, body)
	}
	var out map[string]any
	_ = json.Unmarshal(body, &out)
	if out["model"] != "g1" {
		t.Fatalf("响应里的 model 应改回组名, 实为 %v", out["model"])
	}
	rec := lastLogRec(t, app)
	if rec.Logical != "g1" || rec.Upstream != "u1" || rec.Model != "real-1" {
		t.Fatalf("日志应记 logical=g1 候选=u1 模型=real-1, 实为 %+v", rec)
	}
	if rec.Status != http.StatusOK || rec.Usage == nil || rec.Usage.Total != 5 {
		t.Fatalf("日志用量不符: %+v", rec)
	}
}

// /v1/models 按 groups 的键列出逻辑名 (没有别的逻辑名来源)。
func TestGroupListedInModels(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1/v1")
	addTestUp(t, cfg, "u2", "p1", "k1", "m2", "http://127.0.0.1:1/v1", "b")
	cfg.Groups = map[string][]string{"g1": {"u1", "u2"}, "g2": {"u2"}}
	app := newTestAppCfg(t, cfg)
	proxy := httptest.NewServer(app)
	defer proxy.Close()
	resp, err := http.Get(proxy.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var list struct {
		Data []modelEntry `json:"data"`
	}
	_ = json.Unmarshal(b, &list)
	got := map[string]bool{}
	for _, d := range list.Data {
		got[d.ID] = true
	}
	if !got["g1"] || !got["g2"] || len(got) != 2 {
		t.Fatalf("/v1/models 应恰好含两个组名, 实为 %+v", got)
	}
}

// 组粘性: 组名与逻辑名一样有自己的偏好条目 —— POST /sticky 能对组名置偏好,
// 置后组请求优先走偏好候选 (prefIdx 返回偏好的下标), 成功服务后偏好保留。
func TestGroupStickyHonored(t *testing.T) {
	var hitsA, hitsB int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(b, &payload)
		if payload["model"] == "bad-1" {
			hitsA++
		} else {
			hitsB++
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"`+payload["model"].(string)+`","usage":{"total_tokens":1}}`)
	}))
	defer up.Close()
	cfg := testConfig(t, up.URL)
	cfg.Models["m1"].Name = "bad-1"
	addTestUp(t, cfg, "good", "p1", "k1", "m2", up.URL, "ok-1")
	cfg.Groups = map[string][]string{"g1": {"u1", "good"}}
	app := appWithGate(t, cfg, GateCfg{IntervalMs: 10, SemWaitMs: 3000, QueueWaitMs: 3000})
	proxy := httptest.NewServer(app)
	defer proxy.Close()

	// 人工把组 g1 的偏好置到第二个候选 (good), 应以组名记自己的条目。
	code, body := postJSON(t, proxy.URL+"/sticky?logical=g1&upstream=good&model=ok-1", ``)
	if code != http.StatusOK {
		t.Fatalf("POST /sticky 应成功置组偏好, 实为 %d %s", code, body)
	}
	app.sticky.mu.Lock()
	p, ok := app.sticky.prefs["g1"]
	app.sticky.mu.Unlock()
	if !ok || p.pref != 1 {
		t.Fatalf("组应有自己的偏好条目且指向第二个候选, 实为 %+v ok=%v", p, ok)
	}

	// 偏好候选排在首位: 组请求应优先走 good, 不再从配置首候选 bad 开始。
	code, body = postJSON(t, proxy.URL+"/v1/chat/completions", `{"model":"g1","messages":[]}`)
	if code != http.StatusOK {
		t.Fatalf("组请求应成功, 实为 %d %s", code, body)
	}
	if hitsA != 0 || hitsB == 0 {
		t.Fatalf("组请求应粘在偏好候选上 (bad=%d ok=%d)", hitsA, hitsB)
	}
	// 成功服务后偏好保留 (不因落在偏好候选上被清掉)。
	app.sticky.mu.Lock()
	p, ok = app.sticky.prefs["g1"]
	app.sticky.mu.Unlock()
	if !ok || p.pref != 1 {
		t.Fatalf("成功服务后组偏好应保留, 实为 %+v ok=%v", p, ok)
	}
}
