// app.go: App 结构与装配 (热加载、连接池)。

package main

import (
	"context"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

type App struct {
	mu  sync.RWMutex
	cfg *Config
	// upstreams 是候选 (U) 的运行时快照 (applyConfig 重建), 热路径据此拿接入点、凭据、
	// 真实模型名与报错分类规则。
	upstreams map[string]*UpstreamCfg
	// aliases 是逻辑名到候选链的运行时索引 (applyConfig 重建)。
	aliases map[string][]aliasTarget
	// scheds 是调度单元 (provider, key) 的调度状态, 热加载按 (provider, key) 保留
	// (队列里排着的请求、爬到的并发上限不该被 hup 清掉)。
	scheds map[string]*sched
	// cands 是候选 (U) 的调度状态, 键是 U 键。
	cands map[string]*cand
	gate  GateCfg
	// 粘性偏好: 逻辑名 -> 最近成功候选, 让同逻辑名的流量粘在同一条候选上 (缓存热度)。
	// 纯内存, 不落盘; 重启从配置顺序重新积累。
	sticky *sticky
	// transport 启动时建一次 (连接池复用); 三项超时单独原子存, applyConfig 热加载时
	// 更新, 新连接 / 每次读写取当前值, 不必重启进程。
	transport   *http.Transport
	connectNs   atomic.Int64 // 建连超时 (纳秒)
	streamIdlNs atomic.Int64 // 流空闲超时 (纳秒)

	gatePath string // 定时锁与历史性能样本的状态文件 (var/gate-state-2.json)
	// perfSaved 是历史性能样本上次落盘的时刻 (写盘节流; 零值 = 还没存过)。
	perfMu    sync.Mutex
	perfSaved time.Time
	// gateSaveMu 串行化状态文件写入: 锁事件与历史样本落盘可能并发调用。
	gateSaveMu sync.Mutex

	logMu  sync.Mutex
	logW   *os.File
	logger *log.Logger
	logDay string // 当前日志文件所属的本地日期 (按天轮转用)

	// 只读观测面 (TUI): 进行中的请求、最近事件、事件序号。纯内存、不落盘、不参与记账,
	// 服务重启即清空 —— 明细的事实来源仍是日志。
	flowMu sync.Mutex
	flows  map[uint64]*flow
	// 跨重启唯一的请求编号: 分钟数 (自最近一次「某月 1 日 03:00 本地」起, 见 observe_flow.go)
	// + 该分钟内从 0 起的请求序号。下一笔在 idMin 不变时序号 +1, 分钟变化时序号归零。
	idMin  int
	idSeq  int
	evMu   sync.Mutex
	events [viewEvents]viewEvent
	evNext uint64 // 累计事件序号 (TUI 拿它当起点, 只取新增的那部分)
	// 速度参考参数表 (每小时重算, 驻内存): 只存不消费, 供观察面 / TUI / 告警后续使用。
	perfRefMu sync.RWMutex
	perfRef   *PerfRef
	// born 是服务进程的启动时刻: 观测面 /state 的 started_at 由它来, TUI 顶栏据此
	// 显示服务运行时长 (分开模式不依赖 TUI 自己的启动时刻)。
	born time.Time
}

// aliasTarget 是候选链上的一环: 候选 (U) 键 + 它的上游真实模型名。
type aliasTarget struct {
	Upstream string // U 键
	Model    string // 上游真实模型名 (日志与观测里的 model 字段)
}

func newApp(c *Config) (*App, error) {
	a := &App{
		upstreams: map[string]*UpstreamCfg{},
		aliases:   map[string][]aliasTarget{},
		scheds:    map[string]*sched{},
		cands:     map[string]*cand{},
		flows:     map[uint64]*flow{},
		sticky:    newSticky(),
		born:      time.Now(),
	}
	a.applyConfig(c)
	if err := a.openLog(); err != nil {
		return nil, err
	}
	// 锁状态放在日志同目录 (var/), 不进仓库。
	if c.LogPath != "" {
		a.gatePath = filepath.Join(filepath.Dir(c.LogPath), "gate-state-2.json")
	}
	a.loadGateState()
	return a, nil
}

// applyConfig 重建候选表与别名表; 调度单元与候选的运行时状态按身份保留, 不因热加载被重置。
func (a *App) applyConfig(c *Config) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cfg = c
	// 三项超时热加载: connect / stream_idle 原子存, 建连与每次读写取当前值;
	// response_header 写回已建 Transport (net/http 每笔请求开始时读该字段即生效)。
	to := c.timeouts()
	a.connectNs.Store(int64(time.Duration(to.ConnectMs) * time.Millisecond))
	a.streamIdlNs.Store(int64(time.Duration(to.StreamIdleMs) * time.Millisecond))
	rh := time.Duration(to.ResponseHeaderMs) * time.Millisecond
	// 门控参数是全局的, 热加载直接生效; 队列与自适应上限按 (provider, key) 保留。
	a.gate = normGate(c.gate())
	if a.cands == nil {
		a.cands = map[string]*cand{}
	}
	if a.scheds == nil {
		a.scheds = map[string]*sched{}
	}
	a.upstreams = c.buildUpstreams()
	a.rebuildScheds(c)
	old := a.aliases
	a.aliases = buildAliasTargets(c)
	// 粘性偏好跨热加载保留, 但候选还按身份跟随新顺序 (第 3 页调组内顺序后不点错候选),
	// 逻辑名没了或偏好候选被移除的作废, 从配置顺序重新积累。
	if a.sticky != nil {
		a.sticky.remap(old, a.aliases)
	}
	a.ensureTransport(rh)
}

// rebuildScheds 按 (provider, key) 重建 / 复用调度单元与候选状态。
// 同一 (provider, key) 下的候选共用一份队列与并发上限; 调度单元换了 key 的候选会
// 挂到新的调度单元上 (旧单元没人引用就丢掉)。
func (a *App) rebuildScheds(c *Config) {
	keep := make(map[string]*cand, len(a.upstreams))
	scheds := make(map[string]*sched, len(c.ApiKeys))
	for _, u := range sortedKeysOf(a.upstreams) {
		up := a.upstreams[u]
		sk := schedKey(up.Provider, up.Key)
		s := scheds[sk]
		if s == nil {
			// 先看同一轮里已建好的单元 (同 key 的后续候选必须共用), 再看热加载前的旧单元。
			if s = a.scheds[sk]; s == nil {
				s = newSched(up.Provider, up.Key, up.IntervalMs, c.declaredCap(up.Key))
				s.app = a
			}
			scheds[sk] = s
		}
		s.intervalMs = up.IntervalMs
		cd := a.cands[u]
		if cd == nil {
			cd = newCand(s, u)
		} else {
			cd.sched = s
		}
		// 锁恢复探测开关热加载生效; 关闭时顺手清掉残留的恢复态, 让到期锁回到普通时间锁。
		cd.recoverProbe = c.probeEnabled()
		if !cd.recoverProbe {
			cd.denyRecovery()
		}
		keep[u] = cd
	}
	a.scheds, a.cands = scheds, keep
}

// buildAliasTargets 把展开后的候选链转成运行时别名表 (候选 = U 键 + 真实模型名)。
func buildAliasTargets(c *Config) map[string][]aliasTarget {
	aliases := map[string][]aliasTarget{}
	for name, list := range c.expandedAliases() {
		for _, pair := range list {
			aliases[name] = append(aliases[name], aliasTarget{Upstream: pair[0], Model: pair[1]})
		}
	}
	return aliases
}

// ensureTransport 启动时建一次 Transport (不重建连接池); 热加载只更新 response_header 超时。
func (a *App) ensureTransport(rh time.Duration) {
	if a.transport != nil {
		a.transport.ResponseHeaderTimeout = rh
		return
	}
	a.transport = &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			d := net.Dialer{Timeout: time.Duration(a.connectNs.Load())}
			conn, err := d.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			// 每次读写重设 idle 死线 (取自实时值) 实现流空闲超时。
			return &idleConn{Conn: conn, a: a}, nil
		},
		ResponseHeaderTimeout: rh,
	}
}

type idleConn struct {
	net.Conn
	a *App
}

func (c *idleConn) deadline() {
	ns := c.a.streamIdlNs.Load()
	if ns <= 0 {
		return // 未配置流空闲超时 (或旧配置没给): 不设死线, 0 不能当成"立即超时"
	}
	c.Conn.SetDeadline(time.Now().Add(time.Duration(ns)))
}

func (c *idleConn) Read(b []byte) (int, error) {
	c.deadline()
	return c.Conn.Read(b)
}

func (c *idleConn) Write(b []byte) (int, error) {
	c.deadline()
	return c.Conn.Write(b)
}
