//go:build e2e

package postgres_test

import (
	"context"
	"maps"
	"testing"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/store"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProjectGroupIdentityStore(t *testing.T) {
	s, _ := newE2EStore(t)
	ctx := context.Background()
	for _, full := range []bool{false, true} {
		for _, field := range []string{"groupRef", "environment", "variant", "add groupRef", "remove groupRef"} {
			t.Run(field+map[bool]string{false: " spec", true: " full"}[full], func(t *testing.T) {
				name := "identity-" + map[bool]string{false: "spec-", true: "full-"}[full] + map[string]string{"groupRef": "group", "environment": "environment", "variant": "variant", "add groupRef": "add", "remove groupRef": "remove"}[field]
				p := hostProject(name, name+".example.com")
				p.Spec.GroupRef = "core"
				p.Labels = map[string]string{v1.LabelEnvironment: "snapshot", v1.LabelVariant: "pr-45"}
				if field == "add groupRef" {
					p.Spec.GroupRef = ""
				}
				require.NoError(t, s.CreateProject(ctx, p))
				before, err := s.GetProject(ctx, name)
				require.NoError(t, err)
				next := *before
				next.Labels = maps.Clone(before.Labels)
				switch field {
				case "groupRef":
					next.Spec.GroupRef = "other"
				case "environment":
					next.Labels[v1.LabelEnvironment] = "production"
				case "variant":
					next.Labels[v1.LabelVariant] = "pr-46"
				case "add groupRef":
					next.Spec.GroupRef = "core"
				case "remove groupRef":
					next.Spec.GroupRef = ""
				}
				if full {
					err = s.UpdateProject(ctx, &next)
				} else {
					err = s.UpdateProjectSpec(ctx, &next)
				}
				require.ErrorIs(t, err, v1.ErrInvalidProjectGroup)
				after, err := s.GetProject(ctx, name)
				require.NoError(t, err)
				assert.Equal(t, before, after)
				require.ErrorIs(t, s.CreateProject(ctx, hostProject(name+"-collision", name+".example.com")), store.ErrHostnameConflict)
			})
		}
	}
	p := hostProject("grouped-restart", "restart.pr-45.example.com")
	p.Spec.GroupRef = "core"
	expiry := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	p.Spec.ExpireAt = &expiry
	require.NoError(t, s.CreateProject(ctx, p))
	restarted, err := s.RestartProject(ctx, p.Name, time.Now())
	require.NoError(t, err)
	assert.Equal(t, expiry, *restarted.Spec.ExpireAt, "restart does not run manifest admission or refresh TTL")
	assert.Equal(t, p.Spec.Ingress, restarted.Spec.Ingress, "stored FQDNs must remain usable by internal spec mutations")
}
