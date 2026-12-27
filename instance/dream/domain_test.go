//go:build dreaming

package dream_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/instance"
	nodeDream "github.com/taubyte/tau/instance/dream"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	builderclient "github.com/taubyte/tau/services/builder/client"
	buildDeploy "github.com/taubyte/tau/services/builder/deploy"
	cmclient "github.com/taubyte/tau/services/cm/client"
	"github.com/taubyte/tau/services/cm/cmtest"
	manifestsService "github.com/taubyte/tau/services/manifests"
	manifests "github.com/taubyte/tau/services/manifests/client"
	registry "github.com/taubyte/tau/services/registry/client"
)

const (
	customDomainID = "844d2060-f9d8-8887-a1aa-2c0acac60c56"
	stolenDomainID = "e82206a5-6ae5-81ce-8a88-a1419f00e503"
)

// labelled gives every deployment one generated label, as cm would one deployment.
type labelled struct{}

func (labelled) Assign(context.Context, *cmv1.DeploymentRef) (*cmv1.GeneratedDomain, error) {
	return &cmv1.GeneratedDomain{Label: "k3x9q2mf"}, nil
}

// srvLabelled gives every proxy one SRV id, as cm would one proxy.
type srvLabelled struct{}

func (srvLabelled) Assign(context.Context, *cmv1.ResourceRef) (*cmv1.SrvName, error) {
	return &cmv1.SrvName{Id: "s7v2k4qa", Fqdn: "s7v2k4qa.srv.tau.dream.test"}, nil
}

type corpus struct{ dir string }

func (c corpus) Checkout(context.Context, string, string, string, string) (string, func(), error) {
	return c.dir, func() {}, nil
}

// buildLog is a run's log, and what each environment it ran compiled.
type buildLog struct {
	strings.Builder
	environment string
	deployed    map[string]manifests.Publication
}

func (*buildLog) Asset(context.Context, string, registry.Limits, io.Reader) error { return nil }
func (*buildLog) Tree(context.Context, string, registry.Limits, io.Reader) error  { return nil }

func (*buildLog) Critical(ctx context.Context, _ string, step func(context.Context) error) error {
	return step(ctx)
}

func (l *buildLog) Deploy(p manifests.Publication) error {
	if l.deployed == nil {
		l.deployed = map[string]manifests.Publication{}
	}
	l.deployed[l.environment] = p
	return nil
}

// publisher is where a builder publishes a deployment.
type publisher interface {
	Publish(ctx context.Context, p manifests.Publication) (manifests.ObjectID, error)
}

// publish is what a builder does once a run succeeded: each environment's deployment,
// under the job's project, here at the revision the test names.
func (l *buildLog) publish(t *testing.T, to publisher, project string, revision uint64) {
	t.Helper()
	for environment, p := range l.deployed {
		p.Project, p.Environment, p.Revision = project, environment, revision
		_, err := to.Publish(t.Context(), p)
		require.NoError(t, err)
	}
}

// planThenRun is a push as the backend runs it: the plan, then one job per environment
// it names.
func planThenRun(ctx context.Context, d *buildDeploy.Deploy, w builderclient.Work, l *buildLog) error {
	environments, err := d.Plan(ctx, w, l)
	if err != nil {
		return err
	}
	for _, environment := range environments {
		w.Environment, l.environment = environment, environment
		if err := d.Run(ctx, w, l); err != nil {
			return err
		}
	}
	return nil
}

func TestACustomDomainDeploysOnlyOnceProven(t *testing.T) {
	zone := cmtest.ServeZone(t)
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{
		Copies:   2,
		Services: []string{service.Keyring, service.CM},
		Configure: func(_ int, c *instance.Config) {
			c.CloudFqdn = "tau.dream.test"
			c.SetSection(service.CM, cmclient.Config{Resolver: zone.Addr})
		},
	})
	require.NoError(t, err)
	t.Cleanup(u.Close)

	var peers []libp2ppeer.ID
	for _, pid := range u.Pids() {
		id, err := libp2ppeer.Decode(pid)
		require.NoError(t, err)
		peers = append(peers, id)
	}
	caller := u.Peers()[1]
	servicetest.Finds(t, caller, cmclient.Protocol, peers...)
	domains := cmclient.New(caller).Domains()
	t.Cleanup(func() { domains.Close() })
	generated := cmclient.New(caller).Generated()
	t.Cleanup(func() { generated.Close() })
	srv := cmclient.New(caller).Srv()
	t.Cleanup(func() { srv.Close() })

	deployed := func(project, id string) (*manifestsService.State, error) {
		r, err := manifestsService.NewState(manifestsService.WithStore(manifestsService.NewMemStore()))
		require.NoError(t, err)
		d, err := buildDeploy.New(
			buildDeploy.WithGenerated(generated),
			buildDeploy.WithSrv(srv),
			buildDeploy.WithCheckout(corpus{filepath.Join("projects", project)}),
			buildDeploy.WithCloudFqdn("tau.dream.test"),
			buildDeploy.WithDomains(domains),
		)
		require.NoError(t, err)
		var log buildLog
		if err := planThenRun(t.Context(), d, builderclient.Work{Configures: true, JobID: "j", RepositoryKey: "github.com/acme/" + id, Ref: "refs/heads/main", CommitSHA: "c", ProjectID: id}, &log); err != nil {
			return r, err
		}
		log.publish(t, r, id, 1)
		return r, nil
	}

	_, err = deployed("with/domain/apex", customDomainID)
	require.ErrorIs(t, err, buildDeploy.ErrUnproven, "no record is set yet")

	// THE VAULT NEEDS ITS PEERS before the first signing key can be kept.
	var claim *cmv1.DomainClaim
	require.Eventually(t, func() bool {
		claim, err = domains.Claim(t.Context(), customDomainID, "shop.test")
		return err == nil
	}, time.Minute, time.Second, "a cm node signs a claim once the vault answers")
	sum := sha256.Sum256([]byte(customDomainID))
	require.Equal(t, hex.EncodeToString(sum[:4])+".shop.test", claim.GetEntry(), "the entry is named by the project's digest")
	zone.Set(claim.GetEntry(), claim.GetToken())

	var r *manifestsService.State
	require.Eventually(t, func() bool {
		r, err = deployed("with/domain/apex", customDomainID)
		return err == nil
	}, time.Minute, time.Second, "the signing key replicates to every cm node")
	project, environment, err := r.ResolveHost(t.Context(), "www.shop.test")
	require.NoError(t, err)
	require.Equal(t, customDomainID, project)
	require.Equal(t, "prod", environment)

	zone.Set(stolenDomainID[:8]+".shop.test", claim.GetToken())
	_, err = deployed("refused/domain/stolen", stolenDomainID)
	require.ErrorIs(t, err, buildDeploy.ErrUnproven)
	require.ErrorContains(t, err, "tau domain claim shop.test")

	// A ZONE UNDER A PROVEN ONE is its project's with no record of its own,
	// and another project's never, whatever record it sets.
	r, err = deployed("with/domain/child", customDomainID)
	require.NoError(t, err)
	project, _, err = r.ResolveHost(t.Context(), "www.eu.shop.test")
	require.NoError(t, err)
	require.Equal(t, customDomainID, project)

	stolen, err := domains.Claim(t.Context(), stolenDomainID, "eu.shop.test")
	require.NoError(t, err)
	zone.Set(stolen.GetEntry(), stolen.GetToken())
	_, err = deployed("refused/domain/stolenchild", stolenDomainID)
	require.ErrorIs(t, err, buildDeploy.ErrUnproven)
	require.ErrorContains(t, err, "shop.test is proven to be another project's")

	// THE PARENT'S RECORD GONE, the child's redeploy is refused: a released
	// domain is lost at its next deploy.
	zone.Set(claim.GetEntry(), "removed")
	_, err = deployed("with/domain/child", customDomainID)
	require.ErrorIs(t, err, buildDeploy.ErrUnproven)
}
