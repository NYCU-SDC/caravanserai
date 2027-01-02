package authz

import (
	"context"
	"errors"
	"net/http"
	"testing"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/server/auth"
)

var ci = &auth.Principal{Kind: v1.APITokenKindCI, Name: "shop-preview", ProjectGroup: "shop"}

func TestCIRoutesAreDenyByDefault(t *testing.T) {
	for _, pattern := range NodeRoutes() {
		if ciRoutes[pattern] {
			continue
		}
		method, path := splitPattern(pattern)
		if code, _, reached := serve(t, fixture(), ci, method, path); code != http.StatusForbidden || reached {
			t.Errorf("%s as ci = %d (reached %v), want 403", pattern, code, reached)
		}
	}
	for _, path := range []string{"/api/v1/projects/mine/services/web/logs", "/api/v1/projects/mine/services/web/forward/80"} {
		if code, _, _ := serve(t, fixture(), ci, http.MethodGet, path); code != http.StatusForbidden {
			t.Errorf("GET %s as ci = %d, want 403", path, code)
		}
	}
	if code, _, reached := serve(t, fixture(), ci, http.MethodPost, "/api/v1/projects"); code != http.StatusOK || !reached {
		t.Errorf("create project as ci = %d, want the handler to decide", code)
	}
}

// A kind added later must not pass through as an admin.
func TestUnknownKindIsRefused(t *testing.T) {
	p := &auth.Principal{Kind: "robot", Name: "x"}
	if code, _, reached := serve(t, fixture(), p, http.MethodGet, "/api/v1/projects"); code != http.StatusForbidden || reached {
		t.Fatalf("unknown kind = %d (reached %v), want 403", code, reached)
	}
}

func TestCheckCIManifest(t *testing.T) {
	in := func(group string, secrets ...string) *v1.Project {
		p := project("p", "", v1.ProjectPhasePending, secrets...)
		p.Spec.GroupRef = group
		return p
	}
	plainEnv := in("shop")
	plainEnv.Spec.Services = []v1.ServiceDef{{Name: "web", Env: []v1.EnvVar{
		{Name: "MODE", Value: "prod"},
		{Name: "EMPTY", ValueFrom: &v1.EnvVarSource{}},
	}}}
	cases := []struct {
		name    string
		caller  *auth.Principal
		project *v1.Project
		refused bool
	}{
		{"its own Group", ci, in("shop"), false},
		{"another Group", ci, in("blog"), true},
		{"no Group", ci, in(""), true},
		{"a token with no Group matches nothing", &auth.Principal{Kind: v1.APITokenKindCI, Name: "x"}, in(""), true},
		{"a Secret reference", ci, in("shop", "db-password"), true},
		{"env values that come from no Secret", ci, plainEnv, false},
		{"an admin uses Secrets anywhere", admin, in("", "db-password"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckCIManifest(auth.WithPrincipal(context.Background(), *tc.caller), tc.project)
			if errors.Is(err, ErrForbidden) != tc.refused {
				t.Fatalf("err = %v, want refused %v", err, tc.refused)
			}
		})
	}
}

func splitPattern(pattern string) (method, path string) {
	for i := range pattern {
		if pattern[i] == ' ' {
			return pattern[:i], pattern[i+1:]
		}
	}
	return "", pattern
}
