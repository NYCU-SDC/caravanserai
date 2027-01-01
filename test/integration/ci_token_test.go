//go:build e2e

package integration

import (
	"context"
	"net/http"
	"testing"

	v1 "NYCU-SDC/caravanserai/api/v1"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A CI token deploys previews of one ProjectGroup and reaches nothing else in
// the same namespace (ADR-0038).
func TestCITokenIsLimitedToItsProjectGroup(t *testing.T) {
	const preview, other, production, pr = "ci-preview", "ci-other", "ci-production", "ci-pr-45"
	admissionGroup(t, preview)
	admissionGroup(t, other)
	for _, name := range []string{production, pr, "ci-in-other"} {
		drainBody(doRequest(t, http.MethodDelete, "/api/v1/projects/"+name+"?force=true", nil))
	}

	prod := hostnameProject(production, "production.example.com")
	t.Cleanup(func() { _ = suite.store.DeleteProject(context.Background(), production) })
	resp := doRequest(t, http.MethodPost, "/api/v1/projects", mustMarshal(t, prod))
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	drainBody(resp)
	inOther := groupedManifest(t, "ci-in-other", other)
	resp = doRequest(t, http.MethodPost, "/api/v1/projects", mustMarshal(t, inOther))
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	drainBody(resp)

	resp = doRequest(t, http.MethodPost, "/api/v1/tokens", mustMarshal(t, v1.APITokenRequest{Kind: v1.APITokenKindCI, Name: "ci-test", ProjectGroup: preview}))
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var token v1.APITokenCreated
	mustDecodeBody(t, resp, &token)
	assert.Equal(t, preview, token.ProjectGroup)

	as := func(method, path string, body any) int {
		t.Helper()
		var raw []byte
		if body != nil {
			raw = mustMarshal(t, body)
		}
		resp := requestAs(t, "Bearer "+token.Token, method, path, raw)
		drainBody(resp)
		return resp.StatusCode
	}

	manifest := groupedManifest(t, pr, preview)
	noGroup := groupedManifest(t, pr, "")
	otherGroup := groupedManifest(t, pr, other)
	withSecret := groupedManifest(t, pr, preview)
	withSecret.Spec.Services = []v1.ServiceDef{{Name: manifest.Spec.Services[0].Name, Image: "busybox", Env: []v1.EnvVar{{
		Name: "STOLEN", ValueFrom: &v1.EnvVarSource{SecretKeyRef: &v1.SecretKeySelector{Name: "production-db", Key: "password"}},
	}}}}

	assert.Equal(t, http.StatusForbidden, as(http.MethodPost, "/api/v1/projects", noGroup), "no groupRef")
	assert.Equal(t, http.StatusForbidden, as(http.MethodPost, "/api/v1/projects", otherGroup), "another Group")
	assert.Equal(t, http.StatusForbidden, as(http.MethodPost, "/api/v1/projects", withSecret), "a Secret reference")
	require.Equal(t, http.StatusCreated, as(http.MethodPost, "/api/v1/projects", manifest))

	assert.Equal(t, http.StatusOK, as(http.MethodGet, "/api/v1/projects/"+pr, nil))
	assert.Equal(t, http.StatusOK, as(http.MethodPut, "/api/v1/projects/"+pr, manifest))
	assert.Equal(t, http.StatusForbidden, as(http.MethodPut, "/api/v1/projects/"+pr, withSecret), "a Secret added by an update")

	for _, name := range []string{production, "ci-in-other"} {
		path := "/api/v1/projects/" + name
		assert.Equal(t, http.StatusForbidden, as(http.MethodGet, path, nil), name)
		assert.Equal(t, http.StatusForbidden, as(http.MethodPut, path, manifestNamed(manifest, name)), name)
		assert.Equal(t, http.StatusForbidden, as(http.MethodDelete, path, nil), name)
		assert.Equal(t, http.StatusForbidden, as(http.MethodDelete, path+"?force=true", nil), name)
		getProject(t, name) // still there
	}

	resp = requestAs(t, "Bearer "+token.Token, http.MethodGet, "/api/v1/projects", nil)
	var list v1.ProjectList
	mustDecodeBody(t, resp, &list)
	require.Len(t, list.Items, 1)
	assert.Equal(t, pr, list.Items[0].Name)

	for _, call := range [][2]string{
		{http.MethodGet, "/api/v1/secrets"},
		{http.MethodGet, "/api/v1/secrets/production-db"},
		{http.MethodPost, "/api/v1/secrets"},
		{http.MethodGet, "/api/v1/projectgroups/" + preview},
		{http.MethodPut, "/api/v1/projectgroups/" + preview},
		{http.MethodGet, "/api/v1/tokens"},
		{http.MethodPost, "/api/v1/tokens"},
		{http.MethodGet, "/api/v1/nodes"},
		{http.MethodPost, "/api/v1/projects/" + pr + "/restart"},
		{http.MethodPatch, "/api/v1/projects/" + pr + "/status"},
	} {
		assert.Equal(t, http.StatusForbidden, as(call[0], call[1], nil), "%s %s", call[0], call[1])
	}

	assert.Equal(t, http.StatusForbidden, as(http.MethodDelete, "/api/v1/projects/"+pr+"?force=true", nil), "forced delete")
	assert.Equal(t, http.StatusNoContent, as(http.MethodDelete, "/api/v1/projects/"+pr, nil), "never assigned, so deleted at once")

	require.NoError(t, suite.store.RevokeAPIToken(context.Background(), token.ID))
	assert.Equal(t, http.StatusUnauthorized, as(http.MethodGet, "/api/v1/projects", nil), "revoked")
}

func manifestNamed(p v1.Project, name string) v1.Project {
	p.Name = name
	return p
}

func TestCITokenRequestNeedsAProjectGroup(t *testing.T) {
	group := admissionGroup(t, "ci-issue")
	for name, req := range map[string]v1.APITokenRequest{
		"ci without a Group":        {Kind: v1.APITokenKindCI, Name: "x"},
		"ci with an unknown Group":  {Kind: v1.APITokenKindCI, Name: "x", ProjectGroup: "no-such-group"},
		"user limited to a Group":   {Kind: v1.APITokenKindUser, Name: "x", ProjectGroup: group.Name},
		"unknown kind with a Group": {Kind: "robot", Name: "x", ProjectGroup: group.Name},
	} {
		resp := doRequest(t, http.MethodPost, "/api/v1/tokens", mustMarshal(t, req))
		drainBody(resp)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, name)
	}
}
