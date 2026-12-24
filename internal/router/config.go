package router

// Portions of this file adapt Magpie v0.1.7162 (Copyright yetone, MIT License):
// internal/provider/group.go, grouprule.go (validation, cycles, ordering fields). See THIRD_PARTY_NOTICES.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Issue is one path+code+Chinese-message validation problem.
type Issue struct {
	Path    string `json:"path,omitempty"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ConfigError carries one or more validation issues.
type ConfigError struct{ Issues []Issue }

func (e *ConfigError) Error() string {
	if e == nil || len(e.Issues) == 0 {
		return "配置无效"
	}
	if len(e.Issues) == 1 {
		return formatIssue(e.Issues[0])
	}
	var b strings.Builder
	fmt.Fprintf(&b, "配置有 %d 个问题: ", len(e.Issues))
	for i, is := range e.Issues {
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(formatIssue(is))
	}
	return b.String()
}

func formatIssue(is Issue) string {
	if is.Path != "" {
		return fmt.Sprintf("%s [%s]: %s", is.Path, is.Code, is.Message)
	}
	return fmt.Sprintf("[%s] %s", is.Code, is.Message)
}

// Issues returns the structured issues of err when it is a ConfigError.
func Issues(err error) []Issue {
	if err == nil {
		return nil
	}
	var ce *ConfigError
	if errors.As(err, &ce) {
		return append([]Issue(nil), ce.Issues...)
	}
	return []Issue{{Code: "invalid_config", Message: err.Error()}}
}

func errAt(path, code, format string, args ...any) error {
	return &ConfigError{Issues: []Issue{{Path: path, Code: code, Message: fmt.Sprintf(format, args...)}}}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

var configKnownUnsupported = map[string]bool{
	"version": true, "schema": true, "schema_version": true,
}

var groupKnownUnsupported = map[string]bool{
	"classifyImage": true, "intentSure": true, "levels": true, "noReroute": true,
	"placed": true, "matched": true, "free": true, "firstToken": true,
	"prices": true, "price": true, "quotas": true, "quota": true,
	"template": true, "review": true, "compact": true, "smart": true,
	"providers": true, "found": true, "typed": true, "affinityMode": true,
}

var memberKnownUnsupported = map[string]bool{
	"effort": true, "levels": true, "type": true, "kind": true,
}

var ruleKnownUnsupported = map[string]bool{
	"compact": true, "compacting": true, "classifyImage": true, "intentSure": true,
}

var condKnownUnsupported = map[string]bool{
	"subagent": true, "refused": true, "compact": true,
}

var timeKnownUnsupported = map[string]bool{
	"repeat": true, "weeks": true, "month": true,
}

var condKnownUnsupportedFields = map[string]bool{
	"message": true, "system": true, "last": true,
}

type mapEntry struct {
	key   string
	value *yaml.Node
}

func derefNode(n *yaml.Node) *yaml.Node {
	for i := 0; i < 16 && n != nil && n.Kind == yaml.AliasNode && n.Alias != nil; i++ {
		n = n.Alias
	}
	return n
}

func isNullNode(n *yaml.Node) bool {
	n = derefNode(n)
	return n == nil || (n.Kind == yaml.ScalarNode && n.Tag == "!!null")
}

func joinKey(path, key string) string {
	simple := key != ""
	if simple {
		for _, r := range key {
			if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-') {
				simple = false
				break
			}
		}
	}
	if simple {
		if path == "" {
			return key
		}
		return path + "." + key
	}
	return path + fmt.Sprintf("[%q]", key)
}

func mappingEntries(n *yaml.Node, path string) ([]mapEntry, error) {
	n = derefNode(n)
	if n == nil || n.Kind != yaml.MappingNode {
		return nil, errAt(path, "invalid_type", "这里需要映射（对象）")
	}
	seen := map[string]bool{}
	out := make([]mapEntry, 0, len(n.Content)/2)
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := derefNode(n.Content[i])
		if k == nil || k.Kind != yaml.ScalarNode || k.Tag != "!!str" {
			return nil, errAt(path, "invalid_type", "映射的键必须是字符串")
		}
		if seen[k.Value] {
			return nil, errAt(joinKey(path, k.Value), "duplicate_key", "重复的键 %q", k.Value)
		}
		seen[k.Value] = true
		out = append(out, mapEntry{key: k.Value, value: n.Content[i+1]})
	}
	return out, nil
}

func unknownFieldErr(path, key string, known map[string]bool) error {
	if known[key] {
		return errAt(joinKey(path, key), "unsupported_field", "不支持或本轮未实现的字段 %q", key)
	}
	return errAt(joinKey(path, key), "unknown_field", "未知字段 %q", key)
}

func strScalar(n *yaml.Node, path string) (string, error) {
	n = derefNode(n)
	if n == nil || n.Kind != yaml.ScalarNode || n.Tag != "!!str" {
		return "", errAt(path, "invalid_type", "需要字符串")
	}
	return n.Value, nil
}

func boolScalar(n *yaml.Node, path string) (bool, error) {
	n = derefNode(n)
	if n == nil || n.Kind != yaml.ScalarNode || n.Tag != "!!bool" {
		return false, errAt(path, "invalid_type", "需要布尔值 true/false")
	}
	var v bool
	if err := n.Decode(&v); err != nil {
		return false, errAt(path, "invalid_value", "布尔值无效: %v", err)
	}
	return v, nil
}

func intScalar(n *yaml.Node, path string) (int, error) {
	n = derefNode(n)
	if n == nil || n.Kind != yaml.ScalarNode || n.Tag != "!!int" {
		return 0, errAt(path, "invalid_type", "需要整数")
	}
	var v int
	if err := n.Decode(&v); err != nil {
		return 0, errAt(path, "invalid_value", "整数无效: %v", err)
	}
	return v, nil
}

func seqNodes(n *yaml.Node, path string) ([]*yaml.Node, error) {
	n = derefNode(n)
	if n == nil || n.Kind != yaml.SequenceNode {
		return nil, errAt(path, "invalid_type", "需要列表")
	}
	return n.Content, nil
}

func seqStrings(n *yaml.Node, path string) ([]string, error) {
	nodes, err := seqNodes(n, path)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(nodes))
	for i, item := range nodes {
		s, err := strScalar(item, fmt.Sprintf("%s[%d]", path, i))
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

func decodeMemberNode(n *yaml.Node, path string) (Member, error) {
	n = derefNode(n)
	if n != nil && n.Kind == yaml.ScalarNode && n.Tag == "!!str" {
		s := strings.TrimSpace(n.Value)
		if s == "" {
			return Member{}, errAt(path, "invalid_value", "成员不能为空")
		}
		if strings.HasPrefix(s, "group/") {
			id := strings.TrimSpace(strings.TrimPrefix(s, "group/"))
			if id == "" || strings.Contains(id, "/") {
				return Member{}, errAt(path, "invalid_value", "路由组引用 %q 无效", s)
			}
			return Member{Group: id}, nil
		}
		return Member{Model: s}, nil
	}
	entries, err := mappingEntries(n, path)
	if err != nil {
		return Member{}, err
	}
	var m Member
	for _, e := range entries {
		fp := joinKey(path, e.key)
		switch e.key {
		case "model":
			m.Model, err = strScalar(e.value, fp)
		case "provider":
			m.Provider, err = strScalar(e.value, fp)
		case "auth_id":
			m.AuthID, err = strScalar(e.value, fp)
		case "group":
			m.Group, err = strScalar(e.value, fp)
		case "weight":
			m.Weight, err = intScalar(e.value, fp)
		case "disabled":
			m.Disabled, err = boolScalar(e.value, fp)
		default:
			return Member{}, unknownFieldErr(path, e.key, memberKnownUnsupported)
		}
		if err != nil {
			return Member{}, err
		}
	}
	m.Model = strings.TrimSpace(m.Model)
	m.Group = strings.TrimSpace(m.Group)
	if m.Group == "" && strings.HasPrefix(m.Model, "group/") {
		if strings.TrimSpace(m.Provider) != "" || strings.TrimSpace(m.AuthID) != "" {
			return Member{}, errAt(joinKey(path, "model"), "group_binding", "路由组成员不能同时绑定供应商或账号")
		}
		id := strings.TrimSpace(strings.TrimPrefix(m.Model, "group/"))
		if id == "" || strings.Contains(id, "/") {
			return Member{}, errAt(joinKey(path, "model"), "invalid_value", "路由组引用 %q 无效", m.Model)
		}
		m.Group, m.Model = id, ""
	}
	if m.Model != "" && m.Group != "" {
		return Member{}, errAt(path, "invalid_value", "成员只能指定 model 或 group 之一")
	}
	if m.Model == "" && m.Group == "" {
		return Member{}, errAt(path, "invalid_value", "成员需要 model 或 group")
	}
	if m.Group != "" && (strings.TrimSpace(m.Provider) != "" || strings.TrimSpace(m.AuthID) != "") {
		if strings.TrimSpace(m.Provider) != "" {
			return Member{}, errAt(joinKey(path, "provider"), "group_binding", "路由组成员不能绑定供应商或账号")
		}
		return Member{}, errAt(joinKey(path, "auth_id"), "group_binding", "路由组成员不能绑定供应商或账号")
	}
	return m, nil
}

func decodeTimeWindowNode(n *yaml.Node, path string) (*TimeWindow, error) {
	entries, err := mappingEntries(n, path)
	if err != nil {
		return nil, err
	}
	w := &TimeWindow{}
	for _, e := range entries {
		fp := joinKey(path, e.key)
		switch e.key {
		case "from":
			w.From, err = strScalar(e.value, fp)
		case "to":
			w.To, err = strScalar(e.value, fp)
		case "days":
			w.Days, err = seqStrings(e.value, fp)
		case "zone":
			w.Zone, err = strScalar(e.value, fp)
		default:
			return nil, unknownFieldErr(path, e.key, timeKnownUnsupported)
		}
		if err != nil {
			return nil, err
		}
	}
	return w, nil
}

func decodeCondNode(n *yaml.Node, path string) (Cond, error) {
	entries, err := mappingEntries(n, path)
	if err != nil {
		return Cond{}, err
	}
	var c Cond
	for _, e := range entries {
		fp := joinKey(path, e.key)
		switch e.key {
		case "field":
			c.Field, err = strScalar(e.value, fp)
		case "op":
			c.Op, err = strScalar(e.value, fp)
		case "value":
			c.Value, err = strScalar(e.value, fp)
		default:
			return Cond{}, unknownFieldErr(path, e.key, nil)
		}
		if err != nil {
			return Cond{}, err
		}
	}
	return c, nil
}

func decodeRuleNode(n *yaml.Node, path string) (Rule, error) {
	entries, err := mappingEntries(n, path)
	if err != nil {
		return Rule{}, err
	}
	var r Rule
	var nestedTime *TimeWindow
	var nestedAgents, nestedFolders, nestedExceptFolders []string
	var nestedWhere []Cond
	for _, e := range entries {
		fp := joinKey(path, e.key)
		switch e.key {
		case "intent":
			r.Intent, err = strScalar(e.value, fp)
		case "use":
			r.Use, err = strScalar(e.value, fp)
		case "more":
			r.More, err = seqStrings(e.value, fp)
		case "useEffort":
			r.UseEffort, err = strScalar(e.value, fp)
		case "tokens":
			r.Tokens, err = intScalar(e.value, fp)
		case "images":
			r.Images, err = boolScalar(e.value, fp)
		case "effort":
			r.Effort, err = strScalar(e.value, fp)
		case "agents":
			r.Agents, err = seqStrings(e.value, fp)
		case "time":
			r.Time, err = decodeTimeWindowNode(e.value, fp)
		case "folders":
			r.Folders, err = seqStrings(e.value, fp)
		case "exceptFolders":
			r.ExceptFolders, err = seqStrings(e.value, fp)
		case "where":
			nodes, e2 := seqNodes(e.value, fp)
			if e2 != nil {
				return Rule{}, e2
			}
			list := make([]Cond, 0, len(nodes))
			for i, item := range nodes {
				c, e3 := decodeCondNode(item, fmt.Sprintf("%s[%d]", fp, i))
				if e3 != nil {
					return Rule{}, e3
				}
				list = append(list, c)
			}
			r.Where = list
		case "pause":
			r.Pause, err = boolScalar(e.value, fp)
		case "after":
			var a pauseAfterNode
			a, err = decodePauseAfterNode(e.value, fp)
			if err == nil {
				after := a.After
				r.After = &after
				nestedTime, nestedAgents, nestedFolders = a.Time, a.Agents, a.Folders
				nestedExceptFolders, nestedWhere = a.ExceptFolders, a.Where
			}
		default:
			return Rule{}, unknownFieldErr(path, e.key, ruleKnownUnsupported)
		}
		if err != nil {
			return Rule{}, err
		}
	}
	// Magpie stores a pause's conditions inside "after" so older readers see
	// a pause with no condition. Accept that shape and normalize it to the
	// flat rule fields used by this plugin; explicit flat fields win.
	if r.Time == nil && nestedTime != nil {
		r.Time = nestedTime
	}
	if len(r.Agents) == 0 && len(nestedAgents) > 0 {
		r.Agents = nestedAgents
	}
	if len(r.Folders) == 0 && len(nestedFolders) > 0 {
		r.Folders = nestedFolders
	}
	if len(r.ExceptFolders) == 0 && len(nestedExceptFolders) > 0 {
		r.ExceptFolders = nestedExceptFolders
	}
	if len(r.Where) == 0 && len(nestedWhere) > 0 {
		r.Where = nestedWhere
	}
	return r, nil
}

type pauseAfterNode struct {
	After         PauseAfter
	Time          *TimeWindow
	Agents        []string
	Folders       []string
	ExceptFolders []string
	Where         []Cond
}

func tokenLimitScalar(n *yaml.Node, path string) (int64, error) {
	n = derefNode(n)
	if isNullNode(n) || n == nil || n.Kind != yaml.ScalarNode || n.Tag == "!!bool" {
		return 0, errAt(path, "invalid_type", "token 限额必须是正整数（如 100m 或 100000000）")
	}
	raw := strings.TrimSpace(n.Value)
	if n.Tag != "!!str" && n.Tag != "!!int" && n.Tag != "!!float" {
		return 0, errAt(path, "invalid_type", "token 限额必须是正整数（如 100m 或 100000000）")
	}
	v, err := ParseTokenCount(raw)
	if err != nil {
		return 0, errAt(path, "invalid_value", "%s", err.Error())
	}
	return v, nil
}

func decodePauseAfterNode(n *yaml.Node, path string) (pauseAfterNode, error) {
	entries, err := mappingEntries(n, path)
	if err != nil {
		return pauseAfterNode{}, err
	}
	var out pauseAfterNode
	for _, e := range entries {
		fp := joinKey(path, e.key)
		switch e.key {
		case "tokens":
			out.After.Tokens, err = tokenLimitScalar(e.value, fp)
		case "cacheReads":
			out.After.CacheReads, err = boolScalar(e.value, fp)
		case "time":
			out.Time, err = decodeTimeWindowNode(e.value, fp)
		case "agents":
			out.Agents, err = seqStrings(e.value, fp)
		case "folders":
			out.Folders, err = seqStrings(e.value, fp)
		case "exceptFolders":
			out.ExceptFolders, err = seqStrings(e.value, fp)
		case "where":
			out.Where, err = decodeCondList(e.value, fp)
		default:
			return pauseAfterNode{}, unknownFieldErr(path, e.key, nil)
		}
		if err != nil {
			return pauseAfterNode{}, err
		}
	}
	return out, nil
}

func decodeCondList(n *yaml.Node, path string) ([]Cond, error) {
	nodes, err := seqNodes(n, path)
	if err != nil {
		return nil, err
	}
	list := make([]Cond, 0, len(nodes))
	for i, item := range nodes {
		c, e := decodeCondNode(item, fmt.Sprintf("%s[%d]", path, i))
		if e != nil {
			return nil, e
		}
		list = append(list, c)
	}
	return list, nil
}

func decodeStringMapNode(n *yaml.Node, path string) (map[string]string, error) {
	entries, err := mappingEntries(n, path)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(entries))
	for _, e := range entries {
		fp := joinKey(path, e.key)
		v, err := strScalar(e.value, fp)
		if err != nil {
			return nil, err
		}
		out[e.key] = v
	}
	return out, nil
}

func decodeGroupNode(n *yaml.Node, path string) (Group, error) {
	n = derefNode(n)
	if isNullNode(n) {
		return Group{}, errAt(path, "invalid_type", "路由组需要映射（对象）")
	}
	entries, err := mappingEntries(n, path)
	if err != nil {
		return Group{}, err
	}
	var g Group
	for _, e := range entries {
		fp := joinKey(path, e.key)
		switch e.key {
		case "id":
			g.ID, err = strScalar(e.value, fp)
		case "name":
			g.Name, err = strScalar(e.value, fp)
		case "routing":
			g.Routing, err = strScalar(e.value, fp)
		case "pick":
			g.Pick, err = strScalar(e.value, fp)
		case "disabled":
			g.Disabled, err = boolScalar(e.value, fp)
		case "classifier":
			g.Classifier, err = strScalar(e.value, fp)
		case "classifierMore":
			g.ClassifierMore, err = seqStrings(e.value, fp)
		case "classifyPrompt":
			g.ClassifyPrompt, err = strScalar(e.value, fp)
		case "match":
			g.Match, err = seqStrings(e.value, fp)
		case "accounts":
			g.Accounts, err = seqStrings(e.value, fp)
		case "affinity":
			g.Affinity, err = strScalar(e.value, fp)
		case "effort":
			g.Effort, err = strScalar(e.value, fp)
		case "members":
			nodes, e2 := seqNodes(e.value, fp)
			if e2 != nil {
				return Group{}, e2
			}
			ms := make([]Member, 0, len(nodes))
			for i, item := range nodes {
				m, e3 := decodeMemberNode(item, fmt.Sprintf("%s[%d]", fp, i))
				if e3 != nil {
					return Group{}, e3
				}
				ms = append(ms, m)
			}
			g.Members = ms
		case "rules":
			nodes, e2 := seqNodes(e.value, fp)
			if e2 != nil {
				return Group{}, e2
			}
			rs := make([]Rule, 0, len(nodes))
			for i, item := range nodes {
				r, e3 := decodeRuleNode(item, fmt.Sprintf("%s[%d]", fp, i))
				if e3 != nil {
					return Group{}, e3
				}
				rs = append(rs, r)
			}
			g.Rules = rs
		case "effortMaps":
			entries, e2 := mappingEntries(e.value, fp)
			if e2 != nil {
				return Group{}, e2
			}
			em := make(map[string]map[string]string, len(entries))
			for _, me := range entries {
				inner, e3 := decodeStringMapNode(me.value, joinKey(fp, me.key))
				if e3 != nil {
					return Group{}, e3
				}
				em[me.key] = inner
			}
			g.EffortMaps = em
		case "groupEfforts":
			g.GroupEfforts, err = decodeStringMapNode(e.value, fp)
		default:
			return Group{}, unknownFieldErr(path, e.key, groupKnownUnsupported)
		}
		if err != nil {
			return Group{}, err
		}
	}
	return g, nil
}

func decodeConfigNode(n *yaml.Node) (Config, error) {
	out := Config{Enabled: true}
	n = derefNode(n)
	if isNullNode(n) {
		return out, nil
	}
	entries, err := mappingEntries(n, "")
	if err != nil {
		return Config{}, err
	}
	for _, e := range entries {
		fp := joinKey("", e.key)
		switch e.key {
		case "enabled":
			out.Enabled, err = boolScalar(e.value, fp)
		case "priority":
			out.Priority, err = intScalar(e.value, fp)
		case "groups":
			nodes, e2 := seqNodes(e.value, fp)
			if e2 != nil {
				return Config{}, e2
			}
			gs := make([]Group, 0, len(nodes))
			for i, item := range nodes {
				g, e3 := decodeGroupNode(item, fmt.Sprintf("groups[%d]", i))
				if e3 != nil {
					return Config{}, e3
				}
				gs = append(gs, g)
			}
			out.Groups = gs
		default:
			return Config{}, unknownFieldErr("", e.key, configKnownUnsupported)
		}
		if err != nil {
			return Config{}, err
		}
	}
	return out, nil
}

func ParseSingleNode(data []byte) (*yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errAt("", "invalid_value", "配置为空")
		}
		return nil, yamlParseError(err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errAt("", "extra_document", "只允许一个配置文档")
	}
	if doc.Kind == yaml.DocumentNode {
		if len(doc.Content) == 0 {
			return nil, nil
		}
		return doc.Content[0], nil
	}
	return &doc, nil
}

func yamlParseError(err error) error {
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "already defined") || strings.Contains(msg, "duplicate") {
		return errAt("", "duplicate_key", "重复的键: %v", err)
	}
	return errAt("", "invalid_yaml", "配置解析失败: %v", err)
}

// DecodeConfig strictly decodes YAML or JSON, normalizes it and validates the
// full config graph. It returns the normalized Config.
func DecodeConfig(data []byte) (Config, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return Config{Enabled: true}, nil
	}
	node, err := ParseSingleNode(data)
	if err != nil {
		return Config{}, err
	}
	c, err := decodeConfigNode(node)
	if err != nil {
		return Config{}, err
	}
	e, err := Compile(c)
	if err != nil {
		return Config{}, err
	}
	return e.Config(), nil
}

func (c *Config) UnmarshalYAML(n *yaml.Node) error {
	v, err := decodeConfigNode(n)
	if err != nil {
		return err
	}
	*c = v
	return nil
}

func (c *Config) UnmarshalJSON(b []byte) error {
	node, err := ParseSingleNode(b)
	if err != nil {
		return err
	}
	v, err := decodeConfigNode(node)
	if err != nil {
		return err
	}
	*c = v
	return nil
}

func (g *Group) UnmarshalYAML(n *yaml.Node) error {
	v, err := decodeGroupNode(n, "")
	if err != nil {
		return err
	}
	*g = v
	return nil
}

func (g *Group) UnmarshalJSON(b []byte) error {
	node, err := ParseSingleNode(b)
	if err != nil {
		return err
	}
	v, err := decodeGroupNode(node, "")
	if err != nil {
		return err
	}
	*g = v
	return nil
}

func (m *Member) UnmarshalYAML(n *yaml.Node) error {
	v, err := decodeMemberNode(n, "")
	if err != nil {
		return err
	}
	*m = v
	return nil
}

func (m *Member) UnmarshalJSON(b []byte) error {
	node, err := ParseSingleNode(b)
	if err != nil {
		return err
	}
	v, err := decodeMemberNode(node, "")
	if err != nil {
		return err
	}
	*m = v
	return nil
}

func (r *Rule) UnmarshalYAML(n *yaml.Node) error {
	v, err := decodeRuleNode(n, "")
	if err != nil {
		return err
	}
	*r = v
	return nil
}

func (r *Rule) UnmarshalJSON(b []byte) error {
	node, err := ParseSingleNode(b)
	if err != nil {
		return err
	}
	v, err := decodeRuleNode(node, "")
	if err != nil {
		return err
	}
	*r = v
	return nil
}

func (w *TimeWindow) UnmarshalYAML(n *yaml.Node) error {
	v, err := decodeTimeWindowNode(n, "")
	if err != nil {
		return err
	}
	*w = *v
	return nil
}

func (w *TimeWindow) UnmarshalJSON(b []byte) error {
	node, err := ParseSingleNode(b)
	if err != nil {
		return err
	}
	v, err := decodeTimeWindowNode(node, "")
	if err != nil {
		return err
	}
	*w = *v
	return nil
}

func (c *Cond) UnmarshalYAML(n *yaml.Node) error {
	v, err := decodeCondNode(n, "")
	if err != nil {
		return err
	}
	*c = v
	return nil
}

func (c *Cond) UnmarshalJSON(b []byte) error {
	node, err := ParseSingleNode(b)
	if err != nil {
		return err
	}
	v, err := decodeCondNode(node, "")
	if err != nil {
		return err
	}
	*c = v
	return nil
}

const (
	MaxGroupDepth     = 8
	MaxIntent         = 200
	MaxClassifyPrompt = 4000
)

type compiledGroup struct {
	config      Group
	index       int
	path        string
	restriction AccountRestriction
}

type graphEdge struct {
	from  string
	to    string
	path  string
	short string
}

type issueAdder func(path, code, format string, args ...any)

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Compile validates and normalizes c into an immutable Engine.
func Compile(c Config) (*Engine, error) {
	e := &Engine{groups: map[string]*compiledGroup{}, round: map[string]int{}, weights: map[string]map[int]int{}}
	var issues []Issue
	add := func(path, code, format string, args ...any) {
		if len(issues) < 48 {
			issues = append(issues, Issue{Path: path, Code: code, Message: fmt.Sprintf(format, args...)})
		}
	}
	seenID := map[string]bool{}
	normalizedGroups := make([]Group, 0, len(c.Groups))
	var built []*compiledGroup
	for i := range c.Groups {
		base := fmt.Sprintf("groups[%d]", i)
		id := strings.TrimSpace(c.Groups[i].ID)
		idOK := true
		if id == "" || strings.Contains(id, "/") {
			add(base+".id", "invalid_group_id", "路由组 ID %q 无效（不能为空且不能包含 /）", c.Groups[i].ID)
			idOK = false
		} else if seenID[id] {
			add(base+".id", "duplicate_group", "重复的路由组 ID %q", id)
			idOK = false
		} else {
			seenID[id] = true
		}
		ng := normalizeGroupBody(c.Groups[i], id, base, add)
		normalizedGroups = append(normalizedGroups, ng)
		if idOK {
			cg := &compiledGroup{config: ng, index: i, path: base, restriction: restrictionFromAccounts(ng.Accounts)}
			e.groups[id] = cg
			e.order = append(e.order, id)
			built = append(built, cg)
		}
	}
	if len(issues) > 0 {
		return nil, &ConfigError{Issues: issues}
	}

	edges := map[string][]graphEdge{}
	var graphIssues []Issue
	gadd := func(path, code, format string, args ...any) {
		if len(graphIssues) < 48 {
			graphIssues = append(graphIssues, Issue{Path: path, Code: code, Message: fmt.Sprintf(format, args...)})
		}
	}
	addEdge := func(cg *compiledGroup, to, fieldPath, short string) {
		if _, ok := e.groups[to]; !ok {
			gadd(fieldPath, "unknown_group", "引用了不存在的路由组 group/%s", to)
			return
		}
		for _, ex := range edges[cg.config.ID] {
			if ex.to == to {
				return
			}
		}
		edges[cg.config.ID] = append(edges[cg.config.ID], graphEdge{from: cg.config.ID, to: to, path: fieldPath, short: short})
	}
	for _, cg := range built {
		g := cg.config
		base := cg.path
		for j, m := range g.Members {
			if m.Group != "" {
				addEdge(cg, m.Group, fmt.Sprintf("%s.members[%d].group", base, j), fmt.Sprintf(".members[%d]", j))
			}
		}
		if strings.HasPrefix(g.Classifier, "group/") {
			addEdge(cg, strings.TrimPrefix(g.Classifier, "group/"), base+".classifier", ".classifier")
		}
		for k, ref := range g.ClassifierMore {
			if strings.HasPrefix(ref, "group/") {
				addEdge(cg, strings.TrimPrefix(ref, "group/"), fmt.Sprintf("%s.classifierMore[%d]", base, k), fmt.Sprintf(".classifierMore[%d]", k))
			}
		}
		for j, r := range g.Rules {
			for k, ref := range r.Uses() {
				if !strings.HasPrefix(ref, "group/") {
					continue
				}
				field := "use"
				short := ".use"
				if k > 0 {
					field = fmt.Sprintf("more[%d]", k-1)
					short = fmt.Sprintf(".more[%d]", k-1)
				}
				addEdge(cg, strings.TrimPrefix(ref, "group/"), fmt.Sprintf("%s.rules[%d].%s", base, j, field), fmt.Sprintf(".rules[%d]%s", j, short))
			}
		}
		if strings.HasPrefix(g.Pick, "group/") {
			addEdge(cg, strings.TrimPrefix(g.Pick, "group/"), base+".pick", ".pick")
		}
		for _, key := range sortedKeys(g.GroupEfforts) {
			if strings.HasPrefix(key, "group/") {
				addEdge(cg, strings.TrimPrefix(key, "group/"), joinKey(base+".groupEfforts", key), joinKey(".groupEfforts", key))
			}
		}
	}
	if len(graphIssues) > 0 {
		return nil, &ConfigError{Issues: graphIssues}
	}

	color := map[string]int{}
	var stackIDs []string
	var stackEdges []graphEdge
	var cycleErr *Issue
	var dfs func(string) bool
	dfs = func(id string) bool {
		color[id] = 1
		for _, ed := range edges[id] {
			switch color[ed.to] {
			case 0:
				stackEdges = append(stackEdges, ed)
				stackIDs = append(stackIDs, ed.to)
				if dfs(ed.to) {
					return true
				}
				stackIDs = stackIDs[:len(stackIDs)-1]
				stackEdges = stackEdges[:len(stackEdges)-1]
			case 1:
				idx := -1
				for k, sid := range stackIDs {
					if sid == ed.to {
						idx = k
						break
					}
				}
				if idx >= 0 {
					cyc := append(append([]graphEdge(nil), stackEdges[idx:]...), ed)
					parts := make([]string, 0, len(cyc)+1)
					for _, ce := range cyc {
						parts = append(parts, "group/"+ce.from+ce.short)
					}
					parts = append(parts, "group/"+ed.to)
					msg := "路由组存在循环引用: " + strings.Join(parts, " → ")
					cycleErr = &Issue{Path: ed.path, Code: "group_cycle", Message: msg}
					return true
				}
			}
		}
		color[id] = 2
		return false
	}
	for _, id := range e.order {
		if color[id] != 0 {
			continue
		}
		stackIDs = []string{id}
		stackEdges = nil
		if dfs(id) {
			break
		}
	}
	if cycleErr != nil {
		return nil, &ConfigError{Issues: []Issue{*cycleErr}}
	}

	depth := map[string]int{}
	nextEdge := map[string]*graphEdge{}
	var calc func(string) int
	calc = func(id string) int {
		if d, ok := depth[id]; ok {
			return d
		}
		best := 0
		var be *graphEdge
		for i := range edges[id] {
			ed := edges[id][i]
			d := 1 + calc(ed.to)
			if d > best {
				best = d
				cp := ed
				be = &cp
			}
		}
		depth[id] = best
		if be != nil {
			nextEdge[id] = be
		}
		return best
	}
	for _, id := range e.order {
		d := calc(id)
		if d > MaxGroupDepth {
			parts := make([]string, 0, d+1)
			cur := id
			for k := 0; k < d; k++ {
				ed := nextEdge[cur]
				if ed == nil {
					break
				}
				parts = append(parts, "group/"+cur+ed.short)
				cur = ed.to
			}
			parts = append(parts, "group/"+cur)
			return nil, &ConfigError{Issues: []Issue{{
				Path:    fmt.Sprintf("groups[%d]", e.groups[id].index),
				Code:    "group_too_deep",
				Message: fmt.Sprintf("路由组嵌套超过 %d 层: %s", MaxGroupDepth, strings.Join(parts, " → ")),
			}}}
		}
	}

	e.config = Config{Enabled: c.Enabled, Priority: c.Priority, Groups: normalizedGroups}
	e.revision = canonicalRevision(e.config)
	return e, nil
}

func normalizeGroupBody(raw Group, id, base string, add issueAdder) Group {
	g := Group{ID: id}
	g.Name = strings.TrimSpace(raw.Name)
	g.Routing = strings.ToLower(strings.TrimSpace(raw.Routing))
	if g.Routing == "" {
		g.Routing = "order"
	}
	switch g.Routing {
	case "order", "rotate", "weight", "manual":
	default:
		add(base+".routing", "unsupported_strategy", "不支持的路由策略 %q", raw.Routing)
	}
	g.ClassifyPrompt = raw.ClassifyPrompt
	if len([]rune(g.ClassifyPrompt)) > MaxClassifyPrompt {
		add(base+".classifyPrompt", "invalid_value", "分类提示词最多 %d 个字符", MaxClassifyPrompt)
	}
	g.Affinity = strings.ToLower(strings.TrimSpace(raw.Affinity))
	switch g.Affinity {
	case "", "off", "turn", "session", "strict":
	default:
		add(base+".affinity", "invalid_value", "亲和性设置 %q 无效（仅支持 off/turn/session/strict）", raw.Affinity)
	}
	g.Effort = strings.ToLower(strings.TrimSpace(raw.Effort))
	switch g.Effort {
	case "", "auto":
	default:
		add(base+".effort", "invalid_value", "推理等级策略 %q 无效（仅支持 auto）", raw.Effort)
	}
	g.Disabled = raw.Disabled

	memberRefs := map[string]bool{}
	identSeen := map[string]bool{}
	for j, rawM := range raw.Members {
		p := fmt.Sprintf("%s.members[%d]", base, j)
		m := rawM
		m.Model = strings.TrimSpace(m.Model)
		m.Provider = strings.TrimSpace(m.Provider)
		m.AuthID = strings.TrimSpace(m.AuthID)
		m.Group = strings.TrimSpace(m.Group)
		if m.Group == "" && strings.HasPrefix(m.Model, "group/") {
			if m.Provider != "" || m.AuthID != "" {
				add(p+".model", "group_binding", "路由组成员不能同时绑定供应商或账号")
			}
			id2 := strings.TrimSpace(strings.TrimPrefix(m.Model, "group/"))
			if id2 == "" || strings.Contains(id2, "/") {
				add(p+".model", "invalid_value", "路由组引用 %q 无效", m.Model)
			}
			m.Group, m.Model = id2, ""
		}
		if m.Model != "" && m.Group != "" {
			add(p, "invalid_value", "成员只能指定 model 或 group 之一")
		}
		if m.Model == "" && m.Group == "" {
			add(p, "invalid_value", "成员需要 model 或 group")
			continue
		}
		if m.Group != "" {
			if strings.Contains(m.Group, "/") {
				add(p+".group", "invalid_value", "路由组引用 %q 无效", m.Group)
			}
			if m.Provider != "" {
				add(p+".provider", "group_binding", "路由组成员不能绑定供应商或账号")
			}
			if m.AuthID != "" {
				add(p+".auth_id", "group_binding", "路由组成员不能绑定供应商或账号")
			}
			if hasFixedEffortSuffix(m.Group) {
				add(p+".group", "unsupported_field", "不支持在成员名中固定推理等级")
			}
		} else {
			if hasFixedEffortSuffix(m.Model) {
				add(p+".model", "unsupported_field", "不支持在成员名中固定推理等级")
			}
			if m.AuthID != "" && m.Provider == "" {
				add(p+".auth_id", "invalid_value", "绑定账号必须指定 provider")
			}
		}
		if m.Weight < 0 {
			add(p+".weight", "invalid_value", "权重不能为负数")
		}
		key := "leaf\x00" + m.Model + "\x00" + m.Provider + "\x00" + m.AuthID
		if m.Group != "" {
			key = "group\x00" + m.Group + "\x00\x00"
		}
		if identSeen[key] {
			add(p, "duplicate_member", "重复的成员目标 %q", m.Ref())
		} else {
			identSeen[key] = true
		}
		if ref := m.Ref(); ref != "" {
			memberRefs[ref] = true
		}
		g.Members = append(g.Members, m)
	}

	g.Classifier = strings.TrimSpace(raw.Classifier)
	if g.Classifier != "" && strings.HasPrefix(g.Classifier, "group/") {
		gid := strings.TrimSpace(strings.TrimPrefix(g.Classifier, "group/"))
		if gid == "" || strings.Contains(gid, "/") {
			add(base+".classifier", "invalid_value", "分类器组引用 %q 无效", raw.Classifier)
		}
	}
	seenRef := map[string]bool{}
	if g.Classifier != "" {
		seenRef[g.Classifier] = true
	}
	for k, rm := range raw.ClassifierMore {
		p := fmt.Sprintf("%s.classifierMore[%d]", base, k)
		ref := strings.TrimSpace(rm)
		if ref == "" {
			add(p, "invalid_value", "分类器引用不能为空")
			continue
		}
		if strings.HasPrefix(ref, "group/") {
			gid := strings.TrimSpace(strings.TrimPrefix(ref, "group/"))
			if gid == "" || strings.Contains(gid, "/") {
				add(p, "invalid_value", "分类器组引用 %q 无效", ref)
			}
		}
		if seenRef[ref] {
			continue
		}
		seenRef[ref] = true
		g.ClassifierMore = append(g.ClassifierMore, ref)
	}
	if len(g.ClassifierMore) > 0 && g.Classifier == "" {
		add(base+".classifierMore", "missing_classifier", "后备分类器需要主分类器")
	}
	if len(g.ClassifierMore) == 0 {
		g.ClassifierMore = nil
	}

	hasIntentRule := false
	for j, rawR := range raw.Rules {
		p := fmt.Sprintf("%s.rules[%d]", base, j)
		r := normalizeRule(rawR, p, memberRefs, add)
		if r.Intent != "" {
			hasIntentRule = true
		}
		if r.Pause {
			if len(r.More) > 0 {
				add(p+".more", "invalid_value", "暂停规则只能指定一个成员")
			}
			if r.UseEffort != "" {
				add(p+".useEffort", "invalid_value", "暂停规则不能设置 useEffort")
			}
			if r.Tokens > 0 {
				add(p+".tokens", "invalid_value", "暂停规则不支持 tokens 条件")
			}
			if r.Images {
				add(p+".images", "invalid_value", "暂停规则不支持 images 条件")
			}
			if r.Effort != "" {
				add(p+".effort", "invalid_value", "暂停规则不支持 effort 条件")
			}
			if r.Intent != "" {
				add(p+".intent", "invalid_value", "暂停规则不支持 intent")
			}
			for k, c := range r.Where {
				if c.Field != "agent" {
					add(fmt.Sprintf("%s.where[%d].field", p, k), "invalid_value", "暂停规则只支持 time、agent 与 folders 条件")
				}
			}
			if r.Time == nil && len(r.Agents) == 0 && len(r.Folders) == 0 && len(r.ExceptFolders) == 0 && len(r.Where) == 0 && r.After == nil {
				add(p, "invalid_value", "暂停规则需要 time、after、agent、folders 或 exceptFolders 条件")
			}
		}
		g.Rules = append(g.Rules, r)
	}
	if hasIntentRule && g.Classifier == "" {
		add(base+".classifier", "missing_classifier", "意图规则需要配置分类器")
	}
	if g.Effort == "auto" && g.Classifier == "" {
		add(base+".classifier", "missing_classifier", "effort:auto 需要配置分类器")
	}

	g.Pick = strings.TrimSpace(raw.Pick)
	if g.Pick != "" && !memberRefs[g.Pick] {
		add(base+".pick", "not_member", "手动选择目标 %q 不是该组成员", raw.Pick)
	}
	if g.Routing == "manual" && len(g.Members) == 0 {
		add(base+".members", "missing_field", "手动路由需要显式成员")
	}
	if len(g.Members) == 0 && len(raw.Match) == 0 {
		add(base+".members", "missing_field", "路由组需要成员或匹配模式")
	}

	seenPat := map[string]bool{}
	for k, rawP := range raw.Match {
		p := fmt.Sprintf("%s.match[%d]", base, k)
		pat := strings.TrimSpace(rawP)
		if pat == "" {
			add(p, "invalid_value", "match 模式不能为空")
			continue
		}
		if _, code, msg := validatePattern(pat); msg != "" {
			add(p, code, "%s", msg)
			continue
		}
		if !seenPat[pat] {
			seenPat[pat] = true
			g.Match = append(g.Match, pat)
		}
	}
	if len(g.Match) == 0 {
		g.Match = nil
	}

	seenAcc := map[string]bool{}
	for k, rawA := range raw.Accounts {
		p := fmt.Sprintf("%s.accounts[%d]", base, k)
		a := strings.TrimSpace(rawA)
		if a == "" {
			add(p, "invalid_value", "账号限制项不能为空")
			continue
		}
		prov, auth, ok := ParseAccountEntry(a)
		if !ok {
			add(p, "invalid_value", "账号限制必须为 provider/authID，收到 %q", rawA)
			continue
		}
		canon := prov + "/" + auth
		if !seenAcc[canon] {
			seenAcc[canon] = true
			g.Accounts = append(g.Accounts, canon)
		}
	}
	if len(g.Accounts) == 0 {
		g.Accounts = nil
	}

	if raw.EffortMaps != nil {
		out := map[string]map[string]string{}
		for _, rk := range sortedKeys(raw.EffortMaps) {
			key := strings.TrimSpace(rk)
			p := joinKey(base+".effortMaps", key)
			foundLeaf := false
			for _, m := range g.Members {
				if m.Group == "" && m.Model == key {
					foundLeaf = true
					break
				}
			}
			if !foundLeaf {
				add(p, "not_member", "effortMaps 只能映射组内具体模型成员 %q", rk)
				continue
			}
			inner := raw.EffortMaps[rk]
			if inner == nil {
				continue
			}
			norm := map[string]string{}
			for _, from := range sortedKeys(inner) {
				f := strings.ToLower(strings.TrimSpace(from))
				to := strings.ToLower(strings.TrimSpace(inner[from]))
				fp := joinKey(p, from)
				if !isEffortLevel(f) {
					add(fp, "invalid_value", "effortMaps 的来源等级 %q 无效", from)
					continue
				}
				if !isEffortLevel(to) {
					add(fp, "invalid_value", "effortMaps 的目标等级 %q 无效", inner[from])
					continue
				}
				norm[f] = to
			}
			if len(norm) > 0 {
				out[key] = norm
			}
		}
		if len(out) == 0 {
			out = nil
		}
		g.EffortMaps = out
	}
	if raw.GroupEfforts != nil {
		out := map[string]string{}
		for _, rk := range sortedKeys(raw.GroupEfforts) {
			key := strings.TrimSpace(rk)
			p := joinKey(base+".groupEfforts", key)
			id2 := strings.TrimPrefix(key, "group/")
			if !strings.HasPrefix(key, "group/") || id2 == "" || strings.Contains(id2, "/") {
				add(p, "not_member", "groupEfforts 只能指定组内子组成员 %q", rk)
				continue
			}
			found := false
			for _, m := range g.Members {
				if m.Group == id2 {
					found = true
					break
				}
			}
			if !found {
				add(p, "not_member", "groupEfforts 目标 %q 不是该组成员", key)
				continue
			}
			lvl := strings.ToLower(strings.TrimSpace(raw.GroupEfforts[rk]))
			if !isEffortLevel(lvl) {
				add(p, "invalid_value", "groupEfforts 等级 %q 无效", raw.GroupEfforts[rk])
				continue
			}
			out[key] = lvl
		}
		if len(out) == 0 {
			out = nil
		}
		g.GroupEfforts = out
	}
	return g
}

func normalizeRule(raw Rule, p string, memberRefs map[string]bool, add issueAdder) Rule {
	var r Rule
	r.Intent = strings.Join(strings.Fields(raw.Intent), " ")
	if len([]rune(r.Intent)) > MaxIntent {
		add(p+".intent", "invalid_value", "意图最多 %d 个字符", MaxIntent)
	}
	r.Use = strings.TrimSpace(raw.Use)
	if r.Use == "" {
		add(p+".use", "invalid_value", "缺少 use 目标")
	}
	seenMore := map[string]bool{}
	if r.Use != "" {
		seenMore[r.Use] = true
	}
	for k, m := range raw.More {
		ref := strings.TrimSpace(m)
		if ref == "" {
			add(fmt.Sprintf("%s.more[%d]", p, k), "invalid_value", "more 目标不能为空")
			continue
		}
		if seenMore[ref] {
			continue
		}
		seenMore[ref] = true
		r.More = append(r.More, ref)
	}
	if len(r.More) == 0 {
		r.More = nil
	}
	if r.Use != "" && !memberRefs[r.Use] {
		add(p+".use", "not_member", "规则目标 %q 不是该组成员", r.Use)
	}
	for k, ref := range r.More {
		if !memberRefs[ref] {
			add(fmt.Sprintf("%s.more[%d]", p, k), "not_member", "规则目标 %q 不是该组成员", ref)
		}
	}
	r.UseEffort = strings.ToLower(strings.TrimSpace(raw.UseEffort))
	if r.UseEffort != "" && !isEffortLevel(r.UseEffort) {
		add(p+".useEffort", "invalid_value", "useEffort 必须是 low/medium/high/xhigh/max 之一，收到 %q", raw.UseEffort)
	}
	r.Tokens = raw.Tokens
	if r.Tokens < 0 {
		add(p+".tokens", "invalid_value", "tokens 不能为负数")
		r.Tokens = 0
	}
	r.Images = raw.Images
	r.Effort = strings.ToLower(strings.TrimSpace(raw.Effort))
	if r.Effort != "" && r.Effort != "on" && !isEffortLevel(r.Effort) {
		add(p+".effort", "invalid_value", "effort 必须是 on 或 low/medium/high/xhigh/max 之一，收到 %q", raw.Effort)
	}
	seenA := map[string]bool{}
	for k, a := range raw.Agents {
		v := strings.ToLower(strings.TrimSpace(a))
		if v == "" {
			add(fmt.Sprintf("%s.agents[%d]", p, k), "invalid_value", "agents 项不能为空")
			continue
		}
		if !seenA[v] {
			seenA[v] = true
			r.Agents = append(r.Agents, v)
		}
	}
	if len(r.Agents) == 0 {
		r.Agents = nil
	}
	if raw.Time != nil {
		r.Time = normalizeTimeWindow(raw.Time, p+".time", add)
	}
	r.Folders = normalizeFolders(raw.Folders, p+".folders", add)
	r.ExceptFolders = normalizeFolders(raw.ExceptFolders, p+".exceptFolders", add)
	for k, c := range raw.Where {
		r.Where = append(r.Where, normalizeCond(c, fmt.Sprintf("%s.where[%d]", p, k), add))
	}
	if len(r.Where) == 0 {
		r.Where = nil
	}
	r.Pause = raw.Pause
	if raw.After != nil {
		a := *raw.After
		r.After = &a
		if !raw.Pause {
			add(p+".after", "invalid_value", "after 只能用于暂停规则（pause: true）")
		}
		if a.Tokens < 1 || a.Tokens > MaxPauseAfterTokens {
			add(p+".after.tokens", "invalid_value", "token 限额必须在 1 到 %d 之间，收到 %d", MaxPauseAfterTokens, a.Tokens)
		}
	}
	if !r.Pause {
		has := r.Intent != "" || r.Tokens > 0 || r.Images || r.Effort != "" || len(r.Agents) > 0 || r.Time != nil || len(r.Folders) > 0 || len(r.ExceptFolders) > 0 || len(r.Where) > 0
		if !has {
			add(p, "missing_condition", "规则至少需要一个条件")
		}
	}
	return r
}

func normalizeTimeWindow(raw *TimeWindow, p string, add issueAdder) *TimeWindow {
	w := &TimeWindow{From: strings.TrimSpace(raw.From), To: strings.TrimSpace(raw.To), Zone: strings.TrimSpace(raw.Zone)}
	if f, ok := clockMinutes(w.From); !ok {
		add(p+".from", "invalid_value", "时间 %q 不是 HH:MM 格式", raw.From)
	} else {
		w.From = fmt.Sprintf("%02d:%02d", f/60, f%60)
	}
	if t, ok := clockMinutes(w.To); !ok {
		add(p+".to", "invalid_value", "时间 %q 不是 HH:MM 格式", raw.To)
	} else {
		w.To = fmt.Sprintf("%02d:%02d", t/60, t%60)
	}
	seen := map[string]bool{}
	for k, d := range raw.Days {
		short, ok := parseDayName(d)
		if !ok {
			add(fmt.Sprintf("%s.days[%d]", p, k), "invalid_value", "%q 不是星期几（mon…sun）", d)
			continue
		}
		seen[short] = true
	}
	for _, d := range dayOrder {
		if seen[d] {
			w.Days = append(w.Days, d)
		}
	}
	if w.Zone != "" {
		if _, err := time.LoadLocation(w.Zone); err != nil {
			add(p+".zone", "invalid_value", "时区 %q 不是有效的 IANA 时区", w.Zone)
		}
	}
	return w
}

func normalizeFolders(in []string, p string, add issueAdder) []string {
	if len(in) == 0 {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for k, raw := range in {
		fp := fmt.Sprintf("%s[%d]", p, k)
		c, ok := cleanFolderInput(raw)
		if !ok || folderKey(c) == "" {
			add(fp, "invalid_value", "目录 %q 不是完整路径（如 /work、~/work、C:\\work）", raw)
			continue
		}
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func normalizeCond(c Cond, p string, add issueAdder) Cond {
	out := Cond{
		Field: strings.ToLower(strings.TrimSpace(c.Field)),
		Op:    strings.ToLower(strings.TrimSpace(c.Op)),
		Value: strings.TrimSpace(c.Value),
	}
	ops, ok := condOps[out.Field]
	if !ok {
		if condKnownUnsupported[out.Field] {
			add(p+".field", "unsupported_condition", "本轮不支持条件字段 %q", out.Field)
		} else {
			add(p+".field", "unsupported_condition", "未知条件字段 %q", out.Field)
		}
		return out
	}
	if !containsString(ops, out.Op) {
		add(p+".op", "unsupported_condition", "条件字段 %q 不支持操作符 %q", out.Field, out.Op)
		return out
	}
	switch out.Field {
	case "tokens":
		if !isPositiveDecimal(out.Value) {
			add(p+".value", "invalid_value", "tokens 条件值必须是十进制正整数，收到 %q", out.Value)
		} else if n, err := strconv.Atoi(out.Value); err == nil {
			out.Value = strconv.Itoa(n)
		}
	case "effort":
		v := strings.ToLower(out.Value)
		if out.Op == "gte" || out.Op == "lte" {
			if !isEffortLevel(v) {
				add(p+".value", "invalid_value", "effort %s 条件值必须是 low/medium/high/xhigh/max 之一，收到 %q", out.Op, out.Value)
			}
		} else if v != "off" && v != "on" && !isEffortLevel(v) {
			add(p+".value", "invalid_value", "effort 条件值必须是 off/on 或等级之一，收到 %q", out.Value)
		}
		out.Value = v
	case "agent":
		parts := strings.FieldsFunc(out.Value, func(r rune) bool { return r == ',' || r == '|' || r == ' ' || r == '\t' })
		seen := map[string]bool{}
		var vs []string
		for _, a := range parts {
			a = strings.ToLower(strings.TrimSpace(a))
			if a == "" || seen[a] {
				continue
			}
			seen[a] = true
			vs = append(vs, a)
		}
		if len(vs) == 0 {
			add(p+".value", "invalid_value", "agent 条件必须列出代理")
		} else {
			out.Value = strings.Join(vs, ",")
		}
	case "message", "system", "last":
		v := strings.TrimSpace(out.Value)
		if v == "" {
			add(p+".value", "invalid_value", "%s 条件需要要查找的文本", out.Field)
		}
		if len([]rune(v)) > MaxCondText {
			add(p+".value", "invalid_value", "%s 条件文本最多 %d 个字符", out.Field, MaxCondText)
		}
		if out.Op == "matches" {
			body := v
			if len(body) > 2 && body[0] == '/' && body[len(body)-1] == '/' {
				body = body[1 : len(body)-1]
			}
			if strings.TrimSpace(body) == "" {
				add(p+".value", "invalid_pattern", "matches 的正则不能为空")
			} else if _, err := compileCondRegexp(body); err != nil {
				add(p+".value", "invalid_pattern", "matches 不是有效的 RE2 正则: %v", err)
			}
			out.Value = body
		} else {
			out.Value = v
		}
	}
	return out
}

func containsString(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}
