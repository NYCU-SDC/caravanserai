package controller

import (
	"context"
	"sync"
	"testing"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/store"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// fakeFailedProjectStore keeps Projects in memory and records the writes the
// controller makes.
type fakeFailedProjectStore struct {
	mu       sync.Mutex
	projects map[string]*ProjectSnapshot

	moves     []moveCall
	stops     []moveCall
	blocked   []string
	cleared   []string
	exhausted []string
	retries   []moveCall
	// retryCleared are the Projects whose retry request was dropped
	// without a retry.
	retryCleared []string

	// placed are the Projects each Node holds, for the capacity ledger.
	placed map[string][]*ProjectSnapshot

	// unconfirmed makes every move report that the workload is not confirmed
	// stopped, as the store does for a Failed Project without WorkloadStopped.
	unconfirmed bool
}

type moveCall struct {
	Name, FromNode, Message string
}

var _ FailedProjectStore = (*fakeFailedProjectStore)(nil)

func newFakeFailedProjectStore(ps ...*ProjectSnapshot) *fakeFailedProjectStore {
	f := &fakeFailedProjectStore{projects: map[string]*ProjectSnapshot{}}
	for _, p := range ps {
		f.projects[p.Name] = p
	}
	return f
}

func (f *fakeFailedProjectStore) ListProjectNamesByPhase(_ context.Context, phase v1.ProjectPhase) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var names []string
	for n, p := range f.projects {
		if p.Phase == phase {
			names = append(names, n)
		}
	}
	return names, nil
}

func (f *fakeFailedProjectStore) GetProjectSnapshot(_ context.Context, name string) (*ProjectSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.projects[name]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *p
	return &cp, nil
}

func (f *fakeFailedProjectStore) MoveFailedProject(_ context.Context, p *ProjectSnapshot, message string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.projects[p.Name]; !ok {
		return false, store.ErrNotFound
	}
	f.moves = append(f.moves, moveCall{p.Name, p.NodeRef, message})
	return !f.unconfirmed, nil
}

func (f *fakeFailedProjectStore) RequestFailedProjectStop(_ context.Context, p *ProjectSnapshot, message string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.projects[p.Name]; !ok {
		return store.ErrNotFound
	}
	f.stops = append(f.stops, moveCall{p.Name, p.NodeRef, message})
	return nil
}

func (f *fakeFailedProjectStore) SetRescheduleBlocked(_ context.Context, p *ProjectSnapshot, message string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blocked = append(f.blocked, message)
	return nil
}

func (f *fakeFailedProjectStore) RetryFailedProjectInPlace(_ context.Context, p *ProjectSnapshot, message string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	stored, ok := f.projects[p.Name]
	if !ok {
		return store.ErrNotFound
	}
	f.retries = append(f.retries, moveCall{p.Name, p.NodeRef, message})
	stored.Phase = v1.ProjectPhaseScheduled
	stored.RetryRequestedAt = nil
	return nil
}

func (f *fakeFailedProjectStore) ClearFailedProjectRetry(_ context.Context, p *ProjectSnapshot) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	stored, ok := f.projects[p.Name]
	if !ok {
		return store.ErrNotFound
	}
	f.retryCleared = append(f.retryCleared, p.Name)
	stored.RetryRequestedAt = nil
	return nil
}

func (f *fakeFailedProjectStore) ListProjectsByNodeRef(_ context.Context, node string, _ []v1.ProjectPhase) ([]*ProjectSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.placed[node], nil
}

func (f *fakeFailedProjectStore) ClearFailedNodes(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleared = append(f.cleared, name)
	return nil
}

func (f *fakeFailedProjectStore) SetRescheduleExhausted(_ context.Context, name, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exhausted = append(f.exhausted, name)
	return nil
}

var t0 = time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)

// failedProject is a Project reported Failed with reason on node at t0.
func failedProject(reason, node string, failedNodes ...string) *ProjectSnapshot {
	return &ProjectSnapshot{
		Name: "app", Phase: v1.ProjectPhaseFailed, NodeRef: node, FailedNodes: failedNodes,
		Conditions: []ConditionSnapshot{{Type: v1.ConditionTypePhase, Reason: reason, LastTransitionTime: t0}},
	}
}

func runningProject(since time.Time, failedNodes ...string) *ProjectSnapshot {
	return &ProjectSnapshot{
		Name: "app", Phase: v1.ProjectPhaseRunning, NodeRef: "node-b", FailedNodes: failedNodes,
		Conditions: []ConditionSnapshot{{Type: v1.ConditionTypePhase, Reason: phaseReasonRunning, LastTransitionTime: since}},
	}
}

// stoppedProject is a Failed Project whose Agent has reported it stopped.
func stoppedProject(reason, node string, failedNodes ...string) *ProjectSnapshot {
	p := failedProject(reason, node, failedNodes...)
	p.StopRequested = true
	p.WorkloadStopped = true
	return p
}

// reconcileAt runs one Reconcile of "app" with the clock set to t0 + after,
// with three roomy Nodes ready.
func reconcileAt(t *testing.T, st *fakeFailedProjectStore, after time.Duration) Result {
	t.Helper()
	return reconcileOn(t, st, newFakeSchedulerNodeStore("node-a", "node-b", "node-c"), after)
}

// reconcileOn is reconcileAt with the given ready Nodes.
func reconcileOn(t *testing.T, st *fakeFailedProjectStore, nodes SchedulerNodeStore, after time.Duration) Result {
	t.Helper()
	clock := &fakeClock{Time: t0.Add(after)}
	ctrl := NewFailedProjectReschedulerController(zap.NewNop(), st, nodes, nil, WithClock(clock))
	res, err := ctrl.Reconcile(context.Background(), "app")
	require.NoError(t, err)
	return res
}

func TestFailedProjectRescheduler_MoveTiming(t *testing.T) {
	tests := []struct {
		name     string
		project  *ProjectSnapshot
		after    time.Duration
		wantMove bool
		wantWait bool
	}{
		{name: "first move waits out one minute", project: failedProject("ContainerExited", "node-a"), after: 59 * time.Second, wantWait: true},
		{name: "first move happens after one minute", project: failedProject("ContainerExited", "node-a"), after: time.Minute, wantMove: true},
		{name: "second move waits out five minutes", project: failedProject("ContainerExited", "node-b", "node-a"), after: 4*time.Minute + 59*time.Second, wantWait: true},
		{name: "second move happens after five minutes", project: failedProject("ContainerExited", "node-b", "node-a"), after: 5 * time.Minute, wantMove: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newFakeFailedProjectStore(tt.project)
			res := reconcileAt(t, st, tt.after)
			assert.Equal(t, tt.wantWait, res.Requeue, "a project still in backoff is checked again")
			assert.Empty(t, st.moves, "nothing is moved before its agent has stopped it")
			if tt.wantMove {
				require.Len(t, st.stops, 1, "once the backoff is over, the agent is asked to stop it")
				assert.Equal(t, tt.project.NodeRef, st.stops[0].FromNode, "the node asked is the one it failed on")
				assert.Contains(t, st.stops[0].Message, tt.project.NodeRef)
			} else {
				assert.Empty(t, st.stops)
			}
		})
	}
}

func TestFailedProjectRescheduler_Reasons(t *testing.T) {
	tests := []struct {
		reason   string
		wantMove bool
	}{
		{"LocalRestartExhausted", true},
		{"ContainerRestartStuck", true},
		{"InspectError", true},
		{"ReconcileError", true},
		{"ContainerExited", true},
		{"ContainerCrashed", true},
		{"RemoveError", false},
		{"SecretNotFound", false},
		{"SecretKeyNotFound", false},
		{"RestoreError", false},
		{"ContainerUnhealthy", false},
		{"ContainerMissing", false},
		{"SomethingAddedLater", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.reason, func(t *testing.T) {
			st := newFakeFailedProjectStore(failedProject(tt.reason, "node-a"))
			res := reconcileAt(t, st, time.Hour)
			assert.False(t, res.Requeue)
			assert.Equal(t, tt.wantMove, len(st.stops) == 1, "only a reason a new node may fix gets the project stopped")
			assert.Empty(t, st.moves)
			assert.Empty(t, st.exhausted)
		})
	}
}

func TestFailedProjectRescheduler_Exhausted(t *testing.T) {
	t.Run("out of moves raises the alert and does not move", func(t *testing.T) {
		st := newFakeFailedProjectStore(failedProject("LocalRestartExhausted", "node-c", "node-a", "node-b"))
		res := reconcileAt(t, st, 24*time.Hour)
		assert.False(t, res.Requeue)
		assert.Empty(t, st.moves)
		assert.Empty(t, st.stops, "a project with no move left is never stopped: what still runs of it keeps running")
		assert.Equal(t, []string{"app"}, st.exhausted)
	})

	t.Run("the alert is raised once", func(t *testing.T) {
		p := failedProject("LocalRestartExhausted", "node-c", "node-a", "node-b")
		p.Conditions = append(p.Conditions, ConditionSnapshot{Type: v1.ConditionTypeRescheduleExhausted})
		st := newFakeFailedProjectStore(p)
		reconcileAt(t, st, 24*time.Hour)
		reconcileAt(t, st, 48*time.Hour)
		assert.Empty(t, st.exhausted, "a project already marked exhausted is not announced again")
		assert.Empty(t, st.moves)
	})

	t.Run("a reason that is not moved is not announced as exhausted either", func(t *testing.T) {
		st := newFakeFailedProjectStore(failedProject("SecretNotFound", "node-c", "node-a", "node-b"))
		reconcileAt(t, st, 24*time.Hour)
		assert.Empty(t, st.exhausted)
	})
}

func TestFailedProjectRescheduler_Stability(t *testing.T) {
	tests := []struct {
		name      string
		project   *ProjectSnapshot
		after     time.Duration
		wantClear bool
	}{
		{name: "not yet stable", project: runningProject(t0, "node-a"), after: 3*time.Hour - time.Second},
		{name: "stable after three hours clears the history", project: runningProject(t0, "node-a"), after: 3 * time.Hour, wantClear: true},
		{name: "a project that never moved has nothing to clear", project: runningProject(t0), after: 10 * time.Hour},
		{
			name: "without the time it began running it is not judged stable",
			project: func() *ProjectSnapshot {
				p := runningProject(t0, "node-a")
				p.Conditions[0].Reason = "RescheduledAfterFailure"
				return p
			}(),
			after: 10 * time.Hour,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newFakeFailedProjectStore(tt.project)
			res := reconcileAt(t, st, tt.after)
			assert.False(t, res.Requeue)
			assert.Equal(t, tt.wantClear, len(st.cleared) == 1)
			assert.Empty(t, st.moves)
		})
	}
}

func TestFailedProjectRescheduler_NoOps(t *testing.T) {
	t.Run("project not found", func(t *testing.T) {
		st := newFakeFailedProjectStore()
		res := reconcileAt(t, st, time.Hour)
		assert.False(t, res.Requeue)
	})

	t.Run("pending, scheduled and terminating projects are left alone", func(t *testing.T) {
		for _, phase := range []v1.ProjectPhase{v1.ProjectPhasePending, v1.ProjectPhaseScheduled, v1.ProjectPhaseTerminating} {
			p := failedProject("ContainerExited", "node-a")
			p.Phase = phase
			st := newFakeFailedProjectStore(p)
			reconcileAt(t, st, time.Hour)
			assert.Empty(t, st.moves, "phase %s", phase)
		}
	})

	t.Run("a failed project with no node has nothing to move off", func(t *testing.T) {
		st := newFakeFailedProjectStore(failedProject("ContainerExited", ""))
		reconcileAt(t, st, time.Hour)
		assert.Empty(t, st.moves)
	})

	t.Run("failed with no phase condition is left alone", func(t *testing.T) {
		p := failedProject("ContainerExited", "node-a")
		p.Conditions = nil
		st := newFakeFailedProjectStore(p)
		reconcileAt(t, st, time.Hour)
		assert.Empty(t, st.moves)
	})
}

func TestRescheduleBudget(t *testing.T) {
	assert.Equal(t, 2, maxReschedules, "the retry cap is two moves")
	assert.Equal(t, []time.Duration{time.Minute, 5 * time.Minute}, rescheduleBackoff[:])
	assert.Equal(t, 3*time.Hour, rescheduleStableAfter)
}

func TestFailedProjectRescheduler_Resync(t *testing.T) {
	st := newFakeFailedProjectStore(
		failedProject("ContainerExited", "node-a"),
		&ProjectSnapshot{Name: "up", Phase: v1.ProjectPhaseRunning},
		&ProjectSnapshot{Name: "waiting", Phase: v1.ProjectPhasePending},
	)
	ctrl := NewFailedProjectReschedulerController(zap.NewNop(), st, newFakeSchedulerNodeStore(), nil)

	var got []string
	ctrl.resync(context.Background(), zap.NewNop(), func(n string) { got = append(got, n) })
	assert.ElementsMatch(t, []string{"app", "up"}, got, "Failed and Running projects are watched, Pending ones are not")
}

// A move the store refuses for want of stop evidence is not an error and not a
// spent move: the controller neither fails the reconcile nor raises the
// exhaustion alert, and the next resync simply asks again.
func TestFailedProjectRescheduler_UnconfirmedStopIsNotAMove(t *testing.T) {
	st := newFakeFailedProjectStore(stoppedProject("LocalRestartExhausted", "node-a"))
	st.unconfirmed = true

	res := reconcileAt(t, st, 2*time.Minute)

	assert.False(t, res.Requeue)
	require.Len(t, st.moves, 1, "the move is attempted")
	assert.Empty(t, st.exhausted)
}

// The move itself happens only once the Agent has reported the Project
// stopped, and then without looking at capacity again.
func TestFailedProjectRescheduler_MovesOnceStopped(t *testing.T) {
	st := newFakeFailedProjectStore(stoppedProject("ContainerExited", "node-a"))

	reconcileOn(t, st, newFakeSchedulerNodeStore("node-a"), time.Minute)

	require.Len(t, st.moves, 1)
	assert.Equal(t, "node-a", st.moves[0].FromNode)
	assert.Empty(t, st.stops, "it is not asked to stop again")
	assert.Empty(t, st.blocked)
}

// Asked and not yet stopped: nothing to do but wait for the Agent.
func TestFailedProjectRescheduler_WaitsForTheAgent(t *testing.T) {
	p := failedProject("ContainerExited", "node-a")
	p.StopRequested = true
	st := newFakeFailedProjectStore(p)

	reconcileAt(t, st, time.Hour)

	assert.Empty(t, st.stops)
	assert.Empty(t, st.moves)
	assert.Empty(t, st.blocked)
}

// With nowhere else to go, the Project is not stopped. Before this check the
// Agent stopped it anyway and it sat Pending for good, with nothing running.
func TestFailedProjectRescheduler_NowhereToGo(t *testing.T) {
	small := v1.ResourceList{"cpu": "1", "memory": "2Gi"}
	tests := []struct {
		name    string
		project *ProjectSnapshot
		nodes   SchedulerNodeStore
		placed  map[string][]*ProjectSnapshot
		reject  string
	}{
		{
			name:    "the only node is the one it failed on",
			project: failedProject("LocalRestartExhausted", "node-a"),
			nodes:   newFakeSchedulerNodeStore("node-a"),
		},
		{
			name: "the other node is full",
			project: func() *ProjectSnapshot {
				p := failedProject("LocalRestartExhausted", "node-a")
				p.Size = v1.ProjectSizeMedium
				return p
			}(),
			nodes: newFakeSchedulerNodeStoreOf(
				ReadyNode{Name: "node-a", Allocatable: small},
				ReadyNode{Name: "node-b", Allocatable: small},
			),
			placed: map[string][]*ProjectSnapshot{"node-b": {{Name: "other", Size: v1.ProjectSizeSmall}}},
			reject: "lacks cpu",
		},
		{
			name: "the other node is one it already failed on",
			project: func() *ProjectSnapshot {
				p := failedProject("LocalRestartExhausted", "node-a", "node-b")
				p.ExcludedNodes = []string{"node-b"}
				return p
			}(),
			nodes:  newFakeSchedulerNodeStore("node-a", "node-b"),
			reject: `node "node-b"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newFakeFailedProjectStore(tt.project)
			st.placed = tt.placed

			reconcileOn(t, st, tt.nodes, time.Hour)

			assert.Empty(t, st.stops, "nothing is stopped for a move that cannot happen")
			assert.Empty(t, st.moves)
			require.Len(t, st.blocked, 1, "it says why it is not moved")
			assert.Contains(t, st.blocked[0], `node "node-a"`)
			if tt.reject != "" {
				assert.Contains(t, st.blocked[0], tt.reject)
			}
		})
	}
}

// Room on another Node is all it takes; the one it failed on is never it.
func TestFailedProjectRescheduler_StopsWhenAnotherNodeFits(t *testing.T) {
	p := failedProject("LocalRestartExhausted", "node-a")
	p.Size = v1.ProjectSizeMedium
	st := newFakeFailedProjectStore(p)
	st.placed = map[string][]*ProjectSnapshot{"node-b": {{Name: "other", Size: v1.ProjectSizeSmall}}}
	nodes := newFakeSchedulerNodeStoreOf(
		ReadyNode{Name: "node-a", Allocatable: v1.ResourceList{"cpu": "8", "memory": "16Gi"}},
		ReadyNode{Name: "node-b", Allocatable: v1.ResourceList{"cpu": "2", "memory": "4Gi"}},
	)

	reconcileOn(t, st, nodes, time.Hour)

	require.Len(t, st.stops, 1)
	assert.Empty(t, st.blocked)
}

// reappliedProject is failedProject applied again at t0 + after.
func reappliedProject(reason, node string, after time.Duration) *ProjectSnapshot {
	p := failedProject(reason, node)
	at := t0.Add(after)
	p.RetryRequestedAt = &at
	return p
}

// Applied again, a Failed Project is tried on its own Node first, whatever
// it failed of: a cause the operator fixed is seldom the Node's.
func TestFailedProjectRescheduler_RetriesInPlaceWhenAppliedAgain(t *testing.T) {
	for _, reason := range []string{"LocalRestartExhausted", "ContainerUnhealthy", "SecretNotFound"} {
		t.Run(reason, func(t *testing.T) {
			st := newFakeFailedProjectStore(reappliedProject(reason, "node-a", time.Minute))

			reconcileAt(t, st, time.Hour)

			require.Len(t, st.retries, 1)
			assert.Equal(t, "node-a", st.retries[0].FromNode)
			assert.Contains(t, st.retries[0].Message, reason)
			assert.Empty(t, st.stops, "nothing is stopped: it is not being moved")
			assert.Empty(t, st.moves)
			assert.Empty(t, st.blocked)
		})
	}
}

// A request from before the current failure was answered already; only the
// usual Tier-2 handling applies.
func TestFailedProjectRescheduler_StaleRetryRequestIsIgnored(t *testing.T) {
	st := newFakeFailedProjectStore(reappliedProject("LocalRestartExhausted", "node-a", -time.Minute))

	reconcileAt(t, st, time.Hour)

	assert.Empty(t, st.retries)
	assert.Len(t, st.stops, 1)
}

// Applied again while the Agent has been asked to stop it, or has: the move
// goes on, and the request is dropped.
func TestFailedProjectRescheduler_RetryDoesNotUndoAMoveUnderWay(t *testing.T) {
	for name, stopped := range map[string]bool{"stop requested": false, "workload stopped": true} {
		t.Run(name, func(t *testing.T) {
			p := reappliedProject("LocalRestartExhausted", "node-a", time.Minute)
			p.StopRequested = true
			p.WorkloadStopped = stopped
			st := newFakeFailedProjectStore(p)

			reconcileAt(t, st, time.Hour)

			assert.Empty(t, st.retries)
			assert.Equal(t, []string{"app"}, st.retryCleared)

			reconcileAt(t, st, time.Hour)
			if stopped {
				assert.Len(t, st.moves, 1, "the stopped Project is moved")
			} else {
				assert.Empty(t, st.moves, "still waiting for the Agent")
			}
			assert.Empty(t, st.retries)
		})
	}
}

// Its Node has no room left for it: a Failed Project does not count against
// its Node, so something else may have taken the room.
func TestFailedProjectRescheduler_RetryNeedsRoomOnItsNode(t *testing.T) {
	small := v1.ResourceList{"cpu": "1", "memory": "2Gi"}
	nodes := func() SchedulerNodeStore {
		return newFakeSchedulerNodeStoreOf(
			ReadyNode{Name: "node-a", Allocatable: small},
			ReadyNode{Name: "node-b", Allocatable: v1.ResourceList{"cpu": "8", "memory": "16Gi"}},
		)
	}
	full := map[string][]*ProjectSnapshot{"node-a": {{Name: "other", Size: v1.ProjectSizeSmall}}}

	t.Run("a reason Tier-2 handles is moved as before", func(t *testing.T) {
		p := reappliedProject("LocalRestartExhausted", "node-a", time.Minute)
		p.Size = v1.ProjectSizeMedium
		st := newFakeFailedProjectStore(p)
		st.placed = full

		res := reconcileOn(t, st, nodes(), time.Hour)
		assert.True(t, res.Requeue)
		assert.Empty(t, st.retries)
		assert.Equal(t, []string{"app"}, st.retryCleared)

		reconcileOn(t, st, nodes(), time.Hour)
		require.Len(t, st.stops, 1, "Tier-2 asks for the stop to move it to node-b")
	})

	t.Run("any other reason stays Failed and says why", func(t *testing.T) {
		p := reappliedProject("ContainerUnhealthy", "node-a", time.Minute)
		p.Size = v1.ProjectSizeMedium
		st := newFakeFailedProjectStore(p)
		st.placed = full

		reconcileOn(t, st, nodes(), time.Hour)

		assert.Empty(t, st.retries)
		assert.Empty(t, st.stops)
		require.Len(t, st.blocked, 1)
		assert.Contains(t, st.blocked[0], `node "node-a" cannot take it back`)
		assert.Contains(t, st.blocked[0], "lacks cpu")
	})

	t.Run("its node is not ready", func(t *testing.T) {
		st := newFakeFailedProjectStore(reappliedProject("ContainerUnhealthy", "node-a", time.Minute))

		reconcileOn(t, st, newFakeSchedulerNodeStore("node-b"), time.Hour)

		assert.Empty(t, st.retries)
		require.Len(t, st.blocked, 1)
		assert.Contains(t, st.blocked[0], "not Ready or is cordoned")
	})
}
