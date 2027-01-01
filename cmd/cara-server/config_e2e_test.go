//go:build e2e

package main

import (
	"bytes"
	"context"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"
	pgstore "NYCU-SDC/caravanserai/internal/store/postgres"
	"NYCU-SDC/caravanserai/test/integration/testhelper"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// runAsServer turns the re-executed test binary into cara-server.
const runAsServer = "CARA_TEST_RUN_SERVER"

// TestMain lets a test start the real entry point, with its configuration and
// controller wiring, in a child process.
func TestMain(m *testing.M) {
	if os.Getenv(runAsServer) == "1" {
		os.Args = []string{"cara-server"}
		flag.CommandLine = flag.NewFlagSet("cara-server", flag.ExitOnError)
		main()
		return
	}
	os.Exit(m.Run())
}

// newDatabase returns a store over a fresh PostgreSQL and its URL.
func newDatabase(t *testing.T) (*pgstore.Store, string) {
	t.Helper()
	pool, databaseURL, cleanup, err := testhelper.StartPostgres()
	require.NoError(t, err)
	pool.Close()
	t.Cleanup(cleanup)
	s, err := pgstore.New(context.Background(), databaseURL, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(s.Close)
	return s, databaseURL
}

// startServer runs cara-server with only env set, and stops it when the test ends.
func startServer(t *testing.T, databaseURL string, env ...string) {
	t.Helper()
	workDir := t.TempDir() // keeps the repository's .env and config files out
	configPath := filepath.Join(workDir, "config.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte("{}\n"), 0600))
	executable, err := os.Executable()
	require.NoError(t, err)

	var output bytes.Buffer
	server := exec.Command(executable)
	server.Dir = workDir
	server.Env = append([]string{
		runAsServer + "=1",
		"CARA_CONFIG=" + configPath,
		"DATABASE_URL=" + databaseURL,
		"HOST=127.0.0.1",
		"PORT=0",
	}, env...)
	server.Stdout, server.Stderr = &output, &output
	require.NoError(t, server.Start())
	done := make(chan error, 1)
	go func() { done <- server.Wait() }()
	t.Cleanup(func() {
		_ = server.Process.Signal(syscall.SIGTERM)
		select {
		case err := <-done:
			assert.NoError(t, err)
		case <-time.After(15 * time.Second):
			_ = server.Process.Kill()
			_ = <-done
			t.Error("server did not shut down after SIGTERM")
		}
		if t.Failed() {
			t.Logf("server output:\n%s", output.String())
		}
	})
}

// GRACE_EXPIRED_RELEASE=false reaches the rescheduler: an expired outage asks for a
// takeover and releases nothing.
func TestServerGraceExpiredReleaseDisabled(t *testing.T) {
	ctx := context.Background()
	s, databaseURL := newDatabase(t)

	const nodeName = "grace-config-lost-node"
	// Both timestamps are well in the past, with the outage clock after the
	// last heartbeat. No timer needs to expire while this test is running.
	heartbeat := time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, s.CreateNode(ctx, &v1.Node{
		ObjectMeta: v1.ObjectMeta{Name: nodeName},
		Spec:       v1.NodeSpec{Hostname: nodeName},
		Status: v1.NodeStatus{
			State:         v1.NodeStateNotReady,
			LastHeartbeat: heartbeat,
		},
	}))
	p := &v1.Project{
		ObjectMeta: v1.ObjectMeta{Name: "grace-config-project"},
		Spec: v1.ProjectSpec{
			Services: []v1.ServiceDef{{Name: "web", Image: "nginx:alpine"}},
			Overlap:  v1.OverlapAllow,
		},
		Status: v1.ProjectStatus{
			Phase:                v1.ProjectPhaseRunning,
			NodeRef:              nodeName,
			AssignmentGeneration: 1,
			AssignmentHistory:    v1.AssignmentHistoryKnown,
			Conditions: []v1.Condition{{
				Type:               v1.ConditionTypeNotReadyAt,
				Status:             v1.ConditionTrue,
				LastTransitionTime: heartbeat.Add(time.Hour),
			}},
		},
	}
	require.NoError(t, s.CreateProject(ctx, p))

	startServer(t, databaseURL, "GRACE_EXPIRED_RELEASE=false", "RUNNING_GRACE_PERIOD=1s")

	var observed *v1.Project
	var err error
	var takeover *v1.Condition
	// Wait for an actual release decision, rather than treating an unchanged
	// assignment as success before the controller has had a chance to run.
	require.Eventually(t, func() bool {
		observed, err = s.GetProject(ctx, p.Name)
		if err != nil {
			return false
		}
		for i := range observed.Status.Conditions {
			c := &observed.Status.Conditions[i]
			if c.Type == v1.ConditionTypeTakeoverRequired && c.Status == v1.ConditionTrue {
				takeover = c
				return true
			}
		}
		return observed.Status.Phase != v1.ProjectPhaseRunning || observed.Status.NodeRef != nodeName
	}, 30*time.Second, 20*time.Millisecond, "server must process the expired outage")

	assert.Equal(t, v1.ProjectPhaseRunning, observed.Status.Phase,
		"disabling grace-expired release must keep the project running on its original assignment")
	assert.Equal(t, nodeName, observed.Status.NodeRef)
	assert.Equal(t, int64(1), observed.Status.AssignmentGeneration)
	require.NotNil(t, takeover, "without stop evidence, the server must require an authorized takeover")
	assert.Equal(t, "WorkloadStopUnconfirmed", takeover.Reason)
	assert.Empty(t, observed.Status.Recovery.NodesOwingCleanup(), "the assignment must not have been released")
}

// TERMINATING_TIMEOUT reaches the termination controller, independently of the
// running grace period.
func TestServerUsesTerminatingTimeout(t *testing.T) {
	ctx := context.Background()
	s, databaseURL := newDatabase(t)

	const nodeName, projectName = "timeout-node", "timeout-project"
	now := time.Now().UTC()
	require.NoError(t, s.CreateNode(ctx, &v1.Node{
		ObjectMeta: v1.ObjectMeta{Name: nodeName},
		Status: v1.NodeStatus{
			State:         v1.NodeStateNotReady,
			LastHeartbeat: now.Add(-time.Hour),
		},
	}))
	project := &v1.Project{
		ObjectMeta: v1.ObjectMeta{Name: projectName},
		Status: v1.ProjectStatus{
			Phase:                v1.ProjectPhaseTerminating,
			NodeRef:              nodeName,
			AssignmentGeneration: 1,
			Conditions: []v1.Condition{{
				Type:               v1.ConditionTypeTerminatingAt,
				Status:             v1.ConditionTrue,
				Reason:             "NodeNotReady",
				LastTransitionTime: now.Add(-time.Minute),
			}},
		},
	}
	require.NoError(t, s.CreateProject(ctx, project))

	startServer(t, databaseURL, "TERMINATING_TIMEOUT=1s", "RUNNING_GRACE_PERIOD=24h")

	// The seeded clock is well past the configured termination timeout,
	// but well inside both the default timeout and the running grace period.
	// Only process startup/reconciliation is awaited; no timeout must elapse.
	require.Eventually(t, func() bool {
		got, err := s.GetProject(ctx, projectName)
		if err != nil {
			return false
		}
		for _, condition := range got.Status.Conditions {
			if condition.Type == v1.ConditionTypeTerminationBlocked && condition.Status == v1.ConditionTrue {
				return true
			}
		}
		return false
	}, 30*time.Second, 20*time.Millisecond,
		"the server must use TERMINATING_TIMEOUT independently of RUNNING_GRACE_PERIOD")

	got, err := s.GetProject(ctx, projectName)
	require.NoError(t, err)
	require.Equal(t, v1.ProjectPhaseTerminating, got.Status.Phase)
	require.Equal(t, project.UID, got.UID)
	require.Equal(t, nodeName, got.Status.NodeRef)
	require.Equal(t, int64(1), got.Status.AssignmentGeneration)
}
