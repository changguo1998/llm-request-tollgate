# AGENTS.md (llm-request-tollgate)

项目级规则: 本文件优先于全局 ~/.dsh/AGENTS.md; 用户当次明确要求优先于本文件。

## 版本号

- 版本号采用语义化版本 (MAJOR.MINOR.PATCH), 定义在 `src/version.go` 的
  `var version` (当前 `1.0.10`), 由 `GET /version` 接口对外返回, 不与 git commit 绑定。
- **任何代码变更 (修复缺陷 / 新功能 / 重构 / 行为调整) 提交前, 必须同步递增版本号**:
  - 修复缺陷: PATCH +1 (0.1.0 -> 0.1.1);
  - 新功能或对外行为变化: MINOR +1 (0.1.x -> 0.2.0);
  - 破坏性变化 (接口 / 配置格式不兼容): MAJOR +1 (0.x.y -> 1.0.0)。
- 只改文档 / 注释 / 纯测试断言 (不改变产物行为) 时可保持版本号不变。
- 常规 `make build` 直接用源码里的版本号; 发布构建可用 `make VERSION=x build`
  经 -ldflags 覆盖注入。

## 配置格式

- 运行时只读 v1 配置: 五张实体表 `providers` / `api_keys` / `models` / `upstreams` /
  `groups` + 扁平顶层参数 + `locks`。规格与校验见 `docs/design-config-v1.md`, 样例见
  `config.example.json`, 加载与校验代码在 `src/config_v1.go`。
- 旧格式 (upstreams 列表 + priority / alias / billing) 启动即报错; 升级用
  `./llm-request-tollgate -migrate-config <旧配置> -out <新配置> [-migrate-log <日志目录>]`
  (`src/migrate.go`), 迁移产物先过同一套校验再落盘。
- 状态文件是 `gate-state-2.json` (旧 `gate-state.json` 不读不迁移); 观测面版本
  `tollgate-state/3`。
- 生成器 `scripts/gen_tollgate_config.example.py` 输出 v1 五张表; 本机实际用的
  `scripts/gen_tollgate_config.py` 与 `scripts/upsert_tollgate_provider.py` 未跟踪
  (gitignore), 两者都与 v1 对齐。
