package router

// Portions of this file adapt Magpie v0.1.7162 (Copyright yetone, MIT License):
// internal/provider/rulecond.go, grouprule.go, rulefolder.go. See THIRD_PARTY_NOTICES.

import (
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Efforts are the unified reasoning levels, lowest first.
var Efforts = []string{"low", "medium", "high", "xhigh", "max"}

// MemberEfforts includes the fixed-level suffixes accepted by Magpie; they
// are rejected in configs this round but recognized for validation.
var MemberEfforts = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

const MaxCondText = 500

var condOps = map[string][]string{
	"tokens":  {"gte", "gt", "lt", "lte"},
	"effort":  {"is", "not", "gte", "lte"},
	"agent":   {"is", "not"},
	"message": {"contains", "excludes", "starts", "matches"},
	"system":  {"contains", "excludes", "starts", "matches"},
	"last":    {"contains", "excludes", "starts", "matches"},
}

func levelIndex(s string) int {
	for i, l := range Efforts {
		if l == s {
			return i
		}
	}
	return -1
}

func isEffortLevel(s string) bool { return levelIndex(s) >= 0 }

func hasFixedEffortSuffix(s string) bool {
	i := strings.LastIndex(s, ":")
	if i <= 0 || i >= len(s)-1 {
		return false
	}
	suffix := strings.ToLower(strings.TrimSpace(s[i+1:]))
	return isEffortLevel(suffix) || suffix == "none" || suffix == "minimal"
}

func isPositiveDecimal(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(s)
	return err == nil && n > 0
}

var Weekdays = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}
var dayOrder = []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}
var fullWeekdays = []string{"sunday", "monday", "tuesday", "wednesday", "thursday", "friday", "saturday"}

func parseDayName(s string) (string, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	if len(s) < 3 {
		return "", false
	}
	for i, full := range fullWeekdays {
		if strings.HasPrefix(full, s) {
			return Weekdays[i], true
		}
	}
	return "", false
}

func clockMinutes(input string) (int, bool) {
	s := strings.TrimSpace(input)
	s = strings.NewReplacer("：", ":", "．", ":", ".", ":", "时", ":", "点", ":", "H", ":", "h", ":").Replace(s)
	var h, m string
	if strings.Contains(s, ":") {
		parts := strings.Split(s, ":")
		if len(parts) != 2 {
			return 0, false
		}
		h, m = strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
		if m == "" {
			m = "00"
		}
	} else {
		switch len(s) {
		case 1, 2:
			h, m = s, "00"
		case 3, 4:
			h, m = s[:len(s)-2], s[len(s)-2:]
		default:
			return 0, false
		}
	}
	digitsOnly := func(v string) bool {
		if v == "" {
			return false
		}
		for _, r := range v {
			if r < '0' || r > '9' {
				return false
			}
		}
		return true
	}
	if len(h) < 1 || len(h) > 2 || len(m) != 2 || !digitsOnly(h) || !digitsOnly(m) {
		return 0, false
	}
	hh, _ := strconv.Atoi(h)
	mm, _ := strconv.Atoi(m)
	if hh > 23 || mm > 59 {
		return 0, false
	}
	return hh*60 + mm, true
}

var zoneCache sync.Map

func loadZone(name string) (*time.Location, bool) {
	if name == "" {
		return time.Local, true
	}
	if v, ok := zoneCache.Load(name); ok {
		return v.(*time.Location), true
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, false
	}
	zoneCache.Store(name, loc)
	return loc, true
}

// Holds reports whether at is inside the window in its zone. A zero time
// or unknown zone never holds.
func (w TimeWindow) Holds(at time.Time) bool {
	if at.IsZero() || strings.TrimSpace(w.From) == "" || strings.TrimSpace(w.To) == "" {
		return false
	}
	from, ok1 := clockMinutes(w.From)
	to, ok2 := clockMinutes(w.To)
	loc, ok3 := loadZone(strings.TrimSpace(w.Zone))
	if !ok1 || !ok2 || !ok3 {
		return false
	}
	at = at.In(loc)
	m, day := at.Hour()*60+at.Minute(), int(at.Weekday())
	switch {
	case from == to:
	case from < to:
		if m < from || m >= to {
			return false
		}
	default:
		if m >= to && m < from {
			return false
		}
		if m < to {
			day = (day + 6) % 7
		}
	}
	if len(w.Days) == 0 {
		return true
	}
	return containsString(w.Days, Weekdays[day])
}

var (
	drivePathRE = regexp.MustCompile(`^[A-Za-z]:(/|$)`)
	wslMountRE  = regexp.MustCompile(`^/mnt/([A-Za-z])(/|$)`)
	wslShareRE  = regexp.MustCompile(`(?i)^//wsl(\$|\.localhost)/[^/]+(/|$)`)
)

// folderKey normalizes a path lexically without touching the disk or
// expanding ~ against the CPA machine's home directory. Windows drive and
// WSL /mnt/<drive> forms collapse to one case-insensitive key.
func folderKey(p string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), `\`, "/")
	if p == "" {
		return ""
	}
	if p == "~" {
		return "~"
	}
	if strings.HasPrefix(p, "~/") {
		rest := path.Clean("/" + strings.TrimPrefix(p, "~/"))
		if rest == "/" {
			return "~"
		}
		return "~" + rest
	}
	fold := false
	if m := wslShareRE.FindString(p); m != "" {
		p = "/" + p[len(m):]
	}
	if drivePathRE.MatchString(p) {
		p = "/mnt/" + strings.ToLower(p[:1]) + p[2:]
		fold = true
	}
	if m := wslMountRE.FindStringSubmatch(p); m != nil {
		p = "/mnt/" + strings.ToLower(m[1]) + p[len("/mnt/")+1:]
		fold = true
	}
	if !strings.HasPrefix(p, "/") {
		return ""
	}
	p = path.Clean(p)
	if fold {
		p = strings.ToLower(p)
	}
	return p
}

// FolderUnder reports whether folder is root or inside it at a path segment
// boundary. An unknown folder ("") is under nothing.
func FolderUnder(folder, root string) bool {
	f, r := folderKey(folder), folderKey(root)
	if f == "" || r == "" {
		return false
	}
	return f == r || r == "/" || strings.HasPrefix(f, r+"/")
}

func cleanFolderInput(p string) (string, bool) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", false
	}
	q := strings.ReplaceAll(p, `\`, "/")
	if q != "/" {
		t := strings.TrimRight(q, "/")
		if t != "" && !(len(t) == 2 && t[1] == ':') {
			q = t
		}
	}
	if q == "~" || strings.HasPrefix(q, "~/") || strings.HasPrefix(q, "/") || drivePathRE.MatchString(q) {
		if folderKey(q) == "" {
			return "", false
		}
		return q, true
	}
	return "", false
}

var condRegexCache sync.Map

func compileCondRegexp(pattern string) (*regexp.Regexp, error) {
	if v, ok := condRegexCache.Load(pattern); ok {
		return v.(*regexp.Regexp), nil
	}
	re, err := regexp.Compile("(?i)" + pattern)
	if err != nil {
		return nil, err
	}
	condRegexCache.Store(pattern, re)
	return re, nil
}

// Facts are the request facts rules can observe. Empty or unknown facts do
// not satisfy conditions, except ExceptFolders where an unknown folder is
// outside every excluded folder.
type Facts struct {
	Tokens      int
	TokensKnown bool
	Images      bool
	// Effort is "", "off", "on" or one of Efforts. "" means unknown.
	Effort  string
	Agent   string
	Folder  string
	At      time.Time
	Message string
	System  []string
	Last    []string
}

func (c Cond) holds(q Facts) bool {
	switch c.Field {
	case "tokens":
		n, err := strconv.Atoi(c.Value)
		if err != nil || !q.TokensKnown {
			return false
		}
		switch c.Op {
		case "gte":
			return q.Tokens >= n
		case "gt":
			return q.Tokens > n
		case "lt":
			return q.Tokens < n
		case "lte":
			return q.Tokens <= n
		}
	case "effort":
		if q.Effort == "" {
			return false
		}
		off := q.Effort == "off"
		level := q.Effort
		if !isEffortLevel(level) {
			level = ""
		}
		is := func() bool {
			switch c.Value {
			case "off":
				return off
			case "on":
				return !off
			default:
				return !off && level == c.Value
			}
		}
		want := levelIndex(c.Value)
		have := levelIndex(level)
		switch c.Op {
		case "is":
			return is()
		case "not":
			return !is()
		case "gte":
			return !off && want >= 0 && have >= 0 && have >= want
		case "lte":
			return want >= 0 && (off || (have >= 0 && have <= want))
		}
	case "agent":
		if strings.TrimSpace(q.Agent) == "" {
			return false
		}
		in := containsString(strings.Split(c.Value, ","), strings.ToLower(q.Agent))
		if c.Op == "is" {
			return in
		}
		return !in
	case "message", "system", "last":
		var raw []string
		switch c.Field {
		case "message":
			if q.Message != "" {
				raw = []string{q.Message}
			}
		case "system":
			raw = q.System
		case "last":
			raw = q.Last
		}
		var texts []string
		for _, t := range raw {
			if strings.TrimSpace(t) != "" {
				texts = append(texts, t)
			}
		}
		if len(texts) == 0 {
			return false
		}
		v := strings.ToLower(c.Value)
		switch c.Op {
		case "contains":
			for _, t := range texts {
				if strings.Contains(strings.ToLower(t), v) {
					return true
				}
			}
			return false
		case "excludes":
			for _, t := range texts {
				if strings.Contains(strings.ToLower(t), v) {
					return false
				}
			}
			return true
		case "starts":
			vv := strings.TrimSpace(v)
			for _, t := range texts {
				if strings.HasPrefix(strings.ToLower(strings.TrimSpace(t)), vv) {
					return true
				}
			}
			return false
		case "matches":
			re, err := compileCondRegexp(c.Value)
			if err != nil {
				return false
			}
			for _, t := range texts {
				if re.MatchString(t) {
					return true
				}
			}
			return false
		}
	}
	return false
}

func (r Rule) baseMatches(q Facts) bool {
	if r.Pause {
		return false
	}
	if r.Tokens > 0 && (!q.TokensKnown || q.Tokens < r.Tokens) {
		return false
	}
	if r.Images && !q.Images {
		return false
	}
	switch r.Effort {
	case "":
	case "on":
		if q.Effort == "" || q.Effort == "off" {
			return false
		}
	default:
		have := levelIndex(q.Effort)
		want := levelIndex(r.Effort)
		if want < 0 || have < want {
			return false
		}
	}
	if len(r.Agents) > 0 {
		if strings.TrimSpace(q.Agent) == "" || !containsString(r.Agents, strings.ToLower(q.Agent)) {
			return false
		}
	}
	if r.Time != nil && (q.At.IsZero() || !r.Time.Holds(q.At)) {
		return false
	}
	if len(r.Folders) > 0 {
		if strings.TrimSpace(q.Folder) == "" {
			return false
		}
		found := false
		for _, root := range r.Folders {
			if FolderUnder(q.Folder, root) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	for _, root := range r.ExceptFolders {
		if FolderUnder(q.Folder, root) {
			return false
		}
	}
	for _, c := range r.Where {
		if !c.holds(q) {
			return false
		}
	}
	return true
}

func (r Rule) matches(q Facts, intent string, intentResolved bool) bool {
	if r.Pause {
		return false
	}
	if r.Intent != "" {
		if !intentResolved || intent == "" || !strings.EqualFold(r.Intent, intent) {
			return false
		}
	}
	return r.baseMatches(q)
}

func (r Rule) pauses(q Facts) bool {
	if !r.Pause {
		return false
	}
	if r.Time == nil && len(r.Agents) == 0 && len(r.Folders) == 0 && len(r.ExceptFolders) == 0 && len(r.Where) == 0 && r.After == nil {
		return false
	}
	if r.Time != nil && (q.At.IsZero() || !r.Time.Holds(q.At)) {
		return false
	}
	if len(r.Agents) > 0 {
		if strings.TrimSpace(q.Agent) == "" || !containsString(r.Agents, strings.ToLower(q.Agent)) {
			return false
		}
	}
	if len(r.Folders) > 0 {
		if strings.TrimSpace(q.Folder) == "" {
			return false
		}
		found := false
		for _, root := range r.Folders {
			if FolderUnder(q.Folder, root) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	for _, root := range r.ExceptFolders {
		if FolderUnder(q.Folder, root) {
			return false
		}
	}
	for _, c := range r.Where {
		if c.Field != "agent" || !c.holds(q) {
			return false
		}
	}
	return true
}

// eligibleIntents returns the intent labels the classifier may choose among,
// stopping at the first directly matching non-intent rule.
func eligibleIntents(g *Group, q Facts) []string {
	var out []string
	for _, r := range g.Rules {
		if r.Pause || !r.baseMatches(q) {
			continue
		}
		if r.Intent == "" {
			break
		}
		dup := false
		for _, e := range out {
			if strings.EqualFold(e, r.Intent) {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, r.Intent)
		}
	}
	return out
}

func matchingRules(g *Group, q Facts, intent string, resolved bool) []int {
	var out []int
	for i, r := range g.Rules {
		if r.matches(q, intent, resolved) {
			out = append(out, i)
		}
	}
	return out
}

func fmtEffortLevelInvalid(v string) string {
	return fmt.Sprintf("推理等级 %q 无效（仅支持 %s）", v, strings.Join(Efforts, "/"))
}
