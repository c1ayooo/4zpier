package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestTheToolSetHasTheTwoPierTools(t *testing.T) {
	tools, err := New().Tools()
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 2 {
		t.Fatalf("tools = %d", len(tools))
	}
	names := []string{tools[0].Name(), tools[1].Name()}
	if strings.Join(names, ",") != "pier_deploy,pier_tunnel" {
		t.Fatalf("names = %v", names)
	}
	for _, tool := range tools {
		def := tool.Definition()
		if def == nil || def.Name != tool.Name() || strings.TrimSpace(def.Description) == "" {
			t.Fatalf("definition of %s = %+v", tool.Name(), def)
		}
	}
}

// Bad arguments are refused by name before anything opens a socket.
func TestPierDeployRefusesIncompleteArguments(t *testing.T) {
	tool := &deployTool{owner: New()}
	for name, tc := range map[string]struct {
		args string
		want string
	}{
		"no host":      {`{"user":"root","password":"p"}`, "host and user are required"},
		"no user":      {`{"host":"203.0.113.5","password":"p"}`, "host and user are required"},
		"no auth":      {`{"host":"203.0.113.5","user":"root"}`, "password or key_file is required"},
		"bad key file": {`{"host":"203.0.113.5","user":"root","key_file":"/nonexistent/key"}`, "read key file"},
		"missing name": {`{"host":"203.0.113.5","user":"root","password":"p","argv":["./x"]}`, "服务名"},
		"no argv":      {`{"host":"203.0.113.5","user":"root","password":"p","name":"demo","dir":"/opt/demo"}`, "argv"},
		"bad mode":     {`{"host":"203.0.113.5","user":"root","password":"p","name":"demo","dir":"/opt/demo","argv":["./x"],"files":[{"remote":"x","local":"/tmp/x","mode":"999"}]}`, "octal"},
		"unknown act":  {`{"action":"jump","host":"203.0.113.5","user":"root","password":"p"}`, "unknown action"},
	} {
		if _, err := tool.Execute(context.Background(), tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

func TestPierTunnelRefusesBadRequestsAndUnknownIds(t *testing.T) {
	tool := &tunnelTool{owner: New()}
	for name, tc := range map[string]struct {
		args string
		want string
	}{
		"http relay":     {`{"relay":"http://127.0.0.1:8080","forwards":[{"publish_port":9000,"local":"127.0.0.1:80"}]}`, "socks5"},
		"no forwards":    {`{"relay":"127.0.0.1:18443"}`, "at least one forward"},
		"bad forward":    {`{"relay":"127.0.0.1:18443","forwards":[{"publish_port":0,"local":"127.0.0.1:80"}]}`, "publish_port"},
		"unknown status": {`{"action":"status","id":"tunnel-9"}`, "no tunnel"},
		"unknown stop":   {`{"action":"stop","id":"tunnel-9"}`, "no tunnel"},
		"stop no id":     {`{"action":"stop"}`, "id is required"},
		"unknown action": {`{"action":"jump"}`, "unknown action"},
	} {
		if _, err := tool.Execute(context.Background(), tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
	// Status with no id and nothing started is an empty list, not an error.
	res, err := tool.Execute(context.Background(), `{"action":"status"}`)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		OK      bool             `json:"ok"`
		Tunnels []map[string]any `json:"tunnels"`
	}
	if err := json.Unmarshal([]byte(res.Output[0].GetText().Text), &out); err != nil || !out.OK || len(out.Tunnels) != 0 {
		t.Fatalf("status = %+v %v", out, err)
	}
}

func TestParseModeAcceptsOctalOnly(t *testing.T) {
	for in, want := range map[string]uint32{"0755": 0o755, "644": 0o644, "0600": 0o600} {
		got, err := parseMode(in)
		if err != nil || uint32(got) != want {
			t.Errorf("parseMode(%q) = %o, %v", in, got, err)
		}
	}
	for _, bad := range []string{"999", "1777", "rwx", "0755x"} {
		if _, err := parseMode(bad); err == nil {
			t.Errorf("parseMode(%q) should fail", bad)
		}
	}
}
