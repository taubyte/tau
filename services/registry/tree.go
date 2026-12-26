package registry

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/ipfs/boxo/ipld/merkledag"
	"github.com/ipfs/boxo/ipld/unixfs"
	ufsio "github.com/ipfs/boxo/ipld/unixfs/io"
	"github.com/ipfs/go-cid"
	ipld "github.com/ipfs/go-ipld-format"
	multihash "github.com/multiformats/go-multihash"
)

// A tree is a tar kept as its files: each one a DAG of its own, cut as add cuts any
// bytes, under unixfs directories. Two trees holding a file with the same bytes hold
// one DAG of it, which is how two images built on one base share its layers. A read
// of a tree's root is a tar of its files again, in name order, the same bytes for
// the same root, with an entry for each directory, one its tar only implied too.

// errNotATree is a tree keep whose bytes are not a tar of a tree.
var errNotATree = errors.New("registry: a tree is kept from a tar of files, directories and links")

// treeEpoch is every entry's modification time in a tar read back from a tree: a
// tree keeps no times, and a read is the same bytes each time.
var treeEpoch = time.Unix(0, 0)

// treePrefix is how a tree's directories and links are named, as the DAG names a
// file it adds.
var treePrefix = cid.Prefix{Version: 1, Codec: cid.DagProtobuf, MhType: multihash.SHA2_256, MhLength: -1}

// treeDir is one directory of a tree being kept: what is in it, by name.
type treeDir struct {
	dirs    map[string]*treeDir
	entries map[string]ipld.Node
}

func newTreeDir() *treeDir {
	return &treeDir{dirs: map[string]*treeDir{}, entries: map[string]ipld.Node{}}
}

// dir is the directory at names below d, made as it is walked.
func (d *treeDir) dir(names []string) (*treeDir, error) {
	for i, name := range names {
		if _, ok := d.entries[name]; ok {
			return nil, fmt.Errorf("%w: it has %s as a file and as a directory", errNotATree, path.Join(names[:i+1]...))
		}
		next, ok := d.dirs[name]
		if !ok {
			next = newTreeDir()
			d.dirs[name] = next
		}
		d = next
	}
	return d, nil
}

// put places nd at names below d, in place of what an earlier entry put there.
func (d *treeDir) put(names []string, nd ipld.Node) error {
	parent, err := d.dir(names[:len(names)-1])
	if err != nil {
		return err
	}
	name := names[len(names)-1]
	if _, ok := parent.dirs[name]; ok {
		return fmt.Errorf("%w: it has %s as a directory and as a file", errNotATree, path.Join(names...))
	}
	parent.entries[name] = nd
	return nil
}

// store adds d and every directory below it to dag, and is d's node.
func (d *treeDir) store(ctx context.Context, dag ipld.DAGService) (ipld.Node, error) {
	dir, err := ufsio.NewDirectory(dag)
	if err != nil {
		return nil, err
	}
	dir.SetCidBuilder(treePrefix)
	for _, name := range slices.Sorted(maps.Keys(d.dirs)) {
		nd, err := d.dirs[name].store(ctx, dag)
		if err != nil {
			return nil, err
		}
		if err := dir.AddChild(ctx, name, nd); err != nil {
			return nil, err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(d.entries)) {
		if err := dir.AddChild(ctx, name, d.entries[name]); err != nil {
			return nil, err
		}
	}
	nd, err := dir.GetNode()
	if err != nil {
		return nil, err
	}
	return nd, dag.Add(ctx, nd)
}

// treeNames is a tar entry's name as the names of the directories down to it, the
// root's own entry none. A name leaving the tree is refused.
func treeNames(name string) ([]string, error) {
	cleaned := path.Clean(strings.TrimPrefix(name, "/"))
	if cleaned == "." {
		return nil, nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || path.IsAbs(name) {
		return nil, fmt.Errorf("%w: it names %q, which is outside it", errNotATree, name)
	}
	return strings.Split(cleaned, "/"), nil
}

// addTree keeps the tar content as a tree, and is its root.
func (b *blocks) addTree(ctx context.Context, content io.Reader) (cid.Cid, error) {
	r := tar.NewReader(content)
	root := newTreeDir()
	for {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return cid.Undef, fmt.Errorf("%w: %w", errNotATree, err)
		}
		names, err := treeNames(h.Name)
		if err != nil {
			return cid.Undef, err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			_, err = root.dir(names)
		case tar.TypeReg:
			err = b.addTreeFile(ctx, root, names, r)
		case tar.TypeSymlink:
			err = b.addTreeLink(ctx, root, names, h.Linkname)
		default:
			err = fmt.Errorf("%w, and its %q is none of them", errNotATree, h.Name)
		}
		if err != nil {
			return cid.Undef, err
		}
	}
	// What follows the tar's end is read through, so a keep's own end is still
	// checked.
	if _, err := io.Copy(io.Discard, content); err != nil {
		return cid.Undef, err
	}
	nd, err := root.store(ctx, b.dag)
	if err != nil {
		return cid.Undef, err
	}
	return nd.Cid(), nil
}

func (b *blocks) addTreeFile(ctx context.Context, root *treeDir, names []string, r io.Reader) error {
	if len(names) == 0 {
		return fmt.Errorf("%w: it has a file where its root is", errNotATree)
	}
	nd, err := b.dag.AddFile(ctx, r, nil)
	if err != nil {
		return err
	}
	return root.put(names, nd)
}

func (b *blocks) addTreeLink(ctx context.Context, root *treeDir, names []string, target string) error {
	if len(names) == 0 {
		return fmt.Errorf("%w: it has a link where its root is", errNotATree)
	}
	data, err := unixfs.SymlinkData(target)
	if err != nil {
		return err
	}
	nd := merkledag.NodeWithData(data)
	if err := nd.SetCidBuilder(treePrefix); err != nil {
		return err
	}
	if err := b.dag.Add(ctx, nd); err != nil {
		return err
	}
	return root.put(names, nd)
}

// entryOf is what a node of a tree is to unixfs; a raw leaf is a file's bytes.
func entryOf(nd ipld.Node) (*unixfs.FSNode, error) {
	pn, ok := nd.(*merkledag.ProtoNode)
	if !ok {
		return unixfs.NewFSNode(unixfs.TRaw), nil
	}
	return unixfs.FSNodeFromBytes(pn.Data())
}

// isTree reports whether nd is a tree's directory.
func isTree(nd ipld.Node) bool {
	fs, err := entryOf(nd)
	return err == nil && (fs.Type() == unixfs.TDirectory || fs.Type() == unixfs.THAMTShard)
}

// treeTar streams the tree under root as a tar, from dag.
func treeTar(ctx context.Context, dag ipld.DAGService, root ipld.Node) io.ReadCloser {
	reader, writer := io.Pipe()
	go func() {
		tw := tar.NewWriter(writer)
		err := writeTree(ctx, tw, dag, "", root)
		if err == nil {
			err = tw.Close()
		}
		writer.CloseWithError(err)
	}()
	return reader
}

// writeTree writes the entries of the directory dir, at prefix, and each below it.
func writeTree(ctx context.Context, tw *tar.Writer, dag ipld.DAGService, prefix string, dir ipld.Node) error {
	d, err := ufsio.NewDirectoryFromNode(dag, dir)
	if err != nil {
		return err
	}
	links, err := d.Links(ctx)
	if err != nil {
		return err
	}
	slices.SortFunc(links, func(a, b *ipld.Link) int { return strings.Compare(a.Name, b.Name) })
	for _, l := range links {
		nd, err := dag.Get(ctx, l.Cid)
		if err != nil {
			return err
		}
		if err := writeEntry(ctx, tw, dag, path.Join(prefix, l.Name), nd); err != nil {
			return err
		}
	}
	return nil
}

func writeEntry(ctx context.Context, tw *tar.Writer, dag ipld.DAGService, name string, nd ipld.Node) error {
	fs, err := entryOf(nd)
	if err != nil {
		return err
	}
	switch fs.Type() {
	case unixfs.TDirectory, unixfs.THAMTShard:
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: name + "/", Mode: 0o755, ModTime: treeEpoch}); err != nil {
			return err
		}
		return writeTree(ctx, tw, dag, name, nd)
	case unixfs.TSymlink:
		return tw.WriteHeader(&tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: string(fs.Data()), Mode: 0o777, ModTime: treeEpoch})
	}
	r, err := ufsio.NewDagReader(ctx, nd, dag)
	if err != nil {
		return err
	}
	defer r.Close()
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Size: int64(r.Size()), Mode: 0o644, ModTime: treeEpoch}); err != nil {
		return err
	}
	_, err = io.Copy(tw, r)
	return err
}
