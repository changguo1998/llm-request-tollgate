# 配置格式 v1 设计方案

- 状态: 草案, 待审阅
- 目标版本: 1.0.0 (配置格式不兼容, 按 `AGENTS.md` 版本号段走 MAJOR)
- 日期: 2026-11-28
- 适用文档: 替代 `docs/design.md` §4 的配置与调度部分, 其余章节不变

## 1. 背景与目标

现状把接入点、凭据、计费组、模型、候选五件事压在一行 `upstreams` 记录里:

1. 一行 = 一个 base_url 加一把 key, 模型清单挂在它下面 (`docs/design.md:306-321`)。
2. 额度锁的键是 (上游 id, `models[].billing`) (`src/gate_lock.go:104,120-128`)。
3. 候选身份是 (上游 id, 模型 id) (`src/config.go:126-157`)。
4. 每 key 限流类报错被归到额度档, 于是锁的是组而不是整条 key (`src/proxy_test.go:217-258`)。
5. 同一区域多把 key、同一 key 多账单池、同一账单池跨 key, 三种关系无法同时表达。

供应商可能是多来源中转, key 与计费组不是一一对应, 因此把五件事拆成独立实体, 用显式候选链与显式锁分组表达:

1. 结构: 五张实体表 (`providers` / `api_keys` / `models` / `upstreams` / `groups`) 加一张锁分组表 (`locks`)。
2. 默认粒度: 所有锁默认落在最细的 `upstream` 上, 需要放大范围时写 `locks` 里的组。
3. 调度粒度: 队列、并发上限、出队节拍、每 key 冷却落在 `(provider, key)` 上。
4. 不兼容旧配置与旧状态文件, 升级后按旧配置手写一份新配置。

## 2. 身份模型

五级身份, 从大到小:

| 编号 | 级 | 键 | 承载的运行时事实 |
|---|---|---|---|
| 1 | provider (P) | `providers` 表键 | 接入点 (base_url, headers, include_usage)、报错分类规则 |
| 2 | key (K) | `api_keys` 表键 | 凭据 (env)、`rpm_limit`、`concurrency`、并发上限与节拍 |
| 3 | model (M) | `models` 表键 | 真实模型名、展示参数 (reasoning 等) |
| 4 | upstream (U) | `upstreams` 表键 | 一条可路由候选 = (P, K, M); 默认锁粒度、日志与观测身份 |
| 5 | group (G) | `groups` 表键 | 客户端可见逻辑名, 值即候选链 (U 的有序数组) |

约束:

1. 一把 key 只隶属一个 provider (校验第 14 条)。所以 `K` 唯一确定 `(provider, key)` 这一层, 不需要再挂 P。
2. 候选本身就是 (P, K, M) 收敛出来的一行 U, 所以模型级事实都落在 U 上; 单独按 M 锁会误伤同模型的其它 provider。
3. 逻辑名只来自 `groups` 的键, 不再有「模型条目自带 alias、缺省等于模型 id」这条隐含规则。

锁种 (`locks` 的键) 六个: `quota` / `lowperf` / `backoff` / `breaker` / `concurrency` / `rate`。

## 3. 配置文件结构

### 3.1 顶层参数

与现有扁平键一致, 新增 `rate_lock_sec` 与六个锁组引用字段 (`*_lock_group`)。

| 编号 | 字段 | 类型 | 缺省 | 说明 |
|---|---|---|---|---|
| 1 | `listen` | string | `127.0.0.1:8787` | 监听地址 |
| 2 | `log_path` | string | `var/requests.jsonl` | 请求日志; 状态文件放同目录 |
| 3 | `connect_sec` | float | 10 | 建连超时 |
| 4 | `response_header_sec` | float | 120 | 等响应头超时 |
| 5 | `stream_idle_sec` | float | 240 | 流式空闲超时 |
| 6 | `interval_sec` | float | 0.5 | 未声明 `rpm_limit` 时的出队节拍 (最小间隔) |
| 7 | `sem_wait_sec` | float | 5 | 等信号量预算 |
| 8 | `queue_wait_sec` | float | 10 | 排队总预算 |
| 9 | `concurrency_lock_sec` | float | 3600 | 并发试探锁冷却时长 |
| 10 | `quota_lock_sec` | float | 600 | 额度锁时长 (响应里解析出重置时间时优先用解析值) |
| 11 | `breaker_lock_sec` | float | 300 | 熔断锁时长 (同上, 解析值优先) |
| 12 | `rate_lock_sec` | float | 60 | 频率类锁时长 (新增, 见 §4.7) |
| 13 | `perf_window_sec` | float | 300 | 性能窗口 (低性能锁样本与展示共用) |
| 14 | `lowperf_peak_max` | int | 5 | 低吞吐峰值门槛 |
| 15 | `lowperf_avg_max` | int | 1 | 低吞吐平均门槛 |
| 16 | `lowperf_rel_max` | float | 0.2 | 低吞吐相对门槛 |
| 17 | `lowperf_ttfb_max_sec` | float | 0 (关闭) | 高延迟阈值; 未写或任何非正值都表示关闭该项判定 |
| 18 | `lowperf_lock_sec` | float | 300 | 低性能锁时长 |
| 19 | `abort_timeout_sec` | float | 60 | 流式打断超时, 0 表示关闭 |
| 20 | `lowperf_exempt` | string[] | `[]` | 低性能豁免, 带层级前缀, 见 §4.8 |
| 21 | `retry_backoff_sec` | float[] | `[10, 20, 30]` | 退避序列, 长度即熔断阈值 |
| 22 | `sticky_ttl_sec` | float | 300 | 粘性偏好失效窗口 |
| 23 | `probe_enabled` | bool | `true` | 锁恢复探测开关 |
| 24 | `quota_lock_group` | string | `quota` | 额度锁用 `locks` 里的哪个组名 (§3.7) |
| 25 | `rate_lock_group` | string | `rate` | 频率锁用哪个组名 |
| 26 | `concurrency_lock_group` | string | `concurrency` | 并发锁用哪个组名 |
| 27 | `breaker_lock_group` | string | `breaker` | 熔断锁用哪个组名 |
| 28 | `backoff_lock_group` | string | `backoff` | 退避锁用哪个组名 |
| 29 | `lowperf_lock_group` | string | `lowperf` | 低性能锁用哪个组名 |

### 3.2 `providers`

| 编号 | 字段 | 类型 | 缺省 | 说明 |
|---|---|---|---|---|
| 1 | `name` | string | 无 (回落表键) | 显示名, 不校验唯一 |
| 2 | `base_url` | string | 必填 | 自带路径前缀 (含 `/v1`) |
| 3 | `headers` | map | `{}` | 认证头与其他附加头; 值里的 `${key}` 会替换为该 provider 所选 key 的真值 |
| 4 | `include_usage` | bool | `true` | 流式请求是否注入 `stream_options.include_usage` |
| 5 | `error` | array | `[]` | 报错分类规则, 按数组顺序判定, 见 §4.7 |

`headers` 规则:

1. 含 `${key}` 的头: 转发前替换占位符; 该头名先从客户端头副本里删掉, 再写入。
2. 不含占位符的头: 静态覆盖。
3. 允许多个头含 `${key}` (例如同时要 `Authorization` 与 `X-Api-Key`)。
4. 不写任何带 `${key}` 的头 = 不注入凭据。
5. 头名不得是 hop-by-hop 头 (`src/http.go:13-16`)。
6. 客户端带来的固定认证头始终先删 (`src/http.go:19-21`): `Authorization` / `Api-Key` / `X-Api-Key` / `api-key` / `X-Goog-Api-Key` / `Proxy-Authorization`。

### 3.3 `api_keys`

| 编号 | 字段 | 类型 | 缺省 | 说明 |
|---|---|---|---|---|
| 1 | `name` | string | 无 (回落表键) | 显示名 |
| 2 | `env` | string | 必填 | 环境变量名, 真 key 只在环境里, 不落盘 |
| 3 | `rpm_limit` | int | 无 (不限) | 每分钟请求上限; 有值时该 key 的出队节拍 = 60 / `rpm_limit` 秒 |
| 4 | `concurrency` | int | 无 | 并发上限的初始/参考值, 也是探顶起点 |

### 3.4 `models`

| 编号 | 字段 | 类型 | 缺省 | 说明 |
|---|---|---|---|---|
| 1 | `name` | string | 必填 | 上游真实模型名 (请求改写用) |
| 2 | `reasoning` | bool | `false` | 是否支持思考 |
| 3 | `thinking_level_map` | map | 空 | 推理等级到上游 effort 名 |
| 4 | `context_window` | int | 0 | 上下文上限, 只展示 |
| 5 | `max_tokens` | int | 0 | 单次输出上限, 只展示 |

`GET /v1/models` 按逻辑名聚合候选对应的模型条目: 推理等级取并集后按同名优先, 两个上限取最小值。

表键由生成器按模型名算: 同一真实模型名只被一家 provider 提供时, 表键就是模型名 (如 `kimi-k3`); 被多家共用时写成 `<provider>-<模型名>` (如 `deepseek-deepseek-flash` 与 `ustc-deepseek-flash`), `upstreams` 表键与之一致。因此同一个 `name` 出现在多条 `models` 记录里是正常的, 不产生告警 (§5 第 20 条)。

### 3.5 `upstreams`

一条记录 = 一条可路由候选。

| 编号 | 字段 | 类型 | 说明 |
|---|---|---|---|
| 1 | `provider` | string | 引用 `providers` 键 |
| 2 | `key` | string | 引用 `api_keys` 键 |
| 3 | `model` | string | 引用 `models` 键 |

不需要 `bill` 字段: 额度池改由 `locks.quota` 的组表达 (§3.7)。

### 3.6 `groups`

逻辑名到候选链: 键是客户端可请求的模型名, 值是有序的 `upstreams` 键数组, 顺序即 fallback 顺序。

1. 客户端请求里 `model` 填 `groups` 的键。
2. 同一个 U 可以出现在多个组里。
3. 没落进任何组的 U 自动补一个只含它的组, 组名 = provider 的 `name` + `-` + key 的 `name` + `-` + model 的 `name` (缺 `name` 用表键), 该组出现在 `GET /v1/models` 里, 与显式组撞名时报错 (§5)。

### 3.7 `locks`

按组名组织: 键是组名 (任意取), 值是组的数组, 每个组是成员数组。六种锁各自用顶层 `*_lock_group` 指向一个组名; 缺省值与锁种同名, 也可以多把锁指向同一个组名。

```json
"locks": {
  "quota":  [ ["u111", "u121"], ["p1(*)/m2"] ],
  "rate":   [ ["p1(k1)/*"] ],
  "perf":   [ ["p1(*)/m1"] ]
},
"quota_lock_group": "quota",
"rate_lock_group": "rate",
"breaker_lock_group": "perf",
"backoff_lock_group": "perf",
"lowperf_lock_group": "perf",
"concurrency_lock_group": "concurrency"
```

组名解析规则:

1. 顶层 `*_lock_group` 写了值就必须在 `locks` 里存在, 否则加载报错; 写空串或不写 = 不放大。
2. 不写 `*_lock_group` 时用锁种同名 (`quota` / `rate` / `concurrency` / `breaker` / `backoff` / `lowperf`); `locks` 里没有这个名字就不放大。
3. 多把锁可以指向同一个组名 (上例里 `breaker` / `backoff` / `lowperf` 共用 `perf`)。
4. 组名被子引用才有意义; 没被引用的组名加载时告警。

成员有两种写法:

| 编号 | 写法 | 含义 |
|---|---|---|
| 1 | `u111` | 具体一个 `upstreams` 键 |
| 2 | `p1(*)/m2` | provider 键 + 括号里的 key 键 + 模型键; 三段中任一可写 `*` 表示任意 |

通配示例:

| 编号 | 写法 | 含义 |
|---|---|---|
| 1 | `p1(*)/m2` | `p1` 下任意 key 上的 `m2` |
| 2 | `p1(k1)/*` | `p1` 的 `k1` 下所有 U, 即整条 key |
| 3 | `*(k1)/*` | 任意 provider 的 `k1` 下所有 U (因校验第 12 条, 等价上一条) |
| 4 | `*(*)/*` | 全部 U, 允许但一般不用 |

语法与展开规则:

1. 模式里写表键, 不写 `name`; 界面显示时再翻成 `name`。
2. 三段必须写全, 不允许只写 `p1` 或只写 `m1`。
3. `*` 只做整段通配, 不支持 `m*` 这种部分匹配。
4. 组内可以混写具体键与模式; 展开后按 U 去重。
5. 同一个组名内, 一个 U 只能落进一个组; 落进两个组即加载报错。
6. 展开后一个都没匹配上的组加载报错。
7. 空数组或未引用 = 该锁没有放大, 全部按默认粒度 (`upstream`) 加锁。

### 3.8 完整示例

下面是本设计的样例 (仓库里可直接用的版本见 `config.example.json`):

```json
{
  "listen": "127.0.0.1:8787",
  "log_path": "var/requests.jsonl",
  "connect_sec": 10,
  "response_header_sec": 120,
  "stream_idle_sec": 240,
  "interval_sec": 0.5,
  "sem_wait_sec": 5,
  "queue_wait_sec": 10,
  "concurrency_lock_sec": 3600,
  "quota_lock_sec": 600,
  "breaker_lock_sec": 300,
  "rate_lock_sec": 60,
  "perf_window_sec": 300,
  "lowperf_peak_max": 5,
  "lowperf_avg_max": 1,
  "lowperf_rel_max": 0.2,
  "lowperf_ttfb_max_sec": 30,
  "lowperf_lock_sec": 300,
  "abort_timeout_sec": 60,
  "lowperf_exempt": ["model:m2"],
  "retry_backoff_sec": [10, 20, 30],
  "sticky_ttl_sec": 300,
  "probe_enabled": true,

  "providers": {
    "p1": {
      "name": "provider-1",
      "base_url": "https://provider1.address/v1",
      "headers": { "Authorization": "Bearer ${key}" },
      "include_usage": true,
      "error": [
        { "name": "quota", "codes": [400, 422], "keywords": ["budget_exceeded", "Budget has been exceeded!"] },
        { "name": "rate", "codes": [429], "keywords": ["Rate limit exceeded for api_key"] },
        { "name": "server_internal", "codes": [500, 502, 503], "keywords": [] }
      ]
    }
  },

  "api_keys": {
    "k1": { "name": "key-1", "env": "FIRST_API_KEY", "rpm_limit": 20, "concurrency": 20 },
    "k2": { "name": "key-2", "env": "SECOND_API_KEY", "rpm_limit": 20, "concurrency": 20 }
  },

  "models": {
    "m1": { "name": "model-name-1", "reasoning": true, "thinking_level_map": {}, "context_window": 1000000, "max_tokens": 65536 },
    "m2": { "name": "model-name-2", "reasoning": true, "thinking_level_map": {}, "context_window": 1000000, "max_tokens": 65536 }
  },

  "upstreams": {
    "u111": { "provider": "p1", "key": "k1", "model": "m1" },
    "u112": { "provider": "p1", "key": "k1", "model": "m2" },
    "u121": { "provider": "p1", "key": "k2", "model": "m1" },
    "u122": { "provider": "p1", "key": "k2", "model": "m2" }
  },

  "groups": {
    "g1": ["u111", "u121"],
    "g2": ["u112", "u122"]
  },

  "locks": {
    "quota": [ ["p1(*)/m1"] ],
    "rate": [ ["p1(k1)/*"] ],
    "perf": [ ["p1(*)/m2"] ]
  },

  "quota_lock_group": "quota",
  "rate_lock_group": "rate",
  "breaker_lock_group": "perf",
  "backoff_lock_group": "perf",
  "lowperf_lock_group": "perf",
  "concurrency_lock_group": "concurrency"
}
```

## 4. 运行时语义

### 4.1 索引结构

| 编号 | 索引 | 键 | 用途 |
|---|---|---|---|
| 1 | 逻辑名到候选链 | `groups` 键 | 寻址、fallback、`/v1/models` |
| 2 | U 表 | `upstreams` 键 | 候选的全部属性、日志身份 |
| 3 | 调度单元表 | `(provider, key)` | 队列、并发上限、节拍 |
| 4 | 锁表 | `(锁种, U)` | 锁查询与落盘 |
| 5 | 粘性偏好 | `groups` 键 | 偏好候选下标 |

### 4.2 请求链路

1. 客户端 `model` 取逻辑名, 查候选链。
2. 按链序逐候选尝试: 组装上游请求 = `providers[p].base_url` + `providers[p].headers` + 真实模型名 `models[m].name`。
3. 流式且 `include_usage` 为真时注入 `stream_options.include_usage` (`src/http.go:32-56`); `/v1/responses` 不注入 (`src/serve_attempt.go:28-30`)。
4. 成功: 记 usage、性能样本、粘性偏好、日志。
5. 失败: 按 §4.7 分类, 决定上锁、退避、换下一候选。

### 4.3 调度单元与节拍

调度单元是 `(provider, key)`:

| 编号 | 项 | 规则 |
|---|---|---|
| 1 | 流量队列 | 每单元一条, 只保证出队节拍 |
| 2 | 模型队列 | 每单元下按 U 分, 出队即发, 只在熔断锁或退避时等 |
| 3 | 出队节拍 | `rpm_limit` 有值: `60 / rpm_limit` 秒; 否则顶层 `interval_sec` |
| 4 | 并发上限 | 见 §4.4 |

冷却不设 key 专用机制: 一律用 §4.5 的成组锁表达, 要整条 key 一起冷却就把组写成 `p1(k1)/*`。

### 4.4 并发上限状态机

并发上限只存在于运行时, 配置文件里的 `concurrency` 只是初始/参考值。

| 编号 | 事件 | 结果 |
|---|---|---|
| 1 | 启动加载 | 有落盘值用落盘值; 否则用配置 `concurrency`; 都没写用 1 |
| 2 | 队列满时发行试探笔 | 试探不占槽位 |
| 3 | 试探成功 | 上限加 1, 立刻落盘 |
| 4 | 试探笔撞并发类错误 (占槽 n 笔) | 上限 = n; 上 `concurrency` 锁 (§4.5); 落盘 |
| 5 | 占槽笔撞并发类错误 (占槽 n 笔, 含自己) | 上限 = n - 1 (下限 1); 上 `concurrency` 锁 (§4.5); 落盘 |
| 6 | 该单元有未到期的 `concurrency` 锁 | 不发行试探笔, 按当前上限正常排队 |
| 7 | `concurrency` 锁到期 | 从当前上限继续探顶 |
| 8 | 第 1 页对选中行按 `R` | 上限回到配置 `concurrency` (没写则 1), 立刻落盘 |

要点: 声明值只是起点, 上限可以探到声明值以上 (无天花板); 声明值偏大时靠第 4 / 5 行按实测回退。

### 4.5 六种锁

| 编号 | 锁种 | 触发 | 默认粒度 | 放大方式 | 时长 |
|---|---|---|---|---|---|
| 1 | `quota` | 报错命中类名为 `quota` 的规则, 或响应带额度重置时间 | U | `quota_lock_group` 指向的组 | 解析到的重置时间优先, 否则 `quota_lock_sec` |
| 2 | `rate` | 报错命中类名为 `rate` 的规则 | U | `rate_lock_group` 指向的组 | 解析到的重置时间优先, 否则 `rate_lock_sec` |
| 3 | `concurrency` | 本地上探撞上游并发类错误, 或报错命中 `concurrency` 类 | U | `concurrency_lock_group` 指向的组 | `concurrency_lock_sec` |
| 4 | `breaker` | 连续失败到退避序列长度 | U | `breaker_lock_group` 指向的组 | 解析到的恢复时间优先, 否则 `breaker_lock_sec` |
| 5 | `backoff` | 单次失败 | U | `backoff_lock_group` 指向的组 | 该笔失败序号对应的 `retry_backoff_sec` |
| 6 | `lowperf` | 吞吐或 TTFB 触阈值 | U | `lowperf_lock_group` 指向的组 | `lowperf_lock_sec` |

组锁的实现:

1. 命中时展开组的成员, 给每个成员各写一条锁记录, 到期时刻相同。
2. 命中成员的锁记录标 `trigger` 字段; 恢复探测只对触发成员发起, 同组其他成员跟随探测结果一起解锁或续锁。
3. 日志记三项: 锁种, 触发的 U, 组内成员数。

六种锁的默认粒度都是 U (最细), 要放大范围只写在 `locks` 里, 不再有「某类锁天生挂在 key 上」的特例。并发探顶的抑制由 `concurrency` 锁派生: 该 `(provider, key)` 下只要有未到期的 `concurrency` 锁, 就不发行试探笔; 把组写成 `p1(k1)/*` 即整条 key 一起冷却。

### 4.6 报错分类

`providers[].error` 是从前到后判定的数组:

1. 每个元素: `{ "name": 类名, "codes": [状态码...], "keywords": [关键词...] }`。
2. 类内是「或」: 状态码命中任一 **或** 匹配文本出现任一关键词, 即归入该类 (`codes` 与 `keywords` 都是空则规则无意义, 加载报错)。
3. 数组顺序即优先级, 第一个命中的类生效。`quota` 类必须排在前面 (额度不可重试)。
4. 匹配文本沿用现状: `error.type + error.code + error.message` 转小写, 没有 `error` 对象时退回整段 body (`src/errclass.go:46-66`)。
5. 类名到动作 (隐式映射): 类名与锁种同名 (`quota` / `rate` / `concurrency`) 时就上那把锁, 并按 `locks.<锁种>` 的组放大; 其它类名 (`server_internal` 等) 只做分类, 动作走兜底 (退避加熔断)。同名的一个类可以写很多关键词与状态码, 加类不必加锁。
6. 所有类都没命中: 兜底 (退避加熔断), 并记一笔未分类错误日志, 便于补规则。
7. 纯状态码规则的注意事项: 429 这类混用码不要只按状态码配 `quota`, 否则纯频率限制也会锁额度。

### 4.7 额度与频率的区分

1. `quota` 类 = 账单池没钱, 锁 U (可按 `locks.quota` 放大到池)。
2. `rate` 类 = 这把 key 的频率或额度到顶, 锁 U (通常按 `locks.rate` 放大到整条 key)。
3. `concurrency` 类 = 上游明确报并发到顶 (旧配置里就是这一类), 上 `concurrency` 锁; 与本地探顶撞错共用同一把锁种。
4. 分三类的原因: 一把 key 后面可能有多个来源, 一把 key 也可能被多个候选共用; 混用会把无关的额度或并发一起冷却。

### 4.8 低性能豁免

`lowperf_exempt` 与 `locks` 共用一套引用写法, 支持通配。完整链路写法按 `group:provider(key)/model` 组织, 例 `group:g1:p1(k1)/m1`:

| 编号 | 写法 | 命中条件 |
|---|---|---|
| 1 | `provider:p1` | 触发的 U 属于该 provider |
| 2 | `key:k1` | 触发的 U 使用该 key |
| 3 | `model:m1` | 触发的 U 使用该 model |
| 4 | `upstream:u111` | 触发的 U 本身 |
| 5 | `group:g1` | 触发的 U 属于该组 |
| 6 | `group:g1:p1(k1)/m1` | 完整链路: 组 g1 里由 `p1(k1)/m1` 这条候选 |
| 7 | `group:g1:p1(*)/m1` | 同上, key 任意 |

规则:

1. 三段链 (`provider(key)/model`) 里 `*` 只做整段通配。
2. 未知前缀、引用不存在的键、展开后零匹配都加载报错。
3. 触发成员被豁免时不上锁, 也不展开组锁。
4. group 前缀按「属于任一被豁免的组」判定。

### 4.9 认证头与用量

1. 认证头: `providers[].headers` 的 `${key}` 模板 (§3.2), 替换发生在选定 key 之后。
2. `include_usage` 缺省 `true`: 流式请求注入 `stream_options.include_usage`, 拿到流末 usage chunk 才能记账与算吞吐; 不认该参数的网关显式写 `false`。
3. 注入的 usage chunk 会原样转发给客户端 (只改写 `model` 字段, `src/relay.go:100-136`)。
4. 拿不到 usage 时记 `missing_usage` 兜底 (现状不变)。

### 4.10 粘性偏好

按 `groups` 键记, 内容是偏好候选在链上的位置; 热加载后按 U 身份跟随新顺序, 逻辑名消失或候选被移除时作废 (现状机制不变)。

### 4.11 日志记录

逐笔 JSONL 字段沿用现状 (`src/log.go:15-56`), 只改身份字段并新增两项:

| 编号 | 字段 | 变化 |
|---|---|---|
| 1 | `upstream` | 值改成新 U 键 (`u111`), 不再是旧的上游 id |
| 2 | `provider` | 新增, 可选, 该笔命中的 provider 键 |
| 3 | `key` | 新增, 可选, 该笔使用的 key 键 |
| 4 | `logical` / `model` / `class` / `gate` 等 | 含义不变 (`model` 仍是真实模型名) |


## 5. 配置校验

加载时执行, 任一「报错」项都使进程拒绝启动; `-check` 走同一套。设置页离线编辑模式只放宽第 7 条 (env 未设置)。

| 编号 | 校验项 | 级别 |
|---|---|---|
| 1 | 五张实体表都存在且非空: `providers` / `api_keys` / `models` / `upstreams` / `groups` | 报错 |
| 2 | 引用存在: `upstreams[]` 的 `provider` / `key` / `model`; `groups[]` 里每个 U | 报错 |
| 3 | `groups` 每个值非空, 同一组内不重复列同一 U | 报错 |
| 4 | 同一 `(provider, key, model)` 只允许一行 `upstreams` | 报错 |
| 5 | `base_url` 非空且以 `http://` 或 `https://` 开头 | 报错 |
| 6 | `headers` 头名不得是 hop-by-hop 头 | 报错 |
| 7 | `api_keys[].env` 非空; 该环境变量未设置时报错 (离线编辑模式放行) | 报错 |
| 8 | `rpm_limit` 省略或大于 0; `concurrency` 省略或不小于 1 | 报错 |
| 9 | `error` 每项 `codes` 落在 100 到 599; `codes` 与 `keywords` 不能同时为空 | 报错 |
| 10 | `models[].name` 非空 | 报错 |
| 11 | 同一 `env` 被多个 `api_keys` 引用 | 报错 |
| 12 | 同一把 `key` 被多个 `provider` 的 `upstreams` 引用 | 报错 |
| 13 | `lowperf_exempt` 前缀合法, 通配与全链路写法合法, 引用存在, 展开后零匹配 | 报错 |
| 14 | `locks` 每组非空, 成员不重复, 模式三段写全, `*` 只整段通配, 引用存在, 展开后零匹配 | 报错 |
| 15 | 同一个组名下, 一个 U 不得落进两个组 | 报错 |
| 16 | 顶层 `*_lock_group` 写了值就必须在 `locks` 里存在 | 报错 |
| 17 | 顶层时间参数与 `retry_backoff_sec` 元素为负 (例外: `lowperf_ttfb_max_sec` 非正值表示关闭, 不报错) | 报错 |
| 18 | 某行 `upstreams` 没进任何 `groups` | 自动补组 (§3.6), 不报错 |
| 19 | 自动补出的组名与显式 `groups` 键撞名 | 报错 |
| 20 | `name` 重复 (仅 `providers` / `api_keys`; `models` 的 `name` 重复属正常, 见 §3.4) | 警告 |
| 21 | `locks` 里的组名没有被任何 `*_lock_group` 引用 | 警告 |

`-check` 输出概要: 五张表各多少条, 每个 `groups` 的候选链长度, 自动补出的组名清单。

## 6. 显示规范

名字规则: 有 `name` 用 `name`, 否则用表键。

| 编号 | 位置 | 显示 |
|---|---|---|
| 1 | 第 1 页上游表行 (每条 `(provider, key)` 一份调度状态) | `provider-1(key-1)`; 该供应商只有一把 api_key 时省略 `(key-1)`, 只写 `provider-1` (与事件文案同一口径) |
| 2 | 第 1 页上游表并发列 | 写在飞数与已探测出的上限 `N[(+1)]/cap`: `N` 是当前并发的在飞数 (始终显示), `(+1)` 黄字 = 有一笔试探不占槽位, `/cap` 是 §4.4 运行时探到的上限. **不写**配置声明的 `concurrency` (只在第 3 页看) |
| 3 | 第 1 页模型表表头 | `groups` 的键 (逻辑名) |
| 4 | 第 1 页模型表行 | `provider-1(key-1)/model-name-1`; 该供应商只有一把 api_key 时省略 `(key-1)`, 只写 `provider-1/model-name-1` (与事件文案同一口径) |
| 5 | 第 1 页记账或锁列 | 锁种与剩余时间; 组锁在被罩住的每一行都显示. 只铺上游粒度锁种 (额度 / 频率 / 并发 / 退避), 熔断与低性能锁按候选记账, 画在模型表的锁列; 颜色按锁种统一映射 (quota 亮红 / rate 亮品红 / concurrency 蓝 / breaker 红 / backoff 亮黄 / lowperf 黄, 见 `lockColor`) |
| 6 | 第 3 页设置页第 1 列调度单元面板 | 只读显示 `(provider, key)` 的 `rpm_limit` 与 `concurrency` 声明值: 一行写调度单元标签 + 两个数值 (`rpm` 在前、并发在后), 名称左对齐、数值右对齐, 不写列标题, 没写的值显示 `-`; 标签用各页同一套专属色 (供应商段与 api_key 段各一色) |
| 7 | 日志与 `/state` | 内部仍用表键 (`p1` / `k1` / `u111`), 只有界面用名字 |
| 8 | 第 1 页模型表的行过滤 | 只因为有锁才出现的 U 行 (从未被请求、无排队、无性能样本) 不显示; 锁信息挂在触发成员所在行。行显示条件 = 至少有一项非锁信息 (排队、在飞、进过队列、有性能样本、有粘性偏好) |
| 9 | 第 3 页设置页第 2 / 3 列 | 逻辑分组树: 组名一行 (逻辑名专属色) + 组内候选各占一行缩进 (`provider-1(key-1)/model-name-1`, 单 key 省略 `(key-1)`), 组内顺序即候选链顺序, `+/-` 调序后按 `s` 写回 `groups` |
| 10 | 第 2 页事件标识列的请求编号 | 前段 (分钟基数) 用前景色, 后两位 (分钟内序号) 按内存里记录的事件编号去重排序后的下标查色表上色 (每帧重算、不落盘, 滚动与筛选都不改色); 色表用除背景色以外的全部前景色; 第 1 页请求表的编号列用同一张表, 同一编号两页同色 |

页面分工: 配置里的东西在第 3 页; 运行时状态在第 1 页。所以并发上限的显示与重置都在第 1 页, 声明值只在第 3 页。

第 3 页按键 (v1 下组内顺序可改, 其余只读):

| 编号 | 键 | 作用 |
|---|---|---|
| 1 | `g` / `m` | 切到全局调度参数 / 逻辑分组面板 |
| 2 | `j` / `k` / `G` / 空格 | 在成员行之间移动光标 (组名标题行不停留) |
| 3 | `+/-` | 分组面板: 组内成员上下移一位 (即候选链顺序); 参数面板: 调数值 |
| 4 | `/` / `c` | 过滤分组树 (组名 / 供应商 / api_key / 模型) / 清除过滤 |
| 5 | `=` | 参数面板: 原位输入数值; 分组面板: 只提示用 `+/-` |
| 6 | `s` / `h` | 保存 (组内顺序写回 `groups`, 参数写回扁平键) 并热加载 / 只热加载 |

第 1 页按键 (现状基础上新增 `R`):

| 编号 | 键 | 作用 |
|---|---|---|
| 1 | `h` / `l` / `j` / `k` | 移动光标 |
| 2 | `u` | 解锁光标处的锁 |
| 3 | `R` | 重置光标所在上游行的并发上限到声明值; 只在光标位于上游表行时生效, 提示行也只在该情形显示这个键, 其它位置不显示提示、按键无动作 |
| 4 | `Enter` / `c` | 置粘性偏好 / 清除该逻辑名偏好 |

## 7. 观测面与控制接口

### 7.1 `GET /state`

1. 版本串从 `tollgate-state/2` 升到 `tollgate-state/3` (`src/observe.go:14`)。
2. 上游部分按 `(provider, key)` 一块, 带 `provider` / `key` 两个键、两者的显示名、`cap` (当前并发上限)、队列与在飞、节拍倒计时、各锁状态。
3. 候选部分按 U 一块, 带 `upstream` 键与显示名、`provider` / `key` / `model` 三个键、锁状态、性能样本与最近完成时刻。
4. 逻辑名部分带 `groups` 键与其候选链顺序。
5. 分开模式的 TUI 靠它渲染; 版本不匹配时提示换二进制 (`src/tui_state.go:49-51`)。

### 7.2 控制接口

| 编号 | 接口 | 作用 |
|---|---|---|
| 1 | `POST /cap/reset?provider=p1&key=k1` | 把该调度单元的并发上限重置为配置声明值并落盘, 返回重置后的上限 (新增) |
| 2 | `POST /unlock` | 清锁与退避, 支持 `upstream` / `model` 过滤 (保留, 参数改按 U 键) |
| 3 | `POST /sticky` | 置粘性偏好 (保留) |
| 4 | `GET /v1/models` | 逻辑名清单与展示参数 (保留, 数据源换成 `groups`) |
| 5 | `GET /version` | 版本号 (保留) |

## 8. 状态文件

1. 文件名换成 `gate-state-2.json`, 与请求日志同目录 (现名 `gate-state.json` 见 `src/app.go:90-94`)。
2. 顶层带 `version` 字段, 读到不认识的版本直接忽略并记一行日志。
3. 内容三块:
   - `locks`: 锁记录数组, 字段 `kind` (锁种)、`upstream` (成员)、`trigger` (触发成员, 组锁时标出)、`until_unix_ms`、`reason`、`path` (触发时用的上游路径, 恢复探测沿用)、`patterns` (组锁时记组的原始成员写法, 便于重启后按新配置重新展开)。
   - `caps`: `provider/key` 到当前并发上限。
   - `perf`: `upstream` 到 (样本笔数, 性能和), 供低性能锁的相对门槛比较。
4. 加载时清理配置里已不存在的 U 与调度单元记录。
5. 每次上限变化、每次加解锁都写盘 (上限变化包含探顶上升)。

## 9. 兼容与迁移

运行时不读旧配置 (`upstreams[].models` 那套结构), 启动时若检测到旧键直接报错退出并提示用迁移工具改写; 迁移工具负责把旧配置与旧请求日志转成新格式。

### 9.1 迁移范围

要迁移的有两项, 其余不动:

| 编号 | 对象 | 处理 |
|---|---|---|
| 1 | 配置里的默认参数与五类实体 | 由迁移工具一次性转换成新格式 (§9.2), 顶层默认参数原样带过来 |
| 2 | 请求日志 (`requests*.jsonl`) | 由迁移工具重写身份字段 (§9.3) |
| 3 | 旧 `gate-state.json` | 不迁移 (§9.4) |

### 9.2 迁移工具

形态: 二进制加一次性开关, 不参与运行时加载 (旧结构体只在这条路径上用), 避免把旧格式带进常驻代码路径:

```bash
./llm-request-tollgate -migrate-config <旧配置> -out <新配置> [-migrate-log <日志目录>]
```

输出与检查:

1. 打印迁移报告: 生成的 provider / key / model / upstream / group 数量, 以及被丢弃项清单。
2. 迁移完立刻对新配置跑同一套校验 (§5), 不通过则打印原因且不写文件。
3. 明文 key、`aliases` 旧键、`priority` 字段在迁移时丢弃 (新旧都不需要)。

### 9.3 配置映射规则

| 编号 | 旧 | 新 |
|---|---|---|
| 1 | `upstreams[i]` 的 `id` / `base_url` / `include_usage` / `errors` | `providers[<旧 id>]`, `name` 取旧 id; `error` 由旧的两档转成数组: 旧 `quota` → 类名 `quota`, 旧 `concurrency` → 类名 `concurrency`, 关键词与状态码原样复制 (类名与锁种同名即上对应锁, §4.6 第 5 条) |
| 2 | `auth_header` + `key_prefix` + `headers` | 合并进 `providers[].headers`: `auth_header` 对应的头写成 `key_prefix + "${key}"`, 其余头原样并入 |
| 3 | `key_env` | `api_keys[<旧 id>-key]`, `env` 取旧 `key_env`; 只有明文 `key` 没有 `key_env` 的上游报错 (旧明文 key 不迁移) |
| 4 | `models[]` 每条 | `models[<模型键>]`, `name` 取旧模型 id, 展示参数原样复制; 模型键口径同 §3.4: 模型 id 只被一家 provider 提供时就是模型 id, 跨 provider 共用时 `<旧 id>-<模型 id>` |
| 5 | `models[]` 每条 | `upstreams[<模型键>]` = `{ provider, key, model }` (键与第 4 行一致); 负 `priority` (停用) 的条目丢弃并列入报告 |
| 6 | `models[].billing` | 同一旧上游内同名 `billing` 的 U 合成 `locks.quota` 的一个组 (组名 `quota`, 与 `quota_lock_group` 缺省值一致); 没写 `billing` 的不进组 (即默认按单 U 锁) |
| 7 | 候选链顺序 (旧 `rebuildAliases` 排序) | `groups` 数组顺序: 模型 `priority` 降序 → provider `priority` 降序 → 配置顺序 → 模型 id |
| 8 | 旧 `groups` (组 = 别名的别名) | 按旧成员顺序展开成 U 列表后写进新 `groups`, 展开后去重 |
| 9 | `lowperf_exempt` 的真实模型 id | 每个 id 转成 `model:<新模型键>` (映射见第 4 行) |
| 10 | 顶层默认参数 | 原样复制; 新增 `rate_lock_sec` 用缺省 |

### 9.4 日志迁移

逐笔 JSONL 的字段含义不变 (§4.11), 只把身份字段换成新键:

| 编号 | 字段 | 处理 |
|---|---|---|
| 1 | `upstream` | 旧上游 id 加 `model` 字段查出对应行, 写成新 U 键 `<旧 id>-<模型 id>`; 查不到的行保留原值并计入报告 |
| 2 | `provider` | 补上旧上游 id |
| 3 | `key` | 补上 `<旧 id>-key` (§9.3 第 3 行) |
| 4 | 其余字段 | 原样保留 |

落地方式:

1. 当前日志与同日归档 (`requests-YYYY-MM-DD.jsonl`) 一起处理。
2. 输出到同目录的 `<原文件名>.v1`, 不覆盖原文件; 人工确认后再替换。
3. 报告打印处理条数、未匹配条数。

### 9.5 状态文件

不迁移旧 `gate-state.json`; 新版本只认 `gate-state-2.json`。旧文件留着不影响运行, 可以直接删。

### 9.6 升级步骤

1. `make build`。
2. `./llm-request-tollgate -migrate-config config.local.json -out config.v1.json -migrate-log var`。
3. 人工核对报告与生成结果 (尤其 `locks.quota` 的组是否符合实际账单池, 日志是否全部匹配上)。
4. `./llm-request-tollgate -check -config config.v1.json`。
5. 用 `*.v1` 替换原日志文件, 把旧配置指向新文件 (或替换符号链接), 重启服务。

## 10. 版本与提交

1. 版本从 `0.16.3` 升到 `1.0.0` (`src/version.go`), 同步 `Makefile:15`、`AGENTS.md:8`、`docs/api.md` 的版本引用。
2. 提交按批次拆 (§11), 首个提交带版本号升级; 提交信息用 Conventional Commits, 中文主题, 结尾「版本 1.0.0」。
3. 文档同步: 本文件落定后并入 `docs/design.md` (替换 §4 配置与调度部分), 并更新 `docs/api.md` (认证、`/state`、`/cap/reset`)、`docs/operations.md` (生成器与排障)、`docs/providers-api.md` (五家配置片段)、`config.example.json`。

## 11. 实现拆解

| 批次 | 内容 | 主要文件 | 验收命令 |
|---|---|---|---|
| 1 | 新配置结构、归一化、`locks` 展开、全部校验、`-check` 概要 | `src/config.go`, `src/main.go` | `go test ./src -run 'TestConfig|TestLocks|TestCheck'`; `make check` |
| 2 | 运行时索引四层改造, 调度单元改 `(provider, key)`, 节拍按 `rpm_limit` | `src/app.go`, `src/gate.go`, `src/gate_queue.go` | `go test ./src -run 'TestGate|TestQueue|TestRpm'` |
| 3 | 六种锁与组锁、并发上限状态机与落盘、恢复探测 | `src/gate_lock.go`, `src/gate_state.go`, `src/recover_probe.go` | `go test ./src -run 'TestLock|TestRecovery|TestCap|TestState'` |
| 4 | 代理链路: 候选展开、`${key}` 头模板、`include_usage`、报错数组按序判定 | `src/http.go`, `src/serve*.go`, `src/errclass.go`, `src/relay.go` | `go test ./src -run 'TestProxy|TestClassify|TestRelay'` |
| 5 | 观测面 v3、三页显示、`R` 重置、`POST /cap/reset` | `src/observe*.go`, `src/tui*.go`, `src/http.go` | `go test ./src -run 'TestTui|TestState|TestCapReset'` |
| 6 | 生成器输出新格式、示例配置、四份文档 | `scripts/gen_tollgate_config.example.py`, `config.example.json`, `docs/*.md` | `python3 scripts/gen_tollgate_config.example.py --dry-run`; `jq . config.example.json`; `make check` |
| 7 | 迁移工具: 配置转换、日志重写、报告与校验 | `src/migrate.go` (新增), `src/main.go`, `src/log.go` | `go test ./src -run 'TestMigrate'`; 对 `test/` 下的旧样例配置与日志各转一份并比对 |

整体验收:

```bash
make check
./llm-request-tollgate -check -config config.example.json
./llm-request-tollgate -config config.example.json &
curl -s 127.0.0.1:8787/v1/models | jq -c '[.data[].id]'
curl -s 127.0.0.1:8787/state | jq -c '.ver, (.ups | length), (.cands | length)'
curl -s -X POST '127.0.0.1:8787/cap/reset?provider=p1&key=k1' | jq -c .
```

## 12. 决策项

| 编号 | 决策 | 结论 |
|---|---|---|
| D24 | 配置结构 | 五张实体表加 `locks` 的规范化结构, 取代 `upstreams[].models` 嵌套 |
| D25 | 锁粒度 | 默认 `upstream` (最细), 用 `locks` 的组放大 |
| D26 | 组写法 | 嵌套数组, 成员支持 `provider(key)/model` 通配, `*` 只整段 |
| D27 | 调度粒度 | `(provider, key)`: 队列、节拍、并发上限; 冷却一律用成组锁表达, 不设 key 专用冷却 |
| D28 | 节拍与上限 | `rpm_limit` 决定节拍; `concurrency` 只是起点, 保留探顶 |
| D29 | 上限落盘 | 落盘值优先于声明值; 每次变化落盘; 第 1 页 `R` 重置到声明值 |
| D30 | 撞并发错误 | 上限按实测回退 (撞错后仍能并发的笔数); 上 `concurrency` 锁, 时长 `concurrency_lock_sec` |
| D31 | 报错分类 | `error` 改按序数组, 类内 `codes` 或 `keywords`; 类名与锁种同名 (`quota` / `rate` / `concurrency`) 即上对应锁, 其余类名兜底 |
| D32 | 认证头 | 统一为 `headers` 的 `${key}` 模板, 允许多个头 |
| D33 | 用量注入 | `include_usage` 缺省 `true` |
| D34 | 兼容 | 不读旧配置、不迁旧状态, 版本 `1.0.0` |
| D35 | 显示 | 有 `name` 用 `name`; U 显示三段拼接; 自动组名用 `-` 拼接并入 `/v1/models` |
| D36 | 低性能豁免 | 任意层级, 支持通配与全链路写法 (`group:g1:p1(k1)/m1`) |
| D37 | 观测与控制 | `/state` 升 v3; 新增 `POST /cap/reset`; 日志记「锁种 + 触发 U + 组内成员数」 |
| D38 | 迁移范围 | 迁移配置默认参数与实体、迁移请求日志 (重写 `upstream` 并补 `provider` / `key`); 不迁移旧 `gate-state.json` |
| D39 | 锁组命名 | `locks` 的键是组名 (任意取), 六种锁各自用顶层 `*_lock_group` 指向组名, 缺省与锁种同名, 允许多把锁共用一个组名 |

## 13. 未决与风险

设计决策已全部定稿, 下表是留到实现时处理的风险项:

| 编号 | 事项 | 处理 |
|---|---|---|
| 1 | 生成器如何从 store 输出新格式 (哪些维度生成 U, `locks` 是否生成) | 按 store 的 provider 与模型清单生成 `upstreams`; `locks` 留空由手写 |
| 2 | 控制接口无鉴权, 仅靠监听 `127.0.0.1` | 维持现状 |
| 3 | 组锁展开后成员可能很多, 状态文件体积变大 | 记录组的原始成员写法 (`patterns`), 不逐条展开 |
| 4 | 迁移工具要保留旧结构体, 只在一次性路径上用 | 单文件放 `src/migrate.go`, 常驻加载路径不引用 |
