// Package uploads is a development cloud's door for a developer's build: `tau build`
// carries the tree and what it built, as a bundle, kept as a commit of the repository
// it was uploaded for, in the directory the cloud's configuration names. PLM and its
// builders name the same directory, plm to keep an upload and a builder to read one,
// so it is the door of a cloud whose build runs on one machine.
package uploads

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
)

const manifestFile = "upload.json"

var commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// Dir is the directory uploads are kept in.
type Dir struct{ root string }

// manifest is what an upload is a commit of.
type manifest struct {
	Repository string `json:"repository"`
	Ref        string `json:"ref"`
}

// Open is the uploads kept under root, made if it is not there.
func Open(root string) (*Dir, error) {
	if root == "" {
		return nil, errors.New("uploads: no directory")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return nil, err
	}
	return &Dir{root: abs}, nil
}

// Put keeps a bundle as a commit of repositoryKey at ref. The commit is the bundle's
// hash, so the same build uploaded twice is one commit, and one job.
func (d *Dir) Put(repositoryKey, ref string, bundle io.Reader) (string, error) {
	staged, err := os.MkdirTemp(d.root, ".upload-")
	if err != nil {
		return "", err
	}
	kept := false
	defer func() {
		if !kept {
			os.RemoveAll(staged)
		}
	}()

	sum := sha1.New()
	read := io.TeeReader(bundle, sum)
	if _, err := UnpackBundle(read, staged); err != nil {
		return "", err
	}
	if _, err := io.Copy(io.Discard, read); err != nil {
		return "", err
	}
	commit := hex.EncodeToString(sum.Sum(nil))

	raw, err := json.Marshal(manifest{Repository: repositoryKey, Ref: ref})
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(staged, manifestFile), raw, 0o600); err != nil {
		return "", err
	}

	// A RENAME IS THE COMMIT, so two uploads of one build race to one directory and
	// the loser's copy is dropped.
	if err := os.Rename(staged, filepath.Join(d.root, commit)); err != nil {
		if _, held := d.Held(commit); held {
			return commit, nil
		}
		return "", err
	}
	kept = true
	return commit, nil
}

// Held is the repository an uploaded commit is of, or false when commit is not one.
func (d *Dir) Held(commit string) (string, bool) {
	if !commitPattern.MatchString(commit) {
		return "", false
	}
	raw, err := os.ReadFile(filepath.Join(d.root, commit, manifestFile))
	if err != nil {
		return "", false
	}
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", false
	}
	return m.Repository, true
}

// Tree is where an uploaded commit's tree is.
func (d *Dir) Tree(commit string) string { return filepath.Join(d.root, commit, "tree") }

// Of is the uploaded commit whose tree dir is.
func (d *Dir) Of(dir string) (string, bool) {
	rel, err := filepath.Rel(d.root, dir)
	if err != nil {
		return "", false
	}
	commit, rest := filepath.Split(rel)
	commit = filepath.Clean(commit)
	if rest != "tree" || !commitPattern.MatchString(commit) {
		return "", false
	}
	if _, ok := d.Held(commit); !ok {
		return "", false
	}
	return commit, true
}

// Product opens what an upload carries for a recipe digest.
func (d *Dir) Product(commit, digest string) (io.ReadCloser, bool) {
	if !digestPattern.MatchString(digest) {
		return nil, false
	}
	f, err := os.Open(filepath.Join(d.root, commit, "products", digest))
	if err != nil {
		return nil, false
	}
	return f, true
}
