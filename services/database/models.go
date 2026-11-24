package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/taubyte/tau/pkg/database"
	docengine "github.com/taubyte/tau/pkg/database/engines/document"
	vecengine "github.com/taubyte/tau/pkg/database/engines/vector"
)

// The sql, document and vector models, answered by this node's own connection: a
// sql database's copies meet over the swarm, a document or vector database lives in
// the replicated store every node has, and an external one is somebody else's
// server. Only kv is kept by a raft group, so the others refuse raft by name.

var (
	// ErrStatementFailed is the server refusing a statement (syntax, constraint,
	// permission), told apart from not reaching it so a caller fixes it rather than
	// retries.
	ErrStatementFailed = errors.New("database: the database refused the statement")

	// ErrMalformed is a document, a filter or a meta that is not a JSON object.
	ErrMalformed = errors.New("database: that is not a json object")

	// ErrWrongWidth is a vector of another width than the database's.
	ErrWrongWidth = errors.New("database: that is not this database's vector width")
)

// Secrets resolves the secret a connection's credentials were declared as.
type Secrets interface {
	Secret(ctx context.Context, project, environment, name string) (string, error)
}

// model resolves one database of the model wanted and answers this node's
// connection to it.
func (s *server) model(ctx context.Context, at address, want database.Type) (database.Conn, error) {
	declaration, err := s.declare.of(ctx, at)
	if err != nil {
		return nil, err
	}
	if err := declaration.serves(s.consensus); err != nil {
		return nil, err
	}
	if declaration.spec.Type != want {
		return nil, fmt.Errorf("%w: %s is a %s", ErrWrongModel, at.id, declaration.spec.Type)
	}
	if declaration.spec.Consensus == database.Raft {
		return nil, fmt.Errorf("%w: a raft %s", ErrConsensusUnserved, want)
	}
	if err := s.credentials(ctx, &declaration); err != nil {
		return nil, err
	}

	conn, err := s.engines.open(ctx, at.key(), declaration.revision, declaration.spec)
	if err != nil {
		return nil, err
	}
	// A document or vector database lives in the replicated store, so serving it is
	// holding it, as for kv.
	if want != database.SQL {
		s.own.hold(at.key())
	}
	return conn, nil
}

// credentials reads the secret a declaration names, as "username:password" split on
// the first colon; no colon is a password alone.
func (s *server) credentials(ctx context.Context, d *declared) error {
	if d.credentials == "" {
		return nil
	}
	if s.secrets == nil {
		return fmt.Errorf("%w: no vault to read %q from", ErrNoSecrets, d.credentials)
	}
	value, err := s.secrets.Secret(ctx, d.spec.Project, d.spec.Environment, d.credentials)
	if err != nil {
		return fmt.Errorf("database: reading the credentials for %s/%s: %w", d.spec.Project, d.spec.Environment, err)
	}
	if user, pass, found := strings.Cut(value, ":"); found {
		d.spec.Credentials.Username, d.spec.Credentials.Password = user, pass
		return nil
	}
	d.spec.Credentials.Password = value
	return nil
}

// ErrNoSecrets is a database declaring credentials on a node with no vault.
var ErrNoSecrets = errors.New("database: this node reads no secrets")

func (s *server) sql(ctx context.Context, at address) (database.SQLConn, error) {
	conn, err := s.model(ctx, at, database.SQL)
	if err != nil {
		return nil, err
	}
	out, ok := conn.(database.SQLConn)
	if !ok {
		return nil, fmt.Errorf("%w: no sql surface", ErrWrongModel)
	}
	return out, nil
}

func (s *server) documents(ctx context.Context, at address) (database.DocumentConn, error) {
	conn, err := s.model(ctx, at, database.Document)
	if err != nil {
		return nil, err
	}
	out, ok := conn.(database.DocumentConn)
	if !ok {
		return nil, fmt.Errorf("%w: no document surface", ErrWrongModel)
	}
	return out, nil
}

func (s *server) vectors(ctx context.Context, at address) (database.VectorConn, error) {
	conn, err := s.model(ctx, at, database.Vector)
	if err != nil {
		return nil, err
	}
	out, ok := conn.(database.VectorConn)
	if !ok {
		return nil, fmt.Errorf("%w: no vector surface", ErrWrongModel)
	}
	return out, nil
}

// fenced runs one write behind the release fence, as mutate does for kv.
func (s *server) fenced(at address, do func() error) error {
	key := at.key()
	if !s.own.writing(key) {
		return ErrReleasing
	}
	defer s.own.wrote(key)
	return do()
}

// jsonObject reads a document, a filter or a meta. Empty is none.
func jsonObject(raw []byte) (map[string]any, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrMalformed, err)
	}
	return out, nil
}

// engineError names the engines' own sentinels in this package's words.
func engineError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, docengine.ErrNotFound):
		return fmt.Errorf("%w: %w", ErrNotSet, err)
	case errors.Is(err, docengine.ErrNotAnObject):
		return fmt.Errorf("%w: %w", ErrMalformed, err)
	case errors.Is(err, vecengine.ErrWidth):
		return fmt.Errorf("%w: %w", ErrWrongWidth, err)
	default:
		return err
	}
}
