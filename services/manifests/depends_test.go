package manifests

import (
	"testing"

	"github.com/taubyte/tau/services/manifests/client"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/protocolcache"
)

func TestAHostReadDependsOnItsClaimsAndTheirClaimantsPointers(t *testing.T) {
	r, _ := newRegister(t)
	id, err := r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1,
		Compiled: []byte("shop"), Hosts: []string{"shop.example.com"}})
	require.NoError(t, err)

	read, d := r.Recorded()
	_, _, err = read.ResolveHost(ctx, "Shop.Example.com.")
	require.NoError(t, err, "a trailing dot and capitals are the same name")
	require.Equal(t, protocolcache.Depends{
		Keys:     []string{objectKey(id)},
		Prefixes: []string{"h/shop.example.com/", "p/shop/prod/"},
	}, *d)
	require.True(t, d.Covers(pointerKey("shop", "prod", 2, client.IDOf([]byte("v2")))), "the owner's next revision is a change it covers")
	require.True(t, d.Covers(claimKey("shop.example.com", "blog", "prod", 1, id, 1)), "and so is another claim")

	read, d = r.Recorded()
	_, _, err = read.ResolveHost(ctx, "nobody.example.com")
	require.ErrorIs(t, err, client.ErrNoHost)
	require.Equal(t, []string{"h/nobody.example.com/"}, d.Prefixes, "a miss depends on the claims that are not there")
	require.True(t, d.Covers("/"+claimKey("nobody.example.com", "shop", "prod", 1, id, 1)), "and a claim written later is a change it covers")
	require.False(t, d.Covers("h/nobody.example.com.evil/shop/prod/"+revisionSegment(1)+"/x"))
}

func TestAViewDependsOnItsRevisionsAndTheObjectsItLookedFor(t *testing.T) {
	r, _ := newRegister(t)
	_, err := r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("shop"),
		Views: []client.View{{Destination: "region-1", Compiled: []byte("shop region-1")}}})
	require.NoError(t, err)

	read, d := r.Recorded()
	v, err := read.ResolveView(ctx, "shop", "prod", "region-1")
	require.NoError(t, err)
	require.Contains(t, d.Prefixes, "m/shop/prod/")
	require.True(t, d.Covers(objectKey(v.Object)), "the view's object was looked up, so its arrival is covered")
	require.True(t, d.Covers(objectKey(v.Manifest)))

	require.False(t, d.Covers("m/blog/prod/"+revisionSegment(1)+"/x"), "another project's revisions are not")
	require.True(t, d.Covers("m/shop/prod/"+revisionSegment(2)+"/x"), "a new revision of this one is")
}

func TestARecordedReadWritesWhatAWriteWould(t *testing.T) {
	r, _ := newRegister(t)
	write, d := r.Recorded()
	publishState(t, write, "shop", "prod", 1, "shop.example.com")
	project, _, err := r.ResolveHost(ctx, "shop.example.com")
	require.NoError(t, err, "the note watches reads and leaves writes as they are")
	require.Equal(t, "shop", project)
	require.NotEmpty(t, d.Prefixes)
}
