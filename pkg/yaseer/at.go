package seer

import (
	"bytes"
	"errors"
	"io"
	"strconv"

	"gopkg.in/yaml.v3"
)

// At is the path, below what the query reaches, of the value written at a line and
// column of its document, counting both from one. A position on a key, its value or a
// line indented under the key is that key's; a position on a line indented no deeper
// than a key is the mapping holding it, where a new key goes. A line is judged by its
// indentation, a blank one by the column. It is nil when the query reaches no
// document, and empty when the position is the reached value's own.
//
// A document that does not parse answers from the lines before its break that do, so
// a line being typed is placed as the key it will be.
func (n *Query) At(line, column int) []string {
	n.seer.lock.Lock()
	defer n.seer.lock.Unlock()
	p := position{line, column}
	_, doc, err := n.resolve(false)
	var bad *YAMLError
	if errors.As(err, &bad) {
		return n.atBroken(bad, p)
	}
	if err != nil || doc == nil || doc.this == nil {
		return nil
	}
	return within(content(doc.this), p, marginsOf(n.seer.source[doc.filePath]), []string{})
}

// atBroken places p in a document that does not parse, when the query reaches that
// document itself.
func (n *Query) atBroken(bad *YAMLError, p position) []string {
	if n.parent == nil {
		return nil
	}
	if _, _, err := n.parent.resolve(false); err != nil {
		return nil
	}
	body, err := n.seer.fs.ReadFile(bad.FilePath)
	if err != nil {
		return nil
	}
	node := parsedPrefix(body, bad.Line)
	if node == nil {
		return []string{}
	}
	return within(content(node), p, marginsOf(body), []string{})
}

// parsedPrefix is the longest run of body's lines before line that parses, nil when
// none holds anything.
func parsedPrefix(body []byte, line int) *yaml.Node {
	lines := bytes.SplitAfter(body, []byte("\n"))
	k := len(lines) - 1
	if line > 0 && line-1 < k {
		k = line - 1
	}
	for ; k > 0; k-- {
		var node yaml.Node
		err := yaml.NewDecoder(bytes.NewReader(bytes.Join(lines[:k], nil))).Decode(&node)
		if err == nil && node.Kind != 0 {
			return &node
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
	}
	return nil
}

// content is the value a document holds, or node itself.
func content(node *yaml.Node) *yaml.Node {
	if node.Kind == yaml.DocumentNode && len(node.Content) == 1 {
		return node.Content[0]
	}
	return node
}

// margins is the column each line's text starts at, counting from one, zero for a
// blank line.
type margins []int

func marginsOf(src []byte) margins {
	lines := bytes.Split(src, []byte("\n"))
	m := make(margins, len(lines))
	for i, text := range lines {
		trimmed := bytes.TrimLeft(text, " ")
		if len(bytes.TrimSpace(trimmed)) > 0 {
			m[i] = len(text) - len(trimmed) + 1
		}
	}
	return m
}

// column is where p's line starts its text, or p's own column on a blank line.
func (m margins) column(p position) int {
	if p.line >= 1 && p.line <= len(m) && m[p.line-1] > 0 {
		return m[p.line-1]
	}
	return p.column
}

type position struct{ line, column int }

func (p position) before(q position) bool {
	return p.line < q.line || p.line == q.line && p.column < q.column
}

func startOf(n *yaml.Node) position { return position{n.Line, n.Column} }

// within walks down from node to the value holding p, appending each key or index.
func within(node *yaml.Node, p position, m margins, path []string) []string {
	for node.Kind == yaml.AliasNode && node.Alias != nil {
		node = node.Alias
	}
	switch node.Kind {
	case yaml.DocumentNode:
		return path
	case yaml.MappingNode:
		at := -1
		for i := 0; i+1 < len(node.Content); i += 2 {
			if p.before(startOf(node.Content[i])) {
				break
			}
			at = i
		}
		if at < 0 {
			return path
		}
		key, value := node.Content[at], node.Content[at+1]
		if !holds(node, key, value, p, m) {
			return path
		}
		return enter(value, p, m, append(path, key.Value))
	case yaml.SequenceNode:
		at := -1
		for i, el := range node.Content {
			if p.before(startOf(el)) {
				break
			}
			at = i
		}
		if at < 0 {
			return path
		}
		el := node.Content[at]
		if node.Style&yaml.FlowStyle == 0 && p.line > el.Line && m.column(p) < el.Column {
			return path
		}
		return within(el, p, m, append(path, strconv.Itoa(at)))
	}
	return path
}

// holds says whether p, at or after key, is still key's: on key's line, or on a later
// line indented deeper than key in a block mapping, under a value that goes on below
// the key or is not written yet.
func holds(mapping, key, value *yaml.Node, p position, m margins) bool {
	if p.line == key.Line || mapping.Style&yaml.FlowStyle != 0 {
		return true
	}
	if m.column(p) <= key.Column {
		return false
	}
	if value.Kind != yaml.ScalarNode || value.Line != key.Line {
		return true
	}
	return value.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0 || value.Tag == "!!null" && value.Value == ""
}

// enter goes into a key's value when p is inside it, rather than on the key.
func enter(value *yaml.Node, p position, m margins, path []string) []string {
	if p.before(startOf(value)) {
		return path
	}
	return within(value, p, m, path)
}
