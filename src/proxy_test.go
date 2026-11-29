package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestProxyForwardsAndRewritesModel 覆盖正常转发: 认证头替换, 上游收到真实模型名,
// 响应里的 model 改回逻辑名, 日志记下用量。(未知模型 / 坏请求体这些路由级错误见 api_http_test.go。)
func TestProxyForwardsAndRewritesModel(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer k" {
			t.Errorf("认证头没替换: %q", got)
		}
		b, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(b, &payload)
		if payload["model"] != "real-1" {
			t.Errorf("上游应收到真实模型名, 实为 %v", payload["model"])
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"real-1","choices":[{"message":{"role":"assistant",`+
			`"content":"pong"}}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
	}))
	defer up.Close()
	app := newTestApp(t, up.URL, GateCfg{}, nil)
	proxy := httptest.NewServer(app)
	defer proxy.Close()
	url := proxy.URL + "/v1/chat/completions"

	status, body := postJSON(t, url, `{"model":"m1","messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusOK {
		t.Fatalf("状态码 %d: %s", status, body)
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	if out["model"] != "m1" {
		t.Fatalf("响应里的 model 应改回逻辑名, 实为 %v", out["model"])
	}
	rec := lastLogRec(t, app)
	if rec.Status != http.StatusOK || rec.Usage == nil || rec.Usage.Total != 5 || rec.Gate != "" {
		t.Fatalf("日志不符: %+v", rec)
	}
	if rec.Req == 0 {
		t.Errorf("日志行应带本进程的请求编号, 得到 %+v", rec)
	}
	// 身份字段: upstream 是 U 键, provider / key 是表键 (设计 §4.11)。
	if rec.Upstream != "u1" || rec.Provider != "p1" || rec.Key != "k1" {
		t.Errorf("日志身份字段不对: upstream=%q provider=%q key=%q", rec.Upstream, rec.Provider, rec.Key)
	}
}

// TestProxyOvershootGrowsConcurrency 覆盖并发满时的超发试探: 起点 1 的上限下面能有两笔
// 同时在飞, 试探成功后上限变成 2。
func TestProxyOvershootGrowsConcurrency(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	inFlight, peak := 0, 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inFlight++
		if inFlight > peak {
			peak = inFlight
		}
		mu.Unlock()
		<-release
		_, _ = io.WriteString(w, `{"model":"real-1","usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
		mu.Lock()
		inFlight--
		mu.Unlock()
	}))
	defer up.Close()
	app := newTestApp(t, up.URL, GateCfg{IntervalMs: 20, SemWaitMs: 2000, QueueWaitMs: 2000}, nil)
	proxy := httptest.NewServer(app)
	defer proxy.Close()
	url := proxy.URL + "/v1/chat/completions"

	var wg sync.WaitGroup
	results := make([]int, 2)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], _ = postJSON(t, url, `{"model":"m1","messages":[]}`)
		}(i)
	}
	// 等到两笔都发出去 (一笔占槽位, 一笔超发), 再放行。
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		p := peak
		mu.Unlock()
		if p >= 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(release)
	wg.Wait()
	for i, st := range results {
		if st != http.StatusOK {
			t.Fatalf("第 %d 笔状态码 %d", i+1, st)
		}
	}
	mu.Lock()
	p := peak
	mu.Unlock()
	if p != 2 {
		t.Fatalf("应有超发 (两笔同时在飞), 实为 %d", p)
	}
	if cap := app.cands["u1"].cap(); cap != 2 {
		t.Fatalf("试探成功后并发上限应为 2, 实为 %d", cap)
	}
}

// TestProxyBusyReturnsSynthetic429 覆盖被挡下而没发出去的情况: 合成 429 说明原因。
func TestProxyBusyReturnsSynthetic429(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		_, _ = io.WriteString(w, `{"model":"real-1","usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer up.Close()
	// 起点上限 1: 第一笔占槽位, 第二笔超发试探, 第三笔既没槽位也不许再试探。
	app := newTestApp(t, up.URL, GateCfg{IntervalMs: 20, SemWaitMs: 100, QueueWaitMs: 100}, nil)
	proxy := httptest.NewServer(app)
	defer proxy.Close()
	url := proxy.URL + "/v1/chat/completions"

	var wg sync.WaitGroup
	statuses := make([]int, 3)
	bodies := make([]string, 3)
	for i := range statuses {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			st, b := postJSON(t, url, `{"model":"m1","messages":[]}`)
			statuses[i], bodies[i] = st, string(b)
		}(i)
	}
	time.Sleep(300 * time.Millisecond) // 让第三笔的等信号量超时
	close(release)
	wg.Wait()

	rejected := 0
	for i, st := range statuses {
		switch st {
		case http.StatusOK:
		case http.StatusTooManyRequests:
			rejected++
			if !strings.Contains(bodies[i], "no candidate") {
				t.Fatalf("被挡下的 429 应说明原因, 实为 %s", bodies[i])
			}
		default:
			t.Fatalf("第 %d 笔状态码异常 %d: %s", i+1, st, bodies[i])
		}
	}
	if rejected != 1 {
		t.Fatalf("应有一笔被闸门挡下, 实为 %d", rejected)
	}
}

// TestProxyQuotaRuleLocksCandidate 覆盖额度限制: 命中规则后该候选被锁 10min,
// 后续请求不再真发 (整条候选链试完给 429)。
func TestProxyQuotaRuleLocksCandidate(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"insufficient balance"}}`)
	}))
	defer up.Close()
	rules := []ErrClass{{Name: lockQuota, Codes: []int{402, 429}, Keywords: []string{"insufficient balance"}}}
	app := newTestApp(t, up.URL, GateCfg{SemWaitMs: 50, QueueWaitMs: 50}, rules)
	proxy := httptest.NewServer(app)
	defer proxy.Close()
	url := proxy.URL + "/v1/chat/completions"

	// 第一笔真发出去: 429 与上游 body 原样透传, 同时该候选被锁。
	status, body := postJSON(t, url, `{"model":"m1","messages":[]}`)
	if status != http.StatusTooManyRequests || !strings.Contains(string(body), "insufficient balance") {
		t.Fatalf("上游 429 应原样透传, 实为 %d %s", status, body)
	}
	locked, _, reason := app.cands["u1"].locked()
	if !locked || reason != lockQuota {
		t.Fatalf("命中额度规则后该候选应被锁: locked=%v reason=%s", locked, reason)
	}

	// 第二笔不再真发: 候选全被锁 → 429 说明是锁而不是上游错误。
	status, body = postJSON(t, url, `{"model":"m1","messages":[]}`)
	if status != http.StatusTooManyRequests || !strings.Contains(string(body), "locked") {
		t.Fatalf("锁内应给带原因的 429, 实为 %d %s", status, body)
	}
	mu.Lock()
	n := calls
	mu.Unlock()
	if n != 1 {
		t.Fatalf("锁内不该真发, 上游被调用 %d 次", n)
	}
}

// TestProxyPerKeyRateLimitLocksGroup 覆盖 ustc 的每 key 限流 (429 + "Rate limit exceeded
// for api_key"): 归额度类, 锁该候选 10min 并透传上游 429; 锁内后续请求直接 429,
// 不再走通用兜底退避到熔断 (配置文件里 ustc 的 quota 规则即这几条文案)。
func TestProxyPerKeyRateLimitLocksGroup(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"Rate limit exceeded for api_key: abc123. Limit type: requests. Current limit: 20, Remaining: 0.","type":"rate_limit_error"}}`)
	}))
	defer up.Close()
	rules := []ErrClass{{Name: lockQuota, Codes: []int{400, 422, 429}, Keywords: []string{
		"budget_exceeded", "Rate limit exceeded for api_key", "Limit type: requests",
	}}}
	app := newTestApp(t, up.URL, GateCfg{IntervalMs: 5, SemWaitMs: 200, QueueWaitMs: 200}, rules)
	proxy := httptest.NewServer(app)
	defer proxy.Close()
	url := proxy.URL + "/v1/chat/completions"

	status, body := postJSON(t, url, `{"model":"m1","messages":[]}`)
	if status != http.StatusTooManyRequests || !strings.Contains(string(body), "Rate limit exceeded") {
		t.Fatalf("应透传上游 429 原文, 实为 %d %s", status, body)
	}
	locked, left, reason := app.cands["u1"].locked()
	if !locked || reason != lockQuota || left < 9*time.Minute {
		t.Fatalf("每 key 限流应锁该候选: locked=%v left=%s reason=%s", locked, left, reason)
	}

	status, body = postJSON(t, url, `{"model":"m1","messages":[]}`)
	if status != http.StatusTooManyRequests || !strings.Contains(string(body), "upstream_locked") {
		t.Fatalf("锁内应给 upstream_locked 的 429, 实为 %d %s", status, body)
	}
	mu.Lock()
	n := calls
	mu.Unlock()
	if n != 1 {
		t.Fatalf("锁内不该真发, 上游被调用 %d 次", n)
	}
}

// TestProxy422QuotaLocksGroup 覆盖非 429 的额度类: 上游回 422 + budget_exceeded,
// 规则里 422 属额度档, 应锁该候选并把 422 原文透传; 锁内后续请求不再真发。
func TestProxy422QuotaLocksGroup(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = io.WriteString(w, `{"error":{"message":"Budget has been exceeded! Max budget: 30.0","type":"budget_exceeded","code":"422"}}`)
	}))
	defer up.Close()
	rules := []ErrClass{{Name: lockQuota, Codes: []int{400, 422, 429}, Keywords: []string{
		"budget_exceeded", "Budget has been exceeded!",
	}}}
	app := newTestApp(t, up.URL, GateCfg{IntervalMs: 5, SemWaitMs: 200, QueueWaitMs: 200}, rules)
	proxy := httptest.NewServer(app)
	defer proxy.Close()
	url := proxy.URL + "/v1/chat/completions"

	// 第一笔: 422 与上游 body 原样透传, 同时该候选被锁。
	status, body := postJSON(t, url, `{"model":"m1","messages":[]}`)
	if status != http.StatusUnprocessableEntity || !strings.Contains(string(body), "Budget has been exceeded") {
		t.Fatalf("上游 422 应原样透传, 实为 %d %s", status, body)
	}
	locked, left, reason := app.cands["u1"].locked()
	if !locked || reason != lockQuota || left < 9*time.Minute {
		t.Fatalf("422 命中额度规则后该候选应被锁: locked=%v left=%s reason=%s", locked, left, reason)
	}

	// 第二笔不再真发: 候选全被锁 → 429 说明是锁而不是上游错误。
	status, body = postJSON(t, url, `{"model":"m1","messages":[]}`)
	if status != http.StatusTooManyRequests || !strings.Contains(string(body), "upstream_locked") {
		t.Fatalf("锁内应给 upstream_locked 的 429, 实为 %d %s", status, body)
	}
	mu.Lock()
	n := calls
	mu.Unlock()
	if n != 1 {
		t.Fatalf("锁内不该真发, 上游被调用 %d 次", n)
	}
}

// TestProxyQuotaLockStaysInGroup 覆盖锁组: `locks.quota` 的组只罩住 m1 的候选, 一组命中
// 额度锁后同调度单元下另一条候选 (m2) 照常真发 (额度锁不撒到组外)。
func TestProxyQuotaLockStaysInGroup(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"real-1"`) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"insufficient balance"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"model":"real-2","usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer up.Close()
	cfg := testConfig(t, up.URL)
	cfg.Providers["p1"].Error = []ErrClass{{Name: lockQuota, Codes: []int{429}, Keywords: []string{"insufficient balance"}}}
	addTestUp(t, cfg, "u2", "p1", "k1", "m2", up.URL, "real-2")
	cfg.Groups = map[string][]string{"m1": {"u1"}, "m2": {"u2"}}
	cfg.Locks = map[string][][]string{"quota": {{"p1(k1)/m1"}}}
	app := appWithGate(t, cfg, GateCfg{IntervalMs: 5, SemWaitMs: 500, QueueWaitMs: 500})

	proxy := httptest.NewServer(app)
	defer proxy.Close()

	// m1 命中额度: 只锁 u1 (组内只有它一条), 这一笔仍把上游 429 透传回去。
	status, body := postJSON(t, proxy.URL+"/v1/chat/completions", `{"model":"m1","messages":[]}`)
	if status != http.StatusTooManyRequests {
		t.Fatalf("m1 应透传上游 429, 实为 %d %s", status, body)
	}
	if locked, _, reason := app.cands["u1"].locked(); !locked || reason != lockQuota {
		t.Fatalf("u1 应被锁: locked=%v reason=%s", locked, reason)
	}
	if locked, _, _ := app.cands["u2"].locked(); locked {
		t.Fatal("组外的 u2 不该被 u1 的额度锁连坐")
	}

	// m2 的候选在组外: 照常真发, 200。
	status, body = postJSON(t, proxy.URL+"/v1/chat/completions", `{"model":"m2","messages":[]}`)
	if status != http.StatusOK {
		t.Fatalf("组外候选应照常发送, 实为 %d %s", status, body)
	}
}

// TestProxyBreakerAfterRepeatedFailures 覆盖通用兜底: 连续失败按序列退避, 第 4 次熔断
// (锁 5min); 退避序列在测试里调小, 让一笔请求内就能走完 4 次。
func TestProxyBreakerAfterRepeatedFailures(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":{"message":"boom"}}`)
	}))
	defer up.Close()
	// 节拍与退避都调小, 让一笔请求内就能走完 4 次失败; 真实配置是 500ms 节拍 + 10/20/30s 退避。
	gate := GateCfg{IntervalMs: 5, SemWaitMs: 50, QueueWaitMs: 200, RetryBackoffMs: []int{5, 10, 15}}
	app := newTestApp(t, up.URL, gate, nil)
	proxy := httptest.NewServer(app)
	defer proxy.Close()
	url := proxy.URL + "/v1/chat/completions"

	// 第一笔: 每次失败后退避再重试同一候选, 第 4 次熔断, 最后透传上游的 500。
	status, body := postJSON(t, url, `{"model":"m1","messages":[]}`)
	if status != http.StatusInternalServerError {
		t.Fatalf("应透传上游 500, 实为 %d %s", status, body)
	}
	mu.Lock()
	n := calls
	mu.Unlock()
	c := app.cands["u1"]
	c.mu.Lock()
	streak := c.gate("real-1").fails
	c.mu.Unlock()
	locked, _, reason := c.locked()
	if !locked || reason != lockBreaker {
		t.Fatalf("连续 4 次失败后应熔断: locked=%v reason=%s calls=%d streak=%d", locked, reason, n, streak)
	}
	if n != 4 {
		t.Fatalf("熔断前应重试到第 4 次, 上游被调用 %d 次", n)
	}

	// 第二笔: 候选在锁内, 不再真发, 给带原因的 429。
	status, body = postJSON(t, url, `{"model":"m1","messages":[]}`)
	if status != http.StatusTooManyRequests || !strings.Contains(string(body), "locked") {
		t.Fatalf("熔断后应给带原因的 429, 实为 %d %s", status, body)
	}
	mu.Lock()
	n = calls
	mu.Unlock()
	if n != 4 {
		t.Fatalf("锁内不该真发, 上游被调用 %d 次", n)
	}
}

// TestProxyBackoffSkipsModel 覆盖退避期间的候选选择: 该候选还在退避时新请求不再进它的
// 模型队列白等 (退避 10/20/30s 比排队预算长), 直接跳过 —— 单候选逻辑名跳过之后没有可发的
// 候选, 于是透传/合成错误, 且不再真发上游 (设计 §5.5.1/§5.5.2)。
func TestProxyBackoffSkipsModel(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":{"message":"boom"}}`)
	}))
	defer up.Close()
	// 退避 10s 远大于排队上限 50ms: 第一笔自己会透传 500 并留下退避。
	app := newTestApp(t, up.URL, GateCfg{SemWaitMs: 50, QueueWaitMs: 50}, nil)
	proxy := httptest.NewServer(app)
	defer proxy.Close()
	url := proxy.URL + "/v1/chat/completions"

	if status, _ := postJSON(t, url, `{"model":"m1","messages":[]}`); status != http.StatusInternalServerError {
		t.Fatalf("第一笔应透传上游 500, 实为 %d", status)
	}
	mu.Lock()
	before := calls
	mu.Unlock()

	status, body := postJSON(t, url, `{"model":"m1","messages":[]}`)
	if status == http.StatusOK {
		t.Fatalf("退避期间不该当成功, 实为 %d %s", status, body)
	}
	if !strings.Contains(string(body), "backing off") {
		t.Fatalf("应说明是退避跳过, 实为 %d %s", status, body)
	}
	mu.Lock()
	after := calls
	mu.Unlock()
	if after != before {
		t.Fatalf("退避期间不该再真发上游: 之前 %d 次, 之后 %d 次", before, after)
	}
	if rec := lastLogRec(t, app); rec.Fallbacks == 0 {
		t.Fatalf("日志应记下跳过 (fallbacks): %+v", rec)
	}
}

// TestProxyConcurrencyClassRetriesSameCandidate 覆盖调研文档 §1.2 第 5 条: 普通请求撞上
// 「并发上限」类错误时, 除了锁掉超发试探, 本笔仍按普通错误走 —— 退避后重试同一候选,
// 而不是立刻换下一个候选 (只有试探撞上才直接换)。
func TestProxyConcurrencyClassRetriesSameCandidate(t *testing.T) {
	var mu sync.Mutex
	badCalls := 0
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		badCalls++
		mu.Unlock()
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w,
			`{"error":{"message":"Max parallel request limit reached","type":"throttling_error","code":"429"}}`)
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w,
			`{"model":"real-2","usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer good.Close()

	cfg := &Config{}
	addTestUp(t, cfg, "bad", "bad", "k1", "real-1", bad.URL, "real-1")
	addTestUp(t, cfg, "good", "good", "k2", "real-2", good.URL, "real-2")
	cfg.Providers["bad"].Error = []ErrClass{
		{Name: lockConcurrency, Codes: []int{429}, Keywords: []string{"max parallel"}},
	}
	cfg.Groups = map[string][]string{"m1": {"bad", "good"}}
	// 退避序列调小, 让一笔请求内走完 4 次失败并熔断。
	app := appWithGate(t, cfg, GateCfg{IntervalMs: 5, SemWaitMs: 50, QueueWaitMs: 200, RetryBackoffMs: []int{5, 10, 15}})

	proxy := httptest.NewServer(app)
	defer proxy.Close()

	status, body := postJSON(t, proxy.URL+"/v1/chat/completions", `{"model":"m1","messages":[]}`)
	if status != http.StatusOK {
		t.Fatalf("应由第二个候选服务, 实为 %d %s", status, body)
	}
	mu.Lock()
	n := badCalls
	mu.Unlock()
	if n != 4 {
		t.Fatalf("普通请求撞并发上限应退避重试同一候选到熔断 (4 次), 实为 %d 次", n)
	}
	// 并发类命中要锁掉超发试探。
	cd := app.cands["bad"]
	cd.mu.Lock()
	concLocked := cd.concLock
	cd.mu.Unlock()
	if !concLocked {
		t.Fatal("命中并发类应锁掉超发试探")
	}
	rec := lastLogRec(t, app)
	if rec.Upstream != "good" || rec.Fallbacks < 1 {
		t.Fatalf("日志应记最终由 good 服务且有 fallback: %+v", rec)
	}
}

// TestUnclassifiedErrorIsLogged 覆盖调研文档 §1.2 第 5 条的后半句: 规则表没覆盖到的报错
// 要留下可核对的样本 (上游 + 状态码 + body 片段), 便于按真实文案补规则。
func TestUnclassifiedErrorIsLogged(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"message":"engine overloaded, retry later"}}`)
	}))
	defer up.Close()

	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	// 只有额度规则, 这条 503 落不进任何类 -> 走通用兜底并留样本。
	rules := []ErrClass{{Name: lockQuota, Codes: []int{402}, Keywords: []string{"insufficient"}}}
	app := newTestApp(t, up.URL, GateCfg{IntervalMs: 5, SemWaitMs: 50, QueueWaitMs: 200,
		RetryBackoffMs: []int{5, 10, 15}}, rules)
	proxy := httptest.NewServer(app)
	defer proxy.Close()

	status, _ := postJSON(t, proxy.URL+"/v1/chat/completions", `{"model":"m1","messages":[]}`)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("应透传上游 503, 实为 %d", status)
	}
	out := buf.String()
	if !strings.Contains(out, "unclassified upstream error") ||
		!strings.Contains(out, "upstream=u1") ||
		!strings.Contains(out, "engine overloaded") {
		t.Fatalf("未分类样本没写进服务日志: %s", out)
	}
}

// TestPassthroughErrBodyAndHeadersInLog 核对真实上游出错时, 原始响应体 (截断) 与全部
// 响应头落进请求日志 (err_body / err_headers), 供排查额度重置时间; 锁内跳过的候选
// 没有响应内容, 不产生这两个字段。
func TestPassthroughErrBodyAndHeadersInLog(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "37")
		w.Header().Set("X-RateLimit-Reset", "6m0s")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"Insufficient Balance","type":"insufficient"}}`)
	}))
	defer up.Close()
	rules := []ErrClass{{Name: lockQuota, Codes: []int{402}, Keywords: []string{"insufficient"}}}
	app := newTestApp(t, up.URL, GateCfg{IntervalMs: 5, SemWaitMs: 50, QueueWaitMs: 200,
		RetryBackoffMs: []int{5, 10, 15}}, rules)
	proxy := httptest.NewServer(app)
	defer proxy.Close()

	status, _ := postJSON(t, proxy.URL+"/v1/chat/completions", `{"model":"m1","messages":[]}`)
	if status != http.StatusTooManyRequests {
		t.Fatalf("应透传 429, 实为 %d", status)
	}
	rec := waitLogRec(t, app, 2*time.Second)
	if want := `{"error":{"message":"Insufficient Balance","type":"insufficient"}}`; rec.ErrBody != want {
		t.Errorf("err_body 应为上游响应体原文:\n得到 %q\n期望 %q", rec.ErrBody, want)
	}
	hdr := http.Header(rec.ErrHeaders)
	if rec.ErrHeaders == nil || hdr.Get("Retry-After") != "37" ||
		hdr.Get("X-RateLimit-Reset") != "6m0s" {
		t.Errorf("err_headers 应含上游响应头: %v", rec.ErrHeaders)
	}
}

// TestUpstreamErrorLoggedEvenWhenFallbackSucceeds 覆盖: 首候选真实返回额度错误时,
// 即使第二候选兜底成功, 这笔上游错误也要留痕 (err_body / err_headers / class=quota),
// 供排查额度限制与到期时间 —— 这是「上游真实请求错误如实记录」的核心行为。
func TestUpstreamErrorLoggedEvenWhenFallbackSucceeds(t *testing.T) {
	q := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "37")
		w.Header().Set("X-RateLimit-Reset", "6m0s")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"Budget has been exceeded! Current cost: 100.0, Max budget: 100.0","type":"budget_exceeded"}}`)
	}))
	defer q.Close()
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"ok","object":"chat.completion","choices":[]}`)
	}))
	defer ok.Close()

	cfg := &Config{}
	addTestUp(t, cfg, "quota", "quota", "k1", "r1", q.URL, "r1")
	addTestUp(t, cfg, "ok", "ok", "k2", "r2", ok.URL, "r2")
	cfg.Providers["quota"].Error = []ErrClass{{Name: lockQuota, Codes: []int{429}, Keywords: []string{"budget"}}}
	cfg.Groups = map[string][]string{"m1": {"quota", "ok"}}
	app := appWithGate(t, cfg, GateCfg{IntervalMs: 5, SemWaitMs: 50, QueueWaitMs: 200,
		RetryBackoffMs: []int{5, 10, 15}})
	proxy := httptest.NewServer(app)
	defer proxy.Close()

	status, _ := postJSON(t, proxy.URL+"/v1/chat/completions", `{"model":"m1","messages":[]}`)
	if status != http.StatusOK {
		t.Fatalf("第二候选应兜底成功, 实为 %d", status)
	}
	// 轮询扫全部日志, 找 quota 错误行与成功行各一条。
	var errRec, okRec *logRec
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, rr := range readAllLog(app) {
			switch {
			case rr.Status == http.StatusTooManyRequests && rr.Class == "quota" && rr.ErrBody != "":
				errRec = &rr
			case rr.Status == http.StatusOK && rr.Upstream == "ok":
				okRec = &rr
			}
		}
		if errRec != nil && okRec != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if errRec == nil {
		t.Fatal("兜底成功后, quota 上游的错误没落进请求日志")
	}
	if !strings.Contains(errRec.ErrBody, "Budget has been exceeded!") {
		t.Errorf("err_body 应为上游响应体原文: %q", errRec.ErrBody)
	}
	hdr := http.Header(errRec.ErrHeaders)
	if hdr.Get("Retry-After") != "37" || hdr.Get("X-RateLimit-Reset") != "6m0s" {
		t.Errorf("err_headers 应含上游响应头: %v", errRec.ErrHeaders)
	}
	if okRec == nil {
		t.Fatal("兜底成功的日志行缺失")
	}
	if errRec.Req != okRec.Req {
		t.Errorf("两行应属于同一笔请求 (req=%d vs %d)", errRec.Req, okRec.Req)
	}
	if errRec.Provider != "quota" || errRec.Key != "k1" {
		t.Errorf("错误行的身份字段不对: provider=%q key=%q", errRec.Provider, errRec.Key)
	}
}

// TestProxyBreakerIsPerCandidate 覆盖熔断的粒度: 同一调度单元下一条候选连错熔断后,
// 只跳过它, 另一条候选 (另一个真实模型) 照常真发并成功。
func TestProxyBreakerIsPerCandidate(t *testing.T) {
	var mu sync.Mutex
	var sent []string // 每次真发带上请求里的 model, 用来核对谁被发过
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(b, &req)
		mu.Lock()
		sent = append(sent, req.Model)
		mu.Unlock()
		if req.Model == "bad-1" {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"message":"boom"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"hi"}}],"usage":{"total_tokens":1}}`)
	}))
	defer up.Close()

	cfg := testConfig(t, up.URL)
	addTestUp(t, cfg, "good", "p1", "k1", "m2", up.URL, "good-1")
	cfg.Models["m1"].Name = "bad-1"
	cfg.Groups = map[string][]string{"m1": {"u1"}, "m2": {"good"}}
	app := appWithGate(t, cfg, GateCfg{IntervalMs: 5, SemWaitMs: 50, QueueWaitMs: 200, RetryBackoffMs: []int{5, 10, 15}})

	proxy := httptest.NewServer(app)
	defer proxy.Close()
	url := proxy.URL + "/v1/chat/completions"

	// m1: 一笔内重试 4 次全败 -> 熔断只锁 u1。
	if status, body := postJSON(t, url, `{"model":"m1","messages":[]}`); status != http.StatusInternalServerError {
		t.Fatalf("应透传上游 500, 实为 %d %s", status, body)
	}
	if locked, _, reason := app.cands["u1"].locked(); !locked || reason != lockBreaker {
		t.Fatalf("bad-1 连错 4 次后该熔断: locked=%v reason=%s", locked, reason)
	}
	if locked, _, _ := app.cands["good"].locked(); locked {
		t.Fatal("同调度单元下另一条候选不该被锁")
	}

	// m2 照常真发 (上游里出现 good-1 的请求), 并拿到 200。
	status, body := postJSON(t, url, `{"model":"m2","messages":[]}`)
	if status != http.StatusOK {
		t.Fatalf("健康的另一条候选该照常成功, 实为 %d %s", status, body)
	}
	// m1 再打一次: 锁内不真发, 给带原因的 429。
	status, body = postJSON(t, url, `{"model":"m1","messages":[]}`)
	if status != http.StatusTooManyRequests || !strings.Contains(string(body), "locked") {
		t.Fatalf("熔断后该给带原因的 429, 实为 %d %s", status, body)
	}
	mu.Lock()
	got := strings.Join(sent, ",")
	mu.Unlock()
	if !strings.Contains(got, "good-1") {
		t.Fatalf("健康候选应真发出去, 实际发过: %s", got)
	}
	if strings.Count(got, "bad-1") != 4 {
		t.Fatalf("熔断前应只重试 4 次, 之后不再真发, 实际发过: %s", got)
	}
}

// TestProxyModelQueueDoesNotBlockSiblings 覆盖两层队列的核心目的: 一条候选退避时,
// 同一调度单元下另一条候选的请求照常发出去, 不为它多等。
func TestProxyModelQueueDoesNotBlockSiblings(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(b, &req)
		if req.Model == "bad-1" {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"message":"boom"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"hi"}}]}`)
	}))
	defer up.Close()

	cfg := testConfig(t, up.URL)
	addTestUp(t, cfg, "good", "p1", "k1", "m2", up.URL, "good-1")
	cfg.Models["m1"].Name = "bad-1"
	cfg.Groups = map[string][]string{"a-bad": {"u1"}, "b-good": {"good"}}
	// 退避 10s (缺省序列第一档) 远大于这里的排队预算: 若第二笔仍被退避压住, 必然超时。
	app := appWithGate(t, cfg, GateCfg{IntervalMs: 5, SemWaitMs: 50, QueueWaitMs: 200})

	proxy := httptest.NewServer(app)
	defer proxy.Close()
	url := proxy.URL + "/v1/chat/completions"

	// 第一笔把 bad-1 打进退避 (一笔内重试多次, 第 1 次失败就暂停 10s)。
	if status, _ := postJSON(t, url, `{"model":"a-bad","messages":[]}`); status != http.StatusInternalServerError {
		t.Fatalf("第一笔应透传上游 500, 实为 %d", status)
	}
	if paused, left := app.cands["u1"].paused("bad-1"); !paused || left < 5*time.Second {
		t.Fatalf("bad-1 应进入退避: paused=%v left=%s", paused, left)
	}

	// 第二笔打同单元的好候选: 必须立刻成功 (退避不可见)。
	start := time.Now()
	status, body := postJSON(t, url, `{"model":"b-good","messages":[]}`)
	el := time.Since(start)
	if status != http.StatusOK {
		t.Fatalf("同单元健康候选应照常成功, 实为 %d %s", status, body)
	}
	if el > 150*time.Millisecond {
		t.Fatalf("健康候选不该为别条候选的退避多等, 实耗 %s", el)
	}
}

// 低性能豁免名单 (v1 的 lowperf_exempt): 按层级前缀引用, 加载后能判定候选是否被豁免。
func TestLoadConfigLowPerfExempt(t *testing.T) {
	body := strings.Replace(v1Base, `"groups": {"g1": ["u1"]}`,
		`"groups": {"g1": ["u1"]}, "lowperf_exempt": [" model:m1 ", "upstream:u1"]`, 1)
	c := mustLoadV1(t, body)
	if got := c.LowPerfExempt; len(got) != 2 {
		t.Fatalf("豁免名单应保留两条, 实为 %#v", got)
	}
	if !c.lowPerfExempt("u1") {
		t.Fatalf("命中 model:m1 / upstream:u1 的候选应被豁免")
	}
}

// 低吞吐相对门槛 (扁平顶层键 lowperf_rel_max): 原样读入并透传到 GateCfg。
func TestLoadConfigLowPerfRelMax(t *testing.T) {
	body := strings.Replace(v1Base, `"groups": {"g1": ["u1"]}`,
		`"groups": {"g1": ["u1"]}, "lowperf_rel_max": 0.35`, 1)
	cfg := mustLoadV1(t, body)
	if cfg.LowPerfRelMax != 0.35 || cfg.gate().LowPerfRelMax != 0.35 {
		t.Fatalf("lowperf_rel_max 应透传 0.35, 得到 %v / %v", cfg.LowPerfRelMax, cfg.gate().LowPerfRelMax)
	}
}

// 旧配置格式 (upstreams[] 带 id / base_url / models) 不再被接受: 顶层键形状变了,
// 加载时必须报错并提示 (设计 §9: 旧配置由迁移工具改写, 运行时不读)。
func TestLoadConfigRejectsLegacyShape(t *testing.T) {
	p := filepath.Join(t.TempDir(), "legacy.json")
	if err := os.WriteFile(p, []byte(`{"upstreams": [{"id": "u1", "base_url": "http://x"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfigOpt(p, true); err == nil {
		t.Fatal("旧格式 upstreams 数组应被拒绝")
	}
}
