// Package certificate is what a v2 service that terminates TLS shares about the
// certificates it answers with, every one of them handed over by cm: whether a name
// is one the cloud generated, under its own zone, and a chain and key read out of one
// blob. Issuance is pkg/certificate/acme's, ordered by cm.
//
// Shared because a proxy and a gateway both terminate.
package certificate

import (
	"crypto/tls"
	"encoding/pem"
	"errors"
	"strings"
)

var (
	// ErrNoChain and ErrNoKey are a secret holding half a certificate, said by name.
	ErrNoChain = errors.New("that certificate secret holds no certificate")
	ErrNoKey   = errors.New("that certificate secret holds no private key")
)

// Under reports whether host is a name inside the zone cloudFqdn, never the
// zone itself.
func Under(cloudFqdn, host string) bool {
	return cloudFqdn != "" && strings.HasSuffix(strings.ToLower(host), "."+strings.ToLower(cloudFqdn))
}

// KeyPair splits one PEM blob into the chain and the key. One secret holds both, as a
// Kubernetes TLS secret does. Splitting by block type, not order, accepts a key-first
// blob.
func KeyPair(blob []byte) (tls.Certificate, error) {
	var chain, key []byte

	rest := blob
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type == "CERTIFICATE" {
			chain = append(chain, pem.EncodeToMemory(block)...)
			continue
		}
		if strings.HasSuffix(block.Type, "PRIVATE KEY") && key == nil {
			key = pem.EncodeToMemory(block)
		}
	}

	switch {
	case len(chain) == 0:
		return tls.Certificate{}, ErrNoChain
	case len(key) == 0:
		return tls.Certificate{}, ErrNoKey
	}
	return tls.X509KeyPair(chain, key)
}
