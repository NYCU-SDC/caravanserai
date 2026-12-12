package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/store"

	"github.com/jackc/pgx/v5"
)

const kindProjectGroup = "ProjectGroup"
const projectGroupColumns = `name, namespace, uid, resource_version, spec, status, labels, annotations, created_at, updated_at`

// CreateProjectGroup stores policy without publishing workload events.
func (s *Store) CreateProjectGroup(ctx context.Context, group *v1.ProjectGroup) error {
	spec, labels, annotations, err := marshalProjectGroup(group)
	if err != nil {
		return err
	}
	group.TypeMeta = v1.TypeMeta{APIVersion: v1.APIVersion, Kind: kindProjectGroup}
	group.ObjectMeta.UID = newUID()
	group.Namespace = defaultNamespace
	group.SpecRevision = 0
	// PostgreSQL timestamps have microsecond precision; return the same value we store.
	group.CreatedAt = time.Now().UTC().Truncate(time.Microsecond)
	group.UpdatedAt = group.CreatedAt
	_, err = s.pool.Exec(ctx, `INSERT INTO resources
  (kind, name, namespace, uid, phase, spec, status, labels, annotations, created_at, updated_at, resource_version)
  VALUES ($1, $2, $3, $4, '', $5, '{}', $6, $7, $8, $8, 1)`,
		kindProjectGroup, group.Name, defaultNamespace, group.UID, spec, labels, annotations, group.CreatedAt)
	if isUniqueViolation(err) {
		return store.ErrAlreadyExists
	}
	if err != nil {
		return fmt.Errorf("postgres: create projectgroup %q: %w", group.Name, err)
	}
	group.ResourceVersion = 1
	return nil
}

func (s *Store) GetProjectGroup(ctx context.Context, name string) (*v1.ProjectGroup, error) {
	return scanProjectGroup(s.pool.QueryRow(ctx, `SELECT `+projectGroupColumns+`
  FROM resources WHERE kind = $1 AND namespace = $2 AND name = $3`, kindProjectGroup, defaultNamespace, name))
}

func (s *Store) ListProjectGroups(ctx context.Context) ([]*v1.ProjectGroup, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+projectGroupColumns+`
  FROM resources WHERE kind = $1 AND namespace = $2 ORDER BY name`, kindProjectGroup, defaultNamespace)
	if err != nil {
		return nil, fmt.Errorf("postgres: list projectgroups: %w", err)
	}
	defer rows.Close()
	groups := make([]*v1.ProjectGroup, 0)
	for rows.Next() {
		group, err := scanProjectGroup(rows)
		if err != nil {
			return nil, err
		}
		groups = append(groups, group)
	}
	return groups, rows.Err()
}

// UpdateProjectGroup preserves server-owned metadata and returns the stored row.
func (s *Store) UpdateProjectGroup(ctx context.Context, group *v1.ProjectGroup) error {
	spec, labels, annotations, err := marshalProjectGroup(group)
	if err != nil {
		return err
	}
	updated, err := scanProjectGroup(s.pool.QueryRow(ctx, `UPDATE resources
  SET spec = $1, labels = $2, annotations = $3, updated_at = NOW(), resource_version = resource_version + 1
  WHERE kind = $4 AND namespace = $5 AND name = $6 RETURNING `+projectGroupColumns,
		spec, labels, annotations, kindProjectGroup, defaultNamespace, group.Name))
	if err != nil {
		return fmt.Errorf("postgres: update projectgroup %q: %w", group.Name, err)
	}
	*group = *updated
	return nil
}

func (s *Store) DeleteProjectGroup(ctx context.Context, name string) error {
	// Count every remaining Project row: terminating workloads still hold a reference.
	// A concurrent Project write can race this check because membership has no FK;
	// the stored effective Project spec remains independent of Group existence.
	if _, err := s.GetProjectGroup(ctx, name); err != nil {
		return err
	}
	var count int
	err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM resources
  WHERE kind = $1 AND namespace = $2 AND spec->>'groupRef' = $3`, kindProject, defaultNamespace, name).Scan(&count)
	if err != nil {
		return fmt.Errorf("postgres: count projectgroup references: %w", err)
	}
	if count > 0 {
		return fmt.Errorf("projectgroup %q is referenced by %d project(s): %w", name, count, store.ErrConflictState)
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM resources WHERE kind = $1 AND namespace = $2 AND name = $3`, kindProjectGroup, defaultNamespace, name)
	if err != nil {
		return fmt.Errorf("postgres: delete projectgroup %q: %w", name, err)
	}
	if tag.RowsAffected() == 0 {
		return store.ErrNotFound
	}
	return nil
}

func marshalProjectGroup(group *v1.ProjectGroup) (spec, labels, annotations []byte, err error) {
	if spec, err = json.Marshal(group.Spec); err != nil {
		return
	}
	if labels, err = json.Marshal(group.Labels); err != nil {
		return
	}
	annotations, err = json.Marshal(group.Annotations)
	return
}

func scanProjectGroup(row pgx.Row) (*v1.ProjectGroup, error) {
	group := &v1.ProjectGroup{TypeMeta: v1.TypeMeta{APIVersion: v1.APIVersion, Kind: kindProjectGroup}}
	var spec, status, labels, annotations []byte
	err := row.Scan(&group.Name, &group.Namespace, &group.UID, &group.ResourceVersion,
		&spec, &status, &labels, &annotations, &group.CreatedAt, &group.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("postgres: scan projectgroup: %w", err)
	}
	if err := unmarshalFields(group.Name, spec, &group.Spec, status, &group.Status, labels, &group.Labels, annotations, &group.Annotations); err != nil {
		return nil, fmt.Errorf("postgres: unmarshal projectgroup %q: %w", group.Name, err)
	}
	return group, nil
}
