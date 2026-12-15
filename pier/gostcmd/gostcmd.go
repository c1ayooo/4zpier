// Package gostcmd runs gost inside this process: a relay, or a publication.
//
// gost keeps its registries in package-level state and loading a
// configuration replaces everything that was loaded before, so one process
// runs one configuration, once. The command line is that process; the
// library side of 4zpier drives the engine as a child process instead.
package gostcmd

import (
	"context"
	"fmt"

	// Every gost component, the same set the 4zrouter command registers, so a
	// relay or a publication accepts every form that command does.
	_ "github.com/c1ayooo/4zrouter/x/connector/direct"
	_ "github.com/c1ayooo/4zrouter/x/connector/forward"
	_ "github.com/c1ayooo/4zrouter/x/connector/http"
	_ "github.com/c1ayooo/4zrouter/x/connector/http2"
	_ "github.com/c1ayooo/4zrouter/x/connector/masque"
	_ "github.com/c1ayooo/4zrouter/x/connector/relay"
	_ "github.com/c1ayooo/4zrouter/x/connector/router"
	_ "github.com/c1ayooo/4zrouter/x/connector/serial"
	_ "github.com/c1ayooo/4zrouter/x/connector/sni"
	_ "github.com/c1ayooo/4zrouter/x/connector/socks/v4"
	_ "github.com/c1ayooo/4zrouter/x/connector/socks/v5"
	_ "github.com/c1ayooo/4zrouter/x/connector/ss"
	_ "github.com/c1ayooo/4zrouter/x/connector/ss/udp"
	_ "github.com/c1ayooo/4zrouter/x/connector/sshd"
	_ "github.com/c1ayooo/4zrouter/x/connector/tcp"
	_ "github.com/c1ayooo/4zrouter/x/connector/tunnel"
	_ "github.com/c1ayooo/4zrouter/x/connector/unix"
	_ "github.com/c1ayooo/4zrouter/x/dialer/direct"
	_ "github.com/c1ayooo/4zrouter/x/dialer/dtls"
	_ "github.com/c1ayooo/4zrouter/x/dialer/ftcp"
	_ "github.com/c1ayooo/4zrouter/x/dialer/grpc"
	_ "github.com/c1ayooo/4zrouter/x/dialer/http2"
	_ "github.com/c1ayooo/4zrouter/x/dialer/http2/h2"
	_ "github.com/c1ayooo/4zrouter/x/dialer/http3"
	_ "github.com/c1ayooo/4zrouter/x/dialer/http3/masque"
	_ "github.com/c1ayooo/4zrouter/x/dialer/http3/wt"
	_ "github.com/c1ayooo/4zrouter/x/dialer/icmp"
	_ "github.com/c1ayooo/4zrouter/x/dialer/kcp"
	_ "github.com/c1ayooo/4zrouter/x/dialer/mtcp"
	_ "github.com/c1ayooo/4zrouter/x/dialer/mtls"
	_ "github.com/c1ayooo/4zrouter/x/dialer/mws"
	_ "github.com/c1ayooo/4zrouter/x/dialer/obfs/http"
	_ "github.com/c1ayooo/4zrouter/x/dialer/obfs/tls"
	_ "github.com/c1ayooo/4zrouter/x/dialer/pht"
	_ "github.com/c1ayooo/4zrouter/x/dialer/quic"
	_ "github.com/c1ayooo/4zrouter/x/dialer/serial"
	_ "github.com/c1ayooo/4zrouter/x/dialer/ssh"
	_ "github.com/c1ayooo/4zrouter/x/dialer/sshd"
	_ "github.com/c1ayooo/4zrouter/x/dialer/tcp"
	_ "github.com/c1ayooo/4zrouter/x/dialer/tls"
	_ "github.com/c1ayooo/4zrouter/x/dialer/udp"
	_ "github.com/c1ayooo/4zrouter/x/dialer/unix"
	_ "github.com/c1ayooo/4zrouter/x/dialer/utls"
	_ "github.com/c1ayooo/4zrouter/x/dialer/ws"
	_ "github.com/c1ayooo/4zrouter/x/handler/api"
	_ "github.com/c1ayooo/4zrouter/x/handler/auto"
	_ "github.com/c1ayooo/4zrouter/x/handler/dns"
	_ "github.com/c1ayooo/4zrouter/x/handler/file"
	_ "github.com/c1ayooo/4zrouter/x/handler/forward/local"
	_ "github.com/c1ayooo/4zrouter/x/handler/forward/remote"
	_ "github.com/c1ayooo/4zrouter/x/handler/http"
	_ "github.com/c1ayooo/4zrouter/x/handler/http2"
	_ "github.com/c1ayooo/4zrouter/x/handler/http3"
	_ "github.com/c1ayooo/4zrouter/x/handler/masque"
	_ "github.com/c1ayooo/4zrouter/x/handler/metrics"
	_ "github.com/c1ayooo/4zrouter/x/handler/redirect/tcp"
	_ "github.com/c1ayooo/4zrouter/x/handler/redirect/udp"
	_ "github.com/c1ayooo/4zrouter/x/handler/relay"
	_ "github.com/c1ayooo/4zrouter/x/handler/router"
	_ "github.com/c1ayooo/4zrouter/x/handler/serial"
	_ "github.com/c1ayooo/4zrouter/x/handler/sni"
	_ "github.com/c1ayooo/4zrouter/x/handler/socks/v4"
	_ "github.com/c1ayooo/4zrouter/x/handler/socks/v5"
	_ "github.com/c1ayooo/4zrouter/x/handler/ss"
	_ "github.com/c1ayooo/4zrouter/x/handler/ss/udp"
	_ "github.com/c1ayooo/4zrouter/x/handler/sshd"
	_ "github.com/c1ayooo/4zrouter/x/handler/tap"
	_ "github.com/c1ayooo/4zrouter/x/handler/tun"
	_ "github.com/c1ayooo/4zrouter/x/handler/tungo"
	_ "github.com/c1ayooo/4zrouter/x/handler/tunnel"
	_ "github.com/c1ayooo/4zrouter/x/handler/unix"
	_ "github.com/c1ayooo/4zrouter/x/listener/dns"
	_ "github.com/c1ayooo/4zrouter/x/listener/dtls"
	_ "github.com/c1ayooo/4zrouter/x/listener/ftcp"
	_ "github.com/c1ayooo/4zrouter/x/listener/grpc"
	_ "github.com/c1ayooo/4zrouter/x/listener/http2"
	_ "github.com/c1ayooo/4zrouter/x/listener/http2/h2"
	_ "github.com/c1ayooo/4zrouter/x/listener/http3"
	_ "github.com/c1ayooo/4zrouter/x/listener/http3/h3"
	_ "github.com/c1ayooo/4zrouter/x/listener/http3/wt"
	_ "github.com/c1ayooo/4zrouter/x/listener/icmp"
	_ "github.com/c1ayooo/4zrouter/x/listener/kcp"
	_ "github.com/c1ayooo/4zrouter/x/listener/mtcp"
	_ "github.com/c1ayooo/4zrouter/x/listener/mtls"
	_ "github.com/c1ayooo/4zrouter/x/listener/mws"
	_ "github.com/c1ayooo/4zrouter/x/listener/obfs/http"
	_ "github.com/c1ayooo/4zrouter/x/listener/obfs/tls"
	_ "github.com/c1ayooo/4zrouter/x/listener/pht"
	_ "github.com/c1ayooo/4zrouter/x/listener/quic"
	_ "github.com/c1ayooo/4zrouter/x/listener/redirect/tcp"
	_ "github.com/c1ayooo/4zrouter/x/listener/redirect/udp"
	_ "github.com/c1ayooo/4zrouter/x/listener/rtcp"
	_ "github.com/c1ayooo/4zrouter/x/listener/rudp"
	_ "github.com/c1ayooo/4zrouter/x/listener/runix"
	_ "github.com/c1ayooo/4zrouter/x/listener/serial"
	_ "github.com/c1ayooo/4zrouter/x/listener/ssh"
	_ "github.com/c1ayooo/4zrouter/x/listener/sshd"
	_ "github.com/c1ayooo/4zrouter/x/listener/stdio"
	_ "github.com/c1ayooo/4zrouter/x/listener/tap"
	_ "github.com/c1ayooo/4zrouter/x/listener/tcp"
	_ "github.com/c1ayooo/4zrouter/x/listener/tls"
	_ "github.com/c1ayooo/4zrouter/x/listener/tun"
	_ "github.com/c1ayooo/4zrouter/x/listener/tungo"
	_ "github.com/c1ayooo/4zrouter/x/listener/udp"
	_ "github.com/c1ayooo/4zrouter/x/listener/unix"
	_ "github.com/c1ayooo/4zrouter/x/listener/ws"

	"github.com/c1ayooo/4zrouter/core/service"
	"github.com/c1ayooo/4zrouter/x/config"
	"github.com/c1ayooo/4zrouter/x/config/cmd"
	"github.com/c1ayooo/4zrouter/x/config/loader"
	"github.com/c1ayooo/4zrouter/x/registry"
)

// Run serves the services (gost's -L values) through the chain nodes (-F
// values) until ctx ends, then closes them. A service that cannot serve —
// an address in use, a type that was not registered — ends Run with its
// error; one that keeps retrying, as a remote forward does while its relay
// is down, keeps Run alive.
func Run(ctx context.Context, services, nodes []string) error {
	cfg, err := cmd.BuildConfigFromCmd(services, nodes)
	if err != nil {
		return err
	}
	config.Set(cfg)
	if err := loader.Load(cfg); err != nil {
		return err
	}
	svcs := registry.ServiceRegistry().GetAll()
	errs := make(chan error, len(svcs))
	for name, svc := range svcs {
		name, svc := name, svc
		go func() {
			if err := svc.Serve(); err != nil {
				errs <- fmt.Errorf("service %s: %w", name, err)
			}
		}()
	}
	select {
	case err := <-errs:
		closeAll(svcs)
		return err
	case <-ctx.Done():
		closeAll(svcs)
		return nil
	}
}

func closeAll(svcs map[string]service.Service) {
	for _, svc := range svcs {
		_ = svc.Close()
	}
}
