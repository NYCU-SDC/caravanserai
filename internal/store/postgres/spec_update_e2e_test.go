//go:build e2e

package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/store"
	pgstore "NYCU-SDC/caravanserai/internal/store/postgres"
	"NYCU-SDC/caravanserai/test/integration/testhelper"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// Applying a spec keeps the stop evidence of the unchanged assignment.
func TestApplyProjectSpecPreservesWorkloadStopped(t *testing.T) {
	ctx := context.Background()
	s, _ := newE2EStore(t)

	for _, tc := range []struct {
		name  string
		image string
	}{
		{name: "same-spec", image: "nginx:alpine"},
		{name: "changed-image", image: "nginx:1.28"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := createRunning(t, s, "apply-preserves-stop-"+tc.name, "node-a", 3)
			t.Cleanup(func() { assert.NoError(t, s.DeleteProject(ctx, p.Name)) })
			assignment := v1.AssignmentIdentity{
				ProjectUID:           p.UID,
				NodeName:             p.Status.NodeRef,
				AssignmentGeneration: p.Status.AssignmentGeneration,
			}
			stoppedAt := time.Date(2026, 10, 3, 9, 0, 0, 0, time.UTC)
			require.NoError(t, s.RecordWorkloadStopped(ctx, p.Name, store.AssignmentRef{
				UID:        assignment.ProjectUID,
				NodeRef:    assignment.NodeName,
				Generation: assignment.AssignmentGeneration,
			}, stoppedAt))
			before, err := s.GetProject(ctx, p.Name)
			require.NoError(t, err)
			require.True(t, before.Status.Recovery.WorkloadStoppedFor(assignment))

			// Applying a spec does not commit a new assignment. Its stop latch
			// must survive even when the requested service image changes.
			next := &v1.Project{ObjectMeta: v1.ObjectMeta{Name: p.Name}, Spec: p.Spec}
			next.Spec.Services = []v1.ServiceDef{{Name: "web", Image: tc.image}}
			require.NoError(t, s.UpdateProjectSpec(ctx, next))

			after, err := s.GetProject(ctx, p.Name)
			require.NoError(t, err)
			assert.Equal(t, tc.image, after.Spec.Services[0].Image)
			assert.Equal(t, before.UID, after.UID)
			assert.Equal(t, before.Status.NodeRef, after.Status.NodeRef)
			assert.Equal(t, before.Status.AssignmentGeneration, after.Status.AssignmentGeneration)
			require.True(t, after.Status.Recovery.WorkloadStoppedFor(assignment),
				"applying a spec must preserve the stop latch for the unchanged assignment")
			assert.Equal(t, before.Status.Recovery.WorkloadStopped, after.Status.Recovery.WorkloadStopped,
				"applying a spec must preserve the original stop evidence")
		})
	}
}

// A metadata-only apply is still a write and advances the resource version.
func TestProjectLabelUpdateAdvancesResourceVersion(t *testing.T) {
	ctx := context.Background()
	s, _ := newE2EStore(t)

	before := createPending(t, s, "spec-label-version")
	t.Cleanup(func() {
		require.NoError(t, s.DeleteProject(ctx, before.Name))
	})

	// Metadata changes are writes even though the desired workload is identical.
	update := *before
	update.Labels = map[string]string{"team": "platform"}
	require.NoError(t, s.UpdateProjectSpec(ctx, &update))

	stored, err := s.GetProject(ctx, before.Name)
	require.NoError(t, err)
	assert.Equal(t, update.Labels, stored.Labels, "the label change must be persisted")
	assert.Equal(t, before.Spec, stored.Spec, "the workload spec must stay identical")
	assert.Equal(t, before.SpecRevision, stored.SpecRevision, "metadata does not advance the spec revision")
	assert.Equal(t, before.ResourceVersion+1, stored.ResourceVersion,
		"a metadata write must invalidate the previous resource version")
	assert.Equal(t, stored.ResourceVersion, update.ResourceVersion,
		"the update must return the committed resource version")
}

// A spec update that races scheduling is judged on the committed Scheduled phase, not
// on the Pending row it first read.
func TestUpdateProjectSpecRechecksConcurrentScheduling(t *testing.T) {
	pool, databaseURL, cleanup, err := testhelper.StartPostgres()
	require.NoError(t, err)
	t.Cleanup(cleanup)
	pool.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	s, err := pgstore.New(ctx, databaseURL, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(s.Close)
	pool, err = pgxpool.New(ctx, databaseURL)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	const name = "spec-update-concurrent-scheduling"
	project := &v1.Project{
		ObjectMeta: v1.ObjectMeta{Name: name},
		Spec: v1.ProjectSpec{Services: []v1.ServiceDef{
			{Name: "web", Image: "nginx:1.27"},
		}},
		Status: v1.InitialProjectStatus(),
	}
	require.NoError(t, s.CreateProject(ctx, project))
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		assert.NoError(t, s.DeleteProject(cleanupCtx, name))
	})
	before, err := s.GetProject(ctx, name)
	require.NoError(t, err)

	// Stage the scheduler's write in an open transaction. Other readers still
	// see Pending, while any attempt to lock or update this row must wait.
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	scheduled := before.Status
	scheduled.Phase = v1.ProjectPhaseScheduled
	scheduled.NodeRef = "node-a"
	scheduled.AssignmentGeneration = 1
	rawStatus, err := json.Marshal(scheduled)
	require.NoError(t, err)
	tag, err := tx.Exec(ctx, `
		UPDATE resources
		SET status = $1, phase = $2, resource_version = resource_version + 1
		WHERE kind = 'Project' AND namespace = $3 AND name = $4`,
		rawStatus, scheduled.Phase, before.Namespace, name)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
	blockerPID := int32(tx.Conn().PgConn().PID())

	candidate := *before
	candidate.Spec.Size = v1.ProjectSizeLarge // refused once assigned
	done := make(chan struct{})
	var updateErr error
	go func() {
		defer close(done)
		updateErr = s.UpdateProjectSpec(ctx, &candidate)
	}()
	defer func() {
		cancel()
		_ = tx.Rollback(context.Background())
		<-done
	}()

	// Synchronize on PostgreSQL's actual lock wait, not a sleep or the query
	// text. Both reads that lock and writes must wait for this transaction.
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity
				WHERE datname = current_database()
				  AND $1::integer = ANY(pg_blocking_pids(pid))
			)`, blockerPID).Scan(&blocked)
		require.NoError(t, err)
		if blocked {
			break
		}
		select {
		case <-done:
			t.Fatalf("spec update returned before scheduling committed: %v", updateErr)
		case <-ctx.Done():
			t.Fatal("spec update never reached the scheduling transaction's row lock")
		case <-ticker.C:
		}
	}
	require.NoError(t, tx.Commit(ctx))
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("spec update did not finish after scheduling committed")
	}

	assert.ErrorIs(t, updateErr, store.ErrConflictState,
		"a spec update must recheck the committed Scheduled phase")
	after, err := s.GetProject(ctx, name)
	require.NoError(t, err)
	assert.Equal(t, before.Spec, after.Spec, "the refused update must preserve the spec")
	assert.Equal(t, before.SpecRevision, after.SpecRevision)
	assert.Equal(t, before.ResourceVersion+1, after.ResourceVersion,
		"only scheduling should have committed a write")
	assert.Equal(t, scheduled, after.Status, "the scheduler's assignment must survive")
}

// Applying a spec keeps the server's conditions, whatever status the request carries.
func TestUpdateProjectSpecPreservesStoredConditions(t *testing.T) {
	ctx := context.Background()
	s, _ := newE2EStore(t)
	at := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	phase := v1.Condition{
		Type: v1.ConditionTypePhase, Status: v1.ConditionTrue,
		Reason: "DeploymentFailed", Message: "the assigned workload failed",
		LastTransitionTime: at, LastHeartbeatTime: at,
	}
	backup := v1.Condition{
		Type: v1.ConditionTypeBackupActive, Status: v1.ConditionFalse,
		Reason: v1.ReasonNoAcceptedBackup, Message: "no accepted backup",
		LastTransitionTime: at,
	}

	for _, changed := range []bool{false, true} {
		for _, supplied := range []bool{false, true} {
			t.Run(fmt.Sprintf("specChanged=%t/clientConditions=%t", changed, supplied), func(t *testing.T) {
				name := fmt.Sprintf("apply-conditions-%t-%t", changed, supplied)
				created := createPending(t, s, name)
				require.NoError(t, s.UpdateProjectStatusWithRetry(ctx, name, func(status *v1.ProjectStatus) error {
					status.Phase = v1.ProjectPhaseFailed
					status.Conditions = []v1.Condition{phase, backup}
					return nil
				}))

				request := &v1.Project{ObjectMeta: v1.ObjectMeta{Name: name}, Spec: created.Spec}
				if changed {
					request.Spec.Services = []v1.ServiceDef{{Name: "web", Image: "nginx:1.28"}}
				}
				if supplied {
					request.Status.Conditions = []v1.Condition{{
						Type: v1.ConditionTypePhase, Status: v1.ConditionFalse,
						Reason: "ClientSupplied", Message: "a spec request cannot replace status",
					}}
				}
				require.NoError(t, s.UpdateProjectSpec(ctx, request))

				after, err := s.GetProject(ctx, name)
				require.NoError(t, err)
				assert.Subset(t, after.Status.Conditions, []v1.Condition{phase, backup})
				for _, condition := range after.Status.Conditions {
					assert.NotEqual(t, "ClientSupplied", condition.Reason)
				}
			})
		}
	}
}
