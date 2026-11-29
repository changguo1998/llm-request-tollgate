// tui_settings.go: settings 页 (第 3 页) 的编辑器模型与存盘。
//
// 版式 = 三列并排: 第 1 列 全局调度参数 + 调度单元 (只读); 第 2 / 3 列 逻辑分组树 (组名
// 一行, 组内候选各占一行缩进, 两栏连续铺排) + 底部信息区 (常驻告警 / 瞬时结果 / 临时输入)。
//
// 配置的事实来源是 v1 配置文件: 调度参数与调度单元的声明值读它, 组内候选顺序改的也是它
// (groups 里成员顺序 = 候选链顺序)。v1 没有模型权重 / provider 优先级 / 黑名单字段,
// 候选链与显示名也全由五张实体表算出来, 所以第 3 页不再读 llm-models.json, 也不再跑生成器。

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"
)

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

// tuiEditor 是 settings 页的全部状态: 调度参数与逻辑分组的组内顺序 (都写配置文件) +
// 只在本进程内存里的瞬时结果、常驻告警与原位输入态。
type tuiEditor struct {
	config string // 代理配置: 参数与 groups 的存处, 也是热加载的目标
	root   string // 仓库根 (deploy/tollgate.sh 所在)

	cfg    map[string]any     // 配置原样 (写回时保留其余字段)
	v1     *Config            // v1 解析快照 (标签 / 组树 / 声明值), 解析失败为 nil
	units  []tuiUnit          // 调度单元 (provider, key) 的只读声明值 (§6 第 6 行)
	labels map[string]upLabel // 候选 (U) 键 -> 三段标签 (分组树与成员行用)

	// 逻辑分组树: groups 是配置里的组 (组名字典序), lines 是当前显示行 (过滤后),
	// groupSel 是光标在 lines 里的下标 (-1 = 没有光标, 只落在成员行上)。
	groups    []tuiGroup
	lines     []groupLine
	groupSel  int
	scrollTop int

	vis    int    // 分组面板当前能显示的行数 (翻页步长, draw 里刷新)
	filter string // 分组面板的文本过滤 (组名 / 供应商 / 模型都算命中)

	dirty     bool
	asked     bool      // q 已经提示过一次未保存
	focus     int       // 0 = 逻辑分组, 2 = 全局参数 (调度参数)
	message   string    // 瞬时结果 (操作说明 / 失败提示), 到 msgAt+msgTTL 自动消失
	msgAt     time.Time // 该条结果出现的时刻 (零值 = 不过期, 兼容直接赋值的老调用方)
	msgErr    bool      // 瞬时结果是失败 (红字) 而不是说明
	prompt    *tuiPrompt
	inlineSel int // 正在原位输入的全局参数下标 (= 打开时置位, 结束归 -1)
	err       string

	gate      GateCfg // 配置文件里的调度参数 (显示用 normGate 补齐后的值)
	gateSel   int
	gateDirty bool
	gateErr   string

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
		out = append(out, "[组内顺序未保存]")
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
// 只有分组面板的 / 过滤这类不在配置项上的输入才占这一行。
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

// newTuiEditor 装载设置页: 仓库根 (部署脚本用) + 调度参数 + v1 配置快照与分组树。
func newTuiEditor(cfgPath string) *tuiEditor {
	e := &tuiEditor{
		config:   cfgPath,
		root:     repoRootFor(cfgPath),
		groupSel: -1,
	}
	e.loadGate()
	if err := e.load(); err != nil {
		e.err = "配置读不到: " + err.Error()
		e.fail(e.err)
		return e
	}
	if e.v1 == nil {
		e.fail(e.err)
		return e
	}
	e.notice(strconv.Itoa(len(e.groups)) + " 个逻辑分组")
	return e
}

// usable 报告配置是否已装载成功 (装载失败时面板只画错误)。
func (e *tuiEditor) usable() bool { return e.v1 != nil && e.cfg != nil }

// tuiUnit 是设置页供应商面板的一行: 一个调度单元 (provider, key) 与它的声明值
// (rpm_limit / concurrency); 只读 (§6 第 6 行), 没写的声明值写 "-"。
type tuiUnit struct {
	disp, rpm, conc string
}

// loadV1 按 v1 格式解析配置 (离线模式: 缺环境变量不算错), 供只读面板与分组树用;
// 解析失败 (含非 v1 形状) 时清空快照, 面板只画错误。
func (e *tuiEditor) loadV1() {
	e.v1, e.units, e.labels = nil, nil, nil
	cfg, err := loadConfigOpt(e.config, true)
	if err != nil {
		e.err = "配置解析失败: " + err.Error()
		return
	}
	e.v1, e.units, e.labels = cfg, declUnits(cfg), labelIndexOf(cfg)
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
		unit := tuiUnit{disp: c.schedLabel(p[0], p[1]), rpm: "-", conc: "-"}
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

// load 读配置原文与 v1 快照, 建分组树。读不到原文只记错误 (面板只画错误), 不 panic。
func (e *tuiEditor) load() error {
	b, err := os.ReadFile(e.config)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber() // 数值原样过一遍, 免得 int 变 float 写回去多个 .0
	var top map[string]any
	if err := dec.Decode(&top); err != nil {
		return err
	}
	e.cfg = top
	e.err = ""
	e.loadV1()
	if e.v1 == nil {
		return nil // 解析失败的原因已写进 e.err
	}
	e.loadGroups()
	return nil
}

// reloadFromDisk 在热重载 (settings 页 h / SIGHUP) 后重建编辑器快照: 重读调度参数与
// 配置 (分组树与声明值), 让第 3 页跟上服务进程已应用的新配置。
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
	return "列表已刷新 (" + strconv.Itoa(len(e.groups)) + " 个逻辑分组)"
}

// rawGroups 是配置里 groups 的原始形状 (组名 -> 成员 U 键列表), 改动顺序时直接改它,
// 保存时原样写回; 键缺失或形状不对返回空表。
func (e *tuiEditor) rawGroups() map[string][]any {
	out := map[string][]any{}
	raw, ok := e.cfg["groups"].(map[string]any)
	if !ok {
		return out
	}
	for name, v := range raw {
		list, ok := v.([]any)
		if !ok {
			continue
		}
		out[name] = list
	}
	return out
}

// saveGroups 把分组树里的组内顺序写回配置的 groups (顶层键其余内容原样保留);
// 只改成员顺序, 不改组名与成员集合。config.local.json 通常是软链: 写到软链的真实目标,
// 别把软链本身换成普通文件。
func (e *tuiEditor) saveGroups() error {
	raw := e.rawGroups()
	groups := make(map[string][]string, len(raw))
	for name, list := range raw {
		members := make([]string, 0, len(list))
		for _, m := range list {
			if s, ok := m.(string); ok {
				members = append(members, s)
			}
		}
		groups[name] = members
	}
	// 用编辑态的组内顺序覆盖 (自动补组不在 groups 里, 跳过多余的键)。
	for _, g := range e.groups {
		if _, ok := groups[g.name]; !ok {
			continue
		}
		groups[g.name] = append([]string(nil), g.members...)
	}
	target := e.config
	if real, err := filepath.EvalSymlinks(e.config); err == nil {
		target = real
	}
	b, err := os.ReadFile(target)
	if err != nil {
		return err
	}
	top := map[string]json.RawMessage{}
	if err := json.Unmarshal(b, &top); err != nil {
		return err
	}
	if w, err := json.Marshal(groups); err == nil {
		top["groups"] = w
	}
	out, err := marshalConfig(top)
	if err != nil {
		return err
	}
	if err := writeConfigAtomic(target, out); err != nil {
		return err
	}
	e.dirty = false
	return nil
}

// groupNames 是配置里全部逻辑组的名字 (字典序; 含自动补出的组)。
func (e *tuiEditor) groupNames() []string {
	if e.v1 == nil {
		return nil
	}
	names := make([]string, 0, len(e.v1.Chains))
	for name := range e.v1.Chains {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// isExplicitGroup 报告组名是否写在配置的 groups 里 (自动补出的组不写配置, 也不能调序)。
func (e *tuiEditor) isExplicitGroup(name string) bool {
	raw, ok := e.cfg["groups"].(map[string]any)
	if !ok {
		return false
	}
	_, ok = raw[name]
	return ok
}
