package deploy

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

// healthCommand is the shell that runs the service's health check on the
// host. Each check exits 0 when the service answers.
func (s Service) healthCommand() string {
	h := s.Health
	switch {
	case strings.TrimSpace(h.TCP) != "":
		// bash's /dev/tcp needs no installed tool; the shell that runs the
		// check may not be bash, so it is named.
		host, port, _ := net.SplitHostPort(strings.TrimSpace(h.TCP))
		return "timeout 3 bash -c " + quote("</dev/tcp/"+host+"/"+port)
	case strings.TrimSpace(h.HTTP) != "":
		u := strings.TrimSpace(h.HTTP)
		return "if command -v curl >/dev/null 2>&1; then curl -fsS -m 5 -o /dev/null -- " + quote(u) + "\n" +
			"elif command -v wget >/dev/null 2>&1; then wget -q -T 5 -O /dev/null " + quote(u) + "\n" +
			"else echo '4zpier: 主机上没有 curl 或 wget，无法做 HTTP 健康检查' >&2; exit 127; fi"
	default:
		return h.Exec
	}
}

// checkOnce runs the health check once. Nil when the service has none.
func (d *Deployer) checkOnce(ctx context.Context, c *clientConn, svc Service) *HealthResult {
	if svc.Health == nil {
		return nil
	}
	res, err := c.exec(ctx, svc.healthCommand(), nil)
	if err != nil {
		return &HealthResult{OK: false, Detail: err.Error()}
	}
	if res.code == 0 {
		return &HealthResult{OK: true}
	}
	return &HealthResult{OK: false, Detail: fmt.Sprintf("退出码 %d", res.code)}
}

// waitHealthy tries the health check until it passes or the service's wait
// runs out, and returns the last verdict with the output of the last try.
// Nil when the service has none.
func (d *Deployer) waitHealthy(ctx context.Context, c *clientConn, svc Service) *HealthResult {
	if svc.Health == nil {
		return nil
	}
	deadline := time.Now().Add(svc.wait())
	var last *HealthResult
	for {
		res, err := c.exec(ctx, svc.healthCommand(), nil)
		last = &HealthResult{OK: err == nil && res.code == 0}
		switch {
		case last.OK:
			return last
		case err != nil:
			last.Detail = err.Error()
		default:
			last.Detail = "退出码 " + strconv.Itoa(res.code)
			if tail := tailOf(res.out, 300); tail != "" {
				last.Detail += "：" + tail
			}
		}
		if !time.Now().Before(deadline) {
			return last
		}
		select {
		case <-ctx.Done():
			last.Detail = ctx.Err().Error()
			return last
		case <-time.After(time.Second):
		}
	}
}
