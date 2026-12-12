// Package admission resolves shared policy into self-contained Project specs.
package admission

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/store"
)

// ProjectGroupGetter reads policy without granting any write access.
type ProjectGroupGetter interface {
	GetProjectGroup(context.Context, string) (*v1.ProjectGroup, error)
}

// ProjectGroupResolver writes effective policy into the incoming Project only.
type ProjectGroupResolver struct {
	groups ProjectGroupGetter
	now    func() time.Time
}

func NewProjectGroupResolver(groups ProjectGroupGetter, now func() time.Time) *ProjectGroupResolver {
	if now == nil {
		now = time.Now
	}
	return &ProjectGroupResolver{groups: groups, now: now}
}

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ResolveProject defaults raw manifest fields before effective-spec validation.
// Claims are written later by the store in the Project write's transaction.
func (r *ProjectGroupResolver) ResolveProject(ctx context.Context, project *v1.Project) error {
	if project.Spec.GroupRef == "" {
		return nil
	}
	if err := v1.ValidateName(project.Spec.GroupRef); err != nil {
		return fmt.Errorf("%w: spec.groupRef: %s", v1.ErrInvalidProjectGroup, err)
	}
	group, err := r.groups.GetProjectGroup(ctx, project.Spec.GroupRef)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%w: spec.groupRef %q does not exist", v1.ErrInvalidProjectGroup, project.Spec.GroupRef)
	}
	if err != nil {
		return fmt.Errorf("admission: get projectgroup %q: %w", project.Spec.GroupRef, err)
	}
	namespace := project.Namespace
	if namespace == "" {
		namespace = v1.DefaultNamespace
	}
	groupNamespace := group.Namespace
	if groupNamespace == "" {
		groupNamespace = v1.DefaultNamespace
	}
	if namespace != v1.DefaultNamespace || namespace != groupNamespace {
		return fmt.Errorf("%w: Project and Group must both be in the default namespace", v1.ErrInvalidProjectGroup)
	}
	if err := v1.ValidateProjectGroupSpec(group.Spec); err != nil {
		return fmt.Errorf("%w: group %q: %s", v1.ErrInvalidProjectGroup, group.Name, err)
	}
	variant := project.Labels[v1.LabelVariant]
	if len(project.Spec.Ingress) > 0 && !dnsLabel.MatchString(variant) {
		return fmt.Errorf("%w: metadata.labels[%q] must be a single lowercase DNS label when ingress is present", v1.ErrInvalidProjectGroup, v1.LabelVariant)
	}
	for i := range project.Spec.Ingress {
		ingress := &project.Spec.Ingress[i]
		host := ingress.Host
		if host == "" {
			host = ingress.Name
		}
		if !dnsLabel.MatchString(host) {
			return fmt.Errorf("%w: ingress %q host must be a single lowercase DNS label", v1.ErrInvalidProjectGroup, ingress.Name)
		}
		fqdn := host + "." + variant + "." + group.Spec.BaseDomain
		if len(fqdn) > 253 {
			return fmt.Errorf("%w: ingress %q hostname exceeds 253 characters", v1.ErrInvalidProjectGroup, ingress.Name)
		}
		ingress.Host = fqdn
		if ingress.Access.Scope == "" {
			ingress.Access.Scope = group.Spec.Defaults.IngressScope
			if ingress.Access.Scope == "" {
				ingress.Access.Scope = v1.IngressScopeInternal
			}
		}
	}
	environment, hasEnvironment := project.Labels[v1.LabelEnvironment]
	if project.Spec.ExpireAt == nil && hasEnvironment {
		if ttl, ok := group.Spec.Lifecycle.TTLByEnvironment[environment]; ok {
			duration, err := time.ParseDuration(ttl)
			if err != nil || duration <= 0 {
				return fmt.Errorf("%w: environment TTL must be a positive duration", v1.ErrInvalidProjectGroup)
			}
			expireAt := r.now().UTC().Add(duration)
			project.Spec.ExpireAt = &expireAt
		}
	}
	if project.Annotations == nil {
		project.Annotations = make(map[string]string)
	}
	project.Annotations[v1.AnnotationGroupResourceVersion] = strconv.FormatInt(group.ResourceVersion, 10)
	return nil
}
