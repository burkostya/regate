package storage

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestProjectRegistrationBackup(t *testing.T) {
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
	const project = "workspace/first"
	binding := ProjectRegistration{ClientSHA256: strings.Repeat("a", 64), BackendSHA256: strings.Repeat("b", 64)}
	if _, err := store.ChangeRegisteredProjectLease(ctx, project, revision.ID, "instance", 0, AcquireProjectLease, binding); err != nil {
		t.Fatal(err)
	}
	for name, deleteFrom := range map[string]string{
		"missing registration": "project_registrations",
		"missing lease":        "project_leases",
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "backup.sqlite")
			manifest, err := store.BackupVerified(file)
			if err != nil || manifest.SchemaVersion != latestSQLiteVersion {
				t.Fatalf("backup: %+v, %v", manifest, err)
			}
			db, err := sql.Open("sqlite3", "file:"+file)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := invalidateHistoricalExecution(db, &RestoreAcknowledgment{}); err != nil {
				t.Fatal(err)
			}
			got, err := scanProjectRegistration(db.QueryRow(projectRegistrationQuery, project))
			if err != nil || got != binding {
				t.Fatalf("restored registration: %+v, %v", got, err)
			}
			lease, err := scanProjectLease(db.QueryRow(projectLeaseQuery, project), revision.ID)
			if err != nil || lease.Active || lease.Generation != 1 {
				t.Fatalf("restored lease: %+v, %v", lease, err)
			}
			if _, err := db.Exec("DELETE FROM " + deleteFrom); err != nil {
				t.Fatal(err)
			}
			if _, err := VerifyBackup(file); !errors.Is(err, ErrInvalidBackup) {
				t.Fatalf("orphaned project state accepted: %v", err)
			}
		})
	}
}
