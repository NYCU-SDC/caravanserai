// Package postgres provides a PostgreSQL-backed implementation of store.Store.
//
// Schema design:
//
//	A single "resources" table holds all resource kinds (Node, Project, …).
//	Adding a new kind never requires a schema migration — only a new Go
//	implementation of store.Store's methods for that kind.
//
//	Each row stores:
//	  kind        — resource kind string ("Node", "Project", …)
//	  name        — resource name (metadata.name), unique within a kind
//	  phase       — promoted text column for cheap filtered list queries
//	  spec        — JSONB, the desired state written by users / the API server
//	  status      — JSONB, the observed state written by the Controller Manager
//	  labels      — JSONB, promoted for future label-selector GIN queries
//	  annotations — JSONB
//	  created_at / updated_at — timestamps
//
//	spec and status are stored separately so UpdateNodeStatus / UpdateProjectStatus
//	can issue a targeted UPDATE of only the status column, avoiding the
//	read-modify-write round-trip that a single data-blob design requires.
//
// Migrations:
//
//	SQL files live in migrations/ at the module root and are embedded into
//	the binary via go:embed.  On startup, New() calls MigrateUp() which runs
//	any pending migrations using golang-migrate with the iofs source driver.
//
// Connection:
//
//	New() accepts a standard PostgreSQL URL
//	(postgres://user:pass@host:5432/dbname?sslmode=disable).
//	Internally it uses pgx/v5 via the pgxpool driver for connection pooling.
package postgres

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/event"
	"NYCU-SDC/caravanserai/internal/store"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

// newUID returns a fresh, immutable, server-generated resource UID (CARA-82).
// Generation lives in the store because that is the single point where a
// resource is first persisted; clients never supply their own value.
func newUID() string { return uuid.NewString() }

//go:embed migrations/*.sql
var migrationsFS embed.FS

const (
	kindNode    = "Node"
	kindProject = "Project"
	kindSecret  = "Secret"

	// defaultNamespace is the only namespace value 1.0 ever writes or reads.
	// Node rows are always written with this value even though NodeStore's
	// API surface doesn't expose namespace as a parameter (Node is
	// cluster-scoped). Project lookups by bare name (Get/Update/Delete/List)
	// filter on this constant since routes don't accept a namespace segment
	// yet; api/v1.ValidateNamespace rejects anything else before it reaches
	// the store.
	defaultNamespace = v1.DefaultNamespace
)

// Store is the PostgreSQL-backed implementation of store.Store.
type Store struct {
	pool   *pgxpool.Pool
	logger *zap.Logger
	bus    *event.Bus
}

// New opens a connection pool to the PostgreSQL database at databaseURL,
// runs pending schema migrations, and returns a ready-to-use Store.
// bus may be nil; if so no events are published.
func New(ctx context.Context, databaseURL string, logger *zap.Logger, bus *event.Bus) (*Store, error) {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("postgres: connect: %w", err)
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres: ping: %w", err)
	}

	if err := migrateUp(databaseURL, logger); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres: migrate: %w", err)
	}

	return &Store{pool: pool, logger: logger, bus: bus}, nil
}

// Close releases the connection pool.
func (s *Store) Close() {
	s.pool.Close()
}

// migrateUp runs all pending UP migrations embedded in the binary.
func migrateUp(databaseURL string, logger *zap.Logger) error {
	src, err := iofs.New(migrationsFS, "migrations")
	if err != nil {
		return fmt.Errorf("iofs source: %w", err)
	}

	m, err := migrate.NewWithSourceInstance("iofs", src, databaseURL)
	if err != nil {
		return fmt.Errorf("migrate new: %w", err)
	}
	m.Log = &migrateLogger{logger: logger}

	version, dirty, verErr := m.Version()
	if verErr != nil && !errors.Is(verErr, migrate.ErrNilVersion) {
		return fmt.Errorf("migrate version: %w", verErr)
	}
	if version == 0 {
		logger.Info("No existing database version detected, running migrations")
	} else {
		logger.Info("Current migration version",
			zap.Uint("version", version),
			zap.Bool("dirty", dirty),
		)
	}

	if err := m.Up(); err != nil {
		if errors.Is(err, migrate.ErrNoChange) {
			logger.Info("Database schema is up to date")
			return nil
		}
		return fmt.Errorf("migrate up: %w", err)
	}

	logger.Info("Database migration completed")
	return nil
}

// publish fires an event on the bus if one is configured.
// It is a no-op when s.bus is nil.
func (s *Store) publish(topic event.Topic, name string) {
	if s.bus != nil {
		s.bus.Publish(topic, name)
	}
}

// ============================================================
// NodeStore
// ============================================================

// CreateNode implements store.NodeStore.
func (s *Store) CreateNode(ctx context.Context, node *v1.Node) error {
	now := time.Now().UTC()
	node.ObjectMeta.CreatedAt = now
	node.ObjectMeta.UpdatedAt = now
	// UID is server-owned and assigned once at creation; ignore any inbound value.
	node.ObjectMeta.UID = newUID()

	spec, err := json.Marshal(node.Spec)
	if err != nil {
		return fmt.Errorf("postgres: marshal node spec: %w", err)
	}
	status, err := json.Marshal(node.Status)
	if err != nil {
		return fmt.Errorf("postgres: marshal node status: %w", err)
	}
	labels, err := json.Marshal(node.Labels)
	if err != nil {
		return fmt.Errorf("postgres: marshal node labels: %w", err)
	}
	annotations, err := json.Marshal(node.Annotations)
	if err != nil {
		return fmt.Errorf("postgres: marshal node annotations: %w", err)
	}

	_, err = s.pool.Exec(ctx, `
		INSERT INTO resources (kind, name, namespace, uid, phase, spec, status, labels, annotations, created_at, updated_at, resource_version)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, 1)`,
		kindNode, node.Name, defaultNamespace, node.ObjectMeta.UID, string(node.Status.State),
		spec, status, labels, annotations,
		now, now,
	)
	if err != nil {
		if isUniqueViolation(err) {
			return store.ErrAlreadyExists
		}
		return fmt.Errorf("postgres: create node %q: %w", node.Name, err)
	}
	node.ObjectMeta.Namespace = defaultNamespace
	node.ObjectMeta.ResourceVersion = 1
	s.publish(event.TopicNodeCreated, node.Name)
	return nil
}

// GetNode implements store.NodeStore.
func (s *Store) GetNode(ctx context.Context, name string) (*v1.Node, error) {
	return s.getNode(ctx, name)
}

func (s *Store) getNode(ctx context.Context, name string) (*v1.Node, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT namespace, uid, resource_version, spec, status, labels, annotations, created_at, updated_at
		FROM resources
		WHERE kind = $1 AND name = $2`,
		kindNode, name,
	)

	var (
		namespace, uid                                string
		resourceVersion                               int64
		rawSpec, rawStatus, rawLabels, rawAnnotations []byte
		createdAt, updatedAt                          time.Time
	)
	if err := row.Scan(&namespace, &uid, &resourceVersion, &rawSpec, &rawStatus, &rawLabels, &rawAnnotations, &createdAt, &updatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, store.ErrNotFound
		}
		return nil, fmt.Errorf("postgres: get node %q: %w", name, err)
	}

	node := &v1.Node{
		TypeMeta: v1.TypeMeta{APIVersion: v1.APIVersion, Kind: kindNode},
		ObjectMeta: v1.ObjectMeta{
			Name: name, UID: uid, Namespace: namespace, ResourceVersion: resourceVersion,
			CreatedAt: createdAt, UpdatedAt: updatedAt,
		},
	}
	if err := unmarshalFields(name, rawSpec, &node.Spec, rawStatus, &node.Status, rawLabels, &node.Labels, rawAnnotations, &node.Annotations); err != nil {
		return nil, fmt.Errorf("postgres: unmarshal node %q: %w", name, err)
	}
	return node, nil
}

// ListNodes implements store.NodeStore.
func (s *Store) ListNodes(ctx context.Context) ([]*v1.Node, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT name, namespace, uid, resource_version, spec, status, labels, annotations, created_at, updated_at
		FROM resources WHERE kind = $1`, kindNode)
	if err != nil {
		return nil, fmt.Errorf("postgres: list nodes: %w", err)
	}
	defer rows.Close()

	var nodes []*v1.Node
	for rows.Next() {
		var (
			name, namespace, uid                          string
			resourceVersion                               int64
			rawSpec, rawStatus, rawLabels, rawAnnotations []byte
			createdAt, updatedAt                          time.Time
		)
		if err := rows.Scan(&name, &namespace, &uid, &resourceVersion, &rawSpec, &rawStatus, &rawLabels, &rawAnnotations, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("postgres: scan node row: %w", err)
		}
		node := &v1.Node{
			TypeMeta: v1.TypeMeta{APIVersion: v1.APIVersion, Kind: kindNode},
			ObjectMeta: v1.ObjectMeta{
				Name: name, UID: uid, Namespace: namespace, ResourceVersion: resourceVersion,
				CreatedAt: createdAt, UpdatedAt: updatedAt,
			},
		}
		if err := unmarshalFields(name, rawSpec, &node.Spec, rawStatus, &node.Status, rawLabels, &node.Labels, rawAnnotations, &node.Annotations); err != nil {
			return nil, fmt.Errorf("postgres: unmarshal node %q: %w", name, err)
		}
		nodes = append(nodes, node)
	}
	return nodes, rows.Err()
}

// UpdateNode implements store.NodeStore.
func (s *Store) UpdateNode(ctx context.Context, node *v1.Node) error {
	node.ObjectMeta.UpdatedAt = time.Now().UTC()

	spec, err := json.Marshal(node.Spec)
	if err != nil {
		return fmt.Errorf("postgres: marshal node spec: %w", err)
	}
	status, err := json.Marshal(node.Status)
	if err != nil {
		return fmt.Errorf("postgres: marshal node status: %w", err)
	}
	labels, err := json.Marshal(node.Labels)
	if err != nil {
		return fmt.Errorf("postgres: marshal labels: %w", err)
	}
	annotations, err := json.Marshal(node.Annotations)
	if err != nil {
		return fmt.Errorf("postgres: marshal annotations: %w", err)
	}

	err = s.pool.QueryRow(ctx, `
		UPDATE resources
		SET phase = $1, spec = $2, status = $3, labels = $4, annotations = $5, updated_at = $6,
		    resource_version = resource_version + 1
		WHERE kind = $7 AND name = $8
		RETURNING resource_version`,
		string(node.Status.State), spec, status, labels, annotations,
		node.ObjectMeta.UpdatedAt, kindNode, node.Name,
	).Scan(&node.ObjectMeta.ResourceVersion)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: node %q", store.ErrNotFound, node.Name)
		}
		return fmt.Errorf("postgres: update node %q: %w", node.Name, err)
	}
	return nil
}

// UpdateNodeSpec implements store.NodeStore.
// Only the spec, labels, annotations, and updated_at columns are written;
// status and phase are untouched.
func (s *Store) UpdateNodeSpec(ctx context.Context, node *v1.Node) error {
	now := time.Now().UTC()

	spec, err := json.Marshal(node.Spec)
	if err != nil {
		return fmt.Errorf("postgres: marshal node spec: %w", err)
	}
	labels, err := json.Marshal(node.Labels)
	if err != nil {
		return fmt.Errorf("postgres: marshal node labels: %w", err)
	}
	annotations, err := json.Marshal(node.Annotations)
	if err != nil {
		return fmt.Errorf("postgres: marshal node annotations: %w", err)
	}

	err = s.pool.QueryRow(ctx, `
		UPDATE resources
		SET spec = $1, labels = $2, annotations = $3, updated_at = $4,
		    resource_version = resource_version + 1
		WHERE kind = $5 AND name = $6
		RETURNING resource_version`,
		spec, labels, annotations, now, kindNode, node.Name,
	).Scan(&node.ObjectMeta.ResourceVersion)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: node %q", store.ErrNotFound, node.Name)
		}
		return fmt.Errorf("postgres: update node spec %q: %w", node.Name, err)
	}
	s.publish(event.TopicNodeUpdated, node.Name)
	return nil
}

// DeleteNode implements store.NodeStore.
func (s *Store) DeleteNode(ctx context.Context, name string) error {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM resources WHERE kind = $1 AND name = $2`, kindNode, name)
	if err != nil {
		return fmt.Errorf("postgres: delete node %q: %w", name, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: node %q", store.ErrNotFound, name)
	}
	return nil
}

// UpdateNodeStatus implements store.NodeStore.
// Only the status column (and the promoted phase column) are written; spec is
// untouched, so concurrent API-server spec updates are not clobbered.
//
// A TopicNodeUpdated event is published only when the node's phase actually
// changes (e.g. Ready→NotReady), not on every heartbeat refresh.
func (s *Store) UpdateNodeStatus(ctx context.Context, name string, status v1.NodeStatus) error {
	raw, err := json.Marshal(status)
	if err != nil {
		return fmt.Errorf("postgres: marshal node status: %w", err)
	}

	// Use a CTE to atomically capture the old phase before the UPDATE.
	// This avoids a separate SELECT and any TOCTOU race conditions.
	var oldPhase string
	err = s.pool.QueryRow(ctx, `
		WITH old AS (
			SELECT phase FROM resources WHERE kind = $4 AND name = $5
		)
		UPDATE resources
		SET phase = $1, status = $2, updated_at = $3, resource_version = resource_version + 1
		WHERE kind = $4 AND name = $5
		RETURNING (SELECT phase FROM old) AS old_phase`,
		string(status.State), raw, time.Now().UTC(), kindNode, name,
	).Scan(&oldPhase)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: node %q", store.ErrNotFound, name)
		}
		return fmt.Errorf("postgres: update node status %q: %w", name, err)
	}

	if oldPhase != string(status.State) {
		s.publish(event.TopicNodeUpdated, name)
	}
	return nil
}

// ============================================================
// ProjectStore
// ============================================================

// CreateProject implements store.ProjectStore.
func (s *Store) CreateProject(ctx context.Context, project *v1.Project) error {
	now := time.Now().UTC()
	project.ObjectMeta.CreatedAt = now
	project.ObjectMeta.UpdatedAt = now
	// UID is server-owned and assigned once at creation; ignore any inbound value.
	project.ObjectMeta.UID = newUID()
	if project.ObjectMeta.Namespace == "" {
		project.ObjectMeta.Namespace = defaultNamespace
	}

	spec, err := json.Marshal(project.Spec)
	if err != nil {
		return fmt.Errorf("postgres: marshal project spec: %w", err)
	}
	status, err := json.Marshal(project.Status)
	if err != nil {
		return fmt.Errorf("postgres: marshal project status: %w", err)
	}
	labels, err := json.Marshal(project.Labels)
	if err != nil {
		return fmt.Errorf("postgres: marshal project labels: %w", err)
	}
	annotations, err := json.Marshal(project.Annotations)
	if err != nil {
		return fmt.Errorf("postgres: marshal project annotations: %w", err)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("postgres: begin create project %q: %w", project.Name, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	_, err = tx.Exec(ctx, `
		INSERT INTO resources (kind, name, namespace, uid, phase, spec, status, labels, annotations, created_at, updated_at, resource_version, spec_revision)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, 1, 1)`,
		kindProject, project.Name, project.ObjectMeta.Namespace, project.ObjectMeta.UID, string(project.Status.Phase),
		spec, status, labels, annotations,
		now, now,
	)
	if err != nil {
		if isUniqueViolation(err) {
			return store.ErrAlreadyExists
		}
		return fmt.Errorf("postgres: create project %q: %w", project.Name, err)
	}
	if err := replaceProjectHosts(ctx, tx, project); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("postgres: commit create project %q: %w", project.Name, err)
	}
	project.ObjectMeta.ResourceVersion = 1
	project.ObjectMeta.SpecRevision = 1
	s.publish(event.TopicProjectCreated, project.Name)
	return nil
}

// GetProject implements store.ProjectStore.
func (s *Store) GetProject(ctx context.Context, name string) (*v1.Project, error) {
	return s.getProject(ctx, name)
}

func (s *Store) getProject(ctx context.Context, name string) (*v1.Project, error) {
	return readProject(ctx, s.pool, name, "")
}

// rowQuerier is what readProject needs from a pool or a transaction.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// readProject reads one Project through q. lock is appended to the query
// verbatim; FinalizeProject passes "FOR UPDATE" to hold the row until its
// transaction ends.
func readProject(ctx context.Context, q rowQuerier, name, lock string) (*v1.Project, error) {
	row := q.QueryRow(ctx, `
		SELECT namespace, uid, resource_version, spec_revision, spec, status, labels, annotations, created_at, updated_at
		FROM resources
		WHERE kind = $1 AND namespace = $2 AND name = $3 `+lock,
		kindProject, defaultNamespace, name,
	)

	var (
		namespace, uid                                string
		resourceVersion, specRevision                 int64
		rawSpec, rawStatus, rawLabels, rawAnnotations []byte
		createdAt, updatedAt                          time.Time
	)
	if err := row.Scan(&namespace, &uid, &resourceVersion, &specRevision, &rawSpec, &rawStatus, &rawLabels, &rawAnnotations, &createdAt, &updatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, store.ErrNotFound
		}
		return nil, fmt.Errorf("postgres: get project %q: %w", name, err)
	}

	project := &v1.Project{
		TypeMeta: v1.TypeMeta{APIVersion: v1.APIVersion, Kind: kindProject},
		ObjectMeta: v1.ObjectMeta{
			Name: name, UID: uid, Namespace: namespace, ResourceVersion: resourceVersion,
			SpecRevision: specRevision, CreatedAt: createdAt, UpdatedAt: updatedAt,
		},
	}
	if err := unmarshalFields(name, rawSpec, &project.Spec, rawStatus, &project.Status, rawLabels, &project.Labels, rawAnnotations, &project.Annotations); err != nil {
		return nil, fmt.Errorf("postgres: unmarshal project %q: %w", name, err)
	}
	return project, nil
}

// ListProjects implements store.ProjectStore.
func (s *Store) ListProjects(ctx context.Context) ([]*v1.Project, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT name, namespace, uid, resource_version, spec_revision, spec, status, labels, annotations, created_at, updated_at
		FROM resources WHERE kind = $1 AND namespace = $2`, kindProject, defaultNamespace)
	if err != nil {
		return nil, fmt.Errorf("postgres: list projects: %w", err)
	}
	defer rows.Close()

	return scanProjects(rows)
}

// ListProjectsByPhase implements store.ProjectStore.
// Uses the promoted phase column + idx_resources_kind_phase index.
func (s *Store) ListProjectsByPhase(ctx context.Context, phase v1.ProjectPhase) ([]*v1.Project, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT name, namespace, uid, resource_version, spec_revision, spec, status, labels, annotations, created_at, updated_at
		FROM resources WHERE kind = $1 AND namespace = $2 AND phase = $3`,
		kindProject, defaultNamespace, string(phase),
	)
	if err != nil {
		return nil, fmt.Errorf("postgres: list projects by phase %q: %w", phase, err)
	}
	defer rows.Close()

	return scanProjects(rows)
}

// ListProjectsByPhases implements store.ProjectStore.
// Returns all Projects whose phase is one of the given phases.
// Uses a single query with = ANY($2) to hit the kind_phase index efficiently.
func (s *Store) ListProjectsByPhases(ctx context.Context, phases []v1.ProjectPhase) ([]*v1.Project, error) {
	if len(phases) == 0 {
		return nil, nil
	}

	phaseStrings := make([]string, len(phases))
	for i, p := range phases {
		phaseStrings[i] = string(p)
	}

	rows, err := s.pool.Query(ctx, `
		SELECT name, namespace, uid, resource_version, spec_revision, spec, status, labels, annotations, created_at, updated_at
		FROM resources WHERE kind = $1 AND namespace = $2 AND phase = ANY($3)`,
		kindProject, defaultNamespace, phaseStrings,
	)
	if err != nil {
		return nil, fmt.Errorf("postgres: list projects by phases %v: %w", phases, err)
	}
	defer rows.Close()

	return scanProjects(rows)
}

// ListProjectsByNodeRef implements store.ProjectStore.
// Returns all Projects assigned to nodeRef whose phase is one of phases.
// nodeRef is stored inside the status JSONB column (not a promoted column),
// so we query it with the ->> operator. The promoted phase column is still
// used for the phase filter, keeping that part index-friendly.
func (s *Store) ListProjectsByNodeRef(ctx context.Context, nodeRef string, phases []v1.ProjectPhase) ([]*v1.Project, error) {
	if len(phases) == 0 {
		return nil, nil
	}

	phaseStrings := make([]string, len(phases))
	for i, p := range phases {
		phaseStrings[i] = string(p)
	}

	rows, err := s.pool.Query(ctx, `
		SELECT name, namespace, uid, resource_version, spec_revision, spec, status, labels, annotations, created_at, updated_at
		FROM resources
		WHERE kind = $1 AND namespace = $2 AND phase = ANY($3) AND status->>'nodeRef' = $4`,
		kindProject, defaultNamespace, phaseStrings, nodeRef,
	)
	if err != nil {
		return nil, fmt.Errorf("postgres: list projects by node_ref %q phases %v: %w", nodeRef, phases, err)
	}
	defer rows.Close()

	return scanProjects(rows)
}

// ListProjectsOwingCleanup implements store.ProjectStore.
//
// The JSONB containment test selects every Project whose obligation list has
// an entry for nodeName, resolved or not; deciding which entries are tasks is
// left to the caller, so the rule lives in one place (Project.CleanupTasksFor)
// rather than being split between SQL and Go.
func (s *Store) ListProjectsOwingCleanup(ctx context.Context, nodeName string) ([]*v1.Project, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT name, namespace, uid, resource_version, spec_revision, spec, status, labels, annotations, created_at, updated_at
		FROM resources
		WHERE kind = $1 AND namespace = $2
		  AND status->'recovery'->'cleanupObligations' @> jsonb_build_array(
		        jsonb_build_object('assignment', jsonb_build_object('nodeName', $3::text)))`,
		kindProject, defaultNamespace, nodeName,
	)
	if err != nil {
		return nil, fmt.Errorf("postgres: list projects owing cleanup on %q: %w", nodeName, err)
	}
	defer rows.Close()

	return scanProjects(rows)
}

// UpdateProject implements store.ProjectStore.
func (s *Store) UpdateProject(ctx context.Context, project *v1.Project) error {
	project.ObjectMeta.UpdatedAt = time.Now().UTC()
	if project.ObjectMeta.Namespace == "" {
		project.ObjectMeta.Namespace = defaultNamespace
	}

	spec, err := json.Marshal(project.Spec)
	if err != nil {
		return fmt.Errorf("postgres: marshal project spec: %w", err)
	}
	status, err := json.Marshal(project.Status)
	if err != nil {
		return fmt.Errorf("postgres: marshal project status: %w", err)
	}
	labels, err := json.Marshal(project.Labels)
	if err != nil {
		return fmt.Errorf("postgres: marshal labels: %w", err)
	}
	annotations, err := json.Marshal(project.Annotations)
	if err != nil {
		return fmt.Errorf("postgres: marshal annotations: %w", err)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("postgres: begin update project %q: %w", project.Name, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	current, err := readProject(ctx, tx, project.Name, "FOR UPDATE")
	if err != nil {
		return err
	}
	if err := v1.CheckProjectGroupIdentity(current, project); err != nil {
		return err
	}
	var uid string
	var version int64
	err = tx.QueryRow(ctx, `
		UPDATE resources
		SET phase = $1, spec = $2, status = $3, labels = $4, annotations = $5, updated_at = $6,
		    resource_version = resource_version + 1
		WHERE kind = $7 AND namespace = $8 AND name = $9
		RETURNING uid, resource_version`,
		string(project.Status.Phase), spec, status, labels, annotations,
		project.ObjectMeta.UpdatedAt, kindProject, project.ObjectMeta.Namespace, project.Name,
	).Scan(&uid, &version)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: project %q", store.ErrNotFound, project.Name)
		}
		return fmt.Errorf("postgres: update project %q: %w", project.Name, err)
	}
	next := *project
	next.ObjectMeta.UID = uid
	if err := replaceProjectHosts(ctx, tx, &next); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("postgres: commit update project %q: %w", project.Name, err)
	}
	project.ObjectMeta.ResourceVersion = version
	return nil
}

// DeleteProject implements store.ProjectStore.
func (s *Store) DeleteProject(ctx context.Context, name string) error {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM resources WHERE kind = $1 AND namespace = $2 AND name = $3`, kindProject, defaultNamespace, name)
	if err != nil {
		return fmt.Errorf("postgres: delete project %q: %w", name, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: project %q", store.ErrNotFound, name)
	}
	return nil
}

// FinalizeProject implements store.ProjectStore.
func (s *Store) FinalizeProject(ctx context.Context, name, uid string, blocker func(*v1.Project) string) error {
	return s.finalizeProject(ctx, name, uid, blocker, nil)
}

// finalizeProject is the finalization point: the one transaction in which a
// Project's record stops existing. The row is locked FOR UPDATE before blocker
// reads it, so every other write to it waits until this transaction ends and
// then finds the row gone — a status write that would have made blocker refuse
// cannot slip in between the check and the delete.
//
// attach runs inside the same transaction after the check and before the
// delete. Writes that must happen if and only if the record is finalized — the
// deletion timestamp that starts deleted-Project backup retention, for example
// — belong there, so they commit or roll back together with it. Production
// passes nil until such a write exists.
func (s *Store) finalizeProject(
	ctx context.Context,
	name, uid string,
	blocker func(*v1.Project) string,
	attach func(ctx context.Context, tx pgx.Tx) error,
) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("postgres: begin finalize project %q: %w", name, err)
	}
	// A no-op once Commit has succeeded.
	defer func() { _ = tx.Rollback(ctx) }()

	project, err := readProject(ctx, tx, name, "FOR UPDATE")
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("%w: project %q", store.ErrNotFound, name)
		}
		return err
	}
	if project.ObjectMeta.UID != uid {
		return fmt.Errorf("%w: project %q is no longer lifetime %s", store.ErrStaleAssignment, name, uid)
	}
	if reason := blocker(project); reason != "" {
		return &store.FinalizationBlockedError{Name: name, Reason: reason}
	}

	if attach != nil {
		if err := attach(ctx, tx); err != nil {
			return err
		}
	}

	// Pinned to the UID as well, though the lock already makes it redundant:
	// the statement says on its own which lifetime it removes.
	if _, err := tx.Exec(ctx,
		`DELETE FROM resources WHERE kind = $1 AND namespace = $2 AND name = $3 AND uid = $4`,
		kindProject, defaultNamespace, name, uid); err != nil {
		return fmt.Errorf("postgres: finalize project %q: %w", name, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("postgres: commit finalize project %q: %w", name, err)
	}
	return nil
}

// UpdateProjectStatus implements store.ProjectStore.
// Only the status column (and promoted phase) are written; spec is untouched.
func (s *Store) UpdateProjectStatus(ctx context.Context, name string, status v1.ProjectStatus) error {
	raw, err := json.Marshal(status)
	if err != nil {
		return fmt.Errorf("postgres: marshal project status: %w", err)
	}

	// 'IS DISTINCT FROM' makes a rewrite of identical status match no row, so
	// the publish below is reached only when something actually changed. The
	// agent re-reports the same status on every poll tick from every node;
	// without this each one produced an event that told subscribers nothing.
	//
	// Guarding on status alone is sufficient because phase is derived from it —
	// identical status JSON implies an identical phase column.
	tag, err := s.pool.Exec(ctx, `
		UPDATE resources
		SET phase = $1, status = $2, updated_at = $3, resource_version = resource_version + 1
		WHERE kind = $4 AND namespace = $5 AND name = $6
		  AND status IS DISTINCT FROM $2`,
		string(status.Phase), raw, time.Now().UTC(), kindProject, defaultNamespace, name,
	)
	if err != nil {
		return fmt.Errorf("postgres: update project status %q: %w", name, err)
	}
	if tag.RowsAffected() == 0 {
		return s.classifyProjectNoOp(ctx, name)
	}
	s.publish(event.TopicProjectUpdated, name)
	return nil
}

// conditionsExcludingType is a SQL expression yielding a Project's
// status.conditions array with any entry of type $4 removed. It is the shared
// half of both the merge and clear paths below.
const conditionsExcludingType = `COALESCE(
		(SELECT jsonb_agg(c)
		 FROM jsonb_array_elements(COALESCE(status->'conditions', '[]'::jsonb)) c
		 WHERE c->>'type' <> $4),
		'[]'::jsonb)`

// PatchProjectCondition implements store.ProjectStore.
//
// It replaces exactly one named condition inside status.conditions, leaving
// phase and every other status field untouched. The merge happens inside a
// single UPDATE rather than as a read-modify-write in Go: the agent writes
// Maintenance while controllers concurrently write nodeRef and phase onto the
// same row, and reading the whole status object to rewrite it would silently
// discard whichever write landed in between.
//
// A patch that would not change the stored status is a no-op: no version
// bump, and no event. Otherwise a backup that re-asserted the same condition
// would wake every subscriber for nothing.
func (s *Store) PatchProjectCondition(ctx context.Context, name string, condition v1.Condition) error {
	raw, err := json.Marshal([]v1.Condition{condition})
	if err != nil {
		return fmt.Errorf("postgres: marshal condition: %w", err)
	}

	newStatus := fmt.Sprintf("jsonb_set(status, '{conditions}', %s || $5::jsonb)", conditionsExcludingType)
	query := fmt.Sprintf(`
		UPDATE resources
		SET status = %s, updated_at = $6, resource_version = resource_version + 1
		WHERE kind = $1 AND namespace = $2 AND name = $3
		  AND status IS DISTINCT FROM %s`, newStatus, newStatus)

	tag, err := s.pool.Exec(ctx, query,
		kindProject, defaultNamespace, name, string(condition.Type), raw, time.Now().UTC(),
	)
	if err != nil {
		return fmt.Errorf("postgres: patch project condition %q: %w", name, err)
	}
	if tag.RowsAffected() == 0 {
		return s.classifyProjectNoOp(ctx, name)
	}

	s.publish(event.TopicProjectUpdated, name)
	return nil
}

// ClearProjectCondition implements store.ProjectStore.
//
// It removes the named condition, again without touching phase or any other
// status field, and is a no-op when the condition is already absent.
func (s *Store) ClearProjectCondition(ctx context.Context, name string, conditionType v1.ConditionType) error {
	newStatus := fmt.Sprintf("jsonb_set(status, '{conditions}', %s)", conditionsExcludingType)
	query := fmt.Sprintf(`
		UPDATE resources
		SET status = %s, updated_at = $5, resource_version = resource_version + 1
		WHERE kind = $1 AND namespace = $2 AND name = $3
		  AND status IS DISTINCT FROM %s`, newStatus, newStatus)

	tag, err := s.pool.Exec(ctx, query,
		kindProject, defaultNamespace, name, string(conditionType), time.Now().UTC(),
	)
	if err != nil {
		return fmt.Errorf("postgres: clear project condition %q: %w", name, err)
	}
	if tag.RowsAffected() == 0 {
		return s.classifyProjectNoOp(ctx, name)
	}

	s.publish(event.TopicProjectUpdated, name)
	return nil
}

// assignmentFenceWHERE is the SQL predicate that pins a write to one exact
// assignment: the immutable UID column, and the nodeRef and generation carried
// inside the status JSONB. COALESCE keeps the comparison total — a Pending row
// with no nodeRef reads as ” and a row with no generation reads as 0, so an
// Agent presenting an empty or zero fence still matches only a row that is
// genuinely empty or zero, never NULL-swallowed into a false positive.
//
// The caller supplies the three bind parameters in order (uid, nodeRef,
// generation); %d placeholders are filled by fmt so each query can number them
// after its own leading parameters.
const assignmentFenceWHERE = ` AND uid = $%d` +
	` AND COALESCE(status->>'nodeRef', '') = $%d` +
	` AND COALESCE((status->>'assignmentGeneration')::bigint, 0) = $%d`

// fenceMatches reports whether p's current ownership equals the fence ref.
// It is the Go-side mirror of assignmentFenceWHERE, used only to explain a
// write that matched no row — never as the authority for allowing one, which
// is always the SQL predicate above.
func fenceMatches(ref store.AssignmentRef, p *v1.Project) bool {
	return p.ObjectMeta.UID == ref.UID &&
		p.Status.NodeRef == ref.NodeRef &&
		p.Status.AssignmentGeneration == ref.Generation
}

// ReportProjectStatusFenced implements store.ProjectStore.
//
// It is UpdateProjectStatusWithRetry with an assignment fence welded onto the
// compare-and-swap. The stale check is not a preflight SELECT: the snapshot it
// reads is the same one the CAS is versioned against, and the swap's own WHERE
// re-asserts the fence, so a reassignment that lands between the read and the
// write turns the swap into a miss that classifies as stale rather than a
// silently accepted overwrite.
func (s *Store) ReportProjectStatusFenced(
	ctx context.Context,
	name string,
	ref store.AssignmentRef,
	mutate func(*v1.ProjectStatus) error,
) error {
	return s.reportProjectStatusFenced(ctx, name, ref, func(_ v1.ObjectMeta, status *v1.ProjectStatus) error {
		return mutate(status)
	})
}

// reportProjectStatusFenced is ReportProjectStatusFenced for a mutation that
// also reads the metadata of the snapshot it changes. The swap is guarded by
// resource_version, which every spec update bumps, so the metadata cannot
// move between the read and the write.
func (s *Store) reportProjectStatusFenced(
	ctx context.Context,
	name string,
	ref store.AssignmentRef,
	mutate func(v1.ObjectMeta, *v1.ProjectStatus) error,
) error {
	var lastConflict error

	for attempt := 0; attempt < maxStatusUpdateAttempts; attempt++ {
		project, err := s.getProject(ctx, name)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("%w: project %q", store.ErrNotFound, name)
			}
			return err
		}

		// Early stale exit on the snapshot the CAS will guard against. Retrying
		// cannot make a stale fence current, so this returns immediately.
		if !fenceMatches(ref, project) {
			return fmt.Errorf("%w: project %q", store.ErrStaleAssignment, name)
		}

		current := project.Status
		next := copyProjectStatus(current)
		if err := mutate(project.ObjectMeta, &next); err != nil {
			return err
		}

		unchanged, err := statusEqual(current, next)
		if err != nil {
			return fmt.Errorf("postgres: compare project status %q: %w", name, err)
		}
		if unchanged {
			return nil
		}

		err = s.swapProjectStatusFenced(ctx, name, project.ObjectMeta.ResourceVersion, ref, next)
		switch {
		case err == nil:
			s.publish(event.TopicProjectUpdated, name)
			return nil
		case errors.Is(err, store.ErrVersionConflict):
			lastConflict = err
		default:
			return err
		}
	}

	return lastConflict
}

// swapProjectStatusFenced is one compare-and-swap attempt whose WHERE also
// carries the assignment fence. A miss is either a lost version race (retry),
// a vanished row, or a fence that no longer matches (stale, no retry);
// classifyFencedSwapMiss tells them apart.
func (s *Store) swapProjectStatusFenced(
	ctx context.Context,
	name string,
	expectedVersion int64,
	ref store.AssignmentRef,
	status v1.ProjectStatus,
) error {
	raw, err := json.Marshal(status)
	if err != nil {
		return fmt.Errorf("postgres: marshal project status: %w", err)
	}

	query := `
		UPDATE resources
		SET phase = $1, status = $2, updated_at = $3, resource_version = resource_version + 1
		WHERE kind = $4 AND namespace = $5 AND name = $6 AND resource_version = $7` +
		fmt.Sprintf(assignmentFenceWHERE, 8, 9, 10)

	tag, err := s.pool.Exec(ctx, query,
		string(status.Phase), raw, time.Now().UTC(),
		kindProject, defaultNamespace, name, expectedVersion,
		ref.UID, ref.NodeRef, ref.Generation,
	)
	if err != nil {
		return fmt.Errorf("postgres: fenced update project status %q at version %d: %w", name, expectedVersion, err)
	}
	if tag.RowsAffected() == 0 {
		return s.classifyFencedSwapMiss(ctx, name, ref)
	}
	return nil
}

// swapProjectStatusForUID is a compare-and-swap pinned to one Project
// lifetime: it matches only the row with this UID at this version. Use it
// wherever the status was read on behalf of a caller that named a specific
// lifetime, so a delete-and-recreate between read and write cannot redirect
// the write to a same-name successor.
func (s *Store) swapProjectStatusForUID(
	ctx context.Context,
	name string,
	expectedVersion int64,
	uid string,
	status v1.ProjectStatus,
) error {
	raw, err := json.Marshal(status)
	if err != nil {
		return fmt.Errorf("postgres: marshal project status: %w", err)
	}

	tag, err := s.pool.Exec(ctx, `
		UPDATE resources
		SET phase = $1, status = $2, updated_at = $3, resource_version = resource_version + 1
		WHERE kind = $4 AND namespace = $5 AND name = $6 AND resource_version = $7 AND uid = $8`,
		string(status.Phase), raw, time.Now().UTC(),
		kindProject, defaultNamespace, name, expectedVersion, uid,
	)
	if err != nil {
		return fmt.Errorf("postgres: update project status %q at version %d: %w", name, expectedVersion, err)
	}
	if tag.RowsAffected() == 0 {
		return s.classifyUIDSwapMiss(ctx, name, uid)
	}
	return nil
}

// classifyUIDSwapMiss explains a UID-pinned swap that matched no row: the
// same lifetime at a newer version is a retryable race; a different lifetime
// under the name means the caller's lifetime is gone, which no retry fixes.
func (s *Store) classifyUIDSwapMiss(ctx context.Context, name, uid string) error {
	project, err := s.getProject(ctx, name)
	switch {
	case err == nil && project.ObjectMeta.UID == uid:
		return fmt.Errorf("%w: project %q", store.ErrVersionConflict, name)
	case err == nil:
		return fmt.Errorf("%w: project %q", store.ErrStaleAssignment, name)
	case errors.Is(err, store.ErrNotFound):
		return fmt.Errorf("%w: project %q", store.ErrNotFound, name)
	default:
		return fmt.Errorf("postgres: classify project status update %q: %w", name, err)
	}
}

// classifyFencedSwapMiss explains a fenced compare-and-swap that matched no
// row. A matching fence means only the version moved (a real race, retryable);
// a mismatching fence means ownership changed under the Agent (stale, not
// retryable); a missing row means the Project was deleted.
func (s *Store) classifyFencedSwapMiss(ctx context.Context, name string, ref store.AssignmentRef) error {
	project, err := s.getProject(ctx, name)
	switch {
	case err == nil && fenceMatches(ref, project):
		return fmt.Errorf("%w: project %q", store.ErrVersionConflict, name)
	case err == nil:
		return fmt.Errorf("%w: project %q", store.ErrStaleAssignment, name)
	case errors.Is(err, store.ErrNotFound):
		return fmt.Errorf("%w: project %q", store.ErrNotFound, name)
	default:
		return fmt.Errorf("postgres: classify fenced project status update %q: %w", name, err)
	}
}

// PatchProjectConditionFenced implements store.ProjectStore. It is
// PatchProjectCondition with the assignment fence added to the single merge
// UPDATE, so the check and the write are one statement.
func (s *Store) PatchProjectConditionFenced(
	ctx context.Context,
	name string,
	ref store.AssignmentRef,
	condition v1.Condition,
) error {
	raw, err := json.Marshal([]v1.Condition{condition})
	if err != nil {
		return fmt.Errorf("postgres: marshal condition: %w", err)
	}

	newStatus := fmt.Sprintf("jsonb_set(status, '{conditions}', %s || $5::jsonb)", conditionsExcludingType)
	query := fmt.Sprintf(`
		UPDATE resources
		SET status = %s, updated_at = $6, resource_version = resource_version + 1
		WHERE kind = $1 AND namespace = $2 AND name = $3%s
		  AND status IS DISTINCT FROM %s`,
		newStatus, fmt.Sprintf(assignmentFenceWHERE, 7, 8, 9), newStatus)

	tag, err := s.pool.Exec(ctx, query,
		kindProject, defaultNamespace, name, string(condition.Type), raw, time.Now().UTC(),
		ref.UID, ref.NodeRef, ref.Generation,
	)
	if err != nil {
		return fmt.Errorf("postgres: fenced patch project condition %q: %w", name, err)
	}
	if tag.RowsAffected() == 0 {
		return s.classifyFencedConditionMiss(ctx, name, ref)
	}

	s.publish(event.TopicProjectUpdated, name)
	return nil
}

// ClearProjectConditionFenced implements store.ProjectStore. It is
// ClearProjectCondition with the same atomic fence as PatchProjectConditionFenced.
func (s *Store) ClearProjectConditionFenced(
	ctx context.Context,
	name string,
	ref store.AssignmentRef,
	conditionType v1.ConditionType,
) error {
	newStatus := fmt.Sprintf("jsonb_set(status, '{conditions}', %s)", conditionsExcludingType)
	query := fmt.Sprintf(`
		UPDATE resources
		SET status = %s, updated_at = $5, resource_version = resource_version + 1
		WHERE kind = $1 AND namespace = $2 AND name = $3%s
		  AND status IS DISTINCT FROM %s`,
		newStatus, fmt.Sprintf(assignmentFenceWHERE, 6, 7, 8), newStatus)

	tag, err := s.pool.Exec(ctx, query,
		kindProject, defaultNamespace, name, string(conditionType), time.Now().UTC(),
		ref.UID, ref.NodeRef, ref.Generation,
	)
	if err != nil {
		return fmt.Errorf("postgres: fenced clear project condition %q: %w", name, err)
	}
	if tag.RowsAffected() == 0 {
		return s.classifyFencedConditionMiss(ctx, name, ref)
	}

	s.publish(event.TopicProjectUpdated, name)
	return nil
}

// workloadStoppedPhases are the phases in which the assigned Agent may record
// that every Project container is stopped. Pending carries no nodeRef, so no
// fence can match it; Terminated means the containers were already reported
// removed, so stop evidence would say nothing new. Scheduled is included
// because a Project told to stop before its containers ever started is,
// truthfully, fully stopped.
var workloadStoppedPhases = map[v1.ProjectPhase]bool{
	v1.ProjectPhaseScheduled:   true,
	v1.ProjectPhaseRunning:     true,
	v1.ProjectPhaseFailed:      true,
	v1.ProjectPhaseTerminating: true,
}

// assignmentIdentity converts an Agent's fence into the identity evidence is
// recorded against. Evidence is always about the assignment that presented it.
func assignmentIdentity(ref store.AssignmentRef) v1.AssignmentIdentity {
	return v1.AssignmentIdentity{ProjectUID: ref.UID, NodeName: ref.NodeRef, AssignmentGeneration: ref.Generation}
}

// RecordWorkloadStopped implements store.ProjectStore.
//
// It rides on ReportProjectStatusFenced, so the fence is enforced by the swap's
// own WHERE and the phase check runs against the snapshot that swap is
// versioned on — the check and the write cannot be separated by a
// reassignment.
func (s *Store) RecordWorkloadStopped(ctx context.Context, name string, ref store.AssignmentRef, observedAt time.Time) error {
	evidence := assignmentIdentity(ref)
	return s.ReportProjectStatusFenced(ctx, name, ref, func(status *v1.ProjectStatus) error {
		if !workloadStoppedPhases[status.Phase] {
			return fmt.Errorf("%w: project %q is %s; workload-stopped evidence is accepted only while Scheduled, Running, Failed or Terminating",
				store.ErrConflictState, name, status.Phase)
		}
		// First evidence for an assignment wins. A retry or a restarted Agent
		// reporting the same stop again changes nothing, not even ObservedAt,
		// so the reassertion is a no-op with no version or event.
		if status.Recovery.WorkloadStoppedFor(evidence) {
			return nil
		}
		status.EnsureRecovery().WorkloadStopped = &v1.WorkloadStoppedEvidence{Assignment: evidence, ObservedAt: observedAt.UTC()}
		return nil
	})
}

// committedBackupPhases are the phases in which the assigned Agent may commit a
// backup. Terminating is left out: a Project on its way out needs no restore
// source.
var committedBackupPhases = map[v1.ProjectPhase]bool{
	v1.ProjectPhaseScheduled: true,
	v1.ProjectPhaseRunning:   true,
	v1.ProjectPhaseFailed:    true,
}

// RecordCommittedBackup implements store.ProjectStore. It rides on
// ReportProjectStatusFenced for the same reason RecordWorkloadStopped does.
func (s *Store) RecordCommittedBackup(ctx context.Context, name string, ref store.AssignmentRef, backupID string, committedAt time.Time) error {
	return s.ReportProjectStatusFenced(ctx, name, ref, func(status *v1.ProjectStatus) error {
		if !committedBackupPhases[status.Phase] {
			return fmt.Errorf("%w: project %q is %s; a backup is committed only while Scheduled, Running or Failed",
				store.ErrConflictState, name, status.Phase)
		}
		if status.Recovery.CommittedBackupID() == backupID {
			return nil
		}
		status.EnsureRecovery().CommittedBackup = &v1.CommittedBackup{
			BackupID:    backupID,
			Assignment:  assignmentIdentity(ref),
			CommittedAt: committedAt.UTC(),
		}
		return nil
	})
}

// stanzaPhases are the phases in which the assigned Agent creates stanzas:
// while placing the Project and while it runs.
var stanzaPhases = map[v1.ProjectPhase]bool{
	v1.ProjectPhaseScheduled: true,
	v1.ProjectPhaseRunning:   true,
}

// RecordStanza implements store.ProjectStore.
func (s *Store) RecordStanza(ctx context.Context, name string, ref store.AssignmentRef, volume string, observedAt time.Time) error {
	stanza := v1.StanzaName(ref.UID, volume)
	return s.ReportProjectStatusFenced(ctx, name, ref, func(status *v1.ProjectStatus) error {
		if !stanzaPhases[status.Phase] {
			return fmt.Errorf("%w: project %q is %s; stanzas are recorded only while Scheduled or Running",
				store.ErrConflictState, name, status.Phase)
		}
		if status.Backup.HasStanza(stanza) {
			return nil
		}
		if status.Backup == nil {
			status.Backup = &v1.ProjectBackupStatus{}
		}
		status.Backup.Stanzas = append(status.Backup.Stanzas,
			v1.StanzaRecord{Name: stanza, Volume: volume, RecordedAt: observedAt.UTC()})
		return nil
	})
}

// RecordBackupCompletion implements store.ProjectStore.
//
// It is pinned to the lifetime by UID only, so a retry can find its backupID
// after a reassignment; the rest of the fence is checked here on the snapshot
// the UID- and version-pinned swap is based on.
func (s *Store) RecordBackupCompletion(ctx context.Context, name string, ref store.AssignmentRef, completion v1.BackupCompletion) error {
	return s.updateProjectStatusForUID(ctx, name, ref.UID, func(status *v1.ProjectStatus) error {
		if status.Backup.Completion(completion.BackupID) != nil {
			return nil
		}
		if status.NodeRef != ref.NodeRef || status.AssignmentGeneration != ref.Generation {
			return fmt.Errorf("%w: project %q is not assigned to %s at generation %d",
				store.ErrStaleAssignment, name, ref.NodeRef, ref.Generation)
		}
		if status.Phase != v1.ProjectPhaseRunning {
			return fmt.Errorf("%w: project %q is %s; backups are accepted only while Running",
				store.ErrConflictState, name, status.Phase)
		}
		if status.Backup == nil {
			status.Backup = &v1.ProjectBackupStatus{}
		}
		completion.NodeRef, completion.AssignmentGeneration = ref.NodeRef, ref.Generation
		status.Backup.Completions = append(status.Backup.Completions, completion)
		if over := len(status.Backup.Completions) - v1.MaxBackupCompletions; over > 0 {
			status.Backup.Completions = slices.Delete(status.Backup.Completions, 0, over)
		}
		status.Conditions = v1.UpsertCondition(status.Conditions, v1.Condition{
			Type:               v1.ConditionTypeBackupActive,
			Status:             v1.ConditionTrue,
			LastTransitionTime: completion.AcceptedAt,
			Reason:             v1.ReasonBackupAccepted,
			Message:            "A backup of this Project has been accepted",
		}, !backupActive(status.Conditions))
		return nil
	}, nil)
}

func backupActive(conds []v1.Condition) bool {
	for _, c := range conds {
		if c.Type == v1.ConditionTypeBackupActive {
			return c.Status == v1.ConditionTrue
		}
	}
	return false
}

// RecordResourcesRemoved implements store.ProjectStore.
//
// The owner is any cleanup obligation in the list, which no single-row fence
// can express, so ownership is checked in Go on the snapshot the swap is based
// on. The swap is pinned to the UID and version that snapshot came from: if
// the obligations or the Project change in between, the swap misses, the loop
// re-reads, and the ownership check runs again on the new state. A same-name
// successor never inherits its predecessor's obligations: the UID check fails
// before the list is looked at.
func (s *Store) RecordResourcesRemoved(ctx context.Context, name string, owner store.AssignmentRef, observedAt time.Time) error {
	return s.recordResourcesRemoved(ctx, name, owner, observedAt, nil)
}

// recordResourcesRemoved is RecordResourcesRemoved with a hook that runs
// between the snapshot read and the swap. Production passes nil; tests use it
// to land a delete-and-recreate inside that window.
func (s *Store) recordResourcesRemoved(
	ctx context.Context,
	name string,
	owner store.AssignmentRef,
	observedAt time.Time,
	beforeSwap func(),
) error {
	evidence := assignmentIdentity(owner)
	return s.updateProjectStatusForUID(ctx, name, owner.UID, func(status *v1.ProjectStatus) error {
		obligation := status.Recovery.FindObligation(evidence)
		if obligation == nil {
			return fmt.Errorf("%w: project %q", store.ErrStaleAssignment, name)
		}
		// First evidence for an obligation wins: a retry or a restarted Agent
		// reporting again changes nothing, not even ObservedAt.
		if obligation.Resolved() {
			return nil
		}
		obligation.ResourcesRemoved = &v1.ResourcesRemovedEvidence{ObservedAt: observedAt.UTC()}
		return nil
	}, beforeSwap)
}

// RecordManagedDataQuarantined implements store.ProjectStore. Ownership is
// checked the way RecordResourcesRemoved checks it.
func (s *Store) RecordManagedDataQuarantined(ctx context.Context, name string, owner store.AssignmentRef, observedAt time.Time) error {
	evidence := assignmentIdentity(owner)
	return s.updateProjectStatusForUID(ctx, name, owner.UID, func(status *v1.ProjectStatus) error {
		obligation := status.Recovery.FindObligation(evidence)
		if obligation == nil {
			return fmt.Errorf("%w: project %q", store.ErrStaleAssignment, name)
		}
		// First evidence for an obligation wins, as with ResourcesRemoved.
		if obligation.ManagedDataQuarantined != nil {
			return nil
		}
		obligation.ManagedDataQuarantined = &v1.ManagedDataQuarantinedEvidence{ObservedAt: observedAt.UTC()}
		return nil
	}, nil)
}

// UpdateProjectStatusForUID implements store.ProjectStore.
func (s *Store) UpdateProjectStatusForUID(
	ctx context.Context,
	name, uid string,
	mutate func(*v1.ProjectStatus) error,
) error {
	return s.updateProjectStatusForUID(ctx, name, uid, mutate, nil)
}

// updateProjectStatusForUID is the read-mutate-swap loop of
// UpdateProjectStatusWithRetry pinned to one Project lifetime.
//
// The swap carries the UID as well as the version. Version alone is not
// enough: a same-name Project created after the read starts its own version
// count and can reach the same number, and a version-only swap would then
// write the old lifetime's status — nodeRef, generation and all — over the new
// one. A read that already finds another lifetime under the name fails before
// mutate runs, so mutate only ever sees status of the lifetime it was asked
// about.
//
// beforeSwap runs between the read and the swap; production passes nil.
func (s *Store) updateProjectStatusForUID(
	ctx context.Context,
	name, uid string,
	mutate func(*v1.ProjectStatus) error,
	beforeSwap func(),
) error {
	var lastConflict error

	for attempt := 0; attempt < maxStatusUpdateAttempts; attempt++ {
		project, err := s.getProject(ctx, name)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("%w: project %q", store.ErrNotFound, name)
			}
			return err
		}
		if project.ObjectMeta.UID != uid {
			return fmt.Errorf("%w: project %q is no longer lifetime %s", store.ErrStaleAssignment, name, uid)
		}

		next := copyProjectStatus(project.Status)
		if err := mutate(&next); err != nil {
			return err
		}
		unchanged, err := statusEqual(project.Status, next)
		if err != nil {
			return fmt.Errorf("postgres: compare project status %q: %w", name, err)
		}
		if unchanged {
			return nil
		}

		if beforeSwap != nil {
			beforeSwap()
		}
		err = s.swapProjectStatusForUID(ctx, name, project.ObjectMeta.ResourceVersion, uid, next)
		switch {
		case err == nil:
			s.publish(event.TopicProjectUpdated, name)
			return nil
		case errors.Is(err, store.ErrVersionConflict):
			lastConflict = err
		default:
			return err
		}
	}

	return lastConflict
}

// classifyFencedConditionMiss explains a fenced condition write that matched no
// row. Unlike the CAS path there is no version to race: a matching fence means
// the write changed nothing (a genuine no-op, nil), a mismatching fence means
// the Agent lost ownership (stale), and a missing row means deletion.
func (s *Store) classifyFencedConditionMiss(ctx context.Context, name string, ref store.AssignmentRef) error {
	project, err := s.getProject(ctx, name)
	switch {
	case err == nil && fenceMatches(ref, project):
		return nil
	case err == nil:
		return fmt.Errorf("%w: project %q", store.ErrStaleAssignment, name)
	case errors.Is(err, store.ErrNotFound):
		return fmt.Errorf("%w: project %q", store.ErrNotFound, name)
	default:
		return fmt.Errorf("postgres: classify fenced project condition %q: %w", name, err)
	}
}

// classifyProjectNoOp resolves the two reasons a guarded update can affect no
// rows: the Project does not exist, or the write changed nothing. Only the
// former is an error.
//
// Only ErrNotFound may be concluded from a failed lookup. A cancelled context,
// a dropped connection or an unmarshal failure says nothing about whether the
// row is there, and reporting one as "not found" turns a server fault into an
// HTTP 404 claiming the resource is gone — which a controller may believe,
// dropping the Project from its queue and never reconciling it again.
func (s *Store) classifyProjectNoOp(ctx context.Context, name string) error {
	_, err := s.getProject(ctx, name)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, store.ErrNotFound):
		return fmt.Errorf("%w: project %q", store.ErrNotFound, name)
	default:
		return fmt.Errorf("postgres: classify project update %q: %w", name, err)
	}
}

// maxStatusUpdateAttempts bounds UpdateProjectStatusWithRetry: the first
// attempt plus at most two retries. The contended window is a single database
// round trip, so a conflict surviving three reads is contention that the
// caller's own rhythm — the next reconcile, poll or client retry — should
// absorb, not something a tighter loop here would resolve.
const maxStatusUpdateAttempts = 3

// copyProjectStatus returns a status sharing nothing mutable with src.
//
// Every slice, map or pointer reachable from ProjectStatus must be copied here.
// A field that is shared instead lets mutate edit the original alongside the
// candidate; statusEqual then reports "unchanged" for every in-place edit, and
// each such update becomes a silent no-op that writes nothing and returns nil.
//
// slices.Clone is enough for Conditions only because every field of
// v1.Condition is a value type. Recovery holds pointers, so it is deep-copied.
func copyProjectStatus(src v1.ProjectStatus) v1.ProjectStatus {
	dst := src
	dst.Conditions = slices.Clone(src.Conditions)
	dst.Recovery = src.Recovery.DeepCopy()
	dst.FailedNodes = slices.Clone(src.FailedNodes)
	dst.Backup = src.Backup.DeepCopy()
	return dst
}

// statusEqual reports whether two statuses would persist identically.
//
// The comparison is on the marshalled form on purpose: those are the exact
// bytes the UPDATE would store, so "the database would not change" and "this is
// a no-op" become the same question rather than two that can disagree.
//
// reflect.DeepEqual cannot be used here. Condition carries two time.Time
// fields, and DeepEqual compares their internal representation rather than the
// instant they denote — a value that round-tripped through JSON and one built
// in-process can mean the same moment and still compare unequal, which would
// switch the guard off precisely where it earns its keep.
func statusEqual(a, b v1.ProjectStatus) (bool, error) {
	rawA, err := json.Marshal(a)
	if err != nil {
		return false, fmt.Errorf("marshal current project status: %w", err)
	}
	rawB, err := json.Marshal(b)
	if err != nil {
		return false, fmt.Errorf("marshal next project status: %w", err)
	}
	return bytes.Equal(rawA, rawB), nil
}

// projectStatusCAS is the storage surface the retry loop needs, and nothing
// more. It exists so the retry policy can be exercised against a fake with no
// database behind it — a loop that can only be tested through Postgres tends to
// be tested for the happy path and asserted-by-hope everywhere else.
//
// This is not a public abstraction: *Store is its only production implementer.
type projectStatusCAS interface {
	loadProjectStatus(ctx context.Context, name string) (v1.ProjectStatus, int64, error)
	swapProjectStatus(ctx context.Context, name string, expectedVersion int64, next v1.ProjectStatus) error
}

// loadProjectStatus implements projectStatusCAS.
func (s *Store) loadProjectStatus(ctx context.Context, name string) (v1.ProjectStatus, int64, error) {
	project, err := s.getProject(ctx, name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return v1.ProjectStatus{}, 0, fmt.Errorf("%w: project %q", store.ErrNotFound, name)
		}
		return v1.ProjectStatus{}, 0, err
	}
	return project.Status, project.ObjectMeta.ResourceVersion, nil
}

// swapProjectStatus implements projectStatusCAS: one compare-and-swap attempt.
func (s *Store) swapProjectStatus(
	ctx context.Context,
	name string,
	expectedVersion int64,
	status v1.ProjectStatus,
) error {
	raw, err := json.Marshal(status)
	if err != nil {
		return fmt.Errorf("postgres: marshal project status: %w", err)
	}

	tag, err := s.pool.Exec(ctx, `
		UPDATE resources
		SET phase = $1, status = $2, updated_at = $3, resource_version = resource_version + 1
		WHERE kind = $4 AND namespace = $5 AND name = $6 AND resource_version = $7`,
		string(status.Phase), raw, time.Now().UTC(),
		kindProject, defaultNamespace, name, expectedVersion,
	)
	if err != nil {
		return fmt.Errorf("postgres: update project status %q at version %d: %w", name, expectedVersion, err)
	}
	if tag.RowsAffected() == 0 {
		return s.classifyStatusUpdateMiss(ctx, name)
	}
	return nil
}

// classifyStatusUpdateMiss explains a compare-and-swap that matched no row.
// The row still being there means the version moved under us; the row being
// gone means it was deleted. Anything else is reported as itself — see
// classifyProjectNoOp for why that distinction is not cosmetic.
func (s *Store) classifyStatusUpdateMiss(ctx context.Context, name string) error {
	_, err := s.getProject(ctx, name)
	switch {
	case err == nil:
		return fmt.Errorf("%w: project %q", store.ErrVersionConflict, name)
	case errors.Is(err, store.ErrNotFound):
		return fmt.Errorf("%w: project %q", store.ErrNotFound, name)
	default:
		return fmt.Errorf("postgres: classify project status update %q: %w", name, err)
	}
}

// UpdateProjectStatusWithRetry implements store.ProjectStore.
//
// The event is published here rather than inside the loop so the decision "did
// anything actually change" is made in one place and can be asserted without a
// bus: retryProjectStatusUpdate reports it, this method acts on it.
func (s *Store) UpdateProjectStatusWithRetry(
	ctx context.Context,
	name string,
	mutate func(*v1.ProjectStatus) error,
) error {
	committed, err := retryProjectStatusUpdate(ctx, s, name, mutate)
	if err != nil {
		return err
	}
	if committed {
		s.publish(event.TopicProjectUpdated, name)
	}
	return nil
}

// retryProjectStatusUpdate is the retry policy. It reports whether a write was
// committed, so a no-op is distinguishable from a change without inspecting the
// database or the event bus.
//
// Only ErrVersionConflict is retried. Everything else — a missing row, a
// cancelled context, a mutate that refused, a database fault — returns at once
// with its cause intact, for whatever rhythm the caller already has to absorb.
func retryProjectStatusUpdate(
	ctx context.Context,
	cas projectStatusCAS,
	name string,
	mutate func(*v1.ProjectStatus) error,
) (bool, error) {
	var lastConflict error

	for attempt := 0; attempt < maxStatusUpdateAttempts; attempt++ {
		current, version, err := cas.loadProjectStatus(ctx, name)
		if err != nil {
			return false, err
		}

		// current stays untouched as the "before" side of the comparison;
		// mutate only ever sees the copy.
		next := copyProjectStatus(current)
		if err := mutate(&next); err != nil {
			return false, err
		}

		unchanged, err := statusEqual(current, next)
		if err != nil {
			return false, fmt.Errorf("postgres: compare project status %q: %w", name, err)
		}
		if unchanged {
			return false, nil
		}

		err = cas.swapProjectStatus(ctx, name, version, next)
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, store.ErrVersionConflict):
			lastConflict = err
		default:
			return false, err
		}
	}

	return false, lastConflict
}

// UpdateProjectSpec implements store.ProjectStore.
//
// It writes spec, labels and annotations, and bumps metadata.specRevision
// when the spec's content changed. The checks and the write run in one
// transaction holding the row, so a concurrent update, assignment or status
// write cannot slip between them: the phase, the backup items and, for an
// assigned Project, the fields ADR-0026 freezes are checked against the row
// that is written.
func (s *Store) UpdateProjectSpec(ctx context.Context, project *v1.Project) error {
	stored, err := s.changeSpec(ctx, project.Name, func(current *v1.Project) (*v1.Project, error) {
		if !v1.SameBackupItems(current.Spec, project.Spec) {
			return nil, fmt.Errorf("%w: project %q: spec.backup.items cannot change after the Project is created",
				store.ErrConflictState, project.Name)
		}
		if current.Status.NodeRef != "" {
			if refusal := v1.CheckAssignedSpecChange(current.Spec, project.Spec); refusal != nil {
				return nil, fmt.Errorf("%w: project %q: %s", store.ErrConflictState, project.Name, refusal)
			}
		}
		next := *current
		next.Spec = project.Spec
		next.Labels = project.Labels
		next.Annotations = project.Annotations
		// A manifest does not carry the last rollout restart; dropping it would
		// recreate every container again on the next apply.
		if next.Spec.RestartedAt == nil {
			next.Spec.RestartedAt = current.Spec.RestartedAt
		}
		return &next, nil
	})
	if err != nil {
		return err
	}
	project.ObjectMeta.Namespace = stored.ObjectMeta.Namespace
	project.ObjectMeta.ResourceVersion = stored.ObjectMeta.ResourceVersion
	project.ObjectMeta.SpecRevision = stored.ObjectMeta.SpecRevision
	project.Spec.RestartedAt = stored.Spec.RestartedAt
	return nil
}

// RestartProject implements store.ProjectStore.
func (s *Store) RestartProject(ctx context.Context, name string, at time.Time) (*v1.Project, error) {
	return s.changeSpec(ctx, name, func(current *v1.Project) (*v1.Project, error) {
		next := *current
		at := at.UTC()
		next.Spec.RestartedAt = &at
		return &next, nil
	})
}

// changeSpec writes the spec, labels and annotations change returns for the
// Project, and bumps metadata.specRevision when the spec's content changed.
// The read, change's checks and the write run in one transaction holding the
// row, so a concurrent update, assignment or status write cannot slip between
// them. It returns the Project as stored.
func (s *Store) changeSpec(ctx context.Context, name string, change func(current *v1.Project) (*v1.Project, error)) (*v1.Project, error) {
	now := time.Now().UTC()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("postgres: begin update project spec %q: %w", name, err)
	}
	// A no-op once Commit has succeeded.
	defer func() { _ = tx.Rollback(ctx) }()

	current, err := readProject(ctx, tx, name, "FOR UPDATE")
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("%w: project %q", store.ErrNotFound, name)
		}
		return nil, err
	}
	if !slices.Contains(specUpdatablePhases, current.Status.Phase) {
		return nil, fmt.Errorf("%w: project %q is %s; its spec can no longer change", store.ErrConflictState, name, current.Status.Phase)
	}
	next, err := change(current)
	if err != nil {
		return nil, err
	}

	if err := v1.CheckProjectGroupIdentity(current, next); err != nil {
		return nil, err
	}
	spec, err := json.Marshal(next.Spec)
	if err != nil {
		return nil, fmt.Errorf("postgres: marshal project spec: %w", err)
	}
	labels, err := json.Marshal(next.Labels)
	if err != nil {
		return nil, fmt.Errorf("postgres: marshal project labels: %w", err)
	}
	annotations, err := json.Marshal(next.Annotations)
	if err != nil {
		return nil, fmt.Errorf("postgres: marshal project annotations: %w", err)
	}
	// Compared as this code encodes both, so a field an older server stored
	// differently, or a key order, is not a change.
	oldSpec, err := json.Marshal(current.Spec)
	if err != nil {
		return nil, fmt.Errorf("postgres: marshal stored project spec: %w", err)
	}
	specChanged := !bytes.Equal(oldSpec, spec)

	// Applying a Project again starts its retry budget over: whoever applies it
	// has seen it fail and may have fixed what was wrong, so the nodes it failed
	// on are no longer ruled out and the moves it spent are given back. The
	// exhausted marker goes with them, or a Project that can be retried would
	// still read as one that cannot.
	status := copyProjectStatus(current.Status)
	status.FailedNodes = nil
	status.Conditions = v1.RemoveConditions(status.Conditions, v1.ConditionTypeRescheduleExhausted)

	revision := current.ObjectMeta.SpecRevision
	if specChanged {
		revision++
		// Said in the same write that changes the spec, so no reader sees the
		// new revision next to a SpecApplied that still vouches for the old.
		status.Conditions = v1.UpsertCondition(status.Conditions, v1.Condition{
			Type:               v1.ConditionTypeSpecApplied,
			Status:             v1.ConditionFalse,
			Reason:             v1.ReasonSpecUpdatePending,
			Message:            fmt.Sprintf("spec revision %d is not running yet", revision),
			LastTransitionTime: now,
		}, true)
	}
	rawStatus, err := json.Marshal(status)
	if err != nil {
		return nil, fmt.Errorf("postgres: marshal project status: %w", err)
	}

	stored := *next
	stored.Status = status
	stored.ObjectMeta.SpecRevision = revision
	stored.ObjectMeta.UpdatedAt = now
	err = tx.QueryRow(ctx, `
		UPDATE resources
		SET spec = $1, labels = $2, annotations = $3, status = $4, spec_revision = $5,
		    updated_at = $6, resource_version = resource_version + 1
		WHERE kind = $7 AND namespace = $8 AND name = $9
		RETURNING resource_version`,
		spec, labels, annotations, rawStatus, revision, now,
		kindProject, current.ObjectMeta.Namespace, name,
	).Scan(&stored.ObjectMeta.ResourceVersion)
	if err != nil {
		return nil, fmt.Errorf("postgres: update project spec %q: %w", name, err)
	}
	if err := replaceProjectHosts(ctx, tx, &stored); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("postgres: commit update project spec %q: %w", name, err)
	}
	s.publish(event.TopicProjectUpdated, name)
	return &stored, nil
}

// RecordSpecApplied implements store.ProjectStore.
func (s *Store) RecordSpecApplied(ctx context.Context, name string, ref store.AssignmentRef, report store.SpecAppliedReport) error {
	return s.reportProjectStatusFenced(ctx, name, ref, func(meta v1.ObjectMeta, status *v1.ProjectStatus) error {
		switch status.Phase {
		case v1.ProjectPhaseScheduled, v1.ProjectPhaseRunning, v1.ProjectPhaseFailed:
		default:
			return fmt.Errorf("%w: project %q is %s; only an assigned, live Project reports its spec",
				store.ErrConflictState, name, status.Phase)
		}
		if report.Revision > meta.SpecRevision {
			return fmt.Errorf("%w: project %q: spec revision %d is newer than the Project's %d",
				store.ErrConflictState, name, report.Revision, meta.SpecRevision)
		}
		if report.Applied && report.Revision > status.ObservedSpecRevision {
			status.ObservedSpecRevision = report.Revision
		}
		// A report about a revision that has since been superseded says nothing
		// about the latest one, so the condition stays as the newer update set it.
		if report.Revision != meta.SpecRevision {
			return nil
		}
		cond := v1.Condition{
			Type:               v1.ConditionTypeSpecApplied,
			Status:             v1.ConditionFalse,
			Reason:             report.Reason,
			Message:            report.Message,
			LastTransitionTime: report.At,
		}
		if report.Applied {
			cond.Status = v1.ConditionTrue
			cond.Reason = v1.ReasonSpecApplied
			cond.Message = fmt.Sprintf("spec revision %d runs on every service", report.Revision)
		}
		transitioned := true
		for _, c := range status.Conditions {
			if c.Type == v1.ConditionTypeSpecApplied {
				transitioned = c.Status != cond.Status
			}
		}
		status.Conditions = v1.UpsertCondition(status.Conditions, cond, transitioned)
		return nil
	})
}

// specUpdatablePhases are the phases in which UpdateProjectSpec accepts a
// spec. A Scheduled or Running Project's Agent recreates the containers the
// update outdated (ADR-0026); Terminating and Terminated are on their way out.
var specUpdatablePhases = []v1.ProjectPhase{
	v1.ProjectPhasePending, v1.ProjectPhaseScheduled, v1.ProjectPhaseRunning, v1.ProjectPhaseFailed,
}

// ============================================================
// SecretStore
// ============================================================

// Secrets share the resources table with everything else (kind='Secret').
// They have no lifecycle phase, so the promoted phase column is always the
// empty string, and no events are published — nothing subscribes to Secret
// changes. Namespace/resource_version handling mirrors ProjectStore.

// CreateSecret implements store.SecretStore.
func (s *Store) CreateSecret(ctx context.Context, secret *v1.Secret) error {
	now := time.Now().UTC()
	secret.ObjectMeta.CreatedAt = now
	secret.ObjectMeta.UpdatedAt = now
	// UID is server-owned and assigned once at creation; ignore any inbound value.
	secret.ObjectMeta.UID = newUID()
	if secret.ObjectMeta.Namespace == "" {
		secret.ObjectMeta.Namespace = defaultNamespace
	}

	spec, err := json.Marshal(secret.Spec)
	if err != nil {
		return fmt.Errorf("postgres: marshal secret spec: %w", err)
	}
	status, err := json.Marshal(secret.Status)
	if err != nil {
		return fmt.Errorf("postgres: marshal secret status: %w", err)
	}
	labels, err := json.Marshal(secret.Labels)
	if err != nil {
		return fmt.Errorf("postgres: marshal secret labels: %w", err)
	}
	annotations, err := json.Marshal(secret.Annotations)
	if err != nil {
		return fmt.Errorf("postgres: marshal secret annotations: %w", err)
	}

	_, err = s.pool.Exec(ctx, `
		INSERT INTO resources (kind, name, namespace, uid, phase, spec, status, labels, annotations, created_at, updated_at, resource_version)
		VALUES ($1, $2, $3, $4, '', $5, $6, $7, $8, $9, $10, 1)`,
		kindSecret, secret.Name, secret.ObjectMeta.Namespace, secret.ObjectMeta.UID,
		spec, status, labels, annotations,
		now, now,
	)
	if err != nil {
		if isUniqueViolation(err) {
			return store.ErrAlreadyExists
		}
		return fmt.Errorf("postgres: create secret %q: %w", secret.Name, err)
	}
	secret.ObjectMeta.ResourceVersion = 1
	return nil
}

// GetSecret implements store.SecretStore.
func (s *Store) GetSecret(ctx context.Context, name string) (*v1.Secret, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT namespace, uid, resource_version, spec, status, labels, annotations, created_at, updated_at
		FROM resources
		WHERE kind = $1 AND namespace = $2 AND name = $3`,
		kindSecret, defaultNamespace, name,
	)

	var (
		namespace, uid                                string
		resourceVersion                               int64
		rawSpec, rawStatus, rawLabels, rawAnnotations []byte
		createdAt, updatedAt                          time.Time
	)
	if err := row.Scan(&namespace, &uid, &resourceVersion, &rawSpec, &rawStatus, &rawLabels, &rawAnnotations, &createdAt, &updatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, store.ErrNotFound
		}
		return nil, fmt.Errorf("postgres: get secret %q: %w", name, err)
	}

	secret := &v1.Secret{
		TypeMeta: v1.TypeMeta{APIVersion: v1.APIVersion, Kind: kindSecret},
		ObjectMeta: v1.ObjectMeta{
			Name: name, UID: uid, Namespace: namespace, ResourceVersion: resourceVersion,
			CreatedAt: createdAt, UpdatedAt: updatedAt,
		},
	}
	if err := unmarshalFields(name, rawSpec, &secret.Spec, rawStatus, &secret.Status, rawLabels, &secret.Labels, rawAnnotations, &secret.Annotations); err != nil {
		return nil, fmt.Errorf("postgres: unmarshal secret %q: %w", name, err)
	}
	return secret, nil
}

// ListSecrets implements store.SecretStore.
func (s *Store) ListSecrets(ctx context.Context) ([]*v1.Secret, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT name, namespace, uid, resource_version, spec, status, labels, annotations, created_at, updated_at
		FROM resources WHERE kind = $1 AND namespace = $2`, kindSecret, defaultNamespace)
	if err != nil {
		return nil, fmt.Errorf("postgres: list secrets: %w", err)
	}
	defer rows.Close()

	return scanSecrets(rows)
}

// UpdateSecret implements store.SecretStore.
// Full-record replace used by the create-or-update PUT path (credential
// rotation). Increments resource_version and returns the new value.
func (s *Store) UpdateSecret(ctx context.Context, secret *v1.Secret) error {
	secret.ObjectMeta.UpdatedAt = time.Now().UTC()
	if secret.ObjectMeta.Namespace == "" {
		secret.ObjectMeta.Namespace = defaultNamespace
	}

	spec, err := json.Marshal(secret.Spec)
	if err != nil {
		return fmt.Errorf("postgres: marshal secret spec: %w", err)
	}
	labels, err := json.Marshal(secret.Labels)
	if err != nil {
		return fmt.Errorf("postgres: marshal secret labels: %w", err)
	}
	annotations, err := json.Marshal(secret.Annotations)
	if err != nil {
		return fmt.Errorf("postgres: marshal secret annotations: %w", err)
	}

	err = s.pool.QueryRow(ctx, `
		UPDATE resources
		SET spec = $1, labels = $2, annotations = $3, updated_at = $4,
		    resource_version = resource_version + 1
		WHERE kind = $5 AND namespace = $6 AND name = $7
		RETURNING resource_version`,
		spec, labels, annotations, secret.ObjectMeta.UpdatedAt,
		kindSecret, secret.ObjectMeta.Namespace, secret.Name,
	).Scan(&secret.ObjectMeta.ResourceVersion)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: secret %q", store.ErrNotFound, secret.Name)
		}
		return fmt.Errorf("postgres: update secret %q: %w", secret.Name, err)
	}
	return nil
}

// DeleteSecret implements store.SecretStore.
func (s *Store) DeleteSecret(ctx context.Context, name string) error {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM resources WHERE kind = $1 AND namespace = $2 AND name = $3`, kindSecret, defaultNamespace, name)
	if err != nil {
		return fmt.Errorf("postgres: delete secret %q: %w", name, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: secret %q", store.ErrNotFound, name)
	}
	return nil
}

// ============================================================
// Helpers
// ============================================================

// scanSecrets iterates over query rows and decodes each secret.
func scanSecrets(rows pgx.Rows) ([]*v1.Secret, error) {
	var secrets []*v1.Secret
	for rows.Next() {
		var (
			name, namespace, uid                          string
			resourceVersion                               int64
			rawSpec, rawStatus, rawLabels, rawAnnotations []byte
			createdAt, updatedAt                          time.Time
		)
		if err := rows.Scan(&name, &namespace, &uid, &resourceVersion, &rawSpec, &rawStatus, &rawLabels, &rawAnnotations, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("postgres: scan secret row: %w", err)
		}
		secret := &v1.Secret{
			TypeMeta: v1.TypeMeta{APIVersion: v1.APIVersion, Kind: kindSecret},
			ObjectMeta: v1.ObjectMeta{
				Name: name, UID: uid, Namespace: namespace, ResourceVersion: resourceVersion,
				CreatedAt: createdAt, UpdatedAt: updatedAt,
			},
		}
		if err := unmarshalFields(name, rawSpec, &secret.Spec, rawStatus, &secret.Status, rawLabels, &secret.Labels, rawAnnotations, &secret.Annotations); err != nil {
			return nil, fmt.Errorf("postgres: unmarshal secret %q: %w", name, err)
		}
		secrets = append(secrets, secret)
	}
	return secrets, rows.Err()
}

// scanProjects iterates over query rows and decodes each project.
func scanProjects(rows pgx.Rows) ([]*v1.Project, error) {
	var projects []*v1.Project
	for rows.Next() {
		var (
			name, namespace, uid                          string
			resourceVersion, specRevision                 int64
			rawSpec, rawStatus, rawLabels, rawAnnotations []byte
			createdAt, updatedAt                          time.Time
		)
		if err := rows.Scan(&name, &namespace, &uid, &resourceVersion, &specRevision, &rawSpec, &rawStatus, &rawLabels, &rawAnnotations, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("postgres: scan project row: %w", err)
		}
		project := &v1.Project{
			TypeMeta: v1.TypeMeta{APIVersion: v1.APIVersion, Kind: kindProject},
			ObjectMeta: v1.ObjectMeta{
				Name: name, UID: uid, Namespace: namespace, ResourceVersion: resourceVersion,
				SpecRevision: specRevision, CreatedAt: createdAt, UpdatedAt: updatedAt,
			},
		}
		if err := unmarshalFields(name, rawSpec, &project.Spec, rawStatus, &project.Status, rawLabels, &project.Labels, rawAnnotations, &project.Annotations); err != nil {
			return nil, fmt.Errorf("postgres: unmarshal project %q: %w", name, err)
		}
		projects = append(projects, project)
	}
	return projects, rows.Err()
}

// unmarshalFields decodes the four JSONB columns into the provided pointers.
func unmarshalFields(name string, rawSpec []byte, spec any, rawStatus []byte, status any, rawLabels []byte, labels *map[string]string, rawAnnotations []byte, annotations *map[string]string) error {
	if err := json.Unmarshal(rawSpec, spec); err != nil {
		return fmt.Errorf("spec: %w", err)
	}
	if err := json.Unmarshal(rawStatus, status); err != nil {
		return fmt.Errorf("status: %w", err)
	}
	if len(rawLabels) > 0 && string(rawLabels) != "null" {
		if err := json.Unmarshal(rawLabels, labels); err != nil {
			return fmt.Errorf("labels: %w", err)
		}
	}
	if len(rawAnnotations) > 0 && string(rawAnnotations) != "null" {
		if err := json.Unmarshal(rawAnnotations, annotations); err != nil {
			return fmt.Errorf("annotations: %w", err)
		}
	}
	return nil
}

// ============================================================
// PreAuthKey (CARA-68)
// ============================================================

// CreatePreAuthKey persists a new pre-auth key -> Cara Node mapping.
func (s *Store) CreatePreAuthKey(ctx context.Context, key *store.PreAuthKey) error {
	now := time.Now().UTC()
	_, err := s.pool.Exec(ctx, `
		INSERT INTO preauth_keys
			(key_hash, key_prefix, cara_node_name, expiration, state, issued_by, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $7)`,
		key.KeyHash, key.KeyPrefix, key.CaraNodeName,
		nullableTime(key.Expiration), stateOrDefault(key.State), key.IssuedBy, now,
	)
	if err != nil {
		if isUniqueViolation(err) {
			return store.ErrAlreadyExists
		}
		return fmt.Errorf("postgres: create preauth key for node %q: %w", key.CaraNodeName, err)
	}
	return nil
}

// GetPreAuthKeyByHash returns the mapping for the given key hash.
func (s *Store) GetPreAuthKeyByHash(ctx context.Context, keyHash string) (*store.PreAuthKey, error) {
	var (
		k          store.PreAuthKey
		expiration *time.Time
		usedByIP   *string
		usedAt     *time.Time
	)
	err := s.pool.QueryRow(ctx, `
		SELECT key_hash, key_prefix, cara_node_name, expiration, state, used_by_ip, used_at, issued_by
		FROM preauth_keys
		WHERE key_hash = $1`, keyHash,
	).Scan(&k.KeyHash, &k.KeyPrefix, &k.CaraNodeName, &expiration, &k.State, &usedByIP, &usedAt, &k.IssuedBy)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: preauth key", store.ErrNotFound)
		}
		return nil, fmt.Errorf("postgres: get preauth key: %w", err)
	}
	if expiration != nil {
		k.Expiration = *expiration
	}
	if usedByIP != nil {
		k.UsedByIP = *usedByIP
	}
	if usedAt != nil {
		k.UsedAt = *usedAt
	}
	return &k, nil
}

// MarkPreAuthKeyUsed transitions a key to the used state, recording the overlay
// IP and timestamp that consumed it.
func (s *Store) MarkPreAuthKeyUsed(ctx context.Context, keyHash, usedByIP string, usedAt time.Time) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE preauth_keys
		SET state = $1, used_by_ip = $2, used_at = $3, updated_at = $4
		WHERE key_hash = $5`,
		store.PreAuthKeyStateUsed, usedByIP, usedAt.UTC(), time.Now().UTC(), keyHash,
	)
	if err != nil {
		return fmt.Errorf("postgres: mark preauth key used: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: preauth key", store.ErrNotFound)
	}
	return nil
}

// nullableTime returns nil for a zero time so it is stored as SQL NULL.
func nullableTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

// stateOrDefault defaults an empty state to active.
func stateOrDefault(state string) string {
	if state == "" {
		return store.PreAuthKeyStateActive
	}
	return state
}

// isUniqueViolation returns true for PostgreSQL error code 23505 (unique_violation).
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	// pgx wraps pgconn.PgError; check the SqlState code directly.
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) {
		return pgErr.SQLState() == "23505"
	}
	return false
}

// migrateLogger wraps zap.Logger to satisfy migrate.Logger.
type migrateLogger struct {
	logger *zap.Logger
}

func (l *migrateLogger) Printf(format string, v ...interface{}) {
	l.logger.Info(fmt.Sprintf(format, v...))
}

func (l *migrateLogger) Verbose() bool {
	return l.logger.Level() == zap.DebugLevel
}

// Compile-time assertion that *Store satisfies store.Store.
var _ store.Store = (*Store)(nil)

// applyOperatorTakeover applies an operator's override of the release gate to
// status. It returns what changed, and writes the same fields ReleaseAssignment
// does when the assignment is still held.
func applyOperatorTakeover(status *v1.ProjectStatus, assignment v1.AssignmentIdentity, now time.Time) (v1.TakeoverOutcome, error) {
	if status.AssignmentGeneration != assignment.AssignmentGeneration {
		return "", fmt.Errorf("%w: generation %d is not the latest", store.ErrStaleAssignment, assignment.AssignmentGeneration)
	}

	if status.NodeRef == "" {
		o := status.Recovery.FindObligation(assignment)
		if status.Phase != v1.ProjectPhasePending || o == nil {
			return "", fmt.Errorf("%w: no released assignment to take over", store.ErrStaleAssignment)
		}
		if o.PermitsAssignment() {
			return "", fmt.Errorf("%w: the assignment is not blocking the project", store.ErrConflictState)
		}
		status.Recovery.OverrideRelease(assignment, now)
		return v1.TakeoverObligationOverridden, nil
	}

	if status.NodeRef != assignment.NodeName {
		return "", fmt.Errorf("%w: project is assigned to another node", store.ErrStaleAssignment)
	}
	if !v1.PhaseTransitionAllowed(v1.WriterOperatorTakeover, status.Phase, v1.ProjectPhasePending) {
		return "", fmt.Errorf("%w: project is %s", store.ErrConflictState, status.Phase)
	}
	// The mark is the rescheduler's finding that the Node is gone past its grace
	// period. Without it the Node may be healthy, and taking over would run the
	// workload twice for nothing.
	marked := slices.ContainsFunc(status.Conditions, func(c v1.Condition) bool {
		return c.Type == v1.ConditionTypeTakeoverRequired && c.Status == v1.ConditionTrue
	})
	if !marked {
		return "", fmt.Errorf("%w: project is not marked %s", store.ErrConflictState, v1.ConditionTypeTakeoverRequired)
	}

	transitioned := status.Phase != v1.ProjectPhasePending
	status.Phase = v1.ProjectPhasePending
	status.NodeRef = ""
	status.EnsureRecovery().OverrideRelease(assignment, now)
	status.Conditions = v1.RemoveConditions(status.Conditions,
		v1.ConditionTypeNotReadyAt, v1.ConditionTypeTerminatingAt, v1.ConditionTypeTakeoverRequired)
	status.Conditions = v1.UpsertCondition(status.Conditions, v1.Condition{
		Type:               v1.ConditionTypePhase,
		Status:             v1.ConditionTrue,
		Reason:             "OperatorTakeover",
		Message:            "An operator took over without proof the workload stopped; project released for rescheduling",
		LastTransitionTime: now,
	}, transitioned)
	return v1.TakeoverReleased, nil
}

// TakeoverProject implements store.ProjectStore.
//
// The audit insert and the status swap share a transaction, retried like every
// other compare-and-swap here. The insert goes first: a conflict on request_id
// means a concurrent or earlier request made this decision, and the next pass
// returns that record.
func (s *Store) TakeoverProject(
	ctx context.Context,
	name string,
	ref store.AssignmentRef,
	audit store.TakeoverAudit,
) (v1.TakeoverAuditRecord, bool, error) {
	assignment := assignmentIdentity(ref)
	var lastConflict error

	for attempt := 0; attempt < maxStatusUpdateAttempts; attempt++ {
		prior, found, err := s.takeoverByRequestID(ctx, audit.RequestID)
		if err != nil {
			return v1.TakeoverAuditRecord{}, false, err
		}
		if found {
			if prior.ProjectName != name || prior.Assignment != assignment {
				return v1.TakeoverAuditRecord{}, false, fmt.Errorf("%w: request ID belongs to another takeover", store.ErrConflictState)
			}
			return prior, true, nil
		}

		project, err := s.getProject(ctx, name)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return v1.TakeoverAuditRecord{}, false, fmt.Errorf("%w: project %q", store.ErrNotFound, name)
			}
			return v1.TakeoverAuditRecord{}, false, err
		}
		if project.ObjectMeta.UID != ref.UID {
			return v1.TakeoverAuditRecord{}, false, fmt.Errorf("%w: project %q is no longer lifetime %s", store.ErrStaleAssignment, name, ref.UID)
		}

		now := time.Now().UTC()
		next := copyProjectStatus(project.Status)
		evidence := "None"
		if next.Recovery.WorkloadStoppedFor(assignment) {
			evidence = string(v1.ReleaseByWorkloadStopped)
		}
		outcome, err := applyOperatorTakeover(&next, assignment, now)
		if err != nil {
			return v1.TakeoverAuditRecord{}, false, fmt.Errorf("project %q: %w", name, err)
		}
		if project.Spec.HasManagedVolume() {
			next.Recovery.OweManagedData(assignment)
		}
		record := v1.TakeoverAuditRecord{
			RequestID:   audit.RequestID,
			Namespace:   defaultNamespace,
			ProjectName: name,
			Assignment:  assignment,
			Evidence:    evidence,
			Outcome:     outcome,
			Caller:      audit.Caller,
			Note:        audit.Note,
			CreatedAt:   now,
		}

		err = s.commitTakeover(ctx, name, project.ObjectMeta.ResourceVersion, ref.UID, next, record)
		switch {
		case err == nil:
			s.publish(event.TopicProjectUpdated, name)
			return record, false, nil
		case errors.Is(err, store.ErrVersionConflict):
			lastConflict = err
		default:
			return v1.TakeoverAuditRecord{}, false, err
		}
	}
	return v1.TakeoverAuditRecord{}, false, lastConflict
}

// commitTakeover writes the audit record and the status in one transaction.
// ErrVersionConflict means nothing was written and the caller should re-read.
func (s *Store) commitTakeover(
	ctx context.Context,
	name string,
	expectedVersion int64,
	uid string,
	status v1.ProjectStatus,
	record v1.TakeoverAuditRecord,
) error {
	raw, err := json.Marshal(status)
	if err != nil {
		return fmt.Errorf("postgres: marshal project status: %w", err)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("postgres: begin takeover %q: %w", name, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx, `
		INSERT INTO takeover_audit
			(request_id, namespace, project_name, project_uid, node_name,
			 assignment_generation, evidence, outcome, caller, note, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (request_id) DO NOTHING`,
		record.RequestID, record.Namespace, record.ProjectName, record.Assignment.ProjectUID,
		record.Assignment.NodeName, record.Assignment.AssignmentGeneration,
		record.Evidence, string(record.Outcome), record.Caller, record.Note, record.CreatedAt,
	)
	if err != nil {
		return fmt.Errorf("postgres: record takeover %q: %w", name, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: takeover request %q", store.ErrVersionConflict, record.RequestID)
	}

	tag, err = tx.Exec(ctx, `
		UPDATE resources
		SET phase = $1, status = $2, updated_at = $3, resource_version = resource_version + 1
		WHERE kind = $4 AND namespace = $5 AND name = $6 AND resource_version = $7 AND uid = $8`,
		string(status.Phase), raw, record.CreatedAt,
		kindProject, defaultNamespace, name, expectedVersion, uid,
	)
	if err != nil {
		return fmt.Errorf("postgres: update project status %q at version %d: %w", name, expectedVersion, err)
	}
	if tag.RowsAffected() == 0 {
		return s.classifyUIDSwapMiss(ctx, name, uid)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("postgres: commit takeover %q: %w", name, err)
	}
	return nil
}

const takeoverAuditColumns = `request_id, namespace, project_name, project_uid, node_name,
	assignment_generation, evidence, outcome, caller, note, created_at`

func scanTakeoverAudit(row pgx.Row) (v1.TakeoverAuditRecord, error) {
	var r v1.TakeoverAuditRecord
	err := row.Scan(&r.RequestID, &r.Namespace, &r.ProjectName, &r.Assignment.ProjectUID, &r.Assignment.NodeName,
		&r.Assignment.AssignmentGeneration, &r.Evidence, &r.Outcome, &r.Caller, &r.Note, &r.CreatedAt)
	return r, err
}

func (s *Store) takeoverByRequestID(ctx context.Context, requestID string) (v1.TakeoverAuditRecord, bool, error) {
	r, err := scanTakeoverAudit(s.pool.QueryRow(ctx,
		`SELECT `+takeoverAuditColumns+` FROM takeover_audit WHERE request_id = $1`, requestID))
	if errors.Is(err, pgx.ErrNoRows) {
		return v1.TakeoverAuditRecord{}, false, nil
	}
	if err != nil {
		return v1.TakeoverAuditRecord{}, false, fmt.Errorf("postgres: get takeover request %q: %w", requestID, err)
	}
	return r, true, nil
}

// ListTakeoverAudit implements store.ProjectStore.
func (s *Store) ListTakeoverAudit(ctx context.Context, name string) ([]v1.TakeoverAuditRecord, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+takeoverAuditColumns+` FROM takeover_audit
		WHERE namespace = $1 AND project_name = $2 ORDER BY created_at, id`, defaultNamespace, name)
	if err != nil {
		return nil, fmt.Errorf("postgres: list takeover audit %q: %w", name, err)
	}
	defer rows.Close()

	records := []v1.TakeoverAuditRecord{}
	for rows.Next() {
		r, err := scanTakeoverAudit(rows)
		if err != nil {
			return nil, fmt.Errorf("postgres: scan takeover audit %q: %w", name, err)
		}
		records = append(records, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres: list takeover audit %q: %w", name, err)
	}
	return records, nil
}

// ============================================================
// APIToken
// ============================================================

const apiTokenColumns = `id, kind, name, project_group, created_by, created_at, revoked_at`

func scanAPIToken(row pgx.Row) (v1.APIToken, error) {
	var t v1.APIToken
	err := row.Scan(&t.ID, &t.Kind, &t.Name, &t.ProjectGroup, &t.CreatedBy, &t.CreatedAt, &t.RevokedAt)
	return t, err
}

// CreateAPIToken implements store.APITokenStore.
func (s *Store) CreateAPIToken(ctx context.Context, req v1.APITokenRequest, tokenHash, createdBy string) (v1.APIToken, error) {
	t, err := scanAPIToken(s.pool.QueryRow(ctx, `
		INSERT INTO api_tokens (kind, name, project_group, token_hash, created_by, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING `+apiTokenColumns, req.Kind, req.Name, req.ProjectGroup, tokenHash, createdBy, time.Now().UTC()))
	if err != nil {
		return v1.APIToken{}, fmt.Errorf("postgres: create api token for %s:%s: %w", req.Kind, req.Name, err)
	}
	return t, nil
}

// LookupAPIToken implements store.APITokenStore.
func (s *Store) LookupAPIToken(ctx context.Context, tokenHash string) (v1.APIToken, error) {
	t, err := scanAPIToken(s.pool.QueryRow(ctx,
		`SELECT `+apiTokenColumns+` FROM api_tokens WHERE token_hash = $1 AND revoked_at IS NULL`, tokenHash))
	if errors.Is(err, pgx.ErrNoRows) {
		return v1.APIToken{}, store.ErrNotFound
	}
	if err != nil {
		return v1.APIToken{}, fmt.Errorf("postgres: look up api token: %w", err)
	}
	return t, nil
}

// ListAPITokens implements store.APITokenStore.
func (s *Store) ListAPITokens(ctx context.Context) ([]v1.APIToken, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+apiTokenColumns+` FROM api_tokens ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("postgres: list api tokens: %w", err)
	}
	defer rows.Close()

	tokens := []v1.APIToken{}
	for rows.Next() {
		t, err := scanAPIToken(rows)
		if err != nil {
			return nil, fmt.Errorf("postgres: scan api token: %w", err)
		}
		tokens = append(tokens, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres: list api tokens: %w", err)
	}
	return tokens, nil
}

// RevokeAPIToken implements store.APITokenStore.
func (s *Store) RevokeAPIToken(ctx context.Context, id int64) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE api_tokens SET revoked_at = COALESCE(revoked_at, $2) WHERE id = $1`, id, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("postgres: revoke api token %d: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: api token %d", store.ErrNotFound, id)
	}
	return nil
}

const nodeJoinTokenColumns = `id, node_name, created_by, created_at, expires_at, used_at, revoked_at`

func scanNodeJoinToken(row pgx.Row) (v1.NodeJoinToken, error) {
	var t v1.NodeJoinToken
	err := row.Scan(&t.ID, &t.NodeName, &t.CreatedBy, &t.CreatedAt, &t.ExpiresAt, &t.UsedAt, &t.RevokedAt)
	return t, err
}

// CreateNodeJoinToken implements store.APITokenStore.
func (s *Store) CreateNodeJoinToken(ctx context.Context, nodeName, tokenHash, createdBy string, expiresAt time.Time) (v1.NodeJoinToken, error) {
	t, err := scanNodeJoinToken(s.pool.QueryRow(ctx, `
		INSERT INTO node_join_tokens (node_name, token_hash, created_by, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING `+nodeJoinTokenColumns, nodeName, tokenHash, createdBy, time.Now().UTC(), expiresAt.UTC()))
	if err != nil {
		return v1.NodeJoinToken{}, fmt.Errorf("postgres: create join token for node %q: %w", nodeName, err)
	}
	return t, nil
}

// usableNodeJoinToken returns the join token with joinHash when it enrols
// nodeName at now. suffix is appended to the query, for a row lock.
func usableNodeJoinToken(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, joinHash, nodeName string, now time.Time, suffix string) (v1.NodeJoinToken, error) {
	join, err := scanNodeJoinToken(q.QueryRow(ctx, `
		SELECT `+nodeJoinTokenColumns+` FROM node_join_tokens
		WHERE token_hash = $1 AND used_at IS NULL AND revoked_at IS NULL AND expires_at > $2 `+suffix, joinHash, now.UTC()))
	if errors.Is(err, pgx.ErrNoRows) {
		return v1.NodeJoinToken{}, store.ErrNotFound
	}
	if err != nil {
		return v1.NodeJoinToken{}, fmt.Errorf("postgres: look up join token: %w", err)
	}
	if join.NodeName != nodeName {
		return v1.NodeJoinToken{}, fmt.Errorf("%w: join token %d is for node %q, not %q", store.ErrWrongNode, join.ID, join.NodeName, nodeName)
	}
	return join, nil
}

// CheckNodeJoinToken implements store.APITokenStore.
func (s *Store) CheckNodeJoinToken(ctx context.Context, joinHash, nodeName string, now time.Time) error {
	_, err := usableNodeJoinToken(ctx, s.pool, joinHash, nodeName, now, "")
	return err
}

// RedeemNodeJoinToken implements store.APITokenStore.
func (s *Store) RedeemNodeJoinToken(ctx context.Context, joinHash, nodeName, nodeTokenHash string, now time.Time) (v1.APIToken, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return v1.APIToken{}, fmt.Errorf("postgres: begin redeem join token: %w", err)
	}
	// A no-op once Commit has succeeded.
	defer func() { _ = tx.Rollback(ctx) }()

	// FOR UPDATE makes two concurrent redemptions of one token serialise, and
	// the second then sees used_at set.
	join, err := usableNodeJoinToken(ctx, tx, joinHash, nodeName, now, "FOR UPDATE")
	if err != nil {
		return v1.APIToken{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE node_join_tokens SET used_at = $2 WHERE id = $1`, join.ID, now.UTC()); err != nil {
		return v1.APIToken{}, fmt.Errorf("postgres: mark join token %d used: %w", join.ID, err)
	}
	issued, err := scanAPIToken(tx.QueryRow(ctx, `
		INSERT INTO api_tokens (kind, name, token_hash, created_by, created_at)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING `+apiTokenColumns,
		v1.APITokenKindNode, nodeName, nodeTokenHash, fmt.Sprintf("join-token:%d", join.ID), now.UTC()))
	if err != nil {
		return v1.APIToken{}, fmt.Errorf("postgres: issue node token for %q: %w", nodeName, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return v1.APIToken{}, fmt.Errorf("postgres: commit redeem join token: %w", err)
	}
	return issued, nil
}

// RevokeNodeTokens implements store.APITokenStore.
func (s *Store) RevokeNodeTokens(ctx context.Context, nodeName string) (int, int, error) {
	now := time.Now().UTC()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("postgres: begin revoke node tokens: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	nodes, err := tx.Exec(ctx, `
		UPDATE api_tokens SET revoked_at = $3
		WHERE kind = $1 AND name = $2 AND revoked_at IS NULL`, v1.APITokenKindNode, nodeName, now)
	if err != nil {
		return 0, 0, fmt.Errorf("postgres: revoke node tokens of %q: %w", nodeName, err)
	}
	joins, err := tx.Exec(ctx, `
		UPDATE node_join_tokens SET revoked_at = $2
		WHERE node_name = $1 AND used_at IS NULL AND revoked_at IS NULL`, nodeName, now)
	if err != nil {
		return 0, 0, fmt.Errorf("postgres: revoke join tokens of %q: %w", nodeName, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, fmt.Errorf("postgres: commit revoke node tokens: %w", err)
	}
	return int(nodes.RowsAffected()), int(joins.RowsAffected()), nil
}

// ============================================================
// Agent signing key
// ============================================================

// AgentSigningKey implements store.AgentSigningKeyStore.
func (s *Store) AgentSigningKey(ctx context.Context, generate func() ([]byte, error)) ([]byte, error) {
	var key []byte
	err := s.pool.QueryRow(ctx, `SELECT private_key FROM agent_signing_key WHERE id = 1`).Scan(&key)
	if err == nil {
		return key, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("postgres: read agent signing key: %w", err)
	}
	fresh, err := generate()
	if err != nil {
		return nil, fmt.Errorf("postgres: generate agent signing key: %w", err)
	}
	// A server that started at the same moment may have inserted its own;
	// both then read back the one that won.
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO agent_signing_key (id, private_key, created_at) VALUES (1, $1, $2)
		ON CONFLICT (id) DO NOTHING`, fresh, time.Now().UTC()); err != nil {
		return nil, fmt.Errorf("postgres: store agent signing key: %w", err)
	}
	if err := s.pool.QueryRow(ctx, `SELECT private_key FROM agent_signing_key WHERE id = 1`).Scan(&key); err != nil {
		return nil, fmt.Errorf("postgres: read agent signing key: %w", err)
	}
	return key, nil
}
