package storage

import (
	"context"
	"database/sql"
	"errors"
)

// ProjectRegistration records the permanent bearer verifier and broker
// identity of an automatically assigned project route. Its lease is separate.
type ProjectRegistration struct {
	ClientSHA256  string
	BackendSHA256 string
}

const projectRegistrationQuery = `SELECT client_sha256, backend_sha256 FROM project_registrations WHERE project=?`

func scanProjectRegistration(row *sql.Row) (ProjectRegistration, error) {
	var registration ProjectRegistration
	err := row.Scan(&registration.ClientSHA256, &registration.BackendSHA256)
	return registration, err
}

func (s *Store) ProjectRegistration(ctx context.Context, project string) (ProjectRegistration, error) {
	return scanProjectRegistration(s.db.QueryRowContext(ctx, projectRegistrationQuery, project))
}

func (s *Store) ChangeRegisteredProjectLease(ctx context.Context, project, revision, instance string, generation int64,
	action ProjectLeaseAction, registration ProjectRegistration) (ProjectLease, error) {
	return s.changeProjectLease(ctx, project, revision, instance, generation, action, &registration)
}

func bindProjectRegistration(ctx context.Context, tx *sql.Tx, project string, proposed ProjectRegistration, action ProjectLeaseAction) error {
	current, err := scanProjectRegistration(tx.QueryRowContext(ctx, projectRegistrationQuery, project))
	if errors.Is(err, sql.ErrNoRows) && action == AcquireProjectLease {
		result, err := tx.ExecContext(ctx, `INSERT INTO project_registrations (project, client_sha256, backend_sha256)
			VALUES (?, ?, ?) ON CONFLICT(client_sha256) DO NOTHING`, project, proposed.ClientSHA256, proposed.BackendSHA256)
		if err != nil {
			return err
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if rows != 1 {
			return ErrProjectLeaseConflict
		}
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return ErrProjectLeaseConflict
	}
	if err != nil {
		return err
	}
	if proposed.BackendSHA256 != current.BackendSHA256 || (action == AcquireProjectLease && proposed.ClientSHA256 != current.ClientSHA256) {
		return ErrProjectLeaseConflict
	}
	return nil
}
