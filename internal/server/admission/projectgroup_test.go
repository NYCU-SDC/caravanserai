package admission

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/store"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type groupReader struct {
	group *v1.ProjectGroup
	err   error
	reads int
}

func (g *groupReader) GetProjectGroup(context.Context, string) (*v1.ProjectGroup, error) {
	g.reads++
	return g.group, g.err
}

func fixture() (*groupReader, *v1.Project) {
	return &groupReader{group: &v1.ProjectGroup{
		ObjectMeta: v1.ObjectMeta{Name: "core", Namespace: "default", ResourceVersion: 3},
		Spec:       v1.ProjectGroupSpec{BaseDomain: "core.example.com", Defaults: v1.ProjectGroupDefaults{IngressScope: v1.IngressScopeInternal}, Lifecycle: v1.ProjectGroupLifecycle{TTLByEnvironment: map[string]string{"snapshot": "168h"}}},
	}}, &v1.Project{ObjectMeta: v1.ObjectMeta{Name: "preview", Labels: map[string]string{v1.LabelEnvironment: "snapshot", v1.LabelVariant: "pr-45"}}, Spec: v1.ProjectSpec{GroupRef: "core", Ingress: []v1.IngressDef{{Name: "web"}, {Name: "backend", Host: "api"}}}}
}

func TestProjectGroupDefaulting(t *testing.T) {
	reader, project := fixture()
	now := time.Date(2026, 12, 12, 8, 0, 0, 0, time.FixedZone("test", 8*3600))
	project.Annotations = map[string]string{"source": "git", v1.AnnotationGroupResourceVersion: "forged"}
	require.NoError(t, NewProjectGroupResolver(reader, func() time.Time { return now }).ResolveProject(context.Background(), project))
	assert.Equal(t, "web.pr-45.core.example.com", project.Spec.Ingress[0].Host)
	assert.Equal(t, "api.pr-45.core.example.com", project.Spec.Ingress[1].Host)
	for _, ing := range project.Spec.Ingress {
		assert.Equal(t, v1.IngressScopeInternal, ing.Access.Scope)
	}
	require.NotNil(t, project.Spec.ExpireAt)
	assert.Equal(t, now.UTC().Add(168*time.Hour), *project.Spec.ExpireAt)
	assert.Equal(t, map[string]string{"source": "git", v1.AnnotationGroupResourceVersion: "3"}, project.Annotations)
	assert.Equal(t, "core.example.com", reader.group.Spec.BaseDomain)
}

func TestProjectGroupOverridesAndOptionalPolicy(t *testing.T) {
	for _, scenario := range []string{"explicit values", "system scope", "unknown environment", "no environment", "no ingress", "ungrouped", "empty TTL key without label"} {
		t.Run(scenario, func(t *testing.T) {
			reader, project := fixture()
			now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
			explicit := now.Add(365 * 24 * time.Hour)
			switch scenario {
			case "explicit values":
				project.Spec.ExpireAt = &explicit
				project.Spec.Ingress[0].Access.Scope = "Public"
			case "system scope":
				reader.group.Spec.Defaults.IngressScope = ""
			case "unknown environment":
				project.Labels[v1.LabelEnvironment] = "production"
			case "no environment":
				delete(project.Labels, v1.LabelEnvironment)
			case "empty TTL key without label":
				delete(project.Labels, v1.LabelEnvironment)
				reader.group.Spec.Lifecycle.TTLByEnvironment[""] = "1h"
			case "no ingress":
				project.Spec.Ingress = nil
				delete(project.Labels, v1.LabelVariant)
			case "ungrouped":
				project.Spec.GroupRef = ""
			}
			require.NoError(t, NewProjectGroupResolver(reader, func() time.Time { return now }).ResolveProject(context.Background(), project))
			switch scenario {
			case "explicit values":
				assert.Equal(t, explicit, *project.Spec.ExpireAt)
				assert.Equal(t, v1.IngressScope("Public"), project.Spec.Ingress[0].Access.Scope, "effective-spec validation must see the explicit override")
			case "unknown environment", "no environment", "empty TTL key without label":
				assert.Nil(t, project.Spec.ExpireAt)
			case "ungrouped":
				assert.Zero(t, reader.reads)
				assert.Empty(t, project.Spec.Ingress[0].Host)
				assert.Empty(t, project.Spec.Ingress[0].Access.Scope)
				assert.Nil(t, project.Spec.ExpireAt)
				assert.Nil(t, project.Annotations)
			case "system scope":
				assert.Equal(t, v1.IngressScopeInternal, project.Spec.Ingress[0].Access.Scope)
			}
		})
	}
}

func TestProjectGroupRejections(t *testing.T) {
	for _, scenario := range []string{"missing group", "invalid groupRef", "other namespace", "cross namespace", "missing variant", "dotted variant", "uppercase variant", "long variant", "FQDN input", "bad host", "empty name and host", "long FQDN", "invalid policy"} {
		t.Run(scenario, func(t *testing.T) {
			reader, project := fixture()
			switch scenario {
			case "missing group":
				reader.err = store.ErrNotFound
			case "invalid groupRef":
				project.Spec.GroupRef = "other/group"
			case "other namespace":
				project.Namespace = "other"
			case "cross namespace":
				reader.group.Namespace = "other"
			case "missing variant":
				delete(project.Labels, v1.LabelVariant)
			case "dotted variant":
				project.Labels[v1.LabelVariant] = "pr.45"
			case "uppercase variant":
				project.Labels[v1.LabelVariant] = "PR-45"
			case "long variant":
				project.Labels[v1.LabelVariant] = strings.Repeat("a", 64)
			case "FQDN input":
				project.Spec.Ingress[0].Host = "external.example.com"
			case "bad host":
				project.Spec.Ingress[0].Host = "-web"
			case "empty name and host":
				project.Spec.Ingress[0].Name = ""
			case "long FQDN":
				reader.group.Spec.BaseDomain = strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 61)
			case "invalid policy":
				reader.group.Spec.Lifecycle.TTLByEnvironment["snapshot"] = "-1h"
			}
			err := NewProjectGroupResolver(reader, nil).ResolveProject(context.Background(), project)
			require.ErrorIs(t, err, v1.ErrInvalidProjectGroup)
		})
	}
	reader, project := fixture()
	dbErr := errors.New("database unavailable")
	reader.err = dbErr
	err := NewProjectGroupResolver(reader, nil).ResolveProject(context.Background(), project)
	assert.ErrorIs(t, err, dbErr)
	assert.NotErrorIs(t, err, v1.ErrInvalidProjectGroup)
}

func TestProjectGroupHostnameLengthBoundary(t *testing.T) {
	reader, project := fixture()
	project.Spec.Ingress = project.Spec.Ingress[:1]
	project.Spec.Ingress[0].Host = strings.Repeat("a", 63)
	project.Labels[v1.LabelVariant] = strings.Repeat("v", 63)
	reader.group.Spec.BaseDomain = strings.Repeat("b", 63) + "." + strings.Repeat("c", 61)
	require.NoError(t, NewProjectGroupResolver(reader, nil).ResolveProject(context.Background(), project))
	assert.Len(t, project.Spec.Ingress[0].Host, 253)
}
