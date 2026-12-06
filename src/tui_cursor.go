// tui_cursor.go: 第 1 页的行光标与行操作 (解锁 / 重置并发上限 / 粘性偏好)。
//
// 光标锚在行内容上 (调度单元 id / 锁种 / 逻辑名 + 上游/模型), 行序随数据变化时仍钉在
// 同一行。j/k 上下移动 (上游表与模型表按页面顺序连着走, 到边界不绕回), h/l 在上游行
// 的格子间左右走: 上游名 / 各上游粒度锁种的锁列 (模型行只有 上游/模型 一格)。
// u 解锁光标处的锁: 上游名 = 该调度单元下每个候选的全部锁, 锁种列 = 该锁种, 模型行 =
// 该上游/模型的锁; R 把光标所在上游行的并发上限重置成配置声明值 (只认上游表行);
// Enter 把光标所在的模型行置为它所属逻辑名的粘性偏好, c 清除该逻辑名的偏好。写操作都走
// HTTP (POST /unlock / POST /cap/reset / POST /sticky): 同进程发给自己, -tui-state 发给
// 被观测服务。
//
// 单独按下的 Esc 清掉光标: 上方两张表全都不选中 (没有反显格), 之后的 j/k 重新选起 (j 选
// 第一行, k 选最后一行)。刚进第 1 页时也是这个状态 (见 newTUIModel): 没有反显格, 按 j/k
// 才开始选行, 没选行时 u / Enter 只提示先选一行。

package main

import (
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// flowCursor 是第 1 页的光标锚点。
//   - table 0 (上游表): up + name 选中上游名那一格; 否则选 group 那一个锁种列;
//   - table 1 (模型表): logical + up + model 选中一行。
//   - off: 单独按下的 Esc 清掉了光标, 不选中任何行 (其余字段作废)。
type flowCursor struct {
	table int
	up    string
	name  bool
	group string

	logical, model string

	off bool // Esc 清掉光标后为真: 不选中任何行, 直到再按 j/k
}

// flowUpRow 是上游表的一行可操作目标: 调度单元 id + 可选的锁种列 (与上游表的列序一致)。
type flowUpRow struct {
	id     string
	groups []string
}

// flowModelRow 是模型表的一行可操作目标。
type flowModelRow struct {
	logical, up, model string
}

// flowNav 是第 1 页当前的可操作行布局: 上游表在前, 模型表在后, 与页面自上而下的顺序一致。
type flowNav struct {
	ups    []flowUpRow
	models []flowModelRow
}

// flowNav 按同一份观测数据算可操作行 (绘制与按键共用): 表里没数据的行不进光标范围。
func (m *tuiModel) flowNav() flowNav {
	return flowNavFrom(m.sortedCands(), m.modelRows())
}

func flowNavFrom(cands []candView, rows []*modelRow) flowNav {
	var n flowNav
	kinds := upstreamLockKinds(cands)
	for _, c := range cands {
		n.ups = append(n.ups, flowUpRow{id: c.ID, groups: kinds})
	}
	for _, r := range rows {
		n.models = append(n.models, flowModelRow{r.logical, r.up, r.model})
	}
	return n
}

// resolve 把锚点钉到当前行序上: 锚点行不在了就退到同表第一行 (该表空了换另一张表);
// 锁种列不在了退回该行的上游名列。
func (n flowNav) resolve(c flowCursor) (flowCursor, bool) {
	if c.off {
		return c, false // 光标被 Esc 清掉: 不选中任何行, 也不退到第一行
	}
	if c.table == 0 {
		for _, r := range n.ups {
			if r.id != c.up {
				continue
			}
			cur := flowCursor{table: 0, up: r.id, name: true}
			if !c.name {
				if i := indexOfStr(r.groups, c.group); i >= 0 {
					cur.name, cur.group = false, r.groups[i]
				}
			}
			return cur, true
		}
		return n.first(0)
	}
	for _, r := range n.models {
		if r.logical == c.logical && r.up == c.up && r.model == c.model {
			return flowCursor{table: 1, up: r.up, logical: r.logical, model: r.model}, true
		}
	}
	return n.first(1)
}

// first 取某张表的第一行; 该表空了换另一张表, 两张都空则没有可操作行。
func (n flowNav) first(table int) (flowCursor, bool) {
	if table == 0 && len(n.ups) > 0 {
		return flowCursor{table: 0, up: n.ups[0].id, name: true}, true
	}
	if table == 1 && len(n.models) > 0 {
		r := n.models[0]
		return flowCursor{table: 1, up: r.up, logical: r.logical, model: r.model}, true
	}
	if len(n.ups) > 0 {
		return flowCursor{table: 0, up: n.ups[0].id, name: true}, true
	}
	if len(n.models) > 0 {
		r := n.models[0]
		return flowCursor{table: 1, up: r.up, logical: r.logical, model: r.model}, true
	}
	return flowCursor{}, false
}

// rowOf 是光标在整页可操作行里的下标 (上游行在前, 模型行在后)。
func (n flowNav) rowOf(c flowCursor) int {
	if c.table == 0 {
		for i, r := range n.ups {
			if r.id == c.up {
				return i
			}
		}
		return 0
	}
	for i, r := range n.models {
		if r.logical == c.logical && r.up == c.up && r.model == c.model {
			return len(n.ups) + i
		}
	}
	return len(n.ups)
}

// at 取整页第 i 个可操作行的锚点: 上游行尽量保住原来的锁种列 (列不在了就落到上游名列),
// 模型行只有 上游/模型 一格。
func (n flowNav) at(i int, want flowCursor) (flowCursor, bool) {
	if i < 0 || i >= len(n.ups)+len(n.models) {
		return flowCursor{}, false
	}
	if i < len(n.ups) {
		r := n.ups[i]
		cur := flowCursor{table: 0, up: r.id, name: true}
		if want.table == 0 && !want.name {
			if j := indexOfStr(r.groups, want.group); j >= 0 {
				cur.name, cur.group = false, r.groups[j]
			}
		}
		return cur, true
	}
	r := n.models[i-len(n.ups)]
	return flowCursor{table: 1, up: r.up, logical: r.logical, model: r.model}, true
}

// flowMove 上下移动光标 (j/k): 上游表与模型表按页面顺序连着走, 边界处停住。光标被 Esc
// 清掉后按 j 选第一行, 按 k 选最后一行。
func (m *tuiModel) flowMove(d int) {
	n := m.flowNav()
	if m.cur.off {
		i := 0
		if d < 0 {
			i = len(n.ups) + len(n.models) - 1
		}
		if next, ok := n.at(i, flowCursor{name: true}); ok { // 上游行落在上游名那一格
			m.cur = next
			m.followCursorRow()
		}
		return
	}
	c, ok := n.resolve(m.cur)
	if !ok {
		return
	}
	i := clampInt(n.rowOf(c)+d, 0, len(n.ups)+len(n.models)-1)
	if next, ok := n.at(i, c); ok {
		m.cur = next
		m.followCursorRow()
	}
}

// clearFlowCursor 清掉第 1 页的行光标 (单独按下的 Esc): 上方两张表全都不选中, 没有反显
// 格; 解锁 / 置偏好也先要求选一行。
func (m *tuiModel) clearFlowCursor() {
	m.cur = flowCursor{off: true}
	m.curFollow = false
}

// tuiFlowIdle 是第 1 页操作反馈与行光标的闲置超时: 超过此时长没有按键, 反馈自动清掉、
// 光标自动隐藏 (见 flowIdleExpire)。
const tuiFlowIdle = 10 * time.Second

// flowIdleExpire 是闲置超时清理: 距上次按键满 tuiFlowIdle 后, 清掉操作反馈并隐藏行光标
// (等效于按了一次 Esc), 免得反馈与反显格留太久。主循环每秒调一次; 中途有按键就由
// handleKeyEv 重置 lastAct, 不算超时。
func (m *tuiModel) flowIdleExpire() {
	if time.Since(m.lastAct) < tuiFlowIdle {
		return
	}
	m.flowMsg, m.flowErr = "", false
	m.clearFlowCursor()
}

// flowCol 左右移动光标 (h/l): 上游行在 上游名 / 各上游粒度锁种列之间走;
// 模型行只有 上游/模型 一格, h/l 不动。
func (m *tuiModel) flowCol(d int) {
	n := m.flowNav()
	c, ok := n.resolve(m.cur)
	if !ok {
		return
	}
	m.cur = c
	if c.table != 0 {
		return
	}
	for _, r := range n.ups {
		if r.id != c.up {
			continue
		}
		col := 0
		if !c.name {
			col = 1 + indexOfStr(r.groups, c.group)
		}
		col = clampInt(col+d, 0, len(r.groups))
		if col == 0 {
			m.cur.name, m.cur.group = true, ""
		} else {
			m.cur.name, m.cur.group = false, r.groups[col-1]
		}
		m.followCursorRow()
		return
	}
}

// followCursorRow 记下「光标动过」, 让下一帧把窗口滚到光标行; 顺手清掉上一条操作反馈。
func (m *tuiModel) followCursorRow() {
	m.curFollow = true
	m.flowMsg, m.flowErr = "", false
}

// flowUnlock 解锁光标处的锁 (u): 上游名 = 该调度单元下每个候选的全部锁;
// 锁种列 = 该锁种; 模型行 = 该 上游/模型 的锁。控制接口按 U 键过滤 (§7.2),
// 所以上游行按该行的候选逐个发, 清掉的锁数累加。
func (m *tuiModel) flowUnlock() {
	n := m.flowNav()
	c, ok := n.resolve(m.cur)
	if !ok {
		if m.cur.off {
			m.flowFail("光标没选中行, 按 j/k 选一行")
		} else {
			m.flowFail("没有可操作的行")
		}
		return
	}
	m.cur = c
	if c.table == 1 {
		q := url.Values{}
		q.Set("upstream", c.up)
		q.Set("model", c.model)
		body, err := m.postSide("/unlock", q)
		if err != nil {
			m.flowFail("解锁失败: " + err.Error())
			return
		}
		m.flowOK("已解锁 " + c.up + "/" + c.model + " (" + strconv.Itoa(clearedCount(body)) + " 处)")
		return
	}
	cand, ok := m.schedCand(c.up)
	if !ok {
		m.flowFail("这一行不在观测面里, 不能解锁")
		return
	}
	kind, what := "", schedName(cand)
	if !c.name {
		kind = c.group
		what += " 的 " + kind + " 锁"
	}
	ups := make([]string, 0, len(cand.Models))
	for _, md := range cand.Models {
		if md.Upstream != "" {
			ups = append(ups, md.Upstream)
		}
	}
	if len(ups) == 0 {
		m.flowFail("这一行没有候选, 没有锁可解")
		return
	}
	total := 0
	for _, u := range ups {
		q := url.Values{}
		q.Set("upstream", u)
		if kind != "" {
			q.Set("kind", kind)
		}
		body, err := m.postSide("/unlock", q)
		if err != nil {
			m.flowFail("解锁失败: " + err.Error())
			return
		}
		total += clearedCount(body)
	}
	m.flowOK("已解锁 " + what + " (" + strconv.Itoa(total) + " 处)")
}

// clearedCount 读 /unlock 与 /sticky 响应里的 cleared 计数; 读不到就按 0。
func clearedCount(body []byte) int {
	var v struct {
		Cleared int `json:"cleared"`
	}
	if json.Unmarshal(body, &v) != nil {
		return 0
	}
	return v.Cleared
}

// flowCapReset 把光标所在上游行的并发上限重置为配置声明值 (R): 走 POST /cap/reset。
// 只在上游表行生效 —— 光标在模型行、没选行或不在第 1 页时不做任何动作 (也不发请求,
// 提示行同样不显示这个键)。
func (m *tuiModel) flowCapReset() {
	c, ok := m.flowCursorUp()
	if !ok {
		return
	}
	cand, ok := m.schedCand(c.up)
	if !ok {
		return
	}
	provider, key := candSchedKeys(cand)
	if provider == "" || key == "" {
		m.flowFail("这一行没有 provider / key 表键, 不能重置")
		return
	}
	q := url.Values{}
	q.Set("provider", provider)
	q.Set("key", key)
	body, err := m.postSide("/cap/reset", q)
	if err != nil {
		m.flowFail("重置并发上限失败: " + err.Error())
		return
	}
	m.flowOK("已重置 " + schedName(cand) + " 的并发上限 (" + strconv.Itoa(resetCapOf(body)) + ")")
}

// flowCursorUp 取光标处的上游表行锚点 (不在上游表返回 false), 顺手把锚点钉回当前行序。
func (m *tuiModel) flowCursorUp() (flowCursor, bool) {
	n := m.flowNav()
	c, ok := n.resolve(m.cur)
	if !ok || c.table != 0 {
		return flowCursor{}, false
	}
	m.cur = c
	return c, true
}

// onUpstreamRow 判断光标是不是停在上游表的某一行上: R 键的提示行只在此时显示。
// 画每一帧时 drawModelsBody 已把光标钉回当前行序, 这里只认当前锚点。
func (m *tuiModel) onUpstreamRow() bool {
	if m.cur.off || m.cur.table != 0 {
		return false
	}
	_, ok := m.schedCand(m.cur.up)
	return ok
}

// schedCand 按调度单元内部键 (ID) 取观测面里的那一行。
func (m *tuiModel) schedCand(id string) (candView, bool) {
	for _, c := range m.pulse.Cands {
		if c.ID == id {
			return c, true
		}
	}
	return candView{}, false
}

// candSchedKeys 取调度单元的两个表键 (provider / key): 优先用观测面给的字段, 老载荷
// 没带这两个字段时从内部键 provider/key 拆出来。
func candSchedKeys(cand candView) (provider, key string) {
	if cand.Provider != "" && cand.Key != "" {
		return cand.Provider, cand.Key
	}
	provider, key, _ = strings.Cut(cand.ID, "/")
	return provider, key
}

// schedName 是调度单元在反馈文案里的名字: 显示名优先, 缺显示名时退回表键。
func schedName(cand candView) string {
	if cand.Display != "" {
		return cand.Display
	}
	p, k := candSchedKeys(cand)
	return p + "(" + k + ")"
}

// resetCapOf 读 /cap/reset 响应里的 cap (重置后的并发上限); 读不到按 0。
func resetCapOf(body []byte) int {
	var v struct {
		Cap int `json:"cap"`
	}
	if json.Unmarshal(body, &v) != nil {
		return 0
	}
	return v.Cap
}

// flowStickySet 把光标所在的模型行置为它所属逻辑名的一次性偏好 (Enter)。
func (m *tuiModel) flowStickySet() {
	c, ok := m.flowCursorModel()
	if !ok {
		m.flowFail("先把光标移到模型行 (j/k)")
		return
	}
	if c.logical == "" {
		m.flowFail("这一行没有逻辑名, 不能置偏好")
		return
	}
	q := url.Values{}
	q.Set("logical", c.logical)
	q.Set("upstream", c.up)
	q.Set("model", c.model)
	if _, err := m.postSide("/sticky", q); err != nil {
		m.flowFail("置偏好失败: " + err.Error())
		return
	}
	m.flowOK("已置 " + c.logical + " -> " + c.up + "/" + c.model)
}

// flowStickyClear 清除光标所在模型行的逻辑名的偏好 (c)。
func (m *tuiModel) flowStickyClear() {
	c, ok := m.flowCursorModel()
	if !ok {
		m.flowFail("先把光标移到模型行 (j/k)")
		return
	}
	if c.logical == "" {
		m.flowFail("这一行没有逻辑名, 没有偏好可清除")
		return
	}
	q := url.Values{}
	q.Set("logical", c.logical)
	if _, err := m.postSide("/sticky", q); err != nil {
		m.flowFail("清除失败: " + err.Error())
		return
	}
	m.flowOK("已清除 " + c.logical + " 的偏好 (回落配置首候选)")
}

// flowCursorModel 取光标处的模型行锚点 (不在模型表返回 false)。
func (m *tuiModel) flowCursorModel() (flowCursor, bool) {
	n := m.flowNav()
	c, ok := n.resolve(m.cur)
	if !ok || c.table != 1 {
		return flowCursor{}, false
	}
	m.cur = c
	return c, true
}

// flowOK / flowFail 写第 1 页底部的操作反馈 (成功黄字, 失败红字)。
func (m *tuiModel) flowOK(msg string) { m.flowMsg, m.flowErr = msg, false }

func (m *tuiModel) flowFail(msg string) { m.flowMsg, m.flowErr = msg, true }

// indexOfStr 返回 v 在 s 里的下标 (没有是 -1)。
func indexOfStr(s []string, v string) int {
	for i, x := range s {
		if x == v {
			return i
		}
	}
	return -1
}
