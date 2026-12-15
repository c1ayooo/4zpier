package tunnel

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/c1ayooo/4zpier/pier/gostcmd"
)

// The tests publish a real local server through a real relay. The relay is
// gost in this process (one configuration at a time, started per test); the
// engine is gost in a child process — this test binary started again with
// PIER_TEST_ENGINE, which hands its arguments to the same code the command
// line uses. No external binary is needed.
func TestMain(m *testing.M) {
	if os.Getenv("PIER_TEST_ENGINE") == "1" {
		// The engine is started as "<binary> -L <service> -F <node>".
		if len(os.Args) != 5 || os.Args[1] != "-L" || os.Args[3] != "-F" {
			os.Exit(2)
		}
		if err := gostcmd.Run(context.Background(), os.Args[2:3], os.Args[4:5]); err != nil {
			fmt.Fprintln(os.Stderr, "engine:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// startRelay serves a socks5 relay with or without BIND until the test ends
// and returns its address.
func startRelay(t *testing.T, bind bool) (addr string, relay Relay) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr = l.Addr().String()
	_ = l.Close()
	spec := "socks5://user:relay-secret-pass@" + addr
	if bind {
		spec += "?bind=true"
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = gostcmd.Run(ctx, []string{spec}, nil)
	}()
	t.Cleanup(func() { cancel(); <-done })
	deadline := time.Now().Add(10 * time.Second)
	for !portReachable(ctx, &net.Dialer{}, addr) {
		if time.Now().After(deadline) {
			t.Fatal("中继没有起来")
		}
		time.Sleep(20 * time.Millisecond)
	}
	relay, err = ParseRelay(addr, "user:relay-secret-pass")
	if err != nil {
		t.Fatal(err)
	}
	return addr, relay
}

// engineBin is this test binary; with PIER_TEST_ENGINE it acts as the engine.
func engineBin(t *testing.T) string {
	t.Helper()
	old, there := os.LookupEnv("PIER_TEST_ENGINE")
	if err := os.Setenv("PIER_TEST_ENGINE", "1"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if there {
			os.Setenv("PIER_TEST_ENGINE", old)
		} else {
			os.Unsetenv("PIER_TEST_ENGINE")
		}
	})
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

// The child's arguments are "-L service" and "-F node" exactly as the engine
// gets them; TestMain reads them by position, so a test that runs a different
// number of forwards runs the child through tunnel.Publish, whose arguments
// are built by the same code, and only ever with one forward here.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

type syncLogs struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *syncLogs) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(&l.b, format+"\n", args...)
}

func (l *syncLogs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func shortenProbe(t *testing.T) {
	t.Helper()
	every, grace := probeEvery, probeGrace
	probeEvery, probeGrace = 20*time.Millisecond, 400*time.Millisecond
	t.Cleanup(func() { probeEvery, probeGrace = every, grace })
}

func waitFor(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("%s 没有在 %s 内发生", what, d)
}

// 复现：引擎命令行是外壳与中继之间的契约。每个转发一条 rtcp，绑定地址写进地址
// 里，全部共用一条中继链；链上带凭据。
func TestArgsRenderOneForwardPerPort(t *testing.T) {
	relay, err := ParseRelay("relay.example.com:18443", "u:p")
	if err != nil {
		t.Fatal(err)
	}
	spec := Spec{Relay: relay, Forwards: []Forward{
		{PublishPort: 18766, Local: "127.0.0.1:18766"},
		{PublishPort: 18095, Local: "127.0.0.1:8080", Bind: "127.0.0.1"},
	}}
	got, err := Args(spec)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"-L", "rtcp://:18766/127.0.0.1:18766", "-L", "rtcp://127.0.0.1:18095/127.0.0.1:8080", "-F", "socks5://u:p@relay.example.com:18443"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("参数不对：\n得到 %v\n想要 %v", got, want)
	}
	for name, bad := range map[string]Spec{
		"没有转发":     {Relay: relay},
		"端口越界":     {Relay: relay, Forwards: []Forward{{PublishPort: 70000, Local: "a:1"}}},
		"端口重复":     {Relay: relay, Forwards: []Forward{{PublishPort: 80, Local: "a:1"}, {PublishPort: 80, Local: "b:2"}}},
		"本机地址缺端口":  {Relay: relay, Forwards: []Forward{{PublishPort: 80, Local: "127.0.0.1"}}},
		"绑定地址不是IP": {Relay: relay, Forwards: []Forward{{PublishPort: 80, Local: "a:1", Bind: "localhost"}}},
		"没有中继":     {Forwards: []Forward{{PublishPort: 80, Local: "a:1"}}},
	} {
		if _, err := Args(bad); err == nil {
			t.Fatalf("%s 应被拒绝", name)
		}
	}
	for addr, wantErr := range map[string]string{
		"http://relay.example.com:18443": "socks5",
		"relay.example.com":              "无效",
		"":                               "缺少",
	} {
		if _, err := ParseRelay(addr, ""); err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Fatalf("中继 %q 应被拒绝（%s），得到 %v", addr, wantErr, err)
		}
	}
}

func TestPublishThroughARelayThatAnswersBind(t *testing.T) {
	shortenProbe(t)
	_, relay := startRelay(t, true)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "through-the-relay")
	}))
	t.Cleanup(backend.Close)
	pub := freePort(t)
	logs := &syncLogs{}
	tun, err := Publish(t.Context(), Spec{Relay: relay, Bin: engineBin(t), Forwards: []Forward{{PublishPort: pub, Local: backend.Listener.Addr().String()}}}, logs.logf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tun.Close)

	url := fmt.Sprintf("http://127.0.0.1:%d/", pub)
	waitFor(t, "经中继取到本机服务的内容", 20*time.Second, func() bool {
		st := tun.Status()[0]
		return st.Reachable != nil && *st.Reachable && get(t, url) == "through-the-relay"
	})
	if host := tun.Host(0); host != fmt.Sprintf("127.0.0.1:%d", pub) {
		t.Fatalf("接入地址 = %s", host)
	}
	if strings.Contains(logs.String(), "relay-secret-pass") {
		t.Fatalf("中继凭据进了日志：\n%s", logs.String())
	}
	for _, want := range []string{"进程已启动", "端口已发布 127.0.0.1:" + fmt.Sprint(pub)} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("日志里应当有 %q：\n%s", want, logs.String())
		}
	}
}

// 复现：中继按 gost v3 启动却没带 ?bind=true 时，引擎照常运行、一直重试，拒绝的
// 原因只写在中继自己的日志里。发布端口一直没人接，必须说出来并指到 ?bind=true。
func TestPublishReportsARelayThatRefusesBind(t *testing.T) {
	shortenProbe(t)
	_, relay := startRelay(t, false)
	pub := freePort(t)
	logs := &syncLogs{}
	tun, err := Publish(t.Context(), Spec{Relay: relay, Bin: engineBin(t), Forwards: []Forward{{PublishPort: pub, Local: "127.0.0.1:9"}}}, logs.logf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tun.Close)
	waitFor(t, "日志报端口尚未发布", 20*time.Second, func() bool { return strings.Contains(logs.String(), "尚未发布") })
	if !strings.Contains(logs.String(), "?bind=true") {
		t.Fatalf("日志应当指到 ?bind=true：\n%s", logs.String())
	}
	if st := tun.Status()[0]; st.Reachable == nil || *st.Reachable {
		t.Fatalf("状态应当说端口不可达：%+v", st)
	}
	if strings.Contains(logs.String(), "端口已发布") {
		t.Fatalf("中继拒绝时不该报已发布：\n%s", logs.String())
	}
}

// A port bound to an address only the relay itself can reach cannot be tried
// from here: Status says so instead of reporting it down, and the forward
// still carries traffic on the relay's host.
func TestPublishOnALoopbackBindIsNotProbed(t *testing.T) {
	shortenProbe(t)
	addr, _ := startRelay(t, true)
	_, port, _ := net.SplitHostPort(addr)
	// The relay is reached as localhost, the port is bound to 127.0.0.1.
	relay, err := ParseRelay("localhost:"+port, "user:relay-secret-pass")
	if err != nil {
		t.Fatal(err)
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "loopback-bind")
	}))
	t.Cleanup(backend.Close)
	pub := freePort(t)
	logs := &syncLogs{}
	tun, err := Publish(t.Context(), Spec{Relay: relay, Bin: engineBin(t), Forwards: []Forward{{PublishPort: pub, Local: backend.Listener.Addr().String(), Bind: "127.0.0.1"}}}, logs.logf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tun.Close)
	waitFor(t, "经中继回环地址取到内容", 20*time.Second, func() bool {
		return get(t, fmt.Sprintf("http://127.0.0.1:%d/", pub)) == "loopback-bind"
	})
	if st := tun.Status()[0]; st.Reachable != nil {
		t.Fatalf("绑定在中继回环上的端口不该给出可达性：%+v", st)
	}
	if !strings.Contains(logs.String(), "本机无法探测") {
		t.Fatalf("日志应当说明无法探测：%s", logs.String())
	}
}

// A missing engine is refused before anything is published.
func TestPublishRefusesAMissingEngine(t *testing.T) {
	relay, err := ParseRelay("127.0.0.1:1", "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = Publish(t.Context(), Spec{Relay: relay, Bin: filepath.Join(t.TempDir(), "no-such-engine"), Forwards: []Forward{{PublishPort: 18095, Local: "127.0.0.1:9"}}}, t.Logf)
	if err == nil || !strings.Contains(err.Error(), "引擎") {
		t.Fatalf("应当报找不到引擎，得到 %v", err)
	}
}

func get(t *testing.T, url string) string {
	t.Helper()
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
	return string(b)
}

// 复现：调用方不给日志函数时 Publish 不得在探测 goroutine 里空指针崩溃；日志
// 只是可选的观察，不是运行发布的前提。
func TestPublishAcceptsANilLogger(t *testing.T) {
	var buf strings.Builder
	w := logWriter{nil}
	if n, err := w.Write([]byte("engine line\n")); err != nil || n != len("engine line\n") {
		t.Fatalf("nil logWriter = %d %v", n, err)
	}
	spec := Spec{Relay: Relay{}, Forwards: []Forward{{PublishPort: 1, Local: "127.0.0.1:1"}}}
	if _, err := Publish(context.Background(), spec, nil); err == nil {
		t.Fatal("publish without a relay should fail before starting")
	}
	_ = buf
}
