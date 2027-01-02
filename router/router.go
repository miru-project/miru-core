package router

import (
	"fmt"
	"sync"

	fasthttp_router "github.com/fasthttp/router"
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

// startListening serves HTTP on every endpoint of the configured transport and
// blocks while any of them is up.
func startListening(app *fasthttp_router.Router) {
	handler := panicGuard(app)
	var wg sync.WaitGroup
	for _, ln := range grpc.ListenHTTP() {
		wg.Go(func() {
			defer errorhandle.RecoverLog("http.serve")
			if err := fasthttp.Serve(ln, handler); err != nil {
				logger.Printf("HTTP stopped on %s: %v", ln.Addr(), err)
			}
		})
	}
	wg.Wait()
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
	app.GET("/stream/speed", network.StreamSpeed)
}
// WebDavLoginJson defines the structure for WebDAV login requests
type WebDavLoginJson struct {
	Host   string `json:"host"`
	Passwd string `json:"passwd"`
	User   string `json:"user"`
}
