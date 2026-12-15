// Package tools gives the model two capabilities on other machines: put a
// service on a Linux host over SSH (pier_deploy), and publish local ports on a
// relay that answers SOCKS5 BIND (pier_tunnel). Both are the same building
// blocks the control plane uses (pier/deploy and pier/tunnel); the arguments
// mirror what the tools need and nothing is defaulted beyond ports and paths.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/c1ayooo/4zpier/pier/deploy"
	"github.com/c1ayooo/4zpier/pier/tunnel"
	aop "github.com/chainreactors/cyber/aop"
	coretool "github.com/chainreactors/cyber/core/tool"
)

// Tools owns the pier tool set and the tunnels it started. Close stops them.
type Tools struct {
	mu      sync.Mutex
	tunnels map[string]*activeTunnel
	nextID  int
}

type activeTunnel struct {
	cancel context.CancelFunc
	tun    *tunnel.Tunnel
	spec   tunnel.Spec
}

func New() *Tools { return &Tools{tunnels: map[string]*activeTunnel{}} }

func (t *Tools) Tools() ([]coretool.Tool, error) {
	return []coretool.Tool{&deployTool{owner: t}, &tunnelTool{owner: t}}, nil
}

// Close stops every tunnel the tools started.
func (t *Tools) Close() {
	t.mu.Lock()
	active := t.tunnels
	t.tunnels = map[string]*activeTunnel{}
	t.mu.Unlock()
	for _, a := range active {
		a.cancel()
		if a.tun != nil {
			a.tun.Close()
		}
	}
}

func jsonText(value any) (*aop.ToolResult, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return coretool.TextResult(string(raw)), nil
}

// ---- pier_deploy ----

type healthArg struct {
	TCP         string `json:"tcp,omitempty"`
	HTTP        string `json:"http,omitempty"`
	Exec        string `json:"exec,omitempty"`
	WaitSeconds int    `json:"wait_seconds,omitempty"`
}

type fileArg struct {
	Remote string `json:"remote"`
	Local  string `json:"local"`
	Mode   string `json:"mode,omitempty"`
}

type deployArgs struct {
	Action string `json:"action,omitempty"`
	Host   string `json:"host"`
	Port   int    `json:"port,omitempty"`
	User   string `json:"user"`
	// Password or KeyFile authenticates the SSH connection. Neither is
	// logged or written to disk.
	Password   string `json:"password,omitempty"`
	KeyFile    string `json:"key_file,omitempty"`
	Passphrase string `json:"passphrase,omitempty"`
	Retrust    bool   `json:"retrust,omitempty"`
	KnownHosts string `json:"known_hosts,omitempty"`

	Name    string            `json:"name,omitempty"`
	Dir     string            `json:"dir,omitempty"`
	Files   []fileArg         `json:"files,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Argv    []string          `json:"argv,omitempty"`
	Restart string            `json:"restart,omitempty"`
	Manage  string            `json:"manage,omitempty"`
	Health  *healthArg        `json:"health,omitempty"`
	Purge   bool              `json:"purge,omitempty"`
	Lines   int               `json:"lines,omitempty"`
}

type deployTool struct{ owner *Tools }

func (t *deployTool) Name() string { return "pier_deploy" }

func (t *deployTool) Description() string {
	return "Deploy and operate a service on a Linux host over SSH (no SFTP needed). Actions: deploy (upload changed files, install a launcher and supervisor — systemd when present, else nohup — start or restart, wait for health), status, stop, start, restart, remove, logs, probe (host facts and fingerprint). The host key is recorded on first contact; a changed key is refused unless retrust is set. Passwords and key files stay in memory and are never logged. Files are uploaded from paths on this machine; a service is a working directory, an argv, optional env, optional health check (one of tcp/http/exec), and files with an octal mode like \"0755\"."
}

func (t *deployTool) Definition() *aop.ToolDefinition {
	return coretool.Def(t.Name(), t.Description(), deployArgs{})
}

func (t *deployTool) Execute(ctx context.Context, arguments string) (*aop.ToolResult, error) {
	args, err := coretool.ParseArgs[deployArgs](arguments)
	if err != nil {
		return nil, err
	}
	host, err := hostFromArgs(args.Host, args.Port, args.User, args.Password, args.KeyFile, args.Passphrase, args.Retrust, args.KnownHosts)
	if err != nil {
		return nil, err
	}
	keys, err := deploy.OpenHostKeys(hostKnownHosts(args.KnownHosts))
	if err != nil {
		return nil, fmt.Errorf("open host key record: %w", err)
	}
	dep := &deploy.Deployer{Keys: keys}
	action := strings.ToLower(strings.TrimSpace(args.Action))
	if action == "" {
		action = "deploy"
	}
	switch action {
	case "probe", "deploy", "status", "stop", "start", "restart", "remove", "logs":
	default:
		return nil, fmt.Errorf("unknown action %q (deploy, status, stop, start, restart, remove, logs, probe)", args.Action)
	}
	if action == "probe" {
		info, err := dep.Probe(ctx, host)
		if err != nil {
			return deployResult(err, map[string]any{"host": info})
		}
		return jsonText(map[string]any{"ok": true, "host": info})
	}
	svc, err := serviceFromArgs(args)
	if err != nil {
		return nil, err
	}
	if action == "deploy" && (len(svc.Argv) == 0 || strings.TrimSpace(svc.Argv[0]) == "") {
		return nil, errors.New("argv is required to deploy a service")
	}
	switch action {
	case "deploy":
		st, err := dep.Deploy(ctx, host, svc)
		return deployResult(err, st)
	case "status":
		st, err := dep.Status(ctx, host, svc)
		return deployResult(err, st)
	case "stop", "start", "restart":
		var st deploy.Status
		switch action {
		case "stop":
			st, err = dep.Stop(ctx, host, svc)
		case "start":
			st, err = dep.Start(ctx, host, svc)
		default:
			st, err = dep.Restart(ctx, host, svc)
		}
		return deployResult(err, st)
	case "remove":
		if err := dep.Remove(ctx, host, svc, args.Purge); err != nil {
			return deployResult(err, map[string]any{"name": svc.Name, "dir": svc.Dir, "purge": args.Purge})
		}
		return jsonText(map[string]any{"ok": true, "removed": true, "purge": args.Purge})
	case "logs":
		out, err := dep.Logs(ctx, host, svc, args.Lines)
		if err != nil {
			return deployResult(err, map[string]any{"name": svc.Name})
		}
		return jsonText(map[string]any{"ok": true, "logs": out})
	default:
		return nil, fmt.Errorf("unknown action %q (deploy, status, stop, start, restart, remove, logs, probe)", args.Action)
	}
}

// deployResult answers with the status and the reason when the call failed:
// a failed step is still data the model can act on, not only an error text.
func deployResult(err error, status any) (*aop.ToolResult, error) {
	out := map[string]any{"ok": err == nil, "status": status}
	if err != nil {
		out["error"] = err.Error()
	}
	return jsonText(out)
}

func hostFromArgs(addr string, port int, user, password, keyFile, passphrase string, retrust bool, knownHosts string) (deploy.Host, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" || strings.TrimSpace(user) == "" {
		return deploy.Host{}, errors.New("host and user are required")
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		if port == 0 {
			port = 22
		}
		addr = net.JoinHostPort(addr, fmt.Sprint(port))
	}
	var key string
	if strings.TrimSpace(keyFile) != "" {
		data, err := os.ReadFile(keyFile)
		if err != nil {
			return deploy.Host{}, fmt.Errorf("read key file %s: %w", keyFile, err)
		}
		key = string(data)
	}
	if password == "" && key == "" {
		return deploy.Host{}, errors.New("password or key_file is required")
	}
	return deploy.Host{Addr: addr, User: strings.TrimSpace(user), Password: password, Key: key, Passphrase: passphrase, Actor: "agent", Retrust: retrust}, nil
}

func hostKnownHosts(configured string) string {
	if p := strings.TrimSpace(configured); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".4zpier", "known-hosts.json")
}

func serviceFromArgs(args deployArgs) (deploy.Service, error) {
	health := (*deploy.Health)(nil)
	if args.Health != nil {
		h := deploy.Health{TCP: args.Health.TCP, HTTP: args.Health.HTTP, Exec: args.Health.Exec}
		if args.Health.WaitSeconds > 0 {
			h.Wait = time.Duration(args.Health.WaitSeconds) * time.Second
		}
		health = &h
	}
	files := make([]deploy.File, 0, len(args.Files))
	for _, f := range args.Files {
		var mode os.FileMode
		if m := strings.TrimSpace(f.Mode); m != "" {
			v, err := parseMode(m)
			if err != nil {
				return deploy.Service{}, fmt.Errorf("file %s mode %q: %w", f.Remote, f.Mode, err)
			}
			mode = v
		}
		files = append(files, deploy.File{Remote: f.Remote, Local: f.Local, Mode: mode})
	}
	svc := deploy.Service{
		Name: args.Name, Dir: args.Dir, Files: files, Env: args.Env, Argv: args.Argv,
		Restart: deploy.Restart(args.Restart), Manage: deploy.Manage(args.Manage), Health: health,
	}
	if err := svc.Validate(); err != nil {
		return deploy.Service{}, err
	}
	return svc, nil
}

func parseMode(s string) (os.FileMode, error) {
	v, err := strconv.ParseUint(strings.TrimPrefix(strings.TrimSpace(s), "0o"), 8, 32)
	if err != nil || v&^0o777 != 0 {
		return 0, fmt.Errorf("want an octal permission like 0755")
	}
	return os.FileMode(v), nil
}

// ---- pier_tunnel ----

type forwardArg struct {
	PublishPort int    `json:"publish_port"`
	Local       string `json:"local"`
	Bind        string `json:"bind,omitempty"`
}

type tunnelArgs struct {
	Action string `json:"action,omitempty"`
	ID     string `json:"id,omitempty"`
	// Relay is the relay's socks5 address host:port (or socks5://...); it
	// must answer SOCKS5 BIND (4zpier relay or 4zrouter -L 'socks5://…?bind=true').
	Relay      string       `json:"relay,omitempty"`
	Auth       string       `json:"auth,omitempty"`
	Forwards   []forwardArg `json:"forwards,omitempty"`
	Bin        string       `json:"bin,omitempty"`
	WaitSecond int          `json:"wait_seconds,omitempty"`
}

type tunnelTool struct{ owner *Tools }

func (t *tunnelTool) Name() string { return "pier_tunnel" }

func (t *tunnelTool) Description() string {
	return "Publish local TCP ports on a relay through a gost (4zrouter) engine that speaks SOCKS5 BIND. Actions: publish (starts a publication and returns its id and per-port status), status (id or all), stop (id). Each forward is publish_port=local_host:port, optionally bound to a relay-side address (bind) so a loopback bind keeps the port off the public Internet. The engine is restarted in the background when the relay restarts; a relay without BIND refuses the forward silently on its own log, which the status shows as unreachable."
}

func (t *tunnelTool) Definition() *aop.ToolDefinition {
	return coretool.Def(t.Name(), t.Description(), tunnelArgs{})
}

func (t *tunnelTool) Execute(ctx context.Context, arguments string) (*aop.ToolResult, error) {
	args, err := coretool.ParseArgs[tunnelArgs](arguments)
	if err != nil {
		return nil, err
	}
	action := strings.ToLower(strings.TrimSpace(args.Action))
	if action == "" {
		action = "publish"
	}
	switch action {
	case "publish":
		return t.owner.publishTunnel(args)
	case "status":
		return t.owner.tunnelStatus(args.ID)
	case "stop":
		return t.owner.stopTunnel(args.ID)
	default:
		return nil, fmt.Errorf("unknown action %q (publish, status, stop)", args.Action)
	}
}

func (t *Tools) publishTunnel(args tunnelArgs) (*aop.ToolResult, error) {
	relay, err := tunnel.ParseRelay(args.Relay, args.Auth)
	if err != nil {
		return nil, err
	}
	if len(args.Forwards) == 0 {
		return nil, errors.New("at least one forward is required (publish_port + local)")
	}
	forwards := make([]tunnel.Forward, 0, len(args.Forwards))
	for _, f := range args.Forwards {
		if f.PublishPort < 1 || f.PublishPort > 65535 || strings.TrimSpace(f.Local) == "" {
			return nil, fmt.Errorf("forward %+v: publish_port (1-65535) and local host:port are required", f)
		}
		forwards = append(forwards, tunnel.Forward{PublishPort: f.PublishPort, Local: strings.TrimSpace(f.Local), Bind: strings.TrimSpace(f.Bind)})
	}
	spec := tunnel.Spec{Relay: relay, Forwards: forwards, Bin: strings.TrimSpace(args.Bin)}
	if _, err := tunnel.Args(spec); err != nil {
		return nil, err
	}
	runCtx, cancel := context.WithCancel(context.Background())
	tun, err := tunnel.Publish(runCtx, spec, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	t.mu.Lock()
	t.nextID++
	id := fmt.Sprintf("tunnel-%d", t.nextID)
	t.tunnels[id] = &activeTunnel{cancel: cancel, tun: tun, spec: spec}
	t.mu.Unlock()
	wait := args.WaitSecond
	if wait <= 0 {
		wait = 3
	}
	if wait > 30 {
		wait = 30
	}
	time.Sleep(time.Duration(wait) * time.Second)
	return jsonText(map[string]any{"ok": true, "id": id, "status": tun.Status()})
}

func (t *Tools) tunnelStatus(id string) (*aop.ToolResult, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	id = strings.TrimSpace(id)
	if id != "" {
		a := t.tunnels[id]
		if a == nil {
			return nil, fmt.Errorf("no tunnel with id %q (pier_tunnel status lists them when id is empty)", id)
		}
		return jsonText(map[string]any{"ok": true, "id": id, "status": a.tun.Status()})
	}
	out := make([]map[string]any, 0, len(t.tunnels))
	for key, a := range t.tunnels {
		out = append(out, map[string]any{"id": key, "status": a.tun.Status()})
	}
	return jsonText(map[string]any{"ok": true, "tunnels": out})
}

func (t *Tools) stopTunnel(id string) (*aop.ToolResult, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, errors.New("id is required")
	}
	t.mu.Lock()
	a := t.tunnels[id]
	delete(t.tunnels, id)
	t.mu.Unlock()
	if a == nil {
		return nil, fmt.Errorf("no tunnel with id %q", id)
	}
	a.cancel()
	a.tun.Close()
	return jsonText(map[string]any{"ok": true, "id": id, "stopped": true})
}
