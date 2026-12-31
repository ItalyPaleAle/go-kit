package tsnetserver

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/ipn"
	"tailscale.com/tailcfg"
	"tailscale.com/tailcfg/peercap"
)

func testWhoIsResponse() *apitype.WhoIsResponse {
	return &apitype.WhoIsResponse{
		Node: &tailcfg.Node{
			StableID:             "nABCDEF123",
			Name:                 "alice.example-tailnet.ts.net.",
			ComputedNameWithHost: "alice",
			Tags:                 []string{"tag:ci"},
			Addresses: []netip.Prefix{
				netip.MustParsePrefix("100.64.0.1/32"),
				netip.MustParsePrefix("fd7a:115c:a1e0::1/128"),
			},
		},
		UserProfile: &tailcfg.UserProfile{
			LoginName: "alice@example.com",
		},
		CapMap: tailcfg.PeerCapMap{
			"example.com/cap": []tailcfg.RawMessage{`{"foo":"bar"}`},
		},
	}
}

func TestWhoIsFromResponse(t *testing.T) {
	t.Run("maps the response", func(t *testing.T) {
		res, err := whoIsFromResponse(testWhoIsResponse())
		require.NoError(t, err)
		assert.Equal(t, "nABCDEF123", res.NodeID)
		assert.Equal(t, "alice.example-tailnet.ts.net", res.Name)
		assert.Equal(t, "alice", res.Hostname)
		assert.Equal(t, "100.64.0.1", res.IP4)
		assert.Equal(t, "fd7a:115c:a1e0::1", res.IP6)
		assert.Equal(t, "alice@example.com", res.UserLoginName)
		assert.Equal(t, []string{"tag:ci"}, res.Tags)
		assert.Contains(t, res.CapMap, peercap.Cap("example.com/cap"))
		assert.False(t, res.Shared)
		assert.False(t, res.KeyExpired)
		assert.True(t, res.KeyExpiry.IsZero())
		assert.False(t, res.Jailed)
		assert.False(t, res.UnsignedPeerAPIOnly)
	})

	t.Run("node state", func(t *testing.T) {
		keyExpiry := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		resp := testWhoIsResponse()
		resp.Node.Expired = true
		resp.Node.KeyExpiry = keyExpiry
		resp.Node.IsJailed = true
		resp.Node.UnsignedPeerAPIOnly = true

		res, err := whoIsFromResponse(resp)
		require.NoError(t, err)
		assert.True(t, res.KeyExpired)
		assert.Equal(t, keyExpiry, res.KeyExpiry)
		assert.True(t, res.Jailed)
		assert.True(t, res.UnsignedPeerAPIOnly)
	})

	t.Run("shared node", func(t *testing.T) {
		resp := testWhoIsResponse()
		resp.Node.Sharer = 42

		res, err := whoIsFromResponse(resp)
		require.NoError(t, err)
		assert.True(t, res.Shared)
	})

	t.Run("missing user profile", func(t *testing.T) {
		resp := testWhoIsResponse()
		resp.UserProfile = nil

		res, err := whoIsFromResponse(resp)
		require.NoError(t, err)
		assert.Empty(t, res.UserLoginName)
	})

	t.Run("missing node", func(t *testing.T) {
		_, err := whoIsFromResponse(&apitype.WhoIsResponse{})
		require.ErrorContains(t, err, "does not contain a node")

		_, err = whoIsFromResponse(nil)
		require.ErrorContains(t, err, "does not contain a node")
	})
}

type testWrappedConn struct {
	net.Conn
}

func (w testWrappedConn) NetConn() net.Conn {
	return w.Conn
}

// testEmbeddingConn embeds a net.Conn without a method to retrieve it, like the connections of netutil.LimitListener
type testEmbeddingConn struct {
	net.Conn

	release func()
}

func (w *testEmbeddingConn) Close() error {
	w.release()
	return w.Conn.Close()
}

// testHidingConn wraps a net.Conn without giving access to it
type testHidingConn struct {
	inner net.Conn
}

func (w testHidingConn) Read(b []byte) (int, error)         { return w.inner.Read(b) }
func (w testHidingConn) Write(b []byte) (int, error)        { return w.inner.Write(b) }
func (w testHidingConn) Close() error                       { return w.inner.Close() }
func (w testHidingConn) LocalAddr() net.Addr                { return w.inner.LocalAddr() }
func (w testHidingConn) RemoteAddr() net.Addr               { return w.inner.RemoteAddr() }
func (w testHidingConn) SetDeadline(t time.Time) error      { return w.inner.SetDeadline(t) }
func (w testHidingConn) SetReadDeadline(t time.Time) error  { return w.inner.SetReadDeadline(t) }
func (w testHidingConn) SetWriteDeadline(t time.Time) error { return w.inner.SetWriteDeadline(t) }

func TestFunnelDetectionAndWhoIsGuard(t *testing.T) {
	t.Run("unwraps nested net.Conn layers to find FunnelConn", func(t *testing.T) {
		var ts TSNetServer
		clientConn, serverConn := net.Pipe()
		defer clientConn.Close() //nolint:errcheck
		defer serverConn.Close() //nolint:errcheck

		fc := &ipn.FunnelConn{
			Conn: serverConn,
			Src:  netip.MustParseAddrPort("203.0.113.9:54321"),
		}
		wrapped := testWrappedConn{testWrappedConn{fc}}

		ctx := ts.ConnContextFn()(context.Background(), wrapped)
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "https://example.ts.net/", nil)

		assert.True(t, IsFunneledRequest(req))
		assert.Equal(t, "203.0.113.9", FunnelClientIP(req))

		_, err := ts.WhoIs(req)
		require.ErrorContains(t, err, "WhoIs is not valid for Funnel connections")
	})

	t.Run("detects Funnel and direct connections with every kind of wrapper", func(t *testing.T) {
		// Direct connections from the tailnet have this type
		require.Equal(t, "*gonet.TCPConn", tailnetConnType.String())
		tailnetConn, ok := reflect.TypeAssert[net.Conn](reflect.New(tailnetConnType.Elem()))
		require.True(t, ok)

		funnelConn := &ipn.FunnelConn{
			Conn: tailnetConn,
			Src:  netip.MustParseAddrPort("203.0.113.9:54321"),
		}

		const (
			direct = iota
			funnel
			unknown
		)
		tests := []struct {
			name string
			conn net.Conn
			want int
		}{
			{name: "tailnet", conn: tailnetConn, want: direct},
			{name: "tailnet with TLS", conn: tls.Server(tailnetConn, nil), want: direct},
			{name: "tailnet with embedding wrapper", conn: &testEmbeddingConn{Conn: tls.Server(tailnetConn, nil)}, want: direct},
			{name: "TCP", conn: &net.TCPConn{}, want: direct},
			{name: "Unix socket", conn: &net.UnixConn{}, want: direct},
			{name: "Funnel", conn: funnelConn, want: funnel},
			{name: "Funnel with TLS", conn: tls.Server(funnelConn, nil), want: funnel},
			{name: "Funnel with embedding wrapper", conn: &testEmbeddingConn{Conn: tls.Server(funnelConn, nil)}, want: funnel},
			{name: "Funnel with nested wrappers", conn: testWrappedConn{&testEmbeddingConn{Conn: testWrappedConn{funnelConn}}}, want: funnel},
			{name: "Funnel with hiding wrapper", conn: testHidingConn{inner: funnelConn}, want: unknown},
			{name: "tailnet with hiding wrapper", conn: testHidingConn{inner: tailnetConn}, want: unknown},
			{name: "wrapper without a connection", conn: testWrappedConn{}, want: unknown},
			{name: "nil embedding wrapper", conn: (*testEmbeddingConn)(nil), want: unknown},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				var ts TSNetServer
				ts.funnelEnabled.Store(true)

				ctx := ts.ConnContextFn()(t.Context(), tc.conn)
				req := httptest.NewRequestWithContext(ctx, http.MethodGet, "https://example.ts.net/", nil)
				// Makes WhoIs stop at the first check after the ones for Funnel
				req.RemoteAddr = ""

				_, err := ts.WhoIs(req)
				switch tc.want {
				case direct:
					assert.False(t, IsFunneledRequest(req))
					assert.Empty(t, FunnelClientIP(req))
					require.ErrorContains(t, err, "no remote address")
				case funnel:
					assert.True(t, IsFunneledRequest(req))
					assert.Equal(t, "203.0.113.9", FunnelClientIP(req))
					require.ErrorContains(t, err, "WhoIs is not valid for Funnel connections")
				case unknown:
					assert.True(t, IsFunneledRequest(req))
					assert.Empty(t, FunnelClientIP(req))
					require.ErrorContains(t, err, "cannot determine if the request is coming over Funnel")
				}
			})
		}
	})

	t.Run("connections of any type are direct when Funnel is not enabled", func(t *testing.T) {
		var ts TSNetServer
		ctx := ts.ConnContextFn()(t.Context(), testHidingConn{inner: &net.TCPConn{}})
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "https://example.ts.net/", nil)
		assert.False(t, IsFunneledRequest(req))
	})

	t.Run("fails closed when Funnel is enabled without ConnContextFn", func(t *testing.T) {
		var ts TSNetServer
		ts.funnelEnabled.Store(true)

		req := httptest.NewRequest(http.MethodGet, "https://example.ts.net/", nil)
		_, err := ts.WhoIs(req)
		require.ErrorContains(t, err, "ConnContextFn")
	})
}
