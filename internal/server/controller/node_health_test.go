package controller

import (
	"context"
	"testing"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestNodeHealthReconcile(t *testing.T) {
	t.Run("fresh heartbeat stays Ready", func(t *testing.T) {
		clk := newFakeClock()
		s := newFakeNodeStore()
		s.nodes["node-1"] = NodeStatusSnapshot{
			LastHeartbeat: clk.Time.Add(-10 * time.Second), // well within 90 s
			State:         v1.NodeStateReady,
		}
		ctrl := NewNodeHealthController(zap.NewNop(), s, nil, WithClock(clk))

		res, err := ctrl.Reconcile(context.Background(), "node-1")
		require.NoError(t, err)
		assert.False(t, res.Requeue)
		assert.Empty(t, s.SetNodeStateCalls, "SetNodeState should not be called for a healthy node")
	})

	t.Run("stale heartbeat transitions to NotReady", func(t *testing.T) {
		clk := newFakeClock()
		s := newFakeNodeStore()
		s.nodes["node-1"] = NodeStatusSnapshot{
			LastHeartbeat: clk.Time.Add(-2 * NodeHeartbeatTimeout), // 180 s ago
			State:         v1.NodeStateReady,
		}
		ctrl := NewNodeHealthController(zap.NewNop(), s, nil, WithClock(clk))

		res, err := ctrl.Reconcile(context.Background(), "node-1")
		require.NoError(t, err)
		assert.False(t, res.Requeue)
		require.Len(t, s.SetNodeStateCalls, 1)
		assert.Equal(t, "node-1", s.SetNodeStateCalls[0].Name)
		assert.Equal(t, v1.NodeStateNotReady, s.SetNodeStateCalls[0].State)
		assert.Equal(t, "HeartbeatTimeout", s.SetNodeStateCalls[0].Reason)
	})

	t.Run("already NotReady with stale heartbeat is idempotent", func(t *testing.T) {
		clk := newFakeClock()
		s := newFakeNodeStore()
		s.nodes["node-1"] = NodeStatusSnapshot{
			LastHeartbeat: clk.Time.Add(-2 * NodeHeartbeatTimeout),
			State:         v1.NodeStateNotReady,
		}
		ctrl := NewNodeHealthController(zap.NewNop(), s, nil, WithClock(clk))

		res, err := ctrl.Reconcile(context.Background(), "node-1")
		require.NoError(t, err)
		assert.False(t, res.Requeue)
		assert.Empty(t, s.SetNodeStateCalls, "should not call SetNodeState when already NotReady")
	})

	t.Run("Draining node is skipped regardless of heartbeat", func(t *testing.T) {
		clk := newFakeClock()
		s := newFakeNodeStore()
		s.nodes["node-1"] = NodeStatusSnapshot{
			LastHeartbeat: clk.Time.Add(-2 * NodeHeartbeatTimeout),
			State:         v1.NodeStateDraining,
		}
		ctrl := NewNodeHealthController(zap.NewNop(), s, nil, WithClock(clk))

		res, err := ctrl.Reconcile(context.Background(), "node-1")
		require.NoError(t, err)
		assert.False(t, res.Requeue)
		assert.Empty(t, s.SetNodeStateCalls, "should not touch Draining nodes")
	})

	t.Run("recovered heartbeat transitions back to Ready", func(t *testing.T) {
		clk := newFakeClock()
		s := newFakeNodeStore()
		s.nodes["node-1"] = NodeStatusSnapshot{
			LastHeartbeat: clk.Time.Add(-10 * time.Second), // fresh heartbeat
			State:         v1.NodeStateNotReady,
		}
		ctrl := NewNodeHealthController(zap.NewNop(), s, nil, WithClock(clk))

		res, err := ctrl.Reconcile(context.Background(), "node-1")
		require.NoError(t, err)
		assert.False(t, res.Requeue)
		require.Len(t, s.SetNodeStateCalls, 1)
		assert.Equal(t, "node-1", s.SetNodeStateCalls[0].Name)
		assert.Equal(t, v1.NodeStateReady, s.SetNodeStateCalls[0].State)
		assert.Equal(t, "AgentReady", s.SetNodeStateCalls[0].Reason)
	})

	t.Run("node not found returns without error", func(t *testing.T) {
		s := newFakeNodeStore()
		// Do not add "node-1" — GetNodeStatus will return store.ErrNotFound.
		ctrl := NewNodeHealthController(zap.NewNop(), s, nil)

		res, err := ctrl.Reconcile(context.Background(), "node-1")
		// NodeHealthController treats ErrNotFound as a no-op: the node was
		// deleted between Seed and Reconcile, which is a normal race.
		require.NoError(t, err)
		assert.False(t, res.Requeue)
		assert.Empty(t, s.SetNodeStateCalls)
	})
}

// The heartbeat timeout is exclusive: at T a node is still Ready, at T+1ns it is not.
func TestNodeHeartbeatTimeoutBoundary(t *testing.T) {
	tests := []struct {
		name  string
		state v1.NodeState
		age   time.Duration
		want  v1.NodeState // empty: the state must not be written
	}{
		{"Ready just before the timeout stays Ready", v1.NodeStateReady, NodeHeartbeatTimeout - 1, ""},
		{"Ready exactly at the timeout stays Ready", v1.NodeStateReady, NodeHeartbeatTimeout, ""},
		{"Ready just past the timeout becomes NotReady", v1.NodeStateReady, NodeHeartbeatTimeout + 1, v1.NodeStateNotReady},
		{"NotReady just before the timeout recovers", v1.NodeStateNotReady, NodeHeartbeatTimeout - 1, v1.NodeStateReady},
		{"NotReady exactly at the timeout recovers", v1.NodeStateNotReady, NodeHeartbeatTimeout, v1.NodeStateReady},
		{"NotReady just past the timeout stays NotReady", v1.NodeStateNotReady, NodeHeartbeatTimeout + 1, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clk := newFakeClock()
			s := newFakeNodeStore()
			s.nodes["node-1"] = NodeStatusSnapshot{LastHeartbeat: clk.Time.Add(-tt.age), State: tt.state}
			ctrl := NewNodeHealthController(zap.NewNop(), s, nil, WithClock(clk))

			_, err := ctrl.Reconcile(context.Background(), "node-1")
			require.NoError(t, err)
			if tt.want == "" {
				assert.Empty(t, s.SetNodeStateCalls)
				return
			}
			require.Len(t, s.SetNodeStateCalls, 1)
			assert.Equal(t, tt.want, s.SetNodeStateCalls[0].State)
		})
	}
}
