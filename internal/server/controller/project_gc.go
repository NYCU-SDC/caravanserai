package controller

import (
	"context"
	"errors"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/event"
	"NYCU-SDC/caravanserai/internal/store"

	"go.uber.org/zap"
)

const projectGCResyncInterval = 30 * time.Second

// GCProjectStore exposes only reads and conditional normal deletion.
type GCProjectStore interface {
	GetProject(context.Context, string) (*v1.Project, error)
	ListProjects(context.Context) ([]*v1.Project, error)
	RequestProjectDeletion(context.Context, string, string, v1.PhaseWriter, time.Time, func(*v1.Project) bool) (bool, error)
}

// ProjectGCController expires Projects without bypassing Agent cleanup.
type ProjectGCController struct {
	logger       *zap.Logger
	projects     GCProjectStore
	bus          *event.Bus
	clock        Clock
	seedInterval time.Duration
}

func NewProjectGCController(logger *zap.Logger, projects GCProjectStore, bus *event.Bus, opts ...Option) *ProjectGCController {
	o := applyOptions(opts)
	interval := o.seedInterval
	if interval == 0 {
		interval = projectGCResyncInterval
	}
	return &ProjectGCController{logger: logger, projects: projects, bus: bus, clock: o.clock, seedInterval: interval}
}

func (c *ProjectGCController) Name() string { return "project-gc" }

func expiredProject(p *v1.Project, now time.Time) bool {
	return p.Spec.ExpireAt != nil && !p.Spec.ExpireAt.After(now) && p.Status.Phase != v1.ProjectPhaseTerminating && p.Status.Phase != v1.ProjectPhaseTerminated
}

func (c *ProjectGCController) Reconcile(ctx context.Context, name string) (Result, error) {
	p, err := c.projects.GetProject(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return Result{}, nil
	}
	if err != nil {
		return Result{}, err
	}
	now := c.clock.Now().UTC()
	if !expiredProject(p, now) {
		return Result{}, nil
	}
	_, err = c.projects.RequestProjectDeletion(ctx, name, p.UID, v1.WriterGC, now, func(locked *v1.Project) bool { return expiredProject(locked, now) })
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrStaleAssignment) {
		return Result{}, nil
	}
	return Result{}, err
}

// Seed scans immediately after startup and every interval, including Projects
// created before GC was enabled. Events bring new or updated expirations back
// sooner; the scan also covers deadlines and dropped events after a restart.
func (c *ProjectGCController) Seed(ctx context.Context, enqueue func(string)) {
	var created, updated event.Handler
	if c.bus != nil {
		created = c.bus.Subscribe(event.TopicProjectCreated)
		updated = c.bus.Subscribe(event.TopicProjectUpdated)
	}
	tick := time.NewTicker(c.seedInterval)
	defer tick.Stop()
	c.resyncExpired(ctx, enqueue)
	for {
		select {
		case <-ctx.Done():
			return
		case e, ok := <-created:
			if !ok {
				created = nil
				continue
			}
			enqueue(e.Name)
		case e, ok := <-updated:
			if !ok {
				updated = nil
				continue
			}
			enqueue(e.Name)
		case <-tick.C:
			c.resyncExpired(ctx, enqueue)
		}
	}
}

func (c *ProjectGCController) resyncExpired(ctx context.Context, enqueue func(string)) {
	projects, err := c.projects.ListProjects(ctx)
	if err != nil {
		c.logger.Error("GC seed: failed to list projects", zap.Error(err))
		return
	}
	now := c.clock.Now()
	for _, p := range projects {
		if expiredProject(p, now) {
			enqueue(p.Name)
		}
	}
}
