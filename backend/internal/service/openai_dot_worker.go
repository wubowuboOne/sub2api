package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

type openAIDotWorker struct {
	mu      sync.Mutex
	process *openAIDotWorkerProcess
	closed  bool
}

type openAIDotWorkerProcess struct {
	client *http.Client
	stdin  io.Closer
	done   chan struct{}
}

func (w *openAIDotWorker) Do(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	client, err := w.client()
	if err != nil {
		return nil, err
	}
	return client.Do(req)
}

func (s *OpenAIGatewayService) CloseOpenAIDotWorker() error {
	w := &s.dotBridgeWorker
	w.mu.Lock()
	w.closed = true
	process := w.process
	w.mu.Unlock()
	if process == nil {
		return nil
	}
	return process.close()
}

func (p *openAIDotWorkerProcess) close() error {
	_ = p.stdin.Close()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case <-p.done:
		return nil
	case <-timer.C:
		return errors.New("timed out stopping Dot Cloud worker")
	}
}

func (w *openAIDotWorker) client() (*http.Client, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil, errors.New("Dot Cloud worker is closed")
	}
	if w.process != nil {
		select {
		case <-w.process.done:
		default:
			return w.process.client, nil
		}
	}
	if runtime.GOOS == "windows" {
		return nil, errors.New("embedded Dot Cloud requires a Unix runtime, such as the Sub2API Docker image")
	}
	executable, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("locate Sub2API executable: %w", err)
	}
	worker := filepath.Join(filepath.Dir(executable), "dot-bridge", "server.mjs")
	process, err := startOpenAIDotWorker(worker)
	if err != nil {
		return nil, err
	}
	w.process = process
	return process.client, nil
}

func startOpenAIDotWorker(script string) (_ *openAIDotWorkerProcess, resultErr error) {
	if _, err := os.Stat(script); err != nil {
		return nil, fmt.Errorf("locate packaged Dot Cloud worker: %w", err)
	}
	dir, err := os.MkdirTemp("", "sub2api-dot-")
	if err != nil {
		return nil, fmt.Errorf("create Dot Cloud socket directory: %w", err)
	}
	socket := filepath.Join(dir, "worker.sock")
	cleanup := func() {
		_ = os.Remove(socket)
		_ = os.Remove(dir)
	}
	defer func() {
		if resultErr != nil {
			cleanup()
		}
	}()

	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("listen on private Dot Cloud socket: %w", err)
	}
	// Go creates the socket inside its 0700 directory. Node inherits the
	// listening descriptor, so the first request can queue during startup.
	listener.SetUnlinkOnClose(false)
	defer listener.Close()
	listenerFile, err := listener.File()
	if err != nil {
		return nil, fmt.Errorf("duplicate Dot Cloud listener: %w", err)
	}
	defer listenerFile.Close()

	cmd := exec.Command("node", script)
	cmd.ExtraFiles = []*os.File{listenerFile}
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	// The worker needs transport settings, but must not inherit database or
	// gateway secrets from the Sub2API environment.
	cmd.Env = []string{"NODE_ENV=production"}
	for _, name := range []string{"DOT_BRIDGE_DEFAULT_EFFORT", "DOT_BRIDGE_DEFAULT_SERVICE_TIER", "NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "SSL_CERT_DIR", "TZ"} {
		if value, ok := os.LookupEnv(name); ok {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
	}
	// Holding the write end keeps the worker alive. The OS closes it when
	// Sub2API exits, which also stops the worker if the parent was killed.
	parentLifetime, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("create Dot Cloud lifetime pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = parentLifetime.Close()
		return nil, fmt.Errorf("start packaged Dot Cloud worker: %w", err)
	}

	dialer := net.Dialer{Timeout: 10 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socket)
		},
		MaxIdleConns:    16,
		IdleConnTimeout: 30 * time.Second,
	}
	process := &openAIDotWorkerProcess{
		client: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		stdin: parentLifetime,
		done:  make(chan struct{}),
	}
	go func() {
		_ = cmd.Wait()
		transport.CloseIdleConnections()
		cleanup()
		close(process.done)
	}()
	return process, nil
}
