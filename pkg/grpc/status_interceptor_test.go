package grpc

import (
	"context"
	"net"
	"testing"

	"github.com/miru-project/miru-core/proto/generate/proto"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// panicExtensionServer is a service implementation whose handlers fail the way
// a broken extension does: one panics, one returns an untyped error.
type panicExtensionServer struct {
	proto.UnimplementedExtensionServiceServer
}

func (p *panicExtensionServer) Search(context.Context, *proto.SearchRequest) (*proto.SearchResponse, error) {
	panic("boom-in-handler")
}

func (p *panicExtensionServer) Latest(context.Context, *proto.LatestRequest) (*proto.LatestResponse, error) {
	return nil, errInfra("latest", errProbe("worker goroutine exploded"))
}

func (p *panicExtensionServer) CreateFilter(context.Context, *proto.CreateFilterRequest) (*proto.CreateFilterResponse, error) {
	return nil, errNotFound("create filter", errProbe("row not found"))
}

type errProbe string

func (e errProbe) Error() string { return string(e) }

// newTestServer builds the production server (same interceptors) and returns a
// client bound to it over an in-memory listener.
func newTestServer(t *testing.T, impl *panicExtensionServer) proto.ExtensionServiceClient {
	t.Helper()
	s := grpc.NewServer(grpc.ChainUnaryInterceptor(statusUnaryInterceptor))
	proto.RegisterExtensionServiceServer(s, impl)
	lis := bufconn.Listen(1 << 20)
	go func() { _ = s.Serve(lis) }()
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		s.Stop()
	})
	return proto.NewExtensionServiceClient(conn)
}

// TestStatusInterceptor_PanicBecomesInternalStatus verifies a panicking handler
// no longer reaches the client as codes.Unknown and no longer kills the
// process: the call fails with Internal carrying the panic value and a Go stack
// in the DebugInfo details.
func TestStatusInterceptor_PanicBecomesInternalStatus(t *testing.T) {
	c := newTestServer(t, &panicExtensionServer{})

	_, err := c.Search(context.Background(), &proto.SearchRequest{Pkg: "bad.ext", Page: 1})
	st := status.Convert(err)
	if st.Code() != codes.Internal {
		t.Fatalf("code = %v, want %v (message %q)", st.Code(), codes.Internal, st.Message())
	}
	if !contains(st.Message(), "handler panicked") || !contains(st.Message(), "boom-in-handler") {
		t.Fatalf("message %q does not name the panic", st.Message())
	}
	if !contains(st.Message(), "/miru.ExtensionService/Search") {
		t.Fatalf("message %q does not name the operation", st.Message())
	}

	details := st.Details()
	if len(details) == 0 {
		t.Fatal("panic status carries no details, client cannot show a stack")
	}
	dbg, ok := details[0].(*errdetails.DebugInfo)
	if !ok {
		t.Fatalf("details[0] = %T, want *errdetails.DebugInfo", details[0])
	}
	if len(dbg.StackEntries) == 0 {
		t.Fatal("DebugInfo has no stack entries")
	}
	if !contains(joinEntries(dbg.StackEntries), "panicExtensionServer).Search") {
		t.Fatalf("stack entries do not name the panic site: %v", dbg.StackEntries)
	}
}

// TestStatusInterceptor_TypedErrorsKeepTheirCode verifies the operation name is
// prefixed onto the message while the handler-chosen code survives, so the
// client can tell "not found" from "internal" without parsing text.
func TestStatusInterceptor_TypedErrorsKeepTheirCode(t *testing.T) {
	c := newTestServer(t, &panicExtensionServer{})

	_, err := c.Latest(context.Background(), &proto.LatestRequest{Pkg: "x", Page: 1})
	st := status.Convert(err)
	if st.Code() != codes.Internal {
		t.Fatalf("latest code = %v, want Internal", st.Code())
	}
	if !contains(st.Message(), "latest: worker goroutine exploded") {
		t.Fatalf("message %q missing operation prefix/cause", st.Message())
	}

	_, err = c.CreateFilter(context.Background(), &proto.CreateFilterRequest{Pkg: "x"})
	st = status.Convert(err)
	if st.Code() != codes.NotFound {
		t.Fatalf("detail code = %v, want NotFound", st.Code())
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func joinEntries(entries []string) string {
	out := ""
	for _, e := range entries {
		out += e + "\n"
	}
	return out
}
