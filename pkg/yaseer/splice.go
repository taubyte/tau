package seer

import (
	"bytes"
	"errors"
	"slices"

	"gopkg.in/yaml.v3"
)

// errNoBase is a source the document cannot be spliced into, so it is encoded whole.
var errNoBase = errors.New("yaseer: no source to splice into")

// splice renders doc as an edit of src: whatever doc still holds unchanged — a key and its
// value, a list item — keeps its bytes from src, comments, quoting and indentation included,
// and only what changed is encoded, in the style src writes it in. A document src cannot be
// the base of (none yet, a flow mapping, a layout the walk does not follow) is encoded whole.
//
// Unchanged means equal as a value: a Set from a Go value carries no comments, quoting or
// key order, so comparing those would call every value it touched changed.
func splice(src []byte, doc *yaml.Node) ([]byte, error) {
	if out, err := spliced(src, doc); err == nil {
		return out, nil
	}
	return encodeDocument(doc)
}

func encodeDocument(doc *yaml.Node) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func spliced(src []byte, doc *yaml.Node) ([]byte, error) {
	var was yaml.Node
	if err := yaml.Unmarshal(src, &was); err != nil {
		return nil, err
	}
	if !isDocumentOf(&was) || !isDocumentOf(doc) {
		return nil, errNoBase
	}
	if src[len(src)-1] != '\n' {
		src = append(src[:len(src):len(src)], '\n')
	}
	lines := bytes.SplitAfter(src, []byte("\n"))
	s := splicer{lines: lines[:len(lines)-1]}
	flow, block := scalarLists(&was)
	s.flow = flow > block
	root := was.Content[0]
	s.copy(0, s.pairStart(root.Content[0]))
	if err := s.mapping(doc.Content[0], root, len(s.lines)); err != nil {
		return nil, err
	}
	return s.out.Bytes(), nil
}

// isDocumentOf reports a document holding one non-empty block mapping, the only shape
// spliced.
func isDocumentOf(n *yaml.Node) bool {
	return n.Kind == yaml.DocumentNode && len(n.Content) == 1 && isBlock(n.Content[0], yaml.MappingNode) && len(n.Content[0].Content) > 0
}

func isBlock(n *yaml.Node, kind yaml.Kind) bool {
	return n.Kind == kind && n.Style&yaml.FlowStyle == 0
}

// scalarLists counts the lists of scalars written in flow style and in block style.
func scalarLists(n *yaml.Node) (flow, block int) {
	if isScalarList(n) {
		if n.Style&yaml.FlowStyle != 0 {
			flow++
		} else {
			block++
		}
	}
	for _, c := range n.Content {
		f, b := scalarLists(c)
		flow, block = flow+f, block+b
	}
	return flow, block
}

func isScalarList(n *yaml.Node) bool {
	if n.Kind != yaml.SequenceNode || len(n.Content) == 0 {
		return false
	}
	for _, c := range n.Content {
		if c.Kind != yaml.ScalarNode {
			return false
		}
	}
	return true
}

type splicer struct {
	lines [][]byte
	out   bytes.Buffer
	// flow: a list of scalars nobody wrote yet takes the style most of the document's do.
	flow bool
}

func (s *splicer) copy(from, to int) {
	for _, l := range s.lines[from:to] {
		s.out.Write(l)
	}
}

// mapping writes now's pairs, those was has in was's order and then the new ones, each
// from was's lines when unchanged. A pair spans from its key, with the comments directly
// above it, to the next pair; the last runs to end.
func (s *splicer) mapping(now, was *yaml.Node, end int) error {
	indent := was.Content[0].Column - 1
	for i := 0; i+1 < len(was.Content); i += 2 {
		key, value := was.Content[i], was.Content[i+1]
		v := valueOf(now, key.Value)
		if v == nil {
			continue
		}
		from, to := s.pairStart(key), end
		if i+2 < len(was.Content) {
			to = s.pairStart(was.Content[i+2])
		}
		switch {
		case sameValue(v, value):
			s.copy(from, to)
		case nests(v, value, key):
			s.copy(from, s.nestedStart(value))
			var err error
			if v.Kind == yaml.MappingNode {
				err = s.mapping(v, value, to)
			} else {
				err = s.sequence(v, value, to)
			}
			if err != nil {
				return err
			}
		default:
			if err := s.encode(pair(s.shape(keyOf(now, key.Value), key), s.shape(v, value)), indent); err != nil {
				return err
			}
			s.copy(s.trailing(from, to, indent), to)
		}
	}
	for i := 0; i+1 < len(now.Content); i += 2 {
		if valueOf(was, now.Content[i].Value) != nil {
			continue
		}
		if err := s.encode(pair(now.Content[i], s.shape(now.Content[i+1], nil)), indent); err != nil {
			return err
		}
	}
	return nil
}

func pair(k, v *yaml.Node) *yaml.Node {
	return &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{k, v}}
}

func keyOf(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i]
		}
	}
	return nil
}

func valueOf(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// nests reports a value walked into rather than encoded: a block of the same kind,
// written on the lines below its key.
func nests(now, was, key *yaml.Node) bool {
	if now.Kind != was.Kind || (now.Kind != yaml.MappingNode && now.Kind != yaml.SequenceNode) {
		return false
	}
	return isBlock(was, was.Kind) && len(was.Content) > 0 && len(now.Content) > 0 && was.Line > key.Line
}

func (s *splicer) nestedStart(was *yaml.Node) int {
	if was.Kind == yaml.MappingNode {
		return s.pairStart(was.Content[0])
	}
	return s.itemStart(was.Content[0], s.dashColumn(was))
}

// sequence writes now's items, each from was's lines when was holds it unchanged, taken
// in order and once each, so an item inserted, dropped or moved leaves the rest as written.
// An item changed is encoded in the shape of the one at its place.
func (s *splicer) sequence(now, was *yaml.Node, end int) error {
	dash := s.dashColumn(was)
	if dash < 0 {
		return errNoBase
	}
	from := make([]int, len(was.Content)+1)
	for i, item := range was.Content {
		if from[i] = s.itemStart(item, dash); from[i] < 0 {
			return errNoBase
		}
	}
	from[len(was.Content)] = end
	used := make([]bool, len(was.Content))
	for j, item := range now.Content {
		match := slices.IndexFunc(was.Content, func(w *yaml.Node) bool { return sameValue(item, w) })
		for match >= 0 && used[match] {
			next := slices.IndexFunc(was.Content[match+1:], func(w *yaml.Node) bool { return sameValue(item, w) })
			if next < 0 {
				match = -1
				break
			}
			match += 1 + next
		}
		if match < 0 {
			var like *yaml.Node
			if j < len(was.Content) {
				like = was.Content[j]
			}
			if like != nil && !used[j] && inPlace(item, like) {
				used[j] = true
				s.copy(from[j], s.pairStart(like.Content[0]))
				if err := s.mapping(item, like, from[j+1]); err != nil {
					return err
				}
				continue
			}
			seq := &yaml.Node{Kind: yaml.SequenceNode, Content: []*yaml.Node{s.shape(item, like)}}
			if err := s.encode(seq, dash); err != nil {
				return err
			}
			if like != nil && !used[j] {
				s.copy(s.trailing(from[j], from[j+1], dash), from[j+1])
			}
			continue
		}
		used[match] = true
		s.copy(from[match], from[match+1])
	}
	return nil
}

// inPlace reports a list item changed where it stands, walked into rather than encoded:
// a block mapping whose first pair, written on the dash's line, is unchanged, so that
// line is copied as written.
func inPlace(now, was *yaml.Node) bool {
	if now.Kind != yaml.MappingNode || !isBlock(was, yaml.MappingNode) || len(now.Content) == 0 || len(was.Content) == 0 {
		return false
	}
	v := valueOf(now, was.Content[0].Value)
	return v != nil && sameValue(v, was.Content[1])
}

// shape is now as it is to be encoded: a list or mapping in the style was writes it in,
// a mapping's keys in was's order with its comments, and a list of scalars that has no
// counterpart in the document's prevailing style.
func (s *splicer) shape(now, was *yaml.Node) *yaml.Node {
	c := *now
	if was != nil && was.Kind == now.Kind {
		if now.Kind != yaml.ScalarNode {
			c.Style = was.Style
		}
		if c.HeadComment == "" && c.LineComment == "" && c.FootComment == "" {
			c.HeadComment, c.LineComment, c.FootComment = was.HeadComment, was.LineComment, was.FootComment
		}
	} else if s.flow && isScalarList(now) {
		c.Style |= yaml.FlowStyle
	}
	switch {
	case now.Kind == yaml.MappingNode:
		c.Content = make([]*yaml.Node, 0, len(now.Content))
		var order []string
		if was != nil && was.Kind == yaml.MappingNode {
			for i := 0; i+1 < len(was.Content); i += 2 {
				order = append(order, was.Content[i].Value)
			}
		}
		for i := 0; i+1 < len(now.Content); i += 2 {
			if !slices.Contains(order, now.Content[i].Value) {
				order = append(order, now.Content[i].Value)
			}
		}
		for _, k := range order {
			nk := keyOf(now, k)
			if nk == nil {
				continue
			}
			var wk, wv *yaml.Node
			if was != nil && was.Kind == yaml.MappingNode {
				wk, wv = keyOf(was, k), valueOf(was, k)
			}
			if wk != nil {
				nk = s.shape(nk, wk)
			}
			c.Content = append(c.Content, nk, s.shape(valueOf(now, k), wv))
		}
	case now.Kind == yaml.SequenceNode:
		c.Content = make([]*yaml.Node, len(now.Content))
		for i, item := range now.Content {
			var like *yaml.Node
			if was != nil && was.Kind == yaml.SequenceNode && i < len(was.Content) {
				like = was.Content[i]
			}
			c.Content[i] = s.shape(item, like)
		}
	}
	return &c
}

// dashColumn is the column a block sequence's dashes are written at, -1 when its first
// item's line does not start with one.
func (s *splicer) dashColumn(seq *yaml.Node) int {
	l := seq.Content[0].Line - 1
	if l < 0 || l >= len(s.lines) {
		return -1
	}
	line := s.lines[l]
	at := len(line) - len(bytes.TrimLeft(line, " "))
	if at >= len(line) || line[at] != '-' {
		return -1
	}
	return at
}

// itemStart is the line an item's dash is on, with the comments directly above it; -1
// when the item's line holds no dash at that column.
func (s *splicer) itemStart(item *yaml.Node, dash int) int {
	l := item.Line - 1
	if dash < 0 || l < 0 || l >= len(s.lines) || len(s.lines[l]) <= dash || s.lines[l][dash] != '-' {
		return -1
	}
	return s.commentsAbove(l, dash)
}

// pairStart is the line a key is on, with the comments directly above it at its column.
func (s *splicer) pairStart(key *yaml.Node) int {
	return s.commentsAbove(key.Line-1, key.Column-1)
}

func (s *splicer) commentsAbove(l, col int) int {
	for l > 0 {
		prev := s.lines[l-1]
		at := len(prev) - len(bytes.TrimLeft(prev, " "))
		if at != col || at >= len(prev) || prev[at] != '#' {
			break
		}
		l--
	}
	return l
}

// trailing is where the blank lines and comments ending a span begin, kept after a pair
// that is encoded anew so the spacing between sections survives.
func (s *splicer) trailing(from, to, indent int) int {
	t := to
	for t > from+1 {
		line := bytes.TrimRight(s.lines[t-1], "\r\n")
		trimmed := bytes.TrimLeft(line, " ")
		if len(trimmed) > 0 && (trimmed[0] != '#' || len(line)-len(trimmed) > indent) {
			break
		}
		t--
	}
	return t
}

// encode writes n as yaml, every line indented by indent.
func (s *splicer) encode(n *yaml.Node, indent int) error {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	if err := enc.Encode(n); err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	pad := bytes.Repeat([]byte(" "), indent)
	for _, line := range bytes.SplitAfter(buf.Bytes(), []byte("\n")) {
		if len(bytes.TrimSpace(line)) > 0 {
			s.out.Write(pad)
		}
		s.out.Write(line)
	}
	return nil
}

// sameValue compares two nodes as values: kind, resolved tag and text, a list item by
// item and a mapping key by key in any order.
func sameValue(a, b *yaml.Node) bool {
	if a.Kind != b.Kind || a.Anchor != b.Anchor || len(a.Content) != len(b.Content) {
		return false
	}
	switch a.Kind {
	case yaml.ScalarNode:
		return a.ShortTag() == b.ShortTag() && a.Value == b.Value
	case yaml.AliasNode:
		return a.Value == b.Value
	case yaml.MappingNode:
		for i := 0; i+1 < len(a.Content); i += 2 {
			bv := valueOf(b, a.Content[i].Value)
			if bv == nil || !sameValue(a.Content[i+1], bv) {
				return false
			}
		}
		return true
	}
	for i := range a.Content {
		if !sameValue(a.Content[i], b.Content[i]) {
			return false
		}
	}
	return true
}
