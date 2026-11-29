# 上游错误分类：逻辑 / 调研结果 / 配置样例

> 用途：为 `providers[].error` 的按序规则数组提供判定逻辑、依据与可直接落地的配置样例
> (配置格式 v1, 见 `docs/design-config-v1.md` §4.6 与 D31)。
> 调研日期 2026-10-13；第 2 节含对真实上游的一次性直连实测, 第 3 节已按配置格式 v1 改写。
> 脱敏：本文不含真实密钥、账号标识与自建网关地址 (base_url 一律写占位符或公开厂商域名) ——
> `config.local.json` 是 gitignored 的「地址与密钥不入库」文件, 真实值只在那里。

---

# 1. 逻辑

## 1.1 一句话原则

**状态码只用来收敛候选集, 定类必须落到 body 的结构化字段或关键词；判不出来就走通用兜底并记一条
未分类样本, 绝不默认当额度锁。**

理由：多家的 429 都是「限流与额度共用」的状态码, 且额度错误的状态码会随网关版本漂移。

| 上游 | 429 可能是 | 判定依据 |
|---|---|---|
| `ustc` (LiteLLM) | 限流 / 预算耗尽 | `error.type`: `budget_exceeded` vs `rate_limit_error` |
| `arkcp` / `arkap` | 限流 / 套餐额度 / 过载 | `error.code`: `RateLimitExceeded.*` vs `QuotaExceeded*` vs `ServerOverloaded` |
| `group` (CLIProxyAPI) | 限流 / 账号额度 | message 关键词 (无稳定 code) |
| OpenAI (直连) | 限流 / 额度 | `error.code`: `rate_limit_exceeded` vs `insufficient_quota` 系列 |
| Kimi (直连) | 限流 / 余额 | `error.type`: `rate_limit_reached_error` vs `exceeded_current_quota_error` |
| `deepseek` (官方直连) | 并发超限 429 / 余额不足 402 | 状态码 + message 关键词 |

## 1.2 判定流水线（顺序固定）

1. **前提**：只在「首字节尚未写给下游」时分类。流已开始就没有分类可言, 只能发 SSE error 事件
   (`docs/design-config-v1.md` §4.2 第 5 条)。
2. **取 body**：截断到 8 KB；先试 JSON 解析, 抽出 `error.type` / `error.code` / `error.message`
   (同一路径覆盖 OpenAI 形、方舟形与 Anthropic 形 `type=error` 包裹)；JSON 失败 (个别网关回纯文本)
   则用原始 body。
3. **拼匹配文本** = `type + code + message`, 统一转小写。不要只挑一个字段 —— 有的上游关键词只在
   `type` (LiteLLM), 有的只在 `code` (方舟, 其 `type` 常为空串), 有的只在 `message` (group)。
4. **按数组顺序匹配**：`providers[].error` 是从前到后的数组, 第一个命中的类生效。每条规则形如
   `{ "name": 类名, "codes": [状态码...], "keywords": [关键词...] }`, 类内是「或」——
   状态码命中 `codes` 里任一, **或**匹配文本出现 `keywords` 里任一, 都归入该类；`codes` 与
   `keywords` 同时为空则规则无意义, 加载报错。
5. **命中即定动作**（只有类名与锁种同名才上锁, 见 `docs/design-config-v1.md` §4.6 第 5 条）：
   - `quota` → 上 `quota` 锁 (时长取响应里解析到的重置时间, 否则 `quota_lock_sec`), 换下一个候选
     (该候选在锁期内不可重试)；配了 `locks.quota` 就按组放大
   - `rate` → 上 `rate` 锁 (解析值优先, 否则 `rate_lock_sec`), 换下一个候选；通常把组写成整条 key
   - `concurrency` → 上 `concurrency` 锁 (时长 `concurrency_lock_sec`), 只锁超发试探, 本笔按普通错误
     继续走
   - 其它类名 (`server_internal` 等) 只做分类与日志, 动作走兜底：退避 `retry_backoff_sec` 的第 n 项,
     连续失败到序列长度即上 `breaker` 锁
   - 全不命中 → 落兜底, 并记一条未分类样本

## 1.3 状态码与关键词的用法

1. **类内是「或」, 类间先到先得**：一条规则里 `codes` 与 `keywords` 同权, 任一命中即归入该类；
   数组靠前的类先判, 命中即止。所以 `codes` 只放这类专属的状态码, 混用码交给 `keywords` 判。
2. **混用码不进 `codes`**：429 在同一家可能是限流、额度、并发或过载, 写进 `quota.codes` 会让纯限流
   也锁额度。做法是 `quota` 的 `codes` 只写专属码 (400 / 402 / 403 / 422 按上游取子集), 429 靠
   `budget_exceeded` 一类关键词命中 —— LiteLLM 的 `budget_exceeded` 历史用过 400 / 422 / 429,
   新版权威值是 422 而 USTC 实测 429。
3. **专属码可以只按状态码判**：DeepSeek 的 402 只表示余额不足, 写进 `quota.codes` 即可, 不必等关键词；
   同理 DeepSeek 的 429 官方口径只表并发, 可以写进 `concurrency.codes`。
4. **规则按 provider 写, 同一个码逐家不同义**：`403` 在方舟是额度信号 (`AccountOverdueError`),
   在 ustc 只是模型无权限 (`key_model_access_denied`)。`providers[].error` 逐家配置, 各写各的码。
5. **空 body 不算命中**：`arkap` 的 `/models` 404、`group` 的部分 404 是空 body, 关键词判不出,
   状态码又不在任何类的 `codes` 里时直接落兜底。

## 1.4 字段可信度（按上游选判定依据）

| 上游 | 主要依据 | 次要依据（兜底） | 不能用的 |
|---|---|---|---|
| `ustc` (LiteLLM) | `error.type`：`budget_exceeded` / `rate_limit_error` / `throttling_error` | message `Budget has been exceeded!`、`ExceededBudget:`、`Max parallel request limit reached` | 状态码（跨版本漂移） |
| `arkcp` / `arkap` | `error.code` 子串：`RateLimitExceeded.*`、`QuotaExceeded*`、`InflightBatchsizeExceeded`、`InvalidSubscription` | message：`overdue balance`、`free trial quota`、`usage quota` | `error.type`（常为空串）、状态码（429 有六类原因同码） |
| `group` (CLIProxyAPI) | message 子串 + 状态码 | — | `error.code`（不稳定）、`error.type`（`error` 有时是字符串而非对象） |
| `deepseek` (官方直连) | 状态码 402 / 429 (429 只表限流 / 并发, 额度固定走 402) | message: `Insufficient Balance` / `余额不足` / `Concurrency limit`; `error.type` 实测有值但都是请求级错误, 不区分额度与并发 | `error.code` (实测恒为 `invalid_request_error`, 无区分度) |
| OpenAI / Kimi（未来直连） | `error.code` / `error.type` | 限流头 `retry-after` | 状态码单判（两家 429 也是混用） |

## 1.5 关键词写法

1. **子串匹配 + 小写化**, 不用正则。
2. 取**最独特的片段**：`budget_exceeded` 优于 `budget`（后者会命中无关文本）。
3. 中英文都收（DeepSeek 有 `余额不足`, Kimi 有 `insufficient balance`）。
4. 方舟的 `code` 用**前缀族**写法：`QuotaExceeded` 已覆盖 `QuotaExceeded.AgentPlanQuotaExceeded`,
   `RateLimitExceeded` 已覆盖 `.EndpointRPMExceeded` 等, 不必逐个枚举。
5. 关键词表宁可短：**分类不了 = 退避 + 记未分类样本**（upstream + status + body 前 200 字）,
   拿到真实文案再补。误判成额度的代价 (锁该候选或整组, 再换下一个候选) 远高于多试一次。

## 1.6 易错点

1. **网关错误 vs 上游错误**：LiteLLM 会把上游错误重包成 `type=throttling_error` + message 含
   `<Provider>Exception`（如 `OpenAIException`）—— 这类是上游限流, 不是网关配额。动作同为退避, 可不区分。
2. **别用响应里的 `model` 判定或路由**：`group` 回写 `kimi-for-coding`、`arkcp` 回写
   `deepseek-v4-flash-ga-260731`, 与 `models[].name` 里配置的真实模型 id 对不上。
3. **过载类不归入 `quota` / `rate` / `concurrency` 三类**：503 `Server Overloaded`、方舟 / Kimi 的
   429 `ServerOverloaded` / `RequestBurstTooFast` / `engine_overloaded_error` 既不是并发上限也不是
   额度 → 通用兜底退避（DeepSeek 的 429 相反, 官方口径就是账号并发超限, 归并发）。
4. **上游限流 ≠ 并发上限**：只有明确说「并发 / 在途数 / max parallel」的才算 `concurrency` 类
   (只有这类才上 `concurrency` 锁)；RPM / TPM 类限流归 `rate` 类或走通用兜底。

---

# 2. 调研结果列表

> 本节是 2026-10 的实测记录, 事实与日期保持原样。其中「别名表」是旧配置的概念, 该键在配置 v1
> 已取消：真实模型 id 落在 `models[].name`, 逻辑名与候选顺序落在 `groups`
> (映射见 `docs/design-config-v1.md` §9.2)。下文引用的 design §4.x 指当时的 `docs/design.md`,
> 其配置与调度部分已由 `docs/design-config-v1.md` 替代。

## 2.1 上游身份与错误体形状

| 上游 id | base_url | 网关软件 | 错误体形状 |
|---|---|---|---|
| `ustc` | `https://api.llm.ustc.edu.cn/v1` | LiteLLM Proxy (uvicorn) | OpenAI 形 `error{message,type,param,code}` |
| `arkcp` | `https://ark.cn-beijing.volces.com/api/coding/v3` | 火山方舟 Coding Plan | 方舟形 `error{code,message,param,type}` |
| `arkap` | `https://ark.cn-beijing.volces.com/api/plan/v3` | 火山方舟 Agent Plan | 同上 |
| `group` | `<group-base>/v1`（真实值见 config.local.json） | CLIProxyAPI + nginx | OpenAI 形；`/v1/messages` 上是 Anthropic 形 |
| `deepseek` | `https://api.deepseek.com/v1` | DeepSeek 官方 API (openresty) | OpenAI 形 `error{message,type,param,code}` |

判定依据 (实测)：`ustc` 的 401 body 点名 `LiteLLM_VerificationTokenTable` + 响应头 `server: uvicorn`,
USTC 技术更新页也写明网关是 LiteLLM；`group` 的 401 响应头带 `X-CPA-TRACE-ID` / `X-CPA-VERSION`
(CPA = CLI Proxy API) 且未知模型文案 `unknown provider for model X` 是其专有字符串；`arkcp` / `arkap`
响应头 `server: istio-envoy` + `x-request-id`；`deepseek` 是官方域名, 401 / 400 实测为 OpenAI 形
JSON, message 带 `(request_id: …)`, 响应头 `server: openresty` + `x-ds-trace-id`。

**结论：规则按上游写, 不按模型厂商写。** 同一个 `deepseek-v4-flash` 走四家网关, 错误体分别是
LiteLLM 形 / 方舟形 / CLIProxyAPI 形；第五家 `deepseek` 是官方直连 (2026-10-17 加入, 排在
`deepseek-v4.1-flash` 候选末尾作兜底), 厂商规范只对它适用。

## 2.2 实测错误清单

### `ustc`（LiteLLM）

| 场景 | 状态码 | `error.type` | body 原文（已脱敏） |
|---|---|---|---|
| 无 key | 401 | `auth_error` | `Authentication Error, No api key passed in.` |
| key 无效 | 401 | `token_not_found_in_db` | `Unable to find token in cache or \`LiteLLM_VerificationTokenTable\`` |
| **额度撞墙** | **429** | **`budget_exceeded`** | `Budget has been exceeded! Key=<key-descriptor> (sk-...<masked>) Current cost: 100.9879641999998, Max budget: 100.0` |
| 模型无权限 | 403 | `key_model_access_denied` | `key not allowed to access model. This key can only access models=[...]. Tried to access X` |

- 429 上**没有** `Retry-After`, 也没有 `x-ratelimit-*`（响应头只有 `server: uvicorn`）。
- `/v1/messages`（Anthropic 端点）存在, 错误体仍是 OpenAI 形；`/v1/models` 也会因预算耗尽直接 429
  （预算检查在路由之前）。
- 403 的 message 回显该 key 的**完整可用模型清单** —— 零成本拿白名单的办法。
- 新版权威状态码是 422（`litellm/__init__.py` 的 `budget_exceeded_status_code = 422`, 注释写明
  「set to 429 to restore the pre-422 response code」）, 历史用过 400 / 429。

### `arkcp` / `arkap`（火山方舟）

| 上游 | 场景 | 状态码 | `error.code` | body 原文（已脱敏） |
|---|---|---|---|---|
| arkcp | 模型不在 Coding Plan 内 | 404 | `UnsupportedModel` | `The requested model does not support the coding plan feature. ... Request id: <id>` |
| arkap | 模型不在 Agent Plan 内 | 404 | `UnsupportedModel` | `... does not support the agent plan feature ...` |
| arkap | 订阅缺失 / 过期 | 400 | `InvalidSubscription` | `Your account (<account-id>) does not have a valid AgentPlan subscription, or your subscription has expired. ...` |

- 错误体：`{"error":{"code":"...","message":"... Request id: <id>","param":"","type":""}}`,
  `type` 常为空串 → 关键词只能取自 `code` 与 `message`。
- `arkcp` 有 `/models` (135 个), `arkap` 的 `/models` 是 404 空 body。
- **`arkcp` 的 `/models` 不含 Coding Plan 可用 id**：别名表里 9 个 arkcp id 在 `/models` 里 0 命中,
  但逐个 1 token 实测 **9/9 全部 200 可用** → design §4.5「真实模型 id 以 `/models` 为准」对它不成立。
- 成功响应头带 `x-request-id` / `x-client-request-id`；无 `x-ratelimit-*`、无 `Retry-After`。
- 用量字段：`prompt_tokens_details.cached_tokens`、`completion_tokens_details.reasoning_tokens`。

### `group`（CLIProxyAPI）

| 场景 | 状态码 | body 原文 |
|---|---|---|
| 无 key | 401 | `{"error":"Missing API key"}` —— **error 是字符串, 不是对象** |
| 未知模型 | 400 | `{"error":{"message":"unknown provider for model X","type":"invalid_request_error","code":"model_not_found","param":"model"}}` |
| body 不合法 | 400 | `{"error":{"message":"messages must not be empty","type":"invalid_request_error"}}`（无 `code`） |
| 未知路由 | 404 | 空 body |
| `/v1/messages` 未知模型 | 400 | `{"type":"error","error":{"type":"invalid_request_error","message":"unknown provider for model X"}}` —— **Anthropic 形** |

- `/v1/models` 可用 (30 个), 别名表里 group 的 18 个 id **全部命中** ✓。
- 成功响应头带 `X-Cpa-Trace-Id`；无 `x-ratelimit-*`。
- 该网关自己会对上游额度错误做「换项目 / 换预览模型」重试 (`/v0/management/quota-exceeded/*`),
  所以**不一定把上游的额度错误透出来**。
- 它上游接的是 Codex / Claude Code 一类**账号池**, 额度与风控文案随账号方变化, 无法穷举。

### `deepseek`（官方直连, 2026-10-17 实测）

| 场景 | 状态码 | `error.type` | body 原文（已脱敏） |
|---|---|---|---|
| key 无效 | 401 | `authentication_error` | `Authentication Fails, Your api key: ****alid is invalid (request_id: <id>)` |
| 模型不存在 | 400 | `invalid_request_error` | `The supported API model names are deepseek-flash, deepseek-v4-pro, but you passed X. (request_id: <id>)` |
| 参数越界 | 400 | `invalid_request_error` | `Invalid temperature value, the valid range of temperature is [0, 2] (request_id: <id>)` |

- 错误体：`{"error":{"message":"...","type":"...","param":null,"code":"invalid_request_error"}}`；
  三例的 `error.code` 都是 `invalid_request_error`, 没有区分度。
- 响应头：`server: openresty`、`x-ds-trace-id`；401 / 400 上无 `Retry-After` / `x-ratelimit-*`。
- 402 (余额不足) 与 429 (并发超限) 的 body 原文未实测到 (账号有余额、并发打不满), 见 §2.4。
- `/v1/models` 可用, 返回 `deepseek-flash` / `deepseek-v4-pro`。

## 2.3 当前可用性与别名表问题（2026-10-13 实测）

| 上游 | 状态 | 证据 | 恢复条件 |
|---|---|---|---|
| `ustc` | ✗ 全部请求 429 | `budget_exceeded`, Current cost 100.99 / Max budget 100.0（对应 24h 窗口 100） | 等窗口重置 |
| `arkap` | ✗ 全部请求 400 | `InvalidSubscription`（AgentPlan 订阅缺失或过期） | 续订 |
| `arkcp` | ✓ 9/9 别名 id 可用 | 逐个 1 token 实测 200 | — |
| `group` | ✓ `/models` 与 18/18 别名 id 对齐 | 实测 200 | — |

1. `ustc` 的 `deepseek-v4-flash-ascend` 不在该 key 可用清单里 → 该候选恒 403（白等一轮 fallback）。
2. `arkap` 的 4 个末位候选（`deepseek-v4-flash-ga-260731`、`deepseek-v4-pro-ga-260813`、
   `glm-5-3-flash-260828`、`kimi-k2-8-preview`）当前恒 400 `InvalidSubscription` ——
   规则表会把它判为额度类锁掉, 但更彻底的做法是删候选或续订。
3. 别名 id 的校验手段：`group` 用 `/models`（18/18 ✓）；`arkcp` **不能**用 `/models`；
   `ustc` 用 403 的 `key_model_access_denied` message 拿白名单；`arkap` 无 `/models`。

## 2.4 厂商官方规范（仅直连官方 API 时适用）

### DeepSeek

- `https://api.deepseek.com`（Anthropic 兼容端点 `/anthropic`）；`Authorization: Bearer sk-...`。
  本仓用 `https://api.deepseek.com/v1` —— 官方说明 `/v1` 只是 OpenAI 兼容前缀, 与模型版本无关。
- **错误体**：2026-10-17 实测是 OpenAI 形 JSON
  `{"error":{"message":...,"type":...,"param":null,"code":"invalid_request_error"}}`；
  旧记录「未认证返回纯文本 `Authentication Fails (governor)`」在 2026-10-17 已不复现。
  `error.type` 有值 (`authentication_error` / `invalid_request_error`), 但额度与并发两档仍靠
  状态码 + message 判定。
- **并发上限**（账号级, 与用哪个 key 无关）：`deepseek-flash` 2500, `deepseek-v4-pro` 500；
  超过即 429。限流页只写并发超限, 错误码页还提到发送过快 / QPS; 两者都不涉及余额。

| HTTP | 官方标签 | 归类 | 关键词 |
|---|---|---|---|
| 402 | Insufficient Balance | 额度 | `Insufficient Balance` / `余额不足` |
| 429 | Rate Limit Reached（发送过快 / 并发 / QPS 超限） | 并发 | `Concurrency limit` / `Rate limit` |
| 503 | Server Overloaded | 过载（退避） | `Server Overloaded` / `服务器繁忙` |
| 500 / 401 | Server Error / Authentication Fails | 服务端 / 鉴权 | `Server Error` / `Authentication Fails` |
| 400 / 422 | Invalid Format / Invalid Parameters | 请求错误 | `Invalid Format` / `Invalid Parameters` |

- 402 / 429 的 body 原文仍未实测到, 上表关键词来自官方措辞；关键词优先, 不命中就退回通用
  退避 (纯状态码规则只在该上游确实只能靠状态码判时才配), 不会误锁。
- 响应头：`server: openresty`、`x-ds-trace-id`；401 / 400 上无 `Retry-After` / `x-ratelimit-*`
  （官方亦无记载, 429 未验证）。
- 支持 `stream_options.include_usage`：开启后每个 chunk 都带 `usage` 字段（只有末块非 null）,
  **不单独发 usage-only chunk**；不开启时只有末块带 usage。
- 保活：流式发 SSE 注释 `: keep-alive`, 非流式发空行（代理解析要跳过）；10 分钟未开始推理则
  服务端断连。
- `/v1/models` 可用, 返回 `deepseek-flash` / `deepseek-v4-pro`。

### Kimi / Moonshot

- `https://api.moonshot.cn/v1`（国内）/ `https://api.moonshot.ai/v1`（国际, 账号与余额隔离, 混用 401）；
  Anthropic 端点 base 为 `/anthropic`。
- 错误体 `{"error":{"message":...,"type":...}}`, **实测从不带 `code`**。

| HTTP | `error.type` | 归类 | message 关键词 |
|---|---|---|---|
| 429 | `rate_limit_reached_error` | 限流 / 并发 | `We're receiving too many requests` / `reached organization TPD rate limit, current: …` / `concurrency limit` |
| 429 | `engine_overloaded_error` | 过载（按 `Retry-After` 等） | `The engine is currently overloaded` |
| 429 | `exceeded_current_quota_error` | 额度 | `insufficient balance` / `is suspended due to insufficient balance, please recharge` |
| 403 | `permission_denied_error` | 额度 / 风控 | 余额不足、账号受限；Kimi Code 订阅另有 `usage limit` / `concurrent request limit` |
| 401 / 404 | `invalid_authentication_error` / `incorrect_api_key_error` / `resource_not_found_error` | 鉴权 / 模型不存在 | `Invalid Authentication` / `Model not found` |

- 并发是**独立的并发请求数上限**（按充值分级 Tier0=1 … Tier5=100）, 不是 TPM/RPM 派生。
- 响应头：`Retry-After`、`X-RateLimit-Limit/Remaining/Reset`、`msh-request-id`、`x-msh-trace-id`。

### OpenAI

- `https://api.openai.com/v1`；错误体 `error{message,type,param,code}`。
- 429 必须看 `error.code`：限流 `rate_limit_exceeded` / `slow_down`；额度
  `credit_balance_exhausted` / `organization_spend_limit_exceeded` / `project_spend_limit_exceeded` /
  `organization_usage_limit_exceeded` / `usage_limit_exceeded`, 或 `error.type == "insufficient_quota"`。
- 过载：503 `service_unavailable_error` + `server_is_overloaded`。
- 限流头：`retry-after`(秒) 与 `x-ratelimit-limit/remaining/reset-{requests,tokens}`（reset 是 `1s` / `6m0s` 时长串）。
- 存量码**不要写死**：`invalid_api_key`、`billing_hard_limit_reached`、`insufficient_quota` 作为 code
  在现行官方文档中 0 命中。

### 火山方舟（通用, 含非套餐端点）

- `https://ark.cn-beijing.volces.com/api/v3`（注意是 `/api/v3`）；错误体 `error{code,message,param,type}`。
- 鉴权先于路由：未带合法 key 时任意路径都返回 401, **不能用 404 判断路径是否存在**。

| HTTP | `error.code` | 归类 |
|---|---|---|
| 429 | `RateLimitExceeded.Endpoint{RPM,TPM,FlexTPM}Exceeded` / `ModelAccount{Rpm,Tpm,FlexTpm}RateLimitExceeded` / `APIAccountRpmRateLimitExceeded` / `ModelAccountIpmRateLimitExceeded` / `AccountRateLimitExceeded` | 限流 (RPM / TPM / IPM) |
| 429 | `InflightBatchsizeExceeded` | **并发**（在途批大小, 文案「达到当前充值金额下的最大并发数限制」） |
| 429 | `QuotaExceeded` / `QuotaExceeded.AgentPlanQuotaExceeded` / `SetLimitExceeded` | 额度（免费额度 / 套餐 5h-周-月 限 / endpoint 用量上限） |
| 429 | `ServerOverloaded` / `RequestBurstTooFast` | 过载（退避, 非用户配额） |
| 403 | `AccountOverdueError` / `OperationDenied.ServiceOverdue` / `OperationDenied.FileQuotaExceeded` / `QuotaExceeded.DoubaoSearchFreeQuotaExceeded` | 额度 / 欠费 |
| 400 | `InvalidSubscription` | 额度（套餐未订阅或过期） |
| 404 | `ModelNotOpen` / `InvalidEndpointOrModel.NotFound` / `UnsupportedModel` | 模型不可用 |
| 401 / 400 / 500 | `AuthenticationError` / `InvalidAccountStatus` / `MissingParameter` / `InvalidParameter*` / `OutofContextError` / `InternalServiceError` | 鉴权 / 请求错误 / 服务端 |

- 响应头：`x-request-id`、`x-error-code`（如 `AuthN_AuthenticationError`）、`x-client-request-id`（可自带）；
  `Retry-After` / `x-ratelimit-*` 未确认。
- 限流维度：模型级（同主账号同模型, 不可调）+ 接入点级（RPM/TPM/IPM, 可调）；指标含 TPM / TPD / RPM / IPM / Inflight Batchsize。

## 2.5 其它核实到的事实

1. `stream_options.include_usage` 实测：`arkcp` ✓（usage chunk 的 `choices` 为空数组；方舟另有专有参数
   `chunk_include_usage` 做逐 chunk 累计）, `group` ✓, `deepseek` ✓（开启后每个 chunk 都带 usage,
   只有末块非 null, 不单独发 usage-only chunk）。
2. `/responses` 收尾差异（实测）：`arkcp` 会发 `data: [DONE]`（终态事件可能是 `response.incomplete`,
   `incomplete_details.reason=length`）；`group` **不发 `[DONE]`**, 只有 `response.completed`。
   → design §4.3「以 `response.completed` 判正常收尾」需放宽为「`response.completed` 或
   `response.incomplete` / `response.failed`, 且兼容有无 `[DONE]`」。
3. 模型名会被上游回写（`kimi-k2.8` → `kimi-for-coding`；`deepseek-v4-flash` → `deepseek-v4-flash-ga-260731`）。

## 2.6 未确认清单（不要写死进规则表）

1. `group` 的额度 / 限流文案（402 / 429）与并发文案 —— 未实测到。
2. `ustc` 的限流 (`rate_limit_error`) 与并发槽位超限文案 —— 该 key 被预算挡在更前面, 没打到。
3. 方舟的 `Retry-After` / `x-ratelimit-*` 是否存在。
4. DeepSeek 的 402 / 429 / 500 / 503 body 原文与 `Retry-After`（401 / 400 已于 2026-10-17 实测）；
   Chat Completions 流内错误事件形态。
5. OpenAI 的 `invalid_api_key` / `billing_hard_limit_reached` / `insufficient_quota`（作为 code）。

来源：[USTC API 使用](https://llm.ustc.edu.cn/guide/api-usage/)、[USTC 技术更新](https://llm.ustc.edu.cn/guide/technical-updates/)、[USTC 协议支持](https://llm.ustc.edu.cn/guide/protocol/)、[CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI)、[LiteLLM Error Reference](https://docs.litellm.ai/docs/proxy/error_reference)、[方舟错误码](https://docs.volcengine.com/docs/ark/error-codes?lang=zh)、[方舟 base url 与认证](https://docs.volcengine.com/docs/ark/base-url-and-authentication?lang=zh)、[DeepSeek error_codes](https://api-docs.deepseek.com/quick_start/error_codes)、[Kimi errors](https://platform.kimi.com/docs/api/errors.md)、[OpenAI error-codes](https://developers.openai.com/api/docs/guides/error-codes.md)、[OpenAI rate-limits](https://developers.openai.com/api/docs/guides/rate-limits.md)

---

# 3. 示例配置文件

## 3.1 完整形状（配置格式 v1）

五张实体表 (`providers` / `api_keys` / `models` / `upstreams` / `groups`) 加 `locks`, 顶层参数
扁平且时间一律按秒。字段含义与加载校验见 `docs/design-config-v1.md` §3 与 §5。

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
  "retry_backoff_sec": [10, 20, 30],
  "sticky_ttl_sec": 300,
  "probe_enabled": true,

  "quota_lock_group": "quota",
  "rate_lock_group": "rate",

  "providers": {
    "ustc": {
      "name": "ustc",
      "base_url": "https://api.llm.ustc.edu.cn/v1",
      "headers": { "Authorization": "Bearer ${key}" },
      "include_usage": true,
      "error": [
        {
          "name": "quota",
          "codes": [400, 422],
          "keywords": [
            "budget_exceeded",
            "Budget has been exceeded!",
            "ExceededBudget:",
            "exceeded budget for model="
          ]
        },
        {
          "name": "concurrency",
          "keywords": [
            "Max parallel request limit reached",
            "max_parallel_requests"
          ]
        },
        {
          "name": "rate",
          "keywords": [
            "Crossed TPM / RPM / Max Parallel Request Limit",
            "Rate Limit Handler for rate limit type",
            "Rate limit exceeded for",
            "Limit type: requests",
            "Limit type: tokens",
            "throttling_error"
          ]
        }
      ]
    },
    "arkcp": {
      "name": "arkcp",
      "base_url": "https://ark.cn-beijing.volces.com/api/coding/v3",
      "headers": { "Authorization": "Bearer ${key}" },
      "include_usage": true,
      "error": [
        {
          "name": "quota",
          "codes": [400, 403],
          "keywords": [
            "QuotaExceeded",
            "AgentPlanQuotaExceeded",
            "DoubaoSearchFreeQuotaExceeded",
            "SetLimitExceeded",
            "AccountOverdueError",
            "ServiceOverdue",
            "FileQuotaExceeded",
            "InvalidSubscription"
          ]
        },
        {
          "name": "concurrency",
          "keywords": ["InflightBatchsizeExceeded"]
        },
        {
          "name": "rate",
          "keywords": [
            "RateLimitExceeded",
            "ModelAccountRpmRateLimitExceeded",
            "ModelAccountTpmRateLimitExceeded",
            "ModelAccountFlexTpmRateLimitExceeded",
            "ModelAccountIpmRateLimitExceeded",
            "APIAccountRpmRateLimitExceeded",
            "AccountRateLimitExceeded"
          ]
        }
      ]
    },
    "arkap": {
      "name": "arkap",
      "base_url": "https://ark.cn-beijing.volces.com/api/plan/v3",
      "headers": { "Authorization": "Bearer ${key}" },
      "include_usage": true,
      "error": [
        {
          "name": "quota",
          "codes": [400, 403],
          "keywords": [
            "QuotaExceeded",
            "AgentPlanQuotaExceeded",
            "SetLimitExceeded",
            "AccountOverdueError",
            "ServiceOverdue",
            "InvalidSubscription"
          ]
        },
        {
          "name": "concurrency",
          "keywords": ["InflightBatchsizeExceeded"]
        },
        {
          "name": "rate",
          "keywords": [
            "RateLimitExceeded",
            "ModelAccountRpmRateLimitExceeded",
            "ModelAccountTpmRateLimitExceeded",
            "APIAccountRpmRateLimitExceeded",
            "AccountRateLimitExceeded"
          ]
        }
      ]
    },
    "deepseek": {
      "name": "deepseek",
      "base_url": "https://api.deepseek.com/v1",
      "headers": { "Authorization": "Bearer ${key}" },
      "include_usage": true,
      "error": [
        {
          "name": "quota",
          "codes": [402],
          "keywords": ["insufficient balance", "insufficient_balance", "余额不足"]
        },
        {
          "name": "concurrency",
          "codes": [429],
          "keywords": ["concurrency", "rate limit"]
        }
      ]
    },
    "group": {
      "name": "group",
      "base_url": "<group-base>/v1",
      "headers": { "Authorization": "Bearer ${key}" },
      "include_usage": true,
      "error": [
        {
          "name": "quota",
          "codes": [402],
          "keywords": [
            "user_credits_insufficient",
            "user_period_limit_exceeded",
            "insufficient",
            "usage limit",
            "credits"
          ]
        },
        {
          "name": "rate",
          "keywords": [
            "rate_limit_error",
            "too many requests",
            "Rate limit reached"
          ]
        }
      ]
    }
  },

  "api_keys": {
    "ustc-key": { "name": "ustc-key", "env": "USTC_API_KEY", "rpm_limit": 20, "concurrency": 20 },
    "group-key": { "name": "group-key", "env": "GROUP_API_KEY" },
    "arkcp-key": { "name": "arkcp-key", "env": "ARKCP_API_KEY" },
    "arkap-key": { "name": "arkap-key", "env": "ARKAP_API_KEY" },
    "deepseek-key": { "name": "deepseek-key", "env": "DEEPSEEK_API_KEY", "rpm_limit": 60, "concurrency": 50 }
  },

  "models": {
    "ustc-deepseek-v4-flash": {
      "name": "<ustc-real-id>",
      "reasoning": true,
      "thinking_level_map": { "high": "high" },
      "context_window": 1000000,
      "max_tokens": 65536
    },
    "group-deepseek-v4-flash": {
      "name": "<group-real-id>",
      "reasoning": true,
      "thinking_level_map": { "high": "high" },
      "context_window": 1000000,
      "max_tokens": 65536
    },
    "arkcp-deepseek-v4-flash": {
      "name": "<arkcp-real-id>",
      "reasoning": true,
      "thinking_level_map": { "high": "high" },
      "context_window": 262144,
      "max_tokens": 131072
    },
    "arkap-deepseek-v4-flash": {
      "name": "<arkap-real-id>",
      "context_window": 262144,
      "max_tokens": 131072
    },
    "deepseek-deepseek-v4-flash": {
      "name": "deepseek-v4-flash",
      "context_window": 65536,
      "max_tokens": 8192
    }
  },

  "upstreams": {
    "ustc-deepseek-v4-flash": { "provider": "ustc", "key": "ustc-key", "model": "ustc-deepseek-v4-flash" },
    "group-deepseek-v4-flash": { "provider": "group", "key": "group-key", "model": "group-deepseek-v4-flash" },
    "arkcp-deepseek-v4-flash": { "provider": "arkcp", "key": "arkcp-key", "model": "arkcp-deepseek-v4-flash" },
    "arkap-deepseek-v4-flash": { "provider": "arkap", "key": "arkap-key", "model": "arkap-deepseek-v4-flash" },
    "deepseek-deepseek-v4-flash": { "provider": "deepseek", "key": "deepseek-key", "model": "deepseek-deepseek-v4-flash" }
  },

  "groups": {
    "example-model": [
      "ustc-deepseek-v4-flash",
      "group-deepseek-v4-flash",
      "arkcp-deepseek-v4-flash",
      "arkap-deepseek-v4-flash",
      "deepseek-deepseek-v4-flash"
    ]
  },

  "locks": {
    "quota": [
      ["ustc-deepseek-v4-flash", "group-deepseek-v4-flash"],
      ["arkcp-deepseek-v4-flash", "arkap-deepseek-v4-flash"]
    ],
    "rate": [
      ["ustc(*)/*"],
      ["group(*)/*"]
    ]
  }
}
```

## 3.2 落地约定

1. **类间顺序先到先得**：`error` 数组按序判定, 命中即止, 建议顺序 `quota → concurrency → rate →
   其它类名`。额度类不可重试, 必须排在限流类前面。
2. **混用码不进 `codes`**：上例里 429 一类的混用码只写在 `keywords` 里, `codes` 只留该类专属码
   (400 / 402 / 403 / 422)。旧配置「配了关键词时状态码列表只作说明」的写法在 v1 不成立：
   `codes` 与 `keywords` 类内同权, 把 429 写进 `quota.codes` 会让纯限流也锁额度。DeepSeek 是
   例外, 官方口径 429 只表并发超限, 所以它的 `concurrency` 类直接按 `codes: [429]` 判。
3. **空类要删掉**：`codes` 与 `keywords` 都为空的规则加载即报错, 旧写法里的 `"concurrency": []`
   在新格式里直接不写该类；整个 `error` 不写或写 `[]` 才是「全部走通用兜底」。
4. **`rate` 类是可选的**：不写 `rate` 类即让认不出的限流走通用兜底退避。建议先观察日志,
   确认「限流需要比通用退避更强的动作」再启用。
5. **加类不必加锁**：类名只要不叫 `quota` / `rate` / `concurrency` (与锁种同名), 就只做分类与日志,
   动作走兜底 (退避加熔断)。想给过载、服务端错误单独统计时, 加一条 `server_internal` 类即可。
6. **锁组按实际额度池写**：`locks.quota` 的每个组是共享同一个额度池的候选集合, 没进组的候选
   默认按单条 `upstreams` 加锁；`locks.rate` 一般写成 `provider(key)/*`, 即整条 key 一起冷却。
7. **`group` 的 `quota` 关键词是弱证据**：若求稳可只留 `codes: [402]` 或整类删掉, 同时在日志里
   记未分类 4xx/5xx 的 body 截断, 拿到真实文案再补。
8. 不需要进 `error` 的关键词（不是「限制」语义）：401 `auth_error` / `token_not_found_in_db` /
   `Missing API key`；403 `key_model_access_denied`；400 `model_not_found` /
   `unknown provider for model` / `UnsupportedModel` / `Invalid model name passed in`。

## 3.3 脱敏说明

本文所有 base_url 用占位符或公开厂商域名；真实自建网关地址、账号标识与密钥片段一律不入库,
以 `config.local.json` 为准（`.gitignore` 已排除）。配置里的凭据只写环境变量名 (`api_keys[].env`),
认证头用 `providers[].headers` 的 `Bearer ${key}` 模板, 真 key 只留在环境变量里。
