// app_test.go: applyConfig 热加载超时三项值。

package main

import (
	"testing"
	"time"
)

// TestReloadTimeouts 验证三项超时随 applyConfig 热更新 (transport 不重建):
// connect / stream_idle 走原子值, response_header 写回 transport 字段。
func TestReloadTimeouts(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1/v1")
	cfg.ConnectSec, cfg.ResponseHeaderSec, cfg.StreamIdleSec = 1, 2, 3
	app := newTestAppCfg(t, cfg)
	want := func(connectNs, streamNs int64, rh time.Duration) {
		t.Helper()
		if got := app.connectNs.Load(); got != connectNs {
			t.Fatalf("connectNs = %d, want %d", got, connectNs)
		}
		if got := app.streamIdlNs.Load(); got != streamNs {
			t.Fatalf("streamIdlNs = %d, want %d", got, streamNs)
		}
		if got := app.transport.ResponseHeaderTimeout; got != rh {
			t.Fatalf("response_header = %v, want %v", got, rh)
		}
	}
	want(1000*int64(time.Millisecond), 3000*int64(time.Millisecond), 2000*time.Millisecond)

	// 热加载换三值: transport 指针不变 (连接池复用), 三个值即更新。
	oldRT := app.transport
	next := testConfig(t, "http://127.0.0.1:1/v1")
	next.ConnectSec, next.ResponseHeaderSec, next.StreamIdleSec = 5, 6, 7
	next.Listen, next.LogPath = cfg.Listen, cfg.LogPath
	app.applyConfig(prepareTest(t, next))
	if app.transport != oldRT {
		t.Fatalf("热加载不应重建 transport")
	}
	want(5000*int64(time.Millisecond), 7000*int64(time.Millisecond), 6000*time.Millisecond)
}
