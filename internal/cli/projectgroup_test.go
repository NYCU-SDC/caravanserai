package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1 "NYCU-SDC/caravanserai/api/v1"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestProjectGroupClientApply(t *testing.T) {
	for _, update := range []bool{false, true} {
		var methods []string
		group := v1.ProjectGroup{ObjectMeta: v1.ObjectMeta{Name: "core"}, Spec: v1.ProjectGroupSpec{BaseDomain: "example.com"}}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			methods = append(methods, r.Method)
			assert.Equal(t, "Bearer group-token", r.Header.Get("Authorization"))
			assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
			if r.Method == "POST" {
				assert.Equal(t, "/api/v1/projectgroups", r.URL.Path)
				if update {
					w.WriteHeader(409)
					return
				}
				w.WriteHeader(201)
			} else {
				assert.Equal(t, "/api/v1/projectgroups/core", r.URL.Path)
			}
			_ = json.NewEncoder(w).Encode(group)
		}))
		client := NewClientWithToken(server.URL, "group-token")
		group.Kind = "ProjectGroup"
		raw, err := json.Marshal(group)
		require.NoError(t, err)
		result, err := client.ApplyResource(context.Background(), raw)
		require.NoError(t, err)
		assert.Equal(t, !update, result.Created)
		assert.Equal(t, group.Spec, result.Resource.(v1.ProjectGroup).Spec)
		if update {
			assert.Equal(t, []string{"POST", "PUT"}, methods)
		} else {
			assert.Equal(t, []string{"POST"}, methods)
		}
		server.Close()
	}
}

func TestProjectGroupClientPropagatesErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(500)
		_, _ = w.Write([]byte(`{"title":"Internal Server Error","status":500}`))
	}))
	defer server.Close()
	client := NewClient(server.URL)
	ctx := context.Background()
	_, err := client.ApplyResource(ctx, []byte(`{"kind":"ProjectGroup"}`))
	require.Error(t, err)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 500, apiErr.StatusCode)
	_, err = client.GetProjectGroups(ctx)
	require.Error(t, err)
	_, err = client.GetProjectGroup(ctx, "missing")
	require.Error(t, err)
	require.Error(t, client.DeleteProjectGroup(ctx, "missing"))
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = client.GetProjectGroup(canceled, "core")
	require.ErrorIs(t, err, context.Canceled)
}

func TestProjectGroupOutput(t *testing.T) {
	group := v1.ProjectGroup{
		TypeMeta:   v1.TypeMeta{APIVersion: v1.APIVersion, Kind: "ProjectGroup"},
		ObjectMeta: v1.ObjectMeta{Name: "core", UID: "group-uid", Namespace: "default", ResourceVersion: 7},
		Spec:       v1.ProjectGroupSpec{BaseDomain: "example.com", Defaults: v1.ProjectGroupDefaults{IngressScope: v1.IngressScopeInternal}, Lifecycle: v1.ProjectGroupLifecycle{TTLByEnvironment: map[string]string{"snapshot": "168h"}}},
	}
	for _, format := range []string{"table", "json", "yaml"} {
		var out bytes.Buffer
		printer := &Printer{Format: format, Out: &out}
		require.NoError(t, printer.PrintAny(group))
		assert.Contains(t, out.String(), "example.com")
		assert.Contains(t, out.String(), "core")
		if format != "table" {
			var decoded v1.ProjectGroup
			if format == "json" {
				require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
			} else {
				require.NoError(t, yaml.Unmarshal(out.Bytes(), &decoded))
			}
			assert.Equal(t, group.Spec, decoded.Spec)
		}
		out.Reset()
		require.NoError(t, printer.PrintProjectGroupList(v1.ProjectGroupList{Items: []v1.ProjectGroup{group}}))
		assert.Contains(t, out.String(), "example.com")
	}
	var out bytes.Buffer
	describeProjectGroup(&out, &group, 2)
	for _, text := range []string{"Resource Version", "7", "Base Domain", "example.com", "Default Ingress Scope", "Internal", "TTL by Environment", "snapshot", "168h", "Referencing Projects", "2"} {
		assert.Contains(t, out.String(), text)
	}
	cmd := &cobra.Command{}
	out.Reset()
	cmd.SetOut(&out)
	printApplyConfirmation(cmd, ApplyResult{Resource: group, Created: true})
	assert.Equal(t, "projectgroup/core created\n", out.String())
	out.Reset()
	printApplyConfirmation(cmd, ApplyResult{Resource: group})
	assert.Equal(t, "projectgroup/core configured\n", out.String())
}

func TestProjectGroupCommands(t *testing.T) {
	group := v1.ProjectGroup{ObjectMeta: v1.ObjectMeta{Name: "core"}, Spec: v1.ProjectGroupSpec{BaseDomain: "example.com"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/projectgroups/core":
			_ = json.NewEncoder(w).Encode(group)
		case "GET /api/v1/projectgroups":
			_ = json.NewEncoder(w).Encode(v1.ProjectGroupList{Items: []v1.ProjectGroup{group}})
		case "GET /api/v1/projects":
			_ = json.NewEncoder(w).Encode(v1.ProjectList{Items: []v1.Project{
				{Spec: v1.ProjectSpec{GroupRef: "core"}},
				{Spec: v1.ProjectSpec{GroupRef: "core"}, Status: v1.ProjectStatus{Phase: v1.ProjectPhaseTerminating}},
				{Spec: v1.ProjectSpec{GroupRef: "other"}},
			}})
		case "DELETE /api/v1/projectgroups/core":
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	defer server.Close()
	for _, args := range [][]string{
		{"get", "projectgroup"}, {"get", "projectgroups", "core"},
		{"describe", "projectgroup", "core"}, {"delete", "projectgroups", "core"},
	} {
		var out bytes.Buffer
		root := &cobra.Command{}
		root.PersistentFlags().String("server", server.URL, "")
		root.PersistentFlags().String("output", "table", "")
		root.SetOut(&out)
		root.AddCommand(NewGetCmd(), NewDescribeCmd(), NewDeleteCmd())
		root.SetArgs(args)
		require.NoError(t, root.Execute())
		assert.Contains(t, out.String(), "core")
		if args[0] == "describe" {
			assert.Contains(t, out.String(), "Referencing Projects:")
			assert.True(t, strings.HasSuffix(strings.TrimSpace(out.String()), "2"), out.String())
		}
	}
}
