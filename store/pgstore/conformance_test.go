package pgstore_test

import (
	"context"
	"testing"

	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/store/pgstore"
	"github.com/SnapdragonPartners/maestro-agents/store/storetest"
)

// The Postgres store serializes commits with claims through a row lock, so
// TEST-6 here, through the pause hook, is evidence of fencing. Reopen is a
// new Store over the same database, as a process restart would make.
func TestConformance(t *testing.T) {
	needDB(t)
	open := func(t testing.TB, o storetest.Options) store.Store {
		t.Helper()
		s, err := pgstore.New(context.Background(), mainDB, pgstore.WithClock(o.Now), pgstore.WithPauseHook(o.Pause))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return s
	}
	storetest.Run(t, storetest.Harness{
		Open: func(t testing.TB, o storetest.Options) store.Store {
			truncate(t, mainDB)
			return open(t, o)
		},
		Reopen: func(t testing.TB, s store.Store, o storetest.Options) store.Store {
			if err := s.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			return open(t, o)
		},
	})
}
