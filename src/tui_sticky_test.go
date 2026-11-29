// tui_sticky_test.go: 粘性偏好与解锁都在第 1 页 —— 模型表按逻辑名分组 (标题带剩余
// 倒计时, 只列最近用过的逻辑名), 偏好候选行标 *, Enter 置偏好 / c 清除, u 解锁;
// settings 页只管配置, 倒计时 / * / Enter / c 都不在那里。

package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stickyTestConfig 是第 1 页模型表用的 v1 配置: 两个 provider / 两把 key, 逻辑名 m1 的
// 候选链 [u1(real-1), u2(real-2)], m2 的候选链 [u2b(real-2b)]。
const stickyTestConfig = `{
    "listen": "127.0.0.1:8787",
    "log_path": "var/requests.jsonl",
    "providers": {
        "u1": {"base_url": "http://u1.invalid/v1"},
        "u2": {"base_url": "http://u2.invalid/v1"}
    },
    "api_keys": {
        "k1": {"env": "TOLLGATE_TUI_KEY_1"},
        "k2": {"env": "TOLLGATE_TUI_KEY_2"}
    },
    "models": {
        "real-1": {"name": "real-1"},
        "real-2": {"name": "real-2"},
        "real-2b": {"name": "real-2b"}
    },
    "upstreams": {
        "u1": {"provider": "u1", "key": "k1", "model": "real-1"},
        "u2": {"provider": "u2", "key": "k2", "model": "real-2"},
        "u2b": {"provider": "u2", "key": "k2", "model": "real-2b"}
    },
    "groups": {"m1": ["u1", "u2"], "m2": ["u2b"]}
}`

func stickyFixture(t *testing.T) string {
	t.Helper()
	cfg := filepath.Join(t.TempDir(), "tollgate.json")
	if err := os.WriteFile(cfg, []byte(stickyTestConfig), 0o600); err != nil {
		t.Fatalf("写配置: %v", err)
	}
	return cfg
}

// settings 模型列表的知识: store 在配置同目录 (llm-models.json 缺省不存在时退回
// FFF_HOME / ~/fff, 会读到真环境), 这里给一份与配置同形的 store。
func stickyStore(t *testing.T, cfg string) {
	t.Helper()
	store := filepath.Join(filepath.Dir(cfg), "llm-models.json")
	if err := os.WriteFile(store, []byte(`{
	  "providers": {
	    "u1": {"baseUrl": "http://u1.invalid/v1", "models": [{"id": "real-1"}]},
	    "u2": {"baseUrl": "http://u2.invalid/v1", "models": [{"id": "real-2"}, {"id": "real-2b"}]}
	  }
	}`), 0o600); err != nil {
		t.Fatalf("写 store: %v", err)
	}
}

// flowFixture 给第 1 页准备两行日志聚合 (m1/u1/real-1 更新, m2/u2/real-2 稍旧) 与
// 两个调度单元 (u1 身上有一个 quota 锁, 上游表因此铺出一列 quota)。
func flowFixture(t *testing.T) *tuiModel {
	t.Helper()
	cfg := stickyFixture(t)
	stickyStore(t, cfg)
	m := newTUIModel(cfg)
	m.tab = tabActive
	m.rateWin, m.window = time.Hour, 3*time.Hour
	now := time.Now()
	m.routes = map[string]*routeRow{
		"m1\x00u1\x00real-1": {Logical: "m1", Upstream: "u1", Model: "real-1",
			Reqs: 2, Total: 100, Last: now},
		"m2\x00u2\x00real-2": {Logical: "m2", Upstream: "u2", Model: "real-2",
			Reqs: 1, Total: 50, Last: now.Add(-time.Minute)},
	}
	m.pulse.Cands = []candView{
		{ID: "u1", SoftCap: 2, Groups: []candGroup{{Name: lockQuota, LockMs: 60000}}},
		{ID: "u2", SoftCap: 2},
	}
	return m
}

// 第 1 页模型表: 每组先来一行逻辑名标题, 有粘性偏好时接剩余倒计时 (mm:ss, 不带文字),
// 偏好候选行标 *; 表里不再用空行分组。
func TestModelTableGroupHeaderAndMark(t *testing.T) {
	m := flowFixture(t)
	m.pulse.Sticky = map[string]stickyView{
		"m1": {Upstream: "u1", Model: "real-1", RemainingMs: 272000}, // 4 分 32 秒
	}
	out := stripANSI(m.draw())
	if !strings.Contains(out, "m1  04:32") {
		t.Errorf("m1 组标题应带倒计时 04:32: %q", out)
	}
	if !strings.Contains(out, "*u1/real-1") {
		t.Errorf("偏好候选应标 *: %q", out)
	}
	if strings.Contains(out, "*u2/real-2") {
		t.Errorf("非偏好候选不该标 *: %q", out)
	}
	if strings.Contains(out, "剩余") || strings.Contains(out, "已失效") {
		t.Errorf("倒计时不应带文字前缀: %q", out)
	}
	// 标题紧跟第一行: 组与组之间不再有空行。
	lines := strings.Split(out, "\r\n")
	hdr, row := -1, -1
	for i, ln := range lines {
		if strings.Contains(ln, "m1  04:32") {
			hdr = i
		}
		if strings.Contains(ln, "u1/real-1") {
			row = i
		}
	}
	if hdr < 0 || row != hdr+1 {
		t.Errorf("m1 标题 (行 %d) 后面应紧跟它的行 (行 %d):\n%s", hdr+1, row+1, out)
	}
}

// 只列最近用过的逻辑名: 配置里有、但窗口内没有请求的逻辑名不会出现在模型表里
// (也不会多出一行空标题)。
func TestModelTableOnlyRecentLogicals(t *testing.T) {
	m := flowFixture(t)
	// 只留 m1 的行; m2 在配置与 store 里还在, 但没有最近数据。
	delete(m.routes, "m2\x00u2\x00real-2")
	out := stripANSI(m.draw())
	if !strings.Contains(out, "m1") {
		t.Errorf("最近用过的逻辑名应有标题: %q", out)
	}
	if strings.Contains(out, "m2") {
		t.Errorf("没用过的逻辑名不该出现: %q", out)
	}
}

// settings 页只管配置: 粘性倒计时 / * 标记都不在模型面板, Enter / c 也不再写服务。
func TestSettingsPageDropsSticky(t *testing.T) {
	var posted int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posted++
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	m := flowFixture(t)
	m.prio = newTuiEditor(m.cfgPath)
	m.tab = tabSettings
	m.stateURL = srv.URL
	m.pulse.Sticky = map[string]stickyView{
		"m1": {Upstream: "u1", Model: "real-1", RemainingMs: 272000},
	}
	out := stripANSI(m.draw())
	if strings.Contains(out, "04:32") {
		t.Errorf("settings 页不该再画粘性倒计时: %q", out)
	}
	if strings.Contains(out, "* ") || strings.Contains(out, "*u1/real-1") {
		t.Errorf("settings 页不该再标偏好候选: %q", out)
	}
	pending := []byte{}
	m.handleKey('\r', &pending)
	m.handleKey('c', &pending)
	if posted != 0 {
		t.Errorf("settings 页的 Enter / c 不该写服务, 实发 %d 次", posted)
	}
}

// Enter 把光标所在的模型行置为该逻辑名的粘性偏好 (POST /sticky), c 清除; 失败写反馈行。
// 逻辑名是组名时同样可以置 (组名对客户端与逻辑名无差别)。
func TestFlowStickyKeysPost(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.RawQuery)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	m := flowFixture(t)
	m.stateURL = srv.URL
	m.cur = flowCursor{table: 1, logical: "m2", up: "u2", model: "real-2"}
	pending := []byte{}
	send := func(b byte) {
		if quit := m.handleKey(b, &pending); quit {
			t.Fatalf("不该退出")
		}
	}
	send('\r')
	if len(got) != 1 || !strings.Contains(got[0], "logical=m2") ||
		!strings.Contains(got[0], "upstream=u2") || !strings.Contains(got[0], "model=real-2") {
		t.Fatalf("Enter 应 POST /sticky?logical=m2&upstream=u2&model=real-2, 实为 %v", got)
	}
	if !strings.Contains(m.flowMsg, "已置 m2 -> u2/real-2") {
		t.Errorf("成功应写反馈行: %q", m.flowMsg)
	}
	send('c')
	if len(got) != 2 || !strings.Contains(got[1], "logical=m2") ||
		strings.Contains(got[1], "upstream=") {
		t.Fatalf("c 应 POST 清除 (只带 logical), 实为 %v", got)
	}

	// 组名也是逻辑名: 日志里按组名记的行照样能置偏好。
	m.routes["g1\x00u1\x00real-1"] = &routeRow{Logical: "g1", Upstream: "u1", Model: "real-1",
		Reqs: 1, Last: time.Now()}
	m.cur = flowCursor{table: 1, logical: "g1", up: "u1", model: "real-1"}
	send('\r')
	if len(got) != 3 || !strings.Contains(got[2], "logical=g1") {
		t.Fatalf("组名也应能置偏好, 实为 %v", got)
	}

	// 失败: 服务端返回非 200, 反馈行写错误。
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("bad candidate"))
	}))
	defer failSrv.Close()
	mf := flowFixture(t)
	mf.stateURL = failSrv.URL
	mf.cur = flowCursor{table: 1, logical: "m1", up: "u1", model: "real-1"}
	mf.handleKey('\r', &pending)
	if !strings.Contains(mf.flowMsg, "置偏好失败") || !mf.flowErr {
		t.Errorf("失败应写反馈行: %q (err=%v)", mf.flowMsg, mf.flowErr)
	}
}

// u 解锁光标处的锁: 上游名 = 该调度单元下每个候选各发一次 (控制接口按 U 键过滤),
// 锁列 = 再加 kind, 模型行 = upstream + model。
func TestFlowUnlockPost(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.RawQuery)
		_, _ = w.Write([]byte(`{"cleared":2}`))
	}))
	defer srv.Close()

	m := flowFixture(t)
	m.stateURL = srv.URL
	// 该调度单元下两个候选 (U), 解锁按它们逐个发。
	m.pulse.Cands[0].Models = []candModelLock{
		{Upstream: "u1/real-1", Model: "real-1"},
		{Upstream: "u1/real-2", Model: "real-2"},
	}
	pending := []byte{}
	send := func() {
		if quit := m.handleKey('u', &pending); quit {
			t.Fatalf("不该退出")
		}
	}
	m.cur = flowCursor{table: 0, up: "u1", name: true}
	send()
	if len(got) != 2 || got[0] != "upstream=u1%2Freal-1" || got[1] != "upstream=u1%2Freal-2" {
		t.Fatalf("上游名应对每个候选各发一次, 实为 %v", got)
	}
	m.cur = flowCursor{table: 0, up: "u1", group: lockQuota}
	send()
	if len(got) != 4 || got[2] != "kind=quota&upstream=u1%2Freal-1" ||
		got[3] != "kind=quota&upstream=u1%2Freal-2" {
		t.Fatalf("锁列应带 upstream+kind, 实为 %v", got)
	}
	m.cur = flowCursor{table: 1, logical: "m1", up: "u1", model: "real-1"}
	send()
	if len(got) != 5 || got[4] != "model=real-1&upstream=u1" {
		t.Fatalf("模型行应带 upstream+model, 实为 %v", got)
	}
	if !strings.Contains(m.flowMsg, "已解锁") {
		t.Errorf("成功应写反馈行: %q", m.flowMsg)
	}
}

// 光标移动: 上游表与模型表按页面顺序连着走, 边界停住; h/l 在上游行里换目标格
// (上游名 / 默认组 / 命名组), 模型行只有一格。刚进来没有光标 (与 Esc 之后一样),
// 第一次 j 选第一行, k 选最后一行。模型表组内按配置候选链优先级排: m1 组
// real-1 > real-2 (候选链顺序), m2 组 real-2b (在 m2 候选链里) 在 real-2 (用过但
// 不在 m2 候选链) 之前; 没进过队列的 real-2 / real-2b 也占行。
func TestFlowCursorMoves(t *testing.T) {
	m := flowFixture(t)
	if !m.cur.off {
		t.Fatalf("刚进来不该有光标: %+v", m.cur)
	}
	m.flowMove(-1) // 没有光标时 k 直接选最后一行 (m2/u2/real-2, 用过但不在 m2 候选链)
	if m.cur.off || m.cur.table != 1 || m.cur.logical != "m2" || m.cur.model != "real-2" {
		t.Fatalf("没光标时 k 应选最后一行: %+v", m.cur)
	}
	m.cur = flowCursor{off: true} // 回到刚进来的状态
	m.flowMove(1)                 // 没有光标时 j 选第一行 (u1 上游名)
	if m.cur.off || m.cur.table != 0 || m.cur.up != "u1" || !m.cur.name {
		t.Fatalf("没光标时 j 应选第一行: %+v", m.cur)
	}
	m.flowMove(1) // -> u2
	if m.cur.table != 0 || m.cur.up != "u2" || !m.cur.name {
		t.Fatalf("j 应到 u2 的上游名: %+v", m.cur)
	}
	m.flowMove(1) // -> 第一行模型 (m1/u1/real-1, m1 候选链首选)
	if m.cur.table != 1 || m.cur.logical != "m1" || m.cur.model != "real-1" {
		t.Fatalf("j 应从上游表走到模型表第一行: %+v", m.cur)
	}
	m.flowMove(1) // -> 第二行模型 (m1/u2/real-2, 按优先级排 real-1 之后)
	if m.cur.logical != "m1" || m.cur.model != "real-2" {
		t.Fatalf("j 应到第二行模型: %+v", m.cur)
	}
	m.flowMove(1) // -> 第三行模型 (m2/u2/real-2b, m2 候选链首选)
	if m.cur.logical != "m2" || m.cur.model != "real-2b" {
		t.Fatalf("j 应到第三行模型: %+v", m.cur)
	}
	m.flowMove(1) // -> 第四行模型 (m2/u2/real-2, 不在 m2 候选链, 垫后)
	if m.cur.logical != "m2" || m.cur.model != "real-2" {
		t.Fatalf("j 应到第四行模型: %+v", m.cur)
	}
	m.flowMove(1) // 边界: 停住
	if m.cur.logical != "m2" || m.cur.model != "real-2" {
		t.Fatalf("最后一行再 j 应停住: %+v", m.cur)
	}
	m.flowMove(-1) // -> 第三行 (m2/u2/real-2b)
	if m.cur.logical != "m2" || m.cur.model != "real-2b" {
		t.Fatalf("k 应到第三行: %+v", m.cur)
	}
	m.flowMove(-1) // -> 第二行 (m1/u2/real-2)
	if m.cur.logical != "m1" || m.cur.model != "real-2" {
		t.Fatalf("k 应到第二行: %+v", m.cur)
	}
	m.flowMove(-1) // -> 第一行 (m1/u1/real-1)
	if m.cur.logical != "m1" || m.cur.model != "real-1" {
		t.Fatalf("k 应回到第一行模型: %+v", m.cur)
	}
	m.flowMove(-1) // 回到上游表末行
	if m.cur.table != 0 || m.cur.up != "u2" || !m.cur.name {
		t.Fatalf("模型表首行再 k 应回上游表末行: %+v", m.cur)
	}

	// h/l: u1 行有一列 quota 锁, 光标在上游名 -> quota 列 -> 不动。
	m.cur = flowCursor{table: 0, up: "u1", name: true}
	m.flowCol(1)
	if m.cur.name || m.cur.group != lockQuota {
		t.Fatalf("l 应到 quota 锁列: %+v", m.cur)
	}
	m.flowCol(1)
	if m.cur.name || m.cur.group != lockQuota {
		t.Fatalf("最后一格再 l 应停住: %+v", m.cur)
	}
	m.flowCol(-1)
	if !m.cur.name {
		t.Fatalf("h 应回到上游名: %+v", m.cur)
	}
	// 模型行 h/l 不动 (只有 上游/模型 一格)。
	m.cur = flowCursor{table: 1, logical: "m1", up: "u1", model: "real-1"}
	m.flowCol(1)
	if m.cur.table != 1 || m.cur.logical != "m1" {
		t.Fatalf("模型行 h/l 不该动: %+v", m.cur)
	}
}

// 光标锚在行内容上: 组的最近时间变了 (组序重排) 光标仍钉在原行, 不会被行号带偏。
func TestFlowCursorAnchorsRow(t *testing.T) {
	m := flowFixture(t)
	m.cur = flowCursor{table: 1, logical: "m2", up: "u2", model: "real-2"}
	m.routes["m1\x00u1\x00real-1"].Last = time.Now().Add(time.Minute) // m1 组更新
	_ = m.draw()
	if m.cur.table != 1 || m.cur.logical != "m2" || m.cur.model != "real-2" {
		t.Fatalf("行序变了光标应跟着内容: %+v", m.cur)
	}
	// 锚点行不在了: 退到同表第一行。
	delete(m.routes, "m2\x00u2\x00real-2")
	_ = m.draw()
	if m.cur.table != 1 || m.cur.logical != "m1" {
		t.Fatalf("锚点行没了应退到同表首行: %+v", m.cur)
	}
}

// 光标格反显: 上游表选中锁列、模型表选中 上游/模型 时, 该格以反显开头 (格内颜色
// 保留, 每个 reset 后补一次反显)。
func TestFlowCursorHighlight(t *testing.T) {
	m := flowFixture(t)
	m.cur = flowCursor{table: 0, up: "u1", group: lockQuota}
	raw := m.draw()
	if !strings.Contains(raw, tuiRev+tuiRedBright+"01:00") {
		t.Errorf("选中的锁列应反显 (带锁色): %q", raw)
	}

	m.cur = flowCursor{table: 1, logical: "m1", up: "u1", model: "real-1"}
	raw = m.draw()
	// 选中的模型行: 反显从标记位起 (行前缀反显 + 首格反显, 这里无星号 = 2 空格)。
	if !strings.Contains(raw, tuiRev+"  "+tuiRev+m.upColors["u1"]+"u1") {
		t.Errorf("选中的模型行应反显 上游/模型 格: %q", raw)
	}
}

// 操作反馈单独占键位提示上方一行: 不与键位提示混排 (80 列下键位行也不会被反馈挤掉
// 末尾的 q 退出), 没有反馈时不占行。
func TestFlowMessageAboveHint(t *testing.T) {
	openTestPTY(t, 30, 80)
	m := flowFixture(t)
	m.flowOK("已置 m1 -> u1/real-1")
	raw := m.draw()
	lines := strings.Split(strings.TrimRight(stripANSI(raw), "\r\n"), "\r\n")
	hint, msg := -1, -1
	for i, ln := range lines {
		if strings.Contains(ln, "hjkl 光标") {
			hint = i
		}
		if strings.Contains(ln, "已置 m1 -> u1/real-1") {
			msg = i
		}
	}
	if hint < 0 {
		t.Fatalf("缺少键位行:\n%s", strings.Join(lines, "\n"))
	}
	if msg != hint-1 {
		t.Errorf("反馈应在键位行正上方一行 (反馈行 %d, 键位行 %d):\n%s",
			msg+1, hint+1, strings.Join(lines, "\n"))
	}
	if strings.Contains(lines[hint], "已置") {
		t.Errorf("反馈不该混进键位行: %q", lines[hint])
	}
	if !strings.Contains(lines[hint], "q 退出") {
		t.Errorf("80 列下键位行应保住 q 退出: %q", lines[hint])
	}
	if !strings.Contains(raw, tuiYell+tuiIndent+"已置 m1 -> u1/real-1") {
		t.Errorf("成功反馈应是黄字:")
	}

	// 失败反馈红字; 清掉反馈后不再占行 (键位行回到最后一行)。
	m.flowFail("置偏好失败: 测试")
	lines = strings.Split(strings.TrimRight(stripANSI(m.draw()), "\r\n"), "\r\n")
	if last := lines[len(lines)-1]; strings.Contains(last, "置偏好失败") {
		t.Errorf("失败反馈也不该混进键位行: %q", last)
	}
	if !strings.Contains(lines[len(lines)-2], "置偏好失败") {
		t.Errorf("失败反馈应在键位行上方一行: %q", lines[len(lines)-2])
	}
	m.flowMsg, m.flowErr = "", false
	lines = strings.Split(strings.TrimRight(stripANSI(m.draw()), "\r\n"), "\r\n")
	if !strings.Contains(lines[len(lines)-1], "hjkl 光标") {
		t.Errorf("没有反馈时键位行就是最后一行: %q", lines[len(lines)-1])
	}
}
