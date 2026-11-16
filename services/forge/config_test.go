package forge

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
)

func TestTheZeroConfigIsValidAndItsDefaultsAreThese(t *testing.T) {
	c, err := Config{}.withDefaults()
	require.NoError(t, err)
	require.Equal(t, int64(DefaultMaxBodyBytes), c.MaxBodyBytes)
	require.Equal(t, DefaultCallTimeout, c.CallTimeout)
	require.Equal(t, DefaultSecretCacheTTL, c.SecretCacheTTL)
	require.Equal(t, DefaultSecretCacheMax, c.SecretCacheMax)
	require.Equal(t, DefaultHookSecretGrace, c.HookSecretGrace)
	require.Equal(t, DefaultStreamBackoff, c.StreamBackoff)
	require.Equal(t, DefaultStreamBackoffMax, c.StreamBackoffMax)
	require.Equal(t, DefaultStreamResync, c.StreamResync)
	require.Equal(t, DefaultHookRate, c.HookRate)
	require.Equal(t, DefaultWebhookRate, c.WebhookRate)
	require.Equal(t, DefaultHeadsEvery, c.HeadsEvery)
	require.Equal(t, DefaultHeadsEveryMax, c.HeadsEveryMax)
	require.Equal(t, DefaultHeadsReaders, c.HeadsReaders)

	c, err = Config{StreamBackoff: time.Hour, HeadsEvery: time.Hour}.withDefaults()
	require.NoError(t, err)
	require.Equal(t, time.Hour, c.StreamBackoffMax, "a ceiling below the first wait is raised to it")
	require.Equal(t, time.Hour, c.HeadsEveryMax, "for the heads' reads too")
}

func TestAnUnusableConfigIsRefused(t *testing.T) {
	for name, c := range map[string]Config{
		"maxBodyBytes":     {MaxBodyBytes: -1},
		"callTimeout":      {CallTimeout: -time.Second},
		"secretCacheTTL":   {SecretCacheTTL: -time.Second},
		"secretCacheMax":   {SecretCacheMax: -1},
		"hookSecretGrace":  {HookSecretGrace: -time.Second},
		"streamBackoff":    {StreamBackoff: -time.Second},
		"streamBackoffMax": {StreamBackoffMax: -time.Second},
		"streamResync":     {StreamResync: -time.Second},
		"headsEvery":       {HeadsEvery: -time.Second},
		"headsEveryMax":    {HeadsEveryMax: -time.Second},
		"headsReaders":     {HeadsReaders: -1},
		"hookRate":         {HookRate: Rate{Burst: -1, Per: time.Second}},
		"webhookRate":      {WebhookRate: Rate{Burst: 1, Per: -time.Second}},
		"no period":        {HookRate: Rate{Burst: 5}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := c.withDefaults()
			require.ErrorContains(t, err, name)
		})
	}
}

func TestABucketSpendsItsBurstAndRefillsOnTheClock(t *testing.T) {
	c := &testClock{at: time.Unix(0, 0).UTC()}
	b := newBucket(Rate{Burst: 3, Per: time.Minute}, c)

	require.True(t, b.allow())
	require.True(t, b.allow())
	require.True(t, b.allow())
	require.False(t, b.allow())

	// A third of a period is a third of the burst: one token.
	c.advance(20 * time.Second)
	require.True(t, b.allow())
	require.False(t, b.allow())

	// And it never fills past the burst, however long it idles.
	c.advance(time.Hour)
	for range 3 {
		require.True(t, b.allow())
	}
	require.False(t, b.allow())
}

func TestNoRateIsNoBucketAndNoLimit(t *testing.T) {
	for _, r := range []Rate{{}, {Burst: 0, Per: time.Minute}, {Burst: 5, Per: 0}} {
		b := newBucket(r, wallClock{})
		require.Nil(t, b)
		for range 100 {
			require.True(t, b.allow())
		}
	}
}

func TestTimeGoingBackwardsDoesNotRefill(t *testing.T) {
	c := &testClock{at: time.Unix(1000, 0)}
	b := newBucket(Rate{Burst: 1, Per: time.Second}, c)

	require.True(t, b.allow())
	c.advance(-time.Hour)
	require.False(t, b.allow())
}

func TestBucketsAreKeptApartByHookAndAForgottenOneIsFull(t *testing.T) {
	c := &testClock{at: time.Unix(0, 0)}
	b := newBuckets(Config{SecretCacheMax: 2, HookRate: Rate{Burst: 1, Per: time.Minute}}, c)

	require.True(t, b.allow("a"))
	require.False(t, b.allow("a"))
	require.True(t, b.allow("b"))

	c.advance(time.Minute)
	require.True(t, b.allow("a"), "a bucket idle a refill period is full")

	// Two other ids push the victim's bucket out of a two-entry map.
	require.False(t, b.allow("a"))
	require.True(t, b.allow("x"))
	require.True(t, b.allow("y"))
	require.True(t, b.allow("a"), "the evicted bucket came back full")
}

func TestTranslateIsTheWholeCodeTable(t *testing.T) {
	for code, want := range map[connect.Code]int{
		connect.CodeFailedPrecondition: http.StatusAccepted,
		connect.CodeInvalidArgument:    http.StatusAccepted,
		connect.CodeNotFound:           http.StatusAccepted,
		connect.CodeResourceExhausted:  http.StatusServiceUnavailable,
		connect.CodeUnavailable:        http.StatusServiceUnavailable,
		connect.CodeDeadlineExceeded:   http.StatusGatewayTimeout,
		connect.CodeInternal:           http.StatusBadGateway,
		connect.CodePermissionDenied:   http.StatusBadGateway,
	} {
		require.Equal(t, want, translate(connect.NewError(code, errors.New("x"))).status, code.String())
	}
	require.Equal(t, http.StatusBadGateway, translate(errors.New("not a connect error")).status)
}

func TestAnIgnoredDeliveryIsAcceptedAndNotAnError(t *testing.T) {
	w := httptest.NewRecorder()
	respond(w, ignored("ref deleted"))

	require.Equal(t, http.StatusAccepted, w.Code)
	require.Empty(t, w.Body.String())
	require.Equal(t, "ref deleted", w.Header().Get("X-Build-Ignored"))
}

func TestAnAnswerIsJSONThatIsNeverSniffed(t *testing.T) {
	w := httptest.NewRecorder()
	respond(w, errDenied)
	require.Equal(t, http.StatusNotFound, w.Code)
	require.JSONEq(t, `{"error":"not found"}`, w.Body.String())
	require.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))
	require.Equal(t, "404 not found", errDenied.Error())
}
