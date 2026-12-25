package router

import (
	"fmt"
	"net"

	fasthttp_router "github.com/fasthttp/router"
	"github.com/miru-project/miru-core/config"
	errorhandle "github.com/miru-project/miru-core/pkg/errorHandle"
	"github.com/miru-project/miru-core/pkg/grpc"
	"github.com/miru-project/miru-core/pkg/logger"
	"github.com/miru-project/miru-core/pkg/network"
	"github.com/valyala/fasthttp"
)

// InitRouter initializes all API routes for the application
//
//	@Summary		Initialize API routes
//	@Description	Sets up all available API endpoints for the Miru application
func InitRouter(app *fasthttp_router.Router) {
	// Initialize Swagger docs

	initWebDavRouter(app)
	initAnilistRouter(app)
	initTMDBRouter(app)
	initTorrentRouter(app)
	initProxy(app)
	// Guard the gRPC server: a panic here must not take down the process.
	go func() {
		defer errorhandle.RecoverLog("grpc.StartServer")
		grpc.StartServer()
	}()
	startListening(app)

}

// startListening serves HTTP on the transport the gRPC side resolved, plus a
// localhost TCP fallback whenever the primary is a UDS. The frontend's HTTP
// consumers (the /proxy stream wrapper, /torrent/data) pick the same endpoint
// shape the gRPC channel uses, and the fallback keeps them alive when a UDS
// endpoint cannot be opened. Serve blocks on the primary listener.
func startListening(app *fasthttp_router.Router) {
	t := grpc.ResolveTransport()
	endpoint := t.HTTPEndpoint()

	handler := panicGuard(app)

	ln, err := t.Listen(endpoint)
	if err != nil {
		errorhandle.PanicF("Can't listen on %q: %s", endpoint, err)
	}
	if t.Kind() != grpc.TransportTCP {
		tcpLn, tcpErr := net.Listen("tcp", "127.0.0.1:"+config.Global.Port)
		if tcpErr != nil {
			logger.Println("HTTP TCP fallback unavailable: ", tcpErr)
		} else {
			go func() {
				defer errorhandle.RecoverLog("http.fallback-serve")
				logger.Println("HTTP TCP fallback started on ", tcpLn.Addr())
				_ = fasthttp.Serve(tcpLn, handler)
			}()
		}
	}

	logger.Println("HTTP Server started on ", endpoint)
	if e := fasthttp.Serve(ln, handler); e != nil {
		errorhandle.PanicF("Can't serve on host %q: %s", endpoint, e)
	}
}

// panicGuard wraps the router with the per-request recovery: a bad request
// must not crash the server — captured panics are written to the miru_core
// crash log and answered with HTTP 500 instead of terminating the process.
func panicGuard(app *fasthttp_router.Router) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		defer func() {
			if r := recover(); r != nil {
				errorhandle.LogCrash(
					r,
					fmt.Sprintf(
						"%s %s",
						string(ctx.Method()),
						string(ctx.RequestURI()),
					),
				)
				ctx.SetStatusCode(fasthttp.StatusInternalServerError)
				ctx.SetBodyString("internal server error")
			}
		}()
		app.Handler(ctx)
	}
}

func initProxy(app *fasthttp_router.Router) {
	app.ANY("/proxy/{path:*}", network.Proxy)
}
// WebDavLoginJson defines the structure for WebDAV login requests
type WebDavLoginJson struct {
	Host   string `json:"host"`
	Passwd string `json:"passwd"`
	User   string `json:"user"`
}
