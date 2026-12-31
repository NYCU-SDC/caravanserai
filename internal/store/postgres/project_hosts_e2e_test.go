//go:build e2e

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/event"
	"NYCU-SDC/caravanserai/internal/store"
	pgstore "NYCU-SDC/caravanserai/internal/store/postgres"
	"NYCU-SDC/caravanserai/test/integration/testhelper"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func hostProject(name string, hosts ...string) *v1.Project {
	p := &v1.Project{ObjectMeta: v1.ObjectMeta{Name: name}, Status: v1.InitialProjectStatus()}
	for i, host := range hosts {
		p.Spec.Ingress = append(p.Spec.Ingress, v1.IngressDef{Name: fmt.Sprintf("route-%d", i), Host: host})
	}
	return p
}

func TestProjectHostnameClaims(t *testing.T) {
	ctx := context.Background()
	pool, databaseURL, cleanup, err := testhelper.StartPostgres()
	require.NoError(t, err)
	t.Cleanup(cleanup)
	bus := event.New(zap.NewNop(), 64)
	s, err := pgstore.New(ctx, databaseURL, zap.NewNop(), bus)
	require.NoError(t, err)
	t.Cleanup(s.Close)
	claims := func(t *testing.T, uid string, want ...string) {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT host FROM project_hosts WHERE project_uid = $1 ORDER BY host`, uid)
		require.NoError(t, err)
		defer rows.Close()
		var got []string
		for rows.Next() {
			var host string
			require.NoError(t, rows.Scan(&host))
			got = append(got, host)
		}
		require.NoError(t, rows.Err())
		slices.Sort(want)
		assert.Equal(t, want, got)
	}
	create := func(t *testing.T, p *v1.Project) *v1.Project {
		t.Helper()
		require.NoError(t, s.CreateProject(ctx, p))
		stored, err := s.GetProject(ctx, p.Name)
		require.NoError(t, err)
		return stored
	}

	t.Run("database constraints and cascade", func(t *testing.T) {
		_, err := pool.Exec(ctx, `INSERT INTO project_hosts VALUES ('missing.example.com', 'missing-uid')`)
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		assert.Equal(t, "23503", pgErr.Code)
		a := create(t, hostProject("constraint-a", "constraint.example.com"))
		b := create(t, hostProject("constraint-b"))
		_, err = pool.Exec(ctx, `INSERT INTO project_hosts VALUES ('constraint.example.com', $1)`, b.UID)
		require.ErrorAs(t, err, &pgErr)
		assert.Equal(t, "23505", pgErr.Code)
		require.NoError(t, s.DeleteProject(ctx, a.Name))
		claims(t, a.UID)
		create(t, hostProject("constraint-c", "constraint.example.com"))
	})

	t.Run("create rolls back and publishes only committed resources", func(t *testing.T) {
		created := bus.Subscribe(event.TopicProjectCreated)
		a := create(t, hostProject("create-a", "create.example.com"))
		select {
		case e := <-created:
			assert.Equal(t, a.Name, e.Name)
			claims(t, a.UID, "create.example.com")
		default:
			t.Fatal("missing create event")
		}
		loser := hostProject("create-b", "aaa-free.example.com", "create.example.com")
		require.ErrorIs(t, s.CreateProject(ctx, loser), store.ErrHostnameConflict)
		_, err := s.GetProject(ctx, loser.Name)
		require.ErrorIs(t, err, store.ErrNotFound)
		claims(t, loser.UID)
		select {
		case <-created:
			t.Fatal("rolled back create published an event")
		default:
		}
		require.ErrorIs(t, s.CreateProject(ctx, hostProject(a.Name, "different.example.com")), store.ErrAlreadyExists)
		create(t, hostProject("create-c", "aaa-free.example.com"))
	})

	t.Run("failed spec replacement rolls back spec metadata status and claims", func(t *testing.T) {
		before := create(t, hostProject("rollback-a", "old.rollback.example.com"))
		create(t, hostProject("rollback-b", "zzz.busy.example.com"))
		updated := bus.Subscribe(event.TopicProjectUpdated)
		next := *before
		next.Spec.Ingress = hostProject("", "aaa.new.example.com", "zzz.busy.example.com").Spec.Ingress
		next.Labels = map[string]string{"changed": "true"}
		next.Annotations = map[string]string{"changed": "true"}
		require.ErrorIs(t, s.UpdateProjectSpec(ctx, &next), store.ErrHostnameConflict)
		after, err := s.GetProject(ctx, before.Name)
		require.NoError(t, err)
		assert.Equal(t, before, after, "a hostname conflict must roll back the entire resource write")
		claims(t, before.UID, "old.rollback.example.com")
		select {
		case <-updated:
			t.Fatal("rolled back spec update published an event")
		default:
		}
		create(t, hostProject("rollback-c", "aaa.new.example.com"))
	})

	t.Run("replace retain deduplicate and remove claims", func(t *testing.T) {
		a := create(t, hostProject("replace-a", "keep.example.com", "old.example.com"))
		next := *a
		next.Spec.Ingress = hostProject("", "keep.example.com", "new.example.com", "keep.example.com").Spec.Ingress
		require.NoError(t, s.UpdateProjectSpec(ctx, &next))
		claims(t, a.UID, "keep.example.com", "new.example.com")
		create(t, hostProject("replace-b", "old.example.com"))
		revision := next.SpecRevision
		require.NoError(t, s.UpdateProjectSpec(ctx, &next), "reapplying owned claims must succeed")
		assert.Equal(t, revision, next.SpecRevision)
		next.Labels = map[string]string{"team": "core"}
		require.NoError(t, s.UpdateProjectSpec(ctx, &next))
		claims(t, a.UID, "keep.example.com", "new.example.com")
		next.Spec.Ingress = nil
		require.NoError(t, s.UpdateProjectSpec(ctx, &next))
		claims(t, a.UID)
		create(t, hostProject("replace-c", "keep.example.com", "new.example.com"))
	})

	t.Run("full record update uses persisted UID and rolls back on conflict", func(t *testing.T) {
		a := create(t, hostProject("full-a", "full-old.example.com"))
		b := create(t, hostProject("full-b", "full-busy.example.com"))
		next := *a
		next.UID = b.UID
		next.Spec.Ingress = hostProject("", "full-new.example.com").Spec.Ingress
		require.NoError(t, s.UpdateProject(ctx, &next))
		claims(t, a.UID, "full-new.example.com")
		claims(t, b.UID, "full-busy.example.com")
		before, err := s.GetProject(ctx, a.Name)
		require.NoError(t, err)
		assert.Equal(t, a.UID, before.UID)
		next.Spec.Ingress = hostProject("", "full-busy.example.com").Spec.Ingress
		next.Status.Phase = v1.ProjectPhaseFailed
		require.ErrorIs(t, s.UpdateProject(ctx, &next), store.ErrHostnameConflict)
		after, err := s.GetProject(ctx, a.Name)
		require.NoError(t, err)
		assert.Equal(t, before, after)
		claims(t, a.UID, "full-new.example.com")
	})

	t.Run("claims survive status changes until finalization", func(t *testing.T) {
		a := create(t, hostProject("lifecycle-a", "lifecycle.example.com"))
		for _, phase := range []v1.ProjectPhase{v1.ProjectPhaseScheduled, v1.ProjectPhaseRunning, v1.ProjectPhaseFailed, v1.ProjectPhaseTerminating, v1.ProjectPhaseTerminated} {
			status := a.Status
			status.Phase = phase
			require.NoError(t, s.UpdateProjectStatus(ctx, a.Name, status))
			claims(t, a.UID, "lifecycle.example.com")
			require.ErrorIs(t, s.CreateProject(ctx, hostProject("lifecycle-b", "lifecycle.example.com")), store.ErrHostnameConflict)
		}
		require.NoError(t, s.FinalizeProject(ctx, a.Name, a.UID, func(*v1.Project) string { return "" }))
		claims(t, a.UID)
		next := create(t, hostProject(a.Name, "lifecycle.example.com"))
		assert.NotEqual(t, a.UID, next.UID)
		claims(t, next.UID, "lifecycle.example.com")
	})

	t.Run("short empty and explicit hosts follow routing semantics", func(t *testing.T) {
		a := create(t, hostProject("short-a", "web", "", "web.short-a.local"))
		b := create(t, hostProject("short-b", "web", ""))
		claims(t, a.UID, ".short-a.local", "web.short-a.local")
		claims(t, b.UID, ".short-b.local", "web.short-b.local")
		require.ErrorIs(t, s.CreateProject(ctx, hostProject("short-c", "web.short-a.local")), store.ErrHostnameConflict)
	})

	for _, operation := range []string{"create-create", "create-update", "update-update"} {
		t.Run(operation, func(t *testing.T) {
			for attempt := 0; attempt < 5; attempt++ {
				prefix := fmt.Sprintf("%s-%d", operation, attempt)
				commonA, commonZ := "a."+prefix+".example.com", "z."+prefix+".example.com"
				a := hostProject(prefix+"-a", commonA, commonZ)
				b := hostProject(prefix+"-b", commonZ, commonA)
				updateA, updateB := operation != "create-create", operation == "update-update"
				if updateA {
					create(t, hostProject(a.Name, "old-a."+prefix+".example.com"))
				}
				if updateB {
					create(t, hostProject(b.Name, "old-b."+prefix+".example.com"))
				}
				start := make(chan struct{})
				results := make(chan error, 2)
				for i, p := range []*v1.Project{a, b} {
					update := (i == 0 && updateA) || (i == 1 && updateB)
					go func() {
						<-start
						if update {
							results <- s.UpdateProjectSpec(ctx, p)
						} else {
							results <- s.CreateProject(ctx, p)
						}
					}()
				}
				close(start)
				first, second := <-results, <-results
				if first == nil {
					require.ErrorIs(t, second, store.ErrHostnameConflict)
				} else {
					require.ErrorIs(t, first, store.ErrHostnameConflict)
					require.NoError(t, second)
				}
				for i, p := range []*v1.Project{a, b} {
					stored, err := s.GetProject(ctx, p.Name)
					if errors.Is(err, store.ErrNotFound) {
						claims(t, p.UID)
						continue
					}
					require.NoError(t, err)
					if stored.Spec.Ingress[0].Host == commonA || stored.Spec.Ingress[0].Host == commonZ {
						claims(t, stored.UID, commonA, commonZ)
					} else {
						require.True(t, (i == 0 && updateA) || (i == 1 && updateB))
						claims(t, stored.UID, stored.Spec.Ingress[0].Host)
						assert.Equal(t, int64(1), stored.SpecRevision)
						assert.Equal(t, int64(1), stored.ResourceVersion)
					}
				}
			}
		})
	}
}
