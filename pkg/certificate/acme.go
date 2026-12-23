package certificate

// ACME is how a cloud issues certificates for its own zone's names, as an
// operator writes it. It is data and nothing else: pkg/certificate/acme builds
// the client from it.
//
// THE ZERO VALUE ISSUES NOTHING. A node is given a CA on purpose — issuing from
// Let's Encrypt is an agreement to its terms, and from anything else is a
// trust decision — so only Enabled turns issuance on.
type ACME struct {
	// Enabled has cm order the certificates of the cloud's own names: its services'
	// and the ones it generates.
	Enabled bool `yaml:"enabled"`

	// Directory is the CA's ACME directory URL. Empty is Let's Encrypt's
	// production directory; anything else is a custom CA (v1's custom-acme
	// switch was "a directory was set").
	Directory string `yaml:"directory"`

	// Email is the account's contact, optional.
	Email string `yaml:"email"`

	// RootCA is a PEM bundle trusted for the directory's TLS, beside the
	// system's. For a private CA.
	RootCA string `yaml:"rootca"`

	// InsecureSkipVerify does not verify the directory's TLS at all. For a
	// test CA only.
	InsecureSkipVerify bool `yaml:"insecureskipverify"`

	// EAB is the external account binding a commercial CA hands out to tie
	// the ACME account to an account it holds. Both halves or neither.
	EAB EAB `yaml:"eab"`
}

// EAB is an external account binding: the key id and the HMAC key the CA
// issued, the key base64url as CAs print it.
type EAB struct {
	KeyID string `yaml:"kid"`
	HMAC  string `yaml:"hmac"`
}

// LetsEncrypt is the production directory an enabled ACME with none uses.
const LetsEncrypt = "https://acme-v02.api.letsencrypt.org/directory"
