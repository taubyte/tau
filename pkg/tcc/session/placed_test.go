package session

import (
	"testing"

	"gotest.tools/v3/assert"
)

// An issue is placed where its field is written, edited or not, and a position names
// the field written there.
func TestAnIssueIsPlacedWhereItsFieldIsWritten(t *testing.T) {
	s := newSession(t, fullBindings(), map[string]string{
		"/pipeline/p.yaml": "id: p\nmode: turbo\ninline: {}\n",
		"/pipeline/b.yaml": "id: b\nmode: [fast\n",
	})
	p := []string{"pipeline", "p"}
	issues := s.ValidateResource(p)
	assert.Equal(t, len(issues), 1, "%v", issues)
	assert.Equal(t, issues[0].File, "/pipeline/p.yaml")
	assert.Equal(t, issues[0].Line, 2)
	assert.Equal(t, issues[0].Column, 7)

	assert.NilError(t, s.Set(p, []string{"note"}, "first"))
	assert.NilError(t, s.Set(p, []string{"mode"}, "warp"))
	issues = s.ValidateResource(p)
	assert.Equal(t, len(issues), 1, "%v", issues)
	assert.Equal(t, issues[0].Line, 2, "an edited value is placed where the edit wrote it")

	at, err := s.FieldAt(p, 2, 7)
	assert.NilError(t, err)
	assert.DeepEqual(t, at, []string{"mode"})
	at, err = s.FieldAt(p, 9, 1)
	assert.NilError(t, err)
	assert.DeepEqual(t, at, []string{})
	b := []string{"pipeline", "b"}
	at, err = s.FieldAt(b, 1, 1)
	assert.NilError(t, err)
	assert.DeepEqual(t, at, []string{"id"})
	at, err = s.FieldAt(b, 2, 3)
	assert.NilError(t, err)
	assert.DeepEqual(t, at, []string{})
	_, err = s.FieldAt([]string{"pipeline", "none"}, 1, 1)
	assert.ErrorContains(t, err, "has no document")
	_, err = s.FieldAt([]string{"", "x"}, 1, 1)
	assert.ErrorContains(t, err, "empty segment")
}

// A fork writes text whole and mends, rewrites or deletes a document that does not
// parse without reading it.
func TestAForkMendsADocumentThatDoesNotParse(t *testing.T) {
	files := map[string]string{
		"/pipeline/b.yaml":        "id: b\nmode: [fast\n",
		"/pipeline/b/notes.txt":   "kept beside it",
		"/apps/a/config.yaml":     "id: a\n",
		"/apps/a/pipeline/p.yaml": "id: p\n",
	}
	b := []string{"pipeline", "b"}

	s := newSession(t, fullBindings(), files)
	fork, err := s.Fork()
	assert.NilError(t, err)
	assert.NilError(t, fork.SetResource(b, map[string]any{"id": "b", "mode": "slow"}))
	assert.NilError(t, fork.Merge())
	v, err := s.Get(b, []string{"mode"})
	assert.NilError(t, err)
	assert.Equal(t, v, "slow")

	s = newSession(t, fullBindings(), files)
	assert.NilError(t, s.SetResource(b, map[string]any{"id": "b"}), "the session forks for it")
	v, err = s.Get(b, []string{"id"})
	assert.NilError(t, err)
	assert.Equal(t, v, "b")

	s = newSession(t, fullBindings(), files)
	fork, err = s.Fork()
	assert.NilError(t, err)
	assert.NilError(t, fork.Delete(b, nil))
	assert.NilError(t, fork.Delete([]string{"apps", "a"}, nil))
	assert.NilError(t, fork.Merge())
	assert.Assert(t, !s.Exists(b))
	assert.Assert(t, !s.Exists([]string{"apps", "a"}))
	_, err = s.fs.Stat("/pipeline/b")
	assert.Assert(t, err != nil, "a document's folder goes with it")
	assert.ErrorContains(t, s.writeDocument([]string{""}, nil), "empty segment")
	assert.ErrorContains(t, s.Delete([]string{"pipeline", ""}, nil), "empty segment")
}

// A move refuses a name the kind refuses, and gives a document that writes its own name
// the new one.
func TestAMoveChecksAndWritesTheName(t *testing.T) {
	s := newSession(t, fullBindings(), map[string]string{
		"/pipeline/p.yaml": "id: p\nname: p\nmode: fast\n",
		"/job/j.yaml":      "id: j\n",
	})
	p := []string{"pipeline", "p"}
	assert.ErrorContains(t, s.Move(p, []string{"pipeline", "Bad Name"}), "is not a name for it")
	assert.Assert(t, s.Exists(p))
	assert.NilError(t, s.Move(p, []string{"pipeline", "q"}))
	v, err := s.Get([]string{"pipeline", "q"}, []string{"name"})
	assert.NilError(t, err)
	assert.Equal(t, v, "q")
	assert.NilError(t, s.Move([]string{"job", "j"}, []string{"job", "Any Name"}), "a kind with no name rule takes any")
}

// An entry's own key may stay what it is; a new entry's may not repeat one written.
func TestCompleteAnEntrysOwnKey(t *testing.T) {
	s := newSession(t, fullBindings(), map[string]string{
		"/pipeline/p.yaml": "id: p\nuses:\n    a: {}\n",
		"/job/a.yaml":      "id: a\n",
		"/job/b.yaml":      "id: b\n",
	})
	p := []string{"pipeline", "p"}
	got, err := s.Complete(p, []string{"uses"}, "")
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []string{"b"})
	got, err = s.Complete(p, []string{"uses", "a"}, "")
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []string{"a", "b"})
	_, err = s.Complete(p, []string{"nothing", "a"}, "")
	assert.ErrorContains(t, err, "unknown field")
}
