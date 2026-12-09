package service

import (
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAIDotBridgeWorkerUnixSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the packaged Docker worker uses a Unix listener descriptor")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is not installed")
	}
	bridgeDir := filepath.Join("..", "..", "..", "deploy", "dot-bridge")
	if _, err := os.Stat(filepath.Join(bridgeDir, "node_modules", "node-fetch", "package.json")); os.IsNotExist(err) {
		t.Skip("run npm ci in deploy/dot-bridge to install worker dependencies")
	}
	worker, err := startOpenAIDotWorker(filepath.Join(bridgeDir, "server.mjs"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, worker.close()) })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	for _, tc := range []struct {
		method string
		path   string
		status int
		body   string
	}{
		{http.MethodGet, "/healthz", http.StatusOK, `{"ok":true}`},
		{http.MethodPost, openAIDotBridgePath, http.StatusUnauthorized, "OpenAI OAuth access token is missing"},
	} {
		req, err := http.NewRequestWithContext(ctx, tc.method, "http://dot.invalid"+tc.path, nil)
		require.NoError(t, err)
		resp, err := worker.client.Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		require.NoError(t, err)
		require.Equal(t, tc.status, resp.StatusCode, string(body))
		require.Contains(t, string(body), tc.body)
	}
}
