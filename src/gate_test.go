package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// testGate 是调度测试用的门控参数: 节拍与等待都调小, 免得测试跑几秒。
func testGate() GateCfg {
	return normGate(GateCfg{IntervalMs: 20, SemWaitMs: 300, QueueWaitMs: 300})
}

// TestNormGateDefaults 核对缺省值逐项等于设计 §5.5.4。
func TestNormGateDefaults(t *testing.T) {
	g := normGate(GateCfg{})
	if g.IntervalMs != 500 || g.SemWaitMs != 5000 || g.QueueWaitMs != 10000 ||
		g.ConcurrencyLockMs != 3600000 || g.QuotaLockMs != 600000 || g.BreakerLockMs != 300000 {
		t.Fatalf("缺省值不符: %+v", g)
	}
	if g.RateLockMs != 60000 {
		t.Fatalf("rate_lock_ms 缺省值不符: %d", g.RateLockMs)
	}
	want := []int{10000, 20000, 30000}
	if len(g.RetryBackoffMs) != len(want) {
		t.Fatalf("retry_backoff_ms 缺省值不符: %v", g.RetryBackoffMs)
	}
	for i, v := range want {
		if g.RetryBackoffMs[i] != v {
			t.Fatalf("retry_backoff_ms 缺省值不符: %v", g.RetryBackoffMs)
		}
	}
	// 配置里写了的字段不能被缺省值盖掉。
	g2 := normGate(GateCfg{IntervalMs: 20, RetryBackoffMs: []int{1}})
	if g2.IntervalMs != 20 || len(g2.RetryBackoffMs) != 1 || g2.RetryBackoffMs[0] != 1 {
		t.Fatalf("已有值被覆盖: %+v", g2)
	}
}

// TestQueueFIFOAndPacing 核对按到达顺序放行, 且两笔放行的间隔不低于节拍。
func TestQueueFIFOAndPacing(t *testing.T) {
	c := newTestCandPace(50, 8) // 这一案只看队列, 不让并发上限挡路
	g := testGate()
	g.IntervalMs = 50

	type res struct {
		n  int
		at time.Time
		ok bool
		wh string
	}
	ch := make(chan res, 3)
	for n := 1; n <= 3; n++ {
		go func(n int) {
			time.Sleep(time.Duration(n) * 15 * time.Millisecond) // 错开入队, 让顺序确定
			_, why, _, _, ok := c.acquire(context.Background(), g, "m1")
			ch <- res{n, time.Now(), ok, why}
		}(n)
	}
	got := make([]res, 0, 3)
	for i := 0; i < 3; i++ {
		select {
		case r := <-ch:
			got = append(got, r)
		case <-time.After(2 * time.Second):
			t.Fatal("等放行超时")
		}
	}
	for i, r := range got {
		if !r.ok {
			t.Fatalf("第 %d 笔没拿到发送资格: %s", i+1, r.wh)
		}
		if r.n != i+1 {
			t.Fatalf("没有按到达顺序放行: %+v", got)
		}
	}
	for i := 1; i < len(got); i++ {
		if gap := got[i].at.Sub(got[i-1].at); gap < 45*time.Millisecond {
			t.Fatalf("放行间隔 %s 低于节拍 50ms", gap)
		}
	}
}

// TestSoftCapStartProbeAndGrow 核对并发上限起点 1, 满了先试探, 试探成功 +1,
// 且同一时刻只允许一笔试探在飞。
func TestSoftCapStartProbeAndGrow(t *testing.T) {
	g := testGate()
	c := newTestCandPace(g.IntervalMs, minSoftCap)
	if c.cap() != 1 {
		t.Fatalf("并发上限起点应为 1, 实为 %d", c.cap())
	}
	if _, why, _, _, ok := c.acquire(context.Background(), g, "m1"); !ok {
		t.Fatalf("第一笔应拿到槽位: %s", why)
	}
	kind, why, _, _, ok := c.acquire(context.Background(), g, "m1")
	if !ok || kind != slotProbe {
		t.Fatalf("并发满时应试探: kind=%v ok=%v why=%s", kind, ok, why)
	}
	if _, why3, _, _, ok3 := c.acquire(context.Background(), g, "m1"); ok3 || why3 != "sem_timeout" {
		t.Fatalf("试探在飞时不该再试探, 应等信号量: ok=%v why=%s", ok3, why3)
	}
	c.finish(slotProbe, true) // 试探成功
	if c.cap() != 2 {
		t.Fatalf("试探成功后上限应为 2, 实为 %d", c.cap())
	}
	kind, why, _, _, ok = c.acquire(context.Background(), g, "m1")
	if !ok || kind != slotCapped {
		t.Fatalf("上限放宽后应能正常拿到槽位: kind=%v ok=%v why=%s", kind, ok, why)
	}
}

// TestConcurrencyLockBlocksProbe 核对并发锁只锁试探: 锁内并发满就等信号量。
func TestConcurrencyLockBlocksProbe(t *testing.T) {
	g := testGate()
	c := newTestCandPace(g.IntervalMs, minSoftCap)
	if _, _, _, _, ok := c.acquire(context.Background(), g, "m1"); !ok {
		t.Fatal("第一笔应拿到槽位")
	}
	c.lockConcurrency(lockConcurrency, 500*time.Millisecond)
	if _, why, _, _, ok := c.acquire(context.Background(), g, "m1"); ok || why != "sem_timeout" {
		t.Fatalf("并发锁生效时不该试探: ok=%v why=%s", ok, why)
	}
	c.mu.Lock()
	l, ok := c.locks[lockConcurrency]
	n := c.concLocked
	c.mu.Unlock()
	if !ok || !l.active(time.Now()) || l.left(time.Now()) <= 0 {
		t.Fatalf("并发锁应处于生效状态: ok=%v left=%s", ok, l.left(time.Now()))
	}
	// 并发锁不算挡路的锁 (请求照常排队), 只抑制调度单元的试探笔。
	if locked, _, _ := c.locked(); locked {
		t.Fatal("并发锁不该把候选整体判成 locked")
	}
	if n == 0 {
		t.Fatal("并发锁应记进调度单元的抑制计数")
	}
}

// TestClassifyRules 核对规则语义: 类内是「或」(状态码命中任一或关键词出现任一都算),
// 数组顺序即优先级, 一条都没命中返回空串 (走通用兜底)。
func TestClassifyRules(t *testing.T) {
	if got := (&UpstreamCfg{}).classify(429, []byte("rate limited")); got != "" {
		t.Fatalf("空规则表应走通用兜底, 实为 %q", got)
	}
	u := &UpstreamCfg{Error: []ErrClass{
		{Name: lockQuota, Codes: []int{402}, Keywords: []string{"insufficient balance"}},
		{Name: lockConcurrency, Codes: []int{429}, Keywords: []string{"max parallel"}},
	}}
	// 状态码命中即归该类 (类内是或; 配 429 的类要自己承担混用码的后果 —— 设计 §4.6 第 7 条)。
	if got := u.classify(429, []byte(`{"error":{"message":"rate limit reached"}}`)); got != lockConcurrency {
		t.Fatalf("429 命中并发类的状态码应判并发, 实为 %q", got)
	}
	// 关键词命中就定类, 状态码不再必要 (跨版本漂移的状态码不该拦着)。
	if got := u.classify(500, []byte(`{"error":{"message":"insufficient balance"}}`)); got != lockQuota {
		t.Fatalf("关键词命中即应判额度, 实为 %q", got)
	}
	if got := u.classify(402, []byte(`{"error":{"message":"Insufficient Balance"}}`)); got != lockQuota {
		t.Fatalf("状态码加关键词命中应判额度, 实为 %q", got)
	}
	// 关键词只在 error.type 里 (LiteLLM 那种) 也要能命中, 且大小写不敏感。
	if got := u.classify(400, []byte(`{"type":"error","error":{"type":"Max Parallel Request Limit reached"}}`)); got != lockConcurrency {
		t.Fatalf("关键词取自 error.type 时应判并发, 实为 %q", got)
	}
	// 两类同时命中时按数组顺序, 额度排在前面 (不可重试的那一类先判)。
	both := &UpstreamCfg{Error: []ErrClass{
		{Name: lockQuota, Keywords: []string{"quota"}},
		{Name: lockConcurrency, Keywords: []string{"parallel"}},
	}}
	if got := both.classify(429, []byte(`{"error":{"message":"quota and parallel limit"}}`)); got != lockQuota {
		t.Fatalf("两类同时命中应按数组顺序判额度, 实为 %q", got)
	}
	// 空规则 (codes 与 keywords 都没有) 不该命中一切。
	if got := (&UpstreamCfg{Error: []ErrClass{{Name: lockQuota}}}).classify(429, nil); got != "" {
		t.Fatalf("空规则应不命中, 实为 %q", got)
	}
	// 非 JSON body (纯文本) 退回整段 body 匹配。
	if got := u.classify(400, []byte("insufficient balance")); got != lockQuota {
		t.Fatalf("纯文本 body 也应能命中, 实为 %q", got)
	}
	// 一条规则都没命中: 空串, 由调用方记未分类样本并走兜底。
	st := &UpstreamCfg{Error: []ErrClass{
		{Name: "server_internal", Codes: []int{500, 502, 503}},
	}}
	if got := st.classify(402, []byte(`{"error":{"message":"payment required"}}`)); got != "" {
		t.Fatalf("没命中任何类应返回空串, 实为 %q", got)
	}
}

// TestClassifyProviderRules 用调研文档里 ustc / arkcp / group 的真实规则过一遍:
// 429 这类混用码只挂在最后一档 rate 上, 额度与并发都靠关键词判定, 数组顺序保证
// 「额度 / 并发」先于「频率」命中。
func TestClassifyProviderRules(t *testing.T) {
	ustc := &UpstreamCfg{Error: []ErrClass{
		{Name: lockQuota, Codes: []int{400, 422}, Keywords: []string{
			"budget_exceeded", "Budget has been exceeded!", "ExceededBudget:", "exceeded budget for model="}},
		{Name: lockConcurrency, Keywords: []string{
			"Max parallel request limit reached", "max_parallel_requests"}},
		{Name: lockRate, Codes: []int{429}, Keywords: []string{"Rate limit exceeded"}},
		{Name: "server_internal", Codes: []int{500, 502, 503}},
	}}
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"ustc 普通限流 429 -> 频率", 429,
			`{"error":{"message":"Rate limit exceeded for model=deepseek-flash","type":"throttling_error"}}`, lockRate},
		{"ustc 预算耗尽 429 -> 额度", 429,
			`{"error":{"message":"Budget has been exceeded! Max budget: 30.0","type":"budget_exceeded","code":"429"}}`, lockQuota},
		{"ustc 预算耗尽 422 -> 额度", 422,
			`{"error":{"type":"budget_exceeded","message":"ExceededBudget: key=abc"}}`, lockQuota},
		{"ustc 在途并发 -> 并发", 429,
			`{"error":{"message":"Max parallel request limit reached","type":"throttling_error"}}`, lockConcurrency},
		{"ustc 模型无权限 403 -> 兜底", 403,
			`{"error":{"message":"key_model_access_denied"}}`, ""},
		{"ustc 5xx -> 内部错误", 503, `{"error":{"message":"upstream down"}}`, "server_internal"},
	}
	for _, c := range cases {
		if got := ustc.classify(c.status, []byte(c.body)); got != c.want {
			t.Fatalf("%s: got %q want %q", c.name, got, c.want)
		}
	}

	ark := &UpstreamCfg{Error: []ErrClass{
		{Name: lockQuota, Codes: []int{400, 403}, Keywords: []string{
			"QuotaExceeded", "AgentPlanQuotaExceeded", "SetLimitExceeded", "AccountOverdueError",
			"ServiceOverdue", "InvalidSubscription"}},
		{Name: lockConcurrency, Keywords: []string{"InflightBatchsizeExceeded"}},
		{Name: lockRate, Codes: []int{429}},
	}}
	arkCases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"方舟配额族 -> 额度", 429,
			`{"error":{"code":"QuotaExceeded.AgentPlanQuotaExceeded","message":"quota","type":""}}`, lockQuota},
		{"方舟欠费 403 -> 额度", 403,
			`{"error":{"code":"AccountOverdueError","message":"overdue balance"}}`, lockQuota},
		{"方舟在途批 -> 并发", 429,
			`{"error":{"code":"InflightBatchsizeExceeded","message":"too many inflight"}}`, lockConcurrency},
		{"方舟限流 -> 频率", 429,
			`{"error":{"code":"RateLimitExceeded.EndpointRPMExceeded","message":"rpm"}}`, lockRate},
		{"方舟过载 -> 频率", 429,
			`{"error":{"code":"ServerOverloaded","message":"server overloaded"}}`, lockRate},
	}
	for _, c := range arkCases {
		if got := ark.classify(c.status, []byte(c.body)); got != c.want {
			t.Fatalf("%s: got %q want %q", c.name, got, c.want)
		}
	}

	group := &UpstreamCfg{Error: []ErrClass{
		{Name: lockQuota, Codes: []int{402}, Keywords: []string{
			"user_credits_insufficient", "user_period_limit_exceeded", "insufficient", "usage limit", "credits"}},
	}}
	groupCases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"group 额度 -> 额度", 429,
			`{"error":{"message":"user_credits_insufficient","code":"insufficient_credits"}}`, lockQuota},
		{"group 普通限流 -> 兜底", 429,
			`{"error":{"message":"too many requests, slow down"}}`, ""},
		{"group 空 body 404 -> 兜底", 404, ``, ""},
	}
	for _, c := range groupCases {
		if got := group.classify(c.status, []byte(c.body)); got != c.want {
			t.Fatalf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}

// TestLockKeepsLaterExpiry 核对同一种锁先后加两次时取更晚的到期时间; 不同锁种各记一条,
// 查询按锁种固定顺序返回第一把挡路的 (quota 在 breaker 之前)。
func TestLockKeepsLaterExpiry(t *testing.T) {
	c := newTestCand()
	c.lockKind(lockQuota, lockQuota, 300*time.Millisecond, "")
	if locked, _, reason := c.locked(); !locked || reason != lockQuota {
		t.Fatalf("额度锁应生效: locked=%v reason=%s", locked, reason)
	}
	c.lockKind(lockQuota, lockQuota, 400*time.Millisecond, "") // 同种锁里更晚的到期时间
	locked, left, reason := c.locked()
	if !locked || reason != lockQuota || left <= 300*time.Millisecond {
		t.Fatalf("同种锁里更晚的应生效: locked=%v left=%s reason=%s", locked, left, reason)
	}
	c.lockKind(lockQuota, lockQuota, time.Second, "")
	locked, left, reason = c.locked()
	if !locked || reason != lockQuota || left <= 900*time.Millisecond {
		t.Fatalf("同种锁内更晚的锁应生效: locked=%v left=%s reason=%s", locked, left, reason)
	}
	// 另一种锁同时存在: 查询按 lockKinds 顺序先报 quota, 清掉 quota 后才报 breaker。
	c.lockKind(lockBreaker, lockBreaker, 500*time.Millisecond, "")
	if _, _, reason := c.locked(); reason != lockQuota {
		t.Fatalf("两把锁同时在时应先报 quota (锁种顺序), 实为 %s", reason)
	}
	c.clearKind(lockQuota)
	if locked, _, reason := c.locked(); !locked || reason != lockBreaker {
		t.Fatalf("清掉 quota 后应报 breaker: locked=%v reason=%s", locked, reason)
	}
}

// TestModelLocksAreIsolated 核对锁与失败计数按候选 (U) 隔离: 一条 U 连错 4 次只锁它自己,
// 同调度单元下的另一条候选照常发送, 且它的成功不会把前者计数洗掉。
func TestModelLocksAreIsolated(t *testing.T) {
	s := newSched("p1", "k1", 500, minSoftCap)
	c1, c2 := newCand(s, "u1"), newCand(s, "u2")
	g := testGate()
	for n := 1; n <= 4; n++ {
		if breaker := c1.recordOther("bad-1", g); breaker != (n == 4) {
			t.Fatalf("第 %d 次连续失败: 熔断=%v, 期望 %v", n, breaker, n == 4)
		}
	}
	c2.recordSuccess("good-1") // 同一调度单元下另一条候选成功
	c1.mu.Lock()
	fails := c1.gate("bad-1").fails
	c1.mu.Unlock()
	if fails != 4 {
		t.Fatalf("别的候选的成功不该清掉 u1 的计数, 实为 %d", fails)
	}
	if locked, _, _ := c2.locked(); locked {
		t.Fatal("u1 的退避 / 熔断不该锁住 u2")
	}
	c1.lockKind(lockBreaker, lockBreaker, time.Minute, "")
	if locked, _, reason := c1.locked(); !locked || reason != lockBreaker {
		t.Fatalf("u1 该在熔断锁内: locked=%v reason=%s", locked, reason)
	}
	if locked, _, _ := c2.locked(); locked {
		t.Fatal("u1 的熔断锁不该传导给 u2")
	}
}

// TestProviderLockReleasesQueued 核对加锁时排队者会退出队列 (由上层换下一个候选)。
func TestProviderLockReleasesQueued(t *testing.T) {
	c := newTestCand()
	g := normGate(GateCfg{IntervalMs: 500, SemWaitMs: 300, QueueWaitMs: 2000})
	if _, _, _, _, ok := c.acquire(context.Background(), g, "m1"); !ok {
		t.Fatal("第一笔应拿到槽位")
	}
	done := make(chan string, 1)
	go func() {
		_, why, _, _, ok := c.acquire(context.Background(), g, "m1")
		if ok {
			done <- "ok"
			return
		}
		done <- why
	}()
	time.Sleep(30 * time.Millisecond) // 让它进队列并卡在节拍上
	start := time.Now()
	c.lockKind(lockQuota, lockQuota, 200*time.Millisecond, "")
	select {
	case why := <-done:
		if why != "locked" {
			t.Fatalf("排队者应在加锁后退出队列, 实为 %s", why)
		}
	case <-time.After(time.Second):
		t.Fatal("加锁后排队者没有被释放")
	}
	if el := time.Since(start); el > 200*time.Millisecond {
		t.Fatalf("排队者退出太慢: %s", el)
	}
}

// TestLockReleasesOnlyItsCandidate 核对候选级的锁只让该候选的排队者退出队列; 同一调度
// 单元下另一条候选的请求照常按节拍发出, 不被连坐 (要整条 key 连坐得靠 locks 里的组)。
func TestLockReleasesOnlyItsCandidate(t *testing.T) {
	s := newSched("p1", "k1", 500, 8)
	c1, c2 := newCand(s, "u1"), newCand(s, "u2")
	g := normGate(GateCfg{IntervalMs: 500, SemWaitMs: 300, QueueWaitMs: 2000})
	// 热身请求占住节拍, 让后面两笔都卡在流量队列上。
	if _, _, _, _, ok := c1.acquire(context.Background(), g, "warm"); !ok {
		t.Fatal("热身请求应拿到槽位")
	}
	grouped := make(chan string, 1)
	go func() {
		_, why, _, _, ok := c1.acquire(context.Background(), g, "bad-1")
		if ok {
			grouped <- "ok"
			return
		}
		grouped <- why
	}()
	other := make(chan string, 1)
	go func() {
		_, why, _, _, ok := c2.acquire(context.Background(), g, "good-1")
		if ok {
			other <- "ok"
			return
		}
		other <- why
	}()
	time.Sleep(30 * time.Millisecond)
	c1.lockKind(lockQuota, lockQuota, 2*time.Second, "")
	select {
	case why := <-grouped:
		if why != "locked" {
			t.Fatalf("u1 的排队者应退出队列, 实为 %s", why)
		}
	case <-time.After(time.Second):
		t.Fatal("u1 的排队者没有被释放")
	}
	select {
	case why := <-other:
		if why != "ok" {
			t.Fatalf("u2 不该被 u1 的锁挡住, 实为 %s", why)
		}
	case <-time.After(time.Second):
		t.Fatal("u2 的请求没有被放行")
	}
}

// TestBackoffSequence 核对连续失败按次数逐级加长暂停, 第 4 次熔断, 成功后清零。
func TestBackoffSequence(t *testing.T) {
	c := newTestCand()
	g := testGate() // retry_backoff_ms 未给, 走缺省 [10000, 20000, 30000]
	prev := time.Duration(0)
	for n := 1; n <= 3; n++ {
		if breaker := c.recordOther("m1", g); breaker {
			t.Fatalf("第 %d 次连续失败不该进熔断", n)
		}
		c.mu.Lock()
		pause := time.Until(c.pauseOf("m1"))
		c.mu.Unlock()
		if want := g.backoff(n); pause < want-100*time.Millisecond || pause > want {
			t.Fatalf("第 %d 次失败的暂停 %s 与配置 %s 不符", n, pause, want)
		}
		if pause <= prev {
			t.Fatalf("暂停没有逐级加长: %s -> %s", prev, pause)
		}
		prev = pause
	}
	if !c.recordOther("m1", g) {
		t.Fatal("第 4 次连续失败应进熔断")
	}
	c.recordSuccess("m1")
	c.mu.Lock()
	fails := c.gate("m1").fails
	c.mu.Unlock()
	if fails != 0 {
		t.Fatalf("成功后连续错误计数应清零, 实为 %d", fails)
	}
}

// TestGateStateRoundTrip 核对定时锁落盘后能在重启时恢复, 过期或未知候选的不恢复;
// 锁按 (锁种, 候选) 记账, 重启后锁种与剩余时间都还原。
func TestGateStateRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gate-state-2.json")
	a := newBareAppCands(path, nil, "u1")
	a.cands["u1"].lockKind(lockQuota, lockQuota, 10*time.Minute, "")
	a.cands["u1"].lockKind(lockBreaker, lockBreaker, 5*time.Minute, "")
	a.saveGateState()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("锁状态没有落盘: %v", err)
	}

	restarted := newBareAppCands(path, nil, "u1")
	restarted.loadGateState()
	locked, left, reason := restarted.cands["u1"].locked()
	if !locked || reason != lockQuota || left < 9*time.Minute {
		t.Fatalf("重启后应恢复未到期的额度锁: locked=%v left=%s reason=%s", locked, left, reason)
	}
	restarted.cands["u1"].clearKind(lockQuota)
	if locked, left, reason := restarted.cands["u1"].locked(); !locked || reason != lockBreaker || left < 4*time.Minute {
		t.Fatalf("重启后应恢复未到期的熔断锁: locked=%v left=%s reason=%s", locked, left, reason)
	}

	// 过期记录不恢复; 未知候选的记录跳过; 版本不对的文件整体忽略。
	modelOnly := filepath.Join(t.TempDir(), "gate-state-2.json")
	state := gateState{Version: gateStateVersion, Locks: []gateLockRec{
		{Kind: lockBreaker, Upstream: "u1", UntilMs: time.Now().Add(-time.Minute).UnixMilli(), Reason: lockBreaker},
		{Kind: lockLowPerf, Upstream: "u1", UntilMs: time.Now().Add(time.Hour).UnixMilli(), Reason: lowPerfReason},
		{Kind: lockQuota, Upstream: "ghost", UntilMs: time.Now().Add(time.Hour).UnixMilli(), Reason: lockQuota},
	}}
	b, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modelOnly, b, 0o644); err != nil {
		t.Fatal(err)
	}
	again := newBareAppCands(modelOnly, nil, "u1")
	again.loadGateState()
	locked, left, reason = again.cands["u1"].locked()
	if !locked || reason != lockLowPerf || left < 50*time.Minute {
		t.Fatalf("该恢复 u1 的低性能锁: locked=%v left=%s reason=%s", locked, left, reason)
	}
	// 已过期的那条 (breaker) 与未知候选的记录都不该恢复。
	again.cands["u1"].clearKind(lockLowPerf)
	if locked, _, reason := again.cands["u1"].locked(); locked {
		t.Fatalf("已过期 / 未知候选的记录不该恢复成活跃锁: reason=%s", reason)
	}
	// 旧版本号的文件不恢复。
	old := gateState{Version: 2, Locks: []gateLockRec{
		{Kind: lockQuota, Upstream: "u1", UntilMs: time.Now().Add(time.Hour).UnixMilli(), Reason: lockQuota},
	}}
	b2, _ := json.Marshal(old)
	if err := os.WriteFile(modelOnly, b2, 0o644); err != nil {
		t.Fatal(err)
	}
	oldVer := newBareAppCands(modelOnly, nil, "u1")
	oldVer.loadGateState()
	if locked, _, _ := oldVer.cands["u1"].locked(); locked {
		t.Fatal("版本不认识的状态文件应整体忽略")
	}
}

// 两层队列: 一条候选退避时, 同一调度单元下另一条候选的请求照常拿到发送资格。
func TestModelQueueNotBlockedBySiblingBackoff(t *testing.T) {
	s := newSched("p1", "k1", 500, 8)
	c1, c2 := newCand(s, "u1"), newCand(s, "u2")
	g := testGate() // 退避缺省 10s, 远大于这里的排队预算 300ms
	ctx := context.Background()

	// 让 u1 的模型进入退避。
	if c1.recordOther("bad-1", g) {
		t.Fatal("第 1 次失败不该熔断")
	}
	if paused, left := c1.paused("bad-1"); !paused || left < 9*time.Second {
		t.Fatalf("bad-1 应在退避: paused=%v left=%s", paused, left)
	}

	// 同一调度单元下的 u2: 拿到槽位后应先过流量队列、再过模型队列, 立刻放行。
	start := time.Now()
	kind, why, _, _, ok := c2.acquire(ctx, g, "good-1")
	el := time.Since(start)
	if !ok {
		t.Fatalf("同单元另一条候选不该被退避挡住: why=%s", why)
	}
	if el > 200*time.Millisecond {
		t.Fatalf("健康候选不该为别条候选的退避多等, 实耗 %s", el)
	}
	c2.finish(kind, true)
}
