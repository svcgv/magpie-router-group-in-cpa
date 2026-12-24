package router

// Token-threshold pause rules are adapted from Magpie's pauseafter.go and
// pause_amount.go (Copyright yetone, MIT License). This package keeps only the
// deterministic rule evaluation; CPA usage accounting is injected by the host
// plugin through UsageLookup.

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// MaxPauseAfterTokens is the largest accepted token limit (one quadrillion).
const MaxPauseAfterTokens int64 = 1_000_000_000_000_000

// UsageModel identifies calls whose reported tokens count toward a pause.
// An empty Provider matches every provider serving Model; this is how an
// unbound routing member is counted. A concrete Provider matches only calls
// to that provider's model.
type UsageModel struct {
	Provider string
	Model    string
}

// UsageQuery asks for tokens reported by completed calls in [From, To).
type UsageQuery struct {
	Models     []UsageModel
	From       time.Time
	To         time.Time
	CacheReads bool
}

// UsageLookup returns the tokens counted for q and whether the answer is
// known. Known=false is never treated as zero by amount rules: unknown usage
// keeps the model paused, matching Magpie's fail-closed behaviour.
type UsageLookup func(UsageQuery) (used int64, known bool)

// ParseTokenCount reads a token limit as config text: 100000000, 100m, 1.5b,
// 500k or 100_000_000. The value must be in [1, MaxPauseAfterTokens].
func ParseTokenCount(v string) (int64, error) {
	s := strings.ToLower(strings.TrimSpace(v))
	s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSuffix(s, "tokens"), "token"))
	s = strings.NewReplacer("_", "", ",", "", " ", "").Replace(s)
	mul := 1.0
	switch {
	case strings.HasSuffix(s, "k"):
		mul, s = 1e3, strings.TrimSuffix(s, "k")
	case strings.HasSuffix(s, "m"):
		mul, s = 1e6, strings.TrimSuffix(s, "m")
	case strings.HasSuffix(s, "b"), strings.HasSuffix(s, "g"):
		mul, s = 1e9, s[:len(s)-1]
	case strings.HasSuffix(s, "t"):
		mul, s = 1e12, strings.TrimSuffix(s, "t")
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return 0, fmt.Errorf("token limit %q must be a positive count such as 100m or 100000000", v)
	}
	n := math.Round(f * mul)
	if math.IsNaN(n) || math.IsInf(n, 0) || n < 1 || n > float64(MaxPauseAfterTokens) {
		return 0, fmt.Errorf("token limit %q must be between 1 and %d", v, MaxPauseAfterTokens)
	}
	return int64(n), nil
}

// amountWindow is the window in which a pause's amount counts. Without an
// explicit Time window it is the local calendar day, beginning at midnight.
func (r Rule) amountWindow() TimeWindow {
	if r.Time != nil {
		return *r.Time
	}
	return TimeWindow{From: "00:00", To: "00:00"}
}

// Span returns the start and exclusive end of the window containing at. A
// window crossing midnight belongs to the day it began; From == To is the
// whole day. On clock changes the start/end follow the first occurrence of
// the displayed clock time.
func (w TimeWindow) Span(at time.Time) (start, end time.Time, ok bool) {
	if !w.Holds(at) {
		return time.Time{}, time.Time{}, false
	}
	from, ok1 := clockMinutes(w.From)
	to, ok2 := clockMinutes(w.To)
	loc, ok3 := loadZone(strings.TrimSpace(w.Zone))
	if !ok1 || !ok2 || !ok3 {
		return time.Time{}, time.Time{}, false
	}
	at = at.In(loc)
	y, mo, d := at.Date()
	if from == to {
		from, to = 0, 0
	} else if from > to && at.Hour()*60+at.Minute() < to {
		d--
	}
	start = clockAt(y, mo, d, from, loc, time.Time{})
	endDay := d
	if to <= from {
		endDay++
	}
	end = clockAt(y, mo, endDay, to, loc, at)
	return start, end, true
}

// clockAt is the instant when loc's clock shows mins past midnight on the
// given date, preferring the first of two repeated times and the transition
// instant for a skipped time.
func clockAt(y int, mo time.Month, d, mins int, loc *time.Location, after time.Time) time.Time {
	shown := time.Date(y, mo, d, 0, mins, 0, 0, time.UTC)
	offset := func(t time.Time) time.Duration {
		_, s := t.In(loc).Zone()
		return time.Duration(s) * time.Second
	}
	before, later := offset(shown.Add(-26*time.Hour)), offset(shown.Add(26*time.Hour))
	var last time.Time
	for _, off := range []time.Duration{before, later} {
		if t := shown.Add(-off); offset(t) == off {
			if last = t.In(loc); last.After(after) {
				return last
			}
		}
	}
	if !last.IsZero() {
		return last
	}
	t := shown.Add(-before).In(loc)
	if change, _ := t.ZoneBounds(); !change.IsZero() {
		return change
	}
	return t
}

// pauseHolds reports whether a pause rule's non-amount conditions hold and,
// when it has After, its token limit has been reached.
func (p *Plan) pauseHolds(cg *compiledGroup, r Rule) bool {
	if !r.pauses(p.opts.Facts) {
		return false
	}
	if r.After == nil {
		return true
	}
	if p.opts.Usage == nil {
		return false
	}
	start, end, ok := r.amountWindow().Span(p.opts.Facts.At)
	if !ok {
		return false
	}
	models := p.usageModelsFor(cg, r.Use)
	if len(models) == 0 {
		return false
	}
	used, known := p.opts.Usage(UsageQuery{Models: models, From: start, To: end, CacheReads: r.After.CacheReads})
	return !known || used >= r.After.Tokens
}

// usageModelsFor resolves the leaf models whose calls belong to use: the
// leaf itself, or every model below a group named by the rule.
func (p *Plan) usageModelsFor(cg *compiledGroup, use string) []UsageModel {
	var raw []UsageModel
	seenGroups := map[string]bool{}
	p.collectUsageModels(cg, use, &raw, seenGroups)
	return normalizeUsageModels(raw)
}

func (p *Plan) collectUsageModels(cg *compiledGroup, use string, out *[]UsageModel, seenGroups map[string]bool) {
	if cg == nil {
		return
	}
	appendMember := func(m Member) {
		if m.Group != "" {
			sub := p.engine.groups[m.Group]
			if sub == nil || seenGroups[m.Group] {
				return
			}
			seenGroups[m.Group] = true
			p.collectUsageModels(sub, "", out, seenGroups)
			delete(seenGroups, m.Group)
			return
		}
		if strings.TrimSpace(m.Model) != "" {
			*out = append(*out, UsageModel{Provider: strings.TrimSpace(m.Provider), Model: strings.TrimSpace(m.Model)})
		}
	}
	matched := false
	for _, m := range cg.config.Members {
		if use != "" && m.Ref() != use {
			continue
		}
		matched = true
		appendMember(m)
	}
	if use != "" && matched {
		return
	}
	if use == "" && len(cg.config.Match) > 0 {
		dyn, _, _, _ := expandDynamic(&cg.config, p.opts.Catalog)
		for _, m := range dyn {
			appendMember(m)
		}
	}
}

func normalizeUsageModels(in []UsageModel) []UsageModel {
	byModel := map[string]map[string]bool{}
	for _, m := range in {
		if m.Model == "" {
			continue
		}
		if byModel[m.Model] == nil {
			byModel[m.Model] = map[string]bool{}
		}
		byModel[m.Model][m.Provider] = true
	}
	models := make([]string, 0, len(byModel))
	for model := range byModel {
		models = append(models, model)
	}
	sort.Strings(models)
	out := make([]UsageModel, 0, len(in))
	for _, model := range models {
		providers := byModel[model]
		if providers[""] {
			out = append(out, UsageModel{Model: model})
			continue
		}
		ps := make([]string, 0, len(providers))
		for provider := range providers {
			ps = append(ps, provider)
		}
		sort.Strings(ps)
		for _, provider := range ps {
			out = append(out, UsageModel{Provider: provider, Model: model})
		}
	}
	return out
}

// candidateAmountPaused rechecks token limits before a candidate already
// materialized by the lazy plan is returned. Usage can grow while a request
// retries the next member, so eligibility must not rely only on the snapshot
// taken when the frame was built. A newly exhausted limit skips the target.
func (p *Plan) candidateAmountPaused(c Candidate) bool {
	if p.opts.Usage == nil {
		return false
	}
	for depth, f := range p.frames {
		if depth >= len(c.Path) {
			break
		}
		for _, r := range f.cg.config.Rules {
			if !r.Pause || r.After == nil || !r.pauses(p.opts.Facts) {
				continue
			}
			target := c.MemberRef
			if depth+1 < len(c.Path) {
				target = c.Path[depth+1]
			}
			if target != r.Use {
				continue
			}
			if p.pauseHolds(f.cg, r) {
				p.addExcluded(c.MemberRef, c.Path, "paused")
				return true
			}
		}
	}
	return false
}
