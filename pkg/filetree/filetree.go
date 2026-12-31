// Package filetree keeps a tar as the tree of its files: each file a DAG of its own,
// cut as a file added to a node's DAG is, under unixfs directories. Two trees
// holding a file with the same bytes hold one DAG of it, which is how two images
// built on one base share its layers. A tree read back is a tar of its files again,
// in name order, the same bytes for the same root, with an entry for each
// directory, one its tar only implied too.
package filetree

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

// ErrNotATree is bytes kept as a tree that are not a tar of one.
var ErrNotATree = errors.New("filetree: a tree is kept from a tar of files, directories and links")

// epoch is every entry's modification time in a tar read back from a tree: a tree
// keeps no times, and a read is the same bytes each time.
var epoch = time.Unix(0, 0)

// prefix is how a tree's directories and links are named, as a node's DAG names a
// file it adds.
var prefix = cid.Prefix{Version: 1, Codec: cid.DagProtobuf, MhType: multihash.SHA2_256, MhLength: -1}

// Writer is where a tree is written: a DAG that adds a file's bytes as its DAG.
type Writer interface {
	ipld.DAGService
	AddFile(ctx context.Context, r io.Reader) (ipld.Node, error)
}

// dir is one directory of a tree being kept: what is in it, by name.
type dir struct {
	dirs    map[string]*dir
	entries map[string]ipld.Node
}

func newDir() *dir {
	return &dir{dirs: map[string]*dir{}, entries: map[string]ipld.Node{}}
}

// at is the directory at names below d, made as it is walked.
func (d *dir) at(names []string) (*dir, error) {
	for i, name := range names {
		if _, ok := d.entries[name]; ok {
			return nil, fmt.Errorf("%w: it has %s as a file and as a directory", ErrNotATree, path.Join(names[:i+1]...))
		}
		next, ok := d.dirs[name]
		if !ok {
			next = newDir()
			d.dirs[name] = next
		}
		d = next
	}
	return d, nil
}

// put places nd at names below d, in place of what an earlier entry put there.
func (d *dir) put(names []string, nd ipld.Node) error {
	parent, err := d.at(names[:len(names)-1])
	if err != nil {
		return err
	}
	name := names[len(names)-1]
	if _, ok := parent.dirs[name]; ok {
		return fmt.Errorf("%w: it has %s as a directory and as a file", ErrNotATree, path.Join(names...))
	}
	parent.entries[name] = nd
	return nil
}

// store adds d and every directory below it to dag, and is d's node.
func (d *dir) store(ctx context.Context, dag ipld.DAGService) (ipld.Node, error) {
	ud, err := ufsio.NewDirectory(dag)
	if err != nil {
		return nil, err
	}
	ud.SetCidBuilder(prefix)
	for _, name := range slices.Sorted(maps.Keys(d.dirs)) {
		nd, err := d.dirs[name].store(ctx, dag)
		if err != nil {
			return nil, err
		}
		if err := ud.AddChild(ctx, name, nd); err != nil {
			return nil, err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(d.entries)) {
		if err := ud.AddChild(ctx, name, d.entries[name]); err != nil {
			return nil, err
		}
	}
	nd, err := ud.GetNode()
	if err != nil {
		return nil, err
	}
	return nd, dag.Add(ctx, nd)
}

// namesOf is a tar entry's name as the names of the directories down to it, the
// root's own entry none. A name leaving the tree is refused.
func namesOf(name string) ([]string, error) {
	cleaned := path.Clean(strings.TrimPrefix(name, "/"))
	if cleaned == "." {
		return nil, nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || path.IsAbs(name) {
		return nil, fmt.Errorf("%w: it names %q, which is outside it", ErrNotATree, name)
	}
	return strings.Split(cleaned, "/"), nil
}

// Add writes the tar content to w as a tree, and is its root. What follows the
// tar's end is read through, so a writer at the other end of a pipe is never left
// waiting.
func Add(ctx context.Context, w Writer, content io.Reader) (cid.Cid, error) {
	r := tar.NewReader(content)
	root := newDir()
	for {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return cid.Undef, fmt.Errorf("%w: %w", ErrNotATree, err)
		}
		names, err := namesOf(h.Name)
		if err != nil {
			return cid.Undef, err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			_, err = root.at(names)
		case tar.TypeReg:
			err = addFile(ctx, w, root, names, r)
		case tar.TypeSymlink:
			err = addLink(ctx, w, root, names, h.Linkname)
		default:
			err = fmt.Errorf("%w, and its %q is none of them", ErrNotATree, h.Name)
		}
		if err != nil {
			return cid.Undef, err
		}
	}
	if _, err := io.Copy(io.Discard, content); err != nil {
		return cid.Undef, err
	}
	nd, err := root.store(ctx, w)
	if err != nil {
		return cid.Undef, err
	}
	return nd.Cid(), nil
}

func addFile(ctx context.Context, w Writer, root *dir, names []string, r io.Reader) error {
	if len(names) == 0 {
		return fmt.Errorf("%w: it has a file where its root is", ErrNotATree)
	}
	nd, err := w.AddFile(ctx, r)
	if err != nil {
		return err
	}
	return root.put(names, nd)
}

func addLink(ctx context.Context, w Writer, root *dir, names []string, target string) error {
	if len(names) == 0 {
		return fmt.Errorf("%w: it has a link where its root is", ErrNotATree)
	}
	data, err := unixfs.SymlinkData(target)
	if err != nil {
		return err
	}
	nd := merkledag.NodeWithData(data)
	if err := nd.SetCidBuilder(prefix); err != nil {
		return err
	}
	if err := w.Add(ctx, nd); err != nil {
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

// IsTree reports whether nd is a tree's directory.
func IsTree(nd ipld.Node) bool {
	fs, err := entryOf(nd)
	return err == nil && (fs.Type() == unixfs.TDirectory || fs.Type() == unixfs.THAMTShard)
}

// Size is how many bytes the files under root hold: root's own when it is a file,
// each file's below it once per name when it is a tree. A link holds none.
func Size(ctx context.Context, dag ipld.DAGService, root cid.Cid) (uint64, error) {
	nd, err := dag.Get(ctx, root)
	if err != nil {
		return 0, err
	}
	return sizeOf(ctx, dag, nd)
}

func sizeOf(ctx context.Context, dag ipld.DAGService, nd ipld.Node) (uint64, error) {
	if _, ok := nd.(*merkledag.ProtoNode); !ok {
		return uint64(len(nd.RawData())), nil
	}
	fs, err := entryOf(nd)
	if err != nil {
		return 0, err
	}
	switch fs.Type() {
	case unixfs.TSymlink:
		return 0, nil
	case unixfs.TDirectory, unixfs.THAMTShard:
	default:
		return fs.FileSize(), nil
	}
	d, err := ufsio.NewDirectoryFromNode(dag, nd)
	if err != nil {
		return 0, err
	}
	links, err := d.Links(ctx)
	if err != nil {
		return 0, err
	}
	var size uint64
	for _, l := range links {
		child, err := dag.Get(ctx, l.Cid)
		if err != nil {
			return 0, err
		}
		n, err := sizeOf(ctx, dag, child)
		if err != nil {
			return 0, err
		}
		size += n
	}
	return size, nil
}

// Tar streams the tree under root as a tar, from dag.
func Tar(ctx context.Context, dag ipld.DAGService, root ipld.Node) io.ReadCloser {
	reader, writer := io.Pipe()
	go func() {
		tw := tar.NewWriter(writer)
		err := writeDir(ctx, tw, dag, "", root)
		if err == nil {
			err = tw.Close()
		}
		writer.CloseWithError(err)
	}()
	return reader
}

// writeDir writes the entries of the directory at, at prefix, and each below it.
func writeDir(ctx context.Context, tw *tar.Writer, dag ipld.DAGService, prefix string, at ipld.Node) error {
	d, err := ufsio.NewDirectoryFromNode(dag, at)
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
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: name + "/", Mode: 0o755, ModTime: epoch}); err != nil {
			return err
		}
		return writeDir(ctx, tw, dag, name, nd)
	case unixfs.TSymlink:
		return tw.WriteHeader(&tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: string(fs.Data()), Mode: 0o777, ModTime: epoch})
	}
	r, err := ufsio.NewDagReader(ctx, nd, dag)
	if err != nil {
		return err
	}
	defer r.Close()
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Size: int64(r.Size()), Mode: 0o644, ModTime: epoch}); err != nil {
		return err
	}
	_, err = io.Copy(tw, r)
	return err
}
