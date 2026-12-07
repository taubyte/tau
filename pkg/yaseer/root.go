package seer

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

func (s *Seer) Batch(queries ...*Query) *Batch {
	b := &Batch{
		queries: make([]*Query, len(queries)),
	}

	copy(b.queries, queries)

	return b
}

// Sync flushes every staged document to disk and clears the WAL.
//
// With WAL enabled (see WithWAL), commits that happened since the
// last Sync are already durable in the log — they get replayed on
// the next New() if we crash here. Sync's job is just to materialise
// the resulting in-memory state into the actual YAML files and then
// truncate the log, since the per-commit frames are no longer needed
// once the data files are on disk.
//
// Two-step: acquire the seer lock, then call syncLocked. Splitting
// the lock from the work lets replayWAL drive Sync internally after
// re-running ops without re-acquiring.
func (s *Seer) Sync() error {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.syncLocked()
}

// syncLocked writes every dirty document to its real path then
// truncates the WAL. Caller must hold s.lock.
func (s *Seer) syncLocked() error {
	for path := range s.dirty {
		doc, ok := s.documents[path]
		if !ok {
			// Deleted after being marked dirty — nothing to write.
			continue
		}
		out, err := splice(s.source[path], doc)
		if err != nil {
			return fmt.Errorf("encoding %s failed with %w", path, err)
		}
		if err := s.fs.WriteFile(path, out, 0o640); err != nil {
			return fmt.Errorf("writing %s failed with %w", path, err)
		}
		s.source[path] = out
		relocate(doc, out)
		s.gen++
	}
	// Everything staged is now on disk; reset the dirty set and drop the
	// now-redundant per-commit WAL frames for the next batch of commits — unless
	// the WAL is a retained op-log (see WithWALRetain / ReplayInto), in which case
	// its frames must survive Sync so they can be replayed elsewhere.
	clear(s.dirty)
	if s.memwal != nil {
		return nil // in-mem WAL is a retained op-log, not per-Sync durability
	}
	return s.clearWAL()
}

// relocate gives doc's nodes the lines and columns they are written at in out, which
// was rendered from doc: a value an edit wrote has none until then.
func relocate(doc *yaml.Node, out []byte) {
	var written yaml.Node
	if yaml.Unmarshal(out, &written) == nil {
		positions(doc, &written)
	}
}

func positions(dst, src *yaml.Node) {
	dst.Line, dst.Column = src.Line, src.Column
	if len(dst.Content) != len(src.Content) {
		return
	}
	for i := range dst.Content {
		positions(dst.Content[i], src.Content[i])
	}
}

func (s *Seer) Get(name string) *Query {
	return s.Query().Get(name)
}

func (s *Seer) List() ([]string, error) {

	list, err := s.fs.ReadDir("/")
	if err != nil {
		return nil, fmt.Errorf("listing seer's root failed with %w", err)
	}

	return entries(list), nil
}

func (s *Seer) Query() *Query {
	return &Query{seer: s}
}

type YAMLError struct {
	FilePath string
	Line     int
	Column   int
	Err      error
}

func (e *YAMLError) Error() string {
	if e.Line > 0 && e.Column > 0 {
		return fmt.Sprintf("error parsing YAML file '%s' at line %d, column %d: %v", e.FilePath, e.Line, e.Column, e.Err)
	} else if e.Line > 0 {
		return fmt.Sprintf("error parsing YAML file '%s' at line %d: %v", e.FilePath, e.Line, e.Err)
	}
	return fmt.Sprintf("error parsing YAML file '%s': %v", e.FilePath, e.Err)
}

func (e *YAMLError) Unwrap() error {
	return e.Err
}

var (
	reYAMLLineColumn = regexp.MustCompile(`line (\d+):\s*column (\d+)`)
	reYAMLLine       = regexp.MustCompile(`line (\d+)`)
	reYAMLPlace      = regexp.MustCompile(`^yaml: (line \d+:\s*(column \d+:\s*)?)?`)
)

// problem is what yaml says is wrong, without the place it names: its line counts from
// zero for some errors, and the YAMLError carries the place counted right.
func problem(err error) error {
	return errors.New(reYAMLPlace.ReplaceAllString(err.Error(), ""))
}

func parseYAMLError(err error) (line, column int) {
	if err == nil {
		return 0, 0
	}

	errStr := err.Error()
	matches := reYAMLLineColumn.FindStringSubmatch(errStr)
	if len(matches) == 3 {
		if l, err := strconv.Atoi(matches[1]); err == nil {
			line = l
		}
		if c, err := strconv.Atoi(matches[2]); err == nil {
			column = c
		}
		return line, column
	}

	matches = reYAMLLine.FindStringSubmatch(errStr)
	if len(matches) == 2 {
		if l, err := strconv.Atoi(matches[1]); err == nil {
			line = l
		}
	}
	if fromParser(errStr) {
		line++
	}

	return line, column
}

// fromParser says whether yaml's parser, rather than its scanner, made the error. The
// parser names the line its broken construct opened on counting from zero, and leaves
// it out on the first line; only the scanner's errors count from one.
func fromParser(msg string) bool {
	for _, problem := range [...]string{
		"did not find expected <document start>",
		"did not find expected '-' indicator",
		"did not find expected key",
		"did not find expected node content",
		"did not find expected ',' or ']'",
		"did not find expected ',' or '}'",
		"did not find expected <stream-start>",
		"found duplicate %TAG directive",
		"found duplicate %YAML directive",
		"found incompatible YAML document",
		"found undefined tag handle",
	} {
		if strings.HasSuffix(msg, problem) {
			return true
		}
	}
	return false
}

func (s *Seer) loadYamlDocument(path string) (*yaml.Node, error) {
	body, err := s.fs.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("opening yaml file %s failed with %w", path, err)
	}
	if s.parsed != nil {
		if doc := s.parsed.of(body); doc != nil {
			return s.loaded(path, body, doc), nil
		}
	}

	root_node := &yaml.Node{}
	yaml_decoder := yaml.NewDecoder(bytes.NewReader(body))
	err = yaml_decoder.Decode(root_node)
	if err != nil && !errors.Is(err, io.EOF) {
		line, column := parseYAMLError(err)
		return nil, &YAMLError{
			FilePath: path,
			Line:     line,
			Column:   column,
			Err:      problem(err),
		}
	}
	if s.parsed != nil {
		s.parsed.keep(body, root_node)
	}
	return s.loaded(path, body, root_node), nil
}

func (s *Seer) loaded(path string, body []byte, root_node *yaml.Node) *yaml.Node {
	s.documents[path] = root_node
	s.source[path] = body
	// A read that loads a previously-absent document changes what later
	// resolutions see, so invalidate read memos taken before this load.
	s.gen++
	return root_node
}

// entries is the names a directory holds: its folders, and its documents without
// their extension. A document and a folder of one name are one entry, the document's:
// the folder is what the document keeps beside it.
func entries(files []fs.FileInfo) []string {
	out := make([]string, 0, len(files))
	seen := make(map[string]bool, len(files))
	for _, f := range files {
		name := f.Name()
		if !f.IsDir() {
			var ok bool
			if name, ok = strings.CutSuffix(name, ".yaml"); !ok {
				continue
			}
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}
