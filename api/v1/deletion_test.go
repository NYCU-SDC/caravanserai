package v1

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrepareProjectDeletion(t *testing.T) {
	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	for _, writer := range []PhaseWriter{WriterDeleteAPI, WriterGC} {
		for _, phase := range []ProjectPhase{ProjectPhasePending, ProjectPhaseScheduled, ProjectPhaseRunning, ProjectPhaseFailed, ProjectPhaseTerminating, ProjectPhaseTerminated} {
			t.Run(string(writer)+"/"+string(phase), func(t *testing.T) {
				p := &Project{ObjectMeta: ObjectMeta{Name: "demo", UID: "uid-1"}, Status: ProjectStatus{Phase: phase, NodeRef: "node-a", AssignmentGeneration: 3, AssignmentHistory: AssignmentHistoryKnown, Conditions: []Condition{{Type: ConditionTypeMaintenance, Status: ConditionTrue, Reason: "Backup"}}}}
				before := p.Status
				deleted, err := PrepareProjectDeletion(p, writer, now)
				require.NoError(t, err)
				assert.False(t, deleted)
				if phase == ProjectPhaseTerminating || phase == ProjectPhaseTerminated {
					assert.Equal(t, before, p.Status)
					return
				}
				assert.Equal(t, ProjectPhaseTerminating, p.Status.Phase)
				assert.Equal(t, "node-a", p.Status.NodeRef)
				obligation := p.Status.Recovery.FindObligation(AssignmentIdentity{ProjectUID: "uid-1", NodeName: "node-a", AssignmentGeneration: 3})
				require.NotNil(t, obligation)
				assert.Equal(t, ReleaseByDeletion, obligation.ReleaseAuthorization)
				require.Len(t, p.Status.Conditions, 2)
				assert.Equal(t, before.Conditions[0], p.Status.Conditions[0])
				reason := "DeletionRequested"
				if writer == WriterGC {
					reason = "Expired"
				}
				assert.Equal(t, reason, p.Status.Conditions[1].Reason)
				assert.Equal(t, now, p.Status.Conditions[1].LastTransitionTime)
			})
		}
		for _, phase := range []ProjectPhase{ProjectPhasePending, ProjectPhaseFailed} {
			p := &Project{Status: InitialProjectStatus()}
			p.Status.Phase = phase
			deleted, err := PrepareProjectDeletion(p, writer, now)
			require.NoError(t, err)
			assert.True(t, deleted)
		}
		p := &Project{Status: ProjectStatus{Phase: ProjectPhasePending, AssignmentHistory: AssignmentHistoryUnknown}}
		deleted, err := PrepareProjectDeletion(p, writer, now)
		require.NoError(t, err)
		assert.False(t, deleted)
		assert.Equal(t, ProjectPhaseTerminating, p.Status.Phase)
	}
	p := &Project{Status: InitialProjectStatus()}
	_, err := PrepareProjectDeletion(p, WriterAgent, now)
	require.Error(t, err)
	assert.Equal(t, ProjectPhasePending, p.Status.Phase)
}
