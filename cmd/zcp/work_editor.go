package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/zeropsio/zcp/internal/httpc"
	"github.com/zeropsio/zcp/internal/mate"
)

type workEditor struct {
	run   func(string, ...string) ([]byte, error)
	probe func(context.Context) (int, error)
	hup   func() error
}

func startWorkEditorOff(stderr io.Writer) {
	d := workEditor{run: mate.RunEditorCommand, probe: nginxRoot, hup: reloadNginx}
	go d.apply(mate.LiveEnvStorePath, stderr)
}

func (d workEditor) apply(store string, stderr io.Writer) {
	enabled, err := mate.EnabledInStore(store)
	if err != nil || !enabled {
		return
	}
	mate.EditorOff(d.run, stderr)
	if err := d.refreshNginx(); err != nil {
		fmt.Fprintf(stderr, "zcp work: %v\n", err)
	}
}

func (d workEditor) refreshNginx() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	for {
		status, err := d.probe(ctx)
		if err == nil {
			if status == http.StatusNotFound {
				return nil
			}
			break
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return fmt.Errorf("probe nginx: %w", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for nginx: %w", ctx.Err())
		case <-time.After(3 * time.Second):
		}
	}
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find zcp for nginx: %w", err)
	}
	if _, err := d.run("sudo", "env", "ZCP_MATE_ENABLED=1", self, "init", "nginx"); err != nil {
		return fmt.Errorf("render nginx config: %w", err)
	}
	// A root nginx -t can create /tmp/nginx.pid. The running master checks the config on SIGHUP.
	if err := d.hup(); err != nil {
		return fmt.Errorf("reload nginx: %w", err)
	}
	for range 5 {
		time.Sleep(3 * time.Second)
		if status, err := d.probe(context.Background()); err == nil && status == http.StatusNotFound {
			return nil
		}
	}
	return errors.New("nginx still does not answer 404 at / after reload")
}

func nginxRoot(ctx context.Context) (int, error) {
	client := httpc.Within(5 * time.Second)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:8080/", nil)
	if err != nil {
		return 0, fmt.Errorf("build nginx probe: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("GET nginx root: %w", err)
	}
	defer resp.Body.Close()
	return resp.StatusCode, nil
}

func reloadNginx() error {
	data, err := os.ReadFile("/tmp/nginx.pid")
	if err != nil {
		return fmt.Errorf("read nginx pid: %w", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 {
		return errors.New("invalid pid in /tmp/nginx.pid")
	}
	master, err := os.FindProcess(pid)
	if err != nil {
		return fmt.Errorf("find nginx: %w", err)
	}
	return master.Signal(syscall.SIGHUP)
}
