package gateway

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/site"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/services/worker/engine"
)

var shopSite = map[string]string{
	"index.html":    "<h1>storefront</h1>",
	"assets/app.js": "console.log(1)",
}

// tarball is what services/plm/artifact stores for a directory output.
func tarball(t testing.TB, files map[string]string) []byte {
	t.Helper()
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	archive := tar.NewWriter(gz)
	for name, body := range files {
		require.NoError(t, archive.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: int64(len(body))}))
		_, err := archive.Write([]byte(body))
		require.NoError(t, err)
	}
	require.NoError(t, archive.Close())
	require.NoError(t, gz.Close())
	return out.Bytes()
}

// storefront is the website's generated name, under the given cloud.
func storefront(t *testing.T, cloud string) string {
	t.Helper()
	p, err := specs.Load(compiled(t))
	require.NoError(t, err)
	for _, host := range p.Hosts() {
		if host.Generated && strings.HasPrefix(host.Fqdn, "storefront.") {
			return host.Fqdn + "." + cloud
		}
	}
	t.Fatal("the fixture's website answers on no generated name")
	return ""
}

func siteServing() site.Serving { return site.Serving{} }

func TestAWebsiteIsItsPackagesFilesServedByAWorker(t *testing.T) {
	h := newHarness(t, Config{CloudFqdn: "tau.example.io"})
	h.Workers.hosting(t, tarball(t, shopSite))
	name := storefront(t, "tau.example.io")

	w := h.do(t, http.MethodGet, "http://"+name+"/", "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, "<h1>storefront</h1>", w.Body.String())
	require.Contains(t, w.Header().Get("Content-Type"), "text/html")

	w = h.do(t, http.MethodGet, "http://"+name+"/assets/app.js", "")
	require.Equal(t, "console.log(1)", w.Body.String())

	// SPA, as the website says: the page's own router renders the route.
	w = h.do(t, http.MethodGet, "http://"+name+"/orders/42", "")
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "<h1>storefront</h1>", w.Body.String())

	w = h.do(t, http.MethodPost, "http://"+name+"/", "")
	require.Equal(t, http.StatusMethodNotAllowed, w.Code)

	require.Empty(t, h.Workers.seen(), "nothing was run to read a file")
	asked := h.Workers.filesAsked()
	require.Len(t, asked, 4, "every request to the route went to a worker")
	require.Equal(t, specs.KindPackage, asked[0].at.Kind)
	require.Equal(t, site.ModeSPA, asked[0].serving.Mode, "with how the route serves the files")
	require.Equal(t, "/orders/42", asked[2].path)
	require.Equal(t, http.MethodPost, asked[3].method)
}

func TestWhatAWorkerSaysOfAPackageIsWhatTheCallerIsTold(t *testing.T) {
	for name, c := range map[string]struct {
		err    error
		status int
		says   string
	}{
		"not built":               {fmt.Errorf("%w: package shop_site", engine.ErrNoArtifact), http.StatusBadGateway, "has not been built"},
		"not in this environment": {fmt.Errorf("%w: package/shop_site", specs.ErrNotFound), http.StatusNotFound, "no package"},
		"unreadable":              {errors.New("no provider for that cid"), http.StatusBadGateway, "could not be read"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, Config{CloudFqdn: "tau.example.io"})
			h.Workers.failFiles(c.err)

			w := h.do(t, http.MethodGet, "http://"+storefront(t, "tau.example.io")+"/", "")
			require.Equal(t, c.status, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), c.says)
			require.NotContains(t, w.Body.String(), "cid", "a public listener says nothing of the deployment")

			// A failure is not remembered: the next request asks again.
			h.Workers.hosting(t, tarball(t, shopSite))
			w = h.do(t, http.MethodGet, "http://"+storefront(t, "tau.example.io")+"/", "")
			require.Equal(t, http.StatusOK, w.Code)
		})
	}
}
