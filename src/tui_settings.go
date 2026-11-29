// tui_settings.go: settings 页的编辑器模型与存盘。
//
// 版式 = 三列并排 (第 1 列 全局参数 + 供应商, 第 2 / 3 列 模型列表两栏) + 底部信息区
// (常驻告警 / 瞬时结果 / 临时输入)。候选顺序 = 模型优先级降序 -> provider 优先级降序 ->
// 上游顺序 -> 模型 id, 与配置生成器 (scripts/gen_tollgate_config.py 的 build_aliases)
// 同一口径, 所以 s 保存时自动重生成配置, 模型列表里看到的组内行序就是落进配置的顺序。
//
// 权重 (priority / alias / billing) 在 config.local.json 的 upstreams /
// upstreams[].models 上; store (llm-models.json) 只提供模型列表与模型参数。编辑器装载
// 时把两者合并: 模型以 store 为准, 权重以配置为准 (缺省 0 / 模型 id / 无)。保存把
// 编辑态的优先级写回配置的 upstreams, 其余字段原样保留 (2 空格缩进、键按字典序、写
// .tmp 再 rename, 数值走 json.Number 原样过一遍)。

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	prioField     = "priority"
	groupField    = "alias" // 模型条的逻辑名 (旧称 group, 随配置迁移改为 alias)
	billingField  = "billing"
	idField       = "id"
	proxyKind     = "proxy"
	proxyName     = "tg" // store 里代表本代理自己的 provider
	legacyGroup   = "group"
	legacyBilling = "billing_group"
)

// prioFallbackProviders 是配置里读不到上游顺序时的兜底 (与生成器的缺省 --providers 一致)。
var prioFallbackProviders = []string{"ustc", "arkcp", "arkap", "group"}

// tuiPrioRow 是模型列表的一行; model / entry 是编辑器合并后的上游条目 (含权重),
// 改它就是改合并视图, 存盘时同步回配置。
type tuiPrioRow struct {
	alias    string
	provider string
	model    map[string]any
	entry    map[string]any
}

// tuiPrioCand 是候选顺序计算里的一项 (预览栏已移除, 现在只供守成测试与生成器口径比对)。
type tuiPrioCand struct {
	provider  string
	modelID   string
	modelPrio int
	provPrio  int
}

type tuiAlias struct {
	name  string
	cands []tuiPrioCand
}

// tuiPrompt 是 "=" / "/" 的行内输入态。inline 为真时缓冲画在配置项原处
// (全局参数的数值格), 否则作为一行临时输入画在设置页底部信息区。
type tuiPrompt struct {
	label  string
	buffer string
	inline bool
	commit func(string)
}

// feedPrompt 把一个字节喂给行内输入态; 返回 true = 输入结束 (回车已提交 / Esc 取消)。
// 调用方负责清掉自己持有的 prompt (提交回调里可能还要读 buffer)。settings 页与第 2 页
// 的筛选共用这一套输入规则。
func feedPrompt(p *tuiPrompt, b byte) bool {
	switch {
	case b == '\r' || b == '\n':
		p.commit(p.buffer)
		return true
	case b == 0x1b || b == 0x03:
		return true
	case b == 0x7f || b == 0x08:
		if len(p.buffer) > 0 {
			p.buffer = p.buffer[:len(p.buffer)-1]
		}
	case b >= 0x20:
		p.buffer += string(b)
	}
	return false
}

// tuiEditor 是 settings 页的全部状态: 权重 (priority, 写配置文件) + 调度参数 (gate,
// 写配置文件) + 只在本进程内存里的瞬时结果、常驻告警与原位输入态。
type tuiEditor struct {
	path   string // store: llm-models.json (模型列表 + 模型参数来源)
	config string // 代理配置: 权重的存处, 也是重生成的目标
	root   string // 仓库根 (生成器与 deploy/tollgate.sh 所在)

	store     map[string]any            // store 原样 (读模型列表)
	cfg       map[string]any            // 配置原样 (写回时保留其余字段)
	merged    map[string]map[string]any // 编辑态: provider -> 合并后的上游条目 (含权重)
	scrollTop int                       // 模型列表的滚动位置 (显示行)

	providers []string // 上游顺序 (配置的 upstreams 顺序, 兜底见 prioFallbackProviders)
	order     []tuiPrioRow
	prevKey   string // 重建列表前选中的行 (provider + "/" + 模型 id), 用来把光标钉在同一行

	dirty    bool
	asked    bool // q 已经提示过一次未保存
	focus    int  // 0 = 模型, 1 = provider, 2 = 调度参数 (gate)
	provSel  int
	modelSel int
	vis      int // 模型列表当前能显示的行数 (翻页步长, draw 里刷新)
	// 组候选行缓存 (只展示组成员, 不参与权重编辑): 按配置 mtime 失效。
	groupCands    []tuiCand
	groupCandsMod time.Time
	filter        string
	message       string    // 瞬时结果 (操作说明 / 失败提示), 到 msgAt+msgTTL 自动消失
	msgAt         time.Time // 该条结果出现的时刻 (零值 = 不过期, 兼容直接赋值的老调用方)
	msgErr        bool      // 瞬时结果是失败 (红字) 而不是说明
	prompt        *tuiPrompt
	inlineSel     int // 正在原位输入的全局参数下标 (= 打开时置位, 结束归 -1)
	err           string

	gate      GateCfg // 配置文件里的调度参数 (显示用 normGate 补齐后的值)
	gateSel   int
	gateDirty bool
	gateErr   string

	// v1 是配置按 v1 格式解析出来的快照 (解析失败为 nil, 供应商面板退回旧 store 视图);
	// 供应商面板用它列 (provider, key) 调度单元的只读声明值 (§6 第 6 行)。
	v1    *Config
	units []tuiUnit

	// 锁恢复探测开关 (配置扁平顶层键, 本项目也用 gate 列表编辑)。
	probeOn bool
}

// msgTTL 是瞬时结果的停留时长 (从出现时刻起算): 到点后设置页不再画它, 主循环每秒
// 一拍重绘, 所以实际多留不到 1 秒。
const msgTTL = 10 * time.Second

// notice 记一条瞬时结果 (普通前景色的操作说明), 固定 msgTTL 后消失。
func (e *tuiEditor) notice(text string) {
	e.message, e.msgAt, e.msgErr = text, time.Now(), false
}

// fail 记一条瞬时失败提示 (红字), 同样 msgTTL 后消失; 需要一直挂着的异常交给 alerts,
// 不写在这里。
func (e *tuiEditor) fail(text string) {
	e.message, e.msgAt, e.msgErr = text, time.Now(), true
}

// noticeText 取还没到期的瞬时结果 (text, isErr, ok); 到期或没内容时 ok=false。
// msgAt 为零值视为不过期: 直接给 message 赋值的老路径与测试仍能显示。
func (e *tuiEditor) noticeText(now time.Time) (string, bool, bool) {
	if e.message == "" {
		return "", false, false
	}
	if !e.msgAt.IsZero() && now.Sub(e.msgAt) >= msgTTL {
		return "", false, false
	}
	return e.message, e.msgErr, true
}

// alerts 是常驻告警 (红字, 不消失, 直到状态解除): 按固定顺序给出, 行序自上而下 =
// 未保存标记在前、读不到的错误在后。这些都是状态推导出来的, 不需要在改动时写入。
func (e *tuiEditor) alerts() []string {
	var out []string
	if e.dirty {
		out = append(out, "[优先级未保存]")
	}
	if e.gateDirty {
		out = append(out, "[调度参数未保存]")
	}
	if e.gateErr != "" {
		out = append(out, "配置读不到: "+e.gateErr)
	}
	if e.err != "" {
		out = append(out, e.err)
	}
	return out
}

// hasBottomPrompt 报告是否有要画在信息区底部的临时输入: 全局参数的 = 走原位输入,
// 只有模型列表的 / 过滤这类不在配置项上的输入才占这一行。
func (e *tuiEditor) hasBottomPrompt() bool {
	return e.prompt != nil && !e.prompt.inline
}

// editingGate 报告第 i 个全局参数是否正在原位输入 (= 打开的输入, 缓冲画在数值格上)。
func (e *tuiEditor) editingGate(i int) bool {
	return e.prompt != nil && e.prompt.inline && e.inlineSel == i
}

// infoRows 是设置页底部信息区要占的行数: 常驻告警逐条一行 + 瞬时结果一行 + 临时输入
// 一行 (后两者有才占), 绘制前由调用方从内容区里扣掉, 没内容时一行都不占。
func (e *tuiEditor) infoRows(now time.Time) int {
	n := len(e.alerts())
	if _, _, ok := e.noticeText(now); ok {
		n++
	}
	if e.hasBottomPrompt() {
		n++
	}
	return n
}

// storePathFor 定位模型列表: 先看配置实文件所在目录 (config.local.json 软链到
// ~/fff/config/tollgate.json, store 就在旁边), 再退回 FFF_HOME / ~/fff。
func newTuiEditor(cfgPath string) *tuiEditor {
	e := &tuiEditor{
		path:   storePathFor(cfgPath),
		config: cfgPath,
		root:   repoRootFor(cfgPath),
	}
	e.loadGate()
	if err := e.load(); err != nil {
		e.err = "store 读不到: " + err.Error()
		e.fail(e.err)
		return e
	}
	if e.cfg == nil {
		e.fail(e.err)
		return e
	}
	e.notice(e.path + " | " + strconv.Itoa(len(e.providers)) + " 个 provider")
	return e
}

func (e *tuiEditor) usable() bool { return e.store != nil && e.cfg != nil }

// tuiUnit 是设置页供应商面板的一行: 一个调度单元 (provider, key) 与它的声明值
// (rpm_limit / concurrency); 只读 (§6 第 6 行), 没写的声明值写 "-"。
type tuiUnit struct {
	disp, rpm, conc string
}

// loadV1 按 v1 格式解析配置 (离线模式: 缺环境变量不算错), 供只读面板用; 解析失败
// (含旧格式配置) 时清空快照, 面板退回旧的 store 视图。
func (e *tuiEditor) loadV1() {
	e.v1, e.units = nil, nil
	cfg, err := loadConfigOpt(e.config, true)
	if err != nil {
		return
	}
	e.v1, e.units = cfg, declUnits(cfg)
}

// declUnits 列出所有调度单元 (provider, key) 的声明值: 单元取自 upstreams 表 (只有被
// 候选引用过的 key 才占行), 顺序先 provider 表键再 key 表键。
func declUnits(c *Config) []tuiUnit {
	seen := map[[2]string]bool{}
	for _, u := range c.Upstreams {
		if u == nil {
			continue
		}
		seen[[2]string{u.Provider, u.Key}] = true
	}
	pairs := make([][2]string, 0, len(seen))
	for p := range seen {
		pairs = append(pairs, p)
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i][0] != pairs[j][0] {
			return pairs[i][0] < pairs[j][0]
		}
		return pairs[i][1] < pairs[j][1]
	})
	out := make([]tuiUnit, 0, len(pairs))
	for _, p := range pairs {
		unit := tuiUnit{disp: c.providerName(p[0]) + "(" + c.keyName(p[1]) + ")", rpm: "-", conc: "-"}
		if k := c.ApiKeys[p[1]]; k != nil {
			if k.RpmLimit != nil {
				unit.rpm = strconv.Itoa(*k.RpmLimit)
			}
			if k.Concurrency != nil {
				unit.conc = strconv.Itoa(*k.Concurrency)
			}
		}
		out = append(out, unit)
	}
	return out
}

func (e *tuiEditor) load() error {
	b, err := os.ReadFile(e.path)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber() // 数值原样过一遍, 免得 int 变 float 写回去多个 .0
	var top map[string]any
	if err := dec.Decode(&top); err != nil {
		return err
	}
	e.store = top
	e.loadV1()
	cb, err := os.ReadFile(e.config)
	if err != nil {
		e.err = "配置读不到: " + err.Error()
		return nil // 列表照看, 但不可编辑/保存
	}
	cdec := json.NewDecoder(bytes.NewReader(cb))
	cdec.UseNumber()
	var ctop map[string]any
	if err := cdec.Decode(&ctop); err != nil {
		e.err = "配置解析失败: " + err.Error()
		return nil
	}
	e.cfg = ctop
	e.providers = e.providerOrder()
	e.buildMerged()
	e.sortProviders()
	e.rebuild()
	return nil
}

// reloadFromDisk 在热重载 (settings 页 h / SIGHUP) 后重建编辑器快照: 重读 store 与
// 配置 (模型 / provider 列表与 gate 参数), 让第 3 页跟上服务进程已应用的新路由配置。
// 有未保存改动或正在行内输入时不重建, 不覆盖用户手上的编辑。
// 返回要拼进信息行的状态串; 空 = 正在输入, 无需提示。
func (e *tuiEditor) reloadFromDisk() string {
	if e.prompt != nil {
		return "" // 行内输入中: 不在用户打字时重建列表
	}
	if e.dirty || e.gateDirty {
		return "有未保存改动, 列表未刷新"
	}
	e.loadGate()
	if err := e.load(); err != nil {
		return "列表刷新失败: " + err.Error()
	}
	if e.err != "" {
		return "列表刷新失败: " + e.err
	}
	e.err = "" // 上一轮装载失败的残留错误要清掉, 否则成功后还报旧错
	return "列表已刷新 (" + strconv.Itoa(len(e.providers)) + " 个 provider)"
}

// cfgUpByID 是配置 upstreams 按 id 的索引, 给合并与同步用。
func (e *tuiEditor) cfgUpByID() map[string]map[string]any {
	out := map[string]map[string]any{}
	list, _ := e.cfg["upstreams"].([]any)
	for _, raw := range list {
		if up, ok := raw.(map[string]any); ok {
			if id, ok := up["id"].(string); ok && id != "" {
				out[id] = up
			}
		}
	}
	return out
}

// groupInfo 是配置里一个组 (别名的别名) 的只读展示条目: 组名 + 成员逻辑名 (按配置顺序)。
type groupInfo struct {
	name    string
	members []string
}

// groups 读配置的 groups 键 (组名 -> 成员逻辑名列表), 按组名字典序返回;
// 键缺失或类型不对返回 ok=false。组成员在 loadConfigOpt 已校验为已注册逻辑名,
// TUI 只展示, 不重新校验。
func (e *tuiEditor) groups() ([]groupInfo, bool) {
	raw, ok := e.cfg["groups"].(map[string]any)
	if !ok || len(raw) == 0 {
		return nil, false
	}
	names := make([]string, 0, len(raw))
	for name := range raw {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]groupInfo, 0, len(names))
	for _, name := range names {
		members := []string{}
		if list, ok := raw[name].([]any); ok {
			for _, m := range list {
				if s, ok := m.(string); ok && s != "" {
					members = append(members, s)
				}
			}
		}
		out = append(out, groupInfo{name: name, members: members})
	}
	return out, true
}

// buildMerged 合并 store 模型列表与配置权重: 每个上游一条合并条目, 模型以 store 为准,
// priority / alias / billing 从配置同名模型继承, 缺省 0 / 模型 id / 无。
func (e *tuiEditor) buildMerged() {
	e.merged = map[string]map[string]any{}
	cfg := e.cfgUpByID()
	storeProvs, _ := e.store["providers"].(map[string]any)
	for _, name := range e.providers {
		entry := map[string]any{}
		if up := cfg[name]; up != nil {
			for k, v := range up {
				entry[k] = v
			}
		}
		entry["id"] = name
		storeEntry, _ := storeProvs[name].(map[string]any)
		models := make([]any, 0, len(modelsOf(storeEntry)))
		for _, m := range modelsOf(storeEntry) {
			id := modelID(m)
			if id == "" {
				continue
			}
			models = append(models, mergedModel(cfg[name], id))
		}
		entry["models"] = models
		e.merged[name] = entry
	}
}

// mergedModel 是某上游单模型的编辑条目: 继承配置同名模型的权重, 缺省 0 / id / 无。
// 旧字段 group / billing_group 在新字段缺省时回落采用, 随后清掉旧键, 存盘只写
// alias / billing (与生成器同一套规范字段)。
func mergedModel(up map[string]any, id string) map[string]any {
	entry := map[string]any{"id": id}
	if up != nil {
		if list, ok := up["models"].([]any); ok {
			for _, raw := range list {
				if m, ok := raw.(map[string]any); ok && modelID(m) == id {
					for k, v := range m {
						entry[k] = v
					}
					break
				}
			}
		}
	}
	if g, ok := entry[groupField].(string); !ok || strings.TrimSpace(g) == "" {
		if legacy, ok := entry[legacyGroup].(string); ok && strings.TrimSpace(legacy) != "" {
			entry[groupField] = strings.TrimSpace(legacy)
		} else {
			entry[groupField] = id
		}
	}
	if b, ok := entry[billingField].(string); !ok || strings.TrimSpace(b) == "" {
		if legacy, ok := entry[legacyBilling].(string); ok && strings.TrimSpace(legacy) != "" {
			entry[billingField] = strings.TrimSpace(legacy)
		}
	}
	delete(entry, legacyGroup)
	delete(entry, legacyBilling)
	if _, ok := entry[prioField]; !ok {
		entry[prioField] = int64(0)
	}
	return entry
}

// provEntry 取某 provider 的合并编辑条目 (含权重); 不在合并视图里返回 nil。
func (e *tuiEditor) provEntry(name string) map[string]any {
	return e.merged[name]
}

// sortProviders 按 provider 优先级降序排 (同优先级保持配置顺序), 选中项跟着名字走。
func (e *tuiEditor) sortProviders() {
	keep := ""
	if e.provSel >= 0 && e.provSel < len(e.providers) {
		keep = e.providers[e.provSel]
	}
	sort.SliceStable(e.providers, func(i, j int) bool {
		return prioOf(e.provEntry(e.providers[i])) > prioOf(e.provEntry(e.providers[j]))
	})
	for i, name := range e.providers {
		if keep != "" && name == keep {
			e.provSel = i
			return
		}
	}
}

// syncWeights 把编辑态 (e.merged) 的 upstreams 写回 e.cfg: 每个合并条目原样进数组,
// 顺序 = 当前 provider 顺序 (按优先级排序, 与生成器写上游的顺序一致)。
func (e *tuiEditor) syncWeights() {
	ups := make([]any, 0, len(e.providers))
	for _, name := range e.providers {
		if entry, ok := e.merged[name]; ok {
			ups = append(ups, entry)
		}
	}
	e.cfg["upstreams"] = ups
}

// save 原子写回配置 (先写 .tmp 再 rename); 2 空格缩进, 键字典序 (map 编码的默认行为)。
// 先把编辑态权重同步进 e.cfg, 再以磁盘上的最新配置为底 (避免盖掉刚由 saveGate 写的
// 调度参数), 其余字段原样保留; 组内顺序也可能在模型面板里调过, groups 一并带上。
// config.local.json 通常是软链: 写到软链的真实目标, 别把软链本身换成普通文件。
func (e *tuiEditor) save() error {
	target := e.config
	if real, err := filepath.EvalSymlinks(e.config); err == nil {
		target = real
	}
	e.syncWeights()
	top := e.cfg
	if b, err := os.ReadFile(target); err == nil {
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.UseNumber()
		var fresh map[string]any
		if dec.Decode(&fresh) == nil {
			fresh["upstreams"] = top["upstreams"]
			if g, ok := top["groups"]; ok {
				fresh["groups"] = g
			}
			top = fresh
		}
	}
	b, err := json.MarshalIndent(top, "", "  ")
	if err != nil {
		return err
	}
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}
