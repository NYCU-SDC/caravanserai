//go:build e2e

package grouped

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/test/integration/testhelper"

	"github.com/ory/dockertest/v3"
	"github.com/ory/dockertest/v3/docker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGroupedProjectIngress runs all three binaries with a disposable database
// and a private Docker daemon. Agent orphan cleanup can only see this test's
// workloads, and purging the daemon removes all of them even on failure.
func TestGroupedProjectIngress(t *testing.T) {
	dir := t.TempDir()
	build := exec.Command("go", "build", "-o", dir, "../../../cmd/cara-server", "../../../cmd/cara-agent", "../../../cmd/caractl")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	buildOutput, err := build.CombinedOutput()
	require.NoError(t, err, string(buildOutput))
	pool, dbURL, cleanup, err := testhelper.StartPostgres()
	require.NoError(t, err)
	pool.Close()
	t.Cleanup(cleanup)
	dockerPool, err := dockertest.NewPool("")
	require.NoError(t, err)
	daemon, err := dockerPool.RunWithOptions(&dockertest.RunOptions{
		Repository: "docker", Tag: "27-dind", Env: []string{"DOCKER_TLS_CERTDIR="},
		Cmd:          []string{"--host=tcp://0.0.0.0:2375", "--tls=false"},
		ExposedPorts: []string{"2375/tcp", "8081/tcp"},
		PortBindings: map[docker.Port][]docker.PortBinding{
			"2375/tcp": {{HostIP: "127.0.0.1", HostPort: ""}},
			"8081/tcp": {{HostIP: "127.0.0.1", HostPort: ""}},
		},
	}, func(h *docker.HostConfig) { h.Privileged = true; h.AutoRemove = true })
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, dockerPool.Purge(daemon)) })
	runDocker := func(input io.Reader, args ...string) (string, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "docker", args...)
		cmd.Stdin = input
		for _, entry := range os.Environ() {
			if !strings.HasPrefix(entry, "DOCKER_TLS_VERIFY=") && !strings.HasPrefix(entry, "DOCKER_CERT_PATH=") {
				cmd.Env = append(cmd.Env, entry)
			}
		}
		output, err := cmd.CombinedOutput()
		return string(output), err
	}
	dindHost := "tcp://" + daemon.GetHostPort("2375/tcp")
	require.Eventually(t, func() bool { _, err := runDocker(nil, "-H", dindHost, "info"); return err == nil }, 30*time.Second, 200*time.Millisecond, "private Docker daemon readiness")
	output, err := runDocker(nil, "-H", dindHost, "pull", "nginx:alpine")
	require.NoError(t, err, output)
	gateway, err := runDocker(nil, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.Gateway}}{{end}}", daemon.Container.ID)
	require.NoError(t, err)
	gateway = strings.TrimSpace(gateway)
	require.NotEmpty(t, gateway)
	nodeIP, err := runDocker(nil, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", daemon.Container.ID)
	require.NoError(t, err)
	nodeIP = strings.TrimSpace(nodeIP)
	require.NotEmpty(t, nodeIP)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())
	serverURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	const adminToken = "grouped-e2e-admin"
	tokenFile := filepath.Join(dir, "admin-token")
	require.NoError(t, os.WriteFile(tokenFile, []byte(adminToken), 0600))
	logFile, err := os.Create(filepath.Join(dir, "server.log"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = logFile.Close() })
	server := exec.Command(filepath.Join(dir, "cara-server"))
	server.Dir = dir
	server.Env = []string{"PATH=" + os.Getenv("PATH"), "HOST=0.0.0.0", fmt.Sprintf("PORT=%d", port), "DATABASE_URL=" + dbURL, "BREAK_GLASS_TOKEN_FILE=" + tokenFile}
	server.Stdout = logFile
	server.Stderr = logFile
	require.NoError(t, server.Start())
	t.Cleanup(func() {
		_ = server.Process.Signal(os.Interrupt)
		done := make(chan struct{})
		go func() { _ = server.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = server.Process.Kill()
			<-done
		}
		if t.Failed() {
			data, _ := os.ReadFile(filepath.Join(dir, "server.log"))
			lines := strings.Split(string(data), "\n")
			if len(lines) > 12 {
				lines = lines[len(lines)-12:]
			}
			t.Log(strings.Join(lines, "\n"))
			output, _ := runDocker(nil, "exec", daemon.Container.ID, "cat", "/tmp/agent.log")
			t.Log(output)
		}
	})
	httpClient := &http.Client{Timeout: 2 * time.Second}
	request := func(method, path string, body []byte) (int, []byte, error) {
		req, err := http.NewRequest(method, serverURL+path, bytes.NewReader(body))
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+adminToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpClient.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		data, err := io.ReadAll(resp.Body)
		return resp.StatusCode, data, err
	}
	require.Eventually(t, func() bool { code, _, err := request("GET", "/api/v1/nodes", nil); return err == nil && code == 200 }, 20*time.Second, 100*time.Millisecond)
	code, joinBody, err := request("POST", "/api/v1/nodes/grouped-node/join-tokens", []byte(`{}`))
	require.NoError(t, err)
	require.Equal(t, 201, code, string(joinBody))
	var join struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(joinBody, &join))
	require.NotEmpty(t, join.Token)
	output, err = runDocker(strings.NewReader(join.Token), "exec", "-i", daemon.Container.ID, "sh", "-c", "umask 077; cat > /tmp/join-token")
	require.NoError(t, err, output)

	agentBinary, err := os.Open(filepath.Join(dir, "cara-agent"))
	require.NoError(t, err)
	output, err = runDocker(agentBinary, "exec", "-i", daemon.Container.ID, "sh", "-c", "cat > /tmp/cara-agent && chmod 755 /tmp/cara-agent")
	_ = agentBinary.Close()
	require.NoError(t, err, output)
	output, err = runDocker(nil, "exec", daemon.Container.ID, "sh", "-c", "ls -l /tmp/cara-agent; /tmp/cara-agent -h")
	require.NoError(t, err, output)
	output, err = runDocker(nil, "exec", "-d",
		"-e", fmt.Sprintf("SERVER_URL=http://%s:%d", gateway, port),
		"-e", "NODE_NAME=grouped-node", "-e", "JOIN_TOKEN_FILE=/tmp/join-token",
		"-e", "HEARTBEAT_INTERVAL=200ms", "-e", "PROXY_LISTEN_ADDR=0.0.0.0:8081",
		"-e", "DOCKER_HOST=unix:///var/run/docker.sock", "-e", "AGENT_DATA_ROOT=/var/lib/cara",
		"-e", "AGENT_ADVERTISE_IP="+nodeIP,
		daemon.Container.ID, "sh", "-c", "exec /tmp/cara-agent > /tmp/agent.log 2>&1")
	require.NoError(t, err, output)
	require.Eventually(t, func() bool {
		code, data, err := request("GET", "/api/v1/nodes/grouped-node", nil)
		return err == nil && code == 200 && bytes.Contains(data, []byte(`"state":"Ready"`))
	}, 30*time.Second, 100*time.Millisecond)
	ctl := func(args ...string) (string, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, filepath.Join(dir, "caractl"), append([]string{"--server", serverURL}, args...)...)
		cmd.Env = append(os.Environ(), "CARA_TOKEN="+adminToken)
		output, err := cmd.CombinedOutput()
		return string(output), err
	}
	apply := func(name string, p any, wait bool) (string, error) {
		t.Helper()
		raw, err := json.Marshal(p)
		require.NoError(t, err)
		file := filepath.Join(dir, name+".json")
		require.NoError(t, os.WriteFile(file, raw, 0600))
		args := []string{"apply", "-f", file}
		if wait {
			args = append(args, "--wait", "--timeout", "45s")
		}
		return ctl(args...)
	}
	group := v1.ProjectGroup{TypeMeta: v1.TypeMeta{APIVersion: v1.APIVersion, Kind: "ProjectGroup"}, ObjectMeta: v1.ObjectMeta{Name: "preview"}, Spec: v1.ProjectGroupSpec{BaseDomain: "preview.example.com", Lifecycle: v1.ProjectGroupLifecycle{TTLByEnvironment: map[string]string{"snapshot": "168h", "short": "20s"}}}}
	output, err = apply("group", group, false)
	require.NoError(t, err, output)
	manifest := v1.Project{TypeMeta: v1.TypeMeta{APIVersion: v1.APIVersion, Kind: "Project"}, ObjectMeta: v1.ObjectMeta{Name: "grouped-preview", Labels: map[string]string{v1.LabelEnvironment: "snapshot", v1.LabelVariant: "pr-45"}}, Spec: v1.ProjectSpec{GroupRef: "preview", Size: v1.ProjectSizeSmall, Services: []v1.ServiceDef{{Name: "web", Image: "nginx:alpine"}}, Ingress: []v1.IngressDef{{Name: "web", Target: v1.IngressTarget{Service: "web", Port: 80}}}}}
	proxyURL := "http://" + daemon.GetHostPort("8081/tcp")
	proxyStatus := func(hostname string) (int, string) {
		req, err := http.NewRequest("GET", proxyURL, nil)
		require.NoError(t, err)
		req.Host = hostname
		resp, err := httpClient.Do(req)
		if err != nil {
			return 0, ""
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}

	// This Project expires while the rest of the test runs. It starts first so
	// that waiting for its TTL and the GC scan costs as little time as possible.
	expiringManifest := manifest
	expiringManifest.Name = "grouped-expiry"
	expiringManifest.Labels = map[string]string{v1.LabelEnvironment: "short", v1.LabelVariant: "pr-99"}
	const expiringHostname = "web.pr-99.preview.example.com"
	output, err = apply("expiring-project", expiringManifest, true)
	require.NoError(t, err, output)
	output, err = ctl("get", "project", expiringManifest.Name, "-o", "json")
	require.NoError(t, err, output)
	var expiring v1.Project
	require.NoError(t, json.Unmarshal([]byte(output), &expiring))
	require.NotNil(t, expiring.Spec.ExpireAt)
	assert.True(t, expiring.Spec.ExpireAt.After(time.Now()), "the workload should run before its TTL elapses")
	status, body := proxyStatus(expiringHostname)
	require.Equal(t, 200, status, body)

	output, err = apply("project", manifest, true)
	require.NoError(t, err, output)
	output, err = ctl("get", "project", manifest.Name, "-o", "json")
	require.NoError(t, err, output)
	var project v1.Project
	require.NoError(t, json.Unmarshal([]byte(output), &project))
	const hostname = "web.pr-45.preview.example.com"
	require.Equal(t, v1.ProjectPhaseRunning, project.Status.Phase)
	assert.Equal(t, hostname, project.Spec.Ingress[0].Host)
	require.NotNil(t, project.Spec.ExpireAt)
	assert.Equal(t, "1", project.Annotations[v1.AnnotationGroupResourceVersion])
	output, err = ctl("describe", "project", manifest.Name)
	require.NoError(t, err, output)
	assert.Contains(t, output, hostname)
	assert.Contains(t, output, "Expire At:")
	assert.Contains(t, output, project.Spec.ExpireAt.Format(time.RFC3339))
	status, body = proxyStatus(hostname)
	require.Equal(t, 200, status, body)
	assert.Contains(t, body, "Welcome to nginx!")
	collision := manifest
	collision.Name = "grouped-collision"
	output, err = apply("collision", collision, false)
	require.Error(t, err)
	assert.Contains(t, output, "hostname already in use")
	manifest.Labels[v1.LabelVariant] = "pr-46"
	output, err = apply("variant-change", manifest, false)
	require.Error(t, err)
	assert.Contains(t, output, "cannot change")
	output, err = ctl("delete", "project", project.Name)
	require.NoError(t, err, output)
	require.Eventually(t, func() bool {
		code, _, err := request("GET", "/api/v1/projects/"+project.Name, nil)
		return err == nil && code == 404
	}, 30*time.Second, 200*time.Millisecond, "normal termination must finalize the Project")
	status, _ = proxyStatus(hostname)
	assert.Equal(t, 502, status, "termination must remove the old ingress route")

	// Back to the expiring Project. The periodic scan must collect it even though
	// no event announces the deadline.
	require.Eventually(t, func() bool {
		code, _, err := request("GET", "/api/v1/projects/"+expiringManifest.Name, nil)
		return err == nil && code == 404
	}, 60*time.Second, 200*time.Millisecond, "expiry GC must finalize the Project after Agent cleanup")
	status, _ = proxyStatus(expiringHostname)
	assert.Equal(t, 502, status, "expiry must remove the old route")
	output, err = runDocker(nil, "-H", dindHost, "inspect", expiringManifest.Name+"-web")
	require.Error(t, err, "expired workload container still exists: %s", output)
	output, err = apply("recreated-project", expiringManifest, false)
	require.NoError(t, err, output)
	output, err = ctl("get", "project", expiringManifest.Name, "-o", "json")
	require.NoError(t, err, output)
	var recreated v1.Project
	require.NoError(t, json.Unmarshal([]byte(output), &recreated))
	assert.NotEqual(t, expiring.UID, recreated.UID, "expiry must release the resource name and hostname")
	output, err = ctl("delete", "project", expiringManifest.Name)
	require.NoError(t, err, output)
	require.Eventually(t, func() bool {
		code, _, err := request("GET", "/api/v1/projects/"+expiringManifest.Name, nil)
		return err == nil && code == 404
	}, 30*time.Second, 200*time.Millisecond)
	output, err = ctl("delete", "projectgroup", group.Name)
	require.NoError(t, err, output)
}
