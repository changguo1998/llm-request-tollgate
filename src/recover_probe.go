// recover_probe.go: 锁恢复探测 —— 锁到期进入恢复态后, 用一笔内置的最小请求验证可达性,
// 探测通过才解锁, 失败留在恢复态等下一轮。触发源只有一个: 轮询 (pollProbes) 比较锁的
// 到期时间与探测状态, 到点且没在探测就发一笔; 真实请求不参与触发。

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

// gateSnap 取当前门控参数快照 (探测失败结算 / 判定开关用)。
func (a *App) gateSnap() GateCfg {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.gate
}

// probePollInterval 是恢复探测轮询的周期: 每拍只扫一遍内存里的锁记录 (候选数乘锁种数),
// 开销可以忽略; 探测本身在后台 goroutine 里跑, 不占这一拍。
const probePollInterval = 2 * time.Second

// pollProbes 是恢复探测的唯一触发源: 扫全部候选, 对「锁时间已到、没有探测在飞、已过再探
// 时刻」的锁各认领并发一笔探测。锁到期后哪一拍认领都一样 (最多晚一个周期), 所以不依赖
// 每把锁各自的定时器, 也不需要真实请求来补触发。
func (a *App) pollProbes() {
	a.mu.RLock()
	cands := make([]*cand, 0, len(a.cands))
	for _, c := range a.cands {
		cands = append(cands, c)
	}
	a.mu.RUnlock()
	now := time.Now()
	for _, c := range cands {
		if r, ok := c.claimRecovery(now); ok {
			go a.runRecovery(c, r)
		}
	}
}

// startProbePoller 起恢复探测的轮询, 返回停止函数 (进程退出 / 测试收尾)。
func (a *App) startProbePoller() (stop func()) {
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(probePollInterval)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				a.pollProbes()
			}
		}
	}()
	return func() { close(done) }
}

// runRecovery 发一笔探测并结算 (后台 goroutine): 通过则清锁解锁; 失败则回到恢复态 ——
// 锁仍挡路, 只复位探测在飞并记下再探时刻, 由轮询到点再探。
// 结算走 defer 的单一出口: 无论从哪条路径返回、是否 panic 都一定结算一次。探测在飞的标记
// 一旦漏复位, 锁就停在恢复态而界面上看不出来, 所以任何路径都不许绕过结算。
//   - 探测整体时限复用 response_header_sec (建连 + 等头 + 读体全程), 超时按失败处理;
//   - 读体失败 (超时 / 截断 / 连接断) 同按失败处理, 200 头 + 半截体不算「可达」。
func (a *App) runRecovery(c *cand, t recoverRef) {
	g := a.gateSnap()
	ok, why, modelID := false, "panic", "" // 未走到成功分支的一律按失败结算
	defer func() {
		if r := recover(); r != nil {
			ok, why = false, "panic" // 兜底: 任何 panic 都按失败结算
		}
		// 结算自身再 panic 也不再往上冒 (后台 goroutine 里没人接)。
		defer func() { _ = recover() }()
		a.settleProbe(c, t, g, modelID, ok, why)
	}()

	a.mu.RLock()
	enabled := a.cfg != nil && a.cfg.probeEnabled()
	up := a.upstreams[c.id]
	timeout := probeTimeout(a.cfg)
	a.mu.RUnlock()
	// 恢复已关掉 / 候选没了 / 探不到真实模型: 按通过兜底直接解锁, 不拖成无限锁。
	if !enabled || up == nil || up.ModelName == "" {
		ok, why = true, ""
		return
	}
	modelID = up.ModelName
	a.evAdd("probe", "", c.id, modelID, "probe")

	// 沿用触发锁的请求路径 (chat 或 responses): 只回聊天接口的上游, 探测也去聊天;
	// 锁记录没带路径的 (旧锁 / 单元测试) 兜底 chat/completions。
	upPath, bodyTmpl := probeTarget(t.path)
	body := []byte(strings.ReplaceAll(bodyTmpl, "{model}", modelID))
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := probeRequest(ctx, up, upPath, body)
	if err != nil {
		ok, why = false, "request"
		return
	}
	sentAt := time.Now()
	resp, err := a.transport.RoundTrip(req)
	if err != nil {
		ok, why = false, probeErrWhy(err)
		return
	}
	ttfb := time.Since(sentAt)
	// 读体失败 (超时 / 截断 / 连接断) 也算探测失败: 200 头 + 半截体不能当「可达」。
	if _, cerr := io.Copy(io.Discard, resp.Body); cerr != nil {
		resp.Body.Close()
		ok, why = false, "body"
		if ctx.Err() != nil {
			why = "timeout"
		}
		return
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		ok, why = false, "http "+strconv.Itoa(resp.StatusCode)
		return
	}
	// 低性能锁的恢复不仅看可达性: 配置了首字节时延阈值时, 探测 TTFB 超限说明性能还没
	// 恢复, 按失败结算 (否则会「放行一笔又锁上」的周期抖动)。其他锁只看可达性。
	if t.kind == lockLowPerf {
		if thr := g.lowPerfTtfbMax(); thr > 0 && ttfb > thr {
			ok, why = false, "ttfb "+durStr(ttfb)
			return
		}
	}
	ok, why = true, ""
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

// settleProbe 结算一笔恢复探测 (唯一出口): 通过则清锁并记 ok 事件; 失败则锁留在恢复态、
// 复位探测在飞并记下再探时刻, 事件里带细分原因与下次再探的间隔。
func (a *App) settleProbe(c *cand, t recoverRef, g GateCfg, modelID string, ok bool, why string) {
	a.settleAndFollow(c, t, ok, g)
	ev := "probe" + stageSep + "ok"
	if !ok {
		ev = probeFailText(t, g, why)
	}
	a.evAdd("probe", "", c.id, modelID, ev)
}

// settleAndFollow 结算一笔恢复探测, 并让同组的其它成员跟随结果: 通过则一起解锁; 失败时
// 成员保持原样 (本来就按恢复态挡路), 等触发成员的下一轮探测结果。
func (a *App) settleAndFollow(c *cand, t recoverRef, ok bool, g GateCfg) {
	c.mu.Lock()
	members := append([]string(nil), c.locks[t.kind].members...)
	c.mu.Unlock()
	c.settleRecovery(t, ok, g)
	if !ok {
		return
	}
	for _, u := range members {
		if u == c.id {
			continue
		}
		a.mu.RLock()
		cd := a.cands[u]
		a.mu.RUnlock()
		if cd != nil {
			cd.clearKind(t.kind)
		}
	}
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

// probeFailText 写探测失败的事件: `probe → fail(原因) → wait(锁种 05:00)`, 其中 05:00 是
// 下一次再探的间隔 (轮询到点才发); 锁本身仍停在恢复态挡路, 不落成倒计时锁。
func probeFailText(t recoverRef, g GateCfg, why string) string {
	return "probe" + stageSep + "fail(" + why + ")" + stageSep + "wait(" + t.kind + " " +
		durStr(recoverLockDur(t.kind, g)) + ")"
}
