// unlock_test.go: 调试用强制解锁 (POST /unlock)。

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// lockedCand 起一个带单候选 u1 的 App, 并给它加 quota / breaker / concurrency 三把锁。
func lockedCand(t *testing.T) (*App, *cand) {
	t.Helper()
	app := newTestAppCfg(t, testConfig(t, "http://example.invalid/v1"))
	c := app.cands["u1"]
	c.lockKind(lockQuota, lockQuota, time.Minute, "")
	c.lockKind(lockBreaker, lockBreaker, time.Minute, "")
	c.lockConcurrency(lockConcurrency, time.Minute)
	return app, c
}

func TestForceUnlock(t *testing.T) {
	app, c := lockedCand(t)
	if locked, _, _ := c.locked(); !locked {
		t.Fatal("先应处于锁中")
	}

	n := app.forceUnlock("", "", "")
	if n != 3 {
		t.Fatalf("应清掉 3 把锁 (quota / breaker / concurrency), 得到 %d", n)
	}
	if locked, _, _ := c.locked(); locked {
		t.Fatal("强制解锁后不应再锁")
	}
	c.mu.Lock()
	left := len(c.locks) + boolToInt(c.concLock)
	c.mu.Unlock()
	if left != 0 {
		t.Fatalf("清锁后内部不应残留锁状态")
	}

	// 落盘里也不应再有锁。
	b, err := os.ReadFile(app.gatePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"reason"`) {
		t.Fatalf("gate-state 不应再有锁: %s", b)
	}
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestForceUnlockFilter(t *testing.T) {
	cfg := testConfig(t, "http://example.invalid/v1")
	addTestUp(t, cfg, "u2", "p1", "k1", "m2", "http://example.invalid/v1", "real-2")
	app := newTestAppCfg(t, cfg)
	c1, c2 := app.cands["u1"], app.cands["u2"]
	c1.lockKind(lockBreaker, lockBreaker, time.Minute, "")
	c2.lockKind(lockBreaker, lockBreaker, time.Minute, "")
	if n := app.forceUnlock("u1", "", ""); n != 1 {
		t.Fatalf("只清 u1 应为 1, 得到 %d", n)
	}
	if locked, _, _ := c1.locked(); locked {
		t.Fatal("u1 应已解锁")
	}
	if locked, _, _ := c2.locked(); !locked {
		t.Fatal("u2 应仍锁着")
	}
	// 按真实模型名过滤: 只有 model 名匹配的那条候选被清。
	if n := app.forceUnlock("", "real-2", ""); n != 1 {
		t.Fatalf("按模型过滤应清 1 条, 得到 %d", n)
	}
	if locked, _, _ := c2.locked(); locked {
		t.Fatal("u2 应已解锁")
	}
}

// 解锁单个锁种 (第 1 页候选行的锁格): 只清那一把, 其它锁种都不动; 不给 kind 时
// (forceUnlock 的旧路径) 仍清整条候选。
func TestUnlockSingleKind(t *testing.T) {
	app, c := lockedCand(t)

	post := func(q string) int {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/unlock"+q, nil)
		app.serveUnlock(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("应 200, 得到 %d: %s", rec.Code, rec.Body.String())
		}
		var v struct {
			Cleared int `json:"cleared"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
			t.Fatalf("响应不是 JSON: %v", err)
		}
		return v.Cleared
	}
	lockedKind := func(kind string) bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		_, ok := c.locks[kind]
		return ok
	}

	if n := post("?upstream=u1&kind=quota"); n != 1 {
		t.Fatalf("只清 quota 应为 1, 得到 %d", n)
	}
	if lockedKind(lockQuota) {
		t.Error("quota 应已解锁")
	}
	if !lockedKind(lockBreaker) {
		t.Error("熔断锁不该被 quota 的解锁清掉")
	}
	c.mu.Lock()
	conc := c.concLock
	c.mu.Unlock()
	if !conc {
		t.Error("并发试探锁不该被 quota 的解锁清掉")
	}

	if n := post("?upstream=u1&kind=breaker"); n != 1 {
		t.Fatalf("只清 breaker 应为 1, 得到 %d", n)
	}
	if lockedKind(lockBreaker) {
		t.Error("breaker 应已解锁")
	}
	c.mu.Lock()
	conc = c.concLock
	c.mu.Unlock()
	if !conc {
		t.Error("并发试探锁不该被 breaker 的解锁清掉")
	}

	if n := post("?upstream=u1"); n != 1 {
		t.Fatalf("不给 kind 时仍应清整条候选 (剩下的并发锁), 得到 %d", n)
	}
	if locked, _, _ := c.locked(); locked {
		t.Error("整条候选解锁后不应再有锁")
	}
}
