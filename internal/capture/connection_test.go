package capture

import (
	"path/filepath"
	"testing"
	"time"
)

// non-parallel: the connection is read from the process environment.
//
// witness: internal/capture/connection.go | client.Status(ctx) → func() (ControlStatus, error) { c, cancel := context.WithTimeout(ctx, 1e9); defer cancel(); return client.Status(c) }()
func TestConnectionFromEnvironment_CPConnect_WaitsForALiveWrapperOnly(t *testing.T) {
	dir := shortSocketDir(t)
	recorder, err := NewLifecycleRecorder(dir, "cap")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = recorder.Close(CaptureComplete) })
	socket := filepath.Join(dir, "c.sock")
	server, err := StartControlServer(t.Context(), ControlServerConfig{
		SocketPath: socket, Token: "token", Recorder: recorder,
		StatusFunc: func() ControlStatus {
			time.Sleep(1200 * time.Millisecond) // a busy machine
			return ControlStatus{CaptureID: "cap", SessionDir: dir, ProxyURL: "http://127.0.0.1:1"}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvSessionID, "cap")
	t.Setenv(EnvSessionDir, dir)
	t.Setenv(EnvControlSocket, socket)
	t.Setenv(EnvControlToken, "token")

	connection, configured, err := ConnectionFromEnvironment(t.Context())
	if err != nil || !configured {
		t.Fatalf("a live wrapper that answers late: configured %v, err %v", configured, err)
	}
	connection.Close()

	if err := server.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ConnectionFromEnvironment(t.Context()); err == nil {
		t.Fatal("an ended wrapper was taken for a live one")
	}
}
