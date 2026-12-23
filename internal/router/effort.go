package router

// Portions of this file adapt Magpie v0.1.7162 (Copyright yetone, MIT License):
// internal/provider/groupeffortmap.go, groupeffortgroup.go. See THIRD_PARTY_NOTICES.

import (
	"fmt"
	"strings"
)

// effortContext carries reasoning overrides down a group path.
type effortContext struct {
	fixed string // outermost explicit groupEfforts fixed value
	rule  string // outermost first matching rule useEffort
	auto  string // outermost effort:auto classifier answer
}

// resolveEffort computes the downstream reasoning level for one leaf
// candidate. Priority: explicit off, outer groupEfforts fixed, outer/rule
// useEffort, outer/auto answer, client level. Leaf effortMaps apply unless
// a groupEfforts fixed value is in force; finally levels fit the provider's
// declared supported levels (nearest, ties upward). Unknown capability
// preserves the original request and reports effort_capability_unknown.
func resolveEffort(g Group, ctx effortContext, facts Facts, model, provider string, catalog CatalogSnapshot) (string, []Issue) {
	if facts.Effort == "off" {
		return "off", nil
	}
	target := ""
	fixed := false
	override := false
	switch {
	case ctx.fixed != "":
		target, fixed, override = ctx.fixed, true, true
	case ctx.rule != "":
		target, override = ctx.rule, true
	case ctx.auto != "":
		target, override = ctx.auto, true
	case isEffortLevel(facts.Effort):
		target = facts.Effort
	case facts.Effort == "on":
		target = ""
	default:
		target = ""
	}
	if target == "" {
		return "", nil
	}
	mapped := false
	if !fixed {
		if m := g.EffortMaps[model]; m != nil {
			if to := m[target]; to != "" {
				if to != target {
					mapped = true
				}
				target = to
			}
		}
	}
	levels, known := providerLevels(catalog, provider, model)
	if !known {
		if isEffortLevel(facts.Effort) && facts.Effort == target {
			return "", nil
		}
		return "", []Issue{{
			Code:    "effort_capability_unknown",
			Message: fmt.Sprintf("无法确认模型 %s（provider %q）的推理等级能力，保留原请求", model, provider),
		}}
	}
	final := fitEffortLevel(target, levels)
	if final == "" {
		return "", nil
	}
	if !override && !mapped && isEffortLevel(facts.Effort) && final == facts.Effort {
		return "", nil
	}
	return final, nil
}

func providerLevels(catalog CatalogSnapshot, provider, model string) ([]string, bool) {
	if !catalog.Available || provider == "" || model == "" {
		return nil, false
	}
	var sets [][]string
	for _, cm := range catalog.Models {
		if strings.TrimSpace(cm.Provider) != provider || strings.TrimSpace(cm.Model) != model {
			continue
		}
		if len(cm.Levels) == 0 {
			return nil, false
		}
		seen := map[string]bool{}
		for _, l := range cm.Levels {
			lv := strings.ToLower(strings.TrimSpace(l))
			if isEffortLevel(lv) {
				seen[lv] = true
			}
		}
		var supported []string
		for _, l := range Efforts {
			if seen[l] {
				supported = append(supported, l)
			}
		}
		if len(supported) == 0 {
			return nil, false
		}
		sets = append(sets, supported)
	}
	if len(sets) == 0 {
		return nil, false
	}
	inter := sets[0]
	for _, s := range sets[1:] {
		set := map[string]bool{}
		for _, l := range s {
			set[l] = true
		}
		var next []string
		for _, l := range inter {
			if set[l] {
				next = append(next, l)
			}
		}
		inter = next
	}
	if len(inter) == 0 {
		return nil, false
	}
	return inter, true
}

func fitEffortLevel(target string, supported []string) string {
	if len(supported) == 0 {
		return ""
	}
	for _, l := range supported {
		if l == target {
			return l
		}
	}
	ti := levelIndex(target)
	if ti < 0 {
		return ""
	}
	best := ""
	bestDist := 0
	bestIdx := -1
	for _, l := range supported {
		li := levelIndex(l)
		if li < 0 {
			continue
		}
		d := li - ti
		if d < 0 {
			d = -d
		}
		if bestIdx < 0 || d < bestDist || (d == bestDist && li > bestIdx) {
			best, bestDist, bestIdx = l, d, li
		}
	}
	return best
}
