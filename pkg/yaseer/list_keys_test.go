package seer

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

type listCase struct {
	doc, key string
	want     []string
	fails    bool
}

func TestListAnswersAsDecodingWould(t *testing.T) {
	var big, bigDup strings.Builder
	var bigKeys []string
	for i := range manyKeys + 4 {
		fmt.Fprintf(&big, "  k%d: x\n", i)
		bigKeys = append(bigKeys, fmt.Sprintf("k%d", i))
	}
	bigDup.WriteString(big.String() + "  k0: y\n")

	for _, c := range []listCase{
		{doc: "m: {a: 1, b: {c: 2}}\n", key: "m", want: []string{"a", "b"}},
		{doc: "m: {}\n", key: "m", want: []string{}},
		{doc: "m: [x, y]\n", key: "m", want: []string{"0", "1"}},
		{doc: "m: ~\n", key: "m"},
		{doc: "m:\n", key: "m"},
		{doc: "m: {1: x, 2: y}\n", key: "m", want: []string{"1", "2"}},
		{doc: "a: &x {p: 1}\nm: {<<: *x, q: 2}\n", key: "m", want: []string{"p", "q"}},
		{doc: "a: &x {p: 1}\nm: *x\n", key: "m", want: []string{"p"}},
		{doc: "m:\n" + big.String(), key: "m", want: bigKeys},
		{doc: "m: {a: 1, a: 2}\n", key: "m", fails: true},
		{doc: "m:\n" + bigDup.String(), key: "m", fails: true},
		{doc: "m: text\n", key: "m", fails: true},
	} {
		s := readOnlySeer(t, NewParsed(), map[string]string{"/d.yaml": c.doc})
		got, err := s.Get("d").Get(c.key).List()
		if c.fails {
			if err == nil {
				t.Errorf("%q listed %v", c.doc, got)
			}
			continue
		}
		slices.Sort(got)
		slices.Sort(c.want)
		if err != nil || !slices.Equal(got, c.want) || (got == nil) != (c.want == nil) {
			t.Errorf("%q listed %#v, %v; want %#v", c.doc, got, err, c.want)
		}
	}

	shapes := readOnlySeer(t, NewParsed(), map[string]string{
		"/d.yaml":     "m: {a: 1}\nalias: &x {p: 1}\nto: *x\nseq: [1]\ns: text\nn: ~\n",
		"/dir/e.yaml": "a: 1\n",
	})
	d := shapes.Get("d")
	for q, want := range map[*Query]bool{
		d: true, d.Get("m"): true, d.Get("to"): true, d.Get("alias"): true,
		d.Get("seq"): false, d.Get("s"): false, d.Get("n"): false, d.Get("absent"): false,
		shapes.Get("dir"): false, d.Document(): true,
	} {
		if q.IsMapping() != want {
			t.Errorf("%v is a mapping: %v", q.logicalPath(), !want)
		}
	}

	kinds := readOnlySeer(t, NewParsed(), map[string]string{
		"/d.yaml":     "m: {a: 1}\nseq: [1]\ns: text\nn: ~\nq: '1'\ni: 1\nname: &v hi\nto: *v\nblock: |\n  two\n  lines\n",
		"/empty.yaml": "",
		"/dir/e.yaml": "a: 1\n",
	})
	k := kinds.Get("d")
	for q, want := range map[*Query]Kind{
		k: Mapping, k.Get("m"): Mapping, k.Get("seq"): Sequence, k.Get("s"): Scalar, k.Get("n"): Null,
		k.Get("absent"): Missing, kinds.Get("dir"): Folder, kinds.Get("empty"): Null, k.Get("to"): Scalar,
	} {
		if got := q.Kind(); got != want {
			t.Errorf("%v is kind %d, want %d", q.logicalPath(), got, want)
		}
	}
	for key, want := range map[string]string{"s": "text", "q": "1", "to": "hi", "block": "two\nlines\n"} {
		got, ok := k.Get(key).Text()
		var decoded string
		if err := k.Get(key).Value(&decoded); !ok || got != want || decoded != got {
			t.Errorf("%s reads %q, %v; Value decodes %q, %v", key, got, ok, decoded, err)
		}
	}
	for _, key := range []string{"i", "m", "n", "absent"} {
		if got, ok := k.Get(key).Text(); ok {
			t.Errorf("%s reads as the text %q", key, got)
		}
	}

	whole := readOnlySeer(t, NewParsed(), map[string]string{"/d.yaml": "a: 1\nb: 2\n", "/e.yaml": ""})
	got, err := whole.Get("d").List()
	slices.Sort(got)
	if err != nil || !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("a document listed %v, %v", got, err)
	}
	if got, err := whole.Get("e").List(); err != nil || got != nil {
		t.Errorf("an empty document listed %v, %v", got, err)
	}
	got, err = whole.Query().List()
	slices.Sort(got)
	if err != nil || !slices.Equal(got, []string{"d", "e"}) {
		t.Errorf("a folder listed %v, %v", got, err)
	}
}
