package project

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"
	handlerbase "NYCU-SDC/caravanserai/internal/server/handler"
	"NYCU-SDC/caravanserai/internal/store"

	"github.com/NYCU-SDC/summer/pkg/middleware"
	"github.com/NYCU-SDC/summer/pkg/problem"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type admissionStore struct {
	projectStore
	current, written *v1.Project
	group            *v1.ProjectGroup
	groupErr         error
	writes           int
}

func (s *admissionStore) GetProject(context.Context, string) (*v1.Project, error) {
	if s.written != nil {
		return s.written, nil
	}
	if s.current == nil {
		return nil, store.ErrNotFound
	}
	return s.current, nil
}
func (s *admissionStore) GetProjectGroup(context.Context, string) (*v1.ProjectGroup, error) {
	return s.group, s.groupErr
}
func (s *admissionStore) CreateProject(_ context.Context, p *v1.Project) error {
	s.written = p
	s.writes++
	return nil
}
func (s *admissionStore) UpdateProjectSpec(ctx context.Context, p *v1.Project) error {
	return s.CreateProject(ctx, p)
}

func TestProjectAdmissionBeforeWrite(t *testing.T) {
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	for _, method := range []string{"POST", "PUT"} {
		for _, scenario := range []string{"valid", "missing group", "changed variant", "invalid effective spec", "store failure"} {
			if method == "POST" && scenario == "changed variant" {
				continue
			}
			t.Run(method+"/"+scenario, func(t *testing.T) {
				p := v1.Project{ObjectMeta: v1.ObjectMeta{Name: "preview", Labels: map[string]string{v1.LabelEnvironment: "snapshot", v1.LabelVariant: "pr-45"}}, Spec: v1.ProjectSpec{GroupRef: "core", Services: []v1.ServiceDef{{Name: "web", Image: "nginx"}}, Ingress: []v1.IngressDef{{Name: "web", Target: v1.IngressTarget{Service: "web", Port: 80}}}}}
				s := &admissionStore{group: &v1.ProjectGroup{ObjectMeta: v1.ObjectMeta{Name: "core", ResourceVersion: 2}, Spec: v1.ProjectGroupSpec{BaseDomain: "example.com", Lifecycle: v1.ProjectGroupLifecycle{TTLByEnvironment: map[string]string{"snapshot": "1h"}}}}}
				before := p
				before.Labels = map[string]string{v1.LabelEnvironment: "snapshot", v1.LabelVariant: "pr-45"}
				s.current = &before
				want := 200
				if method == "POST" {
					want = 201
				}
				switch scenario {
				case "missing group":
					s.groupErr = store.ErrNotFound
					want = 422
				case "changed variant":
					p.Labels[v1.LabelVariant] = "pr-46"
					want = 422
				case "invalid effective spec":
					p.Spec.Services = nil
					want = 400
				case "store failure":
					s.groupErr = errors.New("private database detail")
					want = 500
				}
				raw, err := json.Marshal(p)
				require.NoError(t, err)
				mux := http.NewServeMux()
				NewHandler(zap.NewNop(), s, problem.NewWithMapping(handlerbase.NewProblemMapping()), WithClock(func() time.Time { return now })).RegisterRoutes(mux, middleware.NewSet())
				path := "/api/v1/projects"
				if method == "PUT" {
					path += "/preview"
				}
				response := httptest.NewRecorder()
				mux.ServeHTTP(response, httptest.NewRequest(method, path, bytes.NewReader(raw)))
				require.Equal(t, want, response.Code, response.Body.String())
				if want < 300 {
					require.Equal(t, 1, s.writes)
					assert.Equal(t, "web.pr-45.example.com", s.written.Spec.Ingress[0].Host)
					assert.Equal(t, v1.IngressScopeInternal, s.written.Spec.Ingress[0].Access.Scope)
					assert.Equal(t, now.Add(time.Hour), *s.written.Spec.ExpireAt)
					assert.Equal(t, "2", s.written.Annotations[v1.AnnotationGroupResourceVersion])
				} else {
					assert.Zero(t, s.writes)
				}
				if want == 500 {
					assert.NotContains(t, response.Body.String(), "private database detail")
				}
			})
		}
	}
}
