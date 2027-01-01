//go:build e2e

// Package headscale_test runs the Headscale client against a real Headscale: a
// fake server accepted a request the real one refuses.
package headscale_test

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"NYCU-SDC/caravanserai/internal/headscale"

	"github.com/ory/dockertest/v3"
	"github.com/ory/dockertest/v3/docker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestCreatePreAuthKeyOnRealHeadscale(t *testing.T) {
	config, err := filepath.Abs("../../../deploy/dev/headscale/config.yaml")
	require.NoError(t, err)
	pool, err := dockertest.NewPool("")
	require.NoError(t, err)
	pool.MaxWait = time.Minute

	// The version docker-compose.yaml pins.
	hs, err := pool.RunWithOptions(&dockertest.RunOptions{
		Repository:   "headscale/headscale",
		Tag:          "v0.29.2",
		Cmd:          []string{"serve"},
		Mounts:       []string{config + ":/etc/headscale/config.yaml:ro"},
		ExposedPorts: []string{"8080/tcp"},
	}, func(c *docker.HostConfig) { c.AutoRemove = true })
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Purge(hs) })

	var out bytes.Buffer
	require.NoError(t, pool.Retry(func() error {
		out.Reset()
		code, err := hs.Exec([]string{"headscale", "apikeys", "create", "--expiration", "1h"}, dockertest.ExecOptions{StdOut: &out})
		if err == nil && code != 0 {
			err = assert.AnError
		}
		return err
	}))
	lines := strings.Fields(out.String())
	require.NotEmpty(t, lines)

	c := headscale.NewHTTPClient("http://"+hs.GetHostPort("8080/tcp"), lines[len(lines)-1], zap.NewNop())
	req := headscale.CreatePreAuthKeyRequest{User: "cara-node", Expiration: time.Now().Add(time.Hour)}

	// The first call creates the user, the second finds it.
	first, err := c.CreatePreAuthKey(context.Background(), req)
	require.NoError(t, err)
	second, err := c.CreatePreAuthKey(context.Background(), req)
	require.NoError(t, err)
	assert.NotEmpty(t, first.Key)
	assert.NotEqual(t, first.Key, second.Key)
}
