package seer

import (
	"errors"
	"sync"

	"gopkg.in/yaml.v3"
)

// Parsed is documents parsed once and handed to every seer reading the same bytes: two
// seers over two copies of a project parse each file once. What it hands out is
// shared, so a seer given it only reads.
type Parsed struct {
	lock sync.Mutex
	docs map[string]*yaml.Node
}

func NewParsed() *Parsed { return &Parsed{docs: map[string]*yaml.Node{}} }

func (p *Parsed) of(body []byte) *yaml.Node {
	p.lock.Lock()
	defer p.lock.Unlock()
	return p.docs[string(body)]
}

func (p *Parsed) keep(body []byte, doc *yaml.Node) {
	p.lock.Lock()
	defer p.lock.Unlock()
	p.docs[string(body)] = doc
}

// ReadOnly makes a seer that reads documents through p and refuses to write.
func ReadOnly(p *Parsed) Option {
	return func(s *Seer) error {
		s.parsed = p
		return nil
	}
}

var errReadOnly = errors.New("this seer shares the documents it parses, so it only reads")

// failing is a read that fails, for a decoder to meet where reading the file did.
type failing struct{ err error }

func (f failing) Read([]byte) (int, error) { return 0, f.err }
