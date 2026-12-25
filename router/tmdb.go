package router

import (
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"

	fasthttp_router "github.com/fasthttp/router"
	"github.com/miru-project/miru-core/config"
	"github.com/miru-project/miru-core/pkg/logger"
	"github.com/miru-project/miru-core/pkg/network"
	"github.com/miru-project/miru-core/pkg/result"
	"github.com/miru-project/miru-core/router/handler"
	"github.com/valyala/fasthttp"
)

// var for tests
var tmdbAPIBase = "https://api.themoviedb.org/3"

var errTMDBRejected = errors.New("TMDB rejected the credential")

// tmdbLogin: request token waiting for approval; memory only, latest wins
type tmdbLogin struct {
	token      string
	credential string
	expiry     time.Time
}

var (
	tmdbMutex   sync.Mutex
	tmdbPending *tmdbLogin
)

// initTMDBRouter handles all TMDB related routes
func initTMDBRouter(app *fasthttp_router.Router) {
	TMDBLogin(app)
	TMDBCallback(app)
	TMDBLogout(app)
}

// @Summary		Start TMDB login
// @Description	Creates a request token and returns the page where the user approves it
// @Tags			tmdb
// @Accept			json
// @Produce		json
// @Param			credential	body		string	true	"v3 api key or v4 read access token"
// @Success		200			{object}	map[string]string
// @Failure		401			{object}	result.Result[string]
// @Failure		502			{object}	result.Result[string]
// @Router			/tmdb/login [post]
func TMDBLogin(app *fasthttp_router.Router) {
	app.POST("/tmdb/login", func(c *fasthttp.RequestCtx) {
		var body struct {
			Credential string `json:"credential"`
		}
		_ = json.Unmarshal(c.PostBody(), &body)
		if body.Credential == "" {
			c.SetStatusCode(401)
			sendJSON(c, result.NewErrorResultAny("Missing TMDB credential", 401))
			return
		}

		token, err := tmdbCall("GET", "/authentication/token/new", body.Credential, nil, "request_token")
		if err != nil {
			code := 502
			if errors.Is(err, errTMDBRejected) {
				code = 401
			}
			c.SetStatusCode(code)
			sendJSON(c, result.NewErrorResultAny("Failed to start TMDB login: "+err.Error(), code))
			return
		}

		tmdbMutex.Lock()
		tmdbPending = &tmdbLogin{token, body.Credential, time.Now().Add(time.Hour)}
		tmdbMutex.Unlock()

		callback := "http://127.0.0.1:" + config.Global.Port + "/tmdb/callback"
		sendJSON(c, map[string]string{
			"url": "https://www.themoviedb.org/authenticate/" + url.PathEscape(token) +
				"?redirect_to=" + url.QueryEscape(callback),
		})
	})
}

// @Summary		TMDB login callback
// @Description	Exchanges the approved request token for a session and stores it
// @Tags			tmdb
// @Produce		plain
// @Success		200	{string}	string
// @Failure		400	{string}	string
// @Failure		500	{string}	string
// @Failure		502	{string}	string
// @Router			/tmdb/callback [get]
func TMDBCallback(app *fasthttp_router.Router) {
	app.GET("/tmdb/callback", func(c *fasthttp.RequestCtx) {
		tmdbMutex.Lock()
		defer tmdbMutex.Unlock()

		login := tmdbPending
		token := string(c.QueryArgs().Peek("request_token"))
		if login == nil || token != login.token || time.Now().After(login.expiry) {
			c.SetStatusCode(400)
			c.SetBodyString("This sign-in has expired. Start again from the app.")
			return
		}
		// one try per login
		tmdbPending = nil
		if string(c.QueryArgs().Peek("approved")) != "true" {
			c.SetBodyString("Sign-in was not approved, you can close this page now.")
			return
		}

		session, err := tmdbCall("POST", "/authentication/session/new", login.credential,
			map[string]string{"request_token": token}, "session_id")
		if err != nil {
			logger.Println("TMDB session failed: ", err)
			c.SetStatusCode(502)
			c.SetBodyString("Could not finish signing in to TMDB. Start again from the app.")
			return
		}
		if e := handler.SetAppSetting("tmdb_session_id", session); e != nil {
			sendError(c, e)
			return
		}
		c.SetBodyString("Authorized successfully, you can close this page now.")
	})
}

// @Summary		TMDB logout
// @Description	Clears the TMDB session
// @Tags			tmdb
// @Produce		plain
// @Success		200	{string}	string	"Logged out"
// @Router			/tmdb/logout [get]
func TMDBLogout(app *fasthttp_router.Router) {
	app.GET("/tmdb/logout", func(c *fasthttp.RequestCtx) {
		if e := handler.SetAppSetting("tmdb_session_id", ""); e != nil {
			sendError(c, e)
			return
		}
		c.SetBodyString("Logout success")
	})
}

// tmdbCall returns one string field of a v3 answer.
// credential: v4 JWT = Bearer, v3 key = api_key
func tmdbCall(method, path, credential string, body any, field string) (string, error) {
	req, res := fasthttp.AcquireRequest(), fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(res)
	req.Header.SetMethod(method)
	req.SetRequestURI(tmdbAPIBase + path)
	if strings.Count(credential, ".") == 2 {
		req.Header.Set("Authorization", "Bearer "+credential)
	} else {
		req.URI().QueryArgs().Set("api_key", credential)
	}
	if body != nil {
		data, _ := json.Marshal(body)
		req.Header.SetContentType("application/json")
		req.SetBody(data)
	}

	// logs its url: no key in it
	client, err := network.PrepareProxy(nil, tmdbAPIBase+path)
	if err != nil {
		return "", err
	}
	if err := client.DoTimeout(req, res, 20*time.Second); err != nil {
		return "", err
	}
	if res.StatusCode() == 401 {
		return "", errTMDBRejected
	}
	var fields map[string]any
	_ = json.Unmarshal(res.Body(), &fields)
	value, _ := fields[field].(string)
	if value == "" {
		return "", errors.New("unexpected answer from TMDB")
	}
	return value, nil
}
