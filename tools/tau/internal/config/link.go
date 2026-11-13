package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// LinkFile is where a project directory remembers which cloud project it is,
// relative to the directory.
const LinkFile = ".tau/link.yaml"

// Link is a project directory's binding to a cloud project: the project auth
// issued (D69, D73), the profile it is on, and the repositories linked to it, the
// main one first. It holds no credential, so it may be committed or not as the
// developer likes.
type Link struct {
	ProjectID string `yaml:"project_id" json:"project_id"`
	// Name is the project's path, org/space/name.
	Name         string   `yaml:"name" json:"name"`
	Profile      string   `yaml:"profile,omitempty" json:"profile,omitempty"`
	Repositories []string `yaml:"repositories,omitempty" json:"repositories,omitempty"`
}

// Main is the project's main repository, or empty before one is linked.
func (l Link) Main() string {
	if len(l.Repositories) == 0 {
		return ""
	}
	return l.Repositories[0]
}

// ErrNotLinked is a directory no project was made or linked in.
var ErrNotLinked = errors.New("this directory is not bound to a project: run `tau project create`, or pass --project")

func ReadLink(dir string) (*Link, error) {
	data, err := os.ReadFile(filepath.Join(dir, LinkFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotLinked
	}
	if err != nil {
		return nil, err
	}
	var l Link
	if err := yaml.Unmarshal(data, &l); err != nil {
		return nil, fmt.Errorf("reading %s: %w", LinkFile, err)
	}
	if l.ProjectID == "" {
		return nil, ErrNotLinked
	}
	return &l, nil
}

func WriteLink(dir string, l Link) error {
	path := filepath.Join(dir, LinkFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := yaml.Marshal(l)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}
