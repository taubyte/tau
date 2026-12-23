package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCertificateUploadSendsTheChainAndKeyOfANamedCertificate(t *testing.T) {
	x := newTester(t)
	x.login()
	x.link("proj-1")
	chain, key := filepath.Join(t.TempDir(), "chain.pem"), filepath.Join(t.TempDir(), "key.pem")
	require.NoError(t, os.WriteFile(chain, []byte(testChain), 0o600))
	require.NoError(t, os.WriteFile(key, []byte("the key"), 0o600))

	require.Contains(t, x.run("certificate", "upload", "example", "--chain", chain, "--key", key, "--dir", x.dir).stderr, "named in the project's configuration")
	x.ok("init", "shop", "--dir", x.dir)
	require.NoError(t, os.MkdirAll(filepath.Join(x.dir, "certificate"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(x.dir, "certificate", "example.yaml"),
		[]byte("id: "+testCertificateID+"\nnames: [example.com, \"*.example.com\"]\nsource: provided\n"), 0o644))

	out := x.ok("certificate", "upload", "example", "--chain", chain, "--key", key, "--dir", x.dir)
	require.Contains(t, out, "example is uploaded")
	require.Contains(t, out, "covers *.example.com, example.com")
	require.Contains(t, out, "expires 2027-01-15T08:00:00Z")
	x.f.mu.Lock()
	require.Equal(t, []byte("the key"), x.f.certificateKey)
	x.f.mu.Unlock()

	var c map[string]any
	require.NoError(t, json.Unmarshal([]byte(x.ok("certificate", "upload", "example", "--chain", chain, "--key", key, "--dir", x.dir, "-o", "json")), &c))
	require.Equal(t, testCertificateID, c["certificate"])
	require.Equal(t, []any{"*.example.com", "example.com"}, c["names"])

	other := filepath.Join(t.TempDir(), "other.pem")
	require.NoError(t, os.WriteFile(other, []byte("another chain"), 0o600))
	require.Contains(t, x.run("certificate", "upload", "example", "--chain", other, "--key", key, "--dir", x.dir).stderr, "does not cover api.example.com")
	require.Contains(t, x.run("certificate", "upload", "nosuch", "--chain", chain, "--key", key, "--dir", x.dir).stderr, `declares no certificate "nosuch"`)
	require.Contains(t, x.run("certificate", "upload", "--chain", chain, "--key", key, "--dir", x.dir).stderr, "a certificate is required")
	require.Contains(t, x.run("certificate", "upload", "example", "--key", key, "--dir", x.dir).stderr, "--chain and --key are required")
	require.Contains(t, x.run("certificate", "upload", "example", "--chain", filepath.Join(t.TempDir(), "missing"), "--key", key, "--dir", x.dir).stderr, "no such file")
	require.Contains(t, x.run("certificate", "upload", "example", "--chain", chain, "--key", filepath.Join(t.TempDir(), "missing"), "--dir", x.dir).stderr, "no such file")
}

func TestDomainCertificatePrintsAProjectsOwnCertificate(t *testing.T) {
	x := newTester(t)
	x.login()
	x.link("proj-1")
	out := x.ok("domain", "certificate", "api.example.com", "--env", "prod", "--dir", x.dir)
	require.Contains(t, out, "certificate "+testCertificateID+", covering *.example.com, example.com")
}
