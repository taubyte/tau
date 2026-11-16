package kvdb

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	logging "github.com/ipfs/go-log/v2"
	"github.com/taubyte/tau/p2p/peer/peertest"
)

func ttlOf(t *testing.T, db *kvDatabase) time.Duration {
	t.Helper()
	return time.Duration(db.datastore.retention()) * time.Millisecond
}

func TestAFixedRetentionIsKeptAndChecked(t *testing.T) {
	mn := peertest.Net(t)
	logger := logging.Logger("test")
	db, err := open(mockPeer(t, mn), "fixed/a", WithLogger(logger), WithRetention(96*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := ttlOf(t, db); got != 96*time.Hour {
		t.Fatalf("a fixed T of 96h became %s", got)
	}
	if _, err := Open(mockPeer(t, mn), "fixed/b", WithLogger(logger), WithRetention(time.Minute)); err == nil {
		t.Fatal("a database opened with a T under ten margins")
	}
}

func TestAnOpenDatabaseMovesToANewT(t *testing.T) {
	mn := peertest.Net(t)
	db, err := open(mockPeer(t, mn), "moves/a", WithLogger(logging.Logger("test")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CanRetain(time.Minute); err == nil {
		t.Fatal("a T under ten margins can be held")
	}
	if err := db.CanRetain(72 * time.Hour); err != nil {
		t.Fatal(err)
	}
	if got := ttlOf(t, db); got != testOptions().Retention {
		t.Fatalf("asking changed T to %s", got)
	}
	if err := db.SetRetention(72 * time.Hour); err != nil {
		t.Fatal(err)
	}
	if got := ttlOf(t, db); got != 72*time.Hour {
		t.Fatalf("T is %s, not 72h", got)
	}
}

// saying is a T that a test changes while a database follows it.
type saying struct {
	mu   sync.Mutex
	says time.Duration
	err  error
}

func (s *saying) Retention(context.Context) (time.Duration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.says, s.err
}

func (s *saying) set(t time.Duration, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.says, s.err = t, err
}

func TestADatabaseFollowsTheRegionsT(t *testing.T) {
	mn := peertest.Net(t)
	region := &saying{says: 72 * time.Hour}
	db, openErr := open(mockPeer(t, mn), "follows/a", WithLogger(logging.Logger("test")), WithRetentionFrom(region, time.Millisecond))
	if openErr != nil {
		t.Fatal(openErr)
	}
	defer db.Close()
	waitFor(t, func() bool { return ttlOf(t, db) == 72*time.Hour })

	// A T IT CANNOT HOLD, or a read that fails, leaves it where it was.
	region.set(time.Minute, nil)
	time.Sleep(20 * time.Millisecond)
	if got := ttlOf(t, db); got != 72*time.Hour {
		t.Fatalf("moved to %s, which it cannot hold", got)
	}
	region.set(0, errors.New("no register"))
	time.Sleep(20 * time.Millisecond)
	if got := ttlOf(t, db); got != 72*time.Hour {
		t.Fatalf("a failed read moved it to %s", got)
	}

	// UNPUBLISHED IS THE DEFAULT.
	region.set(0, nil)
	waitFor(t, func() bool { return ttlOf(t, db) == DefaultRetention() })
}

func waitFor(t *testing.T, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatal("never reached")
		}
		time.Sleep(time.Millisecond)
	}
}
