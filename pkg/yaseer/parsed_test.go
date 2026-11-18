package seer

import (
	"errors"
	"testing"

	"github.com/spf13/afero"
)

func readOnlySeer(t *testing.T, p *Parsed, files map[string]string) *Seer {
	t.Helper()
	fs := afero.NewMemMapFs()
	for path, body := range files {
		if err := afero.WriteFile(fs, path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s, err := New(VirtualFS(fs, "/"), ReadOnly(p))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

type intRead struct {
	q    *Query
	want int
}

func TestTwoSeersParseTheSameBytesOnce(t *testing.T) {
	p := NewParsed()
	one := readOnlySeer(t, p, map[string]string{"/a.yaml": "x: 1\n", "/b.yaml": "x: 2\n"})
	two := readOnlySeer(t, p, map[string]string{"/moved/a.yaml": "x: 1\n", "/b.yaml": "x: 3\n"})

	for _, read := range []intRead{
		{one.Get("a").Get("x"), 1}, {one.Get("b").Get("x"), 2},
		{two.Get("moved").Get("a").Get("x"), 1}, {two.Get("b").Get("x"), 3},
	} {
		var got int
		if err := read.q.Value(&got); err != nil || got != read.want {
			t.Errorf("read %d, %v; want %d", got, err, read.want)
		}
	}
	if one.documents["/a.yaml"] != two.documents["/moved/a.yaml"] {
		t.Error("the same bytes were parsed twice")
	}
	if one.documents["/b.yaml"] == two.documents["/b.yaml"] {
		t.Error("different bytes share a parse")
	}
	if err := two.Get("b").Get("x").Set(4).Commit(); !errors.Is(err, errReadOnly) {
		t.Errorf("a seer sharing its parses wrote: %v", err)
	}
}

func TestAnIdentityIsTheParsedNode(t *testing.T) {
	p := NewParsed()
	one := readOnlySeer(t, p, map[string]string{"/a.yaml": "x: {y: 1}\n", "/dir/b.yaml": "z: 1\n"})
	two := readOnlySeer(t, p, map[string]string{"/a.yaml": "x: {y: 1}\n"})

	first, ok := one.Get("a").Get("x").Identity()
	if !ok {
		t.Fatal("a node has no identity")
	}
	again, ok := one.Get("a").Get("x").Identity()
	shared, sharedOk := two.Get("a").Get("x").Identity()
	if !ok || !sharedOk || first != again || first != shared {
		t.Error("one parsed node read twice has two identities")
	}
	if other, _ := one.Get("a").Identity(); other == first {
		t.Error("two nodes share an identity")
	}
	for _, q := range []*Query{one.Get("dir"), one.Get("a").Get("missing"), one.Query().Document()} {
		if _, ok := q.Identity(); ok {
			t.Errorf("%v has an identity", q.logicalPath())
		}
	}
}

func TestAParseThatFailsIsNotKept(t *testing.T) {
	p := NewParsed()
	s := readOnlySeer(t, p, map[string]string{"/bad.yaml": "x: [1\n", "/empty.yaml": ""})
	var v any
	if err := s.Get("bad").Value(&v); err == nil {
		t.Error("a broken document read")
	}
	if len(p.docs) != 0 {
		t.Error("a failed parse was kept")
	}
	if err := s.Get("empty").Value(&v); err != nil {
		t.Errorf("an empty document: %v", err)
	}
}

// unreadable opens every file as one whose read fails.
type unreadable struct{ afero.Fs }

func (u unreadable) Open(name string) (afero.File, error) {
	f, err := u.Fs.Open(name)
	if err != nil {
		return nil, err
	}
	return brokenFile{f}, nil
}

type brokenFile struct{ afero.File }

func (brokenFile) Read([]byte) (int, error) { return 0, errors.New("disk gone") }

func TestAReadThatFailsReachesTheDecoder(t *testing.T) {
	fs := afero.NewMemMapFs()
	if err := afero.WriteFile(fs, "/a.yaml", []byte("x: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := NewParsed()
	s, err := New(VirtualFS(unreadable{fs}, "/"), ReadOnly(p))
	if err != nil {
		t.Fatal(err)
	}
	var v any
	if err := s.Get("a").Value(&v); err == nil {
		t.Error("an unreadable document read")
	}
	if len(p.docs) != 0 {
		t.Error("an unreadable document was kept")
	}
}
