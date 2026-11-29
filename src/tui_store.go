// tui_store.go: 配置文件里的显示名与候选标签读取。
//
// v1 配置里模型、候选与显示名都由五张实体表算出来, 不再有 llm-models.json 那套 store:
// 这里只留「按路径找仓库根」「配置里的逻辑名清单」「候选标签表」三类读取。

package main

import (
	"os"
	"path/filepath"
	"sort"
)

// repoRootFor 找仓库根: 部署脚本与生成器都在那里。二进制在仓库根时用二进制的目录;
// 测试里退到配置目录与当前目录, 谁有 scripts/gen_tollgate_config.py 用谁。
func repoRootFor(cfgPath string) string {
	var dirs []string
	if exe, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Dir(exe))
	}
	dirs = append(dirs, filepath.Dir(cfgPath))
	if wd, err := os.Getwd(); err == nil {
		dirs = append(dirs, wd)
	}
	for _, d := range dirs {
		if fileExists(filepath.Join(d, "scripts", "gen_tollgate_config.py")) {
			return d
		}
	}
	if len(dirs) > 0 {
		return dirs[0]
	}
	return "."
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

// logicalNames 返回配置里全部逻辑名 (含组名), 按字典序; 配置读不到时返回 nil
// (调用方拿不到名单就不上色)。口径与 sticky 页的候选表一致: 组展开后组名也算逻辑名。
func logicalNames(cfgPath string) []string {
	c, err := loadConfigOpt(cfgPath, true)
	if err != nil {
		return nil
	}
	aliases := c.expandedAliases()
	out := make([]string, 0, len(aliases))
	for name := range aliases {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// cachedLogicalNames 缓存逻辑名名单: 只有配置文件时间变了才重读, 读不到就缓存空表,
// 免得每帧都解析配置。与 cachedUpLabels 同一套失效规则。
func (m *tuiModel) cachedLogicalNames() []string {
	cm, err := os.Stat(m.cfgPath)
	if err != nil {
		return nil
	}
	key := cm.ModTime()
	if m.logicalNames == nil || key != m.logicalNamesMod {
		names := logicalNames(m.cfgPath)
		if names == nil {
			names = []string{}
		}
		m.logicalNames, m.logicalNamesMod = names, key
	}
	return m.logicalNames
}

// upLabelOf 查一个候选 (U) 的三段标签 (TUI 侧: 表 2 / 第 3 页 / 事件文案)。
func (m *tuiModel) upLabelOf(u string) (upLabel, bool) {
	if u == "" {
		return upLabel{}, false
	}
	lb, ok := m.cachedUpLabels()[u]
	return lb, ok
}

// cachedUpLabels 缓存候选标签表: 只有配置文件时间变了才重读, 读不到就缓存空表,
// 与 cachedLogicalNames 同一套失效规则。
func (m *tuiModel) cachedUpLabels() map[string]upLabel {
	cm, err := os.Stat(m.cfgPath)
	if err != nil {
		return nil
	}
	key := cm.ModTime()
	if m.upLabels == nil || key != m.upLabelsMod {
		labels := map[string]upLabel{}
		if c, err := loadConfigOpt(m.cfgPath, true); err == nil {
			labels = labelIndexOf(c)
		}
		m.upLabels, m.upLabelsMod = labels, key
	}
	return m.upLabels
}

// moveLabels 取候选在事件文案里的三段标签 (事件回放用): 配置里查不到时退回 U 键与
// 真实模型名。
func (m *tuiModel) moveLabels(up, mod string) moveLabels {
	lb, ok := m.upLabelOf(up)
	return labelsFrom(lb, ok, up, mod)
}
