package cm

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

// claim.go is how a project shows it holds a name: cm signs a claim of (name,
// project) with the cloud's domain key, the project's owner publishes the token as a
// TXT record where claimEntry says, and cm finds it there.

// asProject is project as an id a claim names: a UUID, as auth issues one.
func asProject(project string) (string, error) {
	id, err := uuid.Parse(project)
	if err != nil || id == uuid.Nil {
		return "", fmt.Errorf("cm: %q is not a project id", project)
	}
	return id.String(), nil
}

// claimEntry is where the TXT record of project's claim on fqdn sits: under a label
// of its own, so two projects claiming one name publish apart.
func claimEntry(project, fqdn string) string {
	sum := sha256.Sum256([]byte(project))
	return hex.EncodeToString(sum[:4]) + "." + fqdn
}

// claimAddress is what a claim is for: (fqdn, project), hashed.
func claimAddress(project, fqdn string) string {
	sum := sha256.Sum256([]byte(fqdn + "\x00" + project))
	return hex.EncodeToString(sum[:])
}

// claimBody is a claim's token.
type claimBody struct {
	Address string `json:"address"`
	jwt.RegisteredClaims
}

// signClaim is project's claim on fqdn, signed with the cloud's domain key.
func signClaim(private []byte, project, fqdn string) (string, error) {
	key, err := jwt.ParseECPrivateKeyFromPEM(private)
	if err != nil {
		return "", fmt.Errorf("cm: the domain key: %w", err)
	}
	return jwt.NewWithClaims(jwt.SigningMethodES256, claimBody{Address: claimAddress(project, fqdn)}).SignedString(key)
}

// errNotSigned is a token the key it is checked against did not sign.
var errNotSigned = errors.New("cm: not signed with this key")

// claimed is the address a token claims, when public signed it.
func claimed(token string, public []byte) (string, error) {
	key, err := jwt.ParseECPublicKeyFromPEM(public)
	if err != nil {
		return "", fmt.Errorf("cm: a domain key's public half: %w", err)
	}
	var body claimBody
	if _, err := jwt.ParseWithClaims(token, &body, func(*jwt.Token) (any, error) { return key, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodES256.Alg()})); err != nil {
		return "", errors.Join(errNotSigned, err)
	}
	return body.Address, nil
}
