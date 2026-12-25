package router

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
	"time"

	fasthttp_router "github.com/fasthttp/router"
	"github.com/miru-project/miru-core/config"
	"github.com/miru-project/miru-core/ent/enttest"
	"github.com/miru-project/miru-core/ext"
	"github.com/miru-project/miru-core/pkg/db"
	"github.com/miru-project/miru-core/pkg/grpc"
	"github.com/miru-project/miru-core/pkg/network"
	proto "github.com/miru-project/miru-core/proto/generate/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	_ "modernc.org/sqlite"
)

const jwt = "head.payload.sign"

// fakeTMDB accepts the key "good" and the JWT above; token "tok", session "sess"
func fakeTMDB(t *testing.T) *httptest.Server {
	t.Helper()
	client := enttest.Open(t, "sqlite3", "file:"+url.QueryEscape(t.Name())+"?mode=memory&cache=shared&_fk=1&_pragma=foreign_keys(1)")
	previous := ext.GetEntClientForTest()
	ext.SetEntClientForTest(client)
	config.Global.Port = "3999"
	network.Init()
	require.Empty(t, db.SetAppSettings(map[string]string{"Proxy": "", "tmdb_session_id": ""}))
	tmdbPending = nil

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, bearer := r.URL.Query().Get("api_key"), r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		switch {
		case !(key == "good" && bearer == "") && !(key == "" && bearer == "Bearer "+jwt):
			w.WriteHeader(401)
		case r.Method == "GET" && r.URL.Path == "/authentication/token/new":
			_, _ = w.Write([]byte(`{"request_token":"tok"}`))
		case r.Method == "POST" && r.URL.Path == "/authentication/session/new" && string(body) == `{"request_token":"tok"}`:
			_, _ = w.Write([]byte(`{"session_id":"sess"}`))
		default:
			w.WriteHeader(500)
		}
	}))
	base := tmdbAPIBase
	tmdbAPIBase = server.URL
	t.Cleanup(func() {
		server.Close()
		tmdbAPIBase = base
		ext.SetEntClientForTest(previous)
		client.Close()
	})
	return server
}

func call(method, uri, body string) (int, string) {
	app := fasthttp_router.New()
	initTMDBRouter(app)
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(method)
	ctx.Request.SetRequestURI(uri)
	ctx.Request.SetBodyString(body)
	app.Handler(ctx)
	return ctx.Response.StatusCode(), string(ctx.Response.Body())
}

// what the frontend reads
func grpcSession(t *testing.T) string {
	t.Helper()
	res, err := (&grpc.MiruCoreServer{}).GetAppSetting(context.Background(), &proto.GetAppSettingRequest{})
	require.NoError(t, err)
	for _, s := range res.Settings {
		if s.Key == "tmdb_session_id" {
			return s.Value
		}
	}
	t.Fatal("tmdb_session_id not returned")
	return ""
}

func TestTMDBLoginAndLogout(t *testing.T) {
	fakeTMDB(t)
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)

	for _, credential := range []string{"good", jwt} {
		status, body := call("POST", "/tmdb/login", `{"credential":"`+credential+`"}`)
		require.Equal(t, 200, status, body)
		var res map[string]string
		require.NoError(t, json.Unmarshal([]byte(body), &res))
		assert.Equal(t, "https://www.themoviedb.org/authenticate/tok?redirect_to=http%3A%2F%2F127.0.0.1%3A3999%2Ftmdb%2Fcallback", res["url"])

		status, body = call("GET", "/tmdb/callback?request_token=tok&approved=true", "")
		assert.Equal(t, 200, status)
		assert.Contains(t, body, "close this page")
		assert.Equal(t, "sess", grpcSession(t))

		status, _ = call("GET", "/tmdb/logout", "")
		assert.Equal(t, 200, status)
		assert.Empty(t, grpcSession(t))
	}

	assert.Contains(t, logs.String(), "/authentication/token/new")
	for _, secret := range []string{"good", jwt, "=tok", "sess\""} {
		assert.NotContains(t, logs.String(), secret)
	}
}

func TestTMDBLoginFailures(t *testing.T) {
	server := fakeTMDB(t)
	for body, want := range map[string]int{``: 401, `{"credential":""}`: 401, `{"credential":"bad"}`: 401} {
		status, res := call("POST", "/tmdb/login", body)
		assert.Equal(t, want, status, body)
		assert.Contains(t, res, `"success":false`)
	}
	server.Close()
	status, _ := call("POST", "/tmdb/login", `{"credential":"good"}`)
	assert.Equal(t, 502, status)
}

func TestTMDBCallbackRefusals(t *testing.T) {
	hour := time.Now().Add(time.Hour)
	cases := []struct {
		name    string
		pending *tmdbLogin
		query   string
		status  int
	}{
		{"nothing pending", nil, "approved=true", 400},
		{"mismatch", &tmdbLogin{"tok", "good", hour}, "request_token=other&approved=true", 400},
		{"expired", &tmdbLogin{"tok", "good", time.Now().Add(-time.Second)}, "request_token=tok&approved=true", 400},
		{"denied", &tmdbLogin{"tok", "good", hour}, "request_token=tok&denied=true", 200},
		{"exchange fails", &tmdbLogin{"tok", "bad", hour}, "request_token=tok&approved=true", 502},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fakeTMDB(t)
			tmdbPending = c.pending
			status, body := call("GET", "/tmdb/callback?"+c.query, "")
			assert.Equal(t, c.status, status)
			assert.NotEmpty(t, body)
			assert.Empty(t, grpcSession(t))
		})
	}
}
