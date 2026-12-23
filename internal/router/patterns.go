package router

// Portions of this file adapt Magpie v0.1.7162 (Copyright yetone, MIT License):
// internal/provider/groupmatch.go. See THIRD_PARTY_NOTICES.

import (
	"fmt"
	"regexp"
	"strings"
)

// CatalogModel is one model served by CPA, with the providers that serve
// the alias and optional verified reasoning levels for capability fitting.
type CatalogModel struct {
	Provider string   `json:"provider"`
	Model    string   `json:"model"`
	Levels   []string `json:"levels,omitempty"`
}

// CatalogSnapshot is a read-only catalog read. Available=false means the
// catalog could not be read (distinct from an available but empty catalog).
type CatalogSnapshot struct {
	Available bool           `json:"available"`
	Models    []CatalogModel `json:"models,omitempty"`
}

type patternHit struct {
	Pattern string
	Models  []string
}

// validatePattern validates one match pattern and returns its compiled RE2
// expression. Glob patterns contain *, are case-insensitive and * crosses
// /. re: patterns are RE2 full-string matches (case-insensitive unless the
// pattern clears (?i)).
func validatePattern(p string) (*regexp.Regexp, string, string) {
	p = strings.TrimSpace(p)
	if strings.HasPrefix(p, "free:") {
		return nil, "unsupported_pattern", fmt.Sprintf("本轮不支持模式 %q（没有已验证的免费标志）", p)
	}
	if strings.HasPrefix(p, "re:") {
		body := strings.TrimPrefix(p, "re:")
		if strings.TrimSpace(body) == "" {
			return nil, "invalid_pattern", fmt.Sprintf("模式 %q 缺少正则表达式", p)
		}
		re, err := regexp.Compile("(?i)^(?:" + body + ")$")
		if err != nil {
			return nil, "invalid_pattern", fmt.Sprintf("模式 %q 不是有效的 RE2 正则: %v", p, err)
		}
		return re, "", ""
	}
	if strings.Contains(p, "*") {
		parts := strings.Split(p, "*")
		for i := range parts {
			parts[i] = regexp.QuoteMeta(parts[i])
		}
		re, err := regexp.Compile("(?i)^" + strings.Join(parts, ".*") + "$")
		if err != nil {
			return nil, "invalid_pattern", fmt.Sprintf("模式 %q 无法编译: %v", p, err)
		}
		return re, "", ""
	}
	return nil, "invalid_pattern", fmt.Sprintf("模式 %q 无效（需要包含 * 或使用 re: 前缀）", p)
}

// expandDynamic expands a group's match patterns against the catalog.
// Static members come first in planning; this returns only dynamic members
// in catalog order, matched per exact provider/model id. No static model is
// re-added (static same ref wins), duplicates appear once.
func expandDynamic(g *Group, catalog CatalogSnapshot) (dyn []Member, hits []patternHit, warnCode, warnMsg string) {
	if len(g.Match) == 0 {
		return nil, nil, "", ""
	}
	type patInfo struct {
		pat    string
		re     *regexp.Regexp
		models []string
		seen   map[string]bool
	}
	infos := make([]*patInfo, 0, len(g.Match))
	for _, p := range g.Match {
		re, _, _ := validatePattern(p)
		if re == nil {
			continue
		}
		infos = append(infos, &patInfo{pat: p, re: re, seen: map[string]bool{}})
	}
	makeHits := func() []patternHit {
		out := make([]patternHit, 0, len(infos))
		for _, in := range infos {
			out = append(out, patternHit{Pattern: in.pat, Models: append([]string{}, in.models...)})
		}
		return out
	}
	if !catalog.Available {
		return nil, makeHits(), "catalog_unavailable", "目录不可用，无法展开动态成员"
	}
	staticModels := map[string]bool{}
	for _, m := range g.Members {
		if m.Group == "" {
			staticModels[m.Model] = true
		}
	}
	seenDyn := map[string]bool{}
	for _, cm := range catalog.Models {
		prov, model := strings.TrimSpace(cm.Provider), strings.TrimSpace(cm.Model)
		if prov == "" || model == "" {
			continue
		}
		id := prov + "/" + model
		var matched []*patInfo
		for _, in := range infos {
			if in.re.MatchString(id) {
				matched = append(matched, in)
			}
		}
		if len(matched) == 0 || staticModels[model] {
			continue
		}
		for _, in := range matched {
			if !in.seen[id] {
				in.seen[id] = true
				in.models = append(in.models, id)
			}
		}
		key := prov + "\x00" + model
		if !seenDyn[key] {
			seenDyn[key] = true
			dyn = append(dyn, Member{Model: model, Provider: prov})
		}
	}
	hits = makeHits()
	if len(dyn) == 0 {
		return nil, hits, "catalog_no_match", "当前无匹配"
	}
	return dyn, hits, "", ""
}
