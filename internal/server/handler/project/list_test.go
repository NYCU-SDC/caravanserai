package project

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/server/auth"
	"NYCU-SDC/caravanserai/internal/server/authz"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// phaseListStore returns fresh slices because the handler filters them in place.
type phaseListStore struct {
	projectStore
	projects []*v1.Project
}

func (s *phaseListStore) ListProjects(context.Context) ([]*v1.Project, error) {
	return append([]*v1.Project(nil), s.projects...), nil
}

func (s *phaseListStore) ListProjectsByPhase(ctx context.Context, phase v1.ProjectPhase) ([]*v1.Project, error) {
	return s.ListProjectsByPhases(ctx, []v1.ProjectPhase{phase})
}

func (s *phaseListStore) ListProjectsByPhases(_ context.Context, phases []v1.ProjectPhase) ([]*v1.Project, error) {
	var result []*v1.Project
	for _, p := range s.projects {
		for _, phase := range phases {
			if p.Status.Phase == phase {
				result = append(result, p)
				break
			}
		}
	}
	return result, nil
}

// A node listing without a phase filter sees its Projects in every phase.
func TestNodeProjectListWithoutPhaseIncludesEveryAssignedPhase(t *testing.T) {
	s := &phaseListStore{}
	var want []string
	for _, phase := range []v1.ProjectPhase{
		v1.ProjectPhasePending,
		v1.ProjectPhaseScheduled,
		v1.ProjectPhaseRunning,
		v1.ProjectPhaseFailed,
		v1.ProjectPhaseTerminating,
		v1.ProjectPhaseTerminated,
	} {
		for _, node := range []string{"node-a", "node-b", ""} {
			name := node + "-" + string(phase)
			s.projects = append(s.projects, &v1.Project{
				ObjectMeta: v1.ObjectMeta{Name: name},
				Status:     v1.ProjectStatus{NodeRef: node, Phase: phase},
			})
			if node == "node-a" {
				want = append(want, name)
			}
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/projects", newTestHandler(s).listProjects)
	h := authz.New(zap.NewNop(), s).Wrap(mux)

	for _, path := range []string{
		"/api/v1/projects",
		"/api/v1/projects?nodeRef=node-b",
	} {
		t.Run(path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req = req.WithContext(auth.WithPrincipal(req.Context(), auth.Principal{
				Kind: v1.APITokenKindNode,
				Name: "node-a",
			}))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var list v1.ProjectList
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
			var got []string
			for _, p := range list.Items {
				got = append(got, p.Name)
			}
			require.ElementsMatch(t, want, got, "a node must see every assigned project when no phase filter is requested")
		})
	}
}
