package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const projectLeaseLifetime = 30 * time.Second

var ErrProjectLeaseConflict = errors.New("project lease generation conflict")

type ProjectLease struct {
	Generation int64     `json:"generation"`
	Active     bool      `json:"active"`
	Expires    time.Time `json:"expires_at,omitzero"`

	revision string
	instance string
}

func (s *Store) ProjectLease(ctx context.Context, project, revision string) (ProjectLease, error) {
	row := s.db.QueryRowContext(ctx, projectLeaseQuery, project)
	return scanProjectLease(row, revision)
}

const projectLeaseQuery = `SELECT revision, generation, instance, expires_ns FROM project_leases WHERE project=?`

func scanProjectLease(row *sql.Row, revision string) (ProjectLease, error) {
	var lease ProjectLease
	var expires int64
	err := row.Scan(&lease.revision, &lease.Generation, &lease.instance, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return ProjectLease{}, nil
	}
	if err != nil {
		return ProjectLease{}, err
	}
	if lease.revision == revision && expires > time.Now().UnixNano() {
		lease.Active = true
		lease.Expires = time.Unix(0, expires).UTC()
	}
	return lease, nil
}

type ProjectLeaseAction string

const (
	AcquireProjectLease ProjectLeaseAction = "acquire"
	RenewProjectLease   ProjectLeaseAction = "renew"
	ReleaseProjectLease ProjectLeaseAction = "release"
)

func (s *Store) ChangeProjectLease(ctx context.Context, project, revision, instance string, generation int64, action ProjectLeaseAction) (ProjectLease, error) {
	return s.changeProjectLease(ctx, project, revision, instance, generation, action, nil)
}

func (s *Store) changeProjectLease(ctx context.Context, project, revision, instance string, generation int64,
	action ProjectLeaseAction, registration *ProjectRegistration) (ProjectLease, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ProjectLease{}, err
	}
	defer tx.Rollback()
	if err := s.checkExecutionLeaseTx(tx); err != nil {
		return ProjectLease{}, err
	}
	if registration != nil {
		if err := bindProjectRegistration(ctx, tx, project, *registration, action); err != nil {
			return ProjectLease{}, err
		}
	}
	lease, err := scanProjectLease(tx.QueryRowContext(ctx, projectLeaseQuery, project), revision)
	if err != nil {
		return ProjectLease{}, err
	}
	sameInstance := lease.revision == revision && lease.instance == instance
	switch action {
	case AcquireProjectLease:
		// A replay after a lost response returns the same lease without
		// extending it. An expired acquisition cannot resurrect itself.
		if sameInstance && lease.Active && lease.Generation-1 == generation {
			return lease, nil
		}
		if lease.Active || generation != lease.Generation || generation == 1<<63-1 {
			return ProjectLease{}, ErrProjectLeaseConflict
		}
		lease.Generation++
	case RenewProjectLease, ReleaseProjectLease:
		if !sameInstance || lease.Generation != generation || (!lease.Active && action == RenewProjectLease) {
			return ProjectLease{}, ErrProjectLeaseConflict
		}
	default:
		return ProjectLease{}, errors.New("invalid project lease action")
	}

	expires := time.Now().Add(projectLeaseLifetime).UTC()
	active := action != ReleaseProjectLease
	if !active {
		expires = time.Time{}
	}
	var deadline int64
	if active {
		deadline = expires.UnixNano()
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO project_leases (project, revision, generation, instance, expires_ns)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(project) DO UPDATE SET revision=excluded.revision, generation=excluded.generation,
		instance=excluded.instance, expires_ns=excluded.expires_ns`,
		project, revision, lease.Generation, instance, deadline)
	if err != nil {
		return ProjectLease{}, err
	}
	if err := tx.Commit(); err != nil {
		return ProjectLease{}, err
	}
	return ProjectLease{Generation: lease.Generation, Active: active, Expires: expires}, nil
}
