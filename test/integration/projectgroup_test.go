//go:build e2e

package integration

import (
	"context"
	"net/http"
	"testing"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/store"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProjectGroupCRUD(t *testing.T) {
	const name = "e2e-projectgroup-crud"
	const path = "/api/v1/projectgroups/" + name
	group := v1.ProjectGroup{
		ObjectMeta: v1.ObjectMeta{Name: name, UID: "client-uid", ResourceVersion: 999, Labels: map[string]string{"team": "core"}, Annotations: map[string]string{"source": "git"}},
		Spec:       v1.ProjectGroupSpec{BaseDomain: "core.example.com", Defaults: v1.ProjectGroupDefaults{IngressScope: v1.IngressScopeInternal}, Lifecycle: v1.ProjectGroupLifecycle{TTLByEnvironment: map[string]string{"snapshot": "168h"}}},
	}
	resp := doRequest(t, "POST", "/api/v1/projectgroups", mustMarshal(t, group))
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var created v1.ProjectGroup
	mustDecodeBody(t, resp, &created)
	t.Cleanup(func() { _ = suite.store.DeleteProjectGroup(context.Background(), name) })
	assert.Equal(t, "ProjectGroup", created.Kind)
	assert.Equal(t, "default", created.Namespace)
	assert.Equal(t, int64(1), created.ResourceVersion)
	assert.NotEqual(t, "client-uid", created.UID)
	assert.False(t, created.CreatedAt.IsZero())
	resp = doRequest(t, "POST", "/api/v1/projectgroups", mustMarshal(t, group))
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	drainBody(resp)
	resp = doRequest(t, "GET", "/api/v1/projectgroups", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var list v1.ProjectGroupList
	mustDecodeBody(t, resp, &list)
	assert.Equal(t, "ProjectGroupList", list.Kind)
	found := false
	for _, item := range list.Items {
		if item.Name == name {
			found = true
			assert.Equal(t, group.Spec, item.Spec)
		}
	}
	require.True(t, found)

	for _, invalid := range []v1.ProjectGroupSpec{
		{BaseDomain: "*.example.com"},
		{BaseDomain: "example.com", Defaults: v1.ProjectGroupDefaults{IngressScope: "Unknown"}},
		{BaseDomain: "example.com", Lifecycle: v1.ProjectGroupLifecycle{TTLByEnvironment: map[string]string{"snapshot": "-1h"}}},
	} {
		update := group
		update.Spec = invalid
		resp = doRequest(t, "PUT", path, mustMarshal(t, update))
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		drainBody(resp)
		resp = doRequest(t, "GET", path, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var unchanged v1.ProjectGroup
		mustDecodeBody(t, resp, &unchanged)
		assert.Equal(t, created.Spec, unchanged.Spec)
		assert.Equal(t, created.ResourceVersion, unchanged.ResourceVersion)
	}
	group.Spec.BaseDomain = "changed.example.com"
	group.Labels = map[string]string{"team": "changed"}
	group.Annotations = map[string]string{"source": "updated"}
	group.CreatedAt = time.Unix(1, 0)
	resp = doRequest(t, "PUT", path, mustMarshal(t, group))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var updated v1.ProjectGroup
	mustDecodeBody(t, resp, &updated)
	assert.Equal(t, int64(2), updated.ResourceVersion)
	assert.Equal(t, created.UID, updated.UID)
	assert.True(t, created.CreatedAt.Equal(updated.CreatedAt))
	assert.Equal(t, group.Spec, updated.Spec)
	resp = doRequest(t, "GET", path, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var fetched v1.ProjectGroup
	mustDecodeBody(t, resp, &fetched)
	assert.Equal(t, updated, fetched)
	assert.Equal(t, group.Labels, fetched.Labels)
	assert.Equal(t, group.Annotations, fetched.Annotations)
	resp = doRequest(t, "DELETE", path, nil)
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)
	drainBody(resp)
	group.Name = ""
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		resp = doRequest(t, method, path, mustMarshal(t, group))
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		drainBody(resp)
	}
}

func TestProjectGroupDeleteConflict(t *testing.T) {
	ctx := context.Background()
	const name = "e2e-projectgroup-referenced"
	resp := doRequest(t, "POST", "/api/v1/projectgroups", mustMarshal(t, v1.ProjectGroup{ObjectMeta: v1.ObjectMeta{Name: name}, Spec: v1.ProjectGroupSpec{BaseDomain: "example.com"}}))
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	drainBody(resp)
	t.Cleanup(func() { _ = suite.store.DeleteProjectGroup(ctx, name) })
	for _, phase := range []v1.ProjectPhase{v1.ProjectPhasePending, v1.ProjectPhaseTerminating} {
		project := &v1.Project{ObjectMeta: v1.ObjectMeta{Name: name + "-" + string(phase)}, Spec: v1.ProjectSpec{GroupRef: name}, Status: v1.ProjectStatus{Phase: phase}}
		require.NoError(t, suite.store.CreateProject(ctx, project))
		t.Cleanup(func() { _ = suite.store.DeleteProject(ctx, project.Name) })
	}
	resp = doRequest(t, "DELETE", "/api/v1/projectgroups/"+name, nil)
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	var conflict problemResponse
	mustDecodeBody(t, resp, &conflict)
	assert.Contains(t, conflict.Detail, "2 project(s)")
	require.ErrorIs(t, suite.store.DeleteProjectGroup(ctx, name), store.ErrConflictState)
	_, err := suite.store.GetProjectGroup(ctx, name)
	require.NoError(t, err)
	for _, phase := range []v1.ProjectPhase{v1.ProjectPhasePending, v1.ProjectPhaseTerminating} {
		require.NoError(t, suite.store.DeleteProject(ctx, name+"-"+string(phase)))
	}
	resp = doRequest(t, "DELETE", "/api/v1/projectgroups/"+name, nil)
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)
	drainBody(resp)
}

func TestProjectGroupAccess(t *testing.T) {
	token := issueToken(t, v1.APITokenKindNode, "projectgroup-node")
	for _, route := range []struct{ method, suffix string }{{"POST", ""}, {"GET", ""}, {"GET", "/core"}, {"PUT", "/core"}, {"DELETE", "/core"}} {
		for _, credential := range []struct {
			token  string
			status int
		}{{"", 401}, {token, 403}} {
			req, err := http.NewRequest(route.method, suite.serverURL+"/api/v1/projectgroups"+route.suffix, nil)
			require.NoError(t, err)
			if credential.token != "" {
				req.Header.Set("Authorization", "Bearer "+credential.token)
			}
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			assert.Equal(t, credential.status, resp.StatusCode)
			drainBody(resp)
		}
	}
}
