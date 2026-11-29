// errclass.go: 上游报错分类 —— providers[].error 的规则数组 (类名 + 状态码 + 关键词)。

package main

import (
	"encoding/json"
	"strings"
)

// errMatchText 拼出关键词匹配用的文本: error.type + error.code + error.message 转小写;
// body 不是 JSON, 或没有 error 对象 (有的上游回纯文本) 时退回整段 body
// (docs/providers-api.md §1.2 第 2/3 步 —— 不同上游的关键词落在不同字段上)。
func errMatchText(body []byte) string {
	if len(body) > 8*1024 {
		body = body[:8*1024] // 只用于匹配, 截断到 8KB
	}
	var env struct {
		Type  string `json:"type"`
		Error struct {
			Message string          `json:"message"`
			Type    string          `json:"type"`
			Code    json.RawMessage `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err == nil &&
		(env.Error.Message != "" || env.Error.Type != "" || len(env.Error.Code) > 0) {
		// code 有的是字符串 ("QuotaExceeded.X"), 有的是数字; 去掉引号后当文本拼进去。
		code := strings.Trim(string(env.Error.Code), `"`)
		return strings.ToLower(strings.Join(
			[]string{env.Type, env.Error.Type, code, env.Error.Message}, " "))
	}
	return strings.ToLower(string(body))
}

// classify 按该 provider 的规则数组给报错归类: 数组顺序即优先级, 第一个命中的类生效;
// 类内是「或」—— 状态码命中任一, 或匹配文本里出现任一关键词, 都算命中该类的规则。
// 一条规则都没命中返回空串 (通用兜底: 退避加熔断, 并记一笔未分类错误日志)。
func (u *UpstreamCfg) classify(status int, body []byte) string {
	if u == nil || len(u.Error) == 0 {
		return ""
	}
	text := errMatchText(body)
	for _, cls := range u.Error {
		for _, code := range cls.Codes {
			if code == status {
				return cls.Name
			}
		}
		for _, kw := range cls.Keywords {
			if kw != "" && strings.Contains(text, strings.ToLower(kw)) {
				return cls.Name
			}
		}
	}
	return ""
}

// classLockKind 把类名映射成锁种: 类名与锁种同名 (quota / rate / concurrency) 时上那把锁,
// 其它类名只做分类, 动作走兜底 (退避加熔断)。
func classLockKind(class string) string {
	switch class {
	case lockQuota, lockRate, lockConcurrency:
		return class
	}
	return ""
}

// bodySnippet 取 body 前 n 个字符用于日志, 去掉换行与回车免得把日志行撑破。
func bodySnippet(b []byte, n int) string {
	s := strings.TrimSpace(string(b))
	s = strings.NewReplacer("\n", " ", "\r", " ", "\t", " ").Replace(s)
	if len(s) > n {
		s = s[:n] + "..."
	}
	return s
}
