package auth

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/genesis"
	"github.com/taubyte/tau/services/auth/token"
	keyring "github.com/taubyte/tau/services/keyring/client"
)

// keys.go is auth's key material and an operator's secrets, kept sealed in the
// database auth already holds (sealed), with keys the keyring holds: the cloud's
// token-signing key, its password pepper and its sealing key (seal.go), which the
// first auth node needing one mints; and the admin's password hash and the OAuth and
// OIDC client secrets, which genesis.yaml carries for auth on the boot that finds it.
//
// EVERY KEY IS THE CLOUD'S, never a node's. Each version is a secret of its own
// (keyring.Minted): two nodes minting at once keep both, every node then signs,
// hashes and seals with the same newest, and what any version made is still read by
// the id it carries -- a token's kid, a hash's pepper, a sealed value's kid.

// The keys auth seals under: one for its own keys and an operator's secrets, one
// for the links' credentials.
const (
	cloudKey = "cloud"
	linksKey = "links"
)

// The cloud's keys, by the names their versions are kept under.
const (
	// SigningSecret is the key access tokens are signed with: an ed25519 key,
	// PKCS#8 PEM.
	SigningSecret = "signing-key"
	// PepperSecret is mixed into every password hash: PepperSize bytes.
	PepperSecret = "pepper"
	// SealingSecret is the key sign-in state is sealed under (seal.go):
	// SealingSize bytes.
	SealingSecret = "sealing-key"
)

const (
	PepperSize  = 32
	SealingSize = 32
)

// AdminSecret is the name genesis.yaml gives the built-in admin's password hash
// (HashAdminPassword) under auth.
const AdminSecret = "admin-password"

// Secret names. A host or provider name never holds a "/".
const (
	secretOAuth = "oauth-"
	secretOIDC  = "oidc-"
)

// OAuthSecretName is the name genesis.yaml gives a forge OAuth app's client secret
// under auth.
func OAuthSecretName(host string) string { return secretOAuth + host }

// OIDCSecretName is the same for an OIDC provider.
func OIDCSecretName(provider string) string { return secretOIDC + provider }

// signing is the cloud's token-signing key, named by its kid.
type signing struct{ issuer string }

func (signing) Mint() ([]byte, error) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

func (s signing) Parse(raw []byte) (*token.Signer, string, error) {
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, "", errors.New("not PEM")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, "", err
	}
	key, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, "", errors.New("not an ed25519 key")
	}
	signer, err := token.NewSigner(s.issuer, key)
	if err != nil {
		return nil, "", err
	}
	return signer, signer.KeyID(), nil
}

// pepper is the cloud's password pepper, named by a digest of it.
type pepper struct{}

func (pepper) Mint() ([]byte, error) { return random(PepperSize) }

func (pepper) Parse(raw []byte) ([]byte, string, error) {
	if len(raw) < PepperSize {
		return nil, "", fmt.Errorf("a pepper is at least %d bytes", PepperSize)
	}
	sum := sha256.Sum256(raw)
	return slices.Clone(raw), hex.EncodeToString(sum[:8]), nil
}

func random(n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	return b, nil
}

// cloudKeys is the cloud's keys and an operator's secrets as auth reads them.
type cloudKeys struct {
	secrets *keyring.Secrets
	signing *keyring.Minted[*token.Signer]
	pepper  *keyring.Minted[[]byte]
	sealing *keyring.Minted[sealingKey]
	// genesis closes once what genesis.yaml carries for auth is kept; nil when it
	// carries nothing for this node.
	genesis chan struct{}
}

func newCloudKeys(s *keyring.Secrets, issuer string) *cloudKeys {
	return &cloudKeys{
		secrets: s,
		signing: keyring.NewMinted[*token.Signer](s, cloudKey, SigningSecret, signing{issuer}),
		pepper:  keyring.NewMinted[[]byte](s, cloudKey, PepperSecret, pepper{}),
		sealing: keyring.NewMinted[sealingKey](s, cloudKey, SealingSecret, sealing{}),
	}
}

// Signer is the cloud's newest token signer.
func (k *cloudKeys) Signer(ctx context.Context) (*token.Signer, error) {
	_, s, err := k.signing.Current(ctx)
	return s, err
}

// PublicKey is the public half of the cloud's signing key kid names.
func (k *cloudKeys) PublicKey(ctx context.Context, kid string) (ed25519.PublicKey, error) {
	s, err := k.signing.Named(ctx, kid)
	if err != nil {
		return nil, err
	}
	return s.Public(), nil
}

// Pepper is the cloud's newest pepper and its id, for a new hash.
func (k *cloudKeys) Pepper(ctx context.Context) (string, []byte, error) {
	return k.pepper.Current(ctx)
}

// PepperNamed is the pepper a stored hash names.
func (k *cloudKeys) PepperNamed(ctx context.Context, id string) ([]byte, error) {
	return k.pepper.Named(ctx, id)
}

// Secret is an operator's secret by name; keyring.ErrNotFound when genesis.yaml
// carried none by that name.
func (k *cloudKeys) Secret(ctx context.Context, name string) ([]byte, error) {
	if k.genesis != nil {
		select {
		case <-k.genesis:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	v, err := k.secrets.Get(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("auth: reading %s: %w", name, err)
	}
	return v, nil
}

// keepGenesis keeps the secrets genesis.yaml carries for auth, on the boot that finds
// one, under whichever keyring discovery finds, until ctx ends; Secret reads none
// before they are kept.
func (k *cloudKeys) keepGenesis(ctx context.Context, f *genesis.File, retry rpc.Retry) {
	part, held := f.Hold(Descriptor.Name)
	kept := make(chan struct{})
	k.genesis = kept
	go func() {
		for name, value := range part {
			for {
				err := retry.Do(ctx, func() error { return k.secrets.Set(ctx, cloudKey, name, []byte(value)) })
				if err == nil {
					break
				}
				if ctx.Err() != nil {
					return
				}
				serviceLog.Warnf("keeping %s from genesis.yaml: %v", name, err)
			}
		}
		close(kept)
		held.Kept()
	}()
}
