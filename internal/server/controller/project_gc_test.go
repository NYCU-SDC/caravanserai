package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/event"
	"NYCU-SDC/caravanserai/internal/store"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type gcStore struct {
	p                          *v1.Project
	projects                   []*v1.Project
	getErr, listErr, deleteErr error
	requests                   int
	writer                     v1.PhaseWriter
	before                     func(*v1.Project)
	onList                     func()
}

func (s *gcStore) GetProject(context.Context, string) (*v1.Project, error) { return s.p, s.getErr }
func (s *gcStore) ListProjects(context.Context) ([]*v1.Project, error) {
	if s.onList != nil {
		s.onList()
	}
	return s.projects, s.listErr
}
func (s *gcStore) RequestProjectDeletion(_ context.Context, name, uid string, writer v1.PhaseWriter, at time.Time, condition func(*v1.Project) bool) (bool, error) {
	s.requests++
	s.writer = writer
	if s.deleteErr != nil {
		return false, s.deleteErr
	}
	if s.before != nil {
		s.before(s.p)
	}
	requireCondition := condition != nil
	if !requireCondition {
		panic("GC omitted its locked-row precondition")
	}
	if !condition(s.p) {
		return false, nil
	}
	return v1.PrepareProjectDeletion(s.p, writer, at)
}

func TestProjectGCReconcile(t *testing.T) {
	clock := newFakeClock()
	past := clock.Now().Add(-time.Second)
	future := clock.Now().Add(time.Hour)
	now := clock.Now()
	for _, scenario := range []string{"expired", "boundary", "future", "no expiry", "terminating", "terminated", "missing", "read error", "write error", "replaced", "removed", "extended before lock", "cleared before lock"} {
		t.Run(scenario, func(t *testing.T) {
			p := &v1.Project{ObjectMeta: v1.ObjectMeta{Name: "demo", UID: "uid-1"}, Spec: v1.ProjectSpec{ExpireAt: &past}, Status: v1.ProjectStatus{Phase: v1.ProjectPhaseRunning, NodeRef: "node-a", AssignmentGeneration: 1}}
			s := &gcStore{p: p}
			wantRequests := 0
			wantErr := false
			switch scenario {
			case "expired":
				wantRequests = 1
			case "boundary":
				p.Spec.ExpireAt = &now
				wantRequests = 1
			case "future":
				p.Spec.ExpireAt = &future
			case "no expiry":
				p.Spec.ExpireAt = nil
			case "terminating":
				p.Status.Phase = v1.ProjectPhaseTerminating
			case "terminated":
				p.Status.Phase = v1.ProjectPhaseTerminated
			case "missing":
				s.getErr = store.ErrNotFound
			case "read error":
				s.getErr = errors.New("database unavailable")
				wantErr = true
			case "write error":
				s.deleteErr = errors.New("write unavailable")
				wantErr = true
				wantRequests = 1
			case "replaced":
				s.deleteErr = store.ErrStaleAssignment
				wantRequests = 1
			case "removed":
				s.deleteErr = store.ErrNotFound
				wantRequests = 1
			case "extended before lock":
				s.before = func(p *v1.Project) { p.Spec.ExpireAt = &future }
				wantRequests = 1
			case "cleared before lock":
				s.before = func(p *v1.Project) { p.Spec.ExpireAt = nil }
				wantRequests = 1
			}
			c := NewProjectGCController(zap.NewNop(), s, nil, WithClock(clock))
			assert.Equal(t, "project-gc", c.Name())
			assert.Equal(t, 30*time.Second, c.seedInterval)
			_, err := c.Reconcile(context.Background(), "demo")
			if wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, wantRequests, s.requests)
			if wantRequests > 0 {
				assert.Equal(t, v1.WriterGC, s.writer)
			}
			if scenario == "expired" || scenario == "boundary" {
				assert.Equal(t, v1.ProjectPhaseTerminating, p.Status.Phase)
			}
			if scenario == "extended before lock" || scenario == "cleared before lock" {
				assert.Equal(t, v1.ProjectPhaseRunning, p.Status.Phase)
			}
		})
	}
}

func TestProjectGCStartupAndPeriodicSeed(t *testing.T) {
	clock := newFakeClock()
	past := clock.Now().Add(-time.Second)
	future := clock.Now().Add(time.Second)
	s := &gcStore{projects: []*v1.Project{
		{ObjectMeta: v1.ObjectMeta{Name: "expired"}, Spec: v1.ProjectSpec{ExpireAt: &past}},
		{ObjectMeta: v1.ObjectMeta{Name: "future"}, Spec: v1.ProjectSpec{ExpireAt: &future}},
		{ObjectMeta: v1.ObjectMeta{Name: "persistent"}},
	}}
	c := NewProjectGCController(zap.NewNop(), s, nil, WithClock(clock), WithSeedInterval(time.Millisecond))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var names []string
	c.Seed(ctx, func(name string) {
		names = append(names, name)
		if len(names) == 2 {
			cancel()
		}
	})
	assert.Equal(t, []string{"expired", "expired"}, names, "startup and resync both recover work without events")
	s.listErr = errors.New("list unavailable")
	c.resyncExpired(context.Background(), func(string) { t.Fatal("a failed list must not enqueue fabricated work") })
}

func TestProjectGCEventSeed(t *testing.T) {
	ready := make(chan struct{}, 1)
	s := &gcStore{onList: func() {
		select {
		case ready <- struct{}{}:
		default:
		}
	}}
	bus := event.New(zap.NewNop(), 8)
	c := NewProjectGCController(zap.NewNop(), s, bus, WithSeedInterval(time.Hour))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	names := make(chan string, 2)
	done := make(chan struct{})
	go func() { c.Seed(ctx, func(name string) { names <- name }); close(done) }()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("seed did not start")
	}
	bus.Publish(event.TopicProjectCreated, "created")
	bus.Publish(event.TopicProjectUpdated, "renewed")
	got := make([]string, 0, 2)
	for range 2 {
		select {
		case name := <-names:
			got = append(got, name)
		case <-ctx.Done():
			t.Fatal("event did not reach seed")
		}
	}
	cancel()
	<-done
	assert.ElementsMatch(t, []string{"created", "renewed"}, got)
}
