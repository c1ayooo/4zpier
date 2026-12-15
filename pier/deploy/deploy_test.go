package deploy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/c1ayooo/4zops/ops"
)

// 复现：上传只看「发没发过」，主机上的文件坏了也当它在。部署必须比对主机上的
// 摘要：不同的才传，传完再核对主机存下的摘要。
func TestDeployUploadsWhatDiffersAndVerifiesIt(t *testing.T) {
	sb := newSandbox(t)
	h := newTestHost(t)
	d, host := sb.deployer(t, h, nil)
	local := t.TempDir()
	big := writeFile(t, local, "bin/data.bin", randomBytes(t, 2<<20))
	sub := writeFile(t, local, "sub/cfg.txt", []byte("first\n"))
	svc := Service{
		Name:   "up-svc",
		Dir:    filepath.Join(sb.root, "opt/up"),
		Files:  []File{{Remote: "data.bin", Local: big}, {Remote: "conf/cfg.txt", Local: sub}},
		Argv:   []string{"/bin/true"},
		Manage: ManageNohup,
	}
	// /bin/true exits at once: the service is "running" for no time. The
	// upload is what is under test, so there is no health check.

	st, err := d.Deploy(ctxFor(t), host, svc)
	if err != nil && !strings.Contains(err.Error(), "健康") {
		t.Fatal(err)
	}
	for _, f := range st.Files {
		if !f.Uploaded {
			t.Fatalf("%s 应当被上传：%+v", f.Remote, f)
		}
	}
	got, err := sb.hostFile("opt/up/data.bin")
	if err != nil || len(got) != 2<<20 {
		t.Fatalf("主机上的 data.bin 不对：%v, %d 字节", err, len(got))
	}
	if info, err := os.Stat(filepath.Join(sb.root, "opt/up/data.bin")); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("data.bin 的权限应为 0644：%v %v", err, info)
	}
	if cfg, _ := sb.hostFile("opt/up/conf/cfg.txt"); string(cfg) != "first\n" {
		t.Fatalf("子目录里的文件不对：%q", cfg)
	}

	// Again, nothing changed: nothing is sent.
	st, err = d.Deploy(ctxFor(t), host, svc)
	if err != nil && !strings.Contains(err.Error(), "健康") {
		t.Fatal(err)
	}
	for _, f := range st.Files {
		if f.Uploaded {
			t.Fatalf("%s 没变却又被传了一次", f.Remote)
		}
	}

	// The host's copy is damaged: the next deploy sees it and repairs it.
	if err := os.WriteFile(filepath.Join(sb.root, "opt/up/conf/cfg.txt"), []byte("broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Deploy(ctxFor(t), host, svc); err != nil && !strings.Contains(err.Error(), "健康") {
		t.Fatal(err)
	}
	if cfg, _ := sb.hostFile("opt/up/conf/cfg.txt"); string(cfg) != "first\n" {
		t.Fatalf("损坏的文件没有被修回：%q", cfg)
	}
}

// A relative program must be one of the files and arrive executable; the
// generated files are dot files a Service cannot name.
func TestServiceValidation(t *testing.T) {
	dir := "/opt/x"
	bin := writeFile(t, t.TempDir(), "prog", []byte("#!/bin/sh\n"))
	base := Service{Name: "ok", Dir: dir, Files: []File{{Remote: "prog", Local: bin, Mode: 0o755}}, Argv: []string{"./prog"}}
	if err := base.Validate(); err != nil {
		t.Fatalf("合法的服务被拒绝：%v", err)
	}
	for name, mutate := range map[string]func(*Service){
		"服务名带大写":       func(s *Service) { s.Name = "Bad" },
		"服务名像路径":       func(s *Service) { s.Name = "a/b" },
		"目录是相对路径":      func(s *Service) { s.Dir = "opt/x" },
		"目录没有规范化":      func(s *Service) { s.Dir = "/opt//x/" },
		"目录是根":         func(s *Service) { s.Dir = "/" },
		"文件路径是绝对的":     func(s *Service) { s.Files[0].Remote = "/etc/passwd" },
		"文件路径逃出目录":     func(s *Service) { s.Files[0].Remote = "../x" },
		"文件名撞上生成文件":    func(s *Service) { s.Files[0].Remote = ".ok.start.sh" },
		"程序不在文件清单里":    func(s *Service) { s.Files = nil },
		"程序没有执行位":      func(s *Service) { s.Files[0].Mode = 0o644 },
		"程序名以连字符开头":    func(s *Service) { s.Argv = []string{"-x"} },
		"环境变量名无效":      func(s *Service) { s.Env = map[string]string{"1A-B": "x"} },
		"重启策略未知":       func(s *Service) { s.Restart = "never" },
		"托管方式未知":       func(s *Service) { s.Manage = "supervisor" },
		"两种健康检查同时给":    func(s *Service) { s.Health = &Health{TCP: "a:1", Exec: "true"} },
		"没有健康检查内容":     func(s *Service) { s.Health = &Health{} },
		"TCP 检查不是主机端口": func(s *Service) { s.Health = &Health{TCP: "localhost"} },
		"HTTP 检查不是地址":  func(s *Service) { s.Health = &Health{HTTP: "ftp://x"} },
		"等待时间超出范围":     func(s *Service) { s.Health = &Health{Exec: "true", Wait: time.Hour} },
		"环境值带 NUL":     func(s *Service) { s.Env = map[string]string{"A": "x\x00y"} },
	} {
		svc := base
		svc.Files = append([]File(nil), base.Files...)
		mutate(&svc)
		if err := svc.Validate(); err == nil {
			t.Fatalf("%s 应被拒绝", name)
		}
	}
}

// systemd: the unit runs the launcher and nothing else, enable and restart
// follow a change, an unchanged deploy does not restart.
func TestDeployUnderSystemd(t *testing.T) {
	sb := newSandbox(t)
	sb.withSystemd()
	h := newTestHost(t)
	d, host := sb.deployer(t, h, nil)
	svc, _ := simpleService(sb, "opt/sys", "#!/bin/sh\nwhile true; do sleep 1; done\n")
	svc.Health = &Health{Exec: "test -x " + svc.Dir + "/svc.sh"}

	st, err := d.Deploy(ctxFor(t), host, svc)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode != "systemd" || !st.Running || st.PID != 4242 || !st.Restarted || st.Health == nil || !st.Health.OK {
		t.Fatalf("状态不对：%+v", st)
	}
	unit, err := os.ReadFile(filepath.Join(unitDir, "demo-svc.service"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ExecStart=/bin/sh " + svc.launcherPath(), "WorkingDirectory=" + svc.Dir, "Restart=always"} {
		if !strings.Contains(string(unit), want) {
			t.Fatalf("单元里缺少 %q：\n%s", want, unit)
		}
	}
	if strings.Contains(string(unit), "GREETING") {
		t.Fatalf("环境值不该进单元（systemd 有自己的引号规则）：\n%s", unit)
	}
	launcher, _ := sb.hostFile(strings.TrimPrefix(svc.launcherPath(), sb.root))
	if !strings.Contains(string(launcher), `export GREETING='hello '\''world'\'' $notexpanded'`) {
		t.Fatalf("启动脚本里的环境值没有被安全引用：\n%s", launcher)
	}
	if calls := sb.calls(); !containsSeq(calls, "daemon-reload", "enable demo-svc", "restart demo-svc") {
		t.Fatalf("首次部署的 systemctl 调用不对：%v", calls)
	}

	// Unchanged: no restart.
	if _, err := d.Deploy(ctxFor(t), host, svc); err != nil {
		t.Fatal(err)
	}
	if calls := sb.calls(); count(calls, "restart demo-svc") != 1 {
		t.Fatalf("没有变化时不该重启：%v", calls)
	}
	// Changed: restarted, enabled stays.
	svc.Files[0].Local = writeFile(t, t.TempDir(), "svc.sh", []byte("#!/bin/sh\nwhile true; do sleep 2; done\n"))
	if _, err := d.Deploy(ctxFor(t), host, svc); err != nil {
		t.Fatal(err)
	}
	if calls := sb.calls(); count(calls, "restart demo-svc") != 2 {
		t.Fatalf("有变化时应当重启：%v", calls)
	}

	// Stop and Start go through systemctl.
	if _, err := d.Stop(ctxFor(t), host, svc); err != nil {
		t.Fatal(err)
	}
	if st, err := d.Status(ctxFor(t), host, svc); err != nil || st.Running {
		t.Fatalf("停止后状态不对：%+v %v", st, err)
	}
	if _, err := d.Start(ctxFor(t), host, svc); err != nil {
		t.Fatal(err)
	}
	if st, _ := d.Status(ctxFor(t), host, svc); !st.Running {
		t.Fatalf("启动后状态不对：%+v", st)
	}
	logs, err := d.Logs(ctxFor(t), host, svc, 10)
	if err != nil || !strings.Contains(logs, "restarted demo-svc") {
		t.Fatalf("日志不对：%q %v", logs, err)
	}
	if err := d.Remove(ctxFor(t), host, svc, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(unitDir, "demo-svc.service")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("卸载后单元还在：%v", err)
	}
	if _, err := os.Stat(filepath.Join(sb.root, strings.TrimPrefix(svc.launcherPath(), sb.root))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("卸载后启动脚本还在：%v", err)
	}
	if _, err := os.Stat(filepath.Join(svc.Dir, "svc.sh")); err != nil {
		t.Fatalf("不清理时服务自己的文件应当保留：%v", err)
	}
}

// Insisting on systemd on a host without it is refused, not downgraded.
func TestDeployRefusesSystemdOnAHostWithoutIt(t *testing.T) {
	sb := newSandbox(t)
	h := newTestHost(t)
	d, host := sb.deployer(t, h, nil)
	svc, _ := simpleService(sb, "opt/x", "#!/bin/sh\nwhile true; do sleep 1; done\n")
	svc.Manage = ManageSystemd
	if _, err := d.Deploy(ctxFor(t), host, svc); err == nil || !strings.Contains(err.Error(), "systemd") {
		t.Fatalf("应当因为主机没有 systemd 而失败，得到 %v", err)
	}
}

// nohup: a real detached process, found again by its pid file, stopped on
// request, and the service's own environment reaches it intact.
func TestDeployUnderNohupRunsARealProcess(t *testing.T) {
	sb := newSandbox(t)
	h := newTestHost(t)
	d, host := sb.deployer(t, h, nil)
	svc, _ := simpleService(sb, "opt/nohup", "#!/bin/sh\necho \"$GREETING\" > ready\ntrap 'exit 0' TERM\nwhile true; do sleep 1; done\n")
	svc.Health = &Health{Exec: "test -f " + svc.Dir + "/ready"}

	st, err := d.Deploy(ctxFor(t), host, svc)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode != "nohup" || !st.Running || st.PID == 0 || st.Health == nil || !st.Health.OK {
		t.Fatalf("状态不对：%+v", st)
	}
	if ready, _ := sb.hostFile("opt/nohup/ready"); strings.TrimSpace(string(ready)) != "hello 'world' $notexpanded" {
		t.Fatalf("服务看到的环境值不对：%q", ready)
	}
	if err := processAlive(st.PID); err != nil {
		t.Fatalf("服务进程没有在跑：%v", err)
	}

	// Unchanged and running: left alone.
	before := st.PID
	if st2, err := d.Deploy(ctxFor(t), host, svc); err != nil || st2.PID != before || st2.Restarted {
		t.Fatalf("没有变化时不该重启：%+v %v", st2, err)
	}

	if _, err := d.Stop(ctxFor(t), host, svc); err != nil {
		t.Fatal(err)
	}
	if err := waitForGone(st.PID, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if st2, err := d.Status(ctxFor(t), host, svc); err != nil || st2.Running {
		t.Fatalf("停止后状态不对：%+v %v", st2, err)
	}

	// Changed while stopped: started with the new file.
	svc.Files[0].Local = writeFile(t, t.TempDir(), "svc.sh", []byte("#!/bin/sh\necho new > ready2\nwhile true; do sleep 1; done\n"))
	st3, err := d.Deploy(ctxFor(t), host, svc)
	if err != nil {
		t.Fatal(err)
	}
	if !st3.Running {
		t.Fatalf("变更后应当启动：%+v", st3)
	}
	_, _ = d.Stop(ctxFor(t), host, svc)
	_ = waitForGone(st3.PID, 10*time.Second)
	if err := d.Remove(ctxFor(t), host, svc, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(svc.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("清理后目录还在：%v", err)
	}
}

// 复现：服务起不来或起得不对时，部署不能报成功。健康检查的结果要带最后一次的输出。
func TestDeployReportsAServiceThatIsNotHealthy(t *testing.T) {
	sb := newSandbox(t)
	h := newTestHost(t)
	d, host := sb.deployer(t, h, nil)
	svc, _ := simpleService(sb, "opt/sick", "#!/bin/sh\nwhile true; do sleep 1; done\n")
	svc.Health = &Health{Exec: "echo 'not listening on 8080' >&2; exit 1", Wait: 3 * time.Second}

	st, err := d.Deploy(ctxFor(t), host, svc)
	if err == nil || !strings.Contains(err.Error(), "健康检查未通过") {
		t.Fatalf("应当报健康检查失败，得到 %v", err)
	}
	if !st.Running || st.Health == nil || st.Health.OK {
		t.Fatalf("状态应当说明进程在跑但检查没过：%+v", st)
	}
	if !strings.Contains(st.Health.Detail, "not listening on 8080") {
		t.Fatalf("检查详情应当带命令的输出：%+v", st.Health)
	}
	if st.Error == "" {
		t.Fatalf("状态里应当有错误：%+v", st)
	}
	_ = d.Remove(ctxFor(t), host, svc, true)
}

// 复现：主机换了密钥（重装、劫持）而客户端照常交出口令。第一次连接时记下指纹，
// 之后指纹变了必须拒绝；只有明确要求重新信任才接受新密钥。
func TestHostKeyIsTrustedOnceThenEnforced(t *testing.T) {
	sb := newSandbox(t)
	h := newTestHost(t)
	keys, err := OpenHostKeys(filepath.Join(t.TempDir(), "known-hosts.json"))
	if err != nil {
		t.Fatal(err)
	}
	d, host := sb.deployer(t, h, keys)
	svc, _ := simpleService(sb, "opt/k", "#!/bin/sh\nwhile true; do sleep 1; done\n")

	info, err := d.Probe(ctxFor(t), host)
	if err != nil {
		t.Fatal(err)
	}
	if info.Trusted != TrustNew || info.Systemd {
		t.Fatalf("首次探测应当是新主机、没有 systemd：%+v", info)
	}
	if info.OS != "linux" || info.Arch == "" {
		t.Fatalf("探测结果：%+v", info)
	}
	first := info.Fingerprint

	info, err = d.Probe(ctxFor(t), host)
	if err != nil || info.Trusted != TrustKnown || info.Fingerprint != first {
		t.Fatalf("第二次探测应当认出主机：%+v %v", info, err)
	}

	// A reloaded record enforces the same key.
	again, err := OpenHostKeys(keys.path)
	if err != nil {
		t.Fatal(err)
	}
	d2 := &Deployer{Keys: again, Logf: t.Logf}

	h.rotateKey(t)
	if _, err := d2.Probe(ctxFor(t), host); !errors.Is(err, ops.ErrHostKeyChanged) {
		t.Fatalf("换了密钥的主机应当被拒绝，得到 %v", err)
	}
	if _, err := d2.Deploy(ctxFor(t), host, svc); !errors.Is(err, ops.ErrHostKeyChanged) {
		t.Fatalf("换了密钥的主机不应当被部署，得到 %v", err)
	}
	if _, err := sb.hostFile("opt/k/svc.sh"); err == nil {
		t.Fatal("被拒绝的连接不应当传上文件")
	}

	// Retrust is the explicit way to accept the new key.
	host.Retrust = true
	st, err := d2.Deploy(ctxFor(t), host, svc)
	if err != nil {
		t.Fatal(err)
	}
	if st.Trusted != TrustNew || st.Fingerprint == first {
		t.Fatalf("重新信任后应当记下新指纹：%+v", st)
	}
	_ = d2.Remove(ctxFor(t), Host{Addr: host.Addr, User: host.User, Password: host.Password}, svc, true)
}

// A wrong password is refused and says so without retrying or hanging; the
// password never appears in the error.
func TestWrongCredentialIsRefusedWithoutLeaking(t *testing.T) {
	sb := newSandbox(t)
	h := newTestHost(t)
	d, host := sb.deployer(t, h, nil)
	host.Password = "wrong-" + testPassword
	_, err := d.Probe(ctxFor(t), host)
	if err == nil {
		t.Fatal("错误的口令不应当连上")
	}
	if strings.Contains(err.Error(), "wrong-") || strings.Contains(err.Error(), testPassword) {
		t.Fatalf("错误信息里不应当出现口令：%v", err)
	}
	host.Password = ""
	if _, err := d.Probe(ctxFor(t), host); err == nil {
		t.Fatal("没有凭据不应当连上")
	}
}

func waitForGone(pid int, d time.Duration) error {
	deadline := time.Now().Add(d)
	for {
		if err := processAlive(pid); err != nil {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("进程没有退出")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func containsSeq(items []string, want ...string) bool {
	i := 0
	for _, it := range items {
		if i < len(want) && it == want[i] {
			i++
		}
	}
	return i == len(want)
}

func count(items []string, s string) int {
	n := 0
	for _, it := range items {
		if it == s {
			n++
		}
	}
	return n
}

// 复现：状态查询、启停、日志、卸载都不需要程序的参数（命令行只给 --name/--dir），
// 只有部署才必须有 argv；缺参数部署在拨号前就拒绝。
func TestOperationsWithoutArgvAndADeployThatNeedsOne(t *testing.T) {
	svc := Service{Name: "demo", Dir: "/opt/demo"}
	if err := svc.Validate(); err != nil {
		t.Fatalf("a service operated without argv should validate: %v", err)
	}
	d := &Deployer{}
	_, err := d.Deploy(context.Background(), Host{Addr: "127.0.0.1:1", User: "u", Password: "p"}, svc)
	if err == nil || !strings.Contains(err.Error(), "argv") {
		t.Fatalf("deploy without argv = %v, want an argv refusal before dialing", err)
	}
}
