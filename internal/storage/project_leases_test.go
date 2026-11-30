package storage

import (
	"context"
	"errors"
	"testing"
)

func TestProjectLeaseExpiryPreservesFence(t *testing.T) {
	ctx := context.Background()
	store, err := New(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.AcquireExecutionLeaseContext(ctx); err != nil {
		t.Fatal(err)
	}
	revision, _, err := store.Active()
	if err != nil {
		t.Fatal(err)
	}
	change := func(instance string, generation int64, action ProjectLeaseAction) (ProjectLease, error) {
		return store.ChangeProjectLease(ctx, "a", revision.ID, instance, generation, action)
	}
	first, err := change("first", 0, AcquireProjectLease)
	if err != nil || !first.Active {
		t.Fatalf("initial lease: %+v, %v", first, err)
	}
	if _, err := store.db.Exec("UPDATE project_leases SET expires_ns=1 WHERE project='a'"); err != nil {
		t.Fatal(err)
	}
	expired, err := store.ProjectLease(ctx, "a", revision.ID)
	if err != nil || expired.Active || expired.Generation != first.Generation {
		t.Fatalf("expired lease: %+v, %v", expired, err)
	}
	if _, err := change("first", 0, AcquireProjectLease); !errors.Is(err, ErrProjectLeaseConflict) {
		t.Fatalf("stale acquire: %v", err)
	}
	if _, err := change("first", first.Generation, RenewProjectLease); !errors.Is(err, ErrProjectLeaseConflict) {
		t.Fatalf("stale renewal: %v", err)
	}

	type acquisition struct {
		instance string
		lease    ProjectLease
		err      error
	}
	results := make(chan acquisition, 2)
	for _, instance := range []string{"second", "third"} {
		go func() {
			lease, err := change(instance, first.Generation, AcquireProjectLease)
			results <- acquisition{instance: instance, lease: lease, err: err}
		}()
	}
	var winner acquisition
	for range 2 {
		result := <-results
		if result.err == nil {
			if winner.instance != "" {
				t.Fatal("more than one registrar acquired the next generation")
			}
			winner = result
		} else if !errors.Is(result.err, ErrProjectLeaseConflict) {
			t.Fatal(result.err)
		}
	}
	if !winner.lease.Active || winner.lease.Generation != first.Generation+1 {
		t.Fatalf("next lease: %+v", winner)
	}
	if _, err := change("first", first.Generation, ReleaseProjectLease); !errors.Is(err, ErrProjectLeaseConflict) {
		t.Fatalf("stale release: %v", err)
	}
}
