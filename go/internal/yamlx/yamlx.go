// Package yamlx builds and edits YAML node trees while keeping comments,
// and writes them in the repository's style (2-space indent, sequences
// indented under their key, no line wrapping).
package yamlx

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Pair is a key/value pair for Map.
type Pair struct {
	Key   string
	Value any
	// Comment is written after the key ("# " is added).
	Comment string
	// Head is written on its own line(s) above the key ("# " is added).
	Head string
}

// KV is shorthand for a Pair without comments.
func KV(key string, value any) Pair { return Pair{Key: key, Value: value} }

// Map builds a mapping node from pairs, keeping their order.
func Map(pairs ...Pair) *yaml.Node {
	n := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	for _, p := range pairs {
		k := Str(p.Key)
		if p.Comment != "" {
			k.LineComment = "# " + p.Comment
		}
		if p.Head != "" {
			k.HeadComment = "# " + p.Head
		}
		n.Content = append(n.Content, k, Node(p.Value))
	}
	return n
}

// Seq builds a sequence node.
func Seq(items ...any) *yaml.Node {
	n := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	for _, it := range items {
		n.Content = append(n.Content, Node(it))
	}
	return n
}

// Strs builds a sequence of strings.
func Strs(items ...string) *yaml.Node {
	n := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	for _, it := range items {
		n.Content = append(n.Content, Str(it))
	}
	return n
}

// Str builds a string scalar.
func Str(s string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s}
}

// Literal builds a string scalar in literal block style (|).
func Literal(s string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s, Style: yaml.LiteralStyle}
}

// EmptyMap is {}.
func EmptyMap() *yaml.Node {
	return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Style: yaml.FlowStyle}
}

// Node converts a Go value to a node. Supported: *yaml.Node, string, bool,
// int, int64, float64, []string, []any.
func Node(v any) *yaml.Node {
	switch x := v.(type) {
	case *yaml.Node:
		return x
	case string:
		return Str(x)
	case bool:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(x)}
	case int:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(x)}
	case int64:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.FormatInt(x, 10)}
	case float64:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!float", Value: strconv.FormatFloat(x, 'f', -1, 64)}
	case []string:
		return Strs(x...)
	case []any:
		return Seq(x...)
	default:
		panic(fmt.Sprintf("yamlx.Node: unsupported type %T", v))
	}
}

// blankMark stands in for a blank line while a file is edited: the YAML
// library drops blank lines but keeps comments.
const blankMark = "#\u00a7blank"

var blockScalarRe = regexp.MustCompile(`(^|:|-)\s*[|>][0-9+-]*\s*(#.*)?$`)

func indentOf(line string) int { return len(line) - len(strings.TrimLeft(line, " ")) }

// openQuote returns the quote character of a flow scalar that starts on
// line and does not end there ('\” or '"'), or 0.
func openQuote(line string) byte {
	t := strings.TrimSpace(line)
	if strings.HasPrefix(t, "#") {
		return 0
	}
	// The value starts after "key: " or "- ".
	for {
		switch {
		case strings.HasPrefix(t, "- "):
			t = strings.TrimSpace(t[2:])
			continue
		case !strings.HasPrefix(t, "'") && !strings.HasPrefix(t, "\""):
			if i := strings.Index(t, ": "); i >= 0 {
				t = strings.TrimSpace(t[i+2:])
				continue
			}
		}
		break
	}
	if t == "" || (t[0] != '\'' && t[0] != '"') {
		return 0
	}
	if closesQuote(t[1:], t[0]) {
		return 0
	}
	return t[0]
}

// closesQuote reports whether s contains the end of a q-quoted scalar.
func closesQuote(s string, q byte) bool {
	for i := 0; i < len(s); i++ {
		switch {
		case q == '"' && s[i] == '\\':
			i++
		case s[i] == q && q == '\'' && i+1 < len(s) && s[i+1] == '\'':
			i++
		case s[i] == q:
			return true
		}
	}
	return false
}

// markBlankLines replaces blank lines outside block and multi-line
// quoted scalars with a comment at the indentation of the next line.
func markBlankLines(text string) string {
	lines := strings.Split(text, "\n")
	block := -1    // indentation of the line opening a block scalar
	var quote byte // quote of an open multi-line flow scalar
	keepTrailing := false
	for i, line := range lines {
		blank := strings.TrimSpace(line) == ""
		if quote != 0 {
			if !blank && closesQuote(line, quote) {
				quote = 0
			}
			continue
		}
		if block >= 0 {
			if blank || indentOf(line) > block {
				continue
			}
			block = -1
			// Blank lines at the end of a clipped/stripped block scalar
			// are not part of its value.
			for j := i - 1; j >= 0 && strings.TrimSpace(lines[j]) == "" && !keepTrailing; j-- {
				lines[j] = strings.Repeat(" ", indentOf(line)) + blankMark
			}
		}
		if blank {
			next := ""
			for _, l := range lines[i+1:] {
				if strings.TrimSpace(l) != "" {
					next = l
					break
				}
			}
			if next != "" {
				lines[i] = strings.Repeat(" ", indentOf(next)) + blankMark
			}
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if m := blockScalarRe.FindString(line); m != "" {
			block = indentOf(line)
			keepTrailing = strings.Contains(m, "+")
			continue
		}
		quote = openQuote(line)
	}
	return strings.Join(lines, "\n")
}

// hasMark reports whether a blank-line marker ended up inside a value.
func hasMark(n *yaml.Node) bool {
	if n.Kind == yaml.ScalarNode && strings.Contains(n.Value, blankMark) {
		return true
	}
	for _, c := range n.Content {
		if hasMark(c) {
			return true
		}
	}
	return false
}

// restoreBlankLines turns the markers back into blank lines.
func restoreBlankLines(text string) string {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if strings.TrimSpace(l) == blankMark {
			lines[i] = ""
		}
	}
	return strings.Join(lines, "\n")
}

// Load parses a YAML file into a document node.
func Load(path string) (*yaml.Node, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(markBlankLines(string(data))), &doc); err != nil || hasMark(&doc) {
		// Unusual layout: parse as is (blank lines are not kept).
		doc = yaml.Node{}
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || !SingleDocument(data) {
		// Rewriting would drop every document after the first.
		return nil, fmt.Errorf("%s: expected a single YAML document", path)
	}
	return &doc, nil
}

// SingleDocument reports whether data holds at most one YAML document.
func SingleDocument(data []byte) bool {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var n yaml.Node
	if err := dec.Decode(&n); err != nil {
		return errors.Is(err, io.EOF)
	}
	return errors.Is(dec.Decode(&n), io.EOF)
}

// Root returns the top-level node of a document.
func Root(doc *yaml.Node) *yaml.Node {
	if doc.Kind == yaml.DocumentNode {
		return doc.Content[0]
	}
	return doc
}

// lineMark tags end-of-line comments while encoding, so they can be
// moved to two spaces after the content (yamllint's default) afterwards
// without touching a " #" inside a quoted string.
const lineMark = "#\u00a7o11yctl\u00a7"

func markLineComments(n *yaml.Node, restore bool) {
	if n == nil {
		return
	}
	if n.LineComment != "" {
		if restore {
			n.LineComment = "#" + strings.TrimPrefix(n.LineComment, lineMark)
		} else if !strings.HasPrefix(n.LineComment, lineMark) {
			n.LineComment = lineMark + strings.TrimPrefix(n.LineComment, "#")
		}
	}
	for _, c := range n.Content {
		markLineComments(c, restore)
	}
}

// Encode renders a node in the repository's style.
func Encode(n *yaml.Node) ([]byte, error) {
	markLineComments(n, false)
	defer markLineComments(n, true)
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(n); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	out := restoreBlankLines(buf.String())
	out = strings.ReplaceAll(out, " "+lineMark, "  #")
	out = strings.ReplaceAll(out, lineMark, "#")
	return []byte(out), nil
}

// WriteFile writes header followed by the encoded node.
func WriteFile(path, header string, n *yaml.Node) error {
	data, err := Encode(n)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return os.WriteFile(path, append([]byte(header), data...), 0o644)
}

// Get returns the value of key in mapping m, or nil.
func Get(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// Path follows keys from m; it returns an error naming the missing key.
func Path(m *yaml.Node, keys ...string) (*yaml.Node, error) {
	cur := m
	for i, k := range keys {
		next := Get(cur, k)
		if next == nil {
			return nil, fmt.Errorf("key %q not found", strings.Join(keys[:i+1], "."))
		}
		cur = next
	}
	return cur, nil
}

// Set replaces the value of key in mapping m (keeping the key's comments)
// or appends the pair.
func Set(m *yaml.Node, key string, value *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			old := m.Content[i+1]
			if value.HeadComment == "" {
				value.HeadComment = old.HeadComment
			}
			if value.LineComment == "" {
				value.LineComment = old.LineComment
			}
			if value.FootComment == "" {
				value.FootComment = old.FootComment
			}
			m.Content[i+1] = value
			return
		}
	}
	k := Str(key)
	if head, ok := pendingHead[m]; ok {
		k.HeadComment = head
		delete(pendingHead, m)
	}
	m.Content = append(m.Content, k, value)
}

// pendingHead keeps the comment above the first key Delete removed from
// a mapping (typically a blank line), for the next key Set appends - so
// regenerated entries keep their separation.
var pendingHead = map[*yaml.Node]string{}

// Delete removes the keys for which drop returns true.
func Delete(m *yaml.Node, drop func(key string) bool) {
	out := m.Content[:0]
	for i := 0; i+1 < len(m.Content); i += 2 {
		if !drop(m.Content[i].Value) {
			out = append(out, m.Content[i], m.Content[i+1])
			continue
		}
		if _, ok := pendingHead[m]; !ok && m.Content[i].HeadComment != "" {
			pendingHead[m] = m.Content[i].HeadComment
		}
	}
	m.Content = out
}

// Keys returns the keys of mapping m in order.
func Keys(m *yaml.Node) []string {
	var keys []string
	for i := 0; i+1 < len(m.Content); i += 2 {
		keys = append(keys, m.Content[i].Value)
	}
	return keys
}

// SetString replaces a scalar's value, keeping its style and comments.
func SetString(n *yaml.Node, value string) {
	n.Value = value
	n.Tag = "!!str"
	n.Kind = yaml.ScalarNode
}

// StringValues returns the values of a sequence of scalars.
func StringValues(seq *yaml.Node) []string {
	if seq == nil {
		return nil
	}
	out := make([]string, 0, len(seq.Content))
	for _, c := range seq.Content {
		out = append(out, c.Value)
	}
	return out
}
