//go:build e2e

package adapter_test

import (
	"context"
	"strings"
	"testing"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/server/adapter"
	"NYCU-SDC/caravanserai/internal/server/controller"
	"NYCU-SDC/caravanserai/internal/store"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// With grace-expired release off, an accepted backup does not release a running
// Project; only evidence that the workload stopped does (ADR-0024).
func TestBackupDoesNotAuthorizeReleaseWithGraceDisabled(t *testing.T) {
	ctx := context.Background()
	s := newSuite(t).Store

	for _, kind := range []string{"committed", "completion"} {
		t.Run(kind, func(t *testing.T) {
			const backupID = "20261017T030000Z-0000000a"
			observedAt := time.Date(2026, time.October, 17, 3, 0, 0, 0, time.UTC)
			project := &v1.Project{
				ObjectMeta: v1.ObjectMeta{Name: "backup-no-release-" + kind},
				Spec: v1.ProjectSpec{
					Services: []v1.ServiceDef{{Name: "db", Image: "postgres:16",
						VolumeMounts: []v1.VolumeMount{{Name: "data", MountPath: "/var/lib/postgresql/data"}}}},
					Volumes: []v1.VolumeDef{{Name: "data", Type: v1.VolumeTypeManaged}},
					Backup:  &v1.ProjectBackupConfig{Interval: "24h"},
					Overlap: v1.OverlapAllow,
				},
				Status: v1.ProjectStatus{Phase: v1.ProjectPhasePending},
			}
			if kind == "completion" {
				project.Spec.Services[0].Image = v1.PostgresDifferentialImage
				project.Spec.Services[0].VolumeMounts[0].MountPath = v1.PostgresDifferentialDataPath
				project.Spec.Backup.Items = []v1.BackupItem{{Volume: "data", Strategy: v1.BackupStrategyPostgresDifferential}}
			}
			require.NoError(t, s.CreateProject(ctx, project))

			projects := adapter.NewProjectStoreAdapter(s).WithGraceExpiredRelease(false)
			require.NoError(t, projects.SetProjectScheduled(ctx, project.Name, project.UID, "node-a"))
			require.NoError(t, s.UpdateProjectStatusWithRetry(ctx, project.Name, func(status *v1.ProjectStatus) error {
				status.Phase = v1.ProjectPhaseRunning
				return nil
			}))
			assigned, err := s.GetProject(ctx, project.Name)
			require.NoError(t, err)
			ref := store.AssignmentRef{UID: assigned.UID, NodeRef: assigned.Status.NodeRef, Generation: assigned.Status.AssignmentGeneration}
			if kind == "committed" {
				require.NoError(t, s.RecordCommittedBackup(ctx, project.Name, ref, backupID, observedAt))
			} else {
				require.NoError(t, s.RecordBackupCompletion(ctx, project.Name, ref, v1.BackupCompletion{
					BackupID: backupID, AcceptedAt: observedAt,
					ManifestKey: v1.BackupManifestKey(assigned.UID, backupID),
					Items: []v1.BackupCompletionItem{{Volume: "data", Stanza: v1.StanzaName(assigned.UID, "data"),
						Label: "20261017-030000F", Type: "full"}},
				}))
			}
			snapshot := &controller.ProjectSnapshot{
				Name: assigned.Name, UID: assigned.UID, Phase: assigned.Status.Phase,
				NodeRef: assigned.Status.NodeRef, AssignmentGeneration: assigned.Status.AssignmentGeneration,
			}

			released, err := projects.ReleaseAssignment(ctx, snapshot)
			require.NoError(t, err)
			require.False(t, released, "an accepted backup must not enable grace-expired release")
			blocked, err := s.GetProject(ctx, project.Name)
			require.NoError(t, err)
			assert.Equal(t, v1.ProjectPhaseRunning, blocked.Status.Phase)
			assert.Equal(t, ref.NodeRef, blocked.Status.NodeRef)
			assert.Equal(t, ref.Generation, blocked.Status.AssignmentGeneration)
			if blocked.Status.Recovery != nil {
				assert.Empty(t, blocked.Status.Recovery.CleanupObligations)
			}
			conditionFound := false
			for _, condition := range blocked.Status.Conditions {
				if condition.Type == v1.ConditionTypeTakeoverRequired {
					conditionFound = true
					assert.Equal(t, v1.ConditionTrue, condition.Status)
					assert.Equal(t, "WorkloadStopUnconfirmed", condition.Reason)
				}
			}
			assert.True(t, conditionFound, "a blocked release must request takeover authorization")

			// Real stop evidence still authorizes release with the flag off.
			require.NoError(t, s.RecordWorkloadStopped(ctx, project.Name, ref, observedAt))
			released, err = projects.ReleaseAssignment(ctx, snapshot)
			require.NoError(t, err)
			require.True(t, released)
			after, err := s.GetProject(ctx, project.Name)
			require.NoError(t, err)
			assert.Equal(t, v1.ProjectPhasePending, after.Status.Phase)
			assert.Empty(t, after.Status.NodeRef)
			require.Len(t, after.Status.Recovery.CleanupObligations, 1)
			assert.Equal(t, v1.ReleaseByWorkloadStopped, after.Status.Recovery.CleanupObligations[0].ReleaseAuthorization)
		})
	}
}

// A backup does not override overlap: Forbid.
func TestManagedBackupDoesNotOverrideOverlapForbid(t *testing.T) {
	ctx := context.Background()
	s := newSuite(t).Store
	var err error

	p := &v1.Project{
		ObjectMeta: v1.ObjectMeta{Name: "managed-backup-overlap-forbid"},
		Spec: v1.ProjectSpec{
			Services: []v1.ServiceDef{{
				Name: "web", Image: "nginx:alpine",
				VolumeMounts: []v1.VolumeMount{{Name: "data", MountPath: "/data"}},
			}},
			Volumes: []v1.VolumeDef{{Name: "data", Type: v1.VolumeTypeManaged}},
			Backup:  &v1.ProjectBackupConfig{Interval: "1h"},
			Overlap: v1.OverlapForbid,
		},
		Status: v1.InitialProjectStatus(),
	}
	require.NoError(t, s.CreateProject(ctx, p))

	projects := adapter.NewProjectStoreAdapter(s).WithGraceExpiredRelease(true)
	require.NoError(t, projects.SetProjectScheduled(ctx, p.Name, p.ObjectMeta.UID, "node-a"))
	p, err = s.GetProject(ctx, p.Name)
	require.NoError(t, err)
	ref := store.AssignmentRef{
		UID: p.ObjectMeta.UID, NodeRef: p.Status.NodeRef, Generation: p.Status.AssignmentGeneration,
	}
	require.NoError(t, s.ReportProjectStatusFenced(ctx, p.Name, ref, func(st *v1.ProjectStatus) error {
		st.Phase = v1.ProjectPhaseRunning
		return nil
	}))
	at := time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC)
	const backupID = "20261101T000000Z-00000001"
	require.NoError(t, s.RecordCommittedBackup(ctx, p.Name, ref, backupID, at))
	p, err = s.GetProject(ctx, p.Name)
	require.NoError(t, err)
	require.True(t, p.Spec.HasManagedVolume())
	require.False(t, p.Spec.BackupDisabled())
	require.Equal(t, backupID, p.Status.Recovery.CommittedBackupID())
	snap := &controller.ProjectSnapshot{
		Name: p.Name, UID: ref.UID, Phase: p.Status.Phase,
		NodeRef: ref.NodeRef, AssignmentGeneration: ref.Generation,
	}

	// A restorable backup does not prove that the old workload stopped.
	// Repeated grace-period decisions must preserve its ownership fence.
	for attempt := 0; attempt < 2; attempt++ {
		released, err := projects.ReleaseAssignment(ctx, snap)
		require.NoError(t, err)
		require.False(t, released, "a backup must not authorize overlapping workloads")
		got, err := s.GetProject(ctx, p.Name)
		require.NoError(t, err)
		assert.Equal(t, v1.ProjectPhaseRunning, got.Status.Phase)
		assert.Equal(t, ref.NodeRef, got.Status.NodeRef)
		assert.Equal(t, ref.Generation, got.Status.AssignmentGeneration)
		require.NotNil(t, got.Status.Recovery)
		assert.Empty(t, got.Status.Recovery.CleanupObligations)
		var blocked *v1.Condition
		for i := range got.Status.Conditions {
			if got.Status.Conditions[i].Type == v1.ConditionTypeTakeoverRequired {
				blocked = &got.Status.Conditions[i]
			}
		}
		require.NotNil(t, blocked)
		assert.Equal(t, v1.ConditionTrue, blocked.Status)
		assert.Equal(t, "WorkloadStopUnconfirmed", blocked.Reason)
		assert.Contains(t, blocked.Message, "spec.overlap is Forbid")
	}

	// Matching stop evidence makes the same assignment safe to release.
	require.NoError(t, s.RecordWorkloadStopped(ctx, p.Name, ref, at.Add(time.Minute)))
	released, err := projects.ReleaseAssignment(ctx, snap)
	require.NoError(t, err)
	require.True(t, released)
	got, err := s.GetProject(ctx, p.Name)
	require.NoError(t, err)
	assert.Equal(t, v1.ProjectPhasePending, got.Status.Phase)
	assert.Empty(t, got.Status.NodeRef)
	assert.Equal(t, ref.Generation, got.Status.AssignmentGeneration)
	require.Len(t, got.Status.Recovery.CleanupObligations, 1)
	obligation := got.Status.Recovery.CleanupObligations[0]
	assert.Equal(t, v1.ReleaseByWorkloadStopped, obligation.ReleaseAuthorization)
	assert.True(t, obligation.ManagedDataOwed)
}

// A Managed Project that is only Scheduled still needs a backup before grace expiry
// can release it.
func TestScheduledManagedProjectRequiresBackupForGraceRelease(t *testing.T) {
	ctx := context.Background()
	s := newSuite(t).Store

	p := &v1.Project{
		ObjectMeta: v1.ObjectMeta{Name: "scheduled-no-backup"},
		Spec: v1.ProjectSpec{
			Services: []v1.ServiceDef{{
				Name: "web", Image: "nginx:alpine",
				VolumeMounts: []v1.VolumeMount{{Name: "data", MountPath: "/data"}},
			}},
			Volumes: []v1.VolumeDef{{Name: "data", Type: v1.VolumeTypeManaged}},
			Backup:  &v1.ProjectBackupConfig{Interval: "24h"},
		},
		Status: v1.ProjectStatus{Phase: v1.ProjectPhasePending},
	}
	require.NoError(t, s.CreateProject(ctx, p))

	projects := adapter.NewProjectStoreAdapter(s).WithGraceExpiredRelease(true)
	require.NoError(t, projects.SetProjectScheduled(ctx, p.Name, p.UID, "lost-node"))
	before, err := s.GetProject(ctx, p.Name)
	require.NoError(t, err)
	require.Equal(t, v1.ProjectPhaseScheduled, before.Status.Phase)
	require.True(t, before.Spec.HasManagedVolume())
	require.False(t, before.Spec.BackupDisabled())
	require.Empty(t, before.Status.Recovery.CommittedBackupID())
	require.Nil(t, before.Status.Backup.LastCompletion())

	// Scheduled describes the server's assignment, not proof that the Agent
	// never started or that the Managed data has a recoverable backup.
	released, err := projects.ReleaseAssignment(ctx, &controller.ProjectSnapshot{
		Name:                 before.Name,
		UID:                  before.UID,
		Phase:                before.Status.Phase,
		NodeRef:              before.Status.NodeRef,
		AssignmentGeneration: before.Status.AssignmentGeneration,
	})
	require.NoError(t, err)
	assert.False(t, released, "a Scheduled phase cannot substitute for a backup or workload-stopped evidence")

	after, err := s.GetProject(ctx, p.Name)
	require.NoError(t, err)
	assert.Equal(t, v1.ProjectPhaseScheduled, after.Status.Phase)
	assert.Equal(t, before.Status.NodeRef, after.Status.NodeRef)
	assert.Equal(t, before.Status.AssignmentGeneration, after.Status.AssignmentGeneration)
	assert.Empty(t, after.Status.Recovery.NodesOwingCleanup(), "a refused release creates no cleanup obligation")
	for _, condition := range after.Status.Conditions {
		if condition.Type == v1.ConditionTypeTakeoverRequired {
			assert.Equal(t, v1.ConditionTrue, condition.Status)
			assert.Equal(t, "WorkloadStopUnconfirmed", condition.Reason)
			return
		}
	}
	t.Fatal("the retained assignment must explain that takeover authorization is required")
}

// A backup stanza without a completed backup is not enough to release a Project.
func TestGraceExpiredReleaseRequiresCompletedBackup(t *testing.T) {
	ctx := context.Background()
	s := newSuite(t).Store
	var err error

	p := &v1.Project{
		ObjectMeta: v1.ObjectMeta{Name: "stanza-without-completion"},
		Spec: v1.ProjectSpec{
			Services: []v1.ServiceDef{{
				Name: "db", Image: v1.PostgresDifferentialImage,
				VolumeMounts: []v1.VolumeMount{{Name: "pgdata", MountPath: v1.PostgresDifferentialDataPath}},
			}},
			Volumes: []v1.VolumeDef{{Name: "pgdata", Type: v1.VolumeTypeManaged}},
			Backup: &v1.ProjectBackupConfig{
				Interval: "24h",
				Items:    []v1.BackupItem{{Volume: "pgdata", Strategy: v1.BackupStrategyPostgresDifferential}},
			},
		},
		Status: v1.ProjectStatus{Phase: v1.ProjectPhasePending},
	}
	require.NoError(t, s.CreateProject(ctx, p))
	projects := adapter.NewProjectStoreAdapter(s).WithGraceExpiredRelease(true)
	require.NoError(t, projects.SetProjectScheduled(ctx, p.Name, p.UID, "node-a"))
	p, err = s.GetProject(ctx, p.Name)
	require.NoError(t, err)
	ref := store.AssignmentRef{UID: p.UID, NodeRef: p.Status.NodeRef, Generation: p.Status.AssignmentGeneration}
	require.NoError(t, s.ReportProjectStatusFenced(ctx, p.Name, ref, func(status *v1.ProjectStatus) error {
		status.Phase = v1.ProjectPhaseRunning
		return nil
	}))

	// Creating a stanza inventories a backup destination, but has not yet
	// produced a backup that could protect the Managed volume on another node.
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, s.RecordStanza(ctx, p.Name, ref, "pgdata", at))
	p, err = s.GetProject(ctx, p.Name)
	require.NoError(t, err)
	require.NotNil(t, p.Status.Backup)
	require.Len(t, p.Status.Backup.Stanzas, 1)
	require.Nil(t, p.Status.Backup.LastCompletion())
	require.Empty(t, p.Status.Recovery.CommittedBackupID())
	snapshot := &controller.ProjectSnapshot{
		Name: p.Name, UID: p.UID, Phase: p.Status.Phase,
		NodeRef: ref.NodeRef, AssignmentGeneration: ref.Generation,
	}

	released, err := projects.ReleaseAssignment(ctx, snapshot)
	require.NoError(t, err)
	require.False(t, released, "stanza inventory alone must not authorize a grace-expired release")
	got, err := s.GetProject(ctx, p.Name)
	require.NoError(t, err)
	assert.Equal(t, v1.ProjectPhaseRunning, got.Status.Phase)
	assert.Equal(t, ref.NodeRef, got.Status.NodeRef)
	assert.Equal(t, ref.Generation, got.Status.AssignmentGeneration)
	assert.Equal(t, p.Status.Backup, got.Status.Backup)
	if got.Status.Recovery != nil {
		assert.Empty(t, got.Status.Recovery.CleanupObligations)
	}
	var takeover *v1.Condition
	for i := range got.Status.Conditions {
		if got.Status.Conditions[i].Type == v1.ConditionTypeTakeoverRequired {
			takeover = &got.Status.Conditions[i]
		}
	}
	require.NotNil(t, takeover)
	assert.Equal(t, v1.ConditionTrue, takeover.Status)
	assert.Equal(t, "WorkloadStopUnconfirmed", takeover.Reason)

	// A real accepted completion, in contrast, permits the grace-expired release.
	backupID := "20260101T000000Z-aaaaaaaa"
	require.NoError(t, s.RecordBackupCompletion(ctx, p.Name, ref, v1.BackupCompletion{
		BackupID: backupID, AcceptedAt: at, ManifestKey: v1.BackupManifestKey(p.UID, backupID),
		Items: []v1.BackupCompletionItem{{
			Volume: "pgdata", Stanza: v1.StanzaName(p.UID, "pgdata"), Label: "20260101-000000F", Type: "full",
		}},
	}))
	released, err = projects.ReleaseAssignment(ctx, snapshot)
	require.NoError(t, err)
	require.True(t, released)
	got, err = s.GetProject(ctx, p.Name)
	require.NoError(t, err)
	assert.Equal(t, v1.ProjectPhasePending, got.Status.Phase)
	assert.Empty(t, got.Status.NodeRef)
	require.Len(t, got.Status.Recovery.CleanupObligations, 1)
	assert.Equal(t, v1.ReleaseByGraceExpired, got.Status.Recovery.CleanupObligations[0].ReleaseAuthorization)
}

// Asking for a takeover keeps the condition that explains the current phase.
func TestTakeoverRequiredPreservesPhaseCondition(t *testing.T) {
	ctx := context.Background()
	s := newSuite(t).Store
	projects := adapter.NewProjectStoreAdapter(s)

	for _, phase := range []v1.ProjectPhase{v1.ProjectPhaseScheduled, v1.ProjectPhaseRunning} {
		t.Run(string(phase), func(t *testing.T) {
			name := "takeover-preserves-phase-" + strings.ToLower(string(phase))
			p := &v1.Project{
				ObjectMeta: v1.ObjectMeta{Name: name},
				Spec: v1.ProjectSpec{
					Services: []v1.ServiceDef{{Name: "web", Image: "nginx:alpine"}},
				},
				Status: v1.ProjectStatus{Phase: v1.ProjectPhasePending},
			}
			require.NoError(t, s.CreateProject(ctx, p))
			require.NoError(t, projects.SetProjectScheduled(ctx, name, p.UID, "node-a"))
			if phase == v1.ProjectPhaseRunning {
				require.NoError(t, s.UpdateProjectStatusForUID(ctx, name, p.UID, func(status *v1.ProjectStatus) error {
					status.Phase = v1.ProjectPhaseRunning
					status.Conditions = v1.UpsertCondition(status.Conditions, v1.Condition{
						Type:               v1.ConditionTypePhase,
						Status:             v1.ConditionTrue,
						Reason:             "AgentReady",
						Message:            "All services are running",
						LastTransitionTime: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
					}, true)
					return nil
				}))
			}

			before, err := s.GetProject(ctx, name)
			require.NoError(t, err)
			var wantPhase v1.Condition
			for _, c := range before.Status.Conditions {
				if c.Type == v1.ConditionTypePhase {
					wantPhase = c
				}
			}
			require.Equal(t, v1.ConditionTypePhase, wantPhase.Type)
			snapshot := &controller.ProjectSnapshot{
				Name:                 name,
				UID:                  before.UID,
				Phase:                before.Status.Phase,
				NodeRef:              before.Status.NodeRef,
				AssignmentGeneration: before.Status.AssignmentGeneration,
			}

			// Neither stop evidence nor an operator override authorizes a
			// release. Repeated reconciliation must preserve the phase record.
			for attempt := 0; attempt < 2; attempt++ {
				released, err := projects.ReleaseAssignment(ctx, snapshot)
				require.NoError(t, err)
				require.False(t, released)
				got, err := s.GetProject(ctx, name)
				require.NoError(t, err)
				assert.Equal(t, before.Status.Phase, got.Status.Phase)
				assert.Equal(t, before.Status.NodeRef, got.Status.NodeRef)
				assert.Equal(t, before.Status.AssignmentGeneration, got.Status.AssignmentGeneration)
				assert.Contains(t, got.Status.Conditions, wantPhase,
					"a refused release must preserve the complete Phase condition")
				var takeover *v1.Condition
				for i := range got.Status.Conditions {
					if got.Status.Conditions[i].Type == v1.ConditionTypeTakeoverRequired {
						takeover = &got.Status.Conditions[i]
					}
				}
				require.NotNil(t, takeover)
				assert.Equal(t, v1.ConditionTrue, takeover.Status)
				assert.Equal(t, "WorkloadStopUnconfirmed", takeover.Reason)
			}
		})
	}
}

// A release that retries after a lost race sees that backups were just disabled.
func TestReleaseAssignmentRereadsBackupDisabledOnRetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	s := newSuite(t).Store
	var err error
	pool := shared.pool

	p := &v1.Project{
		ObjectMeta: v1.ObjectMeta{Name: "backup-disable-retry"},
		Spec: v1.ProjectSpec{
			Services: []v1.ServiceDef{{Name: "db", Image: "postgres:16",
				VolumeMounts: []v1.VolumeMount{{Name: "data", MountPath: "/data"}}}},
			Volumes: []v1.VolumeDef{{Name: "data", Type: v1.VolumeTypeManaged}},
			Backup:  &v1.ProjectBackupConfig{Interval: "24h"},
		},
		Status: v1.InitialProjectStatus(),
	}
	require.NoError(t, s.CreateProject(ctx, p))
	projects := adapter.NewProjectStoreAdapter(s).WithGraceExpiredRelease(true)
	require.NoError(t, projects.SetProjectScheduled(ctx, p.Name, p.UID, "node-a"))
	require.NoError(t, s.UpdateProjectStatusForUID(ctx, p.Name, p.UID, func(status *v1.ProjectStatus) error {
		status.Phase = v1.ProjectPhaseRunning
		status.EnsureRecovery().CommittedBackup = &v1.CommittedBackup{
			BackupID: "20261108T000000Z-aaaaaaaa",
			Assignment: v1.AssignmentIdentity{
				ProjectUID: p.UID, NodeName: status.NodeRef, AssignmentGeneration: status.AssignmentGeneration,
			},
			CommittedAt: time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC),
		}
		return nil
	}))
	p, err = s.GetProject(ctx, p.Name)
	require.NoError(t, err)
	require.True(t, p.Spec.HasManagedVolume())
	require.False(t, p.Spec.BackupDisabled())
	require.Nil(t, p.Status.Recovery.WorkloadStopped)

	// Stage a spec update but keep it uncommitted. Ordinary reads still see
	// enabled backups; the release's status UPDATE must wait for this row lock.
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	var blockerPID int32
	require.NoError(t, tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&blockerPID))
	tag, err := tx.Exec(ctx, `
		UPDATE resources
		SET spec = jsonb_set(spec, '{backup}', '{"disabled":true}'::jsonb),
		    spec_revision = spec_revision + 1, resource_version = resource_version + 1
		WHERE kind = 'Project' AND namespace = $1 AND name = $2 AND uid = $3`,
		p.Namespace, p.Name, p.UID)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())

	type result struct {
		released bool
		err      error
	}
	done := make(chan result, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		released, err := projects.ReleaseAssignment(ctx, &controller.ProjectSnapshot{
			Name: p.Name, UID: p.UID, Phase: p.Status.Phase,
			NodeRef: p.Status.NodeRef, AssignmentGeneration: p.Status.AssignmentGeneration,
		})
		done <- result{released: released, err: err}
	}()
	defer func() {
		cancel()
		_ = tx.Rollback(context.Background())
		<-finished
	}()

	// Observe the lock wait instead of sleeping and hoping the reads happened.
	// Committing now makes the first CAS lose its version race, forcing a retry.
	require.Eventually(t, func() bool {
		var blocked bool
		err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity
				WHERE $1::int = ANY(pg_blocking_pids(pid))
			)`, blockerPID).Scan(&blocked)
		return err == nil && blocked
	}, 10*time.Second, 10*time.Millisecond, "release never reached its status write")
	require.NoError(t, tx.Commit(ctx))

	var got result
	select {
	case got = <-done:
	case <-ctx.Done():
		t.Fatal("release did not finish after the spec update committed")
	}
	require.NoError(t, got.err)
	assert.False(t, got.released, "a retry must respect the newly disabled backup policy")
	stored, err := s.GetProject(ctx, p.Name)
	require.NoError(t, err)
	assert.True(t, stored.Spec.BackupDisabled())
	assert.Equal(t, v1.ProjectPhaseRunning, stored.Status.Phase)
	assert.Equal(t, p.Status.NodeRef, stored.Status.NodeRef)
	assert.Equal(t, p.Status.AssignmentGeneration, stored.Status.AssignmentGeneration)
	assert.Equal(t, p.Status.Recovery.CommittedBackupID(), stored.Status.Recovery.CommittedBackupID())
	assert.Empty(t, stored.Status.Recovery.CleanupObligations)
	var takeover *v1.Condition
	for i := range stored.Status.Conditions {
		if stored.Status.Conditions[i].Type == v1.ConditionTypeTakeoverRequired {
			takeover = &stored.Status.Conditions[i]
		}
	}
	require.NotNil(t, takeover, "the retained assignment must request an operator decision")
	assert.Equal(t, v1.ConditionTrue, takeover.Status)
	assert.Equal(t, "WorkloadStopUnconfirmed", takeover.Reason)
}
