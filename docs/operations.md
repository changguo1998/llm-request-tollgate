# llm-request-tollgate 部署与运维

部署、日常操作、升级、备份与排障的操作手册. 接口语义见 [api.md](api.md), 设计见
[design.md](design.md), 配置结构见 [design-config-v1.md](design-config-v1.md).

## 1. 快速上手

```bash
make build   # 源码在 src/, 二进制产出到根目录 (等价 cd src && go build -o ../llm-request-tollgate .)
# 从模板复制并填好配置 (密钥走环境变量, 见 §3):
cp config.example.json config.local.json
./llm-request-tollgate -config config.local.json
```

前置: 无第三方依赖 (标准库 Go); 需要 Go 工具链构建.

## 2. 常驻部署 (systemd 用户服务)

### 2.1 安装

前置条件: 仓库根目录已有 `llm-request-tollgate` 二进制与填好的 `config.local.json`
(install 脚本会检查, 缺任一都拒绝装); 还要有 `deploy/tollgate.service` 模板 —— 公开
仓库只跟踪示例版, 需先 `cp deploy/tollgate.service.example deploy/tollgate.service`.

```bash
./deploy/tollgate.sh install      # 等价于 bash deploy/install_service.sh
```

install 脚本做四件事: 把 `deploy/tollgate.service` 模板里的 `__ROOT__` 替换为仓库绝对
路径, 写入 `~/.config/systemd/user/tollgate.service`; `daemon-reload`; `enable --now`
(开机自启 + 立即启动); 打印状态.

### 2.2 服务特性

- 用户服务, `WantedBy=default.target`, 开机自启.
- `Restart=on-failure`, `RestartSec=3`: 崩了自动拉起.
- `TimeoutStopSec=10`: 停止上限 10s.
- 工作目录固定为仓库根 (日志等相对路径相对它解析).

### 2.3 卸载

```bash
./deploy/tollgate.sh uninstall    # 停用 + 删 unit + daemon-reload
```

不删除二进制与数据 (var/ 等), 只摘掉服务.

## 3. 密钥管理

原则: 真 key 只存在于进程环境变量, 不落任何盘. 配置里只写变量名:
`api_keys[<供应商>-key].env` 是环境变量名, 代理启动与热加载时各读一次. 认证头写
`providers[<供应商>].headers`, 值是模板 (`${key}` 在选定 key 之后替换成真值), 常见写法
`"Authorization": "Bearer ${key}"`; 一个 provider 可以写多个头, 不写带 `${key}` 的头
就不注入凭据.

### 3.1 systemd 服务怎么拿到密钥

本机 dotfiles 维护的 unit (`deploy/tollgate.service`, 不进公开仓库; 公开示例见
`deploy/tollgate.service.example`) 的 `ExecStart` 包了一层 shell, 顺序:

1. `source ~/fff/config/shellrc.sh` 拿 FFF_HOME / PATH 等;
2. `source` fff 的 `aliases.d/25-env.sh` 与 `aliases.d/10-ai.sh`, 拿到 `fffenv` 与
   `aikey` 两个函数 (不 source ~/.bashrc: 非交互 shell 里它提前 return, 不会定义
   aikey);
3. `aikey all` 遍历 `~/.fff/keys/*.ai` 逐个 fffenv, 把密钥加载进本进程环境;
4. `exec` 真正的代理进程.

所以重启后不需要任何手工导入. 加载结果 (`Loaded xxx.ai` 之类) 进 journal:
`./deploy/tollgate.sh logs`.

### 3.2 交互 / 手动运行时

```bash
export USTC_API_KEY=...     # 名字与 ~/.fff/keys/*.ai 一致
export GROUP_API_KEY=...
./llm-request-tollgate -config config.local.json
```

systemd 场景如不想走 fff 加载, 也可以手动导入后重启:

```bash
systemctl --user import-environment USTC_API_KEY GROUP_API_KEY ARKCP_API_KEY ARKAP_API_KEY DEEPSEEK_API_KEY
# 或 systemctl --user set-environment USTC_API_KEY=...
./deploy/tollgate.sh restart
```

### 3.3 排查

```bash
./deploy/tollgate.sh logs     # 看 Loaded xxx.ai
ps -o cmd= -p "$(systemctl --user show -p MainPID --value tollgate.service)"
```

`-check` 会校验 `api_keys[].env` 对应的环境变量是否存在 (缺了报错), 可用来尽早发现加载问题.

## 4. 日常操作

`deploy/tollgate.sh <cmd>` 包装 systemctl 用户服务; 没连上 user bus (定时任务 / 沙箱)
时 `status` 自动退回进程视角 (`pgrep`), 避免误报故障.

| 命令 | 作用 |
|---|---|
| `status` | 运行状态 (systemctl, 拿不到 bus 时退进程检查: pid / 二进制构建时间) |
| `logs` | `journalctl -f` 跟看服务日志 (Ctrl-C 退出) |
| `restart` | 重启 (改代码重建后用它) |
| `stop` / `start` | 停止 / 启动 |
| `hup` | `SIGHUP`, 热加载配置 (五张实体表 / `groups` / `locks` / 顶层参数), 不用重启 |
| `uninstall` | 停止并删除服务 |

### 4.1 热加载 (SIGHUP)

`config.local.json` 改五张实体表 (`providers` / `api_keys` / `models` / `upstreams`) /
`groups` / `locks` / 顶层扁平参数后 `./deploy/tollgate.sh hup` 即可, 不用重启. 热加载时
调度状态按身份保留: 队列里排着的请求、探到的并发上限 (按 `(provider, key)`)、退避与锁
(按 `upstreams` 键) 都不清. 候选链 (`groups` 加自动补组) 与锁组展开在热加载时一并重算;
引用不存在的 `upstreams` 键、锁组展开后零匹配、自动补组与显式组撞名都会在热加载时报错
拒绝应用, 服务继续用旧配置.

注意: `connect_sec` / `response_header_sec` / `stream_idle_sec` 三项超时同样随 `SIGHUP` 热加载:
connect 与 stream_idle 取每次建连 / 读写时的当前值, response_header 从下一笔请求起生效;
已建立的连接保留各自的 stream_idle. `probe_enabled` (锁恢复探测开关) 也随 SIGHUP 生效.
只有 `listen` / `log_path` 要重启.

锁恢复探测: 额度 / 频率 / 熔断 / 低性能锁到期后, 代理先发一笔内置最小请求 (`max_tokens=1`)
验可达性, 探测通过才解锁, 失败则留在恢复态等下一轮再探; 探测沿用触发锁的那笔
请求的接口 (走 `chat/completions` 或 `/responses` 各自的最小请求体), 只回聊天接口的上游
不再会被 404 误判。触发源只有一个: 后台轮询每 2 秒比较锁的到期时间与探测状态, 锁时间已到
且没有探测在飞就发一笔; 命中恢复态的真实请求只按锁定进下一个候选, 不参与触发. 探测不计入
吞吐 / 性能样本, 也不写请求日志.
探测自身有整体时限: 复用 `response_header_sec` (建连 + 等响应头 + 读响应体全程), 超时按
失败结算; 读响应体失败 (超时 / 截断 / 连接断) 同按失败处理 —— 「200 头 + 半截体」不算可达.
探测链路里的任何 panic 也走同一个结算出口 (defer 单一出口, 复位探测标记). 失败后锁仍按
恢复态挡路 (界面继续 `00:00`), 再探时刻记为
`now + 该锁种重锁时长` (breaker / quota / lowperf 300s, rate 60s), 轮询到点再探;
失败不再落成倒计时锁. 事件里的失败原因词分 `request` / `transport` / `timeout` / `body` /
`http N` / `ttfb` / `panic`, 事件尾巴的 `wait(锁种 05:00)` 是下一次再探的间隔.
需要立刻清掉恢复态的锁时, 用 `deploy/tollgate.sh unlock` (POST /unlock) 或重启.
低性能锁的恢复额外收敛: 配置了 `lowperf_ttfb_max_sec` 时, 探测响应头的首字节时延超过
该阈值视为探测失败继续锁; 且低性能锁每次解锁后一个观察窗口内再次触发时, 锁持时长翻倍
(基础 ×2/×4/×8 封顶), 免得「放行一笔又锁上」的周期抖动.

额度 / 频率 / 熔断三类锁的时长另有来源: 上游错误响应 (响应体 / 响应头) 若带恢复 / 重置
时间 (如 ustc 的 `Limit resets at`、方舟的 `It will reset at`, 或 `Reset_at` /
`x-ratelimit-reset` / `Retry-After` 头), 对应锁按重置时刻设倒计时 (封顶 7 天); 通用兜底
类 (如 503 并发限制) 的熔断锁同样优先按解析出的恢复时间 (如 `Retry-After`) 设时长. 都
解析不到才用固定 `quota_lock_sec` / `rate_lock_sec` / `breaker_lock_sec`. 锁剩余看
`var/gate-state-2.json` 的 `locks` 数组 (每条带锁种 `kind`、成员 `upstream`、触发成员
`trigger` 与到期时刻 `until_unix_ms`; 组锁展开后成员各一条, 另带组的原始写法
`patterns`), 结构见 §7.2.

## 5. 升级 / 回滚

### 5.1 升级

```bash
git pull                    # 或手动更新到目标版本
make build                  # 源码在 src/, 二进制产出到根目录
# 1.0.0 之前的配置是旧格式 (upstreams 列表 + priority / alias / billing), v1 运行时不读,
# 先一次性迁移 (不迁移直接启动会报错退出):
./llm-request-tollgate -migrate-config config.local.json -out config.v1.json -migrate-log var
./llm-request-tollgate -check -config config.v1.json
./deploy/tollgate.sh restart   # 二进制被替换不会自动重启, 需手动 restart
```

迁移工具打印五张表各多少条与被丢弃项, 产物先过同一套校验再落盘 (不通过就不写文件); 旧的
`priority` / `alias` / `billing` 换算成 `groups` 的链序与 `locks.quota` 的组, 旧 `key_env`
换算成 `api_keys[].env`. 报告核对无误后用 `config.v1.json` 替掉配置 (或改软链), 再把
`requests*.jsonl.v1` 替换原日志.

重启后并发上限从 `var/gate-state-2.json` 的 `caps` 恢复 (没有落盘值用
`api_keys[].concurrency` 声明值, 都没写用 1), 定时锁与低性能历史样本也从它恢复.

### 5.2 回滚

```bash
# 方法一: git 回旧版本重建
git checkout <旧版本> && make build && ./deploy/tollgate.sh restart
# 方法二: 升级前先备份旧二进制
cp llm-request-tollgate llm-request-tollgate.bak
# 出问题时:
mv llm-request-tollgate.bak llm-request-tollgate && ./deploy/tollgate.sh restart
```

配置不向后兼容: 回滚到 1.0.0 之前的二进制要同时换回旧格式配置. 状态文件两版不同名也不同
结构 (旧 `gate-state.json`, v1 `gate-state-2.json`), 旧版本读不到自己的状态文件就从锁与
并发上限重新开始, 不需要清理.

## 6. 配置生成

### 6.1 由模型列表生成配置

生成器 `scripts/gen_tollgate_config.example.py` 读模型列表 (格式见同目录
`scripts/llm-models.example.json`: provider -> baseUrl / apiKey 占位符 / models), 输出 v1 的
五张实体表 `providers` / `api_keys` / `models` / `upstreams` / `groups`. 代理自己在 fff
store 里的目录条目另由 `scripts/upsert_tollgate_provider.example.py` 维护 (store 更新后跑
一次, 让 agent 从 store 指向本代理). 要点:

- 表键与引用: 每个 provider 一条 `providers` 记录; 每个 provider 一把 key, 表键
  `<供应商>-key`, `env` 取 store 里 `apiKey` 占位符去掉 `$` 后的名字; 每个模型一条
  `models` 记录 (表键 `<供应商>-<模型 id>`, `name` 是上游真实模型名); 每个 (供应商, 模型)
  一条 `upstreams` 记录, 三个字段分别引用前三张表的键.
- 认证头写成 `providers[].headers` 的模板 `"Authorization": "Bearer ${key}"`; 生成器不写
  真 key, 也不写旧的 `key_env` / `auth_header` / `priority` / `alias` / `billing` 字段
  (旧权重的换算交给 `-migrate-config`, 见 §5.1).
- 候选顺序与逻辑名: 给了 `--cfg` 就从已有配置继承 —— v1 配置直接沿用它的 `groups` 链序,
  `locks` 原样保留; 旧格式配置按模型 `priority` 降序 -> provider `priority` 降序 ->
  配置顺序排链, 并把同名 `billing` 合成 `locks.quota` 的成员组 (同时写
  `quota_lock_group`). 不给 `--cfg` 时逻辑名取模型 id, 顺序取模型列表里的顺序.
- `locks` 由手写维护: 生成器只写 `locks.quota` 与 `quota_lock_group` 这一组 (旧格式输入
  时由同名 `billing` 合成成员), 其余锁种 (rate / concurrency / breaker / backoff /
  lowperf) 的组要自己写进配置; 组里可以写具体 `upstreams` 键, 也可以写
  `provider(key)/model` 模式, 展开后的成员清单不写回配置.
- 模型参数 (store 的 `reasoning` / `thinkingLevelMap` / `contextWindow` / `maxTokens`)
  搬进 `models` 表的 snake_case 字段; 代理的 `GET /v1/models` 按逻辑名聚合下发 (推理等级
  按并集合并, 同名优先、没有同名取最低 effort; 两个上限取最小).
- 旧格式配置里负 `priority` 的模型 (或整家 provider 为负 = 停用) 不进 `groups`; 生成器只
  认模型列表里的 provider, 不在列表里的手加上游重生成时会丢, 要放回列表或在生成后手工
  补回.
- 模型列表里没有 `apiKey` 的 provider 跳过并告警 (v1 校验要求 `env` 非空).
- `--list` 换模型列表, `--cfg` 继承链序, `--out` 写文件, `--dry-run` 只打印.

```bash
# 公开仓库示例 (不依赖 fff, 读 scripts/llm-models.example.json):
python3 scripts/gen_tollgate_config.example.py --dry-run
# 从已有配置继承逻辑名与候选顺序, 写到新文件:
python3 scripts/gen_tollgate_config.example.py --cfg config.local.json --out config.v1.json
# store 更新后同步代理自身目录条目:
python3 scripts/upsert_tollgate_provider.example.py
```

### 6.2 用 TUI settings 页看调度参数、调度单元与逻辑分组

状态台第 3 个页签 (settings) 是三列并排: 第 1 列是顶层调度参数 (扁平键, 与
`config.local.json` 同名) 加调度单元面板, 第 2 / 3 列是逻辑分组树 (组名一行, 组内候选
各占一行缩进, 两栏连续铺排); `g` / `m` 切到调度参数 / 逻辑分组, `j` / `k` 走成员行,
`+/-` 调组内顺序或参数值, `/` 过滤分组树 (`c` 清过滤), `s` 保存, `h` 热加载, `q` 退出.

- 调度单元面板只读: 每个 `(provider, key)` 一行, 写调度单元标签 (该供应商只有一把
  api_key 时只写供应商名; 标签与各页同一套颜色, 供应商段与 api_key 段各取各的专属色)
  加 `api_keys[].rpm_limit` 与 `concurrency` 两个声明值 —— rpm 在前、并发在后, 名称左对齐、
  数值右对齐, 不写列标题, 没声明的写 `-`. 这两个值只决定运行时的出队节拍与并发上限起点,
  改配置源文件即可.
- 分组树按 v1 配置的 `groups` 建: 组名 (逻辑名专属色) 一行, 组内成员各占一行, 写
  `供应商(api_key)/模型`; 该供应商只有一把 api_key 时省略 `(api_key)`. 成员行就是候选链
  顺序, 用 `+/-` 上下移成员, 按 `s` 写回配置的 `groups` 再热加载; 自动补出的组只有一个
  成员, 不动.
- 顶层调度参数同样列在这里, `+/-` 与 `=` 在内存里改数值, 按 `s` 写回配置的扁平键并热加载.
- 页面底部是信息区, 行数随内容动态占 (没有信息时一行都不占): 常驻告警 (配置读不到,
  红字, 不消失, 逐条一行) → 瞬时结果 (操作结果与参数改动回显, 从出现起 10 秒后消失,
  失败红字、说明用前景色) → 临时输入 (`/` 过滤).
- 全局参数区最后一区是**主题** (`深色` / `浅色`): `+/-` 翻转说明文字配色 —— 深色主题用亮黑
  (90), 浅色主题用浅蓝 (94). 它只在内存里, 不写配置, 重启 TUI 回到深色.

```bash
# 同进程起代理 + 状态台 (q 退出):
./llm-request-tollgate -tui
# 只看已常驻的服务 (settings 页按 h = 发 SIGHUP; 不带地址用默认 127.0.0.1:8787):
./llm-request-tollgate -tui-state
# 或显式给地址:
./llm-request-tollgate -tui-state http://127.0.0.1:8787
```

### 6.3 在第 1 页解锁、重置并发上限与改粘性偏好

锁与粘性都是运行状态, 在第 1 页 (active) 操作: 上方两张表带行光标, `h` / `j` / `k` / `l`
移动 (上游表每个 `(provider, key)` 一行, 在供应商名与各上游粒度锁种锁列之间走, 中间三列并发 /
排队 / 错误不可选; 模型表一行一格), 光标格反显; 单独按 `Esc` 清掉光标 (两张表全都不
选中), 再按 `j` / `k` 重新选起 (j 第一行, k 最后一行).

- 上游表首列是 `provider-1(key-1)` 显示名 (该供应商只有一把 api_key 时只写供应商名),
  并发列写在飞数与已探测出的上限 (`N[(+1)]/cap`, 如 `2/3`、`10(+1)/10`; `N` 是当前并发
  的在飞数, 有一笔试探不占槽位时标黄 `(+1)`, `/cap` 是运行时探到的上限, 不写声明值);
  锁列只铺上游粒度锁种
  (quota / rate / concurrency / backoff 里此刻有锁的那几种各占一列, 列标题写锁种),
  格内是剩余时间 (颜色按锁种: quota 亮红 / rate 亮品红 / concurrency 蓝 / backoff 亮黄), 组锁在被罩住的每一行都显示. 熔断与低性能锁按候选
  (`upstreams` 键) 记账, 只画在模型表的锁列 (颜色同口径: breaker 红 / lowperf 黄), 不在上游表铺列.
  锁已到期但恢复探测还没结束 («恢复中», 仍按锁定挡路) 时, 该格一直显示 `00:00`
  (同锁种颜色), 探测通过才消失; 探测失败留在恢复态, 界面继续 `00:00`, 到再探时刻由轮询
  再发一笔. 模型表的锁列同口径.
- 模型表第一行是逻辑名标题 (带粘性偏好剩余倒计时 mm:ss), 下面每行是
  `provider-1(key-1)/model-name-1`, 只列最近用过的逻辑名; 组内行序即 `groups` 里的候选链
  顺序, 带 `*` 的行是该逻辑名当前的粘性偏好.
- `u` 解锁光标处的锁: 光标在供应商名 = 该调度单元下每个候选的全部锁; 在某锁种列 = 该
  锁种 (按行内候选逐个发 `upstream` 加 `kind`); 在模型行 = 该候选的锁 (`upstream` 加
  `model`).
- `R` 重置光标所在上游行的并发上限: 回到 `api_keys[].concurrency` 声明值 (没写用 1) 并
  落盘, 走 `POST /cap/reset?provider=&key=`; 只在光标位于上游表行时提示这个键, 其它位置
  按键无动作、提示行也不显示.
- `Enter` 把光标行置为该逻辑名的一次性偏好 (立即生效, 自动迁移规则照旧), `c` 清除该
  逻辑名 (含 `groups` 的组名) 的偏好 (回落配置首候选).

写入统一走 `POST /unlock` / `POST /cap/reset` / `POST /sticky` (同进程发给自己,
`-tui-state` 发给被观测服务), 不写文件, 重启即回配置首候选; 结果与失败原因写在键位提示
上方一行, 连续 10 秒无按键后反馈自动清掉、行光标自动隐藏 (等效按一次 Esc).

## 7. 日志 / 状态文件 / 离线分析

### 7.1 请求日志

- 当前日志: `log_path` (缺省 `var/requests.jsonl`), JSONL 追加写, 每行一笔 (字段见
  [api.md](api.md) §7).
- 轮转: 跨本地日期 (或隔天启动) 把上一段归档为 `<base>-YYYY-MM-DD.jsonl`; 同名不覆盖,
  依次加 `-1` / `-2`; 归档**不自动删除不压缩**, 留存交给外部 (logrotate 或脚本).
- `-summary` 与 `-usage` 都跨归档读; 传目录则扫目录下所有日志.

### 7.2 状态文件 (日志同目录, 均 gitignored)

| 文件 | 内容 | 生命周期 |
|---|---|---|
| `requests.jsonl` 与归档 | 每笔请求明细 | 永久保留, 外部清理 |
| `gate-state-2.json` | `version` / `locks` / `caps` / `perf` 四块: 六种锁的到期时间与原因 (`locks`), 各调度单元的并发上限 (`caps`, 键 `provider/key`), 低性能锁的历史性能值 (`perf`, 各笔 r* 累加平均) | 加解锁与上限变化即写盘, 历史样本最多每 10s 合并写一次; 重启恢复 |
| `tui-pulse.json` | 每秒观测快照 (同进程 `-tui` 时) | 仅 `-tui` 时 |

旧 `gate-state.json` 不读也不迁移: 里面的锁与上限不会带到 v1, 留着不影响运行, 可以直接删.

`/state` 的 HTTP 面是只读输出, 见 [api.md](api.md) §6.

### 7.3 离线子命令

```bash
./llm-request-tollgate -config config.local.json -check      # 校验配置 (缺 api_keys[].env 的环境变量会报错)
./llm-request-tollgate -summary var/requests.jsonl           # 按 逻辑名×来源 汇总 (请求/429/token)
./llm-request-tollgate -summary var/                         # 传目录则跨天归档一起汇总
./llm-request-tollgate -usage var/ -windows 3h,12h,24h       # 上游+模型 × 窗口 token 分解
```

## 8. 自检与自测

### 8.1 自检 (二进制 / 配置 / 端口)

```bash
./test/healthcheck.example.sh    # 公开示例版: 缺省 config.local.json; 可传路径
```

三项: 二进制存在 -> `-check` 配置可解析 -> `/v1/models` 返回 200. 退出码 0 = 全通过.
密钥 (`api_keys[].env` 对应的环境变量) 要自己 export; 本机 dotfiles 维护的
`healthcheck.sh` 比示例版多一步 "缺密钥时按服务那套 fff 加载自动重试".

### 8.2 全量自测 (假上游, 不影响真上游)

```bash
./test/run_selftest.sh all       # 17 组用例, 每用例独立起假上游 + 代理
./test/run_selftest.sh <case>    # 跑单组: alias|keyenv|fallback|fallback-gate|breaker|quota|rotate|stream|usage|usage-report|ratelimit|logging|overhead|responses|hup|reqid
```

产物在 `test/tmp/` (gitignored). 用例覆盖: 白名单 404 / 认证替换 / fallback 与闸门 /
熔断与额度锁 / 隔天轮转 / 流式透传与断流 / usage 提取与兜底 / 节拍与并发挡下 / 日志字
段 / 开销 / /v1/responses / SIGHUP 热加载 / 请求编号跨重启唯一 (reqid).

## 9. 排障

| 症状 | 排查方向 |
|---|---|
| 服务起不来 / 崩了重启 | `./deploy/tollgate.sh status`; systemctl 失败原因看 `journalctl --user -u tollgate.service -e` |
| 提示缺二进制 / 缺配置 | install 会检查; 先 `make build` 与备好 `config.local.json` |
| 密钥没加载 (401) | `./deploy/tollgate.sh logs` 看 `Loaded xxx.ai`; `-check` 验证 `api_keys[].env` |
| 一片 429 | 先分 `gate` 字段 (见 [api.md](api.md) §5.2): `locked` 是候选全在锁里, 看 `var/gate-state-2.json` 的 `locks` (锁种 / 成员 / 到几点 / 原因; 额度与频率锁的到期时间可能来自上游响应里的重置时间), 或第 1 页的锁列 (额度 / 频率 / 并发 / 退避 在上游表, 熔断 / 低性能 在模型表); `sem_timeout` / `queue_timeout` 是并发 / 排队不够, 调 `api_keys[].concurrency` / `rpm_limit` 与顶层 `sem_wait_sec` / `queue_wait_sec` |
| 某模型持续 429 / 慢 | 锁默认落在单条候选 (`upstreams` 键), 只有 `locks` 里配了组才连带整组; 换别的候选或等锁到期, 看第 1 页上游表 (额度 / 频率 / 并发 / 退避) 与模型表 (熔断 / 低性能) 的锁列以及 `/state` 的 `cands[].groups` / `cands[].models` |
| 锁不放开 / 上限要回收 | `curl -s -X POST '127.0.0.1:8787/unlock?upstream=u111'` 清该候选的锁 (再加 `model=` 只清该模型的候选, 加 `kind=quota` 只清某个锁种); `curl -s -X POST '127.0.0.1:8787/cap/reset?provider=p1&key=k1'` 把该调度单元的并发上限重置回声明值 |
| hup 后不生效 | 确认改的是五张实体表 / `groups` / `locks` / 顶层扁平参数; 只有 `listen` / `log_path` 要重启 |
| 上游报错种类怪 | `unclassified upstream error` 会打进服务日志, 按 docs/providers-api.md 补 `providers[].error` 规则后 hup |
| 日志磁盘增长 | 归档不自动清理, 配 logrotate 或定时删除 |
| 端口被占 | `listen` 改别的端口, 或找占用进程 |

## 10. 数据与缓存目录 (可清理)

| 路径 | 内容 | 处置 |
|---|---|---|
| `var/` | 请求日志 + 状态文件 | 保留 (日志是事实来源); 归档清理按 §7.1 |
| `test/tmp/` | 自测产物 (假上游日志 / 二进制) | 自测每次重建, 可随时删 |
| `tmp/gocache`, `.cache/gocache` | Go 构建缓存 (自测用 GOCACHE) | 可删, 会重建 |
| `.ruff_cache/` | ruff 缓存 (生成脚本 lint 用) | 可删, 会重建 |
| `scripts/__pycache__/` | Python 字节码缓存 | 可删, 会重建 |
| `config.local.json` | 本机配置软链 -> `~/fff/config/tollgate.json` | **不可删**; 别提交进 git |
| `deploy/tollgate.service` / `scripts/gen_tollgate_config.py` / `scripts/upsert_tollgate_provider.py` / `test/healthcheck.sh` | 本机 fff 版脚本, 公开仓库只跟踪对应 `.example` | 别提交进 git (已 ignore); 删了可从 dotfiles 恢复 |
