//go:build e2e

package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/event"
	"NYCU-SDC/caravanserai/internal/server/adapter"
	"NYCU-SDC/caravanserai/internal/server/controller"
	"NYCU-SDC/caravanserai/internal/store"
	pgstore "NYCU-SDC/caravanserai/internal/store/postgres"
	"NYCU-SDC/caravanserai/test/integration/testhelper"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type gcClock struct{ now time.Time }

func (c gcClock) Now() time.Time                  { return c.now }
func (c gcClock) Since(t time.Time) time.Duration { return c.now.Sub(t) }

type observedGCStore struct {
	*pgstore.Store
	requested chan struct{}
}

func (s observedGCStore) RequestProjectDeletion(ctx context.Context, name, uid string, writer v1.PhaseWriter, at time.Time, condition func(*v1.Project) bool) (bool, error) {
	close(s.requested)
	return s.Store.RequestProjectDeletion(ctx, name, uid, writer, at, condition)
}

func expiringProject(name string, phase v1.ProjectPhase, expiry time.Time) *v1.Project {
	p := hostProject(name, name+".example.com")
	p.Spec.ExpireAt = &expiry
	if phase != v1.ProjectPhasePending {
		p.Status.Phase = phase
		p.Status.NodeRef = "node-a"
		p.Status.AssignmentHistory = v1.AssignmentHistoryKnown
		p.Status.AssignmentGeneration = 1
	}
	return p
}

func TestProjectGCAtomicDeletion(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	past := now.Add(-time.Hour)
	pool, url, cleanup, err := testhelper.StartPostgres()
	require.NoError(t, err)
	t.Cleanup(cleanup)
	bus := event.New(zap.NewNop(), 64)
	s, err := pgstore.New(ctx, url, zap.NewNop(), bus)
	require.NoError(t, err)
	t.Cleanup(s.Close)
	c := controller.NewProjectGCController(zap.NewNop(), s, bus, controller.WithClock(gcClock{now}))
	for _, phase := range []v1.ProjectPhase{v1.ProjectPhasePending, v1.ProjectPhaseScheduled, v1.ProjectPhaseRunning, v1.ProjectPhaseFailed} {
		t.Run(string(phase), func(t *testing.T) {
			p := expiringProject("gc-phase-"+string(phase), phase, past)
			require.NoError(t, s.CreateProject(ctx, p))
			_, err := c.Reconcile(ctx, p.Name)
			require.NoError(t, err)
			got, err := s.GetProject(ctx, p.Name)
			if phase == v1.ProjectPhasePending {
				require.ErrorIs(t, err, store.ErrNotFound)
				require.NoError(t, s.CreateProject(ctx, hostProject(p.Name+"-replacement", p.Spec.Ingress[0].Host)), "final deletion must cascade the claim")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, v1.ProjectPhaseTerminating, got.Status.Phase)
			assert.Equal(t, p.Status.NodeRef, got.Status.NodeRef)
			identity := v1.AssignmentIdentity{ProjectUID: p.UID, NodeName: "node-a", AssignmentGeneration: 1}
			require.NotNil(t, got.Status.Recovery.FindObligation(identity))
			found := false
			for _, condition := range got.Status.Conditions {
				if condition.Type == v1.ConditionTypePhase {
					found = true
					assert.Equal(t, "Expired", condition.Reason)
				}
			}
			require.True(t, found)
			require.ErrorIs(t, s.CreateProject(ctx, hostProject(p.Name+"-conflict", p.Spec.Ingress[0].Host)), store.ErrHostnameConflict)
			_, err = c.Reconcile(ctx, p.Name)
			require.NoError(t, err)
			again, err := s.GetProject(ctx, p.Name)
			require.NoError(t, err)
			assert.Equal(t, got, again, "repeated GC must not rewrite status or duplicate obligations")
		})
	}
	for _, phase := range []v1.ProjectPhase{v1.ProjectPhasePending, v1.ProjectPhaseRunning} {
		for _, clear := range []bool{false, true} {
			t.Run(fmt.Sprintf("renewal-%s-clear-%v", phase, clear), func(t *testing.T) {
				p := expiringProject(fmt.Sprintf("gc-renew-%s-%v", phase, clear), phase, past)
				require.NoError(t, s.CreateProject(ctx, p))
				before, err := s.GetProject(ctx, p.Name)
				require.NoError(t, err)
				tx, err := pool.Begin(ctx)
				require.NoError(t, err)
				defer func() { _ = tx.Rollback(ctx) }()
				_, err = tx.Exec(ctx, `SELECT uid FROM resources WHERE uid=$1 FOR UPDATE`, p.UID)
				require.NoError(t, err)
				observed := observedGCStore{Store: s, requested: make(chan struct{})}
				gc := controller.NewProjectGCController(zap.NewNop(), observed, nil, controller.WithClock(gcClock{now}))
				done := make(chan error, 1)
				go func() { _, err := gc.Reconcile(ctx, p.Name); done <- err }()
				select {
				case <-observed.requested:
				case <-time.After(3 * time.Second):
					t.Fatal("GC never reached deletion after reading expired state")
				}

				require.Eventually(t, func() bool {
					var waiting bool
					err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
                  WHERE datname=current_database() AND wait_event_type='Lock'
                  AND query LIKE '%FOR UPDATE%')`).Scan(&waiting)
					return err == nil && waiting
				}, 3*time.Second, 5*time.Millisecond, "GC must wait for the Project row lock before evaluating expiry")
				// This transaction holds the row while the GC read still sees the old,
				// committed expiry. Its update wins before conditional deletion can lock it.
				spec := before.Spec
				future := now.Add(time.Hour)
				if clear {
					spec.ExpireAt = nil
				} else {
					spec.ExpireAt = &future
				}
				raw, err := json.Marshal(spec)
				require.NoError(t, err)
				_, err = tx.Exec(ctx, `UPDATE resources SET spec=$1,resource_version=resource_version+1 WHERE uid=$2`, raw, p.UID)
				require.NoError(t, err)
				updated := bus.Subscribe(event.TopicProjectUpdated)
				require.NoError(t, tx.Commit(ctx))
				select {
				case err := <-done:
					require.NoError(t, err)
				case <-time.After(3 * time.Second):
					t.Fatal("GC stayed blocked after renewal committed")
				}
				got, err := s.GetProject(ctx, p.Name)
				require.NoError(t, err)
				assert.Equal(t, before.Status, got.Status)
				assert.Equal(t, before.ResourceVersion+1, got.ResourceVersion, "only the renewal may advance the version")
				assert.Equal(t, spec, got.Spec)
				select {
				case <-updated:
					t.Fatal("a refused GC deletion must publish no event")
				default:
				}
				require.ErrorIs(t, s.CreateProject(ctx, hostProject(p.Name+"-collision", p.Spec.Ingress[0].Host)), store.ErrHostnameConflict)
			})
		}
	}
	t.Run("stale lifetime and first assignment", func(t *testing.T) {
		p := expiringProject("gc-recreated", v1.ProjectPhasePending, past)
		require.NoError(t, s.CreateProject(ctx, p))
		oldUID := p.UID
		require.NoError(t, s.DeleteProject(ctx, p.Name))
		require.NoError(t, s.CreateProject(ctx, p))
		_, err := s.RequestProjectDeletion(ctx, p.Name, oldUID, v1.WriterGC, now, func(*v1.Project) bool { return true })
		require.ErrorIs(t, err, store.ErrStaleAssignment)
		require.NoError(t, adapter.NewProjectStoreAdapter(s).SetProjectScheduled(ctx, p.Name, p.UID, "node-a"))
		deleted, err := s.RequestProjectDeletion(ctx, p.Name, p.UID, v1.WriterDeleteAPI, now, nil)
		require.NoError(t, err)
		assert.False(t, deleted)
		got, err := s.GetProject(ctx, p.Name)
		require.NoError(t, err)
		assert.Equal(t, v1.ProjectPhaseTerminating, got.Status.Phase)
		require.NotNil(t, got.Status.Recovery.FindObligation(v1.AssignmentIdentity{ProjectUID: p.UID, NodeName: "node-a", AssignmentGeneration: 1}))
	})
	t.Run("previous assignment and managed cleanup are retained", func(t *testing.T) {
		p := expiringProject("gc-previous-managed", v1.ProjectPhasePending, past)
		p.Spec.Volumes = []v1.VolumeDef{{Name: "data", Type: v1.VolumeTypeManaged}}
		require.NoError(t, s.CreateProject(ctx, p))
		identity := v1.AssignmentIdentity{ProjectUID: p.UID, NodeName: "old-node", AssignmentGeneration: 2}
		st := p.Status
		st.AssignmentHistory = v1.AssignmentHistoryKnown
		st.AssignmentGeneration = 2
		st.EnsureRecovery().AddObligation(identity, past, v1.ReleaseByDeletion)
		require.NoError(t, s.UpdateProjectStatus(ctx, p.Name, st))
		_, err := c.Reconcile(ctx, p.Name)
		require.NoError(t, err)
		termination := controller.NewProjectTerminationController(zap.NewNop(), adapter.NewProjectStoreAdapter(s), nil)
		_, err = termination.Reconcile(ctx, p.Name)
		require.NoError(t, err)
		got, err := s.GetProject(ctx, p.Name)
		require.NoError(t, err)
		assert.Equal(t, v1.ProjectPhaseTerminating, got.Status.Phase)
		assert.Equal(t, p.Spec.Volumes, got.Spec.Volumes)
		require.NoError(t, s.RecordResourcesRemoved(ctx, p.Name, store.AssignmentRef{UID: p.UID, NodeRef: "old-node", Generation: 2}, now))
		_, err = termination.Reconcile(ctx, p.Name)
		require.NoError(t, err)
		_, err = s.GetProject(ctx, p.Name)
		require.ErrorIs(t, err, store.ErrNotFound)
	})
	t.Run("restart seed finds previously stored expirations", func(t *testing.T) {
		p := expiringProject("gc-startup", v1.ProjectPhasePending, past)
		require.NoError(t, s.CreateProject(ctx, p))
		fresh := controller.NewProjectGCController(zap.NewNop(), s, nil, controller.WithClock(gcClock{now}))
		seedCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		fresh.Seed(seedCtx, func(name string) {
			if name == p.Name {
				_, err := fresh.Reconcile(ctx, name)
				require.NoError(t, err)
				cancel()
			}
		})
		_, err := s.GetProject(ctx, p.Name)
		require.ErrorIs(t, err, store.ErrNotFound)
	})
}
