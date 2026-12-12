//go:build e2e

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/cli"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func hostnameProject(name string, hosts ...string) v1.Project {
	p := v1.Project{TypeMeta: v1.TypeMeta{APIVersion: v1.APIVersion, Kind: "Project"}, ObjectMeta: v1.ObjectMeta{Name: name}, Spec: v1.ProjectSpec{Services: []v1.ServiceDef{{Name: "web", Image: "nginx:alpine"}}}}
	for i, host := range hosts {
		p.Spec.Ingress = append(p.Spec.Ingress, v1.IngressDef{Name: []string{"web", "api"}[i], Host: host, Target: v1.IngressTarget{Service: "web", Port: 80}, Access: v1.IngressAccess{Scope: v1.IngressScopeInternal}})
	}
	return p
}

func TestProjectHostnameHTTP(t *testing.T) {
	const owner, other, claimant = "e2e-host-owner", "e2e-host-other", "e2e-host-claimant"
	for _, name := range []string{owner, other, claimant} {
		t.Cleanup(func() { _ = suite.store.DeleteProject(context.Background(), name) })
	}
	a := hostnameProject(owner, "owned.http.example.com")
	resp := doRequest(t, "POST", "/api/v1/projects", mustMarshal(t, a))
	require.Equal(t, 201, resp.StatusCode)
	drainBody(resp)
	b := hostnameProject(other, "other.http.example.com")
	resp = doRequest(t, "POST", "/api/v1/projects", mustMarshal(t, b))
	require.Equal(t, 201, resp.StatusCode)
	drainBody(resp)

	collision := hostnameProject(claimant, "owned.http.example.com")
	resp = doRequest(t, "POST", "/api/v1/projects", mustMarshal(t, collision))
	require.Equal(t, 409, resp.StatusCode)
	var conflict problemResponse
	mustDecodeBody(t, resp, &conflict)
	assert.Contains(t, conflict.Detail, "owned.http.example.com")
	resp = doRequest(t, "GET", "/api/v1/projects/"+claimant, nil)
	assert.Equal(t, 404, resp.StatusCode)
	drainBody(resp)

	client := cli.NewClientWithToken(suite.serverURL, testAdminToken)
	_, err := client.ApplyResource(context.Background(), mustMarshal(t, collision))
	var apiErr *cli.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 409, apiErr.StatusCode, "apply must retain a hostname conflict when its fallback PUT finds no Project")
	assert.Contains(t, apiErr.Detail, "owned.http.example.com")

	before := getProject(t, other)
	b.Spec.Ingress[0].Host = "owned.http.example.com"
	b.Labels = map[string]string{"changed": "true"}
	resp = doRequest(t, "PUT", "/api/v1/projects/"+other, mustMarshal(t, b))
	require.Equal(t, 409, resp.StatusCode)
	drainBody(resp)
	assert.Equal(t, before, getProject(t, other))
	collision.Spec.Ingress[0].Host = "other.http.example.com"
	resp = doRequest(t, "POST", "/api/v1/projects", mustMarshal(t, collision))
	assert.Equal(t, 409, resp.StatusCode, "failed update must retain the original host")
	drainBody(resp)

	// Successful spec replacement releases the removed host in the same commit.
	a.Spec.Ingress[0].Host = "changed.http.example.com"
	result, err := client.ApplyResource(context.Background(), mustMarshal(t, a))
	require.NoError(t, err)
	assert.False(t, result.Created, "a duplicate resource name must still update through apply")
	collision.Spec.Ingress[0].Host = "owned.http.example.com"
	resp = doRequest(t, "POST", "/api/v1/projects", mustMarshal(t, collision))
	require.Equal(t, 201, resp.StatusCode)
	drainBody(resp)
	resp = doRequest(t, "DELETE", "/api/v1/projects/"+claimant, nil)
	require.Equal(t, 204, resp.StatusCode)
	drainBody(resp)
	resp = doRequest(t, "POST", "/api/v1/projects", mustMarshal(t, collision))
	require.Equal(t, 201, resp.StatusCode, "immediate deletion must release claims")
	drainBody(resp)
}

func TestProjectHostnameTermination(t *testing.T) {
	const owner, other = "e2e-host-terminating", "e2e-host-after-termination"
	for _, name := range []string{owner, other} {
		t.Cleanup(func() { _ = suite.store.DeleteProject(context.Background(), name) })
	}
	project := hostnameProject(owner, "termination.http.example.com")
	resp := doRequest(t, "POST", "/api/v1/projects", mustMarshal(t, project))
	require.Equal(t, 201, resp.StatusCode)
	drainBody(resp)
	placeInPhase(t, owner, v1.ProjectPhaseRunning, "Test", "")
	assigned := getProject(t, owner)
	resp = doRequest(t, "DELETE", "/api/v1/projects/"+owner, nil)
	require.Equal(t, 202, resp.StatusCode)
	drainBody(resp)
	assert.Equal(t, v1.ProjectPhaseTerminating, getProject(t, owner).Status.Phase)
	collision := hostnameProject(other, "termination.http.example.com")
	tryCollision := func() {
		t.Helper()
		resp := doRequest(t, "POST", "/api/v1/projects", mustMarshal(t, collision))
		assert.Equal(t, 409, resp.StatusCode)
		drainBody(resp)
	}
	tryCollision()
	require.Equal(t, 204, putEvidence(t, owner, "resources-removed", evidenceBody(assigned.UID, assigned.Status.NodeRef, assigned.Status.AssignmentGeneration)))
	resp = doRequest(t, http.MethodPatch, "/api/v1/projects/"+owner+"/status", mustMarshal(t, map[string]any{
		"phase": v1.ProjectPhaseTerminated, "uid": assigned.UID, "nodeRef": assigned.Status.NodeRef, "assignmentGeneration": assigned.Status.AssignmentGeneration,
	}))
	require.Equal(t, 204, resp.StatusCode)
	drainBody(resp)
	tryCollision()
	require.NoError(t, suite.store.FinalizeProject(context.Background(), owner, assigned.UID, v1.FinalizationBlocker))
	resp = doRequest(t, "POST", "/api/v1/projects", mustMarshal(t, collision))
	require.Equal(t, 201, resp.StatusCode)
	drainBody(resp)
}

func TestProjectHostnameConcurrentHTTP(t *testing.T) {
	projects := []v1.Project{hostnameProject("e2e-host-race-a", "race.http.example.com"), hostnameProject("e2e-host-race-b", "race.http.example.com")}
	for _, project := range projects {
		t.Cleanup(func() { _ = suite.store.DeleteProject(context.Background(), project.Name) })
	}
	type outcome struct {
		status int
		body   []byte
		err    error
	}
	start := make(chan struct{})
	results := make(chan outcome, 2)
	for _, project := range projects {
		raw := mustMarshal(t, project)
		go func() {
			<-start
			req, err := http.NewRequest(http.MethodPost, suite.serverURL+"/api/v1/projects", bytes.NewReader(raw))
			if err != nil {
				results <- outcome{err: err}
				return
			}
			resp, err := suite.client.Do(req)
			if err != nil {
				results <- outcome{err: err}
				return
			}
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			results <- outcome{status: resp.StatusCode, body: body, err: err}
		}()
	}
	close(start)
	a, b := <-results, <-results
	require.NoError(t, a.err)
	require.NoError(t, b.err)
	if a.status == 201 {
		assert.Equal(t, 409, b.status, string(b.body))
	} else {
		assert.Equal(t, 409, a.status, string(a.body))
		require.Equal(t, 201, b.status, string(b.body))
	}
	for _, result := range []outcome{a, b} {
		if result.status == 409 {
			var conflict problemResponse
			require.NoError(t, json.Unmarshal(result.body, &conflict))
			assert.Contains(t, conflict.Detail, "race.http.example.com")
		}
	}
}
