package grpc

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"

	"github.com/miru-project/miru-core/pkg/extension"
	"github.com/miru-project/miru-core/pkg/logger"
	"github.com/miru-project/miru-core/pkg/result"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// maxStatusMessage bounds the wire-visible message so a giant extension error
// (a serialized response body, a wrapped network error chain) stays readable in
// the UI instead of being truncated mid-UTF8 by the transport.
const maxStatusMessage = 4096

// maxStackEntries bounds the DebugInfo stack carried in the status details.
const maxStackEntries = 32

// appError is an error that has already been mapped to the gRPC code the client
// should display. Its message is the full text the UI shows, including the
// failing operation and the application-level code, so a client that only reads
// GrpcError.message still learns what broke.
type appError struct {
	err error
	st  *status.Status
}

func (e *appError) Error() string { return e.err.Error() }
func (e *appError) Unwrap() error { return e.err }

// GRPCStatus is what grpc's server reads to build the status it sends.
func (e *appError) GRPCStatus() *status.Status { return e.st }

// newAppError attaches a gRPC code and a client-visible message to err. The
// panic value and stack (when there is one) ride along as DebugInfo details so
// the Flutter error display can show the Go stack instead of "Unknown".
func newAppError(err error, code codes.Code, op string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if op != "" {
		msg = fmt.Sprintf("%s: %s", op, msg)
	}
	var traced *extension.TraceError
	if errors.As(err, &traced) {
		// The extension failed, not the core: show the extension's own calls,
		// and nothing when they are unknown.
		entries := traced.TraceLines()
		if len(entries) > 0 {
			logger.Printf("[grpc] %s failed\n%s", op, strings.Join(entries, "\n"))
		}
		return statusWithStack(err, code, msg, entries)
	}
	return buildStatusError(err, code, msg, string(debug.Stack()))
}

func buildStatusError(err error, code codes.Code, msg string, rawStack string) error {
	return statusWithStack(err, code, msg, stackEntries(rawStack))
}

func statusWithStack(err error, code codes.Code, msg string, entries []string) error {
	st := status.New(code, truncateMessage(msg))
	if detailed, derr := st.WithDetails(&errdetails.DebugInfo{
		Detail:       truncateMessage(msg),
		StackEntries: entries,
	}); derr == nil {
		st = detailed
	}
	return &appError{err: err, st: st}
}

// stackEntries turns a goroutine dump into the DebugInfo stack list.
//
// Two adjustments matter for diagnosis: the frames belonging to this file
// (debug.Stack/newAppError/recoverToStatus) and the go/grpc plumbing that
// surrounds them are noise — the useful frames are the handler that failed and,
// for a panic, the frames at the BOTTOM of the dump where the panic was raised.
// So the machinery is dropped, and an over-long dump keeps both the immediate
// caller chain (head) and the panic site (tail) instead of truncating from one
// end and losing whichever half is the answer.
func stackEntries(raw string) []string {
	if raw == "" {
		return nil
	}
	lines := strings.Split(strings.TrimSpace(raw), "\n")

	frames := make([]string, 0, len(lines)/2)
	for _, raw := range lines {
		line := strings.TrimRight(raw, " ")
		switch {
		case strings.HasPrefix(strings.TrimSpace(line), "goroutine "),
			strings.HasPrefix(strings.TrimSpace(line), "created by "),
			strings.TrimSpace(line) == "":
			continue
		case strings.HasPrefix(line, "\t"):
			if len(frames) > 0 {
				frames[len(frames)-1] += "\n\t" + strings.TrimSpace(line)
			}
		default:
			if isRuntimeNoiseFrame(strings.TrimSpace(line)) {
				continue
			}
			frames = append(frames, strings.TrimSpace(line))
		}
	}

	if len(frames) <= maxStackEntries {
		return frames
	}
	head := maxStackEntries / 3
	tail := maxStackEntries - head
	kept := make([]string, 0, maxStackEntries+1)
	kept = append(kept, frames[:head]...)
	kept = append(kept, "… (frames trimmed)")
	kept = append(kept, frames[len(frames)-tail:]...)
	return kept
}

// isRuntimeNoiseFrame reports frames that only describe this file's own
// bookkeeping or the grpc/go plumbing every failure shares.
func isRuntimeNoiseFrame(header string) bool {
	return strings.HasPrefix(header, "runtime/debug.Stack") ||
		strings.HasPrefix(header, "google.golang.org/grpc.") ||
		strings.HasPrefix(header, "testing.") ||
		strings.HasPrefix(header, "created by ") ||
		strings.HasPrefix(header, "github.com/miru-project/miru-core/pkg/grpc.recoverToStatus") ||
		strings.HasPrefix(header, "github.com/miru-project/miru-core/pkg/grpc.newAppError") ||
		strings.HasPrefix(header, "github.com/miru-project/miru-core/pkg/grpc.buildStatusError") ||
		strings.HasPrefix(header, "github.com/miru-project/miru-core/pkg/grpc.statusUnaryInterceptor") ||
		strings.HasPrefix(header, "github.com/miru-project/miru-core/proto/generate/proto.")
}

func truncateMessage(msg string) string {
	if len(msg) <= maxStatusMessage {
		return msg
	}
	cut := maxStatusMessage
	// Back off to a rune boundary so the transport never receives a half rune.
	for cut > 0 && !isRuneStart(msg[cut]) {
		cut--
	}
	return msg[:cut] + "…"
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }

// statusUnaryInterceptor replaces the transport's default error conversion.
//
// Without it every handler error that is not a *status.Status reaches the
// client as codes.Unknown with the raw error text, and a panicking handler
// takes the whole process down (grpc v1.85 does not recover handler panics), so
// the app only ever sees "Unknown". Here each failure is logged server-side
// with its full cause and re-sent as a typed status carrying the operation and
// a Go stack.
func statusUnaryInterceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = recoverToStatus(r, info.FullMethod)
		}
	}()

	resp, err = handler(ctx, req)
	if err != nil {
		err = toStatusError(ctx, err, info.FullMethod)
	}
	return resp, err
}

// statusStreamInterceptor is the streaming counterpart of
// statusUnaryInterceptor: WatchEvents runs an unbounded loop, so an unguarded
// panic there aborts the whole core process instead of failing one stream.
func statusStreamInterceptor(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = recoverToStatus(r, info.FullMethod)
		}
	}()

	err = handler(srv, ss)
	if err != nil {
		err = toStatusError(ss.Context(), err, info.FullMethod)
	}
	return err
}

// recoverToStatus converts a handler panic into an Internal status. The full
// crash entry still lands in miru_core_crash.log; the client gets the panic
// value plus the stack that led to it.
func recoverToStatus(r any, method string) error {
	rawStack := string(debug.Stack())
	cause := fmt.Errorf("panic: %v", r)
	msg := fmt.Sprintf("%s: handler panicked: %v", method, r)
	logger.Printf("[grpc] %s panicked: %v\n%s", method, r, rawStack)
	st := status.New(codes.Internal, truncateMessage(msg))
	entries := stackEntries(rawStack)
	if detailed, derr := st.WithDetails(&errdetails.DebugInfo{
		Detail:       truncateMessage(msg),
		StackEntries: entries,
	}); derr == nil {
		st = detailed
	}
	return &appError{err: cause, st: st}
}

// toStatusError gives an untyped handler error a meaningful code. Errors that
// already carry a status are left alone; context failures and the
// application-level codes the handlers build keep their intended meaning.
func toStatusError(ctx context.Context, err error, method string) error {
	if err == nil {
		return nil
	}
	var statusCarrier interface{ GRPCStatus() *status.Status }
	if errors.As(err, &statusCarrier) {
		return err
	}

	code := codes.Unknown
	switch {
	case errors.Is(err, context.Canceled), errors.Is(ctx.Err(), context.Canceled):
		code = codes.Canceled
	case errors.Is(err, context.DeadlineExceeded), errors.Is(ctx.Err(), context.DeadlineExceeded):
		code = codes.DeadlineExceeded
	}

	logger.Printf("[grpc] %s failed (%s): %v", method, code, err)
	return newAppError(err, code, method)
}

// appStatus maps the application-level result codes handlers already produce
// onto gRPC codes, so a 404 from an extension surfaces as NotFound instead of
// Unknown and the UI can tell "no results" apart from "the core crashed".
func appStatus(code int) codes.Code {
	switch {
	case code == 400:
		return codes.InvalidArgument
	case code == 401:
		return codes.Unauthenticated
	case code == 403:
		return codes.PermissionDenied
	case code == 404:
		return codes.NotFound
	case code == 408:
		return codes.DeadlineExceeded
	case code == 429:
		return codes.ResourceExhausted
	case code >= 500:
		return codes.Internal
	default:
		return codes.Unknown
	}
}

// resultErr converts a failed handler result into a client-visible error
// carrying the operation name, the extension's own code and message, and the
// gRPC code that code maps to. Returns nil for a successful result so call
// sites stay one line.
func resultErr[T any](op string, res *result.Result[T]) error {
	if res == nil {
		return newAppError(errors.New("handler returned no result"), codes.Internal, op)
	}
	if res.Code == 200 {
		return nil
	}
	msg := res.Message
	if msg == "" {
		msg = "no message reported"
	}
	cause := fmt.Errorf("extension code %d: %s", res.Code, msg)
	if res.Err != nil {
		cause = fmt.Errorf("extension code %d: %w", res.Code, res.Err)
	}
	return newAppError(
		cause,
		appStatus(res.Code),
		op,
	)
}

// errInfra wraps database/storage/queue failures so they arrive as a typed
// status carrying the operation, instead of the transport defaulting every
// untyped handler error to codes.Unknown.
func errInfra(op string, err error) error { return newAppError(err, codes.Internal, op) }

// errNotFound marks a lookup the caller got wrong (unknown task id, missing row).
func errNotFound(op string, err error) error { return newAppError(err, codes.NotFound, op) }

// errInvalid marks a request the handler rejected on its argument values.
func errInvalid(op string, err error) error { return newAppError(err, codes.InvalidArgument, op) }
