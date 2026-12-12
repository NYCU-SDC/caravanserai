package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/event"
	"NYCU-SDC/caravanserai/internal/store"

	"go.uber.org/zap"
)

// RequestProjectDeletion checks the caller's premise and applies deletion in
// one transaction. A TTL extension or first assignment committed before the
// lock is acquired participates in the decision, instead of being overwritten.
func (s *Store) RequestProjectDeletion(ctx context.Context, name, uid string, writer v1.PhaseWriter, at time.Time, condition func(*v1.Project) bool) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("postgres: begin project deletion: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	current, err := readProject(ctx, tx, name, "FOR UPDATE")
	if err != nil {
		return false, err
	}
	if current.UID != uid {
		return false, fmt.Errorf("%w: project %q was replaced", store.ErrStaleAssignment, name)
	}
	if condition != nil && !condition(current) {
		return false, nil
	}
	next := *current
	next.Status = copyProjectStatus(current.Status)
	deleted, err := v1.PrepareProjectDeletion(&next, writer, at)
	if err != nil {
		return false, fmt.Errorf("%w: %s", store.ErrConflictState, err)
	}
	if deleted {
		_, err = tx.Exec(ctx, `DELETE FROM resources WHERE kind=$1 AND namespace=$2 AND name=$3 AND uid=$4`, kindProject, defaultNamespace, name, uid)
	} else {
		unchanged, compareErr := statusEqual(current.Status, next.Status)
		if compareErr != nil {
			return false, compareErr
		}
		if unchanged {
			return false, nil
		}
		raw, marshalErr := json.Marshal(next.Status)
		if marshalErr != nil {
			return false, fmt.Errorf("postgres: marshal deletion status: %w", marshalErr)
		}
		_, err = tx.Exec(ctx, `UPDATE resources SET phase=$1,status=$2,updated_at=$3,resource_version=resource_version+1
   WHERE kind=$4 AND namespace=$5 AND name=$6 AND uid=$7`, string(next.Status.Phase), raw, at.UTC(), kindProject, defaultNamespace, name, uid)
	}
	if err != nil {
		return false, fmt.Errorf("postgres: request project deletion %q: %w", name, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("postgres: commit project deletion: %w", err)
	}
	if !deleted {
		s.publish(event.TopicProjectUpdated, name)
	}
	s.logger.Info("Project deletion requested", zap.String("project", name), zap.String("uid", uid), zap.String("writer", string(writer)), zap.Bool("deleted", deleted))
	return deleted, nil
}
