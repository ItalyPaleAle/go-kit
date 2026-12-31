package tsnetserver

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"reflect"

	"tailscale.com/ipn"
	"tailscale.com/wgengine/netstack"
)

// tailnetConnType is the type of direct connections from the tailnet, which is *gonet.TCPConn from gVisor
// It's obtained from Tailscale's API to avoid making gVisor a direct dependency
var tailnetConnType = reflect.TypeOf((*netstack.Impl).DialContextTCP).Out(0)

type ctxConnOrigin struct{}

// connOrigin describes where the connection of a request comes from
// The zero value is a connection that does not come over Funnel
type connOrigin struct {
	// Set only if the connection comes over Funnel
	funnelConn *ipn.FunnelConn
	// True if the connection could come over Funnel, but there's no way to tell because it's wrapped in a type that hides it
	unknown bool
}

// netConnWrapper matches connection wrappers such as *tls.Conn that expose the underlying net.Conn
type netConnWrapper interface {
	NetConn() net.Conn
}

// ConnContextFn returns a function that can be passed to http.Server.ConnContext
// If the listener is wrapped, the wrapper's connections must either have a `NetConn() net.Conn` method or embed the net.Conn they wrap
// Otherwise, once ListenFunnel is used, all their requests are treated as coming over Funnel, because there's no way to tell
func (t *TSNetServer) ConnContextFn() func(ctx context.Context, c net.Conn) context.Context {
	return func(ctx context.Context, nc net.Conn) context.Context {
		return context.WithValue(ctx, ctxConnOrigin{}, t.connOrigin(nc))
	}
}

// connOrigin unwraps connection layers (such as *tls.Conn or custom wrappers) to determine if a connection comes over Funnel
func (t *TSNetServer) connOrigin(nc net.Conn) connOrigin {
	for inner := nc; inner != nil; inner = unwrapConn(inner) {
		switch c := inner.(type) {
		case *ipn.FunnelConn:
			return connOrigin{funnelConn: c}
		case *net.TCPConn, *net.UnixConn:
			// The server can also have listeners that don't use Tailscale
			return connOrigin{}
		}

		if reflect.TypeOf(inner) == tailnetConnType {
			return connOrigin{}
		}
	}

	// Without Funnel, it doesn't matter that the type of the connection is not known
	if !t.funnelEnabled.Load() {
		return connOrigin{}
	}

	t.unknownConnWarning.Do(func() {
		slog.Warn("Cannot determine if connections come over Tailscale Funnel, so their requests are treated as if they did: the type that wraps them must have a NetConn method or embed net.Conn", slog.String("scope", "tsnet"), slog.String("type", fmt.Sprintf("%T", nc)))
	})
	return connOrigin{unknown: true}
}

// unwrapConn returns the connection wrapped by nc, or nil if there isn't one or it can't be accessed
func unwrapConn(nc net.Conn) net.Conn {
	wrapper, ok := nc.(netConnWrapper)
	if ok {
		return wrapper.NetConn()
	}

	// Many wrappers embed the net.Conn without adding a method to retrieve it, including the one used by netutil.LimitListener
	v := reflect.Indirect(reflect.ValueOf(nc))
	if v.Kind() != reflect.Struct {
		return nil
	}

	field, ok := v.Type().FieldByName("Conn")
	if !ok || !field.Anonymous || len(field.Index) != 1 || field.Type != reflect.TypeFor[net.Conn]() {
		return nil
	}

	inner, _ := reflect.TypeAssert[net.Conn](v.Field(field.Index[0]))
	return inner
}

// requestOrigin returns the origin of the connection of a request
// The second value is false if http.Server.ConnContext was not set to ConnContextFn
func requestOrigin(r *http.Request) (connOrigin, bool) {
	origin, ok := r.Context().Value(ctxConnOrigin{}).(connOrigin)
	return origin, ok
}

// IsFunneledRequest returns true if the HTTP request is coming over Tailscale Funnel, as opposed to a direct connection
// It also returns true if that can't be determined because the listener is wrapped in a type that hides the connection (see ConnContextFn)
// It always returns false if http.Server.ConnContext is not set to ConnContextFn
func IsFunneledRequest(r *http.Request) bool {
	origin, _ := requestOrigin(r)
	return origin.funnelConn != nil || origin.unknown
}

// FunnelClientIP returns the IP of the client invoking over Tailscale Funnel
// If the request is not coming through a Tailscale Funnel, or if that can't be determined, the result is empty
func FunnelClientIP(r *http.Request) string {
	origin, _ := requestOrigin(r)
	if origin.funnelConn == nil {
		return ""
	}

	addr := origin.funnelConn.Src.Addr()
	if !addr.IsValid() {
		return ""
	}

	return addr.String()
}
