//go:build e2e

package integration

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestProjectGroupCLILifecycle drives the actual CLI against the suite's
// disposable PostgreSQL and authenticated server, without direct store writes.
func TestProjectGroupCLILifecycle(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "caractl")
	build := exec.Command("go", "build", "-o", binary, "../../cmd/caractl")
	output, err := build.CombinedOutput()
	require.NoError(t, err, string(output))
	run := func(args ...string) (string, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		command := exec.CommandContext(ctx, binary, append([]string{"--server", suite.serverURL}, args...)...)
		command.Env = append(os.Environ(), "CARA_TOKEN="+testAdminToken)
		output, err := command.CombinedOutput()
		return string(output), err
	}
	mustRun := func(args ...string) string {
		t.Helper()
		output, err := run(args...)
		require.NoError(t, err, output)
		return output
	}
	const name = "e2e-projectgroup-cli"
	groupFile := filepath.Join(dir, "group.yaml")
	sample, err := os.ReadFile("../../examples/projectgroup.yaml")
	require.NoError(t, err)
	manifest := strings.Replace(string(sample), "name: core-system", "name: "+name, 1)
	require.NoError(t, os.WriteFile(groupFile, []byte(manifest), 0600))
	t.Cleanup(func() { _, _ = run("delete", "project", name); _, _ = run("delete", "projectgroup", name) })
	assert.Contains(t, mustRun("apply", "-f", groupFile), "projectgroup/"+name+" created")
	assert.Contains(t, mustRun("get", "projectgroups"), name)
	var group v1.ProjectGroup
	require.NoError(t, json.Unmarshal([]byte(mustRun("get", "projectgroup", name, "-o", "json")), &group))
	assert.Equal(t, "core-system.sdc.nycu.club", group.Spec.BaseDomain)
	assert.Equal(t, "168h", group.Spec.Lifecycle.TTLByEnvironment["snapshot"])
	assert.NotEmpty(t, group.UID)
	assert.Equal(t, int64(1), group.ResourceVersion)
	description := mustRun("describe", "projectgroup", name)
	assert.Contains(t, description, "Default Ingress Scope:")
	assert.Contains(t, description, "Internal")
	assert.Contains(t, description, "snapshot=168h")
	assert.Regexp(t, regexp.MustCompile(`Referencing Projects:\s+0`), description)

	projectFile := filepath.Join(dir, "project.yaml")
	require.NoError(t, os.WriteFile(projectFile, []byte(`apiVersion: caravanserai/v1
kind: Project
metadata:
  name: `+name+`
  labels:
    caravanserai.io/environment: snapshot
    caravanserai.io/variant: pr-7
spec:
  groupRef: `+name+`
  services:
    - name: web
      image: nginx:alpine
  ingress:
    - name: web
      host: api
      target:
        service: web
        port: 80
      access:
        scope: Internal
`), 0600))
	mustRun("apply", "-f", projectFile)
	var project v1.Project
	require.NoError(t, json.Unmarshal([]byte(mustRun("get", "project", name, "-o", "json")), &project))
	assert.Equal(t, name, project.Spec.GroupRef)
	require.Len(t, project.Spec.Ingress, 1)
	assert.Equal(t, "api", project.Spec.Ingress[0].Host, "stage one must not resolve hostnames")
	assert.Nil(t, project.Spec.ExpireAt, "stage one must not apply TTL defaults")
	assert.Empty(t, project.Annotations["caravanserai.io/group-resource-version"])
	assert.Regexp(t, regexp.MustCompile(`Referencing Projects:\s+1`), mustRun("describe", "projectgroup", name))
	assert.Regexp(t, regexp.MustCompile(`Group:\s+`+name), mustRun("describe", "project", name))
	outputString, err := run("delete", "projectgroup", name)
	require.Error(t, err)
	assert.Contains(t, outputString, "1 project(s)")

	manifest = strings.Replace(manifest, "core-system.sdc.nycu.club", "updated.example.com", 1)
	require.NoError(t, os.WriteFile(groupFile, []byte(manifest), 0600))
	assert.Contains(t, mustRun("apply", "-f", groupFile), "projectgroup/"+name+" configured")
	require.NoError(t, json.Unmarshal([]byte(mustRun("get", "projectgroup", name, "-o", "json")), &group))
	assert.Equal(t, "updated.example.com", group.Spec.BaseDomain)
	assert.Equal(t, int64(2), group.ResourceVersion)
	var after v1.Project
	require.NoError(t, json.Unmarshal([]byte(mustRun("get", "project", name, "-o", "json")), &after))
	assert.Equal(t, project.Spec, after.Spec, "Group policy updates must not mutate Projects")
	mustRun("delete", "project", name)
	assert.Contains(t, mustRun("delete", "projectgroup", name), "deleted")
	_, err = run("get", "projectgroup", name)
	require.Error(t, err)

	// A stored groupRef is deliberately unresolved until admission is implemented.
	mustRun("apply", "-f", projectFile)
	mustRun("delete", "project", name)
}
