package registry

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"testing"
	"testing/iotest"
	"time"

	"connectrpc.com/connect"
	ufsio "github.com/ipfs/boxo/ipld/unixfs/io"
	"github.com/ipfs/go-cid"
	ipld "github.com/ipfs/go-ipld-format"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/services/registry/client"
)

// entry is one entry of a tar a test keeps as a tree, or reads back from one.
type entry struct {
	name string
	kind byte
	body []byte
	link string
}

func file(name string, body []byte) entry { return entry{name: name, kind: tar.TypeReg, body: body} }
func dir(name string) entry               { return entry{name: name, kind: tar.TypeDir} }
func link(name, to string) entry          { return entry{name: name, kind: tar.TypeSymlink, link: to} }

// tarOf is entries as a tar, each written at when.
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

// entriesOf is what a tar holds, in its order.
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

// found is the cid of the entry at names below the tree s holds under root.
func found(t *testing.T, s *server, root string, names ...string) cid.Cid {
	t.Helper()
	c, err := cid.Decode(root)
	require.NoError(t, err)
	nd, err := s.blocks.local.Get(t.Context(), c)
	require.NoError(t, err)
	for _, name := range names {
		d, err := ufsio.NewDirectoryFromNode(s.blocks.local, nd)
		require.NoError(t, err)
		nd, err = d.Find(t.Context(), name)
		require.NoError(t, err)
	}
	return nd.Cid()
}

// AN IMAGE IS KEPT AS ITS FILES: read back, it is a tar of the same files, the same
// bytes each time; kept again in another order and at another time, it is the same
// root; and a second image sharing its layer holds that layer once.
func TestATreeIsKeptAsItsFilesAndReadBackAsATar(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, holding(1, 1), quick)
	s := c.regs[0]
	layer, config := content(40, 1<<20), content(41, 300)
	first := tarOf(t, time.Unix(1700000000, 0),
		file("oci-layout", []byte(`{"imageLayoutVersion":"1.0.0"}`)),
		dir("blobs/"),
		dir("blobs/sha256/"),
		file("blobs/sha256/layer", layer),
		file("blobs/sha256/config", config),
		file("./index.json", []byte(`{"manifests":[]}`)),
		link("latest", "blobs/sha256/config"),
		dir("empty/"),
	)
	kept, err := c.at(0).KeepTree(ctx, shop("c1"), client.Limits{}, bytes.NewReader(first))
	require.NoError(t, err)
	require.Equal(t, uint64(len(first)), kept.Size, "an artifact's size is what its keep carried")

	read := c.read(c.at(0).Read(ctx, kept.CID))
	require.Equal(t, []entry{
		dir("blobs/"),
		dir("blobs/sha256/"),
		file("blobs/sha256/config", config),
		file("blobs/sha256/layer", layer),
		dir("empty/"),
		file("index.json", []byte(`{"manifests":[]}`)),
		link("latest", "blobs/sha256/config"),
		file("oci-layout", []byte(`{"imageLayoutVersion":"1.0.0"}`)),
	}, entriesOf(t, read), "a tree reads back as its files, in name order")
	require.Equal(t, read, c.read(c.at(0).Here(ctx, kept.CID)), "and as the same bytes each time")

	again := tarOf(t, time.Unix(1800000000, 0),
		link("latest", "blobs/sha256/config"),
		file("blobs/sha256/config", config),
		file("index.json", []byte(`{"manifests":[]}`)),
		file("blobs/sha256/layer", layer),
		file("oci-layout", []byte(`{"imageLayoutVersion":"1.0.0"}`)),
		dir("empty"),
	)
	same, err := c.at(0).KeepTree(ctx, shop("c2"), client.Limits{}, bytes.NewReader(again))
	require.NoError(t, err)
	require.Equal(t, kept.CID, same.CID, "the same files are the same root, whatever order or time their tar gave them")

	before := blocksHere(t, s)
	second := tarOf(t, time.Unix(1700000000, 0),
		file("blobs/sha256/layer", layer),
		file("blobs/sha256/other", content(42, 300)),
		file("index.json", []byte(`{"manifests":[{}]}`)),
	)
	other, err := c.at(0).KeepTree(ctx, shopIn("staging", "c1"), client.Limits{}, bytes.NewReader(second))
	require.NoError(t, err)
	require.NotEqual(t, kept.CID, other.CID)
	require.Equal(t, found(t, s, kept.CID, "blobs", "sha256", "layer"), found(t, s, other.CID, "blobs", "sha256", "layer"),
		"a file two trees hold is one DAG")
	require.Less(t, blocksHere(t, s)-before, 5+1,
		"the second tree added its own files and directories, and none of the layer's five blocks")
	require.Equal(t, []entry{
		dir("blobs/"),
		dir("blobs/sha256/"),
		file("blobs/sha256/layer", layer),
		file("blobs/sha256/other", content(42, 300)),
		file("index.json", []byte(`{"manifests":[{}]}`)),
	}, entriesOf(t, c.read(c.at(0).Read(ctx, other.CID))), "the directories its tar only implied read back named")

	// A FILE IS STILL READ AS ITSELF beside them.
	plain := c.keepOn(0, shop("c3"), layer)
	require.Equal(t, layer, c.read(c.at(0).Read(ctx, plain.CID)))
}

// A TREE IS PLACED AS ANY ARTIFACT IS: the node it was kept on is joined by the
// one rendezvous puts it on, which fetches every directory and file under it, and a
// tree sharing a file with one let go keeps that file whole.
func TestATreeIsHeldAcrossNodesAndKeepsWhatItShares(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 2, holding(2, 2), quick)
	shared := content(50, 600<<10)
	first := tarOf(t, time.Unix(0, 0), file("blobs/layer", shared), file("index.json", []byte("first")))
	second := tarOf(t, time.Unix(0, 0), file("blobs/layer", shared), file("index.json", []byte("second")))

	one, err := c.at(0).KeepTree(ctx, shop("c1"), client.Limits{}, bytes.NewReader(first))
	require.NoError(t, err)
	require.Equal(t, 2, one.Holders, "the keep waited for both nodes to hold the tree")
	two, err := c.at(1).KeepTree(ctx, shopIn("staging", "c1"), client.Limits{}, bytes.NewReader(second))
	require.NoError(t, err)
	for i := range c.nodes {
		require.Equal(t, []entry{dir("blobs/"), file("blobs/layer", shared), file("index.json", []byte("first"))},
			entriesOf(t, c.read(c.at(i).Here(ctx, one.CID))), "node %d holds the first tree whole", i)
	}

	c.keepOn(0, shop("c1"), content(51, 10))
	waitFor(t, func() bool { return len(c.holders(one.CID)) == 0 }, "the first tree was let go once nothing named it")
	for i := range c.nodes {
		require.Equal(t, []entry{dir("blobs/"), file("blobs/layer", shared), file("index.json", []byte("second"))},
			entriesOf(t, c.read(c.at(i).Here(ctx, two.CID))), "node %d still holds the layer the second tree shares", i)
	}
}

// WHAT IS NOT A TAR OF A TREE is refused as the caller's fault, and keeps nothing.
func TestATreeKeepRefusesWhatIsNotATree(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, holding(1, 1), quick)
	for name, archive := range map[string][]byte{
		"outside":        tarOf(t, time.Unix(0, 0), file("../etc/passwd", []byte("x"))),
		"hard link":      tarOf(t, time.Unix(0, 0), file("a", []byte("x")), entry{name: "b", kind: tar.TypeLink, link: "a"}),
		"file then dir":  tarOf(t, time.Unix(0, 0), file("a", []byte("x")), file("a/b", []byte("y"))),
		"dir then file":  tarOf(t, time.Unix(0, 0), dir("a/"), file("a", []byte("x"))),
		"a file at root": tarOf(t, time.Unix(0, 0), file(".", []byte("x"))),
		"a link at root": tarOf(t, time.Unix(0, 0), link("./", "x")),
		"not a tar":      bytes.Repeat([]byte("not a tar "), 100),
	} {
		_, err := c.at(0).KeepTree(ctx, shop("c1"), client.Limits{}, bytes.NewReader(archive))
		require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "%s: %v", name, err)
		require.ErrorContains(t, err, "a tree is kept from a tar", name)
	}
	_, err := c.at(0).Resolve(ctx, shop("c1"))
	require.ErrorIs(t, err, client.ErrNotFound, "nothing refused was kept")
}

// A KEEP WHOSE STREAM BREAKS AFTER ITS TAR keeps nothing: what follows the tar's end
// is read through so that the keep's own end is checked, and a break there is the
// keep's failure.
func TestAKeepWhoseStreamBreaksAfterItsTarIsNoTree(t *testing.T) {
	c := newCloud(t, 1, holding(1, 1), quick)
	broken := errors.New("the stream broke")
	archive := tarOf(t, time.Unix(0, 0), file("index.json", []byte("{}")))

	_, err := c.regs[0].blocks.addTree(t.Context(), io.MultiReader(bytes.NewReader(archive), iotest.ErrReader(broken)))
	require.ErrorIs(t, err, broken)
}

// A READ OF A TREE CLOSED BEFORE ITS FIRST ENTRY stops the stream there, and the tree
// reads back whole after it.
func TestATreeReadClosedAtItsStartLeavesTheTreeWhole(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, holding(1, 1), quick)
	s := c.regs[0]
	archive := tarOf(t, time.Unix(0, 0), dir("a/"), file("a/b", content(53, 300)))
	kept, err := c.at(0).KeepTree(ctx, shop("c1"), client.Limits{}, bytes.NewReader(archive))
	require.NoError(t, err)
	root, err := cid.Decode(kept.CID)
	require.NoError(t, err)

	r, err := s.blocks.read(ctx, root)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	_, err = r.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.ErrClosedPipe)

	require.Equal(t, []entry{dir("a/"), file("a/b", content(53, 300))}, entriesOf(t, c.read(s.blocks.read(ctx, root))))
}

// A TREE MISSING A BLOCK HERE is not read back as if whole: the tar it streams ends
// in the missing block's error, not short of it.
func TestATreeMissingABlockHereIsNotReadBackWhole(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, holding(1, 1), quick)
	s := c.regs[0]
	archive := tarOf(t, time.Unix(0, 0), file("blobs/layer", content(52, 300)), file("index.json", []byte("{}")))
	kept, err := c.at(0).KeepTree(ctx, shop("c1"), client.Limits{}, bytes.NewReader(archive))
	require.NoError(t, err)
	require.NoError(t, s.blocks.local.Remove(ctx, found(t, s, kept.CID, "blobs", "layer")))

	root, err := cid.Decode(kept.CID)
	require.NoError(t, err)
	r, err := s.blocks.read(ctx, root)
	require.NoError(t, err, "the tree's root is here")
	defer r.Close()
	_, err = io.ReadAll(r)
	require.True(t, ipld.IsNotFound(err), "%v", err)
}
