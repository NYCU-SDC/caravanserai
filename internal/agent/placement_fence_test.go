package agent

import (
	"context"
	"net/http"
	"testing"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/agent/docker"
	"NYCU-SDC/caravanserai/internal/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

// An agent that supports backups still refuses to place a Project whose assignment
// has moved since the poll.
func TestPlacementWithBackupSupportHonorsCurrentAssignment(t *testing.T) {
	tests := []struct {
		name          string
		change        func(*v1.Project)
		getStatus     int
		wantReconcile int
	}{
		{name: "assignment unchanged", wantReconcile: 1},
		{name: "assigned to another node", change: func(p *v1.Project) { p.Status.NodeRef = "other-node" }},
		{name: "new assignment generation", change: func(p *v1.Project) { p.Status.AssignmentGeneration++ }},
		{name: "deleted and recreated", change: func(p *v1.Project) { p.UID = "replacement-uid" }},
		{name: "terminating", change: func(p *v1.Project) { p.Status.Phase = v1.ProjectPhaseTerminating }},
		{name: "project no longer visible", getStatus: http.StatusNotFound},
		{name: "server cannot answer", getStatus: http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			observed := scheduledProject()
			current := scheduledProject()
			if tt.change != nil {
				tt.change(current)
			}
			gs, client := newGateServer(t, current)
			gs.getStatus = tt.getStatus
			runtime, reconciles := placementRuntime()
			routes := &recordingRoutes{}
			logger := zap.NewNop()

			// Normal startup returns non-nil backup support even without S3.
			// Its presence must not authorize starting an obsolete assignment.
			backups, err := NewBackupSupport(config.AgentConfig{
				NodeName: gateNode,
				DataRoot: t.TempDir(),
			}, client, runtime, routes, "test", logger)
			require.NoError(t, err)
			require.NotNil(t, backups)

			reconcileOne(t.Context(), client, runtime, routes, backups, observed, logger)

			assert.Equal(t, tt.wantReconcile, *reconciles,
				"containers may start only while this assignment is still current")
			gs.mu.Lock()
			defer gs.mu.Unlock()
			if tt.wantReconcile == 0 {
				assert.Empty(t, gs.updates, "a refused placement must leave the phase untouched")
				assert.Empty(t, gs.specApplied, "a refused placement must not report the spec as applied")
			} else {
				require.Len(t, gs.updates, 1)
				assert.Equal(t, v1.ProjectPhaseRunning, gs.updates[0].Phase)
			}
		})
	}
}

// The first start of a Project needs the assignment it was polled with to be current.
func TestInitialPlacementRequiresCurrentAssignment(t *testing.T) {
	tests := []struct {
		name      string
		change    func(*v1.Project)
		getStatus int
		wantStart bool
	}{
		{name: "unchanged assignment starts", wantStart: true},
		{name: "reassigned to another node", change: func(p *v1.Project) {
			p.Status.NodeRef = "other-node"
			p.Status.AssignmentGeneration = 2
		}},
		{name: "reassigned away and back", change: func(p *v1.Project) {
			p.Status.AssignmentGeneration = 3
		}},
		{name: "project recreated", change: func(p *v1.Project) {
			p.UID = "replacement-uid"
		}},
		{name: "assignment revoked", change: func(p *v1.Project) {
			p.Status.NodeRef = ""
			p.Status.Phase = v1.ProjectPhasePending
		}},
		{name: "project terminating", change: func(p *v1.Project) {
			p.Status.Phase = v1.ProjectPhaseTerminating
		}},
		{name: "project no longer accessible", getStatus: http.StatusNotFound},
		{name: "server cannot confirm assignment", getStatus: http.StatusInternalServerError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The poll observed the first assignment before any containers existed.
			observed := scheduledProject()
			observed.Status.AssignmentGeneration = 1
			current := scheduledProject()
			current.Status.AssignmentGeneration = 1
			if tt.change != nil {
				tt.change(current)
			}
			server, client := newGateServer(t, current)
			server.getStatus = tt.getStatus
			runtime, reconciles := placementRuntime()

			reconcileOne(t.Context(), client, runtime, &recordingRoutes{}, nil, observed, zap.NewNop())

			server.mu.Lock()
			defer server.mu.Unlock()
			if tt.wantStart {
				assert.Equal(t, 1, *reconciles, "a confirmed initial assignment should start")
				require.NotEmpty(t, server.updates)
				assert.Equal(t, v1.ProjectPhaseRunning, server.updates[len(server.updates)-1].Phase)
				return
			}
			assert.Zero(t, *reconciles, "an obsolete or unconfirmed first assignment must not create containers")
			assert.Empty(t, server.updates, "refusing stale placement must leave the project's phase unchanged")
		})
	}
}

// Completing a partially created Project needs a current assignment too.
func TestPartialPlacementRequiresCurrentAssignment(t *testing.T) {
	tests := []struct {
		name      string
		change    func(*v1.Project)
		getStatus int
		wantStart bool
	}{
		{name: "still assigned", wantStart: true},
		{name: "another node", change: func(p *v1.Project) { p.Status.NodeRef = "other-node" }},
		{name: "new generation", change: func(p *v1.Project) { p.Status.AssignmentGeneration++ }},
		{name: "recreated project", change: func(p *v1.Project) { p.UID = "uid-2" }},
		{name: "terminating", change: func(p *v1.Project) { p.Status.Phase = v1.ProjectPhaseTerminating }},
		{name: "assignment unavailable", getStatus: http.StatusNotFound},
		{name: "server error", getStatus: http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			observed := scheduledProject()
			observed.Spec.Services = append(observed.Spec.Services,
				v1.ServiceDef{Name: "worker", Image: "busybox:latest"})
			current := scheduledProject()
			current.Spec.Services = append([]v1.ServiceDef(nil), observed.Spec.Services...)
			if tt.change != nil {
				tt.change(current)
			}
			gs, client := newGateServer(t, current)
			gs.getStatus = tt.getStatus

			// One service has already started, but placement must still verify
			// the assignment before creating the missing service's container.
			rt, reconciles := placementRuntime()
			rt.inspectFn = func(context.Context, *v1.Project) ([]docker.ContainerState, error) {
				return []docker.ContainerState{
					{ServiceName: "web", ContainerID: "web-1", Status: "running"},
				}, nil
			}
			routes := &recordingRoutes{}

			reconcileOne(t.Context(), client, rt, routes, nil, observed, zap.NewNop())

			gs.mu.Lock()
			defer gs.mu.Unlock()
			if tt.wantStart {
				assert.Equal(t, 1, *reconciles, "a current assignment can finish placement")
				require.Len(t, gs.updates, 1)
				assert.Equal(t, v1.ProjectPhaseRunning, gs.updates[0].Phase)
				assert.Equal(t, []string{observed.Name}, routes.removedNames())
				return
			}
			assert.Zero(t, *reconciles, "partial placement must not start containers without a current assignment")
			assert.Empty(t, gs.updates, "refused placement must leave the phase unchanged")
			assert.Empty(t, routes.updatedNames(), "refused placement must not publish proxy routes")
			assert.Empty(t, routes.removedNames(), "refused placement must not remove proxy routes")
		})
	}
}

type placementTimeoutTransport func(*http.Request) (*http.Response, error)

func (f placementTimeoutTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// A timed-out assignment read starts nothing; the next tick tries again.
func TestPlacementSkipsTimedOutAssignmentReadAndRetries(t *testing.T) {
	gs, client := newGateServer(t, scheduledProject())
	rt, reconciles := placementRuntime()
	reads := 0

	// Inject the transport error synchronously: no timer or slow server is
	// needed to exercise a deadline exceeded while rechecking ownership.
	client.httpClient.Transport = placementTimeoutTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/guestbook" {
			reads++
			return nil, context.DeadlineExceeded
		}
		return http.DefaultTransport.RoundTrip(r)
	})

	reconcileOne(t.Context(), client, rt, &recordingRoutes{}, nil, scheduledProject(), zap.NewNop())

	require.Equal(t, 1, reads, "placement must recheck its assignment")
	assert.Zero(t, *reconciles, "an unanswered ownership check must not authorize creating containers")
	gs.mu.Lock()
	assert.Empty(t, gs.updates, "a timed-out read must leave the project phase untouched")
	gs.mu.Unlock()

	// Once the read succeeds, the same assignment can be placed next tick.
	client.httpClient.Transport = nil
	reconcileOne(t.Context(), client, rt, &recordingRoutes{}, nil, scheduledProject(), zap.NewNop())

	assert.Equal(t, 1, *reconciles, "placement must resume after ownership can be verified")
	gs.mu.Lock()
	defer gs.mu.Unlock()
	assert.Equal(t, 1, gs.gets)
	if assert.Len(t, gs.updates, 1) {
		assert.Equal(t, v1.ProjectPhaseRunning, gs.updates[0].Phase)
	}
}
