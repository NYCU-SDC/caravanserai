package projectgroup

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1 "NYCU-SDC/caravanserai/api/v1"
	serverhandler "NYCU-SDC/caravanserai/internal/server/handler"
	"NYCU-SDC/caravanserai/internal/store"

	"github.com/NYCU-SDC/summer/pkg/middleware"
	"github.com/NYCU-SDC/summer/pkg/problem"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type groupStore struct {
	store.ProjectGroupStore
	written *v1.ProjectGroup
	err     error
	calls   int
}

func (s *groupStore) CreateProjectGroup(_ context.Context, group *v1.ProjectGroup) error {
	s.calls++
	s.written = group
	return s.err
}
func (s *groupStore) UpdateProjectGroup(ctx context.Context, group *v1.ProjectGroup) error {
	return s.CreateProjectGroup(ctx, group)
}
func (s *groupStore) GetProjectGroup(context.Context, string) (*v1.ProjectGroup, error) {
	return s.written, s.err
}
func (s *groupStore) ListProjectGroups(context.Context) ([]*v1.ProjectGroup, error) {
	return nil, s.err
}
func (s *groupStore) DeleteProjectGroup(context.Context, string) error { return s.err }

func groupMux(s *groupStore) *http.ServeMux {
	mux := http.NewServeMux()
	NewHandler(zap.NewNop(), s, problem.NewWithMapping(serverhandler.NewProblemMapping())).RegisterRoutes(mux, middleware.NewSet())
	return mux
}

func TestProjectGroupWriteValidation(t *testing.T) {
	for _, method := range []string{"POST", "PUT"} {
		for _, tc := range []struct {
			name, body string
			status     int
		}{
			{"valid", `{"metadata":{"name":"core"},"spec":{"baseDomain":"example.com"}}`, 200},
			{"malformed", `{`, 400},
			{"name", `{"metadata":{"name":"INVALID"},"spec":{"baseDomain":"example.com"}}`, 400},
			{"namespace", `{"metadata":{"name":"core","namespace":"other"},"spec":{"baseDomain":"example.com"}}`, 400},
			{"domain", `{"metadata":{"name":"core"},"spec":{"baseDomain":"*.com"}}`, 400},
			{"scope", `{"metadata":{"name":"core"},"spec":{"baseDomain":"example.com","defaults":{"ingressScope":"Public"}}}`, 400},
			{"ttl", `{"metadata":{"name":"core"},"spec":{"baseDomain":"example.com","lifecycle":{"ttlByEnvironment":{"snapshot":"0h"}}}}`, 400},
		} {
			t.Run(method+"/"+tc.name, func(t *testing.T) {
				s := &groupStore{}
				path := "/api/v1/projectgroups"
				if method == "PUT" {
					path += "/core"
				}
				rec := httptest.NewRecorder()
				groupMux(s).ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(tc.body)))
				status := tc.status
				if method == "POST" && status == 200 {
					status = 201
				}
				require.Equal(t, status, rec.Code, rec.Body.String())
				if status < 300 {
					require.Equal(t, 1, s.calls)
					assert.Equal(t, "default", s.written.Namespace)
					assert.Equal(t, "ProjectGroup", s.written.Kind)
				} else {
					assert.Zero(t, s.calls, "invalid requests must not write")
				}
			})
		}
	}
	rec := httptest.NewRecorder()
	s := &groupStore{}
	groupMux(s).ServeHTTP(rec, httptest.NewRequest("PUT", "/api/v1/projectgroups/core", strings.NewReader(`{"spec":{"baseDomain":"example.com"}}`)))
	require.Equal(t, 200, rec.Code)
	assert.Equal(t, "core", s.written.Name)
	rec = httptest.NewRecorder()
	groupMux(s).ServeHTTP(rec, httptest.NewRequest("PUT", "/api/v1/projectgroups/other", strings.NewReader(`{"metadata":{"name":"core"},"spec":{"baseDomain":"example.com"}}`)))
	assert.Equal(t, 400, rec.Code)
}

func TestProjectGroupProblemMapping(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		err          error
		status       int
	}{
		{"POST", "", store.ErrAlreadyExists, 409},
		{"PUT", "/core", store.ErrNotFound, 404},
		{"GET", "/core", store.ErrNotFound, 404},
		{"DELETE", "/core", store.ErrNotFound, 404},
		{"DELETE", "/core", store.ErrConflictState, 409},
		{"GET", "", errors.New("sensitive database detail"), 500},
		{"POST", "", errors.New("sensitive database detail"), 500},
		{"PUT", "/core", errors.New("sensitive database detail"), 500},
		{"DELETE", "/core", errors.New("sensitive database detail"), 500},
	} {
		rec := httptest.NewRecorder()
		groupMux(&groupStore{err: tc.err}).ServeHTTP(rec, httptest.NewRequest(tc.method, "/api/v1/projectgroups"+tc.path, strings.NewReader(`{"metadata":{"name":"core"},"spec":{"baseDomain":"example.com"}}`)))
		require.Equal(t, tc.status, rec.Code, rec.Body.String())
		if tc.status == 500 {
			assert.NotContains(t, rec.Body.String(), "sensitive database detail")
		}
	}
	rec := httptest.NewRecorder()
	groupMux(&groupStore{}).ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/projectgroups", nil))
	require.Equal(t, 200, rec.Code)
	var list v1.ProjectGroupList
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	assert.Equal(t, "ProjectGroupList", list.Kind)
	assert.NotNil(t, list.Items)
}
