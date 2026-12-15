// Package tunnel publishes local services on a relay, so machines that can
// reach the relay but not this one can reach them anyway.
//
// The relay is a gost socks5 server with BIND enabled and the engine is a
// gost (4zrouter) process: for each forward it asks the relay to listen on a
// port and send what arrives there back to a local address. The package
// starts and supervises that process, and watches each published port,
// because a running engine says nothing about the relay: a relay that
// refuses the forward is visible only on the relay's own log.
package tunnel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// EngineName is the engine binary looked up when Spec.Bin is empty.
const EngineName = "4zrouter"

// Relay is a gost socks5 relay that answers BIND. Build one with ParseRelay.
type Relay struct {
	url *url.URL
}

// ParseRelay normalises the operator's relay address into a Relay. Remote
// port forwarding rides SOCKS5 BIND, so the relay must be a socks5 listener
// started with bind enabled; an http relay has no BIND and would silently
// forward to its own loopback instead. The credentials may come from auth
// (user:pass) or from the address's userinfo.
func ParseRelay(addr, auth string) (Relay, error) {
	raw := strings.TrimSpace(addr)
	if raw == "" {
		return Relay{}, errors.New("缺少中继地址")
	}
	if !strings.Contains(raw, "://") {
		raw = "socks5://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.Scheme == "" || u.Port() == "" {
		return Relay{}, fmt.Errorf("中继地址无效 %q（需要 host:port）", addr)
	}
	if u.Scheme != "socks5" {
		return Relay{}, fmt.Errorf("中继必须是 socks5 代理（%s），远程端口转发依赖 SOCKS5 BIND；中继端用 -L 'socks5://…?bind=true' 启动", u.Scheme)
	}
	if auth = strings.TrimSpace(auth); auth != "" {
		user, pass, _ := strings.Cut(auth, ":")
		u.User = url.UserPassword(user, pass)
	}
	return Relay{url: u}, nil
}

// Host is the relay's host name or address.
func (r Relay) Host() string {
	if r.url == nil {
		return ""
	}
	return r.url.Hostname()
}

// chain is the relay as a gost chain node: the address with its credentials.
// It goes on the engine's command line and must never be logged.
func (r Relay) chain() string { return r.url.String() }

// Forward publishes one local address on the relay.
type Forward struct {
	// PublishPort is the port the relay listens on for this forward.
	PublishPort int `json:"publish_port"`
	// Local is the host:port on this machine the relay sends back to.
	Local string `json:"local"`
	// Bind is the address the relay binds PublishPort to; empty is every
	// address. A loopback address keeps the service off the public Internet
	// while nodes on the relay's own host can still reach it.
	Bind string `json:"bind,omitempty"`
}

// Spec is one publication: a relay and the forwards asked of it.
type Spec struct {
	Relay    Relay     `json:"-"`
	Forwards []Forward `json:"forwards"`
	// Bin is the engine binary; empty looks for 4zrouter next to this
	// executable and on PATH.
	Bin string `json:"bin,omitempty"`
}

// ForwardStatus is what is known about one published port.
type ForwardStatus struct {
	Forward
	// Host is relay host : publish port, what a client dials.
	Host string `json:"host"`
	// Reachable is whether something takes a connection there. Nil when it
	// cannot be checked from this machine: a port bound to an address only
	// the relay itself can reach.
	Reachable *bool `json:"reachable"`
}

// RestartBackoff separates engine restarts. A variable so tests can shorten it.
var RestartBackoff = 5 * time.Second

var (
	probeEvery = time.Second
	probeGrace = 15 * time.Second
)

// validate is the one place a Spec is checked.
func (s Spec) validate() error {
	if s.Relay.url == nil {
		return errors.New("没有中继")
	}
	if len(s.Forwards) == 0 {
		return errors.New("没有要发布的端口")
	}
	seen := map[int]bool{}
	for _, f := range s.Forwards {
		host, port, err := net.SplitHostPort(f.Local)
		switch {
		case f.PublishPort < 1 || f.PublishPort > 65535:
			return fmt.Errorf("发布端口 %d 无效：需要在 1 到 65535 之间", f.PublishPort)
		case seen[f.PublishPort]:
			return fmt.Errorf("发布端口 %d 声明了两次", f.PublishPort)
		case err != nil || strings.TrimSpace(host) == "" || strings.TrimSpace(port) == "":
			return fmt.Errorf("本机地址 %q 无效：需要 host:port", f.Local)
		case f.Bind != "" && net.ParseIP(f.Bind) == nil:
			return fmt.Errorf("绑定地址 %q 无效：需要是一个 IP 地址", f.Bind)
		}
		seen[f.PublishPort] = true
	}
	return nil
}

// Commands is the spec as gost's command line values: one -L service per
// forward and the relay as the one -F chain node.
func (s Spec) Commands() (services, nodes []string, err error) {
	if err := s.validate(); err != nil {
		return nil, nil, err
	}
	for _, f := range s.Forwards {
		services = append(services, fmt.Sprintf("rtcp://%s:%d/%s", f.Bind, f.PublishPort, f.Local))
	}
	return services, []string{s.Relay.chain()}, nil
}

// Args renders the engine binary's command line for the spec.
func Args(s Spec) ([]string, error) {
	services, nodes, err := s.Commands()
	if err != nil {
		return nil, err
	}
	var args []string
	for _, svc := range services {
		args = append(args, "-L", svc)
	}
	return append(args, "-F", nodes[0]), nil
}

// Tunnel is a running publication: the supervised engine and the watchers.
type Tunnel struct {
	spec   Spec
	bin    string
	args   []string
	logf   func(string, ...any)
	cancel context.CancelFunc
	done   chan struct{}

	mu      sync.Mutex
	reached []bool // index of a forward that has been reachable
}

// local resolves the engine binary: the one named, or 4zrouter beside this
// executable or on PATH. It must exist before anything is published: a wrong
// path would otherwise show up as an endless retry while clients already
// dial ports nothing forwards.
func (s Spec) local() (string, error) {
	if bin := strings.TrimSpace(s.Bin); bin != "" {
		if _, err := exec.LookPath(bin); err != nil {
			return "", fmt.Errorf("找不到可执行的引擎 %q：%w", bin, err)
		}
		return bin, nil
	}
	if exe, err := os.Executable(); err == nil {
		if beside := filepath.Join(filepath.Dir(exe), EngineName); executable(beside) {
			return beside, nil
		}
	}
	if p, err := exec.LookPath(EngineName); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("找不到引擎 %s：放到本程序同目录或 PATH，或在 Spec.Bin 指定", EngineName)
}

func executable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Mode()&0o111 != 0
}

// Publish starts the engine for the spec and watches the published ports. It
// returns once the process has been started; whether the relay accepted each
// forward is reported by Status and the log as it becomes known.
func Publish(ctx context.Context, spec Spec, logf func(string, ...any)) (*Tunnel, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	args, err := Args(spec)
	if err != nil {
		return nil, err
	}
	bin, err := spec.local()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	t := &Tunnel{spec: spec, bin: bin, args: args, logf: logf, cancel: cancel,
		done:    make(chan struct{}),
		reached: make([]bool, len(spec.Forwards))}
	go t.supervise(ctx)
	for i := range spec.Forwards {
		go t.watch(ctx, i)
	}
	return t, nil
}

// Host is relay host : publish port for forward i: what a client dials.
func (t *Tunnel) Host(i int) string {
	return net.JoinHostPort(t.spec.Relay.Host(), fmt.Sprint(t.spec.Forwards[i].PublishPort))
}

// Status reports each published port as last observed.
func (t *Tunnel) Status() []ForwardStatus {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]ForwardStatus, len(t.spec.Forwards))
	for i, f := range t.spec.Forwards {
		st := ForwardStatus{Forward: f, Host: t.Host(i)}
		if probeable(f, t.spec.Relay.Host()) {
			reachable := t.reached[i]
			st.Reachable = &reachable
		}
		out[i] = st
	}
	return out
}

// Close stops the engine and the watchers.
func (t *Tunnel) Close() {
	t.cancel()
	<-t.done
}

// supervise keeps the engine up for the life of the context. A relay restart
// or a network drop ends it; restarting is what makes the published ports
// usable again after one blip.
func (t *Tunnel) supervise(ctx context.Context) {
	defer close(t.done)
	var locals []string
	for _, f := range t.spec.Forwards {
		locals = append(locals, f.Local)
	}
	for ctx.Err() == nil {
		cmd := exec.CommandContext(ctx, t.bin, t.args...)
		cmd.Stdout, cmd.Stderr = logWriter{t.logf}, logWriter{t.logf}
		if err := cmd.Start(); err != nil {
			t.logf("隧道引擎：启动失败（%v），%s 后重试", err, RestartBackoff)
		} else {
			// Started is all the supervisor knows here: whether the relay
			// accepted each forward is for the watchers to say.
			t.logf("隧道引擎：进程已启动（中继 %s，转发 %s）", t.spec.Relay.Host(), strings.Join(locals, " "))
			err := cmd.Wait()
			if ctx.Err() != nil {
				return
			}
			t.logf("隧道引擎：连接退出（%v），%s 后重连", err, RestartBackoff)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(RestartBackoff):
		}
	}
}

// probeable says whether this machine can try the published port itself. A
// port bound to an address that is not how the relay is reached from here
// (127.0.0.1 on the relay) only answers on the relay's own host.
func probeable(f Forward, relayHost string) bool {
	return f.Bind == "" || f.Bind == relayHost
}

// watch reports forward i's published port as it comes and goes, and — after
// a grace period without it — that it is not published, with what to check.
// The cadence is read once: it is a variable for the tests, and a later read
// would race with a test restoring it.
func (t *Tunnel) watch(ctx context.Context, i int) {
	every, grace := probeEvery, probeGrace
	f := t.spec.Forwards[i]
	host := t.Host(i)
	if !probeable(f, t.spec.Relay.Host()) {
		t.logf("隧道：端口 %d 发布在中继的 %s 上，本机无法探测", f.PublishPort, f.Bind)
		return
	}
	var (
		published  bool
		graceEnded bool
		started    = time.Now()
		dialer     = net.Dialer{Timeout: 2 * time.Second}
	)
	for ctx.Err() == nil {
		if reach := portReachable(ctx, &dialer, host); reach != published {
			published = reach
			t.mu.Lock()
			t.reached[i] = reach
			t.mu.Unlock()
			if reach {
				t.logf("隧道：端口已发布 %s（转到 %s）", host, f.Local)
			} else {
				t.logf("隧道：端口不可达 %s；中继恢复后引擎会重新发布", host)
			}
		}
		if !published && !graceEnded && time.Since(started) >= grace {
			graceEnded = true
			t.logf("隧道：端口尚未发布 %s。中继需用 -L 'socks5://…?bind=true' 启动（gost v3 默认不响应反向发布），或中继地址、凭据有误；引擎会继续重试", host)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// portReachable reports whether something takes a TCP connection at addr.
func portReachable(ctx context.Context, dialer *net.Dialer, addr string) bool {
	c, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// logWriter turns the engine's output into log lines, one line at a time, so
// the relay's own error text is visible without a second log file.
type logWriter struct{ logf func(string, ...any) }

func (w logWriter) Write(p []byte) (int, error) {
	if w.logf == nil {
		return len(p), nil
	}
	for _, line := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			w.logf("%s: %s", EngineName, line)
		}
	}
	return len(p), nil
}
