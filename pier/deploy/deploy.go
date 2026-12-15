// Package deploy puts a service on a Linux host over SSH.
//
// A service is a directory of files, an argument vector, an environment and a
// supervision policy. Deploy makes the host match that description: it
// uploads what differs, installs a launcher and a supervisor for it, starts
// or restarts it when something changed, and waits for the health check. It
// never rolls back: every step's outcome is in the returned Status, and
// running Deploy again converges on the same state.
//
// The host's SSH key is trusted on first contact and recorded; a later change
// is refused. Credentials exist only in memory and on the wire.
package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/c1ayooo/4zops/ops"
)

// Manage names who keeps the service running.
type Manage string

const (
	// ManageAuto uses systemd when the host runs it and lets a unit be
	// installed, and nohup otherwise.
	ManageAuto Manage = ""
	// ManageSystemd insists on systemd; a host without it is an error.
	ManageSystemd Manage = "systemd"
	// ManageNohup uses a detached process with a pid file.
	ManageNohup Manage = "nohup"
)

// Restart is the supervision policy, under whichever manager.
type Restart string

const (
	RestartAlways    Restart = "always"
	RestartOnFailure Restart = "on-failure"
)

// Host is how to reach the machine: an address, a user and one way to
// authenticate. Actor names who is deploying; it is the operator on the
// connection record.
type Host struct {
	Addr       string `json:"addr"`
	User       string `json:"user"`
	Password   string `json:"-"`
	Key        string `json:"-"` // private key, PEM
	Passphrase string `json:"-"` // the private key's passphrase
	Actor      string `json:"actor,omitempty"`
	// Retrust forgets the recorded host key and records the one the host
	// shows now. It is for a reinstalled machine; the connection is then
	// trusted on first contact again, and Status says so.
	Retrust bool `json:"retrust,omitempty"`
}

// File is one file placed on the host at Dir/Remote. Mode zero means 0644.
type File struct {
	Remote string      `json:"remote"`
	Local  string      `json:"local"`
	Mode   fs.FileMode `json:"mode,omitempty"`
}

// Health is one check, run on the host itself, that says the service is up.
// At most one of the three is set.
type Health struct {
	// TCP is a host:port the host must be able to connect to.
	TCP string `json:"tcp,omitempty"`
	// HTTP is a URL the host must be able to fetch.
	HTTP string `json:"http,omitempty"`
	// Exec is a command run on the host; exit status 0 is healthy.
	Exec string `json:"exec,omitempty"`
	// Wait bounds how long the check is tried after a start. Zero is 30s.
	Wait time.Duration `json:"wait,omitempty"`
}

// Service describes one service on one host.
type Service struct {
	// Name becomes file names, the unit name and the pid file, so it is
	// limited to lower-case letters, digits and dashes.
	Name    string            `json:"name"`
	Dir     string            `json:"dir"`
	Files   []File            `json:"files,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Argv    []string          `json:"argv"`
	Restart Restart           `json:"restart,omitempty"`
	Manage  Manage            `json:"manage,omitempty"`
	Health  *Health           `json:"health,omitempty"`
}

// HealthResult is one health check's verdict.
type HealthResult struct {
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// FileStatus says of one file whether this call uploaded it.
type FileStatus struct {
	Remote   string `json:"remote"`
	SHA256   string `json:"sha256,omitempty"`
	Uploaded bool   `json:"uploaded"`
}

// Status is what the host has and what the call did.
type Status struct {
	Name        string        `json:"name"`
	Mode        string        `json:"mode,omitempty"`
	Dir         string        `json:"dir"`
	OS          string        `json:"os,omitempty"`
	Arch        string        `json:"arch,omitempty"`
	Running     bool          `json:"running"`
	PID         int           `json:"pid,omitempty"`
	Health      *HealthResult `json:"health,omitempty"`
	Files       []FileStatus  `json:"files,omitempty"`
	Restarted   bool          `json:"restarted,omitempty"`
	Trusted     Trust         `json:"trusted,omitempty"`
	Fingerprint string        `json:"fingerprint,omitempty"`
	Error       string        `json:"error,omitempty"`
}

// HostInfo is what the host says about itself before anything is installed.
type HostInfo struct {
	OS          string `json:"os"`
	Arch        string `json:"arch"`
	Systemd     bool   `json:"systemd"`
	Trusted     Trust  `json:"trusted"`
	Fingerprint string `json:"fingerprint"`
}

// Deployer runs deployments against hosts, keeping one record of their keys.
type Deployer struct {
	// Keys records the trusted host keys. Nil trusts each host on first
	// contact and keeps nothing.
	Keys *HostKeys
	// Dialer reaches the hosts; nil is a direct connection.
	Dialer ops.Dialer
	Logf   func(string, ...any)
}

func (d *Deployer) dialer() ops.Dialer {
	if d.Dialer != nil {
		return d.Dialer
	}
	return &net.Dialer{Timeout: 15 * time.Second}
}

func (d *Deployer) logf(format string, args ...any) {
	if d.Logf != nil {
		d.Logf(format, args...)
	}
}

var (
	nameRE  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)
	envKey  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	hostRE  = regexp.MustCompile(`^[A-Za-z0-9._:\[\]-]+$`)
	portRE  = regexp.MustCompile(`^[0-9]{1,5}$`)
	osLinux = "linux"
)

// Validate is the one place a Service is checked. It reports what is wrong
// and rewrites nothing: a caller that passes an odd value is told, not
// corrected.
func (s Service) Validate() error {
	if !nameRE.MatchString(s.Name) {
		return fmt.Errorf("服务名 %q 无效：只能是小写字母、数字和连字符，以字母开头，最长 40", s.Name)
	}
	if !path.IsAbs(s.Dir) || path.Clean(s.Dir) != s.Dir || s.Dir == "/" {
		return fmt.Errorf("工作目录 %q 无效：必须是规范化的绝对路径，且不是根目录", s.Dir)
	}
	seen := map[string]bool{}
	for _, f := range s.Files {
		switch {
		case f.Remote == "" || path.IsAbs(f.Remote) || path.Clean(f.Remote) != f.Remote ||
			f.Remote == ".." || strings.HasPrefix(f.Remote, "../") || strings.HasPrefix(f.Remote, "."):
			return fmt.Errorf("文件路径 %q 无效：必须是工作目录下的相对路径，不以点开头", f.Remote)
		case seen[f.Remote]:
			return fmt.Errorf("文件 %s 声明了两次", f.Remote)
		case strings.TrimSpace(f.Local) == "":
			return fmt.Errorf("文件 %s 没有本地来源", f.Remote)
		case f.Mode&^0o777 != 0:
			return fmt.Errorf("文件 %s 的权限位无效：%o", f.Remote, f.Mode)
		}
		seen[f.Remote] = true
	}
	for i, a := range s.Argv {
		if strings.ContainsRune(a, 0) {
			return fmt.Errorf("argv[%d] 含有 NUL", i)
		}
	}
	// Operations on an installed service (status, start, stop, logs, remove)
	// do not need the argument vector; Deploy requires it.
	if len(s.Argv) > 0 {
		a0 := path.Clean(s.Argv[0])
		if strings.HasPrefix(a0, "-") {
			return fmt.Errorf("argv[0] %q 无效：不能以连字符开头", s.Argv[0])
		} else if !path.IsAbs(a0) {
			// A relative program is one of the files: it must be declared, and
			// it must arrive with its execute bit, or the service cannot start.
			// It is compared cleaned, so "./run" names the file "run".
			found := false
			for _, f := range s.Files {
				if f.Remote == a0 {
					found = true
					if f.Mode&0o111 == 0 {
						return fmt.Errorf("argv[0] %q 没有执行位：它的 Mode 需要 0o755 一类的值", s.Argv[0])
					}
				}
			}
			if !found {
				return fmt.Errorf("argv[0] %q 是相对路径，但 Files 里没有它", s.Argv[0])
			}
		}
	}
	keys := make([]string, 0, len(s.Env))
	for k := range s.Env {
		keys = append(keys, k)
	}
	sortStrings(keys)
	for _, k := range keys {
		if !envKey.MatchString(k) {
			return fmt.Errorf("环境变量名 %q 无效", k)
		}
		if strings.ContainsRune(s.Env[k], 0) {
			return fmt.Errorf("环境变量 %s 的值含有 NUL", k)
		}
	}
	switch s.Restart {
	case "", RestartAlways, RestartOnFailure:
	default:
		return fmt.Errorf("重启策略 %q 无效：只能是 always 或 on-failure", s.Restart)
	}
	switch s.Manage {
	case ManageAuto, ManageSystemd, ManageNohup:
	default:
		return fmt.Errorf("托管方式 %q 无效：只能是 systemd 或 nohup", s.Manage)
	}
	return validateHealth(s.Health)
}

func validateHealth(h *Health) error {
	if h == nil {
		return nil
	}
	set := 0
	for _, v := range []string{h.TCP, h.HTTP, h.Exec} {
		if strings.TrimSpace(v) != "" {
			set++
		}
	}
	if set != 1 {
		return errors.New("健康检查只能是 TCP、HTTP、命令三者之一")
	}
	if h.Wait != 0 && (h.Wait < time.Second || h.Wait > 10*time.Minute) {
		return fmt.Errorf("健康检查等待时间 %s 无效：需要在 1 秒到 10 分钟之间", h.Wait)
	}
	if strings.TrimSpace(h.TCP) != "" {
		host, port, err := net.SplitHostPort(strings.TrimSpace(h.TCP))
		if err != nil || !hostRE.MatchString(host) || !portRE.MatchString(port) {
			return fmt.Errorf("TCP 健康检查 %q 无效：需要 host:port", h.TCP)
		}
	}
	if strings.TrimSpace(h.HTTP) != "" {
		u, err := url.Parse(strings.TrimSpace(h.HTTP))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("HTTP 健康检查 %q 无效：需要 http 或 https 地址", h.HTTP)
		}
	}
	if strings.ContainsRune(h.Exec, 0) {
		return errors.New("命令健康检查含有 NUL")
	}
	return nil
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func (s Service) restart() Restart {
	if s.Restart == "" {
		return RestartAlways
	}
	return s.Restart
}

func (s Service) wait() time.Duration {
	if s.Health == nil || s.Health.Wait == 0 {
		return 30 * time.Second
	}
	return s.Health.Wait
}

// The generated file names, all dot files in Dir so a Service's own files
// cannot collide with them.
func (s Service) launcherPath() string { return path.Join(s.Dir, "."+s.Name+".start.sh") }
func (s Service) pidPath() string      { return path.Join(s.Dir, "."+s.Name+".pid") }
func (s Service) logPath() string      { return path.Join(s.Dir, "."+s.Name+".log") }

// launcher is the script both managers run: it enters the directory, sets the
// environment and becomes the service. Every value is one quoted shell word.
func (s Service) launcher() string {
	var b strings.Builder
	fmt.Fprintf(&b, "#!/bin/sh\n# Written by 4zpier for service %s. Redeploying rewrites it.\n", s.Name)
	fmt.Fprintf(&b, "cd -- %s || exit 1\n", quote(s.Dir))
	keys := make([]string, 0, len(s.Env))
	for k := range s.Env {
		keys = append(keys, k)
	}
	sortStrings(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "export %s=%s\n", k, quote(s.Env[k]))
	}
	b.WriteString("exec")
	for _, a := range s.Argv {
		b.WriteString(" " + quote(a))
	}
	b.WriteString("\n")
	return b.String()
}

// Probe asks the host what it is. It connects, so it also performs the host
// key check and reports how the key was trusted.
func (d *Deployer) Probe(ctx context.Context, h Host) (HostInfo, error) {
	c, err := d.dial(ctx, h)
	if err != nil {
		return HostInfo{}, err
	}
	defer c.Close()
	info, err := d.inspect(ctx, c)
	if err != nil {
		return HostInfo{}, err
	}
	return HostInfo{OS: info.os, Arch: info.arch, Systemd: info.systemd, Trusted: c.trust, Fingerprint: c.fingerprint}, nil
}

// managerFor names the manager that will run the service on this host: the
// one asked for, or systemd when the host has it and nohup when it does not.
// Insisting on systemd on a host without it is an error, not a fallback.
func managerFor(svc Service, facts hostFacts) (string, error) {
	switch svc.Manage {
	case ManageSystemd:
		if !facts.systemd {
			return "", errors.New("要求 systemd 托管，但主机没有 systemd 或不允许安装单元")
		}
		return "systemd", nil
	case ManageNohup:
		return "nohup", nil
	}
	if facts.systemd {
		return "systemd", nil
	}
	return "nohup", nil
}

type hostFacts struct {
	os, arch string
	systemd  bool
}

// inspect runs the three questions in one command.
func (d *Deployer) inspect(ctx context.Context, c *clientConn) (hostFacts, error) {
	var facts hostFacts
	out, err := c.must(ctx,
		"uname -s\nuname -m\nif "+systemdProbeCmd()+"; then echo systemd; else echo nohup; fi", nil)
	if err != nil {
		return facts, fmt.Errorf("识别主机：%w", err)
	}
	lines := strings.Fields(strings.TrimSpace(out))
	if len(lines) != 3 {
		return facts, fmt.Errorf("识别主机：回答不是三行（%q）", tailOf(out, 200))
	}
	facts = hostFacts{os: strings.ToLower(lines[0]), arch: lines[1], systemd: lines[2] == "systemd"}
	if facts.os != osLinux {
		return facts, fmt.Errorf("主机是 %s，部署只支持 Linux", lines[0])
	}
	return facts, nil
}

// Deploy makes the host run the service as described.
func (d *Deployer) Deploy(ctx context.Context, h Host, svc Service) (Status, error) {
	if err := svc.Validate(); err != nil {
		return Status{Name: svc.Name, Dir: svc.Dir}, err
	}
	if len(svc.Argv) == 0 || strings.TrimSpace(svc.Argv[0]) == "" {
		return Status{Name: svc.Name, Dir: svc.Dir}, errors.New("argv 不能为空")
	}
	st := Status{Name: svc.Name, Dir: svc.Dir}
	c, err := d.dial(ctx, h)
	if err != nil {
		st.Error = err.Error()
		return st, err
	}
	defer c.Close()
	st.Trusted, st.Fingerprint = c.trust, c.fingerprint

	facts, err := d.inspect(ctx, c)
	if err != nil {
		st.Error = err.Error()
		return st, err
	}
	st.OS, st.Arch = facts.os, facts.arch
	mode, err := managerFor(svc, facts)
	if err != nil {
		st.Error = err.Error()
		return st, err
	}
	st.Mode = mode
	m := managed{c: c, svc: svc, mode: mode, logf: d.logf}

	if _, err := c.must(ctx, "mkdir -p -- "+quote(svc.Dir), nil); err != nil {
		st.Error = err.Error()
		return st, fmt.Errorf("创建工作目录：%w", err)
	}
	changed, err := d.uploadFiles(ctx, c, svc, &st)
	if err != nil {
		st.Error = err.Error()
		return st, err
	}
	genChanged, err := m.writeGenerated(ctx)
	if err != nil {
		st.Error = err.Error()
		return st, err
	}
	changed = changed || genChanged
	d.logf("deploy %s: host %s/%s, %s, changed=%v", svc.Name, facts.os, facts.arch, mode, changed)

	if err := m.ensureRunning(ctx, changed); err != nil {
		st.Error = err.Error()
		return st, err
	}
	st.Restarted = changed
	if err := m.readState(ctx, &st); err != nil {
		st.Error = err.Error()
		return st, err
	}
	if res := d.waitHealthy(ctx, c, svc); res != nil {
		st.Health = res
		if !res.OK {
			err := fmt.Errorf("服务 %s 已启动但健康检查未通过：%s", svc.Name, res.Detail)
			st.Error = err.Error()
			return st, err
		}
	}
	return st, nil
}

// uploadFiles sends every declared file whose content differs from what the
// host has, and records each file's outcome on the status.
func (d *Deployer) uploadFiles(ctx context.Context, c *clientConn, svc Service, st *Status) (bool, error) {
	rels := make([]string, len(svc.Files))
	for i, f := range svc.Files {
		rels[i] = f.Remote
	}
	have, err := c.remoteHashes(ctx, svc.Dir, rels)
	if err != nil {
		return false, fmt.Errorf("读取主机上的文件摘要：%w", err)
	}
	dirs := map[string]bool{}
	for _, r := range rels {
		if dir := path.Dir(r); dir != "." {
			dirs[dir] = true
		}
	}
	if len(dirs) > 0 {
		list := make([]string, 0, len(dirs))
		for dir := range dirs {
			list = append(list, quote(path.Join(svc.Dir, dir)))
		}
		sortStrings(list)
		if _, err := c.must(ctx, "mkdir -p -- "+strings.Join(list, " "), nil); err != nil {
			return false, fmt.Errorf("创建子目录：%w", err)
		}
	}
	changed := false
	for _, f := range svc.Files {
		fs := FileStatus{Remote: f.Remote}
		sum, _, err := fileDigest(f.Local)
		if err != nil {
			return changed, fmt.Errorf("读取本地文件 %s：%w", f.Local, err)
		}
		fs.SHA256 = sum
		if have[f.Remote] == sum {
			st.Files = append(st.Files, fs)
			continue
		}
		mode := f.Mode.Perm()
		if mode == 0 {
			mode = 0o644
		}
		fh, err := openUpload(f.Local)
		if err != nil {
			return changed, err
		}
		d.logf("deploy %s: uploading %s", svc.Name, f.Remote)
		got, err := c.put(ctx, path.Join(svc.Dir, f.Remote), strconv.FormatUint(uint64(mode), 8), fh)
		fh.Close()
		if err != nil {
			return changed, fmt.Errorf("上传 %s：%w", f.Remote, err)
		}
		if got != sum {
			return changed, fmt.Errorf("上传 %s：主机上的摘要不符（发出 %s，主机存了 %s）", f.Remote, sum[:12], got[:12])
		}
		fs.Uploaded = true
		changed = true
		st.Files = append(st.Files, fs)
	}
	return changed, nil
}

// openUpload opens a file for streaming to the host.
func openUpload(local string) (io.ReadCloser, error) {
	return os.Open(local)
}

// Status reports what the host has for the service, without changing it.
func (d *Deployer) Status(ctx context.Context, h Host, svc Service) (Status, error) {
	if err := svc.Validate(); err != nil {
		return Status{Name: svc.Name, Dir: svc.Dir}, err
	}
	c, err := d.dial(ctx, h)
	if err != nil {
		return Status{Name: svc.Name, Dir: svc.Dir, Error: err.Error()}, err
	}
	defer c.Close()
	facts, err := d.inspect(ctx, c)
	if err != nil {
		return Status{Name: svc.Name, Dir: svc.Dir, Error: err.Error()}, err
	}
	mode, err := managerFor(svc, facts)
	if err != nil {
		return Status{Name: svc.Name, Dir: svc.Dir, Error: err.Error()}, err
	}
	st := Status{Name: svc.Name, Dir: svc.Dir, Mode: mode, OS: facts.os, Arch: facts.arch,
		Trusted: c.trust, Fingerprint: c.fingerprint}
	m := managed{c: c, svc: svc, mode: mode, logf: d.logf}
	if err := m.readState(ctx, &st); err != nil {
		st.Error = err.Error()
		return st, err
	}
	st.Health = d.checkOnce(ctx, c, svc)
	return st, nil
}

// Stop, Start and Restart act on the service under its manager.
func (d *Deployer) Stop(ctx context.Context, h Host, svc Service) (Status, error) {
	return d.act(ctx, h, svc, func(ctx context.Context, m managed, st *Status) error {
		return m.stop(ctx)
	})
}

func (d *Deployer) Start(ctx context.Context, h Host, svc Service) (Status, error) {
	return d.act(ctx, h, svc, func(ctx context.Context, m managed, st *Status) error {
		return m.start(ctx)
	})
}

func (d *Deployer) Restart(ctx context.Context, h Host, svc Service) (Status, error) {
	return d.act(ctx, h, svc, func(ctx context.Context, m managed, st *Status) error {
		return m.restart(ctx)
	})
}

func (d *Deployer) act(ctx context.Context, h Host, svc Service, do func(context.Context, managed, *Status) error) (Status, error) {
	if err := svc.Validate(); err != nil {
		return Status{Name: svc.Name, Dir: svc.Dir}, err
	}
	c, err := d.dial(ctx, h)
	if err != nil {
		return Status{Name: svc.Name, Dir: svc.Dir, Error: err.Error()}, err
	}
	defer c.Close()
	facts, err := d.inspect(ctx, c)
	if err != nil {
		return Status{Name: svc.Name, Dir: svc.Dir, Error: err.Error()}, err
	}
	mode, err := managerFor(svc, facts)
	if err != nil {
		return Status{Name: svc.Name, Dir: svc.Dir, Error: err.Error()}, err
	}
	st := Status{Name: svc.Name, Dir: svc.Dir, Mode: mode, OS: facts.os, Arch: facts.arch,
		Trusted: c.trust, Fingerprint: c.fingerprint}
	m := managed{c: c, svc: svc, mode: mode, logf: d.logf}
	if err := do(ctx, m, &st); err != nil {
		st.Error = err.Error()
		return st, err
	}
	if err := m.readState(ctx, &st); err != nil {
		st.Error = err.Error()
		return st, err
	}
	st.Health = d.checkOnce(ctx, c, svc)
	return st, nil
}

// Remove stops the service and takes away what Deploy installed: the unit or
// the pid file, and the launcher. The Service's own files stay unless purge
// is set, which deletes the whole directory.
func (d *Deployer) Remove(ctx context.Context, h Host, svc Service, purge bool) error {
	if err := svc.Validate(); err != nil {
		return err
	}
	c, err := d.dial(ctx, h)
	if err != nil {
		return err
	}
	defer c.Close()
	facts, err := d.inspect(ctx, c)
	if err != nil {
		return err
	}
	mode, err := managerFor(svc, facts)
	if err != nil {
		return err
	}
	m := managed{c: c, svc: svc, mode: mode, logf: d.logf}
	if err := m.remove(ctx); err != nil {
		return err
	}
	if purge {
		if _, err := c.must(ctx, "rm -rf -- "+quote(svc.Dir), nil); err != nil {
			return fmt.Errorf("删除目录 %s：%w", svc.Dir, err)
		}
	}
	return nil
}

// Logs returns the last lines the service wrote, under its manager.
func (d *Deployer) Logs(ctx context.Context, h Host, svc Service, lines int) (string, error) {
	if err := svc.Validate(); err != nil {
		return "", err
	}
	if lines <= 0 || lines > 1000 {
		lines = 100
	}
	c, err := d.dial(ctx, h)
	if err != nil {
		return "", err
	}
	defer c.Close()
	facts, err := d.inspect(ctx, c)
	if err != nil {
		return "", err
	}
	mode, err := managerFor(svc, facts)
	if err != nil {
		return "", err
	}
	m := managed{c: c, svc: svc, mode: mode, logf: d.logf}
	return m.logs(ctx, lines)
}
