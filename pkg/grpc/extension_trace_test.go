package grpc

import (
	"errors"
	"reflect"
	"testing"

	"github.com/miru-project/miru-core/pkg/extension"
	"github.com/miru-project/miru-core/pkg/result"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/status"
)

// The client shows StackEntries as the stack trace. For a failing extension
// they are the extension's calls, never the core's.
func TestExtensionFailureSendsExtensionStack(t *testing.T) {
	for _, tc := range []struct {
		frames []extension.Frame
		want   []string
	}{
		{[]extension.Frame{{Func: "ext.Search", Pos: "ext.go:38"}}, []string{
			"error: HTTP 404 Not Found", "", "goroutine 1 [returned error]:", "ext.Search(...)\n\text.go:38",
		}},
		{nil, nil},
	} {
		failure := &extension.TraceError{Err: errors.New("HTTP 404 Not Found"), Frames: tc.frames}
		err := resultErr("search ext", result.NewFailure[any](failure, 404, nil))
		st := status.Convert(err)
		if want := "search ext: extension code 404: HTTP 404 Not Found"; st.Message() != want {
			t.Errorf("message = %q, want %q", st.Message(), want)
		}
		var got []string
		for _, d := range st.Details() {
			if info, ok := d.(*errdetails.DebugInfo); ok {
				got = info.StackEntries
			}
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("stack = %q, want %q", got, tc.want)
		}
	}
}
