package main

import (
	"io/fs"
	"testing"
	"time"

	"github.com/c1ayooo/4zpier/pier/deploy"
)

func TestServiceFlagsBuildParsesFilesAndEnvironment(t *testing.T) {
	sf := serviceFlags{name: "demo", dir: "/opt/demo", restart: "on-failure", manage: "systemd",
		files:     repeatFlag{"demo=./build/demo:0755", "conf/app.yaml=/tmp/app.yaml", "odd=a=b:0644"},
		env:       repeatFlag{"A=1", "B=x=y", "EMPTY="},
		healthTCP: "127.0.0.1:8080", wait: 5 * time.Second}
	svc, err := sf.build([]string{"./demo", "--listen", ":8080"})
	if err != nil {
		t.Fatal(err)
	}
	want := []deploy.File{
		{Remote: "demo", Local: "./build/demo", Mode: fs.FileMode(0o755)},
		{Remote: "conf/app.yaml", Local: "/tmp/app.yaml"},
		{Remote: "odd", Local: "a=b", Mode: fs.FileMode(0o644)},
	}
	if len(svc.Files) != len(want) {
		t.Fatalf("文件：%+v", svc.Files)
	}
	for i := range want {
		if svc.Files[i] != want[i] {
			t.Fatalf("文件 %d = %+v，想要 %+v", i, svc.Files[i], want[i])
		}
	}
	if svc.Env["A"] != "1" || svc.Env["B"] != "x=y" || svc.Env["EMPTY"] != "" {
		t.Fatalf("环境：%+v", svc.Env)
	}
	if len(svc.Argv) != 3 || svc.Argv[2] != ":8080" || svc.Restart != deploy.RestartOnFailure || svc.Manage != deploy.ManageSystemd {
		t.Fatalf("参数或策略不对：%+v", svc)
	}
	if svc.Health == nil || svc.Health.TCP != "127.0.0.1:8080" || svc.Health.Wait != 5*time.Second {
		t.Fatalf("健康检查：%+v", svc.Health)
	}
	if err := svc.Validate(); err != nil {
		t.Fatalf("合法的服务被拒绝：%v", err)
	}
	// No health flag: the service has no check rather than an empty one.
	bare, err := (serviceFlags{name: "demo", dir: "/opt/demo", files: repeatFlag{"demo=./build/demo:0755"}}).build([]string{"./demo"})
	if err != nil || bare.Health != nil {
		t.Fatalf("没有健康检查参数时不该有检查：%+v %v", bare.Health, err)
	}
}

func TestServiceFlagsRejectMalformedInput(t *testing.T) {
	for name, sf := range map[string]serviceFlags{
		"文件缺等号":   {files: repeatFlag{"./demo"}},
		"文件缺本地路径": {files: repeatFlag{"demo="}},
		"环境缺等号":   {env: repeatFlag{"NOKV"}},
	} {
		if _, err := sf.build([]string{"./x"}); err == nil {
			t.Fatalf("%s 应被拒绝", name)
		}
	}
}

func TestParseForwards(t *testing.T) {
	spec, err := parseForwards("relay.example.com:18443", "u:p", "18095=127.0.0.1:8080@127.0.0.1, 18766=127.0.0.1:18766")
	if err != nil {
		t.Fatal(err)
	}
	if spec.Relay.Host() != "relay.example.com" || len(spec.Forwards) != 2 {
		t.Fatalf("规格不对：%+v", spec)
	}
	if spec.Forwards[0].PublishPort != 18095 || spec.Forwards[0].Local != "127.0.0.1:8080" || spec.Forwards[0].Bind != "127.0.0.1" {
		t.Fatalf("第一个转发不对：%+v", spec.Forwards[0])
	}
	if spec.Forwards[1].Bind != "" {
		t.Fatalf("第二个转发不该有绑定地址：%+v", spec.Forwards[1])
	}
	if services, nodes, err := spec.Commands(); err != nil || len(services) != 2 || len(nodes) != 1 {
		t.Fatalf("命令值不对：%v %v %v", services, nodes, err)
	}
	for name, in := range map[string][3]string{
		"没有中继":       {"", "", "80=127.0.0.1:80"},
		"没有转发":       {"r:1", "", ""},
		"转发缺等号":      {"r:1", "", "80"},
		"端口不是数字":     {"r:1", "", "abc=127.0.0.1:80"},
		"中继不是socks5": {"http://r:1", "", "80=127.0.0.1:80"},
	} {
		if _, err := parseForwards(in[0], in[1], in[2]); err == nil {
			t.Fatalf("%s 应被拒绝，得到 %v", name, err)
		}
	}
}
