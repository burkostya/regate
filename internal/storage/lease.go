package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

var ErrExecutionLeaseHeld = errors.New("another Regate worker holds the execution lease")
var ErrExecutionLeaseLost = errors.New("Regate execution lease lost; external effects are fenced")

const executionLeaseName = "default"
const leaseLifetime = 30 * time.Second
const leaseHeartbeat = 5 * time.Second

func leaseLiveTx(tx *sql.Tx, now int64) (bool, error) {
	var deadline int64
	err := tx.QueryRow("SELECT deadline_ns FROM execution_leases WHERE name=?", executionLeaseName).Scan(&deadline)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return deadline > now, nil
}

// AcquireExecutionLease promotes a single process to execution leader.
// Monotone epochs prevent an old worker from renewing a lease after takeover.
// A new execution leader may only start after the existing lease is released
// or expires. The lease is internal to Regate; no upstream is trusted to
// enforce it unless an effect adapter explicitly supports fencing.
func (s *Store) AcquireExecutionLease() error {
	return s.AcquireExecutionLeaseContext(context.Background())
}

// AcquireExecutionLeaseContext lets a waiting process stop on shutdown.
func (s *Store) AcquireExecutionLeaseContext(ctx context.Context) error {
	if err := checkRestoreQuarantine(s.Dir); err != nil {
		return err
	}
	s.mu.RLock()
	already := s.leaseOwner != ""
	s.mu.RUnlock()
	if already {
		return fmt.Errorf("execution lease already acquired by this store")
	}

	owner := ID()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var prior string
	var epoch, deadline int64
	err = tx.QueryRow("SELECT holder,epoch,deadline_ns FROM execution_leases WHERE name=?", executionLeaseName).
		Scan(&prior, &epoch, &deadline)
	now := time.Now().UnixNano()
	switch {
	case errors.Is(err, sql.ErrNoRows):
		epoch = 1
		_, err = tx.Exec(`INSERT INTO execution_leases(name,holder,epoch,deadline_ns) VALUES(?,?,?,?)`,
			executionLeaseName, owner, epoch, now+int64(leaseLifetime))
	case err != nil:
		return err
	case deadline > now:
		return ErrExecutionLeaseHeld
	default:
		epoch++
		_, err = tx.Exec(`UPDATE execution_leases SET holder=?,epoch=?,deadline_ns=?
            WHERE name=?`, owner, epoch, now+int64(leaseLifetime), executionLeaseName)
	}
	if err != nil {
		return err
	}
	// Leader promotion and abandoned-work recovery share one transaction.
	// An observer might have opened the DB while the previous lease was
	// alive, then acquired leadership after it expired; recover at promotion,
	// not solely based on the earlier startup snapshot.
	if err = recoverDispatches(tx); err != nil {
		return err
	}
	if err = recoverInterruptedTasksTx(tx); err != nil {
		return err
	}
	if err = recoverRefreshingGrantsTx(tx); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}

	s.mu.Lock()
	s.leaseOwner = owner
	s.leaseEpoch = epoch
	s.leaseLost = false
	failure, reportFailure := context.WithCancelCause(context.Background())
	s.leaseFailure = failure
	s.leaseStop = make(chan struct{})
	s.leaseDone = make(chan struct{})
	stop, done := s.leaseStop, s.leaseDone
	s.mu.Unlock()
	go s.renewExecutionLease(owner, epoch, stop, done, reportFailure)
	return nil
}

// ExecutionLeaseFailure is canceled with a sanitized cause if the heartbeat
// fails. A deliberate release does not signal a worker failure.
func (s *Store) ExecutionLeaseFailure() context.Context {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.leaseFailure == nil {
		return context.Background()
	}
	return s.leaseFailure
}

func (s *Store) renewExecutionLease(owner string, epoch int64, stop <-chan struct{}, done chan<- struct{}, reportFailure context.CancelCauseFunc) {
	defer close(done)
	ticker := time.NewTicker(leaseHeartbeat)
	defer ticker.Stop()
	lastPrune := time.Now()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			err := s.heartbeatExecutionLease(ctx, owner, epoch)
			cancel()
			if err != nil {
				s.mu.Lock()
				if s.leaseOwner == owner && s.leaseEpoch == epoch {
					s.leaseLost = true
					reportFailure(err)
				}
				s.mu.Unlock()
				return
			}
			if time.Since(lastPrune) >= time.Hour {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				_, _ = s.db.ExecContext(ctx, pruneToolCallsSQL, toolCallCutoff(time.Now()))
				cancel()
				lastPrune = time.Now()
			}
		}
	}
}

func (s *Store) heartbeatExecutionLease(ctx context.Context, owner string, epoch int64) error {
	// The store uses BEGIN IMMEDIATE. Sample the wall clock only after
	// obtaining the writer lock so a stale timestamp from before a long
	// SQLite wait cannot let a heartbeat revive an expired lease.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return leaseHeartbeatError(ctx, epoch, "begin transaction")
	}
	defer tx.Rollback()
	now := time.Now().UnixNano()
	result, err := tx.ExecContext(ctx, `UPDATE execution_leases SET deadline_ns=?
        WHERE name=? AND holder=? AND epoch=? AND deadline_ns>?`,
		now+int64(leaseLifetime), executionLeaseName, owner, epoch, now)
	if err != nil {
		return leaseHeartbeatError(ctx, epoch, "update")
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return leaseHeartbeatError(ctx, epoch, "check update")
	}
	if affected != 1 {
		var actual string
		var actualEpoch int64
		err := tx.QueryRowContext(ctx, "SELECT holder, epoch FROM execution_leases WHERE name=?", executionLeaseName).Scan(&actual, &actualEpoch)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: heartbeat found no lease (epoch %d)", ErrExecutionLeaseLost, epoch)
		case err != nil:
			return leaseHeartbeatError(ctx, epoch, "read rejected lease")
		case actual != owner || actualEpoch != epoch:
			return fmt.Errorf("%w: lease replaced (epoch %d)", ErrExecutionLeaseLost, epoch)
		default:
			return fmt.Errorf("%w: lease expired (epoch %d)", ErrExecutionLeaseLost, epoch)
		}
	}
	if err := tx.Commit(); err != nil {
		return leaseHeartbeatError(ctx, epoch, "commit")
	}
	return nil
}

// Do not put database errors (which may carry paths or input) in service logs.
func leaseHeartbeatError(ctx context.Context, epoch int64, operation string) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%w: SQLite heartbeat timed out during %s (epoch %d)", ErrExecutionLeaseLost, operation, epoch)
	}
	return fmt.Errorf("%w: SQLite heartbeat failed during %s (epoch %d)", ErrExecutionLeaseLost, operation, epoch)
}
func (s *Store) releaseExecutionLease() {
	s.mu.Lock()
	if s.leaseOwner == "" {
		s.mu.Unlock()
		return
	}
	owner, epoch := s.leaseOwner, s.leaseEpoch
	stop, done := s.leaseStop, s.leaseDone
	s.leaseLost = true
	s.leaseOwner = ""
	s.mu.Unlock()

	close(stop)
	<-done
	// Keep an unowned row so the next leader advances the epoch even when
	// it starts after a graceful release rather than after a hard crash.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = s.db.ExecContext(ctx, `UPDATE execution_leases SET holder='', deadline_ns=0
        WHERE name=? AND holder=? AND epoch=?`, executionLeaseName, owner, epoch)
}

// CheckExecutionLease must be called at every potentially external effect
// boundary. Stores used only for offline import/admin and unit tests may not
// own a lease, but cannot dispatch while another live worker holds one.
func (s *Store) CheckExecutionLease(ctx context.Context) error {
	if err := checkRestoreQuarantine(s.Dir); err != nil {
		return err
	}
	s.mu.RLock()
	owner, epoch, lost := s.leaseOwner, s.leaseEpoch, s.leaseLost
	s.mu.RUnlock()
	if lost {
		return ErrExecutionLeaseLost
	}
	var actual string
	var actualEpoch, deadline int64
	err := s.db.QueryRowContext(ctx, `SELECT holder,epoch,deadline_ns
        FROM execution_leases WHERE name=?`, executionLeaseName).
		Scan(&actual, &actualEpoch, &deadline)
	if errors.Is(err, sql.ErrNoRows) {
		if owner != "" {
			return ErrExecutionLeaseLost
		}
		return nil
	}
	if err != nil {
		return err
	}
	return checkLeaseRow(owner, epoch, actual, actualEpoch, deadline)
}

func checkLeaseRow(owner string, epoch int64, actual string, actualEpoch, deadline int64) error {
	if owner == "" && actual == "" && deadline == 0 {
		return nil
	}
	if deadline <= time.Now().UnixNano() {
		return ErrExecutionLeaseLost
	}
	if owner == "" {
		return ErrExecutionLeaseHeld
	}
	if actual != owner || actualEpoch != epoch {
		return ErrExecutionLeaseLost
	}
	return nil
}

// RequireExecutionLeader is the mandatory engine admission rule. A Store
// opened for offline analysis cannot dispatch effects merely because no other
// worker happens to have acquired the lease yet.
func (s *Store) RequireExecutionLeader(ctx context.Context) error {
	if err := checkRestoreQuarantine(s.Dir); err != nil {
		return err
	}
	s.mu.RLock()
	owner, lost := s.leaseOwner, s.leaseLost
	s.mu.RUnlock()
	if lost {
		return ErrExecutionLeaseLost
	}
	if owner == "" {
		return ErrExecutionLeaseHeld
	}
	return s.CheckExecutionLease(ctx)
}

// checkExecutionLeaseTx guards external effect admission and revision
// publication in the transaction that records the change.
func (s *Store) checkExecutionLeaseTx(tx *sql.Tx) error {
	if err := checkRestoreQuarantine(s.Dir); err != nil {
		return err
	}
	s.mu.RLock()
	owner, epoch, lost := s.leaseOwner, s.leaseEpoch, s.leaseLost
	s.mu.RUnlock()
	if lost {
		return ErrExecutionLeaseLost
	}
	var actual string
	var actualEpoch, deadline int64
	err := tx.QueryRow(`SELECT holder,epoch,deadline_ns
        FROM execution_leases WHERE name=?`, executionLeaseName).
		Scan(&actual, &actualEpoch, &deadline)
	if errors.Is(err, sql.ErrNoRows) {
		if owner != "" {
			return ErrExecutionLeaseLost
		}
		return nil
	}
	if err != nil {
		return err
	}
	return checkLeaseRow(owner, epoch, actual, actualEpoch, deadline)
}
