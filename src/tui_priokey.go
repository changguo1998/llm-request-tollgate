// tui_priokey.go: 设置页按键、显示页存盘与热加载。

package main

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// lastLine 取输出的最后一行 (报错时最有信息量的那行), 空则用兜底文案。
func lastLine(out, fallback string) string {
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if s := strings.TrimSpace(lines[i]); s != "" {
			return s
		}
	}
	return fallback
}

// prioHup 让代理吃上新配置: 同进程模式直接重载 (不依赖 systemd), 观察常驻服务时
// 走 deploy/tollgate.sh hup 发 SIGHUP。热加载成功后顺手重建第 3 页编辑器快照
// (同进程时 reloadFn 已置位, 此处直接同步刷新, 不留给主循环下一拍)。
func (m *tuiModel) prioHup() {
	e := m.prio
	if e == nil {
		return
	}
	if m.reloadFn != nil {
		if err := m.reloadFn(); err != nil {
			e.fail("热加载失败: " + err.Error())
			return
		}
		m.prioReloadPending.Store(false) // reloadFn 里已置位, 这里直接同步刷新
		msg := "已热加载 " + e.config
		if st := e.reloadFromDisk(); st != "" {
			msg += ", " + st
		}
		e.notice(msg)
		return
	}
	cmd := exec.Command(filepath.Join(e.root, "deploy", "tollgate.sh"), "hup")
	cmd.Dir = e.root
	out, err := cmd.CombinedOutput()
	if err != nil {
		e.fail("hup 失败: " + lastLine(string(out), err.Error()))
		return
	}
	msg := "已 hup, 代理生效"
	if st := e.reloadFromDisk(); st != "" {
		msg += ", " + st
	}
	e.notice(msg)
}

// key 处理 settings 页的一个按键; 返回 true = 请求退出 (未保存时先问一次)。
func (e *tuiEditor) key(b byte) (quit bool, handled bool) {
	if e.prompt != nil {
		return false, e.promptKey(b)
	}
	if !e.usable() && e.focus != 2 {
		return false, false
	}
	switch b {
	case 'q', 0x03, 0x04:
		// 有未保存改动先问一次; 再按一次 q 就是确认放弃。
		if (e.dirty || e.gateDirty) && !e.asked {
			e.notice("有未保存改动: 再按 q 放弃退出, 或按 s 保存")
			e.asked = true
			return false, true
		}
		return true, true
	case 'g':
		e.focus = 2 // g = 切到全局参数 (gate)
		return false, true
	case 'm':
		e.focus = 0 // m = 切到逻辑分组 (面板里是各组的模型候选)
		return false, true
	}
	if e.focus == 2 {
		return false, e.gateKey(b)
	}
	return false, e.panelKey(b)
}

// gateKey 是调度参数面板的导航与编辑键 (= 在原数值处原位输入)。
func (e *tuiEditor) gateKey(b byte) bool {
	switch b {
	case 'j':
		e.moveFocus(1)
	case 'k':
		e.moveFocus(-1)
	case 'G':
		e.jump(1 << 30)
	case ' ':
		e.moveFocus(1 << 20)
	case '+':
		e.adjust(1)
	case '-':
		e.adjust(-1)
	case '=':
		i := e.gateSel
		if i == gateIdxTheme { // 主题只有两态: 不开输入态, 直接提示用 +/-
			e.notice(themeHint)
			return true
		}
		num, _ := e.gateNumUnit(i) // 以当前值作初值, 回车不改就是原值
		e.inlineSel = i
		e.prompt = &tuiPrompt{inline: true, buffer: num, commit: func(v string) {
			e.inlineSel = -1
			e.setGatePrompt(i, v)
		}}
	default:
		return false
	}
	return true
}

// panelKey 是逻辑分组面板的导航与编辑键: j / k 走成员行 (组名标题行不停留), + / - 在
// 组内上下移成员 (组内顺序就是候选链顺序), / 过滤, c 清过滤。
func (e *tuiEditor) panelKey(b byte) bool {
	switch b {
	case 'j':
		e.moveFocus(1)
	case 'k':
		e.moveFocus(-1)
	case 'G':
		e.jump(1 << 30)
	case ' ':
		e.moveFocus(e.visibleRows())
	case '+':
		e.adjust(1)
	case '-':
		e.adjust(-1)
	case '=':
		e.notice("组内顺序用 +/- 调整, 本面板不支持直接输入")
	case '/':
		e.prompt = &tuiPrompt{label: "过滤 (组名/供应商/模型, 空 = 清除):", commit: func(v string) {
			e.filter = v
			e.rebuildLines()
			e.selectMember("")
			e.scrollTop = 0
		}}
	case 'c':
		e.filter = ""
		e.rebuildLines()
		e.selectMember("")
		e.scrollTop = 0
		e.notice("过滤已清除")
	default:
		return false
	}
	return true
}

// promptKey 行内输入: 可打印字符进缓冲, 退格删, 回车提交, Esc / Ctrl-C 取消。
// 结束时 (提交或取消) 一并清掉原位输入的标记。
func (e *tuiEditor) promptKey(b byte) bool {
	if feedPrompt(e.prompt, b) {
		e.prompt = nil
		e.inlineSel = -1
	}
	return false
}

// adjust 用 +/- 改当前面板的值: 全局参数面板调数值, 逻辑分组面板调组内顺序。
func (e *tuiEditor) adjust(delta int) {
	if e.focus == 2 {
		e.adjustGate(delta)
		return
	}
	if !e.usable() {
		return
	}
	e.moveMember(delta)
}

// moveFocus 在当前面板里上下移动 d 行。
func (e *tuiEditor) moveFocus(d int) {
	if e.focus == 2 {
		e.gateSel = clampInt(e.gateSel+d, 0, len(gateLabels)-1)
		return
	}
	e.moveGroupSel(d)
}

// jump 把光标移到面板末尾 (G) / 面板内的第 to 项 (翻页)。
func (e *tuiEditor) jump(to int) {
	if e.focus == 2 {
		e.gateSel = clampInt(to, 0, len(gateLabels)-1)
		return
	}
	e.jumpGroupSel(to)
}

// visibleRows 是分组面板当前能显示的行数 (翻页步长)。
func (e *tuiEditor) visibleRows() int {
	if e.vis > 0 {
		return e.vis
	}
	return 10
}

// sideBase 是旁路写接口的地址: 远程看 -tui-state 给的 base, 同进程用自己的监听地址。
func (m *tuiModel) sideBase() string {
	if m.stateURL != "" {
		return m.stateURL
	}
	if m.listen == "" {
		return ""
	}
	return "http://" + m.listen
}

// postSide 发一个旁路写请求 (POST /unlock 或 /sticky, 参数走 query), 返回响应体;
// 非 200 时带上响应片段。同进程与 -tui-state 两种模式走同一条路。
func (m *tuiModel) postSide(path string, q url.Values) ([]byte, error) {
	base := m.sideBase()
	if base == "" {
		return nil, fmt.Errorf("没有服务地址 (配置缺 listen)")
	}
	req, err := http.NewRequest(http.MethodPost, base+path+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return body, fmt.Errorf("状态码 %d: %s", resp.StatusCode, msg)
	}
	return body, nil
}
