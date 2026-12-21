//go:build dreaming

package dream_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	builderclient "github.com/taubyte/tau/services/builder/client"
	buildDeploy "github.com/taubyte/tau/services/builder/deploy"
	manifestsService "github.com/taubyte/tau/services/manifests"
)

func TestAServiceWithNothingToRunIsBroken(t *testing.T) {
	broken := brokenIn(t, "refused/service/noartifact")
	require.Contains(t, broken, "package: is of type oci and names no image and no build")
	require.NotContains(t, broken, "service: is not placed anywhere")

	require.Empty(t, brokenIn(t, "with/service"),
		"the project that runs has nothing broken, so the refusal above is about the image")

	const id = "f00b3864-8b9c-8f8e-8df4-6a104cd36e88"
	r, err := manifestsService.NewState(manifestsService.WithStore(manifestsService.NewMemStore()))
	require.NoError(t, err)
	d, err := buildDeploy.New(
		buildDeploy.WithProjects(named{}),
		buildDeploy.WithCheckout(corpus{filepath.Join("projects", "refused/service/noartifact")}),
		buildDeploy.WithManifests(r),
		buildDeploy.WithCloudFqdn("tau.dream.test"),
	)
	require.NoError(t, err)
	err = planThenRun(t.Context(), d, builderclient.Work{Configures: true, JobID: "j", RepositoryKey: "github.com/acme/" + id,
		Ref: "refs/heads/main", CommitSHA: "c", ProjectID: id}, &buildLog{})
	require.ErrorIs(t, err, buildDeploy.ErrBroken)
	require.ErrorContains(t, err, "is of type oci and names no image and no build")

	envs, err := r.Environments(t.Context(), id)
	require.NoError(t, err)
	require.Empty(t, envs, "nothing is published for a refused project")
}

func TestAWebsiteOfSomethingThatRunsIsRefusedWhereItWasWritten(t *testing.T) {
	broken := brokenIn(t, "refused/website/notfiles")
	require.Equal(t, []string{"website: serves package module, which is of type wasm"}, broken,
		"said once, on the website, not again on the gateway it became")
	require.Empty(t, brokenIn(t, "with/website"), "the websites that serve have nothing broken")

	const id = "1114e607-9f6b-84d5-9759-9846fde4bba4"
	r, err := manifestsService.NewState(manifestsService.WithStore(manifestsService.NewMemStore()))
	require.NoError(t, err)
	d, err := buildDeploy.New(
		buildDeploy.WithProjects(named{}),
		buildDeploy.WithCheckout(corpus{filepath.Join("projects", "refused/website/notfiles")}),
		buildDeploy.WithManifests(r),
		buildDeploy.WithCloudFqdn("tau.dream.test"),
	)
	require.NoError(t, err)
	err = planThenRun(t.Context(), d, builderclient.Work{Configures: true, JobID: "j", RepositoryKey: "github.com/acme/" + id,
		Ref: "refs/heads/main", CommitSHA: "c", ProjectID: id}, &buildLog{})
	require.ErrorIs(t, err, buildDeploy.ErrBroken)
	require.ErrorContains(t, err, "serves package module, which is of type wasm")

	envs, err := r.Environments(t.Context(), id)
	require.NoError(t, err)
	require.Empty(t, envs, "nothing is published for a refused project")
}

// A sync's verbs are its type's, and only a queue takes the items a dead letter is
// handed. Both name the kind and not the type, so the audit holds them to it.
func TestASyncHeldToAnotherTypeIsRefused(t *testing.T) {
	type testCase struct {
		refusal
		kind string
	}
	for _, c := range []testCase{
		{refusal{"refused/sync/ops", "41e3974b-e695-446d-b42a-ae7f0f8012e5", "asks to append sync/jobs, which is a queue and has receive, send"}, "function"},
		{refusal{"refused/sync/deadletter", "0dd1cf6c-5166-4373-ac08-9916396d32f1", "hands what gives up to sync/audit, which is a log"}, "sync"},
	} {
		t.Run(c.project, func(t *testing.T) {
			require.Equal(t, []string{c.kind + ": " + c.reason}, brokenIn(t, c.project))
			refusedAtDeploy(t, c.refusal)
		})
	}
	require.Empty(t, brokenIn(t, "with/sync/queue"), "a queue sent to and received from, with a queue for its dead letter, has nothing broken")
	require.Empty(t, brokenIn(t, "with/sync/log"), "a log appended to and read has nothing broken")
	require.Empty(t, brokenIn(t, "with/workflow"), "the queues a workflow lowers into are asked only for a queue's verbs, and hand what gives up to a queue")
}

func TestAProjectWithNoEnvironmentsIsRefused(t *testing.T) {
	const id = "b4e7b14d-e4da-871a-b7d8-4f1a39413614"
	dir := filepath.Join("projects", "refused/environments/missing")

	c, err := schema.New(schema.WithLocal(dir), schema.WithBranch("main"), schema.WithProject(schema.UnissuedProject))
	require.NoError(t, err)
	_, _, err = c.Compile(context.Background())
	require.ErrorContains(t, err, "required group 'environments'")

	r, err := manifestsService.NewState(manifestsService.WithStore(manifestsService.NewMemStore()))
	require.NoError(t, err)
	d, err := buildDeploy.New(
		buildDeploy.WithProjects(named{}),
		buildDeploy.WithCheckout(corpus{dir}),
		buildDeploy.WithManifests(r),
		buildDeploy.WithCloudFqdn("tau.dream.test"),
	)
	require.NoError(t, err)
	err = planThenRun(t.Context(), d, builderclient.Work{Configures: true, JobID: "j", RepositoryKey: "github.com/acme/" + id,
		Ref: "refs/heads/main", CommitSHA: "c", ProjectID: id}, &buildLog{})
	require.ErrorIs(t, err, buildDeploy.ErrNoDeployment)
	require.ErrorContains(t, err, "declares no environments")

	envs, err := r.Environments(t.Context(), id)
	require.NoError(t, err)
	require.Empty(t, envs, "nothing is published for a refused project")
}

func TestAFunctionWithoutATierItRunsOnIsRefused(t *testing.T) {
	refusedAtCompile(t, []refusal{
		{"refused/function/noruntime", "40b9cfdb-1f3e-8c98-a7d0-7fc4dbe8a227", "attribute type has an empty key: write one of wasm, warp, oci or assets"},
		{"refused/function/unknownruntime", "642cc886-16d1-8c20-84ad-10b465d7e3b6", "unknown key 'nodejs'"},
	})
}

// A path names one place, read from where it is written: a bare name never walks out to
// a parent, and a path into a namespace the project lacks names nothing.
func TestAReferenceThatNamesNothingIsRefused(t *testing.T) {
	refusedAtCompile(t, []refusal{
		{"refused/reference/outward", "68bb3694-bcc8-4abd-89ef-bb0c3bb7fe0d", `no package named "hello-code" in /eu`},
		{"refused/reference/nowhere", "a5e9d83f-0668-4b14-bf90-19df7078908a", `no package named "hello-code" in /eu`},
	})
}

// An access entry is a reference too: one naming nothing used to compile clean, its
// relation silently gone. The audit refuses it, by its label or by its path.
func TestAnAccessEntryThatNamesNothingIsBroken(t *testing.T) {
	broken := brokenIn(t, "refused/reference/unreached")
	require.ElementsMatch(t, broken, []string{
		`function: reaches the database "nowhere", which does not exist`,
		`function: reaches the database "/billing/ledger", which does not exist`,
	})
}

// A warp package says what it is written in and which module runs first; a directory
// of modules says neither.
func TestAWarpPackageThatDoesNotSayHowItRunsIsRefused(t *testing.T) {
	refusedAtCompile(t, []refusal{
		{"refused/warp/nolanguage", "2a0f6c43-9a0e-4c55-8f6e-0b4f3b0c7d11", "required attribute 'warp/language'"},
		{"refused/warp/noentry", "7c5e2d1b-4f3a-4b8e-9d0c-6a1b2c3d4e5f", "required attribute 'warp/entry'"},
		{"refused/warp/twotypes", "c3b9e8a1-5d2f-4e6c-8a7b-9f0e1d2c3b4a", "only one may be set"},
	})
	require.Contains(t, brokenIn(t, "refused/warp/mismatch"), "package: is written in python and its entry is main.js")
	require.Empty(t, brokenIn(t, "with/function/python"), "the package that runs has nothing broken")
}

func TestAStreamDeclaredWronglyIsRefused(t *testing.T) {
	refusedAtCompile(t, []refusal{
		{"refused/stream/local", "1d1a76f3-d18f-86e3-96cf-feb444370e00", "unknown key 'local'"},
		{"refused/stream/sasl", "80a83bdb-9863-8023-83a2-63c18ec5d586", `invalid value "gssapi"; valid values here: scram-sha-512, scram-sha-256, plain`},
		{"refused/stream/nocredentials", "6971bd7f-d4ac-84f7-8f71-039a29c71bb1", "required attribute 'kafka/credentials'"},
	})
}

// A service's scale is the author's, both bounds, and its ceiling is never under its
// floor.
func TestAServiceWithoutAValidScaleIsRefused(t *testing.T) {
	refusedAtCompile(t, []refusal{
		{"refused/service/scaledown", "f6b88303-35a4-8d7a-a9f6-d209d22030a8", "attribute 'scale/max' is 2, below its 'scale/min' of 3"},
		{"refused/service/unscaled", "11c09bff-fbb6-87c5-ba4c-be15c652eb3a", "required attribute 'scale"},
	})
}

// A name in a zone of the project is served with a certificate covering it, and a
// certificate covers only names in the project's zones. A gateway always answers TLS,
// so the compile refuses one naming none; the rest are the audit's.
func TestAMailDoorThatDoesNotFitIsRefused(t *testing.T) {
	type testCase struct{ project, says string }
	for _, c := range []testCase{
		{"refused/smtp/outside", "smtp: receives mail for shop.example.org, which is in no zone of this project"},
		{"refused/smtp/twice", "smtp: receives mail for shop.example.com, as smtp again does"},
		{"refused/smtp/noroutes", "smtp: has no routes, so nothing it receives goes anywhere"},
		{"refused/smtp/recipient", `smtp: matches a recipient "Orders@", which is not one`},
		{"refused/smtp/unreachable", `smtp: matches "orders" after "*", so it is never reached`},
		{"refused/smtp/repeated", `smtp: matches "orders" twice, so the second is never reached`},
		{"refused/smtp/unknown", `smtp: sends "orders" to storage nobody, which this project does not have`},
		{"refused/smtp/port", `smtp: reaches port "smtp" on service whoami, which declares http`},
		{"refused/smtp/world", `function: is used as a smtp-handler by smtp/shop to "orders", and implements handler`},
		{"refused/smtp/nopath", `smtp: keeps "*" in storage mailbox and says nowhere in it`},
	} {
		t.Run(c.project, func(t *testing.T) {
			require.Equal(t, []string{c.says}, brokenIn(t, c.project))
		})
	}
	refusedAtDeploy(t, refusal{"refused/smtp/unserved", "6b0f3c1e-2a4d-4e8f-9b7c-1d2e3f4a5b6c", "smtp shop, and nothing in this cloud serves smtp yet"})
	refusedAtCompile(t, []refusal{
		{"refused/smtp/noid", "5082826f-f967-4eae-94be-769dc9225932", `holds no {id}, so two of what it keeps could land on one key`},
		{"refused/smtp/twotargets", "d9407334-d846-4066-bfb0-63c32843be65", "service and storage each match, and only one may be set"},
	})
}

// A gateway serves routes tried in order, or hands everything to one router: one of
// the two, which the compile holds it to.
func TestAGatewayThatServesNothingReachableIsRefused(t *testing.T) {
	refusedAtCompile(t, []refusal{
		{"refused/gateway/unrouted", "4705de01-9977-4f7f-b2e4-76c8fc2067cd", "attribute routing has an empty key"},
		{"refused/gateway/both", "3baaea85-677d-44b4-88b7-271995c757a3", "router and routes each match, and only one may be set"},
	})

	type testCase struct{ project, says string }
	for _, c := range []testCase{
		{"refused/gateway/shadowed", "gateway: route #2 (/api) is never reached"},
		{"refused/zone/srv", "zone: publishes _postgres._tcp.www for gateway front"},
	} {
		t.Run(c.project, func(t *testing.T) {
			require.Equal(t, []string{c.says}, brokenIn(t, c.project))
		})
	}
}

func TestAnSSHGatewayThatDoesNotFitIsRefused(t *testing.T) {
	type testCase struct{ project, says string }
	for _, c := range []testCase{
		{"refused/ssh/noroutes", "ssh: has no routes, so nothing it receives goes anywhere"},
		{"refused/ssh/user", `ssh: matches a user "Root User", which is not one`},
		{"refused/ssh/unreachable", `ssh: matches "files" after "*", so it is never reached`},
		{"refused/ssh/repeated", `ssh: matches "files" twice, so the second is never reached`},
		{"refused/ssh/unknown", `ssh: sends "files" to storage nobody, which this project does not have`},
		{"refused/ssh/port", `ssh: reaches port "pg" on service whoami, which declares http`},
		{"refused/ssh/world", `function: is used as a ssh-handler by ssh/ops user "git", and implements handler`},
	} {
		t.Run(c.project, func(t *testing.T) {
			require.Equal(t, []string{c.says}, brokenIn(t, c.project))
		})
	}
	refusedAtDeploy(t, refusal{"refused/ssh/unserved", "7c1a4d2f-3b5e-4f9a-8c6d-2e3f4a5b6c7d", "ssh ops, and nothing in this cloud serves ssh yet"})
	refusedAtCompile(t, []refusal{
		{"refused/ssh/twotargets", "5d739184-120c-4bf0-b74c-84459411466c", "service and storage each match, and only one may be set"},
	})
}

func TestAPortItsServiceDoesNotDeclareIsRefused(t *testing.T) {
	type testCase struct{ project, says string }
	for _, c := range []testCase{
		{"refused/port/gateway", `gateway: reaches port "smtp" on service whoami, which declares http`},
		{"refused/port/proxy", `proxy: reaches port "smtp" on service whoami, which declares http`},
		{"refused/port/channel", `channel: reaches port "smtp" on service whoami, which declares http`},
		{"refused/port/probe", `service: its readiness probe names port "htp", which declares http`},
	} {
		t.Run(c.project, func(t *testing.T) {
			require.Equal(t, []string{c.says}, brokenIn(t, c.project))
		})
	}
}

func TestACertificateThatDoesNotFitIsRefused(t *testing.T) {
	refusedAtCompile(t, []refusal{
		{"refused/certificate/proxy", "96acd1d8-c6f3-427e-82e9-7b9e245ac518", "required attribute 'tls/default'"},
	})

	type testCase struct{ project, says string }
	for _, c := range []testCase{
		{"refused/certificate/missing", "zone: injects www.example.com onto gateway front, and no certificate of the project covers it"},
		{"refused/certificate/uncovered", "zone: injects www.example.com onto gateway front, and no certificate of the project covers it"},
		{"refused/certificate/outside", "certificate: covers shop.example.org, which is in no zone of this project"},
		{"refused/certificate/ambiguous", "zone: injects www.example.com, which certificates example-com and wildcard cover equally"},
	} {
		t.Run(c.project, func(t *testing.T) {
			require.Equal(t, []string{c.says}, brokenIn(t, c.project))
		})
	}
	require.Empty(t, brokenIn(t, "with/website"), "websites and gateways sharing one certificate for their zone are not")
}

func TestAZoneInjectingWhatItCannotIsRefused(t *testing.T) {
	refusedAtCompile(t, []refusal{
		{"refused/zone/updaterless", "a30778ed-232e-4395-aa30-b4b3822ddcc1", "required attribute 'updater'"},
		{"refused/zone/twotargets", "d970a4ff-4820-4049-aa4d-9387e377099f", "gateway and proxy each match, and only one may be set"},
	})

	type testCase struct{ project, says string }
	for _, c := range []testCase{
		{"refused/zone/external", "zone: is external and carries records or a resolver"},
		{"refused/zone/unknown", "zone: injects js onto gateway back, which this project does not have"},
		{"refused/generated/label", "gateway: has an id hashing to the generated label ba786091, as gateway front's does"},
		{"refused/zone/shared", "zone: points db.example.com at gateway front and proxy db"},
		{"refused/zone/twogateways", "zone: points www.example.com at gateway back and gateway front"},
		{"refused/proxy/starttls", "proxy: upgrades http with STARTTLS, whose opening a proxy does not speak"},
	} {
		t.Run(c.project, func(t *testing.T) {
			require.Equal(t, []string{c.says}, brokenIn(t, c.project))
		})
	}

	require.Empty(t, brokenIn(t, "refused/zone/unserved"), "an external zone as written compiles clean")
	refusedAtDeploy(t, refusal{"refused/zone/unserved", "a06e9aed-82b6-4cd8-9951-53a9af8bf718", "zone example-com is external, and this cloud calls no updater yet"})
}

// refusal is a project that must not compile, and why.
type refusal struct{ project, id, reason string }

// refusedAtCompile compiles each project, then runs it through the build as a push
// would, and holds both to refusing it with the reason and publishing nothing.
func refusedAtCompile(t *testing.T, refusals []refusal) {
	for _, tc := range refusals {
		t.Run(tc.project, func(t *testing.T) {
			dir := filepath.Join("projects", tc.project)
			c, err := schema.New(schema.WithLocal(dir), schema.WithBranch("main"), schema.WithProject(schema.UnissuedProject))
			require.NoError(t, err)
			_, _, err = c.Compile(context.Background())
			require.ErrorContains(t, err, tc.reason)
			refusedAtDeploy(t, tc)
		})
	}
}

// refusedAtDeploy runs a project through the build as a push would, and holds it to
// refusing it with the reason and publishing nothing.
func refusedAtDeploy(t *testing.T, tc refusal) {
	t.Helper()
	r, err := manifestsService.NewState(manifestsService.WithStore(manifestsService.NewMemStore()))
	require.NoError(t, err)
	d, err := buildDeploy.New(
		buildDeploy.WithProjects(named{}),
		buildDeploy.WithCheckout(corpus{filepath.Join("projects", tc.project)}),
		buildDeploy.WithManifests(r),
		buildDeploy.WithCloudFqdn("tau.dream.test"),
	)
	require.NoError(t, err)
	err = planThenRun(t.Context(), d, builderclient.Work{Configures: true, JobID: "j", RepositoryKey: "github.com/acme/" + tc.id,
		Ref: "refs/heads/main", CommitSHA: "c", ProjectID: tc.id}, &buildLog{})
	require.ErrorContains(t, err, tc.reason)

	envs, err := r.Environments(t.Context(), tc.id)
	require.NoError(t, err)
	require.Empty(t, envs, "nothing is published for a refused project")
}

// brokenIn is every Broken finding the audit makes about one corpus project.
func brokenIn(t *testing.T, name string) []string {
	t.Helper()
	c, err := schema.New(schema.WithLocal(filepath.Join("projects", name)), schema.WithBranch("main"), schema.WithProject(schema.UnissuedProject))
	require.NoError(t, err)
	obj, _, err := c.Compile(context.Background())
	require.NoError(t, err, "%s compiles; any refusal is the audit's", name)

	var out []string
	for _, f := range schema.Audit(obj.Flat(), schema.StubResolver()) {
		if f.Severity == schema.Broken {
			out = append(out, f.Kind+": "+f.Title)
		}
	}
	return out
}
