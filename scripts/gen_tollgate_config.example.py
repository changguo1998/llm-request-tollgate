#!/usr/bin/env python3
"""示例版配置生成器: 从模型列表文件 (fff store) 生成 v1 配置的五张实体表.

这是公开仓库里的示例版, 不依赖 fff dotfiles 生态. 本机实际用的
scripts/gen_tollgate_config.py 与它同源, 但直接读 ~/fff/config/llm-models.json
(含 droplist 黑名单过滤、写回代理自身的 provider 条目等本机约定), 那份脚本在
本机 dotfiles 里维护, 不进公开仓库.

输入形状 (见同目录 llm-models.example.json):
    providers.<name>.baseUrl / apiKey ("$NAME" 占位符)
    providers.<name>.models[].id / contextWindow? / maxTokens? / thinkingLevelMap? / reasoning?

输出形状 (设计 docs/design-config-v1.md §2): providers / api_keys / models /
upstreams / groups 五张表, locks 留空由手写. 规则:
    - 每个 (provider, 模型) 一条 upstreams 记录, 表键与 models 表键同名: 模型名只被一家
      provider 提供时就是模型名 (如 kimi-k3), 跨 provider 共用同一个模型名时写成
      <provider>-<模型名> (如 deepseek-deepseek-flash / ustc-deepseek-flash);
      api_keys 表键固定 <provider>-key.
    - 逻辑名与候选顺序从 --cfg 继承:
        * 旧格式配置: upstreams[].models[].alias / priority / billing (旧称 group /
          billing_group), 候选顺序 = 模型 priority 降序 -> provider priority 降序 ->
          store 顺序; billing 合成 locks.quota 的成员组.
        * v1 格式配置: 直接沿用它的 groups 候选链顺序; locks 原样保留.
      不给 --cfg 时逻辑名 = 模型 id, 候选顺序 = store 顺序.
    - 模型负 priority / provider 负 priority (仅旧格式) 表示停用, 不进候选.
    - key_env = store 里 apiKey 占位符去掉 "$" 后的名字 ($USTC_API_KEY -> USTC_API_KEY);
      没有 apiKey 的 provider 跳过并告警 (v1 校验要求 env 非空).
    - 模型参数 (reasoning / thinkingLevelMap / contextWindow / maxTokens) 原样搬到
      models 表的 snake_case 字段; 代理由 /v1/models 按逻辑名聚合并下发.
    - groups 里成员的候选链按旧成员顺序拼接并去重; 成员被删 / 停用的组打印警告.

用法:
    python3 scripts/gen_tollgate_config.example.py                 # 读示例列表, 打印 JSON
    python3 scripts/gen_tollgate_config.example.py --list X.json   # 用自己的模型列表
    python3 scripts/gen_tollgate_config.example.py --cfg Y.json    # 从已有配置继承逻辑名与顺序
    python3 scripts/gen_tollgate_config.example.py --out out.json  # 写文件而非打印
"""

import argparse
import json
import sys
from pathlib import Path

DEFAULT_LIST = Path(__file__).with_name("llm-models.example.json")

# 旧格式配置里的权重字段名 (v1 没有 priority: 候选顺序由 groups 决定).
PRIORITY_FIELD = "priority"
GROUP_FIELD = "alias"
BILLING_FIELD = "billing"
LEGACY_GROUP_FIELD = "group"
LEGACY_BILLING_FIELD = "billing_group"
GROUPS_FIELD = "groups"

# v1 实体表的键名.
T_PROVIDERS = "providers"
T_KEYS = "api_keys"
T_MODELS = "models"
T_UPSTREAMS = "upstreams"
T_LOCKS = "locks"
QUOTA_GROUP = "quota"

# 认证头模板: key 在发请求时替换 (设计 §4.1).
KEY_PLACEHOLDER = "${key}"
AUTH_HEADER = "Authorization"
AUTH_PREFIX = "Bearer "

# 模型参数 (只对外展示, 不参与路由): store 用 camelCase, 配置用 snake_case.
MODEL_PARAM_FIELDS = {
    "reasoning": "reasoning",
    "thinkingLevelMap": "thinking_level_map",
    "contextWindow": "context_window",
    "maxTokens": "max_tokens",
}

# 推理等级从 off (不开启, 0) 到 max (最高): 补齐时用来找"更高的最低等级".
LEVEL_ORDER = ("off", "minimal", "low", "medium", "high", "xhigh", "max")
LEVEL_RANK = {level: rank for rank, level in enumerate(LEVEL_ORDER)}


def level_rank(level: str) -> int:
    """等级在 0..6 里的位置; 表里没有的等级排最后."""
    return LEVEL_RANK.get(level, len(LEVEL_ORDER))


def filled_level_map(level_map: dict, levels: list[str]) -> dict:
    """把一张等级表补齐到 ``levels``, 返回"等级 -> 发给上游的 effort 名".

    对齐规则与 upsert_tollgate_provider.py 相同: 声明了该等级就用原值; 缺的 (缺键
    或 null) 指向本表更高的最低等级, 没有更高等级时指向本表最高等级; 完全没有表时
    按同名映射, 即等级名本身就是发给上游的名字.
    """
    declared = {
        level: effort
        for level, effort in (level_map or {}).items()
        if isinstance(effort, str) and effort
    }
    if not declared:
        return {level: level for level in levels}
    highest = max(declared, key=level_rank)
    filled = {}
    for level in levels:
        if level in declared:
            filled[level] = declared[level]
            continue
        higher = [name for name in declared if level_rank(name) > level_rank(level)]
        if higher:
            filled[level] = declared[min(higher, key=level_rank)]
        else:
            filled[level] = declared[highest]
    return filled


def filled_level_maps(level_maps: list) -> list[dict]:
    """把作用域内的每张等级表补齐到等级并集, 返回与输入同序的表.

    作用域内所有候选都显式写 null 的等级保持 null, 不补: 谁都不支持它, 补成更高
    等级只会把"不支持"说成"支持".
    """
    maps = [one if isinstance(one, dict) else {} for one in level_maps]
    levels = sorted({level for one in maps for level in one}, key=level_rank)
    if not levels:
        return [dict(one) for one in maps]
    filled = [filled_level_map(one, levels) for one in maps]
    for one in filled:
        for level in levels:
            if all(level in raw and not raw.get(level) for raw in maps):
                one[level] = None
    return filled


def apply_filled_level_maps(models: dict, groups: dict) -> None:
    """按作用域补齐 models 表里每个模型的 thinking_level_map.

    组展开后的候选合起来算一个作用域; 没被任何组引用的候选自成作用域.
    """
    grouped = set()
    scopes = []
    for chain in groups.values():
        grouped.update(chain)
        scopes.append(chain)
    for key in models:
        if key not in grouped:
            scopes.append([key])

    for chain in scopes:
        keys = [key for key in chain if key in models]
        if not keys:
            continue
        filled = filled_level_maps([models[key].get("thinking_level_map") for key in keys])
        for key, one in zip(keys, filled):
            if one:
                models[key]["thinking_level_map"] = one


def model_keys(providers: dict) -> dict[tuple[str, str], str]:
    """U 表键 (upstreams 与 models 两张表同名): 模型名只被一家 provider 提供时就是模型名,
    跨 provider 共用同一个模型名时改成 <provider>-<模型名>, 因此不需要额外告警或去重后缀."""
    counts: dict[str, int] = {}
    usable = [
        (str(up_id), prov)
        for up_id, prov in providers.items()
        if str(prov.get("apiKey", "")).lstrip("$")
    ]
    for _, prov in usable:
        for model in prov.get("models", []):
            model_id = str(model["id"])
            counts[model_id] = counts.get(model_id, 0) + 1
    out: dict[tuple[str, str], str] = {}
    for up_id, prov in usable:
        for model in prov.get("models", []):
            model_id = str(model["id"])
            out[(up_id, model_id)] = (
                model_id if counts[model_id] == 1 else f"{up_id}-{model_id}"
            )
    return out


def v1_key_remap(cfg: dict | None, keys: dict[tuple[str, str], str]) -> dict[str, str]:
    """旧 U 键 -> 新 U 键: 按 (provider, 模型名) 对齐, 表键规则变了也不丢链上的候选."""
    out: dict[str, str] = {}
    if cfg is None or not is_v1(cfg):
        return out
    models = cfg.get(T_MODELS, {})
    for old, (prov, model_link) in v1_upstream_ids(cfg).items():
        name = str((models.get(model_link) or {}).get("name") or "")
        for (p, model_id), new in keys.items():
            if p == prov and model_id == name:
                out[old] = new
                break
    return out


def key_key(upstream_id: str) -> str:
    """:v1 api_keys 表键: <provider>-key."""
    return f"{upstream_id}-key"


def read_json(path: Path | None) -> dict | None:
    if path is None or not path.exists():
        return None
    return json.loads(path.read_text(encoding="utf-8"))


def is_v1(cfg: dict | None) -> bool:
    """v1 配置的 upstreams 是对象 (表), 旧格式是数组 (列表)."""
    return isinstance((cfg or {}).get(T_UPSTREAMS), dict)


def weights(cfg: dict | None) -> dict:
    """从旧格式配置取权重: (upstream, model) -> {prio, prov_prio, group, billing}."""
    out = {}
    if cfg is None or is_v1(cfg):
        return out
    for up in cfg.get(T_UPSTREAMS, []):
        up_id = str(up.get("id", ""))
        prov_prio = int(up.get(PRIORITY_FIELD, 0) or 0)
        for model in up.get("models", []):
            model_id = str(model.get("id", ""))
            group = model.get(GROUP_FIELD)
            if group is None:
                group = model.get(LEGACY_GROUP_FIELD)
            billing = model.get(BILLING_FIELD)
            if billing is None:
                billing = model.get(LEGACY_BILLING_FIELD)
            out[(up_id, model_id)] = {
                "prio": int(model.get(PRIORITY_FIELD, 0) or 0),
                "prov_prio": prov_prio,
                "group": group.strip() if isinstance(group, str) and group.strip() else "",
                "billing": billing.strip()
                if isinstance(billing, str) and billing.strip()
                else "",
            }
        # 只有 provider 权重: 模型条目缺失时用缺省, 这里不必单独记.
    return out


def v1_chains(cfg: dict | None) -> dict[str, list[str]]:
    """从 v1 配置取 groups 候选链 (组名 -> U 键列表), 链里已失效的键由调用方过滤."""
    if cfg is None or not is_v1(cfg):
        return {}
    groups = cfg.get(GROUPS_FIELD, {})
    if not isinstance(groups, dict):
        return {}
    out: dict[str, list[str]] = {}
    for name, chain in groups.items():
        if not isinstance(chain, list):
            continue
        out[str(name)] = [str(u) for u in chain]
    return out


def v1_upstream_ids(cfg: dict | None) -> dict[str, tuple[str, str]]:
    """v1 配置里 U 键 -> (provider, model) 表键."""
    out: dict[str, tuple[str, str]] = {}
    if cfg is None or not is_v1(cfg):
        return out
    for u, entry in cfg.get(T_UPSTREAMS, {}).items():
        if not isinstance(entry, dict):
            continue
        out[str(u)] = (str(entry.get("provider", "")), str(entry.get("model", "")))
    return out


def build(list_path: Path, cfg_path: Path | None) -> tuple[dict, list[str]]:
    data = json.loads(list_path.read_text(encoding="utf-8"))
    providers = data["providers"]
    cfg = read_json(cfg_path)
    w = weights(cfg)
    old_groups = groups_of(cfg) if not is_v1(cfg) else {}
    chains = v1_chains(cfg)
    keys = model_keys(providers)
    remap = v1_key_remap(cfg, keys)

    out: dict = {T_PROVIDERS: {}, T_KEYS: {}, T_MODELS: {}, T_UPSTREAMS: {}, GROUPS_FIELD: {}}
    warnings: list[str] = []
    # 候选条目: (逻辑名, U 键, 模型权重, provider 权重, 出现序, 模型 id)
    rows = []
    billing: dict[str, list[str]] = {}
    for order, (up_id, prov) in enumerate(providers.items()):
        env = str(prov.get("apiKey", "")).lstrip("$")
        if not env:
            warnings.append(f"provider {up_id}: store 里没有 apiKey, 已跳过")
            continue
        out[T_PROVIDERS][up_id] = {
            "name": up_id,
            "base_url": prov["baseUrl"],
            "headers": {AUTH_HEADER: AUTH_PREFIX + KEY_PLACEHOLDER},
        }
        out[T_KEYS][key_key(up_id)] = {"env": env}
        for model in prov.get("models", []):
            model_id = str(model["id"])
            key = keys[(up_id, model_id)]
            item = {"name": model_id}
            for src, dst in MODEL_PARAM_FIELDS.items():
                if src in model:
                    item[dst] = model[src]
            out[T_MODELS][key] = item
            out[T_UPSTREAMS][key] = {
                "provider": up_id,
                "key": key_key(up_id),
                "model": key,
            }
            one = w.get((up_id, model_id), {})
            prio = int(one.get("prio", 0))
            prov_prio = int(one.get("prov_prio", 0))
            if prio < 0 or prov_prio < 0:
                continue  # 负优先级: 停用, 不进候选
            rows.append(
                (one.get("group") or model_id, key, prio, prov_prio, order, model_id)
            )
            if one.get("billing"):
                billing.setdefault(one["billing"], []).append(key)

    if chains:
        # v1 输入: 候选顺序与逻辑名沿用已有 groups (链里失效的键过滤 + 告警).
        # 表键规则变了以后旧键可能对不上, 先按 (provider, 模型名) 换成新键.
        for name, chain in chains.items():
            kept = []
            for u in chain:
                u = remap.get(u, u)
                if u in out[T_UPSTREAMS]:
                    kept.append(u)
                    continue
                warnings.append(f"group {name}: 候选 {u} 已不存在, 已从链里去掉")
            if kept:
                out[GROUPS_FIELD][name] = kept
        in_group = {u for chain in out[GROUPS_FIELD].values() for u in chain}
        for order, (up_id, prov) in enumerate(providers.items()):
            for model in prov.get("models", []):
                key = keys.get((up_id, str(model["id"])))
                if key is None or key in in_group or key not in out[T_UPSTREAMS]:
                    continue
                out[GROUPS_FIELD].setdefault(str(model["id"]), []).append(key)
        if is_v1(cfg) and cfg.get(T_LOCKS):
            # locks 成员里的具体 U 键同样换名; 三段模式引用的是三张表的键, 不受影响.
            out[T_LOCKS] = {
                group: [
                    [remap.get(member, member) for member in one] for one in groups_
                ]
                for group, groups_ in cfg[T_LOCKS].items()
            }
    else:
        # 旧格式输入 (或没有 --cfg): 按权重排候选链, 同名逻辑名归并.
        for row in sorted(rows, key=lambda r: (-r[2], -r[3], r[4])):
            logical, key = row[0], row[1]
            out[GROUPS_FIELD].setdefault(logical, []).append(key)
        # 旧 groups (别名的别名): 按成员顺序展开候选链并去重.
        for name, members in old_groups.items():
            if name in out[GROUPS_FIELD]:
                warnings.append(f"group {name}: 与逻辑名重名, 已跳过")
                continue
            chain, seen = [], set()
            for member in members:
                for u in out[GROUPS_FIELD].get(member, []):
                    if u in seen:
                        continue
                    seen.add(u)
                    chain.append(u)
            if chain:
                out[GROUPS_FIELD][name] = chain
            else:
                warnings.append(f"group {name}: 成员都不在了, 已跳过")
        if billing:
            out[T_LOCKS] = {QUOTA_GROUP: [billing[name] for name in sorted(billing)]}
            out["quota_lock_group"] = QUOTA_GROUP

    # 旧组里成员的候选链可能为空 (全部停用): 打印出来, 代理加载时会报错.
    for name, members in old_groups.items():
        missing = [m for m in members if m not in out[GROUPS_FIELD]]
        if missing:
            warnings.append(f"group {name}: member(s) no longer an alias: {', '.join(missing)}")

    apply_filled_level_maps(out[T_MODELS], out[GROUPS_FIELD])
    return out, warnings


def groups_of(cfg: dict | None) -> dict[str, list[str]]:
    """从旧格式配置取 groups (组名 -> 成员逻辑名列表), 原样保留; 空 / 缺省返回空表."""
    groups = (cfg or {}).get(GROUPS_FIELD, {})
    if not isinstance(groups, dict):
        return {}
    out: dict[str, list[str]] = {}
    for g, members in groups.items():
        if not isinstance(members, list):
            continue
        out[str(g)] = [str(m) for m in members]
    return out


def main() -> None:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument(
        "--list", default=str(DEFAULT_LIST), help="模型列表 JSON (缺省示例文件)"
    )
    ap.add_argument("--cfg", default="", help="已有配置 JSON (旧格式或 v1 格式)")
    ap.add_argument("--out", default="", help="写到文件而非 stdout")
    ap.add_argument(
        "--dry-run", action="store_true", help="只打印, 不写文件 (与不给 --out 同义)"
    )
    args = ap.parse_args()

    out, warnings = build(Path(args.list), Path(args.cfg) if args.cfg else None)
    text = json.dumps(out, indent=2, ensure_ascii=False, sort_keys=True) + "\n"
    for w in warnings:
        print(f"注意: {w}", file=sys.stderr)
    if args.out and not args.dry_run:
        Path(args.out).write_text(text, encoding="utf-8")
        print(f"已写入 {args.out}", file=sys.stderr)
    else:
        print(text)


if __name__ == "__main__":
    main()
