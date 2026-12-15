package deploy

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// The tests in this file run the real deploy code against a loopback SSH
// server that executes every command locally, inside a sandbox: a temporary
// directory stands in for the host's filesystem, and fake systemctl and
// journalctl ahead of PATH record what they are asked. The nohup manager
// starts real processes; the systemd manager is verified by the unit it
// writes and the systemctl calls it makes.

// sandbox is one fake host.
type sandbox struct {
	t     *testing.T
	root  string // the host's filesystem
	state string // where the fake systemctl keeps its records
}

// fakeSystemctl is the systemctl the sandbox puts on PATH. It keeps a log of
// every call and an active/enabled mark per unit, so a test can read the
// sequence of operations and the status code can read a running state.
const fakeSystemctl = `#!/bin/bash
state="$FAKE_SYSTEMCTL_STATE"
echo "$*" >> "$state/calls"
case "$1" in
  daemon-reload) exit 0 ;;
  enable) touch "$state/$2.enabled"; exit 0 ;;
  disable) rm -f "$state/$2.enabled"; exit 0 ;;
  start) touch "$state/$2.active"; echo "started $2" >> "$state/$2.log"; exit 0 ;;
  stop) rm -f "$state/$2.active"; echo "stopped $2" >> "$state/$2.log"; exit 0 ;;
  restart) touch "$state/$2.active"; echo "restarted $2" >> "$state/$2.log"; exit 0 ;;
  is-active) [ -f "$state/$2.active" ] && exit 0; exit 3 ;;
  show) echo 4242; exit 0 ;;
  *) echo "fake systemctl: unknown $*" >&2; exit 1 ;;
esac
`

const fakeJournalctl = `#!/bin/bash
cat "$FAKE_SYSTEMCTL_STATE/$2.log" 2>/dev/null
`

// newSandbox creates the fake host and points the deploy code's host paths at
// it. systemd is absent until withSystemd is called.
func newSandbox(t *testing.T) *sandbox {
	t.Helper()
	root := t.TempDir()
	s := &sandbox{t: t, root: root, state: filepath.Join(root, "systemctl")}
	for _, d := range []string{filepath.Join(root, "bin"), s.state} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{"systemctl": fakeSystemctl, "journalctl": fakeJournalctl} {
		if err := os.WriteFile(filepath.Join(root, "bin", name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	oldUnit, oldRun := unitDir, systemdRunDir
	unitDir = filepath.Join(root, "etc-systemd", "system")
	systemdRunDir = filepath.Join(root, "run-systemd")
	t.Cleanup(func() { unitDir, systemdRunDir = oldUnit, oldRun })
	return s
}

// withSystemd makes the host look like it runs systemd.
func (s *sandbox) withSystemd() {
	s.t.Helper()
	for _, d := range []string{systemdRunDir, unitDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			s.t.Fatal(err)
		}
	}
}

func (s *sandbox) calls() []string {
	data, err := os.ReadFile(filepath.Join(s.state, "calls"))
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range splitLines(string(data)) {
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}

// testHost is the loopback SSH server. Restart with a new signer to present a
// changed host key on the same address.
type testHost struct {
	t        *testing.T
	ln       net.Listener
	signer   ssh.Signer
	addr     string
	password string
	mu       sync.Mutex
}

const testPassword = "s3cret-pass"

func newTestHost(t *testing.T) *testHost {
	t.Helper()
	h := &testHost{password: testPassword}
	h.signer = newSigner(t)
	h.listen(t)
	return h
}

func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func (h *testHost) listen(t *testing.T) {
	h.t = t
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h.addr = ln.Addr().String()
	h.serve(ln)
	t.Cleanup(func() { h.mu.Lock(); ln := h.ln; h.mu.Unlock(); ln.Close() })
}

// serve accepts connections on ln until it closes.
func (h *testHost) serve(ln net.Listener) {
	h.mu.Lock()
	h.ln = ln
	signer := h.signer
	h.mu.Unlock()
	config := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			if string(pass) == h.password {
				return nil, nil
			}
			return nil, fmt.Errorf("denied")
		},
	}
	config.AddHostKey(signer)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveSession(conn, config)
		}
	}()
}

// rotateKey makes the host present a different key, as a reinstalled machine
// would. The address stays, so a client that recorded the old key notices.
func (h *testHost) rotateKey(t *testing.T) {
	t.Helper()
	h.mu.Lock()
	h.ln.Close()
	h.signer = newSigner(t)
	addr := h.addr
	h.mu.Unlock()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	h.serve(ln)
}

var sandboxRoots sync.Map // remote addr prefix -> *sandbox

// serveSession answers one connection: each "session" channel may run one
// exec, locally, inside the sandbox that goes with the host.
func serveSession(conn net.Conn, config *ssh.ServerConfig) {
	sconn, chans, reqs, err := ssh.NewServerConn(conn, config)
	if err != nil {
		conn.Close()
		return
	}
	defer sconn.Close()
	go ssh.DiscardRequests(reqs)
	for newCh := range chans {
		if newCh.ChannelType() != "session" {
			newCh.Reject(ssh.UnknownChannelType, "only sessions")
			continue
		}
		go runSession(newCh, sconn.LocalAddr().String())
	}
}

func runSession(newCh ssh.NewChannel, addr string) {
	ch, reqs, err := newCh.Accept()
	if err != nil {
		return
	}
	defer ch.Close()
	v, _ := sandboxRoots.Load(addr)
	var root string
	if sb, ok := v.(*sandbox); ok {
		root = sb.root
	}
	for req := range reqs {
		if req.Type != "exec" {
			req.Reply(false, nil)
			continue
		}
		var p struct{ Command string }
		if err := ssh.Unmarshal(req.Payload, &p); err != nil {
			req.Reply(false, nil)
			continue
		}
		req.Reply(true, nil)
		if root == "" {
			io.WriteString(ch.Stderr(), "no sandbox for this host\n")
			ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{125}))
			return
		}
		c := exec.Command("bash", "-c", p.Command)
		c.Dir = root
		c.Env = []string{
			"PATH=" + filepath.Join(root, "bin") + ":/usr/bin:/bin",
			"HOME=" + root, "LC_ALL=C",
			"FAKE_SYSTEMCTL_STATE=" + filepath.Join(root, "systemctl"),
		}
		in, err := c.StdinPipe()
		if err != nil {
			ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{126}))
			return
		}
		out, _ := c.StdoutPipe()
		errs, _ := c.StderrPipe()
		if err := c.Start(); err != nil {
			io.WriteString(ch.Stderr(), err.Error())
			ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{127}))
			return
		}
		go io.Copy(ch, out)
		go io.Copy(ch.Stderr(), errs)
		go func() {
			io.Copy(in, ch)
			in.Close()
		}()
		status := 0
		if err := c.Wait(); err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				status = ee.ExitCode()
			} else {
				status = 125
			}
		}
		ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(status)}))
		return
	}
}

// deployer builds a Deployer against the sandbox host.
func (s *sandbox) deployer(t *testing.T, h *testHost, keys *HostKeys) (*Deployer, Host) {
	t.Helper()
	sandboxRoots.Store(h.addr, s)
	return &Deployer{Keys: keys, Logf: t.Logf}, Host{Addr: h.addr, User: "root", Password: h.password}
}

func ctxFor(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// writeFile is a local file to upload.
func writeFile(t *testing.T, dir, name string, body []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, body, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// hostFile reads a file on the fake host.
func (s *sandbox) hostFile(rel string) ([]byte, error) {
	return os.ReadFile(filepath.Join(s.root, rel))
}

// simpleService is a service whose program is one uploaded script.
func simpleService(s *sandbox, dir string, script string) (Service, string) {
	local := writeFile(s.t, s.t.TempDir(), "svc.sh", []byte(script))
	return Service{
		Name: "demo-svc",
		Dir:  filepath.Join(s.root, dir),
		Files: []File{{
			Remote: "svc.sh", Local: local, Mode: 0o755,
		}},
		Env:  map[string]string{"GREETING": "hello 'world' $notexpanded"},
		Argv: []string{"./svc.sh"},
	}, local
}
