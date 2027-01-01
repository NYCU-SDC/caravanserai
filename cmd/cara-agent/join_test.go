package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// joinServer answers a join with answer (or refusal when status is set) and
// reports the Node Ready once started is true.
type joinServer struct {
	status  int
	answer  v1.NodeJoined
	started bool
	joins   int
}

func (s *joinServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method + " " + r.URL.Path {
	case "POST /api/v1/nodes/node-c/join":
		s.joins++
		if s.status != 0 {
			w.WriteHeader(s.status)
			_, _ = w.Write([]byte(`{"detail":"why it failed"}`))
			return
		}
		var req v1.NodeJoinRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if !req.WithSettings || r.Header.Get("Authorization") != "Bearer join-secret" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(s.answer)
	case "GET /api/v1/nodes/node-c":
		if !s.started || r.Header.Get("Authorization") != "Bearer node-secret" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		node := v1.Node{ObjectMeta: v1.ObjectMeta{Name: "node-c"}}
		node.Status.State = v1.NodeStateReady
		node.Status.Network.OverlayIP = "100.64.0.9"
		node.Status.LastHeartbeat = time.Now()
		_ = json.NewEncoder(w).Encode(node)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// tryJoin runs a join against srv with initial as the settings file, and
// returns the file's new contents, the directory it is in and the output.
func tryJoin(t *testing.T, srv *joinServer, initial string) (env, dir, out string, err error) {
	t.Helper()
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	dir = t.TempDir()
	path := filepath.Join(dir, "agent.env")
	require.NoError(t, os.WriteFile(path, []byte(initial+"AGENT_DATA_ROOT="+dir+"/data\n"), 0o600))

	var buf bytes.Buffer
	j := joiner{
		startService: func(context.Context) error { srv.started = true; return nil },
		pollInterval: time.Millisecond, readyTimeout: 100 * time.Millisecond,
	}
	err = j.join(context.Background(), ts.URL, "node-c", "join-secret", path, &buf)
	raw, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	return string(raw), dir, buf.String(), err
}

func fullAnswer() v1.NodeJoined {
	return v1.NodeJoined{
		Token:       "node-secret",
		Overlay:     &v1.NodeOverlay{HeadscaleURL: "http://hs:8080", PreauthKey: "pre-secret"},
		ObjectStore: &v1.NodeObjectStore{Endpoint: "https://s3", Bucket: "b", AccessKey: "ak", SecretKey: "s3-secret", CACert: "PEM"},
	}
}

func TestJoinWritesEverySetting(t *testing.T) {
	env, dir, out, err := tryJoin(t, &joinServer{answer: fullAnswer()}, "# a comment\n#SERVER_URL=http://example\n")
	require.NoError(t, err)

	for _, line := range []string{
		"# a comment", "NODE_NAME=node-c", "HEADSCALE_URL=http://hs:8080",
		"HEADSCALE_PREAUTH_KEY_FILE=" + dir + "/headscale-preauth-key",
		"S3_ENDPOINT=https://s3", "S3_BUCKET=b", "S3_ACCESS_KEY=ak", "S3_SECRET_KEY=s3-secret", "S3_CA_FILE=" + dir + "/s3-ca.crt",
	} {
		assert.Contains(t, env, line+"\n")
	}
	assert.NotContains(t, env, "AGENT_ADVERTISE_IP", "the overlay address is used instead")
	for file, want := range map[string]string{
		"headscale-preauth-key": "pre-secret\n", "s3-ca.crt": "PEM", "data/identity/node-token": "node-secret\n",
	} {
		got, err := os.ReadFile(filepath.Join(dir, file))
		require.NoError(t, err)
		assert.Equal(t, want, string(got), file)
	}
	assert.Contains(t, out, "Node node-c is Ready at 100.64.0.9")
	for _, secret := range []string{"join-secret", "node-secret", "pre-secret", "s3-secret"} {
		assert.NotContains(t, out, secret)
	}
}

func TestJoinKeepsTheOperatorsSettings(t *testing.T) {
	env, _, _, err := tryJoin(t, &joinServer{answer: fullAnswer()}, "HEADSCALE_URL=http://mine\nS3_ENDPOINT=https://mine\n")
	require.NoError(t, err)
	assert.NotContains(t, env, "http://hs:8080")
	assert.NotContains(t, env, "s3-secret")
}

func TestJoinWithoutOverlaySetsTheAdvertisedAddress(t *testing.T) {
	env, _, out, err := tryJoin(t, &joinServer{answer: v1.NodeJoined{Token: "node-secret"}}, "")
	require.NoError(t, err)
	assert.Contains(t, env, "AGENT_ADVERTISE_IP=127.0.0.1\n")
	assert.Contains(t, out, "not backed up")
}

// A failed join leaves the machine as it was.
func TestJoinFailureChangesNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		hint   string
	}{
		"refused":        {http.StatusUnauthorized, "caractl node token create node-c"},
		"headscale down": {http.StatusServiceUnavailable, "why it failed"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := &joinServer{status: tc.status}
			env, dir, _, err := tryJoin(t, srv, "")
			require.ErrorContains(t, err, tc.hint)
			assert.Equal(t, "AGENT_DATA_ROOT="+dir+"/data\n", env)
			assert.NoFileExists(t, filepath.Join(dir, "data/identity/node-token"))
			assert.False(t, srv.started)
		})
	}
}

// What would fail after the join is found before it, while the token still works.
func TestJoinChecksTheMachineBeforeUsingTheToken(t *testing.T) {
	for _, initial := range []string{"NODE_NAME=node-other\n", "SERVER_URL=http://other:8080\n", "AGENT_TOKEN_FILE=/x\n"} {
		srv := &joinServer{answer: fullAnswer()}
		_, _, _, err := tryJoin(t, srv, initial)
		require.ErrorContains(t, err, "remove that line", initial)
		assert.Zero(t, srv.joins, initial)
	}
}

func TestJoinReportsAnAgentThatDoesNotStart(t *testing.T) {
	ts := httptest.NewServer(&joinServer{answer: fullAnswer()})
	defer ts.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.env")
	require.NoError(t, os.WriteFile(path, []byte("AGENT_DATA_ROOT="+dir+"\n"), 0o600))
	j := joiner{startService: func(context.Context) error { return nil }, pollInterval: time.Millisecond, readyTimeout: 20 * time.Millisecond}
	err := j.join(context.Background(), ts.URL, "node-c", "join-secret", path, &bytes.Buffer{})
	require.ErrorContains(t, err, "journalctl -u cara-agent")
}
