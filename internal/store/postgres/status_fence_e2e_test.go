//go:build e2e

package postgres_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/event"
	"NYCU-SDC/caravanserai/internal/server/adapter"
	"NYCU-SDC/caravanserai/internal/store"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A fenced report that loses a version race retries on fresh status and keeps the
// other writer's change; one that keeps losing returns an error.
func TestReportProjectStatusFencedVersionConflict(t *testing.T) {
	ctx := context.Background()
	s, _ := newE2EStore(t)

	for _, tc := range []struct {
		name          string
		conflictEvery bool
		wantMutations int
		wantPhase     v1.ProjectPhase
		wantWrites    int64
	}{
		{"retry-commits-on-fresh-status", false, 2, v1.ProjectPhaseFailed, 2},
		{"exhausted-retries-return-conflict", true, 3, v1.ProjectPhaseRunning, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "fenced-conflict-" + tc.name
			p := createRunning(t, s, name, "node-a", 1)
			t.Cleanup(func() { require.NoError(t, s.DeleteProject(ctx, name)) })
			ref := store.AssignmentRef{UID: p.UID, NodeRef: p.Status.NodeRef, Generation: p.Status.AssignmentGeneration}
			mutations := 0
			lastReason := ""

			err := s.ReportProjectStatusFenced(ctx, name, ref, func(status *v1.ProjectStatus) error {
				mutations++
				if mutations == 1 || tc.conflictEvery {
					// This commits after the report's snapshot read and before its
					// swap, forcing a version conflict without timing or goroutines.
					lastReason = fmt.Sprintf("ConcurrentWrite%d", mutations)
					require.NoError(t, s.PatchProjectCondition(ctx, name, v1.Condition{
						Type:   v1.ConditionTypeMaintenance,
						Status: v1.ConditionTrue,
						Reason: lastReason,
					}))
				}
				status.Phase = v1.ProjectPhaseFailed
				return nil
			})

			if tc.conflictEvery {
				assert.ErrorIs(t, err, store.ErrVersionConflict, "an uncommitted report must not return success")
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tc.wantMutations, mutations)
			after, err := s.GetProject(ctx, name)
			require.NoError(t, err)
			assert.Equal(t, tc.wantPhase, after.Status.Phase)
			assert.Equal(t, p.ResourceVersion+tc.wantWrites, after.ResourceVersion)
			assert.Equal(t, p.UID, after.UID)
			assert.Equal(t, ref.NodeRef, after.Status.NodeRef)
			assert.Equal(t, ref.Generation, after.Status.AssignmentGeneration)
			assert.Contains(t, after.Status.Conditions, v1.Condition{
				Type:   v1.ConditionTypeMaintenance,
				Status: v1.ConditionTrue,
				Reason: lastReason,
			}, "a retry must preserve the other writer's condition")
		})
	}
}

// A fenced report is not accepted by a same-named Project that happens to have the
// same resource version.
func TestFencedStatusReportRejectsRecreatedProjectAtSameVersion(t *testing.T) {
	ctx := context.Background()
	s, bus := newE2EStore(t)

	const name = "fenced-status-recreated"
	old := createRunning(t, s, name, "node-a", 1)
	t.Cleanup(func() { require.NoError(t, s.DeleteProject(ctx, name)) })
	ref := store.AssignmentRef{
		UID:        old.ObjectMeta.UID,
		NodeRef:    old.Status.NodeRef,
		Generation: old.Status.AssignmentGeneration,
	}
	events := bus.Subscribe(event.TopicProjectUpdated)
	var replacement *v1.Project
	mutations := 0

	err := s.ReportProjectStatusFenced(ctx, name, ref, func(status *v1.ProjectStatus) error {
		mutations++
		require.Equal(t, 1, mutations, "a stale assignment must not be retried")
		// This callback runs after the store reads the fenced snapshot, but
		// before it swaps the status. Recreate synchronously to fix the
		// ordering without goroutines, sleeps, or scheduler assumptions.
		require.NoError(t, s.DeleteProject(ctx, name))
		replacement = createRunning(t, s, name, "node-a", 1)
		require.NotEqual(t, old.ObjectMeta.UID, replacement.ObjectMeta.UID)
		require.Equal(t, old.ObjectMeta.ResourceVersion, replacement.ObjectMeta.ResourceVersion,
			"the replacement must have the same version to expose a version-only swap")
		drain(events)
		status.Phase = v1.ProjectPhaseFailed
		return nil
	})

	assert.ErrorIs(t, err, store.ErrStaleAssignment,
		"a report for the deleted lifetime must not be accepted by its same-name successor")
	require.Equal(t, 1, mutations)
	require.NotNil(t, replacement)
	after, err := s.GetProject(ctx, name)
	require.NoError(t, err)
	assert.Equal(t, replacement.ObjectMeta, after.ObjectMeta, "a rejected report must not update metadata")
	assert.Equal(t, replacement.Status, after.Status, "a rejected report must not overwrite the replacement's status")
	assert.Zero(t, drain(events), "a rejected report must not publish a status update")
}

// A spec-applied report for a deleted Project is not recorded on its same-named successor.
func TestSpecAppliedRejectsPreviousProjectUID(t *testing.T) {
	ctx := context.Background()
	s, bus := newE2EStore(t)

	const name = "spec-applied-uid-recreated"
	previous := createRunning(t, s, name, "node-a", 1)
	t.Cleanup(func() {
		require.NoError(t, s.DeleteProject(ctx, name))
	})
	staleRef := store.AssignmentRef{
		UID: previous.UID, NodeRef: previous.Status.NodeRef,
		Generation: previous.Status.AssignmentGeneration,
	}
	require.NoError(t, s.DeleteProject(ctx, name))
	current := createRunning(t, s, name, "node-a", 1)
	require.NotEqual(t, previous.UID, current.UID)
	require.Equal(t, previous.Status.NodeRef, current.Status.NodeRef)
	require.Equal(t, previous.Status.AssignmentGeneration, current.Status.AssignmentGeneration)
	require.Equal(t, previous.SpecRevision, current.SpecRevision)
	require.Zero(t, current.Status.ObservedSpecRevision)
	updates := bus.Subscribe(event.TopicProjectUpdated)
	report := store.SpecAppliedReport{
		Revision: current.SpecRevision,
		Applied:  true,
		At:       time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
	}

	// Matching node, generation, and revision cannot authorise an old lifetime.
	err := s.RecordSpecApplied(ctx, name, staleRef, report)
	assert.ErrorIs(t, err, store.ErrStaleAssignment)
	after, err := s.GetProject(ctx, name)
	require.NoError(t, err)
	assert.Equal(t, current.ObjectMeta, after.ObjectMeta, "a stale report must not write metadata")
	assert.Equal(t, current.Status, after.Status, "a stale report must not mark the new lifetime's spec applied")
	assert.Zero(t, drain(updates), "a refused report must not publish an update")

	// The identical report is valid when the caller supplies the current UID.
	currentRef := staleRef
	currentRef.UID = current.UID
	require.NoError(t, s.RecordSpecApplied(ctx, name, currentRef, report))
	applied, err := s.GetProject(ctx, name)
	require.NoError(t, err)
	assert.Equal(t, current.SpecRevision, applied.Status.ObservedSpecRevision)
	assert.Equal(t, current.ResourceVersion+1, applied.ResourceVersion)
	assert.Equal(t, 1, drain(updates))
	var specApplied *v1.Condition
	for i := range applied.Status.Conditions {
		if applied.Status.Conditions[i].Type == v1.ConditionTypeSpecApplied {
			specApplied = &applied.Status.Conditions[i]
		}
	}
	require.NotNil(t, specApplied)
	assert.Equal(t, v1.ConditionTrue, specApplied.Status)
	assert.Equal(t, v1.ReasonSpecApplied, specApplied.Reason)
}

// A scheduling decision for a deleted Project is not written on its same-named successor.
func TestSchedulingBlockedRejectsRecreatedProjectUID(t *testing.T) {
	ctx := context.Background()
	s, _ := newE2EStore(t)

	const name = "scheduling-block-uid-recreated"
	previous := createPending(t, s, name)
	t.Cleanup(func() { require.NoError(t, s.DeleteProject(ctx, name)) })
	require.NoError(t, s.DeleteProject(ctx, name))
	current := createPending(t, s, name)
	require.NotEqual(t, previous.ObjectMeta.UID, current.ObjectMeta.UID)
	require.Equal(t, v1.ProjectPhasePending, current.Status.Phase)

	projects := adapter.NewProjectStoreAdapter(s)
	// A report for the replacement's own lifetime must still be accepted.
	require.NoError(t, projects.SetSchedulingBlocked(ctx, name, current.ObjectMeta.UID,
		"NoSuitableNode", "current project needs more memory"))
	before, err := s.GetProject(ctx, name)
	require.NoError(t, err)
	var blocked *v1.Condition
	for i := range before.Status.Conditions {
		if before.Status.Conditions[i].Type == v1.ConditionTypeSchedulingBlocked {
			blocked = &before.Status.Conditions[i]
		}
	}
	require.NotNil(t, blocked)
	require.Equal(t, "NoSuitableNode", blocked.Reason)
	require.Equal(t, "current project needs more memory", blocked.Message)

	// The old scheduler decision arrives after the same name was recreated.
	err = projects.SetSchedulingBlocked(ctx, name, previous.ObjectMeta.UID,
		"NoReadyNodes", "old project saw no ready nodes")
	assert.ErrorIs(t, err, store.ErrStaleAssignment)
	after, err := s.GetProject(ctx, name)
	require.NoError(t, err)
	assert.Equal(t, before.ObjectMeta.UID, after.ObjectMeta.UID)
	assert.Equal(t, before.ObjectMeta.ResourceVersion, after.ObjectMeta.ResourceVersion,
		"a stale scheduling report must not write to the replacement")
	assert.Equal(t, before.Status, after.Status,
		"a stale scheduling report must preserve the replacement's own explanation")
}
