//go:build e2e

package integration

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/agent"
	"NYCU-SDC/caravanserai/internal/headscale"
	"NYCU-SDC/caravanserai/internal/server/handler"
	tokenhandler "NYCU-SDC/caravanserai/internal/server/handler/token"

	"github.com/NYCU-SDC/summer/pkg/middleware"
	"github.com/NYCU-SDC/summer/pkg/problem"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// TestNodeJoinWithSettings: a join hands out the Node's settings, and a
// Headscale that is down or a refused token uses nothing up.
func TestNodeJoinWithSettings(t *testing.T) {
	headscaleDown := true
	issuedFor := []string{}
	objectStore := &v1.NodeObjectStore{Endpoint: "https://s3", Bucket: "b", AccessKey: "ak", SecretKey: "sk"}
	h := tokenhandler.NewHandler(zap.NewNop(), suite.store, problem.NewWithMapping(handler.NewProblemMapping())).
		WithNodeSettings(tokenhandler.NodeSettings{
			HeadscaleURL: "http://hs:8080",
			IssuePreAuthKey: func(_ context.Context, node string, _ time.Duration) (headscale.PreAuthKey, error) {
				if headscaleDown {
					return headscale.PreAuthKey{}, errors.New("connection refused")
				}
				issuedFor = append(issuedFor, node)
				return headscale.PreAuthKey{Key: "pre-auth"}, nil
			},
			ObjectStore: objectStore,
		})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, middleware.NewSet())
	ts := httptest.NewServer(mux)
	defer ts.Close()
	client := func(node string) *agent.Client { return agent.NewClient(zap.NewNop(), ts.URL, node) }
	ctx := context.Background()

	token := issueJoinToken(t, "settings-a", "").Token

	_, err := client("settings-a").JoinWithSettings(ctx, token)
	require.ErrorContains(t, err, "the join token is still valid")
	assert.NotErrorIs(t, err, agent.ErrJoinRefused)

	headscaleDown = false
	_, err = client("settings-b").JoinWithSettings(ctx, token)
	require.ErrorIs(t, err, agent.ErrJoinRefused, "a token for another Node")
	assert.Empty(t, issuedFor, "no overlay key for a refused join")

	joined, err := client("settings-a").JoinWithSettings(ctx, token)
	require.NoError(t, err, "the two failures did not use the token")
	assert.Equal(t, &v1.NodeOverlay{HeadscaleURL: "http://hs:8080", PreauthKey: "pre-auth"}, joined.Overlay)
	assert.Equal(t, objectStore, joined.ObjectStore)
	assert.Equal(t, []string{"settings-a"}, issuedFor)

	_, err = client("settings-a").JoinWithSettings(ctx, token)
	require.ErrorIs(t, err, agent.ErrJoinRefused, "a join token works once")
	assert.Len(t, issuedFor, 1)

	// An Agent that trades JOIN_TOKEN_FILE itself needs no Headscale.
	headscaleDown = true
	_, err = client("settings-a").Join(ctx, issueJoinToken(t, "settings-a", "").Token)
	require.NoError(t, err)
}
