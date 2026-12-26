package grpc

import (
	"net"

	"github.com/miru-project/miru-core/config"
	"github.com/miru-project/miru-core/pkg/logger"
)

// withFallbacks lists t and the transports below it, in the order the client
// tries them: abstract socket, file socket, TCP.
func (t Transport) withFallbacks() []Transport {
	file := Transport{kind: TransportUnix, base: udsBasePath()}
	tcp := Transport{kind: TransportTCP, base: "127.0.0.1"}
	switch t.kind {
	case TransportAbstract:
		return []Transport{t, file, tcp}
	case TransportUnix:
		return []Transport{t, tcp}
	default:
		return []Transport{t}
	}
}

// ListenGRPC opens every gRPC endpoint of the configured transport.
func ListenGRPC() []net.Listener {
	return listenAll("gRPC", Transport.GRPCEndpoint)
}

// ListenHTTP opens every HTTP endpoint of the configured transport.
func ListenHTTP() []net.Listener {
	return listenAll("HTTP", func(t Transport) (string, error) {
		return t.HTTPEndpoint(), nil
	})
}

// listenAll skips an endpoint that cannot be opened, so one that is taken
// never costs the others. The result is empty when none opened.
func listenAll(name string, endpoint func(Transport) (string, error)) []net.Listener {
	var listeners []net.Listener
	for _, t := range ResolveTransport().withFallbacks() {
		address, err := endpoint(t)
		if err == nil {
			var lis net.Listener
			if lis, err = t.Listen(address); err == nil {
				logger.Printf("%s listening at %s (%s)", name, address, Name(t.kind))
				listeners = append(listeners, lis)
				continue
			}
		}
		logger.Printf("%s %s endpoint unavailable: %v", name, Name(t.kind), err)
	}
	if len(listeners) == 0 {
		logger.Printf("%s has no endpoint (transport %q)", name, config.Global.Transport)
	}
	return listeners
}
