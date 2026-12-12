//go:build e2e

package integration

import (
	"bytes"
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/server/apiserver"
	"NYCU-SDC/caravanserai/internal/server/auth"
	"NYCU-SDC/caravanserai/internal/server/authz"
	"NYCU-SDC/caravanserai/internal/server/handler"
	projecthandler "NYCU-SDC/caravanserai/internal/server/handler/project"

	"github.com/NYCU-SDC/summer/pkg/middleware"
	"github.com/NYCU-SDC/summer/pkg/problem"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func admissionGroup(t *testing.T, name string) v1.ProjectGroup {
	t.Helper()
	group := v1.ProjectGroup{ObjectMeta: v1.ObjectMeta{Name: name}, Spec: v1.ProjectGroupSpec{BaseDomain: name + ".example.com", Lifecycle: v1.ProjectGroupLifecycle{TTLByEnvironment: map[string]string{"snapshot": "168h"}}}}
	resp := doRequest(t, "POST", "/api/v1/projectgroups", mustMarshal(t, group))
	require.Equal(t, 201, resp.StatusCode)
	mustDecodeBody(t, resp, &group)
	t.Cleanup(func() { _ = suite.store.DeleteProjectGroup(context.Background(), name) })
	return group
}

func groupedManifest(t *testing.T, name, group string) v1.Project {
	t.Helper()
	project := hostnameProject(name, "")
	project.Spec.GroupRef = group
	project.Spec.Ingress[0].Access.Scope = ""
	project.Labels = map[string]string{v1.LabelEnvironment: "snapshot", v1.LabelVariant: "pr-45"}
	t.Cleanup(func() { _ = suite.store.DeleteProject(context.Background(), name) })
	return project
}

func TestGroupedProjectAdmission(t *testing.T) {
	group := admissionGroup(t, "e2e-group-defaulting")
	manifest := groupedManifest(t, "e2e-group-preview", group.Name)
	manifest.Annotations = map[string]string{v1.AnnotationGroupResourceVersion: "forged", "source": "git"}
	var now atomic.Int64
	initial := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now.Store(initial.UnixNano())
	logger := zap.NewNop()
	server := apiserver.New(logger, middleware.NewSet())
	server.Register(projecthandler.NewHandler(logger, suite.store, problem.NewWithMapping(handler.NewProblemMapping()), projecthandler.WithClock(func() time.Time { return time.Unix(0, now.Load()).UTC() })))
	server.RequireAuthentication(auth.NewAuthenticator(logger, suite.store, testAdminToken))
	server.RequireAuthorization(authz.New(logger, suite.store))
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()
	write := func(method string, p v1.Project, expected int) v1.Project {
		t.Helper()
		path := "/api/v1/projects"
		if method == "PUT" {
			path += "/" + p.Name
		}
		req, err := http.NewRequest(method, ts.URL+path, bytes.NewReader(mustMarshal(t, p)))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+testAdminToken)
		resp, err := ts.Client().Do(req)
		require.NoError(t, err)
		require.Equal(t, expected, resp.StatusCode)
		var result v1.Project
		if expected < 300 {
			mustDecodeBody(t, resp, &result)
		} else {
			drainBody(resp)
		}
		return result
	}
	created := write("POST", manifest, 201)
	assert.Equal(t, "web.pr-45."+group.Spec.BaseDomain, created.Spec.Ingress[0].Host)
	assert.Equal(t, v1.IngressScopeInternal, created.Spec.Ingress[0].Access.Scope)
	require.NotNil(t, created.Spec.ExpireAt)
	assert.Equal(t, initial.Add(168*time.Hour), *created.Spec.ExpireAt)
	assert.Equal(t, "1", created.Annotations[v1.AnnotationGroupResourceVersion])
	assert.Equal(t, "git", created.Annotations["source"])
	assert.Equal(t, created.Spec, getProject(t, created.Name).Spec, "complete effective spec must be persisted")

	now.Store(initial.Add(3 * time.Hour).UnixNano())
	updated := write("PUT", manifest, 200)
	assert.Equal(t, initial.Add(171*time.Hour), *updated.Spec.ExpireAt, "each PUT refreshes expiry from server time")
	assert.Equal(t, created.Spec.Ingress, updated.Spec.Ingress)
	placeInPhase(t, created.Name, v1.ProjectPhaseRunning, "Test", "")
	now.Store(initial.Add(6 * time.Hour).UnixNano())
	running := write("PUT", manifest, 200)
	assert.Equal(t, v1.ProjectPhaseRunning, running.Status.Phase)
	assert.Equal(t, initial.Add(174*time.Hour), *running.Spec.ExpireAt)

	explicit := initial.Add(365 * 24 * time.Hour)
	manifest.Spec.ExpireAt = &explicit
	overridden := write("PUT", manifest, 200)
	assert.Equal(t, explicit, *overridden.Spec.ExpireAt)
	manifest.Spec.ExpireAt = nil

	group.Spec.BaseDomain = "updated." + group.Spec.BaseDomain
	resp := doRequest(t, "PUT", "/api/v1/projectgroups/"+group.Name, mustMarshal(t, group))
	require.Equal(t, 200, resp.StatusCode)
	drainBody(resp)
	assert.Equal(t, overridden.Spec, getProject(t, created.Name).Spec, "Group updates must not rewrite existing Projects")
	reapplied := write("PUT", manifest, 200)
	assert.Equal(t, "web.pr-45."+group.Spec.BaseDomain, reapplied.Spec.Ingress[0].Host)
	assert.Equal(t, "2", reapplied.Annotations[v1.AnnotationGroupResourceVersion])
	collision := groupedManifest(t, "e2e-group-collision", group.Name)
	write("POST", collision, 409)

	noTTL := groupedManifest(t, "e2e-group-no-ttl", group.Name)
	noTTL.Labels[v1.LabelEnvironment] = "production"
	noTTL.Labels[v1.LabelVariant] = "prod"
	assert.Nil(t, write("POST", noTTL, 201).Spec.ExpireAt)
	noIngress := groupedManifest(t, "e2e-group-no-ingress", group.Name)
	noIngress.Spec.Ingress = nil
	delete(noIngress.Labels, v1.LabelVariant)
	assert.Empty(t, write("POST", noIngress, 201).Spec.Ingress)
}

func TestGroupedProjectIdentityHTTP(t *testing.T) {
	group := admissionGroup(t, "e2e-group-identity")
	manifest := groupedManifest(t, "e2e-group-immutable", group.Name)
	resp := doRequest(t, "POST", "/api/v1/projects", mustMarshal(t, manifest))
	require.Equal(t, 201, resp.StatusCode)
	drainBody(resp)
	before := getProject(t, manifest.Name)
	for _, field := range []string{"groupRef", "environment", "variant", "remove groupRef", "remove environment", "remove variant"} {
		t.Run(field, func(t *testing.T) {
			next := manifest
			next.Labels = maps.Clone(manifest.Labels)
			switch field {
			case "groupRef":
				next.Spec.GroupRef = "other"
			case "environment":
				next.Labels[v1.LabelEnvironment] = "production"
			case "variant":
				next.Labels[v1.LabelVariant] = "pr-46"
			case "remove groupRef":
				next.Spec.GroupRef = ""
			case "remove environment":
				delete(next.Labels, v1.LabelEnvironment)
			case "remove variant":
				delete(next.Labels, v1.LabelVariant)
			}
			resp := doRequest(t, "PUT", "/api/v1/projects/"+manifest.Name, mustMarshal(t, next))
			require.Equal(t, 422, resp.StatusCode)
			var problem problemResponse
			mustDecodeBody(t, resp, &problem)
			assert.Contains(t, problem.Detail, "cannot")
			assert.Equal(t, before, getProject(t, manifest.Name))
		})
	}
	plain := groupedManifest(t, "e2e-group-cannot-add", group.Name)
	plain.Spec.GroupRef = ""
	plain.Spec.Ingress[0].Host = "web"
	resp = doRequest(t, "POST", "/api/v1/projects", mustMarshal(t, plain))
	require.Equal(t, 201, resp.StatusCode)
	drainBody(resp)
	plain.Spec.GroupRef = group.Name
	resp = doRequest(t, "PUT", "/api/v1/projects/"+plain.Name, mustMarshal(t, plain))
	require.Equal(t, 422, resp.StatusCode)
	drainBody(resp)
	plain.Spec.GroupRef = ""
	plain.Labels[v1.LabelEnvironment] = "other"
	plain.Labels[v1.LabelVariant] = "other"
	resp = doRequest(t, "PUT", "/api/v1/projects/"+plain.Name, mustMarshal(t, plain))
	require.Equal(t, 200, resp.StatusCode)
	var ungrouped v1.Project
	mustDecodeBody(t, resp, &ungrouped)
	assert.Equal(t, "web", ungrouped.Spec.Ingress[0].Host)
	assert.Nil(t, ungrouped.Spec.ExpireAt)
	assert.Empty(t, ungrouped.Annotations[v1.AnnotationGroupResourceVersion])
}

func TestGroupedProjectInvalidRequests(t *testing.T) {
	group := admissionGroup(t, "e2e-group-invalid")
	for _, scenario := range []string{"missing group", "missing variant", "FQDN input", "cross namespace", "invalid effective spec"} {
		t.Run(scenario, func(t *testing.T) {
			manifest := groupedManifest(t, "e2e-group-invalid-preview", group.Name)
			want := 422
			switch scenario {
			case "missing group":
				manifest.Spec.GroupRef = "missing"
			case "missing variant":
				delete(manifest.Labels, v1.LabelVariant)
			case "FQDN input":
				manifest.Spec.Ingress[0].Host = "external.example.com"
			case "cross namespace":
				manifest.Namespace = "other"
				want = 400
			case "invalid effective spec":
				manifest.Spec.Ingress[0].Target.Service = "missing"
				want = 400
			}
			resp := doRequest(t, "POST", "/api/v1/projects", mustMarshal(t, manifest))
			require.Equal(t, want, resp.StatusCode)
			drainBody(resp)
			resp = doRequest(t, "GET", "/api/v1/projects/"+manifest.Name, nil)
			assert.Equal(t, 404, resp.StatusCode)
			drainBody(resp)
		})
	}
	// An effective FQDN is server-owned output, not accepted as raw grouped input.
	manifest := groupedManifest(t, "e2e-group-fqdn-input", group.Name)
	manifest.Spec.Ingress[0].Host = "web.pr-45." + group.Spec.BaseDomain
	resp := doRequest(t, "POST", "/api/v1/projects", mustMarshal(t, manifest))
	assert.Equal(t, 422, resp.StatusCode)
	drainBody(resp)
}
