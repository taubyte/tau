package client

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	pkgcache "github.com/taubyte/tau/pkg/cache"
)

// challenges.go holds DNS-01 values and HTTP-01 answers as cache entries, not
// records: each lives ChallengeTTL unless its order withdraws it first, and
// expires on its own when the order dies with the node that placed it.
//
// One DNS-01 entry per presentation, keyed dns-01/<fqdn>/<presentation id>, so
// two orders proving one name at once — a wildcard and its zone share
// `_acme-challenge.<zone>`, and two nodes may order one name — write different
// keys, and each withdraws only its own.
//
// One HTTP-01 entry per open challenge, keyed http-01/<host>/<token>: the CA
// makes the token for that one challenge, so no two orders write one key, and a
// gateway's request names both.

const challengePrefix = "/challenge"

// ChallengeCache is the replicated cache DNS-01 values live in.
const ChallengeCache = "cm-challenges"

// ChallengeWait bounds how long a reader holding no value waits for one to
// replicate to it.
const ChallengeWait = 5 * time.Second

const challengePoll = 100 * time.Millisecond

var (
	// ErrNoValue is a name with no value presented within the wait.
	ErrNoValue = errors.New("cm: no DNS-01 value is presented for that name")

	// ErrNoAnswer is an HTTP-01 request for a challenge cm holds no answer open
	// for: another token, another host, or one already decided.
	ErrNoAnswer = errors.New("cm: no HTTP-01 challenge is open for that token on that host")
)

// Challenges reads and writes DNS-01 values over this node's copy of the
// replicated challenge store.
type Challenges struct {
	store pkgcache.Store
	cache *pkgcache.Cache
	wait  time.Duration
	// copies is what this node answers another asking for its copy.
	copies *pkgcache.Copies

	mu      sync.Mutex
	present map[string]string

	// also is what Client.Challenges opened for it, closed with it.
	also []io.Closer
}

// Wait is how long a reader holding no value waits for one to replicate to it, in
// place of ChallengeWait.
func (c *Challenges) Wait(d time.Duration) { c.wait = d }

// Close closes what Client.Challenges opened for these challenges.
func (c *Challenges) Close() error {
	var errs []error
	for _, also := range c.also {
		errs = append(errs, also.Close())
	}
	c.also = nil
	return errors.Join(errs...)
}

// Copies is what this node answers another asking for its copy.
func (c *Challenges) Copies() *pkgcache.Copies { return c.copies }

// challengesIn opens the challenge cache over st.
func challengesIn(ctx context.Context, st pkgcache.Store, now func() time.Time) (*Challenges, error) {
	c, err := pkgcache.Open(ctx, st, pkgcache.Config{Prefix: challengePrefix, TTL: ChallengeTTL}, pkgcache.WithClock(now))
	if err != nil {
		return nil, err
	}
	return &Challenges{store: st, cache: c, wait: ChallengeWait, present: map[string]string{}}, nil
}

func namePrefix(fqdn string) string { return ChallengeDNS + "/" + Normal(fqdn) + "/" }

// Present is acme.Presenter's.
func (c *Challenges) Present(ctx context.Context, fqdn, value string) error {
	b := make([]byte, 8)
	rand.Read(b)
	key := namePrefix(fqdn) + hex.EncodeToString(b)
	if err := c.cache.Put(ctx, key, []byte(value)); err != nil {
		return err
	}
	c.mu.Lock()
	c.present[Normal(fqdn)+"\x00"+value] = key
	c.mu.Unlock()
	return nil
}

// CleanUp is acme.Presenter's: it withdraws this node's presentation only.
func (c *Challenges) CleanUp(ctx context.Context, fqdn, value string) error {
	c.mu.Lock()
	id := Normal(fqdn) + "\x00" + value
	key, ok := c.present[id]
	delete(c.present, id)
	c.mu.Unlock()
	if !ok {
		return nil
	}
	return c.cache.Delete(ctx, key)
}

// answerKey is where the answer for token on host is held, false for a host or a
// token no CA would send.
func answerKey(host, token string) (string, bool) {
	host = Normal(host)
	if !hostname(host) || !acmeToken(token) {
		return "", false
	}
	return ChallengeHTTP + "/" + host + "/" + token, true
}

func hostname(name string) bool {
	return name != "" && len(name) <= 253 && !strings.HasPrefix(name, ".") && !strings.Contains(name, "..") &&
		strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789-.") == ""
}

// acmeToken is base64url, as RFC 8555 makes every token.
func acmeToken(token string) bool {
	return token != "" && len(token) <= 256 &&
		strings.Trim(token, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_") == ""
}

// PresentHTTP is acme.HTTPPresenter's: answer is what every gateway serves the CA
// for token on host while the challenge is open.
func (c *Challenges) PresentHTTP(ctx context.Context, host, token, answer string) error {
	key, ok := answerKey(host, token)
	if !ok {
		return fmt.Errorf("cm: %q on %q is no HTTP-01 challenge", token, host)
	}
	return c.cache.Put(ctx, key, []byte(answer))
}

// CleanUpHTTP is acme.HTTPPresenter's: the challenge is decided.
func (c *Challenges) CleanUpHTTP(ctx context.Context, host, token string) error {
	key, ok := answerKey(host, token)
	if !ok {
		return nil
	}
	return c.cache.Delete(ctx, key)
}

// Answer is the HTTP-01 answer this copy holds open for token on host, or
// ErrNoAnswer.
func (c *Challenges) Answer(ctx context.Context, host, token string) (string, error) {
	key, ok := answerKey(host, token)
	if !ok {
		return "", ErrNoAnswer
	}
	answer, err := c.cache.Get(ctx, key)
	switch {
	case errors.Is(err, pkgcache.ErrNotFound):
		return "", ErrNoAnswer
	case err != nil:
		return "", err
	}
	return string(answer), nil
}

// values are the live values for fqdn in this copy — listed from the store
// and not the cache's own index, which counts only what this node wrote.
func (c *Challenges) values(ctx context.Context, fqdn string) ([]string, error) {
	keys, err := c.store.List(ctx, challengePrefix+"/"+namePrefix(fqdn))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, k := range keys {
		value, err := c.cache.Get(ctx, strings.TrimPrefix(k, challengePrefix+"/"))
		if errors.Is(err, pkgcache.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, string(value))
	}
	return out, nil
}

// Challenges are the live DNS-01 values for fqdn. Holding none, it waits up
// to the challenge wait for one to replicate here, and then is ErrNoValue:
// a CA asks only while an order proves the name, so nothing here yet is not
// its absence.
func (c *Challenges) Challenges(ctx context.Context, fqdn string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, c.wait)
	defer cancel()
	for {
		values, err := c.values(ctx, fqdn)
		if err != nil || len(values) > 0 {
			return values, err
		}
		select {
		case <-ctx.Done():
			return nil, ErrNoValue
		case <-time.After(challengePoll):
		}
	}
}
