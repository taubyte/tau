package schema_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/fsys"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"gotest.tools/v3/assert"
)

func auditDocs(t *testing.T, r schema.Resolver, docs map[string]string) []schema.Finding {
	t.Helper()
	fs := fsys.NewMem()
	assert.NilError(t, fs.WriteFile("/project.yaml",
		[]byte("environments:\n    prod:\n        branches: [\"*\"]\n"), 0o644))
	for path, body := range standingPackages {
		assert.NilError(t, fs.WriteFile(path, []byte(body), 0o644))
	}
	for path, body := range docs {
		assert.NilError(t, fs.WriteFile(path, []byte(body), 0o644))
	}
	c, err := schema.New(schema.WithProject(testProject), schema.WithVirtual(fs, "/"), schema.WithBranch("main"))
	assert.NilError(t, err)
	obj, _, err := c.Compile(context.Background())
	assert.NilError(t, err)
	return schema.Audit(obj.Flat(), r)
}

// standingPackages are one package per tier, so a probe workload names what it runs
// without each test declaring it.
var standingPackages = map[string]string{
	"/package/img.yaml":  "id: " + idFor("img") + "\noci: {}\nsource:\n    image: img\n",
	"/package/wasm.yaml": "id: " + idFor("wasm") + "\nwasm: {}\n",
	"/package/warp.yaml": "id: " + idFor("warp") + "\nwarp:\n    language: javascript\n    entry: worker.js\n",
	"/package/site.yaml": "id: " + idFor("site") + "\nassets: {}\n",
}

func has(t *testing.T, found []schema.Finding, sev schema.Severity, substr string) {
	t.Helper()
	for _, f := range found {
		if f.Severity == sev && strings.Contains(f.Title, substr) {
			return
		}
	}
	t.Fatalf("no %s finding containing %q; got %v", sev, substr, found)
}

func hasNo(t *testing.T, found []schema.Finding, substr string) {
	t.Helper()
	for _, f := range found {
		if strings.Contains(f.Title, substr) {
			t.Fatalf("unexpected finding %q", f)
		}
	}
}

const appBody = "id: 6dfadd7a-8f79-882d-b5d2-099f33c4c7d8\npackage: img\nexecution:\n    memory: 1MB\nscale:\n    min: 1\n    max: 1\n"

func TestAuditReachability(t *testing.T) {
	found := auditDocs(t, nil, map[string]string{"/service/lonely.yaml": appBody})
	has(t, found, schema.Broken, "nothing reaches it")

	found = auditDocs(t, nil, map[string]string{
		"/sync/work.yaml": "id: b7d433ce-1198-8649-9e86-65b495af8899\nqueue:\n    consensus: raft\n    visibility_timeout: 30s\n",
		"/service/w.yaml": appBody + "ports:\n    work:\n        number: 8080\nsync:\n    work:\n        ops: [receive]\n        deliver:\n            port: work\n            path: /w\n",
	})
	has(t, found, schema.Note, "nothing fronts it, and nothing needs to")
	hasNo(t, found, "nothing reaches it")
}

func TestAuditDelivery(t *testing.T) {
	found := auditDocs(t, nil, map[string]string{
		"/sync/work.yaml": "id: b7d433ce-1198-8649-9e86-65b495af8899\nqueue:\n    consensus: raft\n    visibility_timeout: 30s\n",
		"/service/w.yaml": appBody + "sync:\n    work:\n        ops: [receive]\n",
	})
	has(t, found, schema.Broken, "declares no deliver port")

	found = auditDocs(t, nil, map[string]string{
		"/sync/work.yaml":  "id: b7d433ce-1198-8649-9e86-65b495af8899\nqueue:\n    consensus: raft\n    visibility_timeout: 30s\n",
		"/function/f.yaml": "id: 2dc0e53b-a21a-8576-87ed-bbb7900e9bcb\npackage: wasm\nexecution: {call: c, timeout: 1s, memory: 1MB}\nsync:\n    work:\n        ops: [receive]\n",
	})
	hasNo(t, found, "deliver port")
}

func TestAuditVariables(t *testing.T) {
	found := auditDocs(t, nil, map[string]string{
		"/service/a.yaml": appBody + "variables:\n    X:\n        value: x\n",
	})
	hasNo(t, found, "variable")
}

// refusing says no to every external question, so the edge cases run with no
// network.
type refusing struct{}

func (refusing) ZoneDelegated(fqdn string) error { return errors.New("no NS records point here") }
func (refusing) ImagePullable(image, secret string) error {
	if secret == "" {
		return errors.New("private registry and no pull secret")
	}
	return nil
}

func TestAuditAsksTheResolver(t *testing.T) {
	docs := map[string]string{
		"/service/a.yaml": appBody,
		"/zone/z.yaml":    "id: ef9d2190-bc23-8f1f-b2bd-795167dbb307\nfqdn: example.com\n",
	}

	// the stub answers yes, so neither is reported
	found := auditDocs(t, nil, docs)
	hasNo(t, found, "does not answer here")
	hasNo(t, found, "cannot be pulled")

	found = auditDocs(t, refusing{}, docs)
	has(t, found, schema.Broken, "does not answer here")
	has(t, found, schema.Broken, "cannot be pulled")
}

func TestAuditOfTheExample(t *testing.T) {
	c, err := schema.New(schema.WithProject(testProject), schema.WithLocal("../fixtures/basic"), schema.WithBranch("main"))
	assert.NilError(t, err)
	obj, _, err := c.Compile(context.Background())
	assert.NilError(t, err)

	// The example names more regions than one cloud has, to exercise the syntax; it
	// must not be broken.
	flat := obj.Flat()
	for _, f := range schema.Audit(flat, nil, schema.WithRegions(schema.Preview(schema.RegionsNamed(flat)...))) {
		assert.Assert(t, f.Severity != schema.Broken, "the example must compile to something that works: %v", f)
	}
}

func TestAuditMountedSite(t *testing.T) {
	gw := func(extra string) string {
		return "id: 8d549006-918a-8c67-b9d7-597d6b1375f6\nroutes:\n    - path: /docs\n" + extra + "      handler:\n          package:\n              name: site\n"
	}

	found := auditDocs(t, nil, map[string]string{"/gateway/g.yaml": gw("")})
	has(t, found, schema.Check, "does not strip the prefix")

	found = auditDocs(t, nil, map[string]string{"/gateway/g.yaml": gw("      strip_prefix: true\n")})
	hasNo(t, found, "strip the prefix")

	// and at the root there is no prefix to strip
	found = auditDocs(t, nil, map[string]string{
		"/gateway/g.yaml": "id: 8d549006-918a-8c67-b9d7-597d6b1375f6\nroutes:\n    - path: /\n      handler:\n          package:\n              name: site\n",
	})
	hasNo(t, found, "strip the prefix")
}

func TestAuditServedPackages(t *testing.T) {
	gw := func(pkg string) string {
		return "id: 8d549006-918a-8c67-b9d7-597d6b1375f6\nroutes:\n    - path: /\n      handler:\n          package:\n              name: " + pkg + "\n"
	}
	for _, pkg := range []string{"wasm", "warp", "img"} {
		has(t, auditDocs(t, nil, map[string]string{"/gateway/g.yaml": gw(pkg)}), schema.Broken, "serves package "+pkg)
	}
	hasNo(t, auditDocs(t, nil, map[string]string{"/gateway/g.yaml": gw("site")}), "serves package")
}

func TestAWebsiteOfAnythingButFilesIsRefusedWhereItWasWritten(t *testing.T) {
	found := auditDocs(t, nil, map[string]string{
		"/website/app.yaml": "id: " + idFor("app") + "\npackage: wasm\n",
	})
	has(t, found, schema.Broken, "serves package wasm")
	n := 0
	for _, f := range found {
		if strings.Contains(f.Title, "serves package") {
			n++
			assert.Equal(t, f.Kind, "website", "said on the website, not on the gateway it became")
		}
	}
	assert.Equal(t, n, 1)
}

// loweredGateway is the gateway a website became, in the website's own scope.
func loweredGateway(t *testing.T, flat map[string]any) map[string]any {
	t.Helper()
	site := only(t, resources(t, flat, "website"))
	gateways, ok := site["gateway"].(map[string]any)
	assert.Assert(t, ok, "the website produced no gateway: %v", site)
	return only(t, gateways)
}

// compileWebsite compiles one website beside the standing packages, its zone's every
// name covered by one certificate, and the zone injecting www onto it.
func compileWebsite(t *testing.T, website string) map[string]any {
	t.Helper()
	return compileSite(t, website, `[example.com, "*.example.com"]`, "www")
}

// compileSite compiles one website beside the standing packages and the certificate
// example-com, covering names, with the zone injecting label onto it; none when label
// is empty.
func compileSite(t *testing.T, website, names, label string) map[string]any {
	t.Helper()
	fs := fsys.NewMem()
	assert.NilError(t, fs.WriteFile("/project.yaml",
		[]byte("environments:\n    prod:\n        branches: [\"*\"]\n"), 0o644))
	for name, body := range standingPackages {
		assert.NilError(t, fs.WriteFile(name, []byte(body), 0o644))
	}
	zone := "id: " + idFor("example-com") + "\nfqdn: example.com\n"
	if label != "" {
		zone += "inject:\n    - name: \"" + label + "\"\n      to:\n          website: app\n"
	}
	assert.NilError(t, fs.WriteFile("/zone/example-com.yaml", []byte(zone), 0o644))
	assert.NilError(t, fs.WriteFile("/certificate/example-com.yaml", []byte("id: "+idFor("certificate/example-com")+"\nnames: "+names+"\n"), 0o644))
	assert.NilError(t, fs.WriteFile("/website/app.yaml", []byte(website), 0o644))
	c, err := schema.New(schema.WithProject(testProject), schema.WithVirtual(fs, "/"), schema.WithBranch("main"))
	assert.NilError(t, err)
	obj, _, err := c.Compile(context.Background())
	assert.NilError(t, err)
	return obj.Flat()
}

// A name a zone injects is served with the certificate covering it: the same name,
// whatever its case or root dot, or a wildcard over its first label. A certificate
// covers names in the project's zones only, and a generated name needs none.
func TestACertificateCoversWhatNamesIt(t *testing.T) {
	site := "id: " + idFor("app") + "\npackage: site\n"
	uncovered := "zone: injects www.example.com onto gateway app, and no certificate of the project covers it"
	type testCase struct{ name, label, names, broken string }
	for _, c := range []testCase{
		{"a wildcard over its first label", "www", `["*.example.com"]`, ""},
		{"the apex, by name", "@", `[example.com]`, ""},
		{"the same name, in another case and with the root's dot", "www", `["WWW.Example.com."]`, ""},
		{"a wildcard under another name", "www", `["*.shop.example.com"]`, uncovered},
		{"another name", "www", `[api.example.com]`, uncovered},
		{"a name in no zone of the project", "www", `[www.example.com, shop.example.org]`, "certificate: covers shop.example.org, which is in no zone of this project"},
		{"a generated name alone", "", `[example.com]`, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			var broken []string
			for _, f := range schema.Audit(compileSite(t, site, c.names, c.label), nil) {
				if f.Severity == schema.Broken {
					broken = append(broken, f.Kind+": "+f.Title)
				}
			}
			if c.broken == "" {
				assert.Assert(t, len(broken) == 0, "%v", broken)
				return
			}
			assert.DeepEqual(t, broken, []string{c.broken})
		})
	}
}

func TestACertificateNameMustBeADNSName(t *testing.T) {
	fs := fsys.NewMem()
	assert.NilError(t, fs.WriteFile("/project.yaml", []byte("environments:\n    prod:\n        branches: [\"*\"]\n"), 0o644))
	assert.NilError(t, fs.WriteFile("/certificate/c.yaml", []byte("id: "+idFor("certificate/c")+"\nnames: [\"shop example\"]\n"), 0o644))
	c, err := schema.New(schema.WithProject(testProject), schema.WithVirtual(fs, "/"), schema.WithBranch("main"))
	assert.NilError(t, err)
	_, _, err = c.Compile(context.Background())
	assert.ErrorContains(t, err, `"shop example" is not a name`)
}

// route is a gateway's one route.
func route(gw map[string]any) map[string]any {
	routes, _ := gw["routes"].([]any)
	if len(routes) != 1 {
		return nil
	}
	r, _ := routes[0].(map[string]any)
	return r
}

func TestAWebsiteCompilesIntoTheGatewayThatServesItsPackage(t *testing.T) {
	flat := compileWebsite(t, "id: "+idFor("app")+"\npackage: site\npath: /docs\nserve:\n    mode: spa\n")

	gw := loweredGateway(t, flat)
	assert.Equal(t, gw["name"], "app", "the gateway is the website's, under its name")
	app := idOfName(t, flat, "gateway", "app")
	var at []string
	for _, r := range schema.ReachableNames(flat) {
		if r.ID == app {
			at = append(at, r.Name)
		}
	}
	assert.DeepEqual(t, at, []string{schema.GeneratedLabel(app), "www"})
	assert.Equal(t, nested(route(gw), "path"), "/docs")
	assert.Equal(t, nested(route(gw), "strip_prefix"), true, "a site is built for /")
	assert.Equal(t, nested(route(gw), "handler", "kind"), "package")
	assert.Equal(t, nested(route(gw), "handler", "name"), "/site", "the handler is the website's package, by its path from the root")
	assert.Equal(t, nested(route(gw), "handler", "mode"), "spa")
	assert.Equal(t, nested(route(gw), "handler", "index"), "index.html", "the website's default carries over")
}

func TestAWebsiteAtTheRootTakesTheDefaults(t *testing.T) {
	flat := compileSite(t, "id: "+idFor("app")+"\npackage: site\n", `[example.com]`, "")

	gw := loweredGateway(t, flat)
	assert.Equal(t, nested(route(gw), "path"), "/")
	assert.Equal(t, nested(route(gw), "handler", "mode"), "static")
}

func TestAuditHostWorlds(t *testing.T) {
	fn := func(world string) string {
		body := "id: 2dc0e53b-a21a-8576-87ed-bbb7900e9bcb\npackage: wasm\nexecution: {call: c, timeout: 1s, memory: 1MB}\n"
		if world != "" {
			body += "implements: " + world + "\n"
		}
		return body
	}
	gw := "id: 8d549006-918a-8c67-b9d7-597d6b1375f6\nroutes:\n    - path: /\n      handler:\n          service:\n              name: a\n              port: p\ntransformer: t\n"
	app := appBody + "ports:\n    p:\n        number: 80\n"

	// built for a gateway, used by a gateway
	found := auditDocs(t, nil, map[string]string{
		"/function/t.yaml": fn("gateway-transformer"), "/gateway/g.yaml": gw, "/service/a.yaml": app,
	})
	hasNo(t, found, "is used as a")

	// built as a plain handler, used as a transformer
	found = auditDocs(t, nil, map[string]string{
		"/function/t.yaml": fn(""), "/gateway/g.yaml": gw, "/service/a.yaml": app,
	})
	has(t, found, schema.Broken, "is used as a gateway-transformer")

	// a proxy's authorizer is asked about a connection, a world of its own
	found = auditDocs(t, nil, map[string]string{
		"/function/t.yaml": fn("http-authorizer"),
		"/service/a.yaml":  app,
		"/proxy/p.yaml":    "id: 09b83a85-a957-8020-b4be-3f4bc085572b\nauthorizer: t\nforward:\n    service:\n        name: a\n        port: p\n",
	})
	has(t, found, schema.Broken, "is used as a proxy-authorizer by proxy/p authorizer, and implements http-authorizer")
}

func TestAuditHostWorldsReachesEveryUse(t *testing.T) {
	fn := func(world string) string {
		b := "id: 8d549006-918a-8c67-b9d7-597d6b1375f6\npackage: wasm\nexecution:\n    call: c\n    timeout: 1s\n    memory: 1MB\n"
		if world != "" {
			b += "implements: " + world + "\n"
		}
		return b
	}
	cacheWith := func(validator string) string {
		return "id: 968fc9c9-4c6b-8092-945d-a87bcf308147\nsize: 32MB\nttl: 24h\nconsensus: crdt\ninstances:\n    limit: 0\n    validator: " + validator + "\n"
	}
	routeRouter := func(router string) string {
		return "id: b7d433ce-1198-8649-9e86-65b495af8899\nrouter: " + router + "\n"
	}

	// An admission validator built as a plain handler.
	found := auditDocs(t, nil, map[string]string{"/function/v.yaml": fn(""), "/cache/c.yaml": cacheWith("v")})
	has(t, found, schema.Broken, "is used as a instance-validator")

	// Built for the job: no finding.
	found = auditDocs(t, nil, map[string]string{"/function/v.yaml": fn("instance-validator"), "/cache/c.yaml": cacheWith("v")})
	hasNo(t, found, "instance-validator")

	// A PER-ROUTE router, which is a different key from the gateway-wide one.
	found = auditDocs(t, nil, map[string]string{"/function/r.yaml": fn("authorizer"), "/gateway/g.yaml": routeRouter("r")})
	has(t, found, schema.Broken, "is used as a gateway-router")

	found = auditDocs(t, nil, map[string]string{"/function/r.yaml": fn("gateway-router"), "/gateway/g.yaml": routeRouter("r")})
	hasNo(t, found, "is used as a")

	// A NAME THAT RESOLVES TO NOTHING COMPILES CLEAN. Ref() drops it rather than
	// refusing it, on both branches, which is why the audit has to say so.
	found = auditDocs(t, nil, map[string]string{"/cache/c.yaml": cacheWith("ghost")})
	has(t, found, schema.Broken, "does not exist")

	found = auditDocs(t, nil, map[string]string{"/gateway/g.yaml": routeRouter("ghost")})
	has(t, found, schema.Broken, "does not exist")
}

func TestAuditHandlerPorts(t *testing.T) {
	found := auditDocs(t, nil, map[string]string{
		"/gateway/g.yaml": "id: 8d549006-918a-8c67-b9d7-597d6b1375f6\nroutes:\n    - path: /\n      handler:\n          package:\n              name: site\n              port: http\n",
	})
	has(t, found, schema.Broken, "names port \"http\" on a package")
}

// A port is reached by name, so a name the service does not declare is refused,
// wherever it is written: on the service's own probes and deliveries, and on
// whatever reaches the service.
func TestAPortNameMustBeDeclared(t *testing.T) {
	const svc = appBody + "ports:\n    http:\n        number: 80\n    smtp:\n        number: 25\n"
	const queue = "id: b7d433ce-1198-8649-9e86-65b495af8899\nqueue:\n    consensus: raft\n    visibility_timeout: 30s\n"
	reaching := map[string]string{
		"gateway": "/gateway/g.yaml", "proxy": "/proxy/p.yaml", "channel": "/channel/c.yaml", "model": "/model/m.yaml",
	}
	at := func(kind, port string) string {
		switch kind {
		case "gateway":
			return "id: 8d549006-918a-8c67-b9d7-597d6b1375f6\nroutes:\n    - path: /\n      handler:\n          service:\n              name: mailer\n              port: " + port + "\n"
		case "proxy":
			return "id: 2dc0e53b-a21a-8576-87ed-bbb7900e9bcb\nforward:\n    service:\n        name: mailer\n        port: " + port + "\n"
		case "channel":
			return "id: 0bf55e66-31eb-8a3d-9e59-09168bed0b73\nprotocol: reserve\nserve:\n    service:\n        name: mailer\n        port: " + port + "\n"
		}
		return "id: 8c90b87c-bf37-86b5-b34d-1e86b1eeea2b\nidentifier: x\nformat: openai\ninference:\n    local:\n        name: mailer\n        port: " + port + "\n"
	}

	for kind, path := range reaching {
		found := auditDocs(t, nil, map[string]string{"/service/mailer.yaml": svc, path: at(kind, "smpt")})
		has(t, found, schema.Broken, `reaches port "smpt" on service mailer, which declares http, smtp`)

		found = auditDocs(t, nil, map[string]string{"/service/mailer.yaml": svc, path: at(kind, "smtp")})
		hasNo(t, found, "reaches port")
	}

	found := auditDocs(t, nil, map[string]string{
		"/service/mailer.yaml": svc + "readiness:\n    http:\n        port: htp\n        path: /ready\nliveness:\n    http:\n        port: http\n        path: /live\n",
	})
	has(t, found, schema.Broken, `its readiness probe names port "htp", which declares http, smtp`)
	hasNo(t, found, "liveness probe names")

	found = auditDocs(t, nil, map[string]string{
		"/sync/work.yaml":      queue,
		"/service/mailer.yaml": svc + "sync:\n    work:\n        ops: [receive]\n        deliver:\n            port: work\n            path: /\n",
	})
	has(t, found, schema.Broken, `its delivery from sync/work names port "work", which declares http, smtp`)

	found = auditDocs(t, nil, map[string]string{
		"/service/bare.yaml": appBody,
		"/proxy/p.yaml":      "id: 2dc0e53b-a21a-8576-87ed-bbb7900e9bcb\nforward:\n    service:\n        name: bare\n        port: http\n",
	})
	has(t, found, schema.Broken, `reaches port "http" on service bare, which declares no port`)
}

func TestAuditVariableAsFile(t *testing.T) {
	found := auditDocs(t, nil, map[string]string{
		"/service/a.yaml": appBody + "variables:\n    CERT:\n        value: pem\n        as: file\n",
	})
	has(t, found, schema.Broken, "names no path")

	found = auditDocs(t, nil, map[string]string{
		"/service/a.yaml": appBody + "variables:\n    CERT:\n        value: pem\n        as: file\n        path: /etc/tls/cert.pem\n",
	})
	hasNo(t, found, "names no path")
}

func TestAuditGhostFunctions(t *testing.T) {
	found := auditDocs(t, nil, map[string]string{
		"/service/a.yaml": appBody + "ports:\n    p:\n        number: 80\n",
		"/gateway/g.yaml": "id: 8d549006-918a-8c67-b9d7-597d6b1375f6\nroutes:\n    - path: /\n      handler:\n          service:\n              name: a\n              port: p\ntransformer: ghost\n",
		"/cache/c.yaml":   "id: 968fc9c9-4c6b-8092-945d-a87bcf308147\nsize: 1MB\nconsensus: crdt\nauthorizer: alsoghost\n",
	})
	has(t, found, schema.Broken, "is named as a gateway-transformer by gateway/g transformer, and does not exist")
	has(t, found, schema.Broken, "is named as a authorizer by cache/c authorizer, and does not exist")
}

func TestAVolumeMayBeSharedByManyWriters(t *testing.T) {
	const vol = "id: 968fc9c9-4c6b-8092-945d-a87bcf308147\nquota: 1GB\n"
	mount := func(op string) string {
		return appBody + "volume:\n    data:\n        ops: [" + op + "]\n        path: /data\n"
	}

	found := auditDocs(t, nil, map[string]string{
		"/volume/data.yaml": vol,
		"/service/a.yaml":   mount("mount-rw"),
		"/service/b.yaml":   strings.Replace(mount("mount-rw"), "6dfadd7a-8f79-882d-b5d2-099f33c4c7d8", "8d549006-918a-8c67-b9d7-597d6b1375f6", 1),
	})
	hasNo(t, found, "mounted for writing")
	hasNo(t, found, "may run")

	found = auditDocs(t, nil, map[string]string{
		"/volume/data.yaml": vol,
		"/service/a.yaml":   strings.Replace(mount("mount-rw"), "max: 1\n", "max: 10\n", 1),
	})
	hasNo(t, found, "instances")

	ro, rw := false, false
	for _, v := range schema.OpsOf("volume") {
		switch v.Name {
		case "mount-ro":
			ro = v.Mounted
		case "mount-rw":
			rw = v.Mounted
		}
	}
	assert.Assert(t, ro && rw, "a volume declares a read mount and a write mount: %v", schema.OpsOf("volume"))
}

// A stateless service mounts no volume, for reading or for writing: its instances
// come and go wherever the platform puts them, and a volume is one owner's. A
// stateful one may, and a stateless one reaching anything else is not refused.
func TestAStatelessServiceMountsNoVolume(t *testing.T) {
	const vol = "id: 968fc9c9-4c6b-8092-945d-a87bcf308147\nquota: 1GB\n"
	const db = "id: 2a36498e-808b-8101-a0fd-38cc074805ad\nkv:\n    distributed:\n        size: 1MB\n        consensus: crdt\n"
	mounting := func(stateless, op string) string {
		return appBody + stateless + "volume:\n    data:\n        ops: [" + op + "]\n        path: /data\n"
	}

	for _, op := range []string{"mount-rw", "mount-ro"} {
		found := auditDocs(t, nil, map[string]string{
			"/volume/data.yaml": vol,
			"/service/a.yaml":   mounting("stateless: true\n", op),
		})
		f := findOne(t, found, "is stateless and mounts volume/data")
		assert.Equal(t, f.Severity, schema.Broken, op)
		assert.Equal(t, f.Kind, "service")
		assert.Equal(t, f.Name, "a")
		assert.Equal(t, f.ID, "6dfadd7a-8f79-882d-b5d2-099f33c4c7d8", "the finding is not the service's")
	}

	for name, docs := range map[string]map[string]string{
		"stateful": {"/volume/data.yaml": vol, "/service/a.yaml": mounting("", "mount-rw")},
		"said so":  {"/volume/data.yaml": vol, "/service/a.yaml": mounting("stateless: false\n", "mount-rw")},
		"no mount": {"/database/d.yaml": db, "/service/a.yaml": appBody + "stateless: true\ndatabase:\n    d:\n        ops: [get, put]\n"},
	} {
		t.Run(name, func(t *testing.T) {
			hasNo(t, auditDocs(t, nil, docs), "is stateless")
		})
	}
}

func TestAuditReportsALoweringFaultAgainstItsSource(t *testing.T) {
	const wf = "id: 8d549006-918a-8c67-b9d7-597d6b1375f6\nstart: reserve\nsteps:\n    - name: reserve\n      call:\n          function: %s\n      attempts: 2\n"

	found := auditDocs(t, nil, map[string]string{
		"/function/reserve.yaml":  "id: 2dc0e53b-a21a-8576-87ed-bbb7900e9bcb\npackage: wasm\nexecution: {call: c, timeout: 1s, memory: 1MB}\n",
		"/workflow/checkout.yaml": strings.Replace(wf, "%s", "reserve", 1),
	})
	hasNo(t, found, "does not exist")

	found = auditDocs(t, nil, map[string]string{
		"/function/reserve.yaml":  "id: 2dc0e53b-a21a-8576-87ed-bbb7900e9bcb\npackage: wasm\nexecution: {call: c, timeout: 1s, memory: 1MB}\n",
		"/workflow/checkout.yaml": strings.Replace(wf, "%s", "resrve", 1),
	})
	f := findOne(t, found, "does not exist")
	assert.Equal(t, f.Kind, "workflow", "the finding names what the author wrote")
	assert.Equal(t, f.Name, "checkout")
	assert.Assert(t, strings.Contains(f.Detail, "steps/0"), "and which step: %s", f.Detail)
	assert.Assert(t, strings.Contains(f.Detail, "function/checkout-reserve"), "and which part of the lowering: %s", f.Detail)
}

func findOne(t *testing.T, found []schema.Finding, contains string) schema.Finding {
	t.Helper()
	for _, f := range found {
		if strings.Contains(f.Title, contains) {
			return f
		}
	}
	t.Fatalf("no finding containing %q; got %v", contains, found)
	return schema.Finding{}
}

func TestLoweredOpsAreVerbsOfTheirTarget(t *testing.T) {
	assert.DeepEqual(t, schema.CheckLoweredOps(schema.CompileRoot()), []string(nil))

	// and it has to actually catch one, or passing means nothing
	bad := schema.Root(nil, schema.DefineGroup("workflow",
		schema.DefineIter(nil, schema.Lowers(
			schema.Into("sync",
				schema.Named(schema.Text("x")),
				schema.Reaches("consume", schema.From("function", schema.Text("f"))),
			),
		))))
	problems := schema.CheckLoweredOps(bad)
	assert.Equal(t, len(problems), 1, "got %v", problems)
	assert.Assert(t, strings.Contains(problems[0], `"consume"`), problems[0])
	assert.Assert(t, strings.Contains(problems[0], "receive"), "it names what a queue does: %s", problems[0])
}

type recorder struct{ pulls map[string]string }

func (r *recorder) ZoneDelegated(string) error { return nil }
func (r *recorder) ImagePullable(image, pullSecret string) error {
	if r.pulls == nil {
		r.pulls = map[string]string{}
	}
	r.pulls[image] = pullSecret
	return nil
}

func TestPullSecretReachesTheResolver(t *testing.T) {
	c, err := schema.New(schema.WithProject(testProject), schema.WithLocal("../fixtures/basic"), schema.WithBranch("main"))
	assert.NilError(t, err)
	obj, _, err := c.Compile(context.Background())
	assert.NilError(t, err)

	r := &recorder{}
	schema.Audit(obj.Flat(), r)
	assert.Assert(t, len(r.pulls) > 0, "no image was checked at all")

	// exactly one image in the fixture is pulled with a credential
	withSecret := 0
	for image, secret := range r.pulls {
		if secret != "" {
			withSecret++
			assert.Assert(t, uuid.Validate(secret) == nil,
				"%s was checked with %q, which is not a resolved secret id", image, secret)
		}
	}
	assert.Equal(t, withSecret, 1, "the audit asked about every image anonymously: %v", r.pulls)
}

func TestAuditAuthoredBuiltin(t *testing.T) {
	fs := fsys.NewMem()
	assert.NilError(t, copyTree(fs, "../fixtures/basic", "/"))
	assert.NilError(t, fs.WriteFile("/package/loop.yaml", []byte(
		"id: 2dc0e53b-a21a-8576-87ed-bbb7900e9bcb\n"+
			"wasm: {}\n"+
			"source:\n    builtin: does_not_exist\n"), 0o644))
	c, err := schema.New(schema.WithProject(testProject), schema.WithVirtual(fs, "/"), schema.WithBranch("main"))
	assert.NilError(t, err)
	obj, _, err := c.Compile(context.Background())
	assert.NilError(t, err, "it compiles - which is the point")

	var found *schema.Finding
	for _, f := range schema.Audit(obj.Flat(), nil) {
		if f.Kind == "package" && f.Name == "loop" {
			found = &f
			break
		}
	}
	assert.Assert(t, found != nil, "an authored builtin was not reported")
	assert.Equal(t, found.Severity, schema.Broken)
	assert.Assert(t, strings.Contains(found.Title, "does_not_exist"), "%q", found.Title)

	// and the agents and workflow steps the fixture lowers are NOT reported, because
	// a lowering is exactly who may write it
	for _, f := range schema.Audit(obj.Flat(), nil) {
		assert.Assert(t, !strings.Contains(f.Title, "built-in program \"agent\""), "%v", f)
		assert.Assert(t, !strings.Contains(f.Title, "built-in program \"step\""), "%v", f)
	}
}

func TestATargetWithNoNameIsRefused(t *testing.T) {
	type testCase struct{ name, path, doc, contains string }
	for _, tc := range []testCase{
		{"a gateway's handler", "/gateway/ask.yaml",
			"id: c1dca2d7-8956-8cbb-ad51-e0056e796a49\nroutes:\n    - path: /\n      handler:\n          agent: {}\n",
			"handler/agent/name"},
		{"a proxy's forward", "/proxy/postgres.yaml",
			"id: 09b83a85-a957-8020-b4be-3f4bc085572b\nservice: postgres\nforward:\n    service: {}\n",
			"forward/service/name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := fsys.NewMem()
			assert.NilError(t, copyTree(fs, "../fixtures/basic", "/"))
			assert.NilError(t, fs.WriteFile(tc.path, []byte(tc.doc), 0o644))
			c, err := schema.New(schema.WithProject(testProject), schema.WithVirtual(fs, "/"), schema.WithBranch("main"))
			assert.NilError(t, err)
			_, _, err = c.Compile(context.Background())
			assert.ErrorContains(t, err, tc.contains)
		})
	}
}

func TestDatabaseOpsAreItsTypesNotTheUnion(t *testing.T) {
	const fn = "id: 2dc0e53b-a21a-8576-87ed-bbb7900e9bcb\npackage: /wasm\nexecution: {call: c, timeout: 1s, memory: 1MB}\n"
	kv := "id: 2a36498e-808b-8101-a0fd-38cc074805ad\nkv:\n    distributed:\n        size: 1MB\n        consensus: crdt\n"
	vec := "id: 0e6d8288-de95-8435-8b75-2563e57a4f11\nvector:\n    dimensions: 8\n    distributed:\n        size: 1MB\n        consensus: crdt\n"

	// A kv store asked to run SQL. Both words are real verbs of the KIND, so nothing
	// at load has anything to say about it.
	found := auditDocs(t, nil, map[string]string{
		"/database/tokens.yaml": kv,
		"/function/f.yaml":      fn + "database:\n    tokens:\n        ops: [get, query]\n",
	})
	has(t, found, schema.Broken, "asks to query database/tokens, which is a kv database and has get, list, watch, put, delete")

	// …and the ops that ARE the type's raise nothing.
	found = auditDocs(t, nil, map[string]string{
		"/database/tokens.yaml": kv,
		"/function/f.yaml":      fn + "database:\n    tokens:\n        ops: [get, list, watch, put, delete]\n",
	})
	hasNo(t, found, "which is a kv database")

	// Every type answers for itself, so the check is not a kv special case.
	found = auditDocs(t, nil, map[string]string{
		"/database/mem.yaml": vec,
		"/function/f.yaml":   fn + "database:\n    mem:\n        ops: [search, exec]\n",
	})
	has(t, found, schema.Broken, "asks to exec database/mem, which is a vector database and has search, upsert, delete")
	hasNo(t, found, "asks to search")

	// A target in another scope resolves like every other reference: in the namespace
	// written beside it.
	const meta = "id: 6d4f607e-e1c2-81dd-8b10-06df3d28cee3\nname: billing\n"
	found = auditDocs(t, nil, map[string]string{
		"/namespace/billing/meta.yaml":           meta,
		"/namespace/billing/database/books.yaml": kv,
		"/function/f.yaml":                       fn + "database:\n    books:\n        name: /billing/books\n        ops: [search]\n",
	})
	has(t, found, schema.Broken, "asks to search database/books, which is a kv database")

	found = auditDocs(t, nil, map[string]string{
		"/namespace/billing/meta.yaml":       meta,
		"/namespace/billing/function/g.yaml": fn + "database:\n    tokens:\n        name: /tokens\n        ops: [exec]\n",
		"/database/tokens.yaml":              kv,
	})
	has(t, found, schema.Broken, "asks to exec database/tokens, which is a kv database")

	// A verb NO type declares is refused a level earlier, at load, by the kind's own
	// enum — so the two halves cover different mistakes rather than overlapping.
	fs := fsys.NewMem()
	assert.NilError(t, fs.WriteFile("/project.yaml",
		[]byte("environments:\n    prod:\n        branches: [\"*\"]\n"), 0o644))
	assert.NilError(t, fs.WriteFile("/database/tokens.yaml", []byte(kv), 0o644))
	assert.NilError(t, fs.WriteFile("/function/f.yaml",
		[]byte(fn+"database:\n    tokens:\n        ops: [fetch]\n"), 0o644))
	c, err := schema.New(schema.WithProject(testProject), schema.WithVirtual(fs, "/"), schema.WithBranch("main"))
	assert.NilError(t, err)
	_, _, err = c.Compile(context.Background())
	assert.ErrorContains(t, err, `"fetch" is not something a database does`)
}

func TestAnAccessEntryHasToNameSomething(t *testing.T) {
	const fn = "id: 2dc0e53b-a21a-8576-87ed-bbb7900e9bcb\npackage: /wasm\nexecution: {call: c, timeout: 1s, memory: 1MB}\n"
	const kv = "id: 2a36498e-808b-8101-a0fd-38cc074805ad\nkv:\n    distributed:\n        size: 1MB\n        consensus: crdt\n"
	const meta = "id: 6d4f607e-e1c2-81dd-8b10-06df3d28cee3\nname: shop\n"

	found := auditDocs(t, nil, map[string]string{
		"/database/orders.yaml": kv,
		"/function/f.yaml":      fn + "database:\n    orders:\n        ops: [get]\n    nowhere:\n        ops: [get]\n",
	})
	assert.DeepEqual(t, brokenTitles(found), []string{`reaches the database "nowhere", which does not exist`})

	// A bare name never walks outward; written from the root, the same entry resolves.
	found = auditDocs(t, nil, map[string]string{
		"/database/orders.yaml":           kv,
		"/namespace/shop/meta.yaml":       meta,
		"/namespace/shop/function/f.yaml": fn + "database:\n    orders:\n        ops: [get]\n    rooted:\n        name: /orders\n        ops: [put]\n",
	})
	assert.DeepEqual(t, brokenTitles(found), []string{`reaches the database "orders", which does not exist`})
}

func TestALoweredDatabaseEntryIsCheckedToo(t *testing.T) {
	docs := map[string]string{
		"/secret/k.yaml":   "id: 55802f1c-7404-8477-9634-09040ec30f24\n",
		"/model/opus.yaml": "id: 8c90b87c-bf37-86b5-b34d-1e86b1eeea2b\nidentifier: x\nformat: openai\ninference:\n    remote:\n        endpoint: https://api.example.com\n        credentials: k\n",
		"/agent/a.yaml": "id: 3011aa5b-db11-89f5-a04e-842c06d1683b\n" +
			"model: opus\nlimits:\n    steps: 4\n" +
			"memory:\n    embedder: opus\n    dimensions: 8\n    size: 1MB\n",
	}

	// There IS a lowered entry to check: without this the assertion below passes for
	// the wrong reason, on a project where nothing produced a database at all.
	fs := fsys.NewMem()
	assert.NilError(t, fs.WriteFile("/project.yaml",
		[]byte("environments:\n    prod:\n        branches: [\"*\"]\n"), 0o644))
	for path, body := range docs {
		assert.NilError(t, fs.WriteFile(path, []byte(body), 0o644))
	}
	c, err := schema.New(schema.WithProject(testProject), schema.WithVirtual(fs, "/"), schema.WithBranch("main"))
	assert.NilError(t, err)
	obj, _, err := c.Compile(context.Background())
	assert.NilError(t, err)
	memory := resource(t, obj.Flat(), "database", "a-memory")
	assert.Equal(t, memory["type"], "vector", "the lowering picked the block, not a `type:` line")
	assert.Equal(t, nested(memory, "vector", "dimensions"), 8)
	assert.Equal(t, nested(memory, "vector", "size"), int64(1000000))
	loop := resource(t, obj.Flat(), "function", "a-infer")
	assert.DeepEqual(t, loop["database"].(map[string]any)["a-memory"].(map[string]any)["ops"], []string{"search"})

	hasNo(t, schema.Audit(obj.Flat(), nil), "which is a vector database")
}

func TestAuditRegions(t *testing.T) {
	const proj = "environments:\n    prod:\n        branches: [\"*\"]\n" +
		"regions:\n    topology: active\n    in: [region-1, region-2]\n"
	const shopID = "id: f93351e4-d0e4-8f0e-bf20-0489f075a7dc\n"

	// A scope may narrow what it inherits, and only narrow it.
	found := auditDocs(t, nil, map[string]string{
		"/project.yaml":             proj,
		"/namespace/shop/meta.yaml": shopID + "regions:\n    in: [region-1, region-3]\n",
	})
	has(t, found, schema.Broken, `runs in region "region-3", which the scope above it does not`)

	found = auditDocs(t, nil, map[string]string{
		"/project.yaml":             proj,
		"/namespace/shop/meta.yaml": shopID + "regions:\n    in: [region-1]\n",
	})
	hasNo(t, found, "which the scope above it does not")

	// THE CHAIN IS WALKED to whichever level last declared one, so a namespace that
	// declares nothing inherits rather than resetting to the cloud's whole world:
	// region-2 is in the project's list and out of shop's, and shop is what applies.
	found = auditDocs(t, nil, map[string]string{
		"/project.yaml":                             proj,
		"/namespace/shop/meta.yaml":                 shopID + "regions:\n    in: [region-1]\n",
		"/namespace/shop/namespace/local/meta.yaml": "id: 83295dc0-cb85-832b-bd34-372677d90ad3\n",
		"/namespace/shop/namespace/local/namespace/deep/meta.yaml": "id: f9613ba3-c19c-856b-adf6-74f5a8f900d1\n" +
			"regions:\n    in: [region-2]\n",
	})
	has(t, found, schema.Broken, `runs in region "region-2", which the scope above it does not`)

	// NOTHING ANYWHERE IS THE ZERO-CONFIG PROJECT: nothing was declared, so there is
	// nothing to check and the audit says nothing.
	found = auditDocs(t, nil, map[string]string{
		"/project.yaml":             "environments:\n    prod:\n        branches: [\"*\"]\n",
		"/namespace/shop/meta.yaml": shopID,
	})
	hasNo(t, found, "region")
}

// auditDocsInEnv audits a compile for one environment, the only way a
// per-environment placement is visible.
func auditDocsInEnv(t *testing.T, env string, docs map[string]string) []schema.Finding {
	t.Helper()
	fs := fsys.NewMem()
	for path, body := range docs {
		assert.NilError(t, fs.WriteFile(path, []byte(body), 0o644))
	}
	opts := []schema.Option{schema.WithVirtual(fs, "/"), schema.WithBranch("main"),
		schema.WithEnvironments("production", "preview")}
	if env != "" {
		opts = append(opts, schema.WithEnvironment(env))
	}
	c, err := schema.New(append([]schema.Option{schema.WithProject(testProject)}, opts...)...)
	assert.NilError(t, err)
	obj, _, err := c.Compile(context.Background())
	assert.NilError(t, err)
	return schema.Audit(obj.Flat(), nil, schema.AuditIn(env))
}

func TestAPerEnvironmentPlacementIsBoundedToo(t *testing.T) {
	const shopID = "id: f93351e4-d0e4-8f0e-bf20-0489f075a7dc\n"
	docs := map[string]string{
		"/project.yaml": "regions:\n    in: [region-1]\n" +
			"environments:\n    production:\n        branches: [main]\n    preview:\n        branches: [\"*\"]\n",
		"/namespace/shop/meta.yaml": shopID + "regions:\n    in: [region-1]\n    in_preview: [region-2]\n",
	}

	// Production reads `in`, which the project allows.
	hasNo(t, auditDocsInEnv(t, "production", docs), "which the scope above it does not")

	// Preview reads `in_preview`, which it does not.
	has(t, auditDocsInEnv(t, "preview", docs), schema.Broken,
		`runs in region "region-2", which the scope above it does not`)
}

func TestAnythingWithAFootprintIsPlaced(t *testing.T) {
	const bare = "environments:\n    prod:\n        branches: [\"*\"]\n"
	cache := "id: 968fc9c9-4c6b-8092-945d-a87bcf308147\nsize: 1MB\nconsensus: crdt\n"
	docs := map[string]string{"/project.yaml": bare, "/cache/c.yaml": cache}

	// Nothing says where it goes, and the default places it.
	hasNo(t, auditDocs(t, nil, docs), "is not placed anywhere")

	// A Regions that places only what is named places it nowhere.
	has(t, auditWith(t, onlyNamed{}, docs), schema.Broken, "is not placed anywhere")

	// …and the same Regions places what its namespace says.
	hasNo(t, auditWith(t, onlyNamed{}, map[string]string{
		"/project.yaml": bare + "regions:\n    in: [region-1]\n",
		"/cache/c.yaml": cache,
	}), "is not placed anywhere")

	// A KIND WITH NO FOOTPRINT IS NEVER ASKED: it is held where what reaches it is. The
	// set is read off the schema rather than listed here, and a gateway is in it — the
	// edge is where its namespace puts it.
	require.NotContains(t, schema.FootprintKinds(), "secret")
	require.Contains(t, schema.FootprintKinds(), "gateway")
	hasNo(t, auditWith(t, onlyNamed{}, map[string]string{
		"/project.yaml":  bare,
		"/secret/s.yaml": "id: 37c18838-b32f-802e-bdc4-d5fdf1c17ed0\nsource: value\nrotation: 720h\n",
	}), "is not placed anywhere")
}

func TestAnEnvironmentCannotWidenTheProject(t *testing.T) {
	proj := func(envRegions string) string {
		return "regions:\n    topology: active\n    in: [region-1, region-2]\n" +
			"environments:\n    production:\n        branches: [main]\n" + envRegions
	}

	has(t, auditDocs(t, nil, map[string]string{
		"/project.yaml": proj("        regions: [region-3]\n"),
	}), schema.Broken, `keeps state in region "region-3", which the project does not run in`)

	hasNo(t, auditDocs(t, nil, map[string]string{
		"/project.yaml": proj("        regions: [region-1, region-2]\n"),
	}), "which the project does not run in")
}

func TestAResourceIsPlacedWhereItsDeploymentKeepsState(t *testing.T) {
	const shopID = "id: f93351e4-d0e4-8f0e-bf20-0489f075a7dc\n"
	fs := fsys.NewMem()
	for path, body := range map[string]string{
		"/project.yaml": "regions:\n    topology: active\n    in: [region-1, region-2]\n" +
			"environments:\n    production:\n        branches: [main]\n        regions: [region-1]\n" +
			"    preview:\n        branches: [\"*\"]\n        regions: [region-2]\n",
		"/namespace/shop/meta.yaml":    shopID + "regions:\n    in: [region-1]\n",
		"/namespace/shop/cache/c.yaml": "id: 968fc9c9-4c6b-8092-945d-a87bcf308147\nsize: 1MB\nconsensus: crdt\n",
	} {
		assert.NilError(t, fs.WriteFile(path, []byte(body), 0o644))
	}
	audit := func(env string) []schema.Finding {
		c, err := schema.New(schema.WithProject(testProject), schema.WithVirtual(fs, "/"), schema.WithBranch("main"),
			schema.WithEnvironments("production", "preview"), schema.WithEnvironment(env))
		assert.NilError(t, err)
		obj, _, err := c.Compile(context.Background())
		assert.NilError(t, err)
		return schema.Audit(obj.Flat(), nil, schema.AuditIn(env), schema.WithRegions(onlyNamed{}))
	}

	// production keeps state in region-1, where shop runs.
	hasNo(t, audit("production"), "is not placed anywhere")

	// preview keeps state in region-2, and shop runs in region-1 alone: a namespace
	// narrowed to one region is a residency line in EVERY environment.
	has(t, audit("preview"), schema.Broken, "is not placed anywhere")
}

// A step calls or waits, one of the two: the compile refuses both and neither.
func TestAStepDoesOneThing(t *testing.T) {
	const fn = "id: 2dc0e53b-a21a-8576-87ed-bbb7900e9bcb\npackage: wasm\nexecution: {call: c, timeout: 1s, memory: 1MB}\n"
	step := func(body string) error {
		return compileError(t, map[string]string{
			"/function/reserve.yaml":  fn,
			"/workflow/checkout.yaml": "id: 8d549006-918a-8c67-b9d7-597d6b1375f6\nstart: reserve\nsteps:\n    - name: reserve\n" + body,
		})
	}
	assert.NilError(t, step("      call:\n          function: reserve\n"))
	assert.NilError(t, step("      wait: 30s\n"))
	assert.ErrorContains(t, step("      call:\n          function: reserve\n      wait: 30s\n"), "call and wait each match, and only one may be set")
	assert.ErrorContains(t, step("      attempts: 2\n"), "does has an empty key")
}

// A name answers for one resource, which may answer on many names: two zones
// reaching one site at the same name are one resource, not two.
func TestANameAnswersForOneResource(t *testing.T) {
	site := func(name string) string { return "id: " + idFor(name) + "\npackage: site\n" }
	inject := func(label, to string) string {
		return "    - name: \"" + label + "\"\n      to:\n          website: " + to + "\n"
	}
	docs := func(zones map[string]string, sites ...string) map[string]string {
		d := map[string]string{"/certificate/all.yaml": "id: " + idFor("certificate/all") + "\nnames: [example.com, \"*.example.com\"]\n"}
		for name, zone := range zones {
			d["/zone/"+name+".yaml"] = zone
		}
		for _, s := range sites {
			d["/website/"+s+".yaml"] = site(s)
		}
		return d
	}
	zone := func(name, fqdn string, entries ...string) string {
		return "id: " + idFor(name) + "\nfqdn: " + fqdn + "\ninject:\n" + strings.Join(entries, "")
	}

	has(t, auditDocs(t, nil, docs(map[string]string{
		"example-com": zone("example-com", "example.com", inject("www", "docs"), inject("www", "home")),
	}, "docs", "home")), schema.Broken, "points www.example.com at gateway docs and gateway home")

	hasNo(t, auditDocs(t, nil, docs(map[string]string{
		"example-com": zone("example-com", "example.com", inject("www", "home"), inject("shop", "home")),
		"www-com":     zone("www-com", "www.example.com", inject("@", "home")),
	}, "home")), "points")
}

// A sync's verbs are its type's, like a database's: the kind declares the union so an
// access block loads before its target resolves, and the audit holds each entry to the
// type of what it reached.
func TestSyncOpsAreItsTypesNotTheUnion(t *testing.T) {
	const fn = "id: 2dc0e53b-a21a-8576-87ed-bbb7900e9bcb\npackage: /wasm\nexecution: {call: c, timeout: 1s, memory: 1MB}\n"
	queue := "id: " + idFor("sync/jobs") + "\nqueue:\n    consensus: raft\n"
	log := "id: " + idFor("sync/audit") + "\nlog:\n    consensus: raft\n"

	found := auditDocs(t, nil, map[string]string{
		"/sync/jobs.yaml":  queue,
		"/function/f.yaml": fn + "sync:\n    jobs:\n        ops: [send, append]\n",
	})
	has(t, found, schema.Broken, "asks to append sync/jobs, which is a queue and has receive, send")
	hasNo(t, found, "asks to send")
	f := findOne(t, found, "asks to append")
	assert.Equal(t, f.Kind+"/"+f.Name, "function/f", "said where the entry was written")
	assert.Equal(t, f.ID, "2dc0e53b-a21a-8576-87ed-bbb7900e9bcb")

	found = auditDocs(t, nil, map[string]string{
		"/sync/audit.yaml": log,
		"/function/f.yaml": fn + "sync:\n    audit:\n        ops: [append, read, receive]\n",
	})
	has(t, found, schema.Broken, "asks to receive sync/audit, which is a log and has append, read")
	hasNo(t, found, "asks to append")

	found = auditDocs(t, nil, map[string]string{
		"/sync/jobs.yaml":  queue,
		"/sync/audit.yaml": log,
		"/function/f.yaml": fn + "sync:\n    jobs:\n        ops: [send, receive]\n    audit:\n        ops: [append, read]\n",
	})
	hasNo(t, found, "which is a queue")
	hasNo(t, found, "which is a log")

	// A target in another scope is the one the compile resolved, read where the entry
	// was written.
	const meta = "id: 6d4f607e-e1c2-81dd-8b10-06df3d28cee3\nname: billing\n"
	found = auditDocs(t, nil, map[string]string{
		"/namespace/billing/meta.yaml":      meta,
		"/namespace/billing/sync/jobs.yaml": queue,
		"/function/f.yaml":                  fn + "sync:\n    work:\n        name: /billing/jobs\n        ops: [read]\n",
	})
	has(t, found, schema.Broken, "asks to read sync/jobs, which is a queue and has receive, send")

	// The compile meets entries in its own order, so the faults are put in one: by
	// scope, kind, name and what is wrong.
	fnNamed := func(name string) string {
		return "id: " + idFor("function/"+name) + "\npackage: /wasm\nexecution: {call: c, timeout: 1s, memory: 1MB}\n"
	}
	found = auditDocs(t, nil, map[string]string{
		"/namespace/billing/meta.yaml":       meta,
		"/sync/jobs.yaml":                    queue,
		"/sync/audit.yaml":                   log,
		"/namespace/billing/function/h.yaml": fnNamed("h") + "sync:\n    jobs:\n        name: /jobs\n        ops: [append]\n",
		"/function/g.yaml":                   fnNamed("g") + "sync:\n    jobs:\n        ops: [append]\n",
		"/function/f.yaml":                   fnNamed("f") + "sync:\n    jobs:\n        ops: [read, append]\n    audit:\n        ops: [send]\n",
	})
	var said []string
	for _, f := range found {
		if strings.HasPrefix(f.Title, "asks to") {
			said = append(said, f.Scope+"/"+f.Kind+"/"+f.Name+": "+strings.Fields(f.Title)[2])
		}
	}
	assert.DeepEqual(t, said, []string{"/function/f: append", "/function/f: read", "/function/f: send", "/function/g: append", "billing/function/h: append"})
}

// A dead letter is a Ref to the sync kind, which a log is too, so the audit holds the
// target to the type that takes an item.
func TestADeadLetterIsAQueue(t *testing.T) {
	queue := func(name, more string) string {
		return "id: " + idFor("sync/"+name) + "\nqueue:\n    consensus: raft\n" + more
	}
	log := "id: " + idFor("sync/audit") + "\nlog:\n    consensus: raft\n"

	found := auditDocs(t, nil, map[string]string{
		"/sync/jobs.yaml":  queue("jobs", "    dead_letter: audit\n"),
		"/sync/audit.yaml": log,
	})
	has(t, found, schema.Broken, "hands what gives up to sync/audit, which is a log")
	f := findOne(t, found, "hands what gives up")
	assert.Equal(t, f.Kind+"/"+f.Name+"/"+f.ID, "sync/jobs/"+idFor("sync/jobs"), "said on the queue that names it")

	hasNo(t, auditDocs(t, nil, map[string]string{
		"/sync/jobs.yaml":      queue("jobs", "    dead_letter: jobs-dead\n"),
		"/sync/jobs-dead.yaml": queue("jobs-dead", ""),
	}), "hands what gives up")
}
