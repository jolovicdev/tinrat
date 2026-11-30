package main

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMain lets the test binary run as the real server, so tests can kill it.
func TestMain(m *testing.M) {
	if os.Getenv("TINRAT_RUN_SERVER") != "" {
		grace = time.Second
		main()
		return
	}
	os.Exit(m.Run())
}

func freeAddr(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func startServer(t *testing.T, dir, addr string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-addr", addr, "-dir", filepath.Join(dir, "data"), "-schema", filepath.Join(dir, "schema.json"))
	cmd.Env = append(os.Environ(), "TINRAT_RUN_SERVER=1", "TINRAT_SECRET="+testSecret)
	var log strings.Builder
	cmd.Stderr = &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for range 500 {
		if c, err := net.Dial("tcp", addr); err == nil {
			c.Close()
			return cmd
		}
		time.Sleep(10 * time.Millisecond)
	}
	cmd.Process.Kill()
	cmd.Wait()
	t.Fatalf("server didn't start: %s", log.String())
	return nil
}

func TestStopSignal(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "schema.json"), []byte(`{"/users": []}`), 0o644); err != nil {
		t.Fatal(err)
	}
	server := startServer(t, dir, freeAddr(t))
	defer server.Process.Kill()
	server.Process.Signal(syscall.SIGTERM)
	if err := server.Wait(); err != nil {
		t.Errorf("%v\n%s", err, server.Stderr)
	}
}
