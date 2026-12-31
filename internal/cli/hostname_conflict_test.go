package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestApplyProjectPreservesHostnameConflict(t *testing.T) {
	var methods []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		switch r.Method {
		case "POST":
			assert.Equal(t, "/api/v1/projects", r.URL.Path)
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"title":"Conflict","status":409,"detail":"hostname already in use: web.example.com"}`))
		case "PUT":
			assert.Equal(t, "/api/v1/projects/new-project", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"title":"Not Found","status":404}`))
		}
	}))
	defer server.Close()
	_, err := NewClient(server.URL).ApplyResource(context.Background(), []byte(`{"kind":"Project","metadata":{"name":"new-project"}}`))
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 409, apiErr.StatusCode)
	assert.Contains(t, apiErr.Detail, "web.example.com")
	assert.Equal(t, []string{"POST", "PUT"}, methods)
}
