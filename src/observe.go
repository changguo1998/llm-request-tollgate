// observe.go: 只读观测面的数据结构与阶段名。

package main

import (
	"strings"
	"time"
)

// 服务只暴露「此刻正在发生什么」: 进行中的请求与每个候选的队列/锁/退避。历史一律由 TUI
// 从日志里读, 服务不为 TUI 记账、不写状态文件。

const (
	viewVer     = "tollgate-state/3" // 观测面版本 (TUI 用它判断对端是不是这个接口)
	viewEvents  = 2048               // 事件环容量 (阶段事件每笔数条, 环要大些才接得住一轮)
	viewActives = 512                // 进行中请求的上限 (防泄漏兜底, 正常远低于此)
)

// 请求所处阶段: 与调度器的真实步骤一一对应 (TUI 第 1 页按它逐列展示)。
// 顺序即流程顺序, 别随意调换。
const (
	stageParse     = iota // 已解析出逻辑名, 还没进候选链
	stageSem              // 取信号量 (含并发满时的超发试探)
	stageQueue            // provider 流量队列: 等出队节拍
	stageModelWait        // 模型队列: 等退避结束 / 熔断解锁
	stageSend             // 已发出, 等响应头 (upstream 已填)
	stageRecv             // 响应头已到, 正在读 body / 流
	stageFailed           // 候选链走完仍未发出去 (合成 429 / 透传错误)
	stageCount            // 阶段总数 (各阶段累计耗时的数组长度)
)

// flow 是一笔进行中的请求 (只用于展示, 不参与调度判断)。字段导出, 因为它要按原样
// 进 /state 的 JSON。
type flow struct {
	ID        uint64    `json:"id"`
	Logical   string    `json:"logical"`
	Source    string    `json:"source,omitempty"`
	Path      string    `json:"path"`
	Stream    bool      `json:"stream"`
	StartTime time.Time `json:"start"`
	Up        string    `json:"upstream,omitempty"` // 当前候选上游
	Model     string    `json:"backend,omitempty"`  // 该候选的真实模型 id
	Stage     int       `json:"stage"`
	Attempt   int       `json:"attempt,omitempty"` // 已试过的候选数 (含当前)
	Gate      string    `json:"gate,omitempty"`    // 在等什么 (词): sent / interval / backoff / quota … (载荷里带剩余时长)
	// gateUntil 是 Gate 对应时刻 (退避结束 / 锁到期 / 下次出队): 快照按它现算剩余时长,
	// 于是链尾的倒计时每拍都在走 (与模型表的锁倒计时同口径); 内部记账, 不出 JSON。
	gateUntil time.Time
	RecvTok   int   `json:"recv_tok,omitempty"`   // 接收中: 已收到的输出 token 数 (流式估算)
	RecvBytes int64 `json:"recv_bytes,omitempty"` // 接收中: 已转发的响应字节数 (流式)
	RecvStart int64 `json:"recv_start,omitempty"` // 接收中: 首字节到达时刻 (Unix 毫秒)
	// 三个 Slow* 是展示标记: 命中低性能阈值的哪一路, 就只把哪一处上黄 (警示, 不触发
	// 低性能锁 —— 锁仍要窗口内所有条件齐备才算)。由 relay 实时回写
	// (serve_resp.go: checkLowPerf):
	//   SlowTTFB   首字节时延超过高延迟阈值 (lowperf_ttfb_max_ms) -> 阶段链 send 耗时黄。
	//   SlowDecode 解码时长超过打断超时 (abort_timeout_sec)          -> 阶段链 recv 耗时黄。
	//   SlowPerf   实时性能命中低吞吐绝对/相对门槛 (avg/rel)          -> 链尾实时性能数字黄。
	SlowTTFB   bool `json:"slow_ttfb,omitempty"`
	SlowDecode bool `json:"slow_decode,omitempty"`
	SlowPerf   bool `json:"slow_perf,omitempty"`
	// Tries 是这笔请求的每一次尝试 (换候选 / 同候选重试就多一段): 第 1 页一段一行。
	Tries []flowTry `json:"tries,omitempty"`

	stageAt time.Time // 进入当前阶段的时刻 (当前一段的该阶段耗时现算用, 不出 JSON)
}

// flowTry 是一次尝试: 到过各阶段的已结算耗时 (秒, 下标 = stage*), 当前阶段与其进入
// 时刻 (TUI 现算这一格), 以及结束时的结局词。Cur < 0 = 这一段已结束。
type flowTry struct {
	Up    string    `json:"upstream,omitempty"`
	Model string    `json:"backend,omitempty"`
	Segs  []float64 `json:"segs,omitempty"`
	Cur   int       `json:"cur"`
	CurAt int64     `json:"cur_at,omitempty"`
	Stop  int       `json:"stop,omitempty"` // 停在哪个阶段 (Fail 非空时有意义)
	Fail  string    `json:"fail,omitempty"` // 结局词: fail(502) / reject(quota 05:00)
}

// viewEvent 是事件流的一条: 调度器动作 + 每笔请求的阶段与结局 (由引擎侧发出, 不经日志回读)。
// Req = 请求编号 (flow.ID, 0 = 这条事件不挂在某笔请求上, 如锁 / 探测 / 启动);
// 有 Req 的事件同时带 Logical, 没有 Req 但有 Upstream/Model 的事件按 供应商/模型 显示。
type viewEvent struct {
	Seq      uint64 `json:"seq"`
	Ts       string `json:"ts"`
	Kind     string `json:"kind"` // stage | start | lock | unlock | gate | error | ok | probe | reload
	Req      uint64 `json:"req,omitempty"`
	Logical  string `json:"logical,omitempty"`
	Upstream string `json:"upstream,omitempty"`
	Model    string `json:"model,omitempty"`
	Msg      string `json:"msg"`
}

// candModelLock 是某个 upstream/model 头上的定时锁 (熔断 / 低性能), 供状态台显示。
type candModelLock struct {
	Upstream string `json:"upstream"`
	Display  string `json:"display"`
	Model    string `json:"model"`
	Queue    int    `json:"queue"`             // 该真实模型的队列长度
	Fails    int    `json:"fails"`             // 连续错误数
	PausedMs int64  `json:"paused_ms"`         // > 0 = 退避中, 剩这么久
	LeftMs   int64  `json:"left_ms"`           // > 0 = 模型定时锁, 剩这么久
	Recover  bool   `json:"recover,omitempty"` // 锁已到期待恢复探测: LeftMs 为 0, 界面显示 00:00
	Why      string `json:"why"`               // breaker | lowperf
}

// candGroup 是某上游一个记账组的瞬时状态 (额度锁剩余)。组名空串 = 默认组。
// LockMs <= 0 且 Recover 时是恢复态: 剩余固定按 00:00 显示, 探测通过才消失。
type candGroup struct {
	Name    string `json:"name"`
	LockMs  int64  `json:"lock_ms,omitempty"` // > 0 = 该组在额度锁内, 剩这么久
	Recover bool   `json:"recover,omitempty"`
}

// candView 是一个调度单元 (provider, key) 的瞬时调度状态。身份按 §7.1 第 2 条给全:
// 内部用表键 (id / provider / key), 界面用显示名 (provider_disp / key_disp / display)。
type candView struct {
	ID           string `json:"id"`            // provider/key (内部键)
	Provider     string `json:"provider"`      // providers 表键
	Key          string `json:"key"`           // api_keys 表键
	ProviderDisp string `json:"provider_disp"` // provider 的显示名 (有 name 用 name)
	KeyDisp      string `json:"key_disp"`      // key 的显示名
	// KeyCount 是该 provider 被几把 api_key 引用 (界面省略单 key 的 (key) 用): 1 = 只有一把;
	// 老对端没有这个字段 (0), 界面按多把处理, 与升级前一样保留 key。
	KeyCount   int    `json:"key_count,omitempty"`
	Display    string `json:"display"` // provider-1(key-1)
	Queue      int    `json:"queue"`   // 流量队列
	ModelQueue int    `json:"model_queue"`
	InFlight   int    `json:"in_flight"`
	SoftCap    int    `json:"soft_cap"`
	Probing    bool   `json:"probing"`
	ErrStrk    int    `json:"err_streak"` // 该上游下最大的连续错误数
	PausedMs   int64  `json:"paused_ms"`  // > 0 = 至少一个模型在退避, 取最久的
	LockMs     int64  `json:"lock_ms"`    // > 0 = 至少一个额度组在锁中, 取最久的
	LockWhy    string `json:"lock_why"`   // quota
	// LockRecover: 有锁已到期待恢复探测 (LockMs 可能为 0): 界面按 00:00 显示, 探测通过
	// 或判定失败重锁后才变。探测期间必须一直可见, 否则恢复卡死时界面看不出异常。
	LockRecover bool            `json:"lock_recover,omitempty"`
	Groups      []candGroup     `json:"groups,omitempty"` // 该上游声明的额度组 (按配置顺序)
	Models      []candModelLock `json:"models,omitempty"` // 每个真实模型的队列 / 退避 / 熔断锁
	ConcMs      int64           `json:"conc_lock_ms"`     // > 0 = 并发锁 (只锁试探)
	NextMs      int64           `json:"next_ms"`          // 距下次出队节拍
	LastTps     float64         `json:"-"`                // 保留: TPS 从日志读, 不在这里
}

// stickyView 是某个逻辑名当前的粘性偏好候选 (观测面只读, 参与第 1 页的 * 标记与
// 模型表分组标题倒计时)。RemainingMs 是该偏好还能保持多久 (ms, 0 = 已过失效窗口)。
type stickyView struct {
	Upstream    string `json:"upstream"`
	Model       string `json:"model"`
	RemainingMs int64  `json:"remaining_ms,omitempty"`
}

// pulse 是 GET /state (以及 -tui 时的 var/tui-pulse.json) 的载荷。
type pulse struct {
	Ver       string      `json:"ver"` // 观测面版本: 用来认出"对端不是这个接口"
	Listen    string      `json:"listen"`
	Now       string      `json:"now"`
	Active    []flow      `json:"active"`
	Cands     []candView  `json:"cands"`
	Events    []viewEvent `json:"events"`  // 序号 > 请求里的 since 的那些
	MaxSeq    uint64      `json:"max_seq"` // 下次轮询带它作 since
	MissingAt string      `json:"missing_at,omitempty"`
	// Sticky 是各逻辑名当前的粘性偏好候选 (纯内存, 无偏好时缺省不出现)。
	Sticky map[string]stickyView `json:"sticky,omitempty"`
	// StartedAt 是服务进程的启动时刻 (RFC3339Nano): TUI 顶栏的服务运行时长与跨重启
	// 检测靠它; 老对端没有该字段时 TUI 退回自己的启动时刻。
	StartedAt string `json:"started_at,omitempty"`
	// Perf 是速度参考参数表 (上游/模型 -> g/a/m, 每小时重算): TUI 性能列据此算 r*,
	// 缺省时退化原始速率。
	Perf map[string]perfParam `json:"perf,omitempty"`
}

// isGateDetail 判断 Gate 是不是值得写在链尾的细节: quota / breaker / lowperf / backoff
// 是「为什么卡住」的原因; interval (在队列里必然在等) 与 sent (发送阶段本身已说明) 不写。
func isGateDetail(g string) bool {
	for _, p := range []string{"quota ", "breaker ", "lowperf ", "backoff "} {
		if strings.HasPrefix(g, p) {
			return true
		}
	}
	return false
}
