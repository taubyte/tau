package filetree_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"testing/iotest"
	"time"

	"github.com/ipfs/boxo/blockservice"
	"github.com/ipfs/boxo/ipld/merkledag"
	"github.com/ipfs/boxo/ipld/unixfs"
	"github.com/ipfs/go-cid"
	ipld "github.com/ipfs/go-ipld-format"
	multihash "github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/filetree"
)

type entry struct {
	name string
	kind byte
	body []byte
	link string
}

func file(name string, body []byte) entry { return entry{name: name, kind: tar.TypeReg, body: body} }
func dir(name string) entry               { return entry{name: name, kind: tar.TypeDir} }
func link(name, to string) entry          { return entry{name: name, kind: tar.TypeSymlink, link: to} }

func tarOf(t *testing.T, when time.Time, entries ...entry) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, e := range entries {
		h := &tar.Header{Typeflag: e.kind, Name: e.name, Linkname: e.link, Size: int64(len(e.body)), Mode: 0o600, ModTime: when}
		require.NoError(t, tw.WriteHeader(h))
		_, err := tw.Write(e.body)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	return b.Bytes()
}

func entriesOf(t *testing.T, b []byte) []entry {
	t.Helper()
	var out []entry
	tr := tar.NewReader(bytes.NewReader(b))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		require.NoError(t, err)
		body, err := io.ReadAll(tr)
		require.NoError(t, err)
		if len(body) == 0 {
			body = nil
		}
		out = append(out, entry{name: h.Name, kind: h.Typeflag, body: body, link: h.Linkname})
	}
}

// local reads a node's blocks, never fetching one it lacks.
type local struct {
	ipld.DAGService
	blocks *peer.DAGService
}

// dagOf is a node's DAG, read only from its own blocks, and a write to it.
func dagOf(t *testing.T) (local, *peer.Writing) {
	t.Helper()
	n := peertest.Net(t).Mock(t.Context())
	t.Cleanup(n.Close)
	dag, err := n.DAG()
	require.NoError(t, err)
	w := n.Pins().Writing(dag)
	t.Cleanup(w.Release)
	return local{DAGService: merkledag.NewDAGService(blockservice.New(dag.BlockStore(), nil)), blocks: dag}, w
}

func mustHash(t *testing.T, s string) multihash.Multihash {
	t.Helper()
	sum, err := multihash.Sum([]byte(s), multihash.SHA2_256, -1)
	require.NoError(t, err)
	return sum
}

func added(t *testing.T, w *peer.Writing, archive []byte) cid.Cid {
	t.Helper()
	root, err := filetree.Add(t.Context(), w, bytes.NewReader(archive))
	require.NoError(t, err)
	return root
}

func read(t *testing.T, dag ipld.DAGService, root cid.Cid) []byte {
	t.Helper()
	nd, err := dag.Get(t.Context(), root)
	require.NoError(t, err)
	require.True(t, filetree.IsTree(nd))
	r := filetree.Tar(t.Context(), dag, nd)
	defer r.Close()
	b, err := io.ReadAll(r)
	require.NoError(t, err)
	return b
}

// A TAR IS KEPT AS ITS FILES: read back, it is a tar of the same files in name order,
// the directories it only implied named, the same bytes each time; written again in
// another order and at another time, it is the same root. Its size is its files'.
func TestATarIsKeptAsItsFilesAndReadBackInNameOrder(t *testing.T) {
	dag, w := dagOf(t)
	layer, config := bytes.Repeat([]byte("layer"), 1<<18), []byte("config")
	first := tarOf(t, time.Unix(1700000000, 0),
		file("oci-layout", []byte("{}")),
		dir("blobs/"),
		file("blobs/sha256/layer", layer),
		file("blobs/sha256/config", config),
		file("./index.json", []byte("[]")),
		link("latest", "blobs/sha256/config"),
		dir("empty/"),
	)
	root := added(t, w, first)
	back := read(t, dag, root)
	require.Equal(t, []entry{
		dir("blobs/"),
		dir("blobs/sha256/"),
		file("blobs/sha256/config", config),
		file("blobs/sha256/layer", layer),
		dir("empty/"),
		file("index.json", []byte("[]")),
		link("latest", "blobs/sha256/config"),
		file("oci-layout", []byte("{}")),
	}, entriesOf(t, back))
	require.Equal(t, back, read(t, dag, root), "a tree reads back as the same bytes each time")

	size, err := filetree.Size(t.Context(), dag, root)
	require.NoError(t, err)
	require.Equal(t, uint64(2+len(layer)+len(config)+2), size, "a tree's size is its files', a link none")

	again := tarOf(t, time.Unix(1800000000, 0),
		link("latest", "blobs/sha256/config"),
		file("blobs/sha256/config", config),
		file("index.json", []byte("[]")),
		file("blobs/sha256/layer", layer),
		file("oci-layout", []byte("{}")),
		dir("empty"),
	)
	require.Equal(t, root, added(t, w, again), "the same files are the same root, whatever order or time")
}

// A FILE'S SIZE is its bytes, whether its DAG is one leaf or many, and a file is no
// tree.
func TestAFilesSizeIsItsBytes(t *testing.T) {
	dag, w := dagOf(t)
	for _, b := range [][]byte{nil, []byte("small"), bytes.Repeat([]byte("big"), 1<<19)} {
		nd, err := w.AddFile(t.Context(), bytes.NewReader(b))
		require.NoError(t, err)
		require.False(t, filetree.IsTree(nd))
		size, err := filetree.Size(t.Context(), dag, nd.Cid())
		require.NoError(t, err)
		require.Equal(t, uint64(len(b)), size)
	}
	_, err := filetree.Size(t.Context(), dag, cid.NewCidV1(cid.Raw, mustHash(t, "absent")))
	require.Error(t, err, "the size of a DAG not here is not known")
}

// WHAT IS NOT A TAR OF A TREE is refused as one.
func TestWhatIsNotATarOfATreeIsRefused(t *testing.T) {
	_, w := dagOf(t)
	for name, archive := range map[string][]byte{
		"outside":        tarOf(t, time.Unix(0, 0), file("../etc/passwd", []byte("x"))),
		"absolute":       tarOf(t, time.Unix(0, 0), file("/../x", []byte("x"))),
		"hard link":      tarOf(t, time.Unix(0, 0), file("a", []byte("x")), entry{name: "b", kind: tar.TypeLink, link: "a"}),
		"file then dir":  tarOf(t, time.Unix(0, 0), file("a", []byte("x")), file("a/b", []byte("y"))),
		"dir then file":  tarOf(t, time.Unix(0, 0), dir("a/"), file("a", []byte("x"))),
		"a file at root": tarOf(t, time.Unix(0, 0), file(".", []byte("x"))),
		"a link at root": tarOf(t, time.Unix(0, 0), link("./", "x")),
		"not a tar":      bytes.Repeat([]byte("not a tar "), 100),
	} {
		_, err := filetree.Add(t.Context(), w, bytes.NewReader(archive))
		require.ErrorIs(t, err, filetree.ErrNotATree, name)
	}
}

// What follows a tar's end is read through, so a break there is the add's failure.
func TestABreakAfterTheTarFailsTheAdd(t *testing.T) {
	_, w := dagOf(t)
	broken := errors.New("the pipe broke")
	archive := tarOf(t, time.Unix(0, 0), file("index.json", []byte("{}")))
	_, err := filetree.Add(t.Context(), w, io.MultiReader(bytes.NewReader(archive), iotest.ErrReader(broken)))
	require.ErrorIs(t, err, broken)
}

// refusing is a writer whose adds of one kind fail.
type refusing struct {
	filetree.Writer
	nodes, files bool
}

var errFull = errors.New("the disk is full")

func (r refusing) Add(ctx context.Context, nd ipld.Node) error {
	if r.nodes {
		return errFull
	}
	return r.Writer.Add(ctx, nd)
}

func (r refusing) AddFile(ctx context.Context, content io.Reader) (ipld.Node, error) {
	if r.files {
		return nil, errFull
	}
	return r.Writer.AddFile(ctx, content)
}

// A WRITE THAT FAILS fails the add, whether a file's, a link's or a directory's.
func TestAWriteThatFailsFailsTheAdd(t *testing.T) {
	_, w := dagOf(t)
	for name, archive := range map[string][]byte{
		"a file":      tarOf(t, time.Unix(0, 0), file("a/b", []byte("x"))),
		"a link":      tarOf(t, time.Unix(0, 0), link("a", "b")),
		"a directory": tarOf(t, time.Unix(0, 0), dir("a/b/")),
	} {
		_, err := filetree.Add(t.Context(), refusing{Writer: w, nodes: true, files: true}, bytes.NewReader(archive))
		require.ErrorIs(t, err, errFull, name)
	}
	_, err := filetree.Add(t.Context(), refusing{Writer: w, nodes: true}, bytes.NewReader(tarOf(t, time.Unix(0, 0), file("a/b", []byte("x")))))
	require.ErrorIs(t, err, errFull, "the directories over a file are written too")
}

// A NODE THAT IS NOT UNIXFS is no tree, has no size, and fails the tar it is in.
func TestANodeThatIsNotUnixfsIsNoEntry(t *testing.T) {
	dag, w := dagOf(t)
	ctx := t.Context()
	bad := merkledag.NodeWithData([]byte("not unixfs"))
	require.NoError(t, w.Add(ctx, bad))
	require.False(t, filetree.IsTree(bad))
	_, err := filetree.Size(ctx, dag, bad.Cid())
	require.Error(t, err)

	top := unixfs.EmptyDirNode()
	require.NoError(t, top.AddNodeLink("bad", bad))
	require.NoError(t, w.Add(ctx, top))
	_, err = filetree.Size(ctx, dag, top.Cid())
	require.Error(t, err)
	_, err = io.ReadAll(filetree.Tar(ctx, dag, top))
	require.Error(t, err)
	_, err = io.ReadAll(filetree.Tar(ctx, dag, bad))
	require.Error(t, err, "a tar of what is not a directory")
}

// A TREE MISSING A BLOCK is not read back as if whole, nor sized.
func TestATreeMissingABlockIsNotReadBackWhole(t *testing.T) {
	dag, w := dagOf(t)
	missing := tarOf(t, time.Unix(0, 0), file("a/b", []byte("gone")))
	root := added(t, w, tarOf(t, time.Unix(0, 0), file("a/b", []byte("gone")), file("c", []byte("kept"))))
	inner := added(t, w, missing)
	nd, err := dag.Get(t.Context(), inner)
	require.NoError(t, err)
	a, _, err := nd.ResolveLink([]string{"a"})
	require.NoError(t, err)
	require.NoError(t, dag.blocks.BlockStore().DeleteBlock(t.Context(), a.Cid))

	top, err := dag.Get(t.Context(), root)
	require.NoError(t, err)
	r := filetree.Tar(t.Context(), dag, top)
	_, err = io.ReadAll(r)
	require.True(t, ipld.IsNotFound(err), "%v", err)
	_, err = filetree.Size(t.Context(), dag, root)
	require.True(t, ipld.IsNotFound(err), "%v", err)
}
