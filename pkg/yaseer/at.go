package seer

import (
	"strconv"

	"gopkg.in/yaml.v3"
)

// At is the path, below what the query reaches, of the value written at a line and
// column of its document, counting both from one. A position on a key, its value or a
// line indented under the key is that key's; a position on a line of its own, indented
// no deeper than a key, is the mapping holding it. It is nil when the query reaches no
// document, and empty when the position is the reached value's own.
func (n *Query) At(line, column int) []string {
	n.seer.lock.Lock()
	defer n.seer.lock.Unlock()
	_, doc, err := n.resolve(false)
	if err != nil || doc == nil || doc.this == nil {
		return nil
	}
	node := doc.this
	if node.Kind == yaml.DocumentNode {
		if len(node.Content) != 1 {
			return []string{}
		}
		node = node.Content[0]
	}
	return within(node, position{line, column}, []string{})
}

type position struct{ line, column int }

func (p position) before(q position) bool {
	return p.line < q.line || p.line == q.line && p.column < q.column
}

func startOf(n *yaml.Node) position { return position{n.Line, n.Column} }

// within walks down from node to the value holding p, appending each key or index.
func within(node *yaml.Node, p position, path []string) []string {
	for node.Kind == yaml.AliasNode && node.Alias != nil {
		node = node.Alias
	}
	switch node.Kind {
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
		if !holds(node, key, value, p) {
			return path
		}
		return enter(value, p, append(path, key.Value))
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
		if node.Style&yaml.FlowStyle == 0 && p.line > el.Line && p.column < el.Column {
			return path
		}
		return within(el, p, append(path, strconv.Itoa(at)))
	}
	return path
}

// holds says whether p, at or after key, is still key's: on key's line, or on a later
// line indented deeper than key in a block mapping.
func holds(mapping, key, value *yaml.Node, p position) bool {
	if p.line == key.Line || mapping.Style&yaml.FlowStyle != 0 {
		return true
	}
	if p.column <= key.Column {
		return false
	}
	return value.Kind != yaml.ScalarNode || value.Line != key.Line || value.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0
}

// enter goes into a key's value when p is inside it, rather than on the key.
func enter(value *yaml.Node, p position, path []string) []string {
	if p.before(startOf(value)) {
		return path
	}
	return within(value, p, path)
}
