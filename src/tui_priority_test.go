// tui_priority_test.go: settings 页 (调度参数 + 权重编辑) 的守成测试: 存盘口径、候选顺序与生成器一致、
// 键位与未保存守门、渲染不越界。
package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// store 只带模型列表与模型参数, 不再有 tollgate_* 权重字段。
const prioTestStore = `{
    "providers": {
        "ustc": {
            "api": "openai-completions",
            "apiKey": "$USTC_API_KEY",
            "baseUrl": "https://ustc.invalid/v1",
            "models": [
                {
                    "contextWindow": 1000000,
                    "id": "deepseek-flash"
                },
                {
                    "contextWindow": 1000000,
                    "id": "deepseek-flash-2"
                }
            ]
        },
        "group": {
            "api": "openai-responses",
            "apiKey": "$GROUP_API_KEY",
            "baseUrl": "http://group.invalid/v1",
            "models": [
                {
                    "id": "deepseek-v4.1-flash"
                },
                {
                    "id": "solo"
                }
            ]
        },
        "tg": {
            "baseUrl": "http://127.0.0.1:8787/v1",
            "kind": "proxy",
            "models": [
                {
                    "id": "deepseek-v4.1-flash"
                }
            ]
        }
    }
}
`

// 权重在配置的 upstreams / upstreams[].models 上 (priority / alias / billing)。
const prioTestConfig = `{
    "listen": "127.0.0.1:8787",
    "log_path": "var/requests.jsonl",
    "x_unknown": {
        "keep": true
    },
    "upstreams": [
        {
            "id": "ustc",
            "base_url": "https://ustc.invalid/v1",
            "auth_header": "Authorization",
            "key_env": "USTC_API_KEY",
            "headers": {},
            "include_usage": true,
            "priority": 0,
            "models": [
                {
                    "id": "deepseek-flash",
                    "priority": 2,
                    "alias": "deepseek-v4.1-flash"
                },
                {
                    "id": "deepseek-flash-2",
                    "priority": 0,
                    "alias": "deepseek-v4.1-flash"
                }
            ]
        },
        {
            "id": "group",
            "base_url": "http://group.invalid/v1",
            "priority": 3,
            "models": [
                {
                    "id": "deepseek-v4.1-flash",
                    "priority": 0,
                    "alias": "deepseek-v4.1-flash"
                },
                {
                    "id": "solo",
                    "priority": 5,
                    "alias": "solo"
                }
            ]
        }
    ]
}
`

// prioFixture 落一份 store + 配置到临时目录, 返回 (store 路径, 配置路径)。
func prioFixture(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	store := filepath.Join(dir, "llm-models.json")
	cfg := filepath.Join(dir, "tollgate.json")
	if err := os.WriteFile(store, []byte(prioTestStore), 0o600); err != nil {
		t.Fatalf("写 store: %v", err)
	}
	if err := os.WriteFile(cfg, []byte(prioTestConfig), 0o600); err != nil {
		t.Fatalf("写配置: %v", err)
	}
	return store, cfg
}

func candIDs(cands []tuiPrioCand) []string {
	out := make([]string, 0, len(cands))
	for _, c := range cands {
		out = append(out, c.provider+"/"+c.modelID)
	}
	return out
}

// upByID 从配置 JSON 里按 id 找上游条目 (存盘后的上游顺序 = 优先级降序, 按 id 找更稳)。
func upByID(t *testing.T, cfgPath string, id string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("读配置: %v", err)
	}
	var top map[string]any
	if err := json.Unmarshal(b, &top); err != nil {
		t.Fatalf("配置不是合法 JSON: %v", err)
	}
	list, _ := top["upstreams"].([]any)
	for _, raw := range list {
		if up, ok := raw.(map[string]any); ok && up["id"] == id {
			return up
		}
	}
	t.Fatalf("配置里没有上游 %s:\n%s", id, b)
	return nil
}

// oldCfgDoc 是设置页编辑器当前仍在读写的老配置形状 (upstreams[] + models[] 带
// priority / alias)。运行时加载器已改成 v1 (五张表 + groups), 但设置页编辑器与生成器
// 还没迁移 (设计 §11 第 5 / 6 批), 所以本文件对存盘结果的断言按老形状解析。
type oldCfgDoc struct {
	Listen        string     `json:"listen"`
	LogPath       string     `json:"log_path"`
	IntervalSec   float64    `json:"interval_sec"`
	SemWaitSec    float64    `json:"sem_wait_sec"`
	PerfWindowSec float64    `json:"perf_window_sec"`
	ProbeEnabled  *bool      `json:"probe_enabled"`
	Upstreams     []oldUpDoc `json:"upstreams"`
}

// oldUpDoc 是老形状里的一条上游: 权重在 provider 条目与模型条目上。
type oldUpDoc struct {
	ID       string           `json:"id"`
	Priority int              `json:"priority"`
	Models   []map[string]any `json:"models"`
}

// readOldCfg 按老形状解析一份配置文本 (存盘 / 生成器输出)。
func readOldCfg(t *testing.T, path string) oldCfgDoc {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读配置: %v", err)
	}
	var doc oldCfgDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("配置不是合法 JSON: %v", err)
	}
	return doc
}

// oldAliasOrder 按设置页与生成器同一套排序规则 (模型优先级降序 -> provider 优先级降序 ->
// 上游顺序 -> 模型 id) 展开一份老形状配置的候选链: 用来核对两边口径是否漂移。
func oldAliasOrder(doc oldCfgDoc) map[string][]string {
	type item struct {
		alias          string
		up, mid        string
		modelPrio      int
		provPrio       int
		upOrder, midOr int
	}
	items := make([]item, 0)
	for ui, up := range doc.Upstreams {
		for mi, m := range up.Models {
			id := modelID(m)
			if id == "" {
				continue
			}
			alias, _ := m["alias"].(string)
			if alias == "" {
				alias = id
			}
			items = append(items, item{alias, up.ID, id, prioOf(m), up.Priority, ui, mi})
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.modelPrio != b.modelPrio {
			return a.modelPrio > b.modelPrio
		}
		if a.provPrio != b.provPrio {
			return a.provPrio > b.provPrio
		}
		if a.upOrder != b.upOrder {
			return a.upOrder < b.upOrder
		}
		if a.midOr != b.midOr {
			return a.midOr < b.midOr
		}
		return a.mid < b.mid
	})
	out := map[string][]string{}
	for _, it := range items {
		if it.modelPrio < 0 || it.provPrio < 0 {
			continue // 负优先级 = 停用, 不进候选
		}
		out[it.alias] = append(out[it.alias], it.up+"/"+it.mid)
	}
	return out
}

// 候选顺序 = 模型优先级降序 -> provider 优先级降序 -> 上游顺序 -> 模型 id;
// 本代理自己 (kind=proxy) 与黑名单里的模型都不该出现在列表里。
func TestPrioCandidateOrder(t *testing.T) {
	_, cfg := prioFixture(t)
	e := newTuiEditor(cfg)
	if !e.usable() {
		t.Fatalf("编辑器装载失败: %v", e.err)
	}
	if got := strings.Join(e.providers, ","); got != "group,ustc" {
		t.Fatalf("上游应按优先级降序 (group 3 > ustc 0, 代理自身排除), 得到 %q", got)
	}
	cands := e.candsFor("deepseek-v4.1-flash")
	want := []string{"ustc/deepseek-flash", "group/deepseek-v4.1-flash", "ustc/deepseek-flash-2"}
	if got := candIDs(cands); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("候选顺序不对:\n得到 %v\n期望 %v", got, want)
	}
	if e.candsFor("solo") == nil {
		t.Errorf("单候选别名也该有候选链")
	}
	if rows := e.filtered(); len(rows) != 4 {
		t.Errorf("列表应是 4 行 (ustc 2 + group 2, 代理自身的模型不算), 得到 %d", len(rows))
	}
}

// 热重载 (settings 页 h / SIGHUP) 后第 3 页应跟随磁盘上的新配置重建列表与 gate 参数;
// 有未保存改动时不动编辑器, 避免覆盖用户手上的编辑。
func TestSettingsHotReloadRefreshesEditor(t *testing.T) {
	_, cfg := prioFixture(t)

	read := func(t *testing.T, path string) map[string]any {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("读配置: %v", err)
		}
		var top map[string]any
		if err := json.Unmarshal(b, &top); err != nil {
			t.Fatalf("配置不是合法 JSON: %v", err)
		}
		return top
	}
	write := func(t *testing.T, path string, top map[string]any) {
		t.Helper()
		out, err := json.MarshalIndent(top, "", "    ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, out, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	setPri := func(t *testing.T, top map[string]any, id string, v int) {
		t.Helper()
		list, _ := top["upstreams"].([]any)
		for _, raw := range list {
			if up, ok := raw.(map[string]any); ok && up["id"] == id {
				up["priority"] = v
				return
			}
		}
		t.Fatalf("配置里没有上游 %s", id)
	}

	// 先给配置加一个 gate 参数, 才能验证 gate 跟随热重载。
	top := read(t, cfg)
	top["interval_sec"] = 1.0
	write(t, cfg, top)

	m := newTUIModel(cfg)
	m.prio = newTuiEditor(cfg)
	if !m.prio.usable() {
		t.Fatalf("编辑器装载失败: %v", m.prio.err)
	}
	if m.prio.gate.IntervalMs != 1000 {
		t.Fatalf("gate 应读到 interval_sec=1: %d", m.prio.gate.IntervalMs)
	}
	if got := strings.Join(m.prio.providers, ","); got != "group,ustc" {
		t.Fatalf("初始应按优先级降序 (group 3 > ustc 0): %q", got)
	}

	// 有未保存改动: 热重载不动编辑器 (列表仍是旧快照)。
	m.prio.dirty = true
	if st := m.prio.reloadFromDisk(); st != "有未保存改动, 列表未刷新" {
		t.Fatalf("脏态应跳过重建: %q", st)
	}
	if got := strings.Join(m.prio.providers, ","); got != "group,ustc" {
		t.Fatalf("脏态热重载不该改列表: %q", got)
	}
	m.prio.dirty = false

	// 磁盘上改配置: gate 参数 + 把 ustc 提到 group 前, 再走 h 键同一条路 (prioHup)。
	top = read(t, cfg)
	top["interval_sec"] = 2.5
	setPri(t, top, "ustc", 10)
	write(t, cfg, top)
	m.reloadFn = func() error { return nil }
	m.prioHup()
	if !strings.Contains(m.prio.message, "列表已刷新") {
		t.Fatalf("h 热加载后应写刷新信息: %q", m.prio.message)
	}
	if m.prio.gate.IntervalMs != 2500 {
		t.Errorf("gate 应跟随新配置 (interval_sec=2.5): %d", m.prio.gate.IntervalMs)
	}
	if got := strings.Join(m.prio.providers, ","); got != "ustc,group" {
		t.Errorf("provider 顺序应随优先级热更新 (ustc 10 > group 3): %q", got)
	}
	if m.prio.dirty || m.prio.gateDirty {
		t.Error("刷新后不该有未保存状态")
	}
}

// 候选顺序必须和生成器落进配置的一致 —— 这是当初手写排序最怕漂移的地方,
// 所以直接拿真生成器跑一遍对答案 (没 python3 就跳过)。生成器输出已无顶层 aliases,
// 逻辑名在 models[].alias 上, 测试用 cfg.rebuildAliases() 重建出候选表再对照。
func TestPrioOrderMatchesGenerator(t *testing.T) {
	store, cfg := prioFixture(t)
	root := repoRootFor(cfg)
	gen := filepath.Join(root, "scripts", "gen_tollgate_config.py")
	if _, err := os.Stat(gen); err != nil {
		t.Skipf("生成器不在: %v", err)
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("没有 python3")
	}
	cmd := exec.Command("python3", gen, "--dry-run", "--fff-dir", filepath.Dir(store),
		"--out", cfg, "--providers", "ustc,group")
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Skipf("生成器跑不起来 (跳过): %v %s", err, stderr.String())
	}
	var generated oldCfgDoc
	if err := json.Unmarshal(out, &generated); err != nil {
		t.Fatalf("生成器输出不是合法配置: %v", err)
	}
	want := oldAliasOrder(generated)
	e := newTuiEditor(cfg)
	if !e.usable() {
		t.Fatalf("编辑器装载失败: %v", e.err)
	}
	for alias, pairs := range want {
		got := candIDs(e.candsFor(alias))
		if strings.Join(got, " ") != strings.Join(pairs, " ") {
			t.Errorf("别名 %s 的候选顺序与生成器不一致:\n预览 %v\n生成 %v", alias, got, pairs)
		}
	}
}

// 存盘: 权重写进配置 (upstreams/models 的 priority), 数值原样 (不出现 .0)、没动过的字段还在、
// 2 空格缩进、不留 .tmp; store 保持原状 (权重不在 store)。
func TestPrioSaveRoundTrip(t *testing.T) {
	store, cfg := prioFixture(t)
	e := newTuiEditor(cfg)
	e.adjust(5) // 选中行是 ustc/deepseek-flash (M2)
	e.saveWeights()
	if e.dirty {
		t.Fatalf("存盘后不该还是脏的: %s", e.message)
	}
	b, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatalf("读回: %v", err)
	}
	if !bytes.Contains(b, []byte("\n  \"upstreams\"")) {
		t.Errorf("缩进应为 2 空格:\n%s", b[:80])
	}
	if !bytes.HasSuffix(b, []byte("}\n")) {
		t.Errorf("结尾应有一个换行")
	}
	if _, err := os.Stat(cfg + ".tmp"); err == nil {
		t.Errorf("不该留下 .tmp")
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("存出来的不是 JSON: %v", err)
	}
	if _, ok := got["x_unknown"]; !ok {
		t.Errorf("没动过的字段丢了: %v", got)
	}
	ustc := upByID(t, cfg, "ustc")
	if prio := prioOf(ustc); prio != 0 {
		t.Errorf("provider 优先级不该被动过, 得到 %d", prio)
	}
	models := modelsOf(ustc)
	if len(models) != 2 || prioOf(models[0]) != 7 {
		t.Errorf("模型优先级应为 7, 得到 %v", models)
	}
	if !bytes.Contains(b, []byte("\"priority\": 7")) {
		t.Errorf("存盘把整数写成了别的形式:\n%s", b)
	}
	// store 不该被动过 (权重已不在 store)。
	bs, err := os.ReadFile(store)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(bs, []byte("priority")) {
		t.Errorf("store 不该带权重字段:\n%s", bs)
	}
}

// 键位: 调值夹到 0、/ 过滤输入、provider 面板、未保存守门 (第一次 q 不退出)。
func TestPrioKeys(t *testing.T) {
	_, cfg := prioFixture(t)
	m := newTUIModel(cfg)
	m.prio = newTuiEditor(cfg)
	m.tab = tabSettings
	pending := []byte{}
	key := func(b byte) bool {
		quit := m.handleKey(b, &pending)
		if quit {
			t.Fatal("不该在这一步退出")
		}
		return quit
	}

	// 选中 ustc/deepseek-flash (M2, 优先级 2): 减 3 次到 -1 (负值 = 停用, 下限)。
	// 停用后该行仍显示, 光标钉在原行; 再按 - 停在 -1 不再减, + 调回 0。
	row := m.prio.selected()
	if row == nil || row.provider+"/"+modelID(row.model) != "ustc/deepseek-flash" {
		t.Fatalf("初始选中应为 ustc/deepseek-flash, 得到 %+v", row)
	}
	target := row.model
	for i := 0; i < 3; i++ {
		key('-')
	}
	if got := prioOf(target); got != -1 {
		t.Fatalf("优先级应能减到 -1 (停用), 得到 %d", got)
	}
	if got := prioOf(m.prio.selected().model); got != -1 {
		t.Fatalf("停用后该行应保持选中, 得到 %d", got)
	}
	for i := 0; i < 2; i++ {
		key('-')
	}
	if got := prioOf(target); got != -1 {
		t.Fatalf("到 -1 后再按 - 应停在 -1, 得到 %d", got)
	}
	// 候选顺序里仍含停用模型, 排最后 (优先级最低)。
	if got := candIDs(m.prio.candsFor("deepseek-v4.1-flash")); strings.Join(got, " ") != "group/deepseek-v4.1-flash ustc/deepseek-flash-2 ustc/deepseek-flash" {
		t.Fatalf("停用模型应在候选顺序里排最后: %v", got)
	}
	key('+')
	if got := prioOf(m.prio.selected().model); got != 0 {
		t.Fatalf("加一后应为 0, 得到 %d", got)
	}

	// 模型面板的 = 不再直接输入权重: 只提示用 +/- 调整, 权重不变、不开输入态。
	key('=')
	if m.prio.prompt != nil {
		t.Fatalf("模型面板的 = 不该开输入态")
	}
	if !strings.Contains(m.prio.message, "+/-") {
		t.Errorf("模型面板的 = 应提示用 +/- 调整: %q", m.prio.message)
	}
	if got := prioOf(m.prio.selected().model); got != 0 {
		t.Fatalf("模型面板的 = 不该改权重, 得到 %d", got)
	}

	// "/" 过滤: 只留 group 的行。
	key('/')
	for _, b := range []byte("group") {
		key(b)
	}
	key('\r')
	if rows := m.prio.filtered(); len(rows) != 2 {
		t.Fatalf("过滤 group 应剩 2 行, 得到 %d", len(rows))
	}

	// p 换到 provider 面板并按 + 调 provider 优先级。
	key('p')
	if m.prio.focus != 1 {
		t.Fatalf("p 之后焦点应在 provider 面板")
	}
	key('+')
	if got := prioOf(m.prio.provEntry("ustc")); got != 1 {
		t.Fatalf("provider 优先级应为 1, 得到 %d", got)
	}

	// 未保存: 第一次 q 只提示, 第二次才放行。
	if quit := m.handleKey('q', &pending); quit {
		t.Fatalf("有未保存改动时第一次 q 不该退出")
	}
	if !strings.Contains(m.prio.message, "未保存") {
		t.Errorf("应提示未保存: %q", m.prio.message)
	}
	if quit := m.handleKey('q', &pending); !quit {
		t.Fatalf("第二次 q 应放弃改动退出")
	}
}

// 负优先级 (下限 -1) = 停用: adjust 钳到 -1 (钳位在 setPrio), 存盘写进配置的 priority;
// 该行保持显示 (列表在, 候选顺序里排最后), 重读后仍是停用; provider 优先级不受影响。
func TestPrioNegativeDisableClampAndVisible(t *testing.T) {
	store, cfg := prioFixture(t)
	e := newTuiEditor(cfg)
	row := e.selected()
	if row == nil || row.provider+"/"+modelID(row.model) != "ustc/deepseek-flash" {
		t.Fatalf("初始选中应为 ustc/deepseek-flash, 得到 %+v", row)
	}
	target := row.model
	e.adjust(-10) // 2 -> 钳到 -1
	if got := prioOf(target); got != -1 {
		t.Fatalf("优先级下限应为 -1, 得到 %d", got)
	}
	if got := candIDs(e.candsFor("deepseek-v4.1-flash")); strings.Join(got, " ") != "group/deepseek-v4.1-flash ustc/deepseek-flash-2 ustc/deepseek-flash" {
		t.Fatalf("停用模型应在候选顺序里排最后: %v", got)
	}
	if rows := e.filtered(); len(rows) != 4 {
		t.Fatalf("停用后该行仍应显示 (列表 4 行), 得到 %d", len(rows))
	}
	e.saveWeights()
	b, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte("\"priority\": -1")) {
		t.Errorf("存盘应为 -1:\n%s", b)
	}
	if bs, err := os.ReadFile(store); err != nil || bytes.Contains(bs, []byte("priority")) {
		t.Errorf("store 不该带权重字段")
	}
	// 重读配置: -1 原样读回, 行仍可见, provider 优先级不受影响。
	e2 := newTuiEditor(cfg)
	if got := prioOf(e2.provEntry("ustc")); got != 0 {
		t.Fatalf("provider 优先级不该被模型调整动到, 得到 %d", got)
	}
	gotRows := e2.filtered()
	if len(gotRows) != 4 {
		t.Fatalf("重读后停用行仍应显示, 得到 %d", len(gotRows))
	}
	for _, r := range gotRows {
		if r.provider == "ustc" && modelID(r.model) == "deepseek-flash" && prioOf(r.model) != -1 {
			t.Fatalf("重读后停用模型应为 -1, 得到 %d", prioOf(r.model))
		}
	}
	// 从停用往上调回: 加号走 setPrio 同一条路, 再减仍停在 -1。
	probe := e2.selected()
	if probe == nil {
		t.Fatal("该有选中行")
	}
	probeModel := probe.model
	e2.adjust(-1)
	if got := prioOf(probeModel); got != -1 {
		t.Fatalf("已在 -1 再减应仍停在 -1, 得到 %d", got)
	}
	e2.adjust(4) // -1 -> 3
	if got := prioOf(probeModel); got != 3 {
		t.Fatalf("3 应能正常写入 (从停用调回), 得到 %d", got)
	}
}

// setPrio 的钳位: -1 是停用下限, 更小的值一律钳到 -1; 非负值原样写入。
// 两个面板都已不支持直接输入数值, 钳位是 adjust 唯一会走到的路径。
func TestSetPrioClampsAtMinusOne(t *testing.T) {
	m := map[string]any{}
	setPrio(m, -999)
	if got := prioOf(m); got != -1 {
		t.Fatalf("低于 -1 应钳到 -1, 得到 %d", got)
	}
	setPrio(m, 7)
	if got := prioOf(m); got != 7 {
		t.Fatalf("非负值应原样写入, 得到 %d", got)
	}
}

// Provider 负优先级 (下限 -1) = 停用整家: 面板仍显示 (可调回), 但它的模型不进候选
// 顺序与模型列表; 调回非负后全部恢复。与生成器同一口径 (见 TestSettingsRegenerateKeepsDisabledProvider)。
func TestProviderNegativeDisableAndRestore(t *testing.T) {
	_, cfg := prioFixture(t)
	e := newTuiEditor(cfg)
	if !e.usable() {
		t.Fatalf("编辑器装载失败: %v", e.err)
	}
	if got := strings.Join(e.providers, ","); got != "group,ustc" {
		t.Fatalf("初始应按优先级降序, 得到 %q", got)
	}
	// 把 group (优先级 3) 减到 -1: 停用整家。
	e.focus = 1
	for i, n := range e.providers {
		if n == "group" {
			e.provSel = i
		}
	}
	e.adjust(-10) // 3 -> 钳到 -1
	if got := prioOf(e.provEntry("group")); got != -1 {
		t.Fatalf("provider 优先级应能到 -1, 得到 %d", got)
	}
	// 已经在 -1 时再减仍停在 -1 (钳位在 setPrio)。
	e.adjust(-1)
	if got := prioOf(e.provEntry("group")); got != -1 {
		t.Fatalf("已在 -1 再减应仍停在 -1, 得到 %d", got)
	}
	// 面板里仍在 (可调回), 按优先级降序排到后面。
	stillThere := false
	for _, n := range e.providers {
		if n == "group" {
			stillThere = true
		}
	}
	if !stillThere {
		t.Fatalf("停用的 provider 仍应在面板里, 得到 %v", e.providers)
	}
	if e.providers[0] != "ustc" {
		t.Errorf("停用后 group 应排到后面, 得到 %v", e.providers)
	}
	// 模型列表与候选顺序都不再含 group 的模型。
	for _, row := range e.filtered() {
		if row.provider == "group" {
			t.Errorf("停用 provider 的模型不该出现在模型列表: %s/%s", row.provider, modelID(row.model))
		}
	}
	if got := candIDs(e.candsFor("deepseek-v4.1-flash")); strings.Join(got, " ") != "ustc/deepseek-flash ustc/deepseek-flash-2" {
		t.Errorf("停用后候选只该剩 ustc 的: %v", got)
	}
	if e.candsFor("solo") != nil {
		t.Errorf("group 被停用后 solo 别名不该再有候选")
	}
	// 调回 3: 模型与候选全部恢复。
	e.adjust(4) // -1 -> 3
	if got := prioOf(e.provEntry("group")); got != 3 {
		t.Fatalf("调回后应为 3, 得到 %d", got)
	}
	if got := candIDs(e.candsFor("deepseek-v4.1-flash")); strings.Join(got, " ") != "ustc/deepseek-flash group/deepseek-v4.1-flash ustc/deepseek-flash-2" {
		t.Errorf("调回后候选顺序应恢复原样: %v", got)
	}
	if e.candsFor("solo") == nil {
		t.Errorf("调回后 solo 别名应有候选")
	}
}

// 生成器视角: provider 负优先级 = 整家不进 aliases (停用模型同样只在 upstreams 保留);
// 它留在 upstreams 里带负优先级, 这样权重不丢、TUI 可调回 (与停用前的行为不同: 旧的
// 停用 provider 会整家从 upstreams 退出, 现在保留是为了让权重有地方存)。
func TestSettingsRegenerateKeepsDisabledProvider(t *testing.T) {
	dir := t.TempDir()
	store := `{"providers": {
		"ustc": {"apiKey": "$USTC_API_KEY", "baseUrl": "https://u.invalid/v1",
			"models": [{"id": "m1"}]},
		"group": {"apiKey": "$GROUP_API_KEY", "baseUrl": "http://g.invalid/v1",
			"models": [{"id": "solo"}]}
	}}`
	cfgText := `{
		"listen": "127.0.0.1:8787",
		"upstreams": [
			{"id": "ustc", "base_url": "https://u.invalid/v1", "priority": 0,
			 "models": [{"id": "m1", "priority": 0, "alias": "g"}]},
			{"id": "group", "base_url": "http://g.invalid/v1", "priority": -1,
			 "models": [{"id": "solo", "priority": 0, "alias": "solo"}]}
		]
	}`
	if err := os.WriteFile(filepath.Join(dir, "llm-models.json"), []byte(store), 0o600); err != nil {
		t.Fatalf("写 store: %v", err)
	}
	cfg := filepath.Join(dir, "tollgate.json")
	if err := os.WriteFile(cfg, []byte(cfgText), 0o600); err != nil {
		t.Fatalf("写配置: %v", err)
	}
	root := repoRootFor(cfg)
	gen := filepath.Join(root, "scripts", "gen_tollgate_config.py")
	if _, err := os.Stat(gen); err != nil {
		t.Skipf("生成器不在: %v", err)
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("没有 python3")
	}
	cmd := exec.Command("python3", gen, "--dry-run", "--fff-dir", dir,
		"--out", cfg, "--providers", "ustc,group")
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("生成器跑不起来: %v %s", err, stderr.String())
	}
	got := oldCfgDoc{}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("生成器输出不是合法配置: %v", err)
	}
	// 停用的 provider 留在 upstreams, 带负优先级 (权重保留, TUI 可调回)。
	seenGroup := false
	for _, u := range got.Upstreams {
		if u.ID == "group" {
			seenGroup = true
			if u.Priority != -1 {
				t.Errorf("停用 provider 应保留负优先级, 得到 %d", u.Priority)
			}
		}
	}
	if !seenGroup {
		t.Errorf("停用的 provider 应留在 upstreams: %v", got.Upstreams)
	}
	// 展开出的候选表里不该有停用 provider 的候选。
	chain := oldAliasOrder(got)
	for alias, pairs := range chain {
		for _, p := range pairs {
			if strings.HasPrefix(p, "group/") {
				t.Errorf("停用 provider 不该出现在候选里: %s = %v", alias, pairs)
			}
		}
	}
	if pairs := chain["g"]; len(pairs) != 1 || !strings.HasPrefix(pairs[0], "ustc/") {
		t.Errorf("别名 g 应只剩 ustc 候选, 得到 %v", pairs)
	}
}

// 页签: 3 键进 settings; settings 页的 h 是热加载 (失败也只报错, 不切页);
// 状态页的 h/bash 语义不变。
func TestPrioTabScopedKeys(t *testing.T) {
	_, cfg := prioFixture(t)
	m := newTUIModel(cfg)
	pending := []byte{}
	m.handleKey('3', &pending)
	if m.tab != tabSettings || m.prio == nil {
		t.Fatalf("3 应进 settings 页并装载编辑器 (tab=%d)", m.tab)
	}
	// 把 root 指到空目录: h 会去跑不存在的 deploy/tollgate.sh, 只该报错。
	m.prio.root = t.TempDir()
	m.handleKey('h', &pending)
	if m.tab != tabSettings {
		t.Fatalf("settings 页的 h 是热加载, 不该切页 (tab=%d)", m.tab)
	}
	if !strings.Contains(m.prio.message, "hup 失败") {
		t.Errorf("hup 失败应写进瞬时结果: %q", m.prio.message)
	}
	// 状态页: 左右方向键仍是切页 (h/l 让给了行光标), r 仍是重读日志。
	m.handleKey('1', &pending)
	m.scanned = 7
	m.handleKey('r', &pending)
	if m.scanned != 0 {
		t.Errorf("状态页的 r 应重读日志")
	}
	m.handleKey(0x1b, &pending)
	m.handleKey('[', &pending)
	m.handleKey('D', &pending)
	if m.tab != tabSettings {
		t.Errorf("active 页按左键应回绕到最后一个页签 (settings), 得到 %d", m.tab)
	}

}

// 渲染: 每行不越界、页签里有 settings、未保存可见; 没有编辑器也不能崩。
func TestPrioDraw(t *testing.T) {
	_, cfg := prioFixture(t)
	m := newTUIModel(cfg)
	m.prio = newTuiEditor(cfg)
	m.tab = tabSettings
	m.prio.adjust(1)
	frame := m.draw()
	lines := strings.Split(strings.TrimRight(frame, "\n"), "\n")
	if len(lines) != 30 { // tuiSize() 非 TTY 时是 100x30
		t.Fatalf("帧应是 30 行, 得到 %d", len(lines))
	}
	for i, line := range lines {
		// 行尾的 \r 不对应显示列, 量宽度前先去掉 (状态行顶部内容仍在 100 列内)。
		if w := tuiWidth(strings.TrimSuffix(line, "\r")); w > 100 {
			t.Errorf("第 %d 行宽 %d 超过 100: %q", i+1, w, line)
		}
	}
	if !strings.Contains(frame, "settings") {
		t.Errorf("页签里应有 settings: %q", lines[0])
	}
	if !strings.Contains(frame, "[优先级未保存]") {
		t.Errorf("改了没存应显示 [优先级未保存]")
	}
	if strings.Contains(frame, "预览") {
		t.Errorf("候选预览栏已移除, 模型列表应分两栏")
	}
	if !strings.Contains(frame, tuiTitle+"deepseek-v4.1-flash"+tuiReset) ||
		!strings.Contains(frame, tuiTitle+"solo"+tuiReset) {
		t.Errorf("模型列表应按逻辑名分组 (缺分组标题 deepseek-v4.1-flash / solo)")
	}

	// store / 配置读不到时只报错, 不 panic (把 FFF_HOME 指到空目录, 免得退回真 store)。
	t.Setenv("FFF_HOME", t.TempDir())
	bad := newTUIModel(filepath.Join(t.TempDir(), "nope.json"))
	bad.prio = newTuiEditor(bad.cfgPath)
	bad.tab = tabSettings
	bad.draw()
	if bad.prio.err == "" {
		t.Errorf("store 不存在时应记下错误")
	}
	if !strings.Contains(bad.draw(), "store 读不到") {
		t.Errorf("画面应说明 store 读不到")
	}
}

// 模型列表里 M 后的优先级数字右对齐 2 列 (不足左侧补空格), 负号也占 1 列,
// 负数与正数在同一列上对齐; provider 列表与模型列表里的 provider 名用第 1 页同款专属色。
func TestSettingsPrioWidthAndProviderColors(t *testing.T) {
	openTestPTY(t, 100, 30)
	_, cfg := prioFixture(t)
	m := newTUIModel(cfg)
	m.pulse.Cands = []candView{{ID: "ustc"}, {ID: "group"}} // 给 provider 分专属色
	m.prio = newTuiEditor(cfg)
	m.tab = tabSettings
	frame := m.draw()
	plain := stripANSI(frame)

	// 优先级数字补到 2 列: 2 -> "M 2", 0 -> "M 0", 5 -> "M 5" (左补空格)。
	for _, want := range []string{"M 2 P0 ustc/", "M 0 P3 group/", "M 5 P3 group/", "M 0 P0 ustc/"} {
		if !strings.Contains(plain, want) {
			t.Errorf("模型列表应有 %q, 得到:\n%s", want, plain)
		}
	}
	// 负数 (-1) 与正数同宽: 也占 2 列, 不挤掉 M 后的空格。
	m.prio.modelSel = 0 // 选中第一行模型, 减到 -1
	for i := 0; i < 10 && m.prio.selected() != nil; i++ {
		m.prio.adjust(-1)
		row := m.prio.selected()
		if prioOf(row.model) == -1 {
			break
		}
	}
	frame = m.draw()
	plain = stripANSI(frame)
	if !strings.Contains(plain, "M-1") {
		t.Errorf("停用模型应显示 M-1:\n%s", plain)
	}

	// provider 列表与模型列表里的 provider 名沿用第 1 页专属色。
	for _, id := range []string{"ustc", "group"} {
		c, ok := m.upColors[id]
		if !ok || c == "" {
			t.Fatalf("provider %s 没分到第 1 页同款色", id)
		}
		if !strings.Contains(frame, c+id+tuiReset) {
			t.Errorf("provider %s 名没带专属色 %q", id, c+id+tuiReset)
		}
	}
}

// 模型列表按逻辑名分组 (sticky 页同款: 组与组之间用逻辑名标题隔开), 组内按候选顺序
// 列出模型行 (含优先级与 provider 专属色)。
func TestSettingsModelListGroupedRows(t *testing.T) {
	_, cfg := prioFixture(t)
	m := newTUIModel(cfg)
	m.prio = newTuiEditor(cfg)
	m.tab = tabSettings
	frame := m.draw()
	plain := stripANSI(frame)

	// 1. 分组标题依次是 deepseek-v4.1-flash、solo (字典序, 与 sticky 同款)。
	gi := strings.Index(plain, "  deepseek-v4.1-flash")
	si := strings.Index(plain, "  solo")
	if gi < 0 || si < 0 || gi > si {
		t.Fatalf("分组标题应出现且 deepseek 在 solo 前: g=%d s=%d\n%s", gi, si, plain)
	}
	// 2. 组内模型行缩进, 顺序 = 模型优先级 -> provider 优先级 -> 上游顺序 -> 模型 id。
	for _, want := range []string{
		"M 2 P0 ustc/deepseek-flash",
		"M 0 P3 group/deepseek-v4.1-flash",
		"M 0 P0 ustc/deepseek-flash-2",
		"M 5 P3 group/solo",
	} {
		if !strings.Contains(plain, "  "+want) {
			t.Errorf("模型行应缩进且带 %q, 得到:\n%s", want, plain)
		}
	}
	// 3. deepseek 组内三个模型行都落在 deepseek 标题与 solo 标题之间, solo 行在其后。
	first := strings.Index(plain, "  M 2 P0 ustc/deepseek-flash")
	last := strings.Index(plain, "  M 5 P3 group/solo")
	if first < gi || first > si {
		t.Errorf("deepseek 组第 1 行应在 deepseek 标题与 solo 标题之间: first=%d", first)
	}
	if first < 0 || last < 0 || last < si {
		t.Errorf("solo 行应在 solo 标题之后: first=%d last=%d si=%d", first, last, si)
	}
}

// 模型列表分两栏铺满内容区: 模型够多时, 每栏高度由窗口高度决定, 全部模型行都在画面
// 里 (两栏合计覆盖全部显示行), 分组标题只出现一次, 最后一栏贴到内容区底部。
// 逻辑名来自配置的 group (store 只带模型列表, 不再有 tollgate 字段)。
func TestSettingsModelColumnFillsHeight(t *testing.T) {
	dir := t.TempDir()
	fakeModels := make([]map[string]any, 0, 30)
	for i := 0; i < 30; i++ {
		fakeModels = append(fakeModels, map[string]any{"id": "m-" + strconv.Itoa(i)})
	}
	store := map[string]any{
		"providers": map[string]any{
			"ustc": map[string]any{
				"baseUrl": "https://u.invalid/v1",
				"models":  fakeModels,
			},
		},
	}
	b, err := json.Marshal(store)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "llm-models.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	fakeCfgModels := make([]map[string]any, 0, 30)
	for i := 0; i < 30; i++ {
		fakeCfgModels = append(fakeCfgModels, map[string]any{"id": "m-" + strconv.Itoa(i), "priority": 0, "alias": "g"})
	}
	cfgEntry := map[string]any{
		"id":       "ustc",
		"base_url": "https://u.invalid/v1",
		"priority": 0,
		"models":   fakeCfgModels,
	}
	cfgText := map[string]any{"listen": "127.0.0.1:8787", "upstreams": []any{cfgEntry}}
	cb, err := json.Marshal(cfgText)
	if err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "tollgate.json")
	if err := os.WriteFile(cfg, cb, 0o600); err != nil {
		t.Fatal(err)
	}
	m := newTUIModel(cfg)
	m.prio = newTuiEditor(cfg)
	m.tab = tabSettings
	frame := m.draw()
	body := m.bodyRows()
	if got := m.prio.vis; got < body-3 {
		t.Fatalf("模型列应顶到信息区上方: vis=%d, body=%d (期望 ≈%d)", got, body, body-2)
	}
	if !strings.Contains(frame, tuiTitle+"g"+tuiReset) {
		t.Fatalf("模型列表应按逻辑名分组 (缺分组标题 g)")
	}
	lines := strings.Split(strings.TrimRight(frame, "\n"), "\n")
	modelRows := 0
	for _, line := range lines {
		if strings.Contains(stripANSI(line), "/m-") {
			modelRows++
		}
	}
	// 两栏几乎每一行都铺上模型行 (个别行让给分组标题), 模型区顶到内容区底部。
	if modelRows < body-3 {
		t.Errorf("两栏应几乎每行铺满模型行: 实际 %d 行, body=%d (期望 ≈%d)", modelRows, body, body-2)
	}
}

// 焦点切换: m 切到模型面板, p 切到 provider 面板; Tab 不再参与换面板。
func TestPrioFocusKeys(t *testing.T) {
	_, cfg := prioFixture(t)
	m := newTUIModel(cfg)
	m.prio = newTuiEditor(cfg)
	m.tab = tabSettings
	pending := []byte{}
	send := func(b byte) {
		if quit := m.handleKey(b, &pending); quit {
			t.Fatal("不该退出")
		}
	}
	if m.prio.focus != 0 {
		t.Fatalf("初始焦点应在模型面板, 得到 %d", m.prio.focus)
	}
	send('p')
	if m.prio.focus != 1 {
		t.Fatalf("p 应切到 provider 面板, 得到 %d", m.prio.focus)
	}
	send('m')
	if m.prio.focus != 0 {
		t.Fatalf("m 应切回模型面板, 得到 %d", m.prio.focus)
	}
	send('\t')
	if m.prio.focus != 0 {
		t.Fatalf("Tab 不该再切换面板, 得到 %d", m.prio.focus)
	}
	if m.tab == tabSettings {
		t.Errorf("Tab 现在只切页, 不该留在 settings")
	}
	send('3')
	if m.tab != tabSettings {
		t.Fatalf("3 应回到 settings, 得到 %d", m.tab)
	}
	send('p')
	// 切到 provider 后 +/- 改的是 provider 优先级, 不是模型优先级。
	before := prioOf(m.prio.selected().model)
	send('+')
	if got := prioOf(m.prio.selected().model); got != before {
		t.Fatalf("provider 面板下 + 不该改模型优先级: %d -> %d", before, got)
	}
}

// 设置页的调度参数: g 聚焦, +/- 调值, s 写回配置并热加载; 配置文件其余字段原样保留。
func TestSettingsGateSave(t *testing.T) {
	_, cfg := prioFixture(t)
	m := newTUIModel(cfg)
	m.prio = newTuiEditor(cfg)
	m.tab = tabSettings
	pending := []byte{}
	send := func(b byte) {
		if quit := m.handleKey(b, &pending); quit {
			t.Fatal("不该退出")
		}
	}
	send('g')
	if m.prio.focus != 2 {
		t.Fatalf("g 应把焦点切到调度参数, 得到 %d", m.prio.focus)
	}
	before := m.prio.gate.SemWaitMs
	m.prio.gateSel = 1 // 编辑 sem_wait (整秒友好, 秒精度可往返)
	send('+')
	if got := m.prio.gate.SemWaitMs; got != before+500 {
		t.Fatalf("sem_wait 应 +500: %d -> %d", before, got)
	}
	if !m.prio.gateDirty {
		t.Fatalf("改了参数应标记未保存")
	}
	called := false
	m.reloadFn = func() error {
		called = true
		return nil
	}
	send('s')
	if !called {
		t.Errorf("保存后应触发热加载")
	}
	if m.prio.gateDirty {
		t.Errorf("保存成功后不该再标记未保存")
	}

	raw, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	top := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("写回的配置不是合法 JSON: %v", err)
	}
	for _, k := range []string{"listen", "log_path", "upstreams"} {
		if _, ok := top[k]; !ok {
			t.Errorf("写回配置丢了字段 %q", k)
		}
	}
	if _, has := top["aliases"]; has {
		t.Errorf("顶层 aliases 键已废弃, 写回配置不该再出现")
	}
	got := oldCfgDoc{}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if ms := secToMs(got.SemWaitSec); ms != before+500 {
		t.Errorf("配置里的 sem_wait = %d, 期望 %d", ms, before+500)
	}
	if strings.Contains(string(raw), "sk-") || strings.Contains(string(raw), "key\": \"") {
		t.Errorf("写回配置不该出现密钥: %s", raw)
	}
}

// s 一条龙: 权重有改动时按 s = 存盘 + 重生成配置 + 热加载一次到位;
// 落盘的 aliases 与权重一致 (停用模型被剔除), 不再需要单独的 r 键。
func TestSettingsSaveRegenerateAndReload(t *testing.T) {
	store, cfg := prioFixture(t)
	root := repoRootFor(cfg)
	if _, err := os.Stat(filepath.Join(root, "scripts", "gen_tollgate_config.py")); err != nil {
		t.Skipf("生成器不在: %v", err)
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("没有 python3")
	}
	m := newTUIModel(cfg)
	m.prio = newTuiEditor(cfg)
	m.tab = tabSettings
	pending := []byte{}
	send := func(b byte) {
		if quit := m.handleKey(b, &pending); quit {
			t.Fatal("不该退出")
		}
	}
	// 停用 ustc/deepseek-flash: 2 -> -1 (减 3 次)。
	for i := 0; i < 3; i++ {
		send('-')
	}
	called := false
	m.reloadFn = func() error { called = true; return nil }
	send('s')
	if !called {
		t.Fatalf("s 保存权重改动后应触发热加载")
	}
	if m.prio.dirty || m.prio.gateDirty {
		t.Fatalf("保存后不该再有未保存标记")
	}
	// 权重已落配置 -1 (store 不带权重)。
	b, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte("\"priority\": -1")) {
		t.Errorf("配置应已写 -1:\n%s", b)
	}
	sb, err := os.ReadFile(store)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sb, []byte("priority")) {
		t.Errorf("store 不该带权重字段")
	}
	// 配置已被重生成: 停用的模型不再出现在 upstreams[].models 里。
	doc := readOldCfg(t, cfg)
	for _, up := range doc.Upstreams {
		for _, m := range up.Models {
			if up.ID == "ustc" && modelID(m) == "deepseek-flash" {
				t.Fatalf("停用模型不应再出现在重生成的配置里")
			}
		}
	}
}

// 编辑 probe_enabled (settings 第 3 页的开关行) 应写回配置并可热重载。
func TestSettingsProbeEditAndSave(t *testing.T) {
	_, cfg := prioFixture(t)
	m := newTUIModel(cfg)
	m.prio = newTuiEditor(cfg)
	m.tab = tabSettings
	pending := []byte{}
	send := func(b byte) {
		if quit := m.handleKey(b, &pending); quit {
			t.Fatal("不该退出")
		}
	}
	send('g')
	if m.prio.focus != 2 {
		t.Fatalf("g 应切到调度参数, 得到 %d", m.prio.focus)
	}
	m.prio.gateSel = gateIdxProbe
	if !m.prio.probeOn {
		t.Fatal("夹具未写 probe_enabled, 缺省应为开")
	}
	send('-')
	if m.prio.probeOn {
		t.Fatal("'-' 应把 probe_enabled 切成关")
	}
	if !m.prio.gateDirty {
		t.Fatal("改动该标记未保存")
	}
	called := false
	m.reloadFn = func() error { called = true; return nil }
	send('s')
	if !called {
		t.Errorf("保存后应触发热加载")
	}
	raw, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	got := oldCfgDoc{}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("写回非合法 JSON: %v", err)
	}
	if got.ProbeEnabled == nil || *got.ProbeEnabled {
		t.Fatal("开关改成关后, 配置 probe_enabled 应为 false")
	}
	// 用 = 显式改回开, 再保存。
	e := newTuiEditor(cfg) // 重读, probeOn 应为关
	if e.probeOn {
		t.Fatal("重读配置 probe_enabled 应为关")
	}
	e.probeOn = false
	e.gateDirty = true
	e.setGatePrompt(gateIdxProbe, "on")
	if !e.probeOn {
		t.Fatal("= on 应打开开关")
	}
	if err := e.saveGate(); err != nil {
		t.Fatalf("保存 gate: %v", err)
	}
	raw2, _ := os.ReadFile(cfg)
	got2 := oldCfgDoc{}
	if err := json.Unmarshal(raw2, &got2); err != nil {
		t.Fatal(err)
	}
	if got2.ProbeEnabled == nil || !*got2.ProbeEnabled {
		t.Fatal("= on 保存后配置 probe_enabled 应为 true")
	}
}

// 退避序列只能用 = 按逗号输入秒, 非法输入不落盘。
func TestSettingsBackoffInput(t *testing.T) {
	_, cfg := prioFixture(t)
	e := newTuiEditor(cfg)
	e.setGatePrompt(gateIdxRetry, "1, 2,3")
	if got := strings.Join(itoaSlice(e.gate.RetryBackoffMs), ","); got != "1000,2000,3000" {
		t.Errorf("退避序列(秒)解析不对: %q", got)
	}
	e.gateDirty = false
	e.setGatePrompt(gateIdxRetry, "1,x")
	if e.gateDirty {
		t.Errorf("非法输入不该标记未保存")
	}
	if got := strings.Join(itoaSlice(e.gate.RetryBackoffMs), ","); got != "1000,2000,3000" {
		t.Errorf("非法输入不该改值: %q", got)
	}
}

func itoaSlice(v []int) []string {
	out := make([]string, 0, len(v))
	for _, n := range v {
		out = append(out, strconv.Itoa(n))
	}
	return out
}

// 配置是软链 (config.local.json -> ~/fff/config/tollgate.json) 时, 保存 gate
// 必须写真实目标, 不能把软链换成普通文件。
func TestSettingsGateSaveKeepsSymlink(t *testing.T) {
	_, real := prioFixture(t)
	link := filepath.Join(filepath.Dir(real), "config.link.json")
	if err := os.Symlink(real, link); err != nil {
		t.Fatalf("建软链: %v", err)
	}
	e := newTuiEditor(link)
	e.focus = 2
	e.gateSel = 1 // sem_wait (整秒可往返)
	before := e.gate.SemWaitMs
	e.adjustGate(1)
	if err := e.saveGate(); err != nil {
		t.Fatalf("保存 gate: %v", err)
	}
	st, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("软链被替换成了普通文件")
	}
	raw, err := os.ReadFile(real)
	if err != nil {
		t.Fatal(err)
	}
	got := oldCfgDoc{}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if ms := secToMs(got.SemWaitSec); ms != before+500 {
		t.Errorf("真实配置没更新: sem_wait=%d, 期望 %d", ms, before+500)
	}
}

// 配置是软链时, 权重保存 (saveWeights -> save) 也必须写真实目标, 不能把软链换成
// 普通文件 (与 saveGate 同一规则; 旧版 save 直接 rename 到软链路径, 会把软链替换掉)。
func TestSettingsWeightsSaveKeepsSymlink(t *testing.T) {
	_, real := prioFixture(t)
	link := filepath.Join(filepath.Dir(real), "config.link.json")
	if err := os.Symlink(real, link); err != nil {
		t.Fatalf("建软链: %v", err)
	}
	e := newTuiEditor(link)
	if !e.usable() {
		t.Fatalf("编辑器装载失败: %v", e.err)
	}
	e.focus = 0
	e.modelSel = 0
	row := e.selected()
	if row == nil {
		t.Fatalf("第 0 行应可调权重")
	}
	pid, mid, oldPrio := row.provider, modelID(row.model), prioOf(row.model)
	e.adjust(1) // 调一个模型优先级, 标脏
	if !e.dirty {
		t.Fatalf("调优先级后应标脏")
	}
	e.saveWeights() // 失败会写进 e.message, 由下面的落盘断言兜住
	// 临时文件应建在真实目标旁并被 rename 走: 软链路径旁与真实目标旁都不该有 .tmp 残留。
	for _, residue := range []string{link + ".tmp", real + ".tmp"} {
		if _, err := os.Lstat(residue); !os.IsNotExist(err) {
			t.Errorf("不该留下临时文件 %s: %v", residue, err)
		}
	}
	st, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("软链被替换成了普通文件")
	}
	raw, err := os.ReadFile(real)
	if err != nil {
		t.Fatal(err)
	}
	var top struct {
		Upstreams []struct {
			ID     string           `json:"id"`
			Models []map[string]any `json:"models"`
		} `json:"upstreams"`
	}
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("真实配置不是合法 JSON: %v", err)
	}
	for _, up := range top.Upstreams {
		if up.ID != pid {
			continue
		}
		for _, m := range up.Models {
			if m["id"] != mid {
				continue
			}
			if got := m["priority"]; got != float64(oldPrio+1) {
				t.Errorf("真实配置应带上调整后的权重 %s/%s: priority=%#v, 期望 %d", pid, mid, got, oldPrio+1)
			}
			return
		}
	}
	t.Fatalf("真实配置里没找到 %s/%s:\n%s", pid, mid, raw)
}

// repoRootForTest 在测试进程里定位仓库根 (生成器脚本在 repoRootFor 的三个候选里都
// 找不到: 测试二进制目录 / 临时配置目录 / src 包目录都没有 scripts, 只能从工作目录
// 向上找)。找不到就跳过, 与既有生成器测试同口径。
func repoRootForTest(t *testing.T) string {
	t.Helper()
	start, err := os.Getwd()
	if err != nil {
		t.Skipf("取工作目录失败: %v", err)
	}
	for d := start; ; d = filepath.Dir(d) {
		if fileExists(filepath.Join(d, "scripts", "gen_tollgate_config.py")) {
			return d
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	t.Skip("找不到带 scripts/gen_tollgate_config.py 的仓库根")
	return ""
}

// settings 页 s 在 v1 配置上的口径: 只写顶层扁平调度参数 (v1 字段), 权重与实体表由
// 生成器写, 设置页不往配置文件里写旧形状; 软链配置全程写真实目标, 软链不被替换。
func TestSettingsSaveGateKeepsSymlinkV1(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "tollgate.json")
	store := filepath.Join(dir, "llm-models.json")
	if err := os.WriteFile(store, []byte(prioTestStore), 0o600); err != nil {
		t.Fatal(err)
	}
	v1 := `{
	  "listen": "127.0.0.1:8787",
	  "log_path": "var/requests.jsonl",
	  "sem_wait_sec": 5,
	  "providers": {"ustc": {"name": "ustc", "base_url": "https://ustc.invalid/v1",
	    "headers": {"Authorization": "Bearer ${key}"}}},
	  "api_keys": {"ustc-key": {"env": "USTC_API_KEY"}},
	  "models": {"ustc-deepseek-flash": {"name": "deepseek-flash"}},
	  "upstreams": {"ustc-deepseek-flash": {"provider": "ustc", "key": "ustc-key", "model": "ustc-deepseek-flash"}},
	  "groups": {"deepseek-flash": ["ustc-deepseek-flash"]}
	}`
	if err := os.WriteFile(real, []byte(v1), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "config.link.json")
	if err := os.Symlink(real, link); err != nil {
		t.Fatalf("建软链: %v", err)
	}
	m := newTUIModel(link)
	m.prio = newTuiEditor(link)
	m.tab = tabSettings
	e := m.prio
	if e.v1 == nil {
		t.Fatalf("v1 配置应解析成功: %q", e.err)
	}
	pending := []byte{}
	send := func(b byte) {
		if quit := m.handleKey(b, &pending); quit {
			t.Fatal("不该退出")
		}
	}
	// 调度参数: sem_wait +500ms (gate 面板)。
	before := e.gate.SemWaitMs
	send('g')
	e.gateSel = 1
	send('+')
	if !e.gateDirty {
		t.Fatal("调度参数改动应标脏")
	}
	// 权重: v1 下 +/- 拒绝改动 (候选顺序在 groups 里)。
	e.dirty = true // 模拟旧编辑器留下的权重脏标记
	called := false
	m.reloadFn = func() error { called = true; return nil }
	send('s')
	if !called {
		t.Fatalf("s 保存后应触发热加载")
	}
	if st, err := os.Lstat(link); err != nil {
		t.Fatal(err)
	} else if st.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("保存后软链被替换成了普通文件")
	}
	for _, residue := range []string{link + ".tmp", real + ".tmp"} {
		if _, err := os.Lstat(residue); !os.IsNotExist(err) {
			t.Errorf("不该留下临时文件 %s: %v", residue, err)
		}
	}
	raw, err := os.ReadFile(real)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		SemWaitSec float64                   `json:"sem_wait_sec"`
		Upstreams  map[string]map[string]any `json:"upstreams"`
		Groups     map[string][]string       `json:"groups"`
		Providers  map[string]map[string]any `json:"providers"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("v1 配置应仍是合法 JSON: %v", err)
	}
	if ms := secToMs(got.SemWaitSec); ms != before+500 {
		t.Errorf("真实配置的 sem_wait = %d, 期望 %d", ms, before+500)
	}
	// 实体表原样保留: 设置页不该把 v1 配置改写成旧形状。
	if len(got.Upstreams) != 1 || len(got.Groups) != 1 || len(got.Providers) != 1 {
		t.Errorf("v1 实体表被改动: upstreams=%d groups=%d providers=%d",
			len(got.Upstreams), len(got.Groups), len(got.Providers))
	}
	if _, ok := got.Upstreams["ustc-deepseek-flash"]; !ok {
		t.Errorf("upstreams 表丢了条目: %v", got.Upstreams)
	}
	if !strings.Contains(e.message, "生成器") {
		t.Errorf("权重改动被拒时应提示由生成器写: %q", e.message)
	}
}

// 上游列表按优先级降序; 调高某个上游后立刻重排, 选中项跟着它走。
func TestProviderSortByPriority(t *testing.T) {
	_, cfg := prioFixture(t)
	e := newTuiEditor(cfg)
	if got := strings.Join(e.providers, ","); got != "group,ustc" {
		t.Fatalf("初始应按优先级 group(3),ustc(0), 得到 %q", got)
	}
	e.focus = 1
	for i, n := range e.providers {
		if n == "ustc" {
			e.provSel = i
		}
	}
	for i := 0; i < 9; i++ {
		e.adjust(1) // ustc 0 -> 9 (权重只用 + 调)
	}
	if got := strings.Join(e.providers, ","); got != "ustc,group" {
		t.Fatalf("改完优先级应重排, 得到 %q", got)
	}
	if e.providers[e.provSel] != "ustc" {
		t.Errorf("选中项应还停在 ustc, 实际 %q", e.providers[e.provSel])
	}
}

func candsOrder(cands []candView) string {
	out := make([]string, 0, len(cands))
	for _, c := range cands {
		out = append(out, c.ID)
	}
	return strings.Join(out, ",")
}

// 第 1 页上游表按 provider 优先级降序 (优先级在配置的 upstreams 上), 与 settings 页同口径。
func TestModelsCandsSortByPriority(t *testing.T) {
	_, cfg := prioFixture(t)
	m := newTUIModel(cfg)
	m.pulse.Cands = []candView{{ID: "ustc"}, {ID: "group"}}
	if got := candsOrder(m.sortedCands()); got != "group,ustc" {
		t.Fatalf("上游表应按优先级降序 (group 3 > ustc 0), 得到 %q", got)
	}
}

// 同优先级的两个上游保持配置顺序, 不看 id 字典序 (优先级现在在配置上游条目上)。
func TestModelsCandsTieByConfigOrder(t *testing.T) {
	dir := t.TempDir()
	store := `{"providers": {"zeta": {"apiKey": "$K", "baseUrl": "http://z.invalid/v1", "models": []},
		"alpha": {"apiKey": "$K", "baseUrl": "http://a.invalid/v1", "models": []}}}`
	cfgText := `{"upstreams": [{"id": "zeta", "priority": 1}, {"id": "alpha", "priority": 1}]}`
	if err := os.WriteFile(filepath.Join(dir, "llm-models.json"), []byte(store), 0o600); err != nil {
		t.Fatalf("写 store: %v", err)
	}
	cfg := filepath.Join(dir, "tollgate.json")
	if err := os.WriteFile(cfg, []byte(cfgText), 0o600); err != nil {
		t.Fatalf("写配置: %v", err)
	}
	m := newTUIModel(cfg)
	m.pulse.Cands = []candView{{ID: "alpha"}, {ID: "zeta"}}
	if got := candsOrder(m.sortedCands()); got != "zeta,alpha" {
		t.Fatalf("同优先级应按配置顺序 zeta,alpha, 得到 %q", got)
	}
}

// 配置读不到 / 解析失败时保持观测面原序, 不在看板里硬排。
func TestModelsCandsNoPriorityKeepsOrder(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FFF_HOME", dir)
	cfg := filepath.Join(dir, "tollgate.json")
	if err := os.WriteFile(cfg, []byte(`{ not json`), 0o600); err != nil {
		t.Fatalf("写配置: %v", err)
	}
	m := newTUIModel(cfg)
	m.pulse.Cands = []candView{{ID: "ustc"}, {ID: "group"}}
	if got := candsOrder(m.sortedCands()); got != "ustc,group" {
		t.Fatalf("优先级读不到应保持原序, 得到 %q", got)
	}
}

// 光标移动: moveFocus / jump 在每个面板里都夹在有效范围内, visibleRows 给出翻页步长。
func TestEditorNavFocus(t *testing.T) {
	_, cfg := prioFixture(t)
	e := newTuiEditor(cfg)
	if !e.usable() {
		t.Fatalf("编辑器装载失败: %v", e.err)
	}
	models := len(e.filtered())
	if models < 2 {
		t.Fatalf("夹具里应至少有 2 个模型, 得到 %d", models)
	}

	// 模型面板。
	e.focus, e.modelSel = 0, 0
	e.moveFocus(1)
	if e.modelSel != 1 {
		t.Errorf("下移一行应到 1, 得到 %d", e.modelSel)
	}
	e.moveFocus(-5)
	if e.modelSel != 0 {
		t.Errorf("上移不能越过第 0 行, 得到 %d", e.modelSel)
	}
	e.jump(1 << 10)
	if e.modelSel != models-1 {
		t.Errorf("跳到末尾应为 %d, 得到 %d", models-1, e.modelSel)
	}

	// provider 面板。
	e.focus, e.provSel = 1, 0
	e.moveFocus(1)
	if e.provSel != 1 || len(e.providers) < 2 {
		t.Errorf("provider 下移应到 1 (共 %d 个), 得到 %d", len(e.providers), e.provSel)
	}
	e.jump(1 << 10)
	if e.provSel != len(e.providers)-1 {
		t.Errorf("provider 跳到末尾应为 %d, 得到 %d", len(e.providers)-1, e.provSel)
	}
	e.moveFocus(-1 << 10)
	if e.provSel != 0 {
		t.Errorf("provider 上移不能越过 0, 得到 %d", e.provSel)
	}

	// 调度参数面板。
	e.focus, e.gateSel = 2, 0
	e.moveFocus(2)
	if e.gateSel != 2 {
		t.Errorf("gate 下移两行应到 2, 得到 %d", e.gateSel)
	}
	e.jump(1 << 10)
	if e.gateSel != len(gateLabels)-1 {
		t.Errorf("gate 跳到末尾应为 %d, 得到 %d", len(gateLabels)-1, e.gateSel)
	}
	e.moveFocus(-1 << 10)
	if e.gateSel != 0 {
		t.Errorf("gate 上移不能越过 0, 得到 %d", e.gateSel)
	}

	// 翻页步长: 还没渲染过 (vis=0) 时用 10, 渲染后按实际行数。
	e.vis = 0
	if got := e.visibleRows(); got != 10 {
		t.Errorf("还没渲染时步长应为 10, 得到 %d", got)
	}
	e.vis = 4
	if got := e.visibleRows(); got != 4 {
		t.Errorf("渲染后步长应为 4, 得到 %d", got)
	}
}

// 旧字段 group / billing_group 兼容: TUI 装载旧配置时别名不能被模型 id 顶掉,
// 存盘后统一写成 alias / billing, 旧键不再残留。
func TestSettingsLegacyFieldsKeepAlias(t *testing.T) {
	_, cfg := prioFixture(t)
	legacy := `{
	    "listen": "127.0.0.1:8787",
	    "upstreams": [
	        {
	            "id": "ustc",
	            "priority": 0,
	            "models": [
	                {"id": "deepseek-flash", "priority": 2, "group": "deepseek-v4.1-flash"},
	                {"id": "deepseek-flash-2", "priority": 0, "group": "deepseek-v4.1-flash"}
	            ]
	        },
	        {
	            "id": "group",
	            "priority": 3,
	            "models": [
	                {"id": "deepseek-v4.1-flash", "priority": 0, "group": "deepseek-v4.1-flash", "billing_group": "ustc"},
	                {"id": "solo", "priority": 5, "group": "solo"}
	            ]
	        }
	    ]
	}`
	if err := os.WriteFile(cfg, []byte(legacy), 0o600); err != nil {
		t.Fatalf("写旧配置: %v", err)
	}
	e := newTuiEditor(cfg)
	if !e.usable() {
		t.Fatalf("编辑器装载失败: %v", e.err)
	}
	want := []string{"ustc/deepseek-flash", "group/deepseek-v4.1-flash", "ustc/deepseek-flash-2"}
	if got := candIDs(e.candsFor("deepseek-v4.1-flash")); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("旧字段的别名应保留:\n得到 %v\n期望 %v", got, want)
	}
	if e.candsFor("deepseek-flash") != nil {
		t.Errorf("别名不该被模型 id 顶掉")
	}
	e.saveWeights()
	b, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatalf("读回: %v", err)
	}
	var got struct {
		Upstreams []struct {
			ID     string           `json:"id"`
			Models []map[string]any `json:"models"`
		} `json:"upstreams"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("存出来的不是 JSON: %v", err)
	}
	for _, up := range got.Upstreams {
		for _, model := range up.Models {
			if _, ok := model["group"]; ok {
				t.Errorf("存盘不该再写旧字段 group: %v", model)
			}
			if _, ok := model["billing_group"]; ok {
				t.Errorf("存盘不该再写旧字段 billing_group: %v", model)
			}
			if up.ID == "group" && model["id"] == "deepseek-v4.1-flash" {
				if model["alias"] != "deepseek-v4.1-flash" || model["billing"] != "ustc" {
					t.Errorf("旧字段应归一到 alias / billing: %v", model)
				}
			}
		}
	}
}
