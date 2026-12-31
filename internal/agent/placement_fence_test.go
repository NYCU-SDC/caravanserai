package agent

import (
	"context"
	"net/http"
	"testing"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/agent/docker"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
)

// scheduledProject is gateProject before its first start: Scheduled on
// gateNode, generation 7.
func scheduledProject() *v1.Project {
	p := gateProject()
	p.Status.Phase = v1.ProjectPhaseScheduled
	return p
}

// placementRuntime has no containers yet and counts reconciles, the call that
// creates and starts them.
func placementRuntime() (*gateRuntime, *int) {
	rt := newGateRuntime()
	rt.inspectFn = func(context.Context, *v1.Project) ([]docker.ContainerState, error) {
		return nil, nil
	}
	reconciles := 0
	rt.reconcileFn = func(context.Context, *v1.Project) error {
		reconciles++
		return nil
	}
	return rt, &reconciles
}

// The ownership poll at the start of a tick and the containers being created
// at its end are separated by the cleanup pass. If the server takes the
// assignment back in between, the pass can settle the cleanup obligation
// before any container exists, and containers created afterwards from the
// poll's copy are never removed. Placement therefore re-reads the Project and
// creates nothing unless it is still this node's, in the same generation, and
// still Scheduled.
func TestPlacementRefusesAnAssignmentThatChangedSinceThePoll(t *testing.T) {
	tests := []struct {
		name   string
		change func(current *v1.Project)
	}{
		{name: "reassigned to another node", change: func(c *v1.Project) { c.Status.NodeRef = "other-node" }},
		{name: "reassigned away and back", change: func(c *v1.Project) { c.Status.AssignmentGeneration++ }},
		{name: "deleted and recreated", change: func(c *v1.Project) { c.UID = "uid-2" }},
		{name: "being deleted", change: func(c *v1.Project) { c.Status.Phase = v1.ProjectPhaseTerminating }},
		{name: "no longer assigned anywhere", change: func(c *v1.Project) {
			c.Status.NodeRef = ""
			c.Status.Phase = v1.ProjectPhasePending
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			current := scheduledProject()
			tt.change(current)
			gs, client := newGateServer(t, current)
			rt, reconciles := placementRuntime()

			reconcileOne(t.Context(), client, rt, &recordingRoutes{}, nil, scheduledProject(), zap.NewNop())

			assert.Zero(t, *reconciles, "no container may be created for an assignment that has moved")
			assert.Empty(t, gs.updates, "nor any phase reported for it")
			assert.Equal(t, 1, gs.gets, "the Project was read again before deciding")
		})
	}
}

// A Project the server will not return is not one to start: a Node is refused
// (404) a Project it no longer holds, and an unanswered read is no
// authorisation either. The next tick decides again.
func TestPlacementRefusesWhenTheProjectCannotBeReread(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusForbidden, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			gs, client := newGateServer(t, scheduledProject())
			gs.getStatus = status
			rt, reconciles := placementRuntime()

			reconcileOne(t.Context(), client, rt, &recordingRoutes{}, nil, scheduledProject(), zap.NewNop())

			assert.Zero(t, *reconciles)
			assert.Empty(t, gs.updates, "a failed read must not fail the Project")
		})
	}
}

func TestPlacementStartsAnAssignmentThatIsStillOurs(t *testing.T) {
	gs, client := newGateServer(t, scheduledProject())
	rt, reconciles := placementRuntime()

	reconcileOne(t.Context(), client, rt, &recordingRoutes{}, nil, scheduledProject(), zap.NewNop())

	assert.Equal(t, 1, *reconciles)
	assert.Equal(t, 1, gs.gets)
	if assert.NotEmpty(t, gs.updates) {
		assert.Equal(t, v1.ProjectPhaseRunning, gs.updates[len(gs.updates)-1].Phase)
	}
}

func TestCheckAssignmentFenceWantsThePhaseItIsGiven(t *testing.T) {
	scheduled := scheduledProject()
	assert.NoError(t, checkAssignmentFence(scheduled, scheduled, gateNode, v1.ProjectPhaseScheduled))
	assert.ErrorContains(t, checkAssignmentFence(scheduled, scheduled, gateNode, v1.ProjectPhaseRunning),
		"not Running")
	assert.NoError(t, checkRecoveryFence(gateProject(), gateProject(), gateNode), "recovery still wants Running")
}
