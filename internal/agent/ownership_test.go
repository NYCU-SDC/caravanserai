package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/agent/backup"
	"NYCU-SDC/caravanserai/internal/agent/docker"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// The backup started under uid-1, generation 7, on node-a.
func TestResolveComparesAgainstTheAssignmentTheBackupStartedUnder(t *testing.T) {
	for name, tc := range map[string]struct {
		uid        string
		phase      v1.ProjectPhase
		nodeRef    string
		generation int64
		want       backup.Ownership
	}{
		"same assignment":            {"uid-1", v1.ProjectPhaseRunning, "node-a", 7, backup.OwnershipRetained},
		"moved away and back":        {"uid-1", v1.ProjectPhaseRunning, "node-a", 9, backup.OwnershipReassigned},
		"on another node":            {"uid-1", v1.ProjectPhaseRunning, "node-b", 8, backup.OwnershipReassigned},
		"released":                   {"uid-1", v1.ProjectPhasePending, "", 7, backup.OwnershipLost},
		"terminating":                {"uid-1", v1.ProjectPhaseTerminating, "node-a", 7, backup.OwnershipTerminating},
		"recreated, same node":       {"uid-2", v1.ProjectPhaseRunning, "node-a", 1, backup.OwnershipLost},
		"recreated, same generation": {"uid-2", v1.ProjectPhaseRunning, "node-a", 7, backup.OwnershipLost},
		"recreated, being deleted":   {"uid-2", v1.ProjectPhaseTerminating, "node-a", 7, backup.OwnershipLost},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				require.NoError(t, json.NewEncoder(w).Encode(v1.Project{
					ObjectMeta: v1.ObjectMeta{Name: "blog", Namespace: "default", UID: tc.uid},
					Status:     v1.ProjectStatus{Phase: tc.phase, NodeRef: tc.nodeRef, AssignmentGeneration: tc.generation},
				}))
			}))
			defer server.Close()

			resolver := NewOwnershipResolver(NewClient(zap.NewNop(), server.URL, "node-a"), "node-a", zap.NewNop())

			got := resolver.Resolve(context.Background(), backup.ResourceKey{Namespace: "default", Name: "blog"}, "uid-1", 7)

			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.want == backup.OwnershipRetained, backup.ShouldRestartContainers(backup.ExitSuccess, got),
				"only the assignment the backup started under may be restarted")
		})
	}
}

func TestResolveSeparatesAGoneProjectFromAnUnreachableServer(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	defer gone.Close()
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failing.Close()
	key := backup.ResourceKey{Namespace: "default", Name: "blog"}

	assert.Equal(t, backup.OwnershipLost,
		NewOwnershipResolver(NewClient(zap.NewNop(), gone.URL, "node-a"), "node-a", zap.NewNop()).Resolve(context.Background(), key, "uid-1", 7))
	assert.Equal(t, backup.OwnershipUnknown,
		NewOwnershipResolver(NewClient(zap.NewNop(), failing.URL, "node-a"), "node-a", zap.NewNop()).Resolve(context.Background(), key, "uid-1", 7))
}

// When the agent cannot learn what it owns, it stops and removes nothing.
func TestReconcileProjects_UnknownOwnershipPreservesLocalWorkloads(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		body        string
		wantStopped bool
	}{
		{
			name:   "server unavailable",
			status: http.StatusServiceUnavailable,
			body:   `{"error":"temporarily unavailable"}`,
		},
		{
			name:   "invalid ownership response",
			status: http.StatusOK,
			body:   `{"items":`,
		},
		{
			name:        "confirmed empty ownership",
			status:      http.StatusOK,
			body:        `{"items":[]}`,
			wantStopped: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/v1/projects", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)
			client := NewClient(zap.NewNop(), server.URL, "test-node")

			local := identityUID("default", "running-app", "app-uid")
			runtime, record := newSweepFixture(local)
			routes := &recordingRoutes{}
			tracker := newOrphanTracker(&fakeClock{now: time.Unix(1700000000, 0)})

			reconcileProjects(context.Background(), client, runtime, routes, nil, tracker, nil, nil, zap.NewNop())

			if tc.wantStopped {
				assert.Equal(t, []docker.ProjectIdentity{local}, record.stopped,
					"a successful empty snapshot confirms ownership loss")
				assert.Equal(t, []string{local.Name}, routes.removedNames())
			} else {
				assert.Empty(t, record.stopped,
					"unknown ownership must not stop local workloads")
				assert.Empty(t, routes.removedNames(),
					"unknown ownership must preserve serving routes")
			}
			assert.Empty(t, record.removed, "local resources must not be deleted on this tick")
		})
	}
}
