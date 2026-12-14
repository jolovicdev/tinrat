package main

import (
	"bufio"
	"encoding/json"
	"io"
	"math/rand"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestJavaScriptClient(t *testing.T) { testClient(t, "node", "client/test.js") }

func TestPythonClient(t *testing.T) {
	python := os.Getenv("PYTHON")
	if python == "" {
		python = "python3"
	}
	if err := exec.Command(python, "-c", "import websockets").Run(); err != nil {
		t.Skip("needs Python with the websockets package, set PYTHON to choose one")
	}
	testClient(t, python, "client/test.py")
}

// testClient runs a client while its connections drop and the server gets killed.
func testClient(t *testing.T, program, script string) {
	t.Parallel()
	if _, err := exec.LookPath(program); err != nil {
		t.Skip(err)
	}
	dir := t.TempDir()
	schema, _ := json.Marshal(testSchema)
	if err := os.WriteFile(filepath.Join(dir, "schema.json"), schema, 0o644); err != nil {
		t.Fatal(err)
	}
	addr := freeAddr(t)
	server := startServer(t, dir, addr)
	defer func() { server.Process.Kill(); server.Wait() }()

	p := &proxy{to: addr, conns: map[net.Conn]bool{}}
	front, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer front.Close()
	go p.run(front)

	cmd := exec.Command(program, script, "ws://"+front.Addr().String(), testSecret)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	settling := make(chan struct{})
	go func() {
		defer close(settling)
		for lines := bufio.NewScanner(out); lines.Scan(); {
			if lines.Text() == "settling" {
				return
			}
		}
	}()
	for i := 1; ; i++ {
		select {
		case <-settling:
			if err := cmd.Wait(); err != nil {
				t.Fatal(err)
			}
			if i < 10 {
				t.Errorf("only %d disturbances", i)
			}
			return
		case <-time.After(time.Duration(50+rand.Intn(200)) * time.Millisecond):
		}
		if i%8 == 0 {
			server.Process.Kill()
			server.Wait()
			server = startServer(t, dir, addr)
		}
		p.drop()
	}
}

// proxy passes TCP connections on until drop cuts them all.
type proxy struct {
	to    string
	mu    sync.Mutex
	conns map[net.Conn]bool
}

func (p *proxy) run(front net.Listener) {
	for {
		client, err := front.Accept()
		if err != nil {
			return
		}
		server, err := net.Dial("tcp", p.to)
		if err != nil {
			client.Close()
			continue
		}
		p.mu.Lock()
		p.conns[client], p.conns[server] = true, true
		p.mu.Unlock()
		go func() { io.Copy(client, server); client.Close() }()
		go func() { io.Copy(server, client); server.Close() }()
	}
}

func (p *proxy) drop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for c := range p.conns {
		c.Close()
	}
	clear(p.conns)
}
