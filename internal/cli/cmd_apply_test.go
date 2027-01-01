package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// projectSequence serves each status in turn, then keeps serving the last.
func projectSequence(t *testing.T, statuses ...v1.ProjectStatus) *Client {
	t.Helper()
	i := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := statuses[min(i, len(statuses)-1)]
		i++
		_ = json.NewEncoder(w).Encode(v1.Project{ObjectMeta: v1.ObjectMeta{Name: "web"}, Status: s})
	}))
	t.Cleanup(srv.Close)
	return NewClient(srv.URL)
}

func TestWaitForProject(t *testing.T) {
	blocked := v1.ProjectStatus{Phase: v1.ProjectPhasePending, Conditions: []v1.Condition{{
		Type: v1.ConditionTypeSchedulingBlocked, Status: v1.ConditionTrue, Reason: "NoSuitableNode", Message: "node-b lacks cpu",
	}}}

	t.Run("returns once Running and explains the wait", func(t *testing.T) {
		client := projectSequence(t, blocked, blocked, v1.ProjectStatus{Phase: v1.ProjectPhaseRunning})
		var progress bytes.Buffer
		require.NoError(t, waitForProject(context.Background(), client, "web", 0, &progress, time.Millisecond))
		assert.Contains(t, progress.String(), "node-b lacks cpu")
		assert.Contains(t, progress.String(), "project/web Running")
		assert.Equal(t, 1, bytes.Count(progress.Bytes(), []byte("lacks cpu")), "an unchanged state is printed once")
	})

	t.Run("Failed is an error", func(t *testing.T) {
		client := projectSequence(t, v1.ProjectStatus{Phase: v1.ProjectPhaseFailed})
		var progress bytes.Buffer
		assert.ErrorContains(t, waitForProject(context.Background(), client, "web", 0, &progress, time.Millisecond), "Failed")
	})

	t.Run("a timeout reports the last reason", func(t *testing.T) {
		client := projectSequence(t, blocked)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		var progress bytes.Buffer
		err := waitForProject(ctx, client, "web", 0, &progress, time.Millisecond)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "node-b lacks cpu")
	})

	t.Run("an update waits until the Agent runs the applied revision", func(t *testing.T) {
		old := v1.ProjectStatus{Phase: v1.ProjectPhaseRunning, ObservedSpecRevision: 1}
		failed := v1.ProjectStatus{Phase: v1.ProjectPhaseRunning, ObservedSpecRevision: 1, Conditions: []v1.Condition{{
			Type: v1.ConditionTypeSpecApplied, Status: v1.ConditionFalse, Reason: "ImagePullFailed", Message: "no such image",
		}}}
		client := projectSequence(t, old, failed, v1.ProjectStatus{Phase: v1.ProjectPhaseRunning, ObservedSpecRevision: 2})
		var progress bytes.Buffer
		require.NoError(t, waitForProject(context.Background(), client, "web", 2, &progress, time.Millisecond))
		assert.Contains(t, progress.String(), "spec revision 2 not running yet (running 1)")
		assert.Contains(t, progress.String(), "ImagePullFailed: no such image")
		assert.Contains(t, progress.String(), "project/web Running\n", "done once revision 2 runs")
	})

	t.Run("a timeout on an update names the revision", func(t *testing.T) {
		client := projectSequence(t, v1.ProjectStatus{Phase: v1.ProjectPhaseRunning, ObservedSpecRevision: 1})
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		var progress bytes.Buffer
		err := waitForProject(ctx, client, "web", 2, &progress, time.Millisecond)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "phase=Running at spec revision 2")
		assert.Contains(t, err.Error(), "running 1")
	})
}

// A second resource used to be dropped while apply reported success.
func TestYAMLToJSONRefusesASecondResource(t *testing.T) {
	_, err := yamlToJSON([]byte("kind: ProjectGroup\n---\nkind: Project\n"))
	require.ErrorContains(t, err, "more than one resource")

	for _, single := range []string{"kind: Project\n", "---\nkind: Project\n", "kind: Project\n---\n", `{"kind":"Project"}`} {
		got, err := yamlToJSON([]byte(single))
		require.NoError(t, err, single)
		assert.JSONEq(t, `{"kind":"Project"}`, string(got), single)
	}
}
