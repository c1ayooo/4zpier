package deploy

import (
	"context"
	"fmt"
	"path"
	"strconv"
	"strings"
)

// unitDir is where systemd units are installed, and systemdProbeCmd is the
// shell test that says the host runs systemd and lets this user install one.
// Variables so tests can point them at a sandbox.
var (
	unitDir       = "/etc/systemd/system"
	systemdRunDir = "/run/systemd/system"
)

func systemdProbeCmd() string {
	return "test -d " + quote(systemdRunDir) + " && command -v systemctl >/dev/null 2>&1 && test -w " + quote(unitDir)
}

// managed is a service under one manager on one open connection.
type managed struct {
	c    *clientConn
	svc  Service
	mode string // systemd | nohup
	logf func(string, ...any)
}

func (m managed) unitPath() string { return path.Join(unitDir, m.svc.Name+".service") }

// unit is the systemd unit. It only ever runs the launcher, so no service
// argument or environment value has to survive systemd's own quoting rules.
func (m managed) unit() string {
	restart := "always"
	if m.svc.restart() == RestartOnFailure {
		restart = "on-failure"
	}
	return "[Unit]\n" +
		"Description=4zpier service " + m.svc.Name + "\n" +
		"After=network-online.target\n" +
		"Wants=network-online.target\n" +
		"\n" +
		"[Service]\n" +
		"Type=simple\n" +
		"WorkingDirectory=" + m.svc.Dir + "\n" +
		"ExecStart=/bin/sh " + m.svc.launcherPath() + "\n" +
		"Restart=" + restart + "\n" +
		"RestartSec=3\n" +
		"\n" +
		"[Install]\n" +
		"WantedBy=multi-user.target\n"
}

// writeGenerated installs the launcher and, under systemd, the unit — each
// only when its content differs from what the host has. It reports whether
// anything was written.
func (m managed) writeGenerated(ctx context.Context) (bool, error) {
	type generated struct{ file, body string }
	items := []generated{{m.svc.launcherPath(), m.svc.launcher()}}
	if m.mode == "systemd" {
		items = append(items, generated{m.unitPath(), m.unit()})
	}
	rels := make([]string, len(items))
	for i, it := range items {
		rels[i] = it.file
	}
	have, err := m.c.remoteHashes(ctx, "/", rels)
	if err != nil {
		return false, fmt.Errorf("读取生成文件的摘要：%w", err)
	}
	if m.mode == "systemd" {
		if _, err := m.c.must(ctx, "mkdir -p -- "+quote(unitDir), nil); err != nil {
			return false, fmt.Errorf("创建单元目录：%w", err)
		}
	}
	changed := false
	for _, it := range items {
		sum := textDigest(it.body)
		if have[it.file] == sum {
			continue
		}
		got, err := m.c.put(ctx, it.file, "0644", strings.NewReader(it.body))
		if err != nil {
			return changed, fmt.Errorf("写入 %s：%w", it.file, err)
		}
		if got != sum {
			return changed, fmt.Errorf("写入 %s：主机上的摘要不符", it.file)
		}
		changed = true
	}
	return changed, nil
}

// ensureRunning brings the service up after Deploy wrote the files: a change
// restarts it, so it runs what was just installed; no change only starts it
// if it is down.
func (m managed) ensureRunning(ctx context.Context, changed bool) error {
	if m.mode == "systemd" {
		if changed {
			_, err := m.c.must(ctx, "systemctl daemon-reload && systemctl enable "+m.svc.Name+" >/dev/null 2>&1 && systemctl restart "+m.svc.Name, nil)
			return err
		}
		_, err := m.c.must(ctx, "systemctl enable "+m.svc.Name+" >/dev/null 2>&1; systemctl start "+m.svc.Name, nil)
		return err
	}
	running, _, err := m.nohupRunning(ctx)
	if err != nil {
		return err
	}
	if !changed && running {
		return nil
	}
	if running {
		if err := m.nohupStop(ctx); err != nil {
			return err
		}
	}
	return m.nohupStart(ctx)
}

// readState fills the status with whether the service runs and under which
// pid.
func (m managed) readState(ctx context.Context, st *Status) error {
	if m.mode == "systemd" {
		out, err := m.c.must(ctx, "systemctl is-active "+m.svc.Name+" >/dev/null 2>&1 && echo running || echo stopped\n"+
			"systemctl show -p MainPID --value "+m.svc.Name+" 2>/dev/null", nil)
		if err != nil {
			return fmt.Errorf("读取服务状态：%w", err)
		}
		lines := strings.Fields(strings.TrimSpace(out))
		if len(lines) < 2 {
			return fmt.Errorf("读取服务状态：回答不是两行（%q）", tailOf(out, 200))
		}
		st.Running = lines[0] == "running"
		st.PID, _ = strconv.Atoi(lines[1])
		return nil
	}
	running, pid, err := m.nohupRunning(ctx)
	if err != nil {
		return err
	}
	st.Running, st.PID = running, pid
	return nil
}

func (m managed) stop(ctx context.Context) error {
	if m.mode == "systemd" {
		_, err := m.c.must(ctx, "systemctl stop "+m.svc.Name, nil)
		return err
	}
	return m.nohupStop(ctx)
}

func (m managed) start(ctx context.Context) error {
	if m.mode == "systemd" {
		_, err := m.c.must(ctx, "systemctl start "+m.svc.Name, nil)
		return err
	}
	return m.nohupStart(ctx)
}

func (m managed) restart(ctx context.Context) error {
	if m.mode == "systemd" {
		_, err := m.c.must(ctx, "systemctl restart "+m.svc.Name, nil)
		return err
	}
	if err := m.nohupStop(ctx); err != nil {
		return err
	}
	return m.nohupStart(ctx)
}

// remove stops the service and takes away the unit or the pid file and the
// launcher.
func (m managed) remove(ctx context.Context) error {
	if m.mode == "systemd" {
		if _, err := m.c.must(ctx, "systemctl stop "+m.svc.Name+" 2>/dev/null; systemctl disable "+m.svc.Name+" 2>/dev/null; "+
			"rm -f -- "+quote(m.unitPath())+"; systemctl daemon-reload 2>/dev/null", nil); err != nil {
			return fmt.Errorf("卸载单元：%w", err)
		}
		return m.rmGenerated(ctx, false)
	}
	if err := m.nohupStop(ctx); err != nil {
		return err
	}
	return m.rmGenerated(ctx, true)
}

func (m managed) rmGenerated(ctx context.Context, log bool) error {
	files := []string{quote(m.svc.launcherPath()), quote(m.svc.pidPath())}
	if log {
		files = append(files, quote(m.svc.logPath()))
	}
	if _, err := m.c.must(ctx, "rm -f -- "+strings.Join(files, " "), nil); err != nil {
		return fmt.Errorf("删除生成文件：%w", err)
	}
	return nil
}

func (m managed) logs(ctx context.Context, lines int) (string, error) {
	var out string
	var err error
	if m.mode == "systemd" {
		out, err = m.c.must(ctx, fmt.Sprintf("journalctl -u %s -n %d --no-pager 2>&1 | tail -n %d", m.svc.Name, lines, lines), nil)
	} else {
		out, err = m.c.must(ctx, "tail -n "+strconv.Itoa(lines)+" "+quote(m.svc.logPath())+" 2>&1", nil)
	}
	if err != nil {
		return "", fmt.Errorf("读取日志：%w", err)
	}
	return out, nil
}

// nohupRunning reports whether the pid file names a live process. A pid that
// was reused by another process after a crash reads as running: that is the
// known limit of the nohup manager, and why systemd is preferred.
func (m managed) nohupRunning(ctx context.Context) (bool, int, error) {
	pidRel, dir := "."+m.svc.Name+".pid", m.svc.Dir
	res, err := m.c.exec(ctx, "cd -- "+quote(dir)+" 2>/dev/null && [ -f "+quote(pidRel)+" ] && pid=$(cat "+quote(pidRel)+") && kill -0 \"$pid\" 2>/dev/null && echo \"$pid\"", nil)
	if err != nil {
		return false, 0, fmt.Errorf("读取进程状态：%w", err)
	}
	if res.code != 0 {
		return false, 0, nil
	}
	pid, err := strconv.Atoi(strings.TrimSpace(res.out))
	if err != nil {
		return false, 0, fmt.Errorf("进程文件里的 pid %q 无效", strings.TrimSpace(res.out))
	}
	return true, pid, nil
}

// nohupStart runs the launcher detached: no hang-up on session close, output
// to the log file, nothing on stdin. The launcher execs into the service, so
// the pid nohup reports is the service's own.
func (m managed) nohupStart(ctx context.Context) error {
	pidRel, logRel := "."+m.svc.Name+".pid", "."+m.svc.Name+".log"
	cmd := "cd -- " + quote(m.svc.Dir) + " || exit 1\n" +
		"nohup sh " + quote("."+m.svc.Name+".start.sh") + " >> " + quote(logRel) + " 2>&1 < /dev/null &\n" +
		"echo $! > " + quote(pidRel) + "\n"
	if _, err := m.c.must(ctx, cmd, nil); err != nil {
		return fmt.Errorf("启动服务：%w", err)
	}
	return nil
}

// nohupStop ends the process the pid file names, waits for it to go, and
// takes the pid file away. A service that is already down is not an error.
func (m managed) nohupStop(ctx context.Context) error {
	pidRel := "." + m.svc.Name + ".pid"
	cmd := "cd -- " + quote(m.svc.Dir) + " 2>/dev/null || exit 0\n" +
		"[ -f " + quote(pidRel) + " ] || exit 0\n" +
		"pid=$(cat " + quote(pidRel) + ")\n" +
		"kill \"$pid\" 2>/dev/null\n" +
		"i=0\n" +
		"while [ $i -lt 50 ] && kill -0 \"$pid\" 2>/dev/null; do sleep 0.2; i=$((i+1)); done\n" +
		"kill -0 \"$pid\" 2>/dev/null && kill -9 \"$pid\" 2>/dev/null\n" +
		"rm -f -- " + quote(pidRel) + "\n"
	if _, err := m.c.must(ctx, cmd, nil); err != nil {
		return fmt.Errorf("停止服务：%w", err)
	}
	return nil
}
