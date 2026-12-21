//go:build dreaming

package dream_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/instance"
	nodeDream "github.com/taubyte/tau/instance/dream"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	builderclient "github.com/taubyte/tau/services/builder/client"
	buildDeploy "github.com/taubyte/tau/services/builder/deploy"
	"github.com/taubyte/tau/services/cm"
	cmclient "github.com/taubyte/tau/services/cm/client"
	"github.com/taubyte/tau/services/cm/cmtest"
	manifestsService "github.com/taubyte/tau/services/manifests"
)

const (
	customDomainID = "844d2060-f9d8-8887-a1aa-2c0acac60c56"
	stolenDomainID = "e82206a5-6ae5-81ce-8a88-a1419f00e503"
)

// named names every project acme's shop.
type named struct{}

func (named) Named(context.Context, string) (string, string, error) { return "acme", "shop", nil }

type corpus struct{ dir string }

func (c corpus) Checkout(context.Context, string, string, string, string) (string, func(), error) {
	return c.dir, func() {}, nil
}

type buildLog struct{ strings.Builder }

func (*buildLog) Asset(context.Context, string, io.Reader) error { return nil }

// planThenRun is a push as the backend runs it: the plan, then one job per environment
// it names.
func planThenRun(ctx context.Context, d *buildDeploy.Deploy, w builderclient.Work, out builderclient.Output) error {
	environments, err := d.Plan(ctx, w, out)
	if err != nil {
		return err
	}
	for _, environment := range environments {
		w.Environment = environment
		if err := d.Run(ctx, w, out); err != nil {
			return err
		}
	}
	return nil
}

func TestACustomDomainDeploysOnlyOnceProven(t *testing.T) {
	zone := cmtest.Serve(t)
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
	domains, err := cmclient.NewDomains(u.Peers()[1].Host(), fleetOf(peers))
	require.NoError(t, err)
	t.Cleanup(func() { domains.Close() })

	deployed := func(project, id string) (*manifestsService.State, error) {
		r, err := manifestsService.NewState(manifestsService.WithStore(manifestsService.NewMemStore()))
		require.NoError(t, err)
		d, err := buildDeploy.New(
			buildDeploy.WithProjects(named{}),
			buildDeploy.WithCheckout(corpus{filepath.Join("projects", project)}),
			buildDeploy.WithManifests(r),
			buildDeploy.WithCloudFqdn("tau.dream.test"),
			buildDeploy.WithDomains(domains),
		)
		require.NoError(t, err)
		return r, planThenRun(t.Context(), d, builderclient.Work{Configures: true, JobID: "j", RepositoryKey: "github.com/acme/" + id, Ref: "refs/heads/main", CommitSHA: "c", ProjectID: id}, &buildLog{})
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

// fleetOf is the cm nodes named, none of them beside the caller.
type fleetOf []libp2ppeer.ID

func (f fleetOf) Peers() []libp2ppeer.ID { return slices.Clone(f) }
func (fleetOf) Store() *cm.Store         { return nil }
