package authz

import (
	"context"
	"fmt"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/server/auth"
)

// ciRoutes is every route a CI token may call (ADR-0038). The handlers check
// that the Project belongs to the token's ProjectGroup, on the object they then
// act on: a check here would read the Project separately, and another one could
// take its name in between.
var ciRoutes = map[string]bool{
	"POST /api/v1/projects":          true,
	"GET /api/v1/projects":           true,
	"GET /api/v1/projects/{name}":    true,
	"PUT /api/v1/projects/{name}":    true,
	"DELETE /api/v1/projects/{name}": true,
}

// CheckCIProject returns nil unless the caller is a CI token and p, a stored
// Project, is outside its ProjectGroup.
func CheckCIProject(ctx context.Context, p *v1.Project) error {
	caller, ok := auth.FromContext(ctx)
	if !ok || caller.Kind != v1.APITokenKindCI {
		return nil
	}
	// An ungrouped Project has an empty groupRef, which must not match a token
	// whose Group is somehow empty too.
	if caller.ProjectGroup == "" || p.Spec.GroupRef != caller.ProjectGroup {
		return fmt.Errorf("%w: %s may act only on Projects of ProjectGroup %q; %q is not one", ErrForbidden, caller, caller.ProjectGroup, p.Name)
	}
	return nil
}

// CheckCIManifest returns nil unless the caller is a CI token and may not
// deploy p: it names another Group, or it takes a value from a Secret. Whoever
// chooses the image can print what the container is given, so a Secret
// reference would let a leaked CI token read every Secret in the namespace.
func CheckCIManifest(ctx context.Context, p *v1.Project) error {
	if err := CheckCIProject(ctx, p); err != nil {
		return err
	}
	caller, ok := auth.FromContext(ctx)
	if !ok || caller.Kind != v1.APITokenKindCI {
		return nil
	}
	for _, svc := range p.Spec.Services {
		for _, env := range svc.Env {
			if env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil {
				return fmt.Errorf("%w: %s may not deploy a Project that uses a Secret (service %q, env %q)", ErrForbidden, caller, svc.Name, env.Name)
			}
		}
	}
	return nil
}

// CheckCIForceDelete returns nil unless the caller is a CI token: a forced
// delete drops the record and can leave containers running unseen.
func CheckCIForceDelete(ctx context.Context) error {
	if caller, ok := auth.FromContext(ctx); ok && caller.Kind == v1.APITokenKindCI {
		return fmt.Errorf("%w: %s may not force-delete", ErrForbidden, caller)
	}
	return nil
}
