// recover_probe.go: 锁恢复探测 —— 锁到期进入恢复态后, 用一笔内置的最小请求验证可达性,
// 探测通过才解锁, 失败按原锁时长重新加锁。触发行: 锁到期定时器 + 命中恢复态的真实请求。

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// probeBody 是内置的最小探测请求 (固定, 不进配置): 一个 token 的对话, 只为探可达性。
// 发送前把 {model} 换成真实模型名。探测直接走 transport, 不经 serve 主链路, 所以
// 不写请求日志、不进 flow 视图、也不进吞吐/性能样本。
const probeBody = `{"model":"{model}","max_tokens":1,"messages":[{"role":"user","content":"ping"}]}`

// probeBodyResponses 是走 /responses 时的最小探测体, 与 probeBody 同口径:
// 一个 token 的输出请求, 只为探可达性。
const probeBodyResponses = `{"model":"{model}","input":"ping","max_output_tokens":1}`

// probeTarget 按触发锁的请求路径选定探测走的上游路径与请求体模板:
// responses 锁用 responses 体, 其余 (含空串 = 旧锁 / 测试) 兜底 chat/completions。
func probeTarget(path string) (upPath, bodyTmpl string) {
	if path == upstreamPathResponses {
		return upstreamPathResponses, probeBodyResponses
	}
	return upstreamPath, probeBody
}

// gateSnap 取当前门控参数快照 (探测失败重锁 / 判定开关用)。
func (a *App) gateSnap() GateCfg {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.gate
}

// armLockRecovery 按锁的到期时间挂一个一次性定时器, 到点进入恢复并发起探测。
// 每把 probeable 锁只在加锁/重锁时挂一次; 期间被请求抢先认领也不会重复探测。
func (a *App) armLockRecovery(t recoverRef, until time.Time) {
	d := time.Until(until)
	if d < 0 {
		d = 0
	}
	time.AfterFunc(d, func() {
		if _, claimed := t.c.beginRecovery(); claimed {
			go a.runRecovery(t.c, t)
		}
	})
}

// kickRecovery 请求路径触发: 命中恢复态时认领一笔探测 (去重), 认领到就后台发。
func (a *App) kickRecovery(c *cand) {
	r, claimed := c.beginRecovery()
	if claimed {
		go a.runRecovery(c, r)
	}
}

// runRecovery 发一笔探测并结算: 通过解锁, 失败重锁并重挂下一次。后台 goroutine 执行,
// 不阻塞请求与定时器。
//   - 探测整体时限复用 response_header_sec (建连 + 等头 + 读体全程), 超时按失败重锁;
//   - 读体失败 (超时 / 截断 / 连接断) 同按失败处理, 200 头 + 半截体不算「可达」;
//   - 任何 panic 都兜底结算成失败 (重锁 + 复位 probing), 不让锁停在恢复态等不到下一次探测。
func (a *App) runRecovery(c *cand, t recoverRef) {
	g := a.gateSnap()
	// settled 标记本笔探测是否已结算; panic 兜底据此避免重复结算。
	settled := false
	defer func() {
		if r := recover(); r != nil && !settled {
			// 兜底结算自身再 panic 也不再往上冒 (goroutine 里没人接)。
			defer func() { _ = recover() }()
			a.probeFail(c, t, g, c.primaryModel(), "panic")
		}
	}()

	a.mu.RLock()
	enabled := a.cfg != nil && a.cfg.probeEnabled()
	up := a.upstreams[c.id]
	timeout := probeTimeout(a.cfg)
	a.mu.RUnlock()
	// 恢复已关掉 / 候选没了 / 探不到真实模型: 按通过兜底直接解锁, 不拖成无限锁。
	if !enabled || up == nil || up.ModelName == "" {
		a.settleAndFollow(c, t, true, g)
		settled = true
		return
	}
	modelID := up.ModelName
	a.evAdd("probe", "", c.id, modelID, "probe")

	// 沿用触发锁的请求路径 (chat 或 responses): 只回聊天接口的上游, 探测也去聊天;
	// 锁记录没带路径的 (旧锁 / 单元测试) 兜底 chat/completions。
	upPath, bodyTmpl := probeTarget(t.path)
	body := []byte(strings.ReplaceAll(bodyTmpl, "{model}", modelID))
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := probeRequest(ctx, up, upPath, body)
	if err != nil {
		// 构造失败极罕见: 按失败重锁重挂, 下次再探。
		a.probeFail(c, t, g, modelID, "request")
		settled = true
		return
	}

	sentAt := time.Now()
	resp, err := a.transport.RoundTrip(req)
	if err != nil {
		a.probeFail(c, t, g, modelID, probeErrWhy(err))
		settled = true
		return
	}
	ttfb := time.Since(sentAt)
	// 读体失败 (超时 / 截断 / 连接断) 也算探测失败: 200 头 + 半截体不能当「可达」。
	if _, cerr := io.Copy(io.Discard, resp.Body); cerr != nil {
		resp.Body.Close()
		why := "body"
		if ctx.Err() != nil {
			why = "timeout"
		}
		a.probeFail(c, t, g, modelID, why)
		settled = true
		return
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		a.probeFail(c, t, g, modelID, "http "+strconv.Itoa(resp.StatusCode))
		settled = true
		return
	}
	a.probeResult(c, t, g, modelID, ttfb)
	settled = true
}

// probeTimeout 是探测请求的整体时限: 复用 response_header_sec (与正式请求等响应头同一档
// 预算), 覆盖建连 + 等头 + 读体全程; 配置异常 (<=0) 时兜底 120s。
func probeTimeout(c *Config) time.Duration {
	const fallback = 120 * time.Second
	if c == nil {
		return fallback
	}
	if ms := c.timeouts().ResponseHeaderMs; ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	return fallback
}

// probeErrWhy 是探测出站错误的细分原因词: 超时 (context 死线 / 网络超时) 记 timeout,
// 其余传输层失败记 transport。
func probeErrWhy(err error) string {
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) ||
		(errors.As(err, &ne) && ne.Timeout()) {
		return "timeout"
	}
	return "transport"
}

// settleAndFollow 结算一笔恢复探测, 并让同组的其它成员跟随结果: 通过则一起解锁, 失败
// 则一起续锁 (组锁的语义是「整组同生共死」)。
func (a *App) settleAndFollow(c *cand, t recoverRef, ok bool, g GateCfg) time.Time {
	c.mu.Lock()
	members := append([]string(nil), c.locks[t.kind].members...)
	c.mu.Unlock()
	until := c.settleRecovery(t, ok, g)
	for _, u := range members {
		if u == c.id {
			continue
		}
		a.mu.RLock()
		cd := a.cands[u]
		a.mu.RUnlock()
		if cd == nil {
			continue
		}
		if ok {
			cd.clearKind(t.kind)
			continue
		}
		cd.applyLock(t.kind, lockState{until: until, reason: t.reason, path: t.path, members: members})
	}
	return until
}

// probeResult 结算探测成功: 低性能锁额外看首字节时延, 超限仍按失败重锁。
func (a *App) probeResult(c *cand, t recoverRef, g GateCfg, modelID string, ttfb time.Duration) {
	// 低性能锁的恢复不仅看可达性: 配置了首字节时延阈值时, 探测 TTFB 超限说明性能
	// 还没恢复, 按失败重锁 (否则会「放行一笔又锁上」的周期抖动)。其他锁只看可达性。
	if t.kind == lockLowPerf {
		if thr := g.lowPerfTtfbMax(); thr > 0 && ttfb > thr {
			a.probeFail(c, t, g, modelID, "ttfb "+durStr(ttfb))
			return
		}
	}
	a.settleAndFollow(c, t, true, g)
	a.evAdd("probe", "", c.id, modelID, "probe"+stageSep+"ok")
}

// probeRequest 构造恢复探测的出站请求 (与普通转发同一套认证头); ctx 带整体时限。
func probeRequest(ctx context.Context, up *UpstreamCfg, upPath string, body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		up.BaseURL+upPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(body))
	prepareOutboundHeaders(req.Header, http.Header{}, up)
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

// probeFail 探测失败: 按原锁时长重锁并重挂下一次, 事件里带细分原因。
func (a *App) probeFail(c *cand, t recoverRef, g GateCfg, modelID, why string) {
	until := a.settleAndFollow(c, t, false, g)
	a.armLockRecovery(t, until)
	a.evAdd("probe", "", c.id, modelID, probeFailText(t, g, why))
}

// probeFailText 写探测失败后按原锁时长重锁的事件: `probe → fail(原因) → lock(锁种 倒计时)`。
// 归因词只取锁种本身, 失败细分放 fail 参数里。
func probeFailText(t recoverRef, g GateCfg, why string) string {
	return "probe" + stageSep + "fail(" + why + ")" + stageSep + "lock(" + t.kind + " " +
		durStr(recoverLockDur(t.kind, g)) + ")"
}
