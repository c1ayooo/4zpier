// Command 4zpier deploys services to hosts and publishes ports on relays.
//
// Every command prints one JSON document on stdout and its log on stderr, so
// a script or an agent can read the result and a person can read the log.
//
//	4zpier relay    --listen :18443 --user U --password-env PIER_RELAY_PASSWORD
//	4zpier publish  --relay R:18443 --auth u:p --forward 18095=127.0.0.1:8080
//	4zpier probe    --host H [--password-stdin]
//	4zpier deploy   --host H --name demo --dir /opt/demo --file demo=./demo:0755 -- demo --listen :8080
//	4zpier status | stop | start | restart | remove | logs  --host H --name demo --dir /opt/demo
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/c1ayooo/4zpier/pier/deploy"
	"github.com/c1ayooo/4zpier/pier/gostcmd"
	"github.com/c1ayooo/4zpier/pier/tunnel"
)

var version = "dev"

func main() {
	logf := log.New(os.Stderr, "", log.LstdFlags).Printf
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd, rest := os.Args[1], os.Args[2:]
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch cmd {
	case "version":
		err = emit(map[string]string{"version": version, "engine": tunnel.EngineName})
	case "relay":
		err = relay(ctx, rest, logf)
	case "publish":
		err = publish(ctx, rest, logf)
	case "probe", "deploy", "status", "stop", "start", "restart", "remove":
		err = lifecycle(ctx, cmd, rest, logf)
	case "logs":
		err = logs(ctx, rest, logf)
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "4zpier:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `4zpier <命令> [参数]

  relay     在本机起中继（socks5，允许反向发布）
  publish   把本机端口发布到中继上
  probe     问主机是什么，并完成主机指纹检查
  deploy    把服务部署到主机上
  status    服务的状态（是否在跑、pid、健康检查）
  stop | start | restart
  remove    停掉并卸载（--purge 连目录一起删）
  logs      服务最近的日志（--lines N）
  version

每个命令在标准输出打印一份 JSON，日志走标准错误。主机参数：--host --port --user，
认证用 --password、--password-stdin 或环境变量 PIER_SSH_PASSWORD，或 --key 私钥文件。
deploy 的服务参数：--name --dir --file 远端=本地[:权限] --env K=V --manage --restart
--health-tcp|--health-http|--health-exec --wait；程序的参数写在 -- 之后。
`)
}

func emit(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// ---- host identity ----

type hostFlags struct {
	host, port, user    string
	password, key, pass string
	passwordStdin       bool
	actor, knownHosts   string
	retrust             bool
}

func (h *hostFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&h.host, "host", "", "SSH 主机")
	fs.StringVar(&h.port, "port", "22", "SSH 端口")
	fs.StringVar(&h.user, "user", "root", "登录用户")
	fs.StringVar(&h.password, "password", "", "口令；也可用环境变量 PIER_SSH_PASSWORD 或 --password-stdin")
	fs.BoolVar(&h.passwordStdin, "password-stdin", false, "从标准输入的第一行读口令")
	fs.StringVar(&h.key, "key", "", "私钥文件（PEM）")
	fs.StringVar(&h.pass, "passphrase", "", "私钥口令")
	fs.StringVar(&h.actor, "actor", "4zpier", "部署者，记在连接来源上")
	fs.BoolVar(&h.retrust, "retrust", false, "忘记记录的主机指纹，按第一次连接重新记录")
	fs.StringVar(&h.knownHosts, "known-hosts", os.Getenv("PIER_KNOWN_HOSTS"), "主机指纹记录文件")
}

// build resolves the host and opens its key record. The password comes from
// the flag, then stdin, then the environment; a private key file is read
// here so nothing downstream touches the disk for it.
func (h hostFlags) build() (deploy.Host, *deploy.HostKeys, error) {
	if strings.TrimSpace(h.host) == "" {
		return deploy.Host{}, nil, errors.New("需要 --host")
	}
	if _, _, err := net.SplitHostPort(net.JoinHostPort(h.host, h.port)); err != nil {
		return deploy.Host{}, nil, fmt.Errorf("--port %q 无效", h.port)
	}
	password := h.password
	if password == "" && h.passwordStdin {
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && line == "" {
			return deploy.Host{}, nil, errors.New("标准输入里没有口令")
		}
		password = strings.TrimRight(line, "\r\n")
	}
	if password == "" {
		password = os.Getenv("PIER_SSH_PASSWORD")
	}
	key := ""
	if strings.TrimSpace(h.key) != "" {
		data, err := os.ReadFile(h.key)
		if err != nil {
			return deploy.Host{}, nil, fmt.Errorf("读取私钥 %s：%w", h.key, err)
		}
		key = string(data)
	}
	if password == "" && key == "" {
		return deploy.Host{}, nil, errors.New("没有认证方式：给 --password、--password-stdin、环境变量 PIER_SSH_PASSWORD 或 --key")
	}
	path := h.knownHosts
	if path == "" {
		if config, err := os.UserConfigDir(); err == nil {
			path = filepath.Join(config, "4zpier", "known-hosts.json")
		}
	}
	keys, err := deploy.OpenHostKeys(path)
	if err != nil {
		return deploy.Host{}, nil, err
	}
	host := deploy.Host{
		Addr: net.JoinHostPort(h.host, h.port), User: h.user, Password: password, Key: key,
		Passphrase: h.pass, Actor: h.actor, Retrust: h.retrust,
	}
	return host, keys, nil
}

// ---- service ----

type serviceFlags struct {
	name, dir       string
	files, env      repeatFlag
	restart, manage string
	healthTCP, http string
	healthExec      string
	wait            time.Duration
}

func (s *serviceFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&s.name, "name", "", "服务名：小写字母、数字、连字符")
	fs.StringVar(&s.dir, "dir", "", "主机上的工作目录（绝对路径）")
	fs.Var(&s.files, "file", "要放的文件 远端路径=本地路径[:权限]，可重复")
	fs.Var(&s.env, "env", "环境变量 K=V，可重复")
	fs.StringVar(&s.restart, "restart", "always", "重启策略：always 或 on-failure")
	fs.StringVar(&s.manage, "manage", "", "托管方式：留空自动，systemd 或 nohup")
	fs.StringVar(&s.healthTCP, "health-tcp", "", "健康检查：主机能连上的 host:port")
	fs.StringVar(&s.http, "health-http", "", "健康检查：主机能取到的 URL")
	fs.StringVar(&s.healthExec, "health-exec", "", "健康检查：在主机上跑的命令，退出码 0 为通过")
	fs.DurationVar(&s.wait, "wait", 30*time.Second, "等健康检查的时间")
}

// build makes the Service: files, environment and the arguments after --.
func (s serviceFlags) build(argv []string) (deploy.Service, error) {
	svc := deploy.Service{Name: s.name, Dir: s.dir, Argv: argv, Env: map[string]string{},
		Restart: deploy.Restart(s.restart), Manage: deploy.Manage(s.manage)}
	for _, spec := range s.files {
		remote, rest, ok := strings.Cut(spec, "=")
		if !ok {
			return svc, fmt.Errorf("--file %q 需要 远端路径=本地路径", spec)
		}
		if strings.TrimSpace(remote) == "" || strings.TrimSpace(rest) == "" {
			return svc, fmt.Errorf("--file %q 的远端路径和本地路径都不能为空", spec)
		}
		f := deploy.File{Remote: remote, Local: rest}
		if i := strings.LastIndexByte(rest, ':'); i > 0 && isMode(rest[i+1:]) {
			mode, err := strconv.ParseUint(rest[i+1:], 8, 32)
			if err != nil {
				return svc, fmt.Errorf("--file %q 的权限无效", spec)
			}
			f.Local, f.Mode = rest[:i], fs.FileMode(mode)
		}
		svc.Files = append(svc.Files, f)
	}
	for _, kv := range s.env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return svc, fmt.Errorf("--env %q 需要 K=V", kv)
		}
		svc.Env[k] = v
	}
	health := &deploy.Health{TCP: s.healthTCP, HTTP: s.http, Exec: s.healthExec, Wait: s.wait}
	if health.TCP != "" || health.HTTP != "" || health.Exec != "" {
		svc.Health = health
	}
	return svc, nil
}

// isMode says whether s is an octal permission such as 0755 rather than the
// tail of a path.
func isMode(s string) bool {
	if len(s) < 3 || len(s) > 4 {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '7' {
			return false
		}
	}
	return true
}

// repeatFlag is a flag that may be given more than once.
type repeatFlag []string

func (f *repeatFlag) String() string { return strings.Join(*f, ",") }

func (f *repeatFlag) Set(v string) error {
	*f = append(*f, v)
	return nil
}

// ---- commands ----

// lifecycle is every command that names a host and, except probe, a service.
func lifecycle(ctx context.Context, cmd string, args []string, logf func(string, ...any)) error {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	var hf hostFlags
	hf.register(fs)
	var sf serviceFlags
	sf.register(fs)
	purge := fs.Bool("purge", false, "remove 时连工作目录一起删")
	if err := fs.Parse(args); err != nil {
		return err
	}
	host, keys, err := hf.build()
	if err != nil {
		return err
	}
	d := &deploy.Deployer{Keys: keys, Logf: logf}
	if cmd == "probe" {
		info, err := d.Probe(ctx, host)
		if err != nil {
			return err
		}
		return emit(info)
	}
	svc, err := sf.build(fs.Args())
	if err != nil {
		return err
	}
	switch cmd {
	case "deploy":
		st, err := d.Deploy(ctx, host, svc)
		if st.Name != "" {
			_ = emit(st)
		}
		return err
	case "status":
		st, err := d.Status(ctx, host, svc)
		_ = emit(st)
		return err
	case "stop":
		return emitStatus(d.Stop(ctx, host, svc))
	case "start":
		return emitStatus(d.Start(ctx, host, svc))
	case "restart":
		return emitStatus(d.Restart(ctx, host, svc))
	case "remove":
		if err := d.Remove(ctx, host, svc, *purge); err != nil {
			return err
		}
		return emit(map[string]string{"name": svc.Name, "removed": "true"})
	}
	return fmt.Errorf("未知命令 %s", cmd)
}

// emitStatus prints the status and returns the operation's error, so a
// failed stop still shows what the host has.
func emitStatus(st deploy.Status, err error) error {
	_ = emit(st)
	return err
}

func logs(ctx context.Context, args []string, logf func(string, ...any)) error {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	var hf hostFlags
	hf.register(fs)
	var sf serviceFlags
	sf.register(fs)
	lines := fs.Int("lines", 100, "行数")
	if err := fs.Parse(args); err != nil {
		return err
	}
	host, keys, err := hf.build()
	if err != nil {
		return err
	}
	svc, err := sf.build(nil)
	if err != nil {
		return err
	}
	out, err := (&deploy.Deployer{Keys: keys, Logf: logf}).Logs(ctx, host, svc, *lines)
	if err != nil {
		return err
	}
	// Every command prints one JSON document on stdout; the log text rides in
	// it as a string, newlines and all.
	return emit(map[string]any{"name": svc.Name, "dir": svc.Dir, "logs": out})
}

// relay runs a socks5 relay with BIND enabled in this process. A relay
// without credentials would let anyone publish ports on this machine, so
// credentials are required unless --insecure says otherwise.
func relay(ctx context.Context, args []string, logf func(string, ...any)) error {
	fs := flag.NewFlagSet("relay", flag.ContinueOnError)
	listen := fs.String("listen", ":18443", "监听地址")
	user := fs.String("user", "", "中继用户名")
	password := fs.String("password", os.Getenv("PIER_RELAY_PASSWORD"), "中继口令；也可用环境变量 PIER_RELAY_PASSWORD")
	insecure := fs.Bool("insecure", false, "允许不带凭据的中继（任何人都能在本机发布端口）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	spec := "socks5://" + *listen + "?bind=true"
	switch {
	case *user != "" && *password != "":
		spec = "socks5://" + *user + ":" + *password + "@" + *listen + "?bind=true"
	case !*insecure:
		return errors.New("中继需要凭据：给 --user 和 --password（或环境变量 PIER_RELAY_PASSWORD）；确实要开放中继用 --insecure")
	}
	logf("relay: socks5 with BIND on %s", *listen)
	if err := gostcmd.Run(ctx, []string{spec}, nil); err != nil {
		return err
	}
	return nil
}

// publish forwards local ports to a relay in this process, until stopped.
func publish(ctx context.Context, args []string, logf func(string, ...any)) error {
	fs := flag.NewFlagSet("publish", flag.ContinueOnError)
	relayAddr := fs.String("relay", "", "中继 host:port")
	auth := fs.String("auth", "", "中继凭据 user:pass")
	forwards := fs.String("forward", "", "发布端口=本机地址[@绑定地址]，可重复（逗号分隔）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	spec, err := parseForwards(*relayAddr, *auth, *forwards)
	if err != nil {
		return err
	}
	services, nodes, err := spec.Commands()
	if err != nil {
		return err
	}
	for _, f := range spec.Forwards {
		logf("publish: %d -> %s on relay %s", f.PublishPort, f.Local, spec.Relay.Host())
	}
	return gostcmd.Run(ctx, services, nodes)
}

func parseForwards(relayAddr, auth, forwards string) (tunnel.Spec, error) {
	relay, err := tunnel.ParseRelay(relayAddr, auth)
	if err != nil {
		return tunnel.Spec{}, err
	}
	spec := tunnel.Spec{Relay: relay}
	for _, item := range strings.Split(forwards, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		portPart, local, ok := strings.Cut(item, "=")
		if !ok {
			return spec, fmt.Errorf("--forward %q 需要 发布端口=本机地址", item)
		}
		port, err := strconv.Atoi(portPart)
		if err != nil {
			return spec, fmt.Errorf("--forward %q 的端口无效", item)
		}
		f := tunnel.Forward{PublishPort: port, Local: local}
		if i := strings.LastIndexByte(local, '@'); i > 0 {
			f.Local, f.Bind = local[:i], local[i+1:]
		}
		spec.Forwards = append(spec.Forwards, f)
	}
	if len(spec.Forwards) == 0 {
		return spec, errors.New("需要至少一个 --forward")
	}
	return spec, nil
}
