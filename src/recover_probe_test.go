// recover_probe_test.go: 锁恢复探测 —— 轮询触发 / 通过解锁 / 失败留在恢复态 / 探测自身错误.

package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeProbeUp 是假上游: 记录收到的请求路径与请求体, 按配置的状态码回。
type fakeProbeUp struct {
	mu     sync.Mutex
	status int
	hits   []string
	paths  []string
}

func (f *fakeProbeUp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.hits = append(f.hits, string(b))
	f.paths = append(f.paths, r.URL.Path)
	f.mu.Unlock()
	w.WriteHeader(f.status)
	w.Write([]byte(`{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"p"},"finish_reason":"stop"}]}`))
}

func (f *fakeProbeUp) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.hits)
}

func (f *fakeProbeUp) first() (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.hits) == 0 {
		return "", false
	}
	return f.hits[0], true
}

// firstPath 返回第一笔请求落到的上游路径 (探测应走锁记录的那条)。
func (f *fakeProbeUp) firstPath() (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.paths) == 0 {
		return "", false
	}
	return f.paths[0], true
}

// recoverCfg 造一个指向假上游、开启了恢复探测的单候选配置 (逻辑名 m1 -> u1/real-1)。
func recoverCfg(t *testing.T, srvURL string, on bool) *Config {
	t.Helper()
	cfg := testConfig(t, srvURL)
	cfg.ProbeEnabled = &on
	return cfg
}

// recoverApp 起一个指向假上游、开启了恢复探测的单候选 App。
func recoverApp(t *testing.T, status int) (*App, *fakeProbeUp, *httptest.Server) {
	t.Helper()
	up := &fakeProbeUp{status: status}
	srv := httptest.NewServer(up)
	t.Cleanup(srv.Close)
	app := appWithGate(t, recoverCfg(t, srv.URL, true), GateCfg{})
	return app, up, srv
}

// waitUp 轮询假上游直到收到 ≥n 笔 (超时失败)。
func waitUp(t *testing.T, up *fakeProbeUp, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if up.count() >= n {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等不到假上游收到 %d 笔请求 (实际 %d)", n, up.count())
}

// waitProbeSettled 等该锁种的探测结算 (probing 复位), 超时失败。
func waitProbeSettled(t *testing.T, c *cand, kind string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !probingOf(c, kind) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s: 探测应已结算", kind)
}

// --- 门控单元: 恢复态语义 ---

func TestRecoverProbeableCategories(t *testing.T) {
	for _, r := range []string{lockQuota, lockRate, lockBreaker, lowPerfReason} {
		if !recoverProbeable(r) {
			t.Fatalf("%s 应可恢复探测", r)
		}
	}
	for _, r := range []string{lockConcurrency, lockBackoff, ""} {
		if recoverProbeable(r) {
			t.Fatalf("%q 不应可恢复探测", r)
		}
	}
}

func TestRecoveryLockedSemantics(t *testing.T) {
	c := newTestCand()
	c.recoverProbe = true
	c.lockKind(lockBreaker, lockBreaker, time.Minute, "")
	if locked, _, _ := c.locked(); !locked {
		t.Fatal("活跃锁应锁定")
	}
	// 到期但仍处恢复态: 仍锁定; 关闭探测则到期即放行。
	c.mu.Lock()
	c.locks[lockBreaker] = lockState{reason: lockBreaker, until: time.Now().Add(-time.Second), recover: true}
	c.mu.Unlock()
	if locked, _, _ := c.locked(); !locked {
		t.Fatal("恢复态应仍锁定")
	}
	c.recoverProbe = false
	c.denyRecovery() // 关闭探测 = 清掉恢复态 (热加载路径)
	if locked, _, _ := c.locked(); locked {
		t.Fatal("关闭探测时到期锁应放行")
	}
}

func TestRecoveryClaimDedupAndSettle(t *testing.T) {
	c := newTestCand()
	c.recoverProbe = true
	c.mu.Lock()
	c.locks[lockBreaker] = lockState{reason: lockBreaker, until: time.Now().Add(-time.Second)}
	c.mu.Unlock()

	r, claimed := c.claimRecovery(time.Now())
	if !claimed {
		t.Fatal("到期可探测锁应能认领")
	}
	if _, again := c.claimRecovery(time.Now()); again {
		t.Fatal("已在探测时不应重复认领")
	}
	// 通过解锁
	c.settleRecovery(r, true, GateCfg{})
	if locked, _, _ := c.locked(); locked {
		t.Fatal("探测通过后应解锁")
	}
}

// 探测失败: 锁留在恢复态 (仍挡路, 剩余 0), 只复位探测在飞并记下再探时刻 —— 不落成倒计时锁;
// 再探时刻到之前轮询不会再认领, 到点才再探。
func TestRecoveryFailStaysRecovering(t *testing.T) {
	c := newTestCand()
	c.recoverProbe = true
	c.mu.Lock()
	c.locks[lockBreaker] = lockState{reason: lockBreaker, until: time.Now().Add(-time.Minute)}
	c.mu.Unlock()

	r, claimed := c.claimRecovery(time.Now())
	if !claimed {
		t.Fatal("应能认领")
	}
	c.settleRecovery(r, false, GateCfg{BreakerLockMs: 5000})
	locked, left, reason := c.locked()
	if !locked || reason != lockBreaker || left != 0 {
		t.Fatalf("失败后应留在恢复态挡路且剩余 0: locked=%v reason=%s left=%v", locked, reason, left)
	}
	if _, again := c.claimRecovery(time.Now()); again {
		t.Fatal("再探时刻未到不应再认领")
	}
	// 再探时刻推早到过去: 可以再认领一轮。
	c.mu.Lock()
	l := c.locks[lockBreaker]
	l.nextProbeAt = time.Now().Add(-time.Second)
	c.locks[lockBreaker] = l
	c.mu.Unlock()
	r2, claimed2 := c.claimRecovery(time.Now())
	if !claimed2 || r2.kind != lockBreaker {
		t.Fatalf("到再探时刻应能再认领: claimed=%v kind=%s", claimed2, r2.kind)
	}
	c.settleRecovery(r2, true, GateCfg{})
	if locked, _, _ := c.locked(); locked {
		t.Fatal("通过后应解锁")
	}
}

// 组锁: 只有触发成员认领探测, 组内其它成员不自己探; 通过后整组一起解锁。
func TestRecoveryGroupLockSemantics(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1/v1")
	addTestUp(t, cfg, "u2", "p1", "k1", "m2", "http://127.0.0.1:1/v1", "real-2")
	cfg.Groups = map[string][]string{"m1": {"u1", "u2"}}
	cfg.Locks = map[string][][]string{"quota": {{"p1(k1)/*"}}}
	on := true
	cfg.ProbeEnabled = &on
	app := appWithGate(t, cfg, GateCfg{})
	c1, c2 := app.cands["u1"], app.cands["u2"]
	app.addLock(c1, lockQuota, time.Minute, "")
	if locked, _, reason := c1.locked(); !locked || reason != lockQuota {
		t.Fatalf("触发成员该在额度锁内: locked=%v reason=%s", locked, reason)
	}
	if locked, _, reason := c2.locked(); !locked || reason != lockQuota {
		t.Fatalf("组内其它成员该同时被锁: locked=%v reason=%s", locked, reason)
	}
	// 把触发成员的锁置为已到期 (待恢复), 认领一笔探测并用成功结算。
	c1.mu.Lock()
	l := c1.locks[lockQuota]
	l.until = time.Now().Add(-time.Second)
	c1.locks[lockQuota] = l
	c1.mu.Unlock()
	if _, claimed := c2.claimRecovery(time.Now()); claimed {
		t.Fatal("组内非触发成员不该自己认领探测")
	}
	r, claimed := c1.claimRecovery(time.Now())
	if !claimed || r.kind != lockQuota {
		t.Fatalf("组锁应认领且锁种为 quota (claimed=%v kind=%s)", claimed, r.kind)
	}
	if _, again := c1.claimRecovery(time.Now()); again {
		t.Fatal("组锁探测不应重复")
	}
	app.settleAndFollow(c1, r, true, app.gateSnap())
	if locked, _, _ := c1.locked(); locked {
		t.Fatal("组锁通过后触发成员应解锁")
	}
	if locked, _, _ := c2.locked(); locked {
		t.Fatal("组锁通过后整组应一起解锁")
	}
}

// --- 集成: 轮询到点自动探测 (测试直接调 pollProbes, 不依赖真实 ticker) ---

// pollExpired 等到锁到期后调一次轮询 (模拟轮询到点); 测试不猜 ticker 的时间。
func pollExpired(t *testing.T, app *App, wait time.Duration) {
	t.Helper()
	time.Sleep(wait)
	app.pollProbes()
}

func TestProbePollUnlocks(t *testing.T) {
	app, up, _ := recoverApp(t, http.StatusOK)
	app.addLock(app.cands["u1"], lockBreaker, 80*time.Millisecond, "")
	// 锁还没到期: 轮询不该发探测。
	app.pollProbes()
	time.Sleep(20 * time.Millisecond)
	if up.count() != 0 {
		t.Fatalf("锁未到期不该发探测, 收到 %d", up.count())
	}
	pollExpired(t, app, 100*time.Millisecond)
	waitUp(t, up, 1)
	body, ok := up.first()
	if !ok || !strings.Contains(body, `"real-1"`) {
		t.Fatalf("探测应带真实模型名: %s (ok=%v)", body, ok)
	}
	if locked, _, _ := app.cands["u1"].locked(); locked {
		t.Fatal("探测通过后应解锁")
	}
	// 解锁后锁记录要清掉: 残留的零值记录会让轮询把它当成「到期该探」的锁反复探测。
	app.pollProbes()
	time.Sleep(80 * time.Millisecond)
	if up.count() != 1 {
		t.Fatalf("解锁后不该再发探测, 共 %d 笔", up.count())
	}
}

// 探测失败留在恢复态 (仍挡路, 剩余 0), 再探时刻到之前轮询不再发; 到点后重轮询才再探。
func TestProbePollFailureStaysRecovering(t *testing.T) {
	app, up, _ := recoverApp(t, http.StatusTooManyRequests)
	app.addLock(app.cands["u1"], lockBreaker, 20*time.Millisecond, "")
	pollExpired(t, app, 60*time.Millisecond)
	waitUp(t, up, 1)
	waitProbeSettled(t, app.cands["u1"], lockBreaker)
	locked, left, reason := app.cands["u1"].locked()
	if !locked || reason != lockBreaker || left != 0 {
		t.Fatalf("失败后应留在恢复态挡路且剩余 0: locked=%v reason=%s left=%v", locked, reason, left)
	}
	pollExpired(t, app, 80*time.Millisecond)
	if up.count() != 1 {
		t.Fatalf("再探时刻未到不该再发探测, 共 %d 笔", up.count())
	}
}

// 探测路径与请求体跟随触发锁的请求: chat 锁走 /chat/completions + 对话体 (缺省),
// responses 锁走 /responses + responses 体。
func TestRecoveryProbeFollowsLockPath(t *testing.T) {
	for _, tc := range []struct {
		name     string
		path     string // 触发锁的路径 (空 = 未记录, 兜底 chat)
		url      string
		bodyWant string // 探测体应含的字段
		bodyMiss string // 探测体不应含的字段
	}{
		{"chat-default", "", "/chat/completions", `"messages"`, `"input"`},
		{"responses", upstreamPathResponses, "/responses", `"input"`, `"messages"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, up, _ := recoverApp(t, http.StatusOK)
			app.addLock(app.cands["u1"], lockBreaker, 20*time.Millisecond, tc.path)
			pollExpired(t, app, 60*time.Millisecond)
			waitUp(t, up, 1)
			body, _ := up.first()
			if !strings.Contains(body, tc.bodyWant) || strings.Contains(body, tc.bodyMiss) {
				t.Fatalf("探测体应含 %s 且不含 %s: %s", tc.bodyWant, tc.bodyMiss, body)
			}
			got, _ := up.firstPath()
			if got != tc.url {
				t.Fatalf("探测应走 %s, 实际 %s", tc.url, got)
			}
			if locked, _, _ := app.cands["u1"].locked(); locked {
				t.Fatal("探测通过后应解锁")
			}
		})
	}
}

// 探测路径随锁落盘: 重启恢复锁后 (轮询到点) 仍沿同一条路径探测。
func TestRecoveryProbePathPersistsAcrossRestart(t *testing.T) {
	up := &fakeProbeUp{status: http.StatusOK}
	srv := httptest.NewServer(up)
	t.Cleanup(srv.Close)
	cfg := recoverCfg(t, srv.URL, true)
	cfg.LogPath = filepath.Join(t.TempDir(), "requests.jsonl")
	prepareTest(t, cfg)
	first, err := newApp(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if first.logW != nil {
			first.logW.Close()
		}
	})
	// responses 路径上的失败触发锁 (带 path 落盘), 锁到期前先重启, 让恢复走 loadGateState。
	first.addLock(first.cands["u1"], lockBreaker, 400*time.Millisecond, upstreamPathResponses)

	second, err := newApp(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if second.logW != nil {
			second.logW.Close()
		}
	})
	// 恢复出来的锁到期后由轮询接住, 探测应沿用落盘的 /responses。
	pollExpired(t, second, 500*time.Millisecond)
	waitUp(t, up, 1)
	body, _ := up.first()
	if !strings.Contains(body, `"input"`) {
		t.Fatalf("重启后探测应带 responses 体: %s", body)
	}
	got, _ := up.firstPath()
	if got != "/responses" {
		t.Fatalf("重启后探测应走 /responses, 实际 %s", got)
	}
}

func TestRecoveryDisabledNoProbe(t *testing.T) {
	up := &fakeProbeUp{status: http.StatusOK}
	srv := httptest.NewServer(up)
	t.Cleanup(srv.Close)
	app := appWithGate(t, recoverCfg(t, srv.URL, false), GateCfg{})
	app.addLock(app.cands["u1"], lockBreaker, 20*time.Millisecond, "")
	pollExpired(t, app, 60*time.Millisecond) // 关着探测, 轮询也不该发
	if up.count() != 0 {
		t.Fatalf("关闭探测时不应发探测, 收到 %d", up.count())
	}
	if locked, _, _ := app.cands["u1"].locked(); locked {
		t.Fatal("关闭探测时到期锁应放行")
	}
}

// slowCountUp 是带可选响应延迟与调用计数的假上游 (探测用): 慢到超过 TTFB 阈值时,
// 低性能锁的恢复探测应判定为「性能未恢复」而重锁。
type slowCountUp struct {
	mu     sync.Mutex
	n      int
	delay  time.Duration
	status int
}

func (f *slowCountUp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.n++
	d := f.delay
	f.mu.Unlock()
	if d > 0 {
		time.Sleep(d)
	}
	w.WriteHeader(f.status)
	_, _ = w.Write([]byte(`{"choices":[]}`))
}

func (f *slowCountUp) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n
}

func (f *slowCountUp) setDelay(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delay = d
}

func waitHits(t *testing.T, up *slowCountUp, n int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if up.count() >= n {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等不到假上游收到 %d 笔请求 (实际 %d)", n, up.count())
}

func waitUnlocked(t *testing.T, c *cand, label string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if locked, _, _ := c.locked(); !locked {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: 应已解锁", label)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// 低性能锁的恢复探测带 TTFB 门槛: 探测 200 但首字节时延超过 lowperf_ttfb_max 时
// 判定性能未恢复, 按失败重锁 —— 不给「放行一笔又锁上」的周期抖动留口子。
func TestRecoveryLowperfProbeTTFBGate(t *testing.T) {
	up := &slowCountUp{status: http.StatusOK, delay: 200 * time.Millisecond}
	srv := httptest.NewServer(up)
	t.Cleanup(srv.Close)
	// 探测 TTFB 门槛 100ms, 探测慢 200ms; 再探间隔调小, 让第二轮快点来。
	app := appWithGate(t, recoverCfg(t, srv.URL, true), GateCfg{LowPerfTtfbMaxMs: 100, LowPerfLockMs: 150})
	app.addLock(app.cands["u1"], lockLowPerf, 150*time.Millisecond, "")

	// 第一轮探测: 200 但 TTFB 超限 -> 保持锁住 (留在恢复态)。
	pollExpired(t, app, 200*time.Millisecond)
	waitHits(t, up, 1)
	waitProbeSettled(t, app.cands["u1"], lockLowPerf)
	if locked, _, reason := app.cands["u1"].locked(); !locked || reason != lowPerfReason {
		t.Fatalf("探测 TTFB 超限后应保持低性能锁: locked=%v reason=%s", locked, reason)
	}

	// 上游变快: 过了再探间隔后的下一轮探测 TTFB 达标 -> 解锁。
	up.setDelay(0)
	pollExpired(t, app, 200*time.Millisecond)
	waitHits(t, up, 2)
	waitUnlocked(t, app.cands["u1"], "TTFB 达标后")
}

// 熔断锁不受 TTFB 门槛影响: 恢复探测只看可达性, 200 即解锁 (慢不算坏)。
func TestRecoveryBreakerProbeIgnoresTTFBGate(t *testing.T) {
	up := &slowCountUp{status: http.StatusOK, delay: 200 * time.Millisecond}
	srv := httptest.NewServer(up)
	t.Cleanup(srv.Close)
	app := appWithGate(t, recoverCfg(t, srv.URL, true), GateCfg{LowPerfTtfbMaxMs: 100, BreakerLockMs: 150})
	app.addLock(app.cands["u1"], lockBreaker, 150*time.Millisecond, "")
	pollExpired(t, app, 200*time.Millisecond)
	waitHits(t, up, 1)
	waitUnlocked(t, app.cands["u1"], "熔断锁 200 即解锁 (不看 TTFB)")
}

// --- 探测请求自身的错误: 整体超时 / 读体失败 / panic 兜底 ---

// probingOf 读该候选某锁种此刻的 probing 标记 (断言"探测已结算"用)。
func probingOf(c *cand, kind string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.locks[kind].probing
}

// recoverAppWithTimeout 起一个探测整体时限很短的 App: response_header_sec 同时是
// transport 等头时限与探测整体时限 (建连 + 等头 + 读体)。
func recoverAppWithTimeout(t *testing.T, srvURL string, sec float64) *App {
	t.Helper()
	cfg := recoverCfg(t, srvURL, true)
	cfg.ResponseHeaderSec = sec
	cfg.StreamIdleSec = 5 // 非零: 别让夹具统一覆盖超时 (要的就是短等头)
	return appWithGate(t, cfg, GateCfg{})
}

// 探测整体超时 (上游迟迟不回响应头): 按失败结算 —— 锁留在恢复态挡路, probing 复位,
// 等再探时刻到点由轮询再探。
func TestRecoveryProbeTimeoutSettles(t *testing.T) {
	up := &slowCountUp{status: http.StatusOK, delay: 400 * time.Millisecond}
	srv := httptest.NewServer(up)
	t.Cleanup(srv.Close)
	app := recoverAppWithTimeout(t, srv.URL, 0.1) // 100ms

	app.addLock(app.cands["u1"], lockBreaker, 20*time.Millisecond, "")
	pollExpired(t, app, 60*time.Millisecond)
	waitHits(t, up, 1)
	waitProbeSettled(t, app.cands["u1"], lockBreaker)
	locked, left, reason := app.cands["u1"].locked()
	if !locked || reason != lockBreaker || left != 0 {
		t.Fatalf("探测超时后应留在恢复态挡路且剩余 0: locked=%v reason=%s left=%v", locked, reason, left)
	}
}

// 探测读体失败 (200 头 + 截断体, 没有整体超时参与): 按失败结算, 不当成可达。
func TestRecoveryProbeBodyReadFailSettles(t *testing.T) {
	// 声明比实际写出更长的 Content-Length, 客户端读体会得到 unexpected EOF。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"x"}`))
	}))
	t.Cleanup(srv.Close)
	app := recoverAppWithTimeout(t, srv.URL, 5)

	app.addLock(app.cands["u1"], lockBreaker, 20*time.Millisecond, "")
	pollExpired(t, app, 60*time.Millisecond)
	waitProbeSettled(t, app.cands["u1"], lockBreaker)
	locked, left, reason := app.cands["u1"].locked()
	if !locked || reason != lockBreaker || left != 0 {
		t.Fatalf("读体失败后应留在恢复态挡路且剩余 0: locked=%v reason=%s left=%v", locked, reason, left)
	}
}

// 探测链路 panic 时同样走到唯一结算出口: probing 复位, 锁留在恢复态 (不会因为标记残留
// 把候选永久锁死)。
func TestRecoveryProbePanicSettles(t *testing.T) {
	app, _, _ := recoverApp(t, http.StatusOK)
	// 摘掉 transport, 让 RoundTrip 触发空指针 panic, 落在 runRecovery 的兜底里。
	app.mu.Lock()
	app.transport = nil
	app.mu.Unlock()
	app.addLock(app.cands["u1"], lockBreaker, 20*time.Millisecond, "")
	pollExpired(t, app, 60*time.Millisecond)
	waitProbeSettled(t, app.cands["u1"], lockBreaker)
	locked, left, reason := app.cands["u1"].locked()
	if !locked || reason != lockBreaker || left != 0 {
		t.Fatalf("panic 兜底后应留在恢复态挡路且剩余 0: locked=%v reason=%s left=%v", locked, reason, left)
	}
}

// --- 集成: 真实请求不参与探测触发 ---

func TestRequestDoesNotTriggerProbe(t *testing.T) {
	app, up, _ := recoverApp(t, http.StatusOK)
	proxy := httptest.NewServer(app)
	t.Cleanup(proxy.Close)

	// 把 u1 手工置为恢复中 (仍锁定, 待探测通过)。
	c := app.cands["u1"]
	c.mu.Lock()
	c.locks[lockBreaker] = lockState{reason: lockBreaker, until: time.Now().Add(-time.Minute), recover: true}
	c.mu.Unlock()

	code, _ := postJSON(t, proxy.URL+"/v1/chat/completions",
		`{"model":"m1","messages":[{"role":"user","content":"hi"}]}`)
	if code != http.StatusTooManyRequests {
		t.Fatalf("命中恢复态的真实请求应按锁定回 429, 得到 %d", code)
	}
	// 触发面只有轮询: 没轮询之前一笔探测都不该发出。
	time.Sleep(100 * time.Millisecond)
	if up.count() != 0 {
		t.Fatalf("真实请求不该触发探测, 收到 %d 笔", up.count())
	}
	// 轮询到点后才发, 且发的是内置最小请求 (不带用户内容)。
	pollExpired(t, app, 0)
	waitUp(t, up, 1)
	body, _ := up.first()
	if strings.Contains(body, `"hi"`) {
		t.Fatalf("真实请求不应把内容发给模型: %s", body)
	}
}
