// tui_style.go: 配色与列间距。

package main

import (
	"strconv"
	"strings"
	"time"
)

const (
	tuiReset = "\x1b[0m"
	tuiRev   = "\x1b[7m"
	tuiRed   = "\x1b[31m"
	tuiGreen = "\x1b[32m"
	tuiYell  = "\x1b[33m"
	// tuiBlue 是并发锁的蓝 (标准蓝): 并发锁只抑制超发试探, 属「调度节流」一类,
	// 与错误 / 金额 / 降级三类分开, 用蓝最不容易和红黄绿撞。
	tuiBlue = "\x1b[34m"
	// tuiRedBright 是额度锁的亮红: 与熔断锁的正红同属错误类, 用明度区分「钱」
	// (额度) 与「坏」(熔断), 与 91 系亮色变体保持同一套风格。
	tuiRedBright = "\x1b[91m"
	// tuiYellBright 是退避的亮黄: 与低性能锁的黄同属等待与降级一类, 用明度区分
	// 「等一会儿」(退避) 与「慢到降级」(低性能), 与 93 系亮色变体同一套风格。
	tuiYellBright = "\x1b[93m"
	// tuiMagentaBright 是频率锁的亮品红: 与额度锁同属「配额」类, 用色相区分额度
	// (亮红) 与频率 (亮品红), 明度与 91 / 93 / 94 一致。
	tuiMagentaBright = "\x1b[95m"
	// tuiTitle 是 settings 页各区标题的颜色 (亮青, 区别于红/黄/绿的语义色)。
	tuiTitle = "\x1b[36m"
	// tuiLive 是接收中实时性能的颜色 (青): 只标出「这一段正在收」, 不参与状态含义,
	// 所以不用承载健康 / 错误 / 等待的红黄绿。
	tuiLive = "\x1b[36m"
	// tuiEditBg 是第 2 页输入态 (f / t 筛选) 整行铺底的强调背景色 (蓝底), 区别于普通反显;
	// 设置页的 "=" 已改原位输入, 不再用这个底色 (只有输入缓冲本身反显)。
	tuiEditBg = "\x1b[44m"
)

// tuiGrayByTheme 是说明性文字与数值小数位的颜色查表: 下标 0 = 深色主题用亮黑 (90,
// 中性灰), 1 = 浅色主题用浅蓝 (94, 亮蓝)。两个槽都随终端主题变明度, 但亮黑在浅色背景上
// 偏淡、深白 (37) 更淡, 所以浅色主题改用蓝系 —— 蓝在浅背景上压得住, 又不至于像纯黑那样
// 和正文抢。按主题查表取定值, 不按前景/背景色值计算。
// 不用 SGR 2 暗显: 部分终端不实现 dim, 整数与小数就分不出颜色。
var tuiGrayByTheme = [2]string{"\x1b[90m", "\x1b[94m"}

// tuiLightTheme 是本次运行是否浅色主题: settings 页的主题行切换, 只在内存里 ——
// 不写配置, 重启回到深色。
var tuiLightTheme bool

// tuiGray 是当前主题的说明文字色 (查表结果, 深色是亮黑灰 / 浅色是浅蓝): 全 TUI 的
// 说明性文字与小数位共用, 切主题只换这一处。名字沿用历史的 gray, 不按灰/蓝分开叫。
var tuiGray = tuiGrayByTheme[0]

// setTuiTheme 切主题: 记住状态, 并按表换上说明文字色。
func setTuiTheme(light bool) {
	tuiLightTheme = light
	tuiGray = tuiGrayByTheme[themeIdx()]
}

// themeCN 是当前主题的中文名 (settings 页主题行显示用)。
func themeCN() string {
	if tuiLightTheme {
		return "浅色"
	}
	return "深色"
}

// provPalette 是供应商的专属色队列: 状态用红 / 黄 / 绿的正色 (31 / 32 / 33), 这里只用
// 青 / 品红 / 蓝三系 (含亮色变体), 默认前景色放在队尾。按供应商在第 1 页供应商表里的
// 固定顺序轮流分配, 各页同色 (同一供应商在各页都是这个颜色)。
// 默认前景色 (SGR 39) 排在最后: 它和正文同色, 排在前头会让靠前的那家看起来「没上色」。
var provPalette = []string{
	"\x1b[36m", "\x1b[35m", "\x1b[34m",
	"\x1b[96m", "\x1b[95m", "\x1b[94m",
	"\x1b[39m",
}

// keyPalette 是 api_key 的专属色队列: 与供应商用两套队列 (两种粒度分开取色), 同一个
// provider 之内的 key 各拿一色, 每家都从队首取起。先用亮色 (亮青 / 亮品红 / 亮蓝),
// 再用标准色 —— 与 provPalette 相反的顺序, 让「供应商 + 它的第一个 key」不容易撞成同色。
var keyPalette = []string{
	"\x1b[96m", "\x1b[95m", "\x1b[94m",
	"\x1b[36m", "\x1b[35m", "\x1b[34m",
	"\x1b[39m",
}

// logicalPalette 是逻辑名的专属色: 先用标准色 (蓝 / 品红 / 青), 标准色用完了再上浅色
// (亮蓝 / 亮品红 / 亮青, 最后才亮红 / 亮绿 / 亮黄), 按配置里的逻辑名字典序轮流分配。
var logicalPalette = []string{
	"\x1b[34m", "\x1b[35m", "\x1b[36m",
	"\x1b[94m", "\x1b[95m", "\x1b[96m",
	"\x1b[91m", "\x1b[92m", "\x1b[93m",
}

// numberPaletteByTheme 是第 2 页标识列里请求编号后两位的颜色表 (下标 0 = 深色主题,
// 1 = 浅色主题): 把当前屏上的请求编号从小到大排序, 该编号的下标 mod 表长查表 —— 相邻编号
// 拿到不同颜色, 事件流里一眼认得出是相邻的几笔。用除背景色以外的全部前景色: 深色主题背景
// 是黑, 去掉黑 (30); 浅色主题背景是白, 去掉白 (37); 默认前景 (39) 等于没上色, 也不进表。
var numberPaletteByTheme = [2][]string{
	{
		"\x1b[31m", "\x1b[32m", "\x1b[33m", "\x1b[34m", "\x1b[35m", "\x1b[36m", "\x1b[37m",
		"\x1b[90m", "\x1b[91m", "\x1b[92m", "\x1b[93m", "\x1b[94m", "\x1b[95m", "\x1b[96m", "\x1b[97m",
	},
	{
		"\x1b[30m", "\x1b[31m", "\x1b[32m", "\x1b[33m", "\x1b[34m", "\x1b[35m", "\x1b[36m",
		"\x1b[90m", "\x1b[91m", "\x1b[92m", "\x1b[93m", "\x1b[94m", "\x1b[95m", "\x1b[96m",
	},
}

// themeIdx 是当前主题在按主题查的颜色表里的下标 (0 = 深色, 1 = 浅色)。
func themeIdx() int {
	if tuiLightTheme {
		return 1
	}
	return 0
}

// numberColor 按下标取请求编号后两位的颜色 (mod 表长, 越界下标也能取到)。
func numberColor(idx int) string {
	pal := numberPaletteByTheme[themeIdx()]
	return pal[idx%len(pal)]
}

// 颜色标准 (全 TUI 一套, 新增画面前先对照这张表):
//
//	绿   = 健康 (live / 事件正文的 ok(200) / 错误数 0)
//	红   = 错误 (事件正文的 fail(...) / abort(...) / 连续错误 > 0 / 顶部的 no-state)
//	黄   = 等待与降级 (事件正文的 switch / retry / 排队 / 超发试探 / 顶部错误提示;
//	      以及触发低性能阈值时的警示上色: 首字节时延上在阶段链 send 格, 解码时长上在 recv 格,
//	      命中低吞吐绝对/相对门槛时上在实时性能数字 —— 只警示, 不触发锁)
//	锁色 = 六种锁固定一套 (见 lockColor, 全项目同用, 不按表另立): quota 亮红 91 /
//	      rate 亮品红 95 / concurrency 蓝 34 / breaker 红 31 / backoff 亮黄 93 / lowperf 黄 33。
//	      用在: 第 1 页上游表锁格 / 模型表锁列 / 请求表链尾的卡住词与 reject(...) 里的
//	      锁种 / 第 2 页事件正文里 lock(...) 与 reject(...) 的锁种词
//	灰   = 说明 (标题 / 单位 / 位置行 / 空; 深色主题是亮黑, 浅色主题是浅蓝, 见 tuiGrayByTheme)
//	青   = 接收中这一段的实时性能 (第 1 页阶段链尾; 无状态含义, 只表示正在收;
//	      命中低吞吐绝对/相对门槛时改黄, 见 flow.SlowPerf)
//	前景色 = 事件正文的其余文字
//	专属色 = 逻辑名、供应商名与 api_key 名 (逻辑名: events 标识列 / 请求表 / 模型表分组标题;
//	          供应商与 api_key: 各页的 上游/模型 单元格与事件正文, 两者各有一套色队列)
//	编号色 = 第 2 页标识列里请求编号的后两位 (除背景色以外的全部前景色, 见
//	          numberPaletteByTheme; 只用来分辨相邻编号, 不表意)
//	反显 = 当前选中行 / 设置页原位输入的输入缓冲 (当光标)。
func colorDur(ms int64, color string) string {
	if ms <= 0 {
		return ""
	}
	return color + durStr(time.Duration(ms)*time.Millisecond) + tuiReset
}

// colorCount 给错误类计数上色: 0 绿色, 大于 0 红色。
func colorCount(n int) string {
	if n > 0 {
		return tuiRed + strconv.Itoa(n) + tuiReset
	}
	return tuiGreen + "0" + tuiReset
}

// lockColor 是六种锁到颜色的统一映射: 全项目凡按锁种上色的地方都走这里 (第 1 页上游表
// 锁格与模型表锁列、请求表链尾的卡住词与 reject(...) 里的锁种、第 2 页事件正文里
// lock(...) 与 reject(...) 的锁种词), 不在各表各写一套。
// 空串与未知锁种 (老对端载荷 / 兜底) 按熔断的红, 与升级前一致。
func lockColor(kind string) string {
	switch kind {
	case lockQuota:
		return tuiRedBright
	case lockRate:
		return tuiMagentaBright
	case lockConcurrency:
		return tuiBlue
	case lockBackoff:
		return tuiYellBright
	case lockLowPerf:
		return tuiYell
	}
	return tuiRed
}

// isLockKind 判断一个词是不是六种锁之一 (用在链尾卡住词的首词这种裸词位置)。
func isLockKind(word string) bool {
	for _, k := range lockKinds {
		if k == word {
			return true
		}
	}
	return false
}

// paintGateWord 给请求表链尾的卡住词上锁种色 (整词一起, 如 quota 05:00 / backoff 8s);
// 首词不是锁种的 (interval / sent) 原样返回。
func paintGateWord(g string) string {
	kind, _, _ := strings.Cut(g, " ")
	if !isLockKind(kind) {
		return g
	}
	return lockColor(kind) + g + tuiReset
}

// tuiIndent 是所有行的左边界缩进: 标题、状态、页签、表格与键位提示都从同一列
// 起, 各行不再参差不齐。
const tuiIndent = "  "

// tuiColGap 是表格列与列之间留几格 (所有表统一); tuiColSep 是对应的分隔串。
const tuiColGap = 1

var tuiColSep = strings.Repeat(" ", tuiColGap)
