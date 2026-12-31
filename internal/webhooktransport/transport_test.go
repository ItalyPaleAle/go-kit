package webhooktransport

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/propagation"
	sdkTrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

var internalAddresses = []struct {
	name    string
	address string
}{
	{name: "loopback ipv4", address: "127.0.0.1:443"},
	{name: "private ipv4", address: "10.0.0.25:443"},
	{name: "cgnat ipv4", address: "100.64.0.1:443"},
	{name: "alibaba imds ipv4", address: "100.100.100.200:80"},
	{name: "link local ipv4", address: "169.254.169.254:80"},
	{name: "documentation ipv4", address: "198.51.100.25:443"},
	{name: "loopback ipv6", address: "[::1]:443"},
	{name: "link local ipv6", address: "[fe80::1]:443"},
	{name: "tailscale ula ipv6", address: "[fd7a:115c:a1e0::1]:443"},
}

func TestRefusesInternalIPsByDefault(t *testing.T) {
	for _, tc := range internalAddresses {
		t.Run(tc.name, func(t *testing.T) {
			transport := New(Options{})
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()

			conn, err := transport.DialContext(ctx, "tcp", tc.address)
			if conn != nil {
				_ = conn.Close()
			}

			require.Error(t, err)
			require.ErrorContains(t, err, "refusing to dial private/internal IP")
		})
	}
}

func TestProxyWarning(t *testing.T) {
	setProxyEnv := func(t *testing.T, name string, value string) {
		for _, n := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
			t.Setenv(n, "")
		}
		if name != "" {
			t.Setenv(name, value)
		}
	}

	newWithLogs := func(opts Options) (*http.Transport, string) {
		var buf bytes.Buffer
		opts.Logger = slog.New(slog.NewTextHandler(&buf, nil))
		transport := New(opts)
		return transport, buf.String()
	}

	t.Run("warns when a proxy is set and private IPs are blocked", func(t *testing.T) {
		setProxyEnv(t, "HTTPS_PROXY", "http://user:secret@proxy.example.com:3128")

		transport, logs := newWithLogs(Options{})
		require.NotNil(t, transport.Proxy)
		require.Contains(t, logs, "level=WARN")
		require.Contains(t, logs, "variable=HTTPS_PROXY")

		// The value may contain credentials, so it must not be logged
		require.NotContains(t, logs, "secret")
	})

	t.Run("no warning when private IPs are allowed", func(t *testing.T) {
		setProxyEnv(t, "http_proxy", "http://proxy.example.com:3128")

		transport, logs := newWithLogs(Options{AllowPrivateIPs: true})
		require.NotNil(t, transport.Proxy)
		require.Empty(t, logs)
	})

	t.Run("no warning without a proxy", func(t *testing.T) {
		setProxyEnv(t, "", "")

		_, logs := newWithLogs(Options{})
		require.Empty(t, logs)
	})
}

func TestAllowsInternalIPsWhenEnabled(t *testing.T) {
	// Listen on loopback so the test proves private connections are allowed without depending on external network state
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	transport := New(Options{AllowPrivateIPs: true})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	conn, err := transport.DialContext(ctx, "tcp", listener.Addr().String())
	require.NoError(t, err)
	require.NotNil(t, conn)
	err = conn.Close()
	if err != nil {
		t.Logf("failed to close test connection: %v", err)
	}
}

func TestControlRejectsANonLiteralHost(t *testing.T) {
	// Control runs after resolution, so a name reaching it means an assumption no longer holds
	err := controlBlockPrivateIPs("tcp", "collector.example.com:443", nil)

	require.Error(t, err)
	require.ErrorContains(t, err, "is not an IP literal")
}

func TestControlRejectsAMalformedAddress(t *testing.T) {
	err := controlBlockPrivateIPs("tcp", "no-port-here", nil)

	require.Error(t, err)
	require.ErrorContains(t, err, "invalid dial address")
}

func TestAllowsPublicIPs(t *testing.T) {
	err := controlBlockPrivateIPs("tcp", "93.184.216.34:443", nil)

	require.NoError(t, err)
}

func TestAllowTailscaleIPs(t *testing.T) {
	hook := newControlBlockPrivateIPs(true)

	err := hook("tcp", "100.64.1.5:443", nil)
	require.NoError(t, err)

	err = hook("tcp", "[fd7a:115c:a1e0::1]:443", nil)
	require.NoError(t, err)

	// Other private addresses remain blocked when only Tailscale IPs are allowed
	err = hook("tcp", "10.0.0.1:443", nil)
	require.Error(t, err)
	require.ErrorContains(t, err, "refusing to dial private/internal IP")

	err = hook("tcp", "169.254.169.254:80", nil)
	require.Error(t, err)
	require.ErrorContains(t, err, "refusing to dial private/internal IP")
}

func TestInstrumentedTransportDoesNotPropagateTheContext(t *testing.T) {
	// Applications that call observability.InitTraces have a global propagator that includes baggage
	recorder := tracetest.NewSpanRecorder()
	provider := sdkTrace.NewTracerProvider(sdkTrace.WithSpanProcessor(recorder))
	prevProvider := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	t.Cleanup(func() {
		otel.SetTracerProvider(prevProvider)
		otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
	})

	headers := make(chan http.Header, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Clone()
	}))
	defer srv.Close()

	member, err := baggage.NewMember("user.id", "internal-42")
	require.NoError(t, err)
	bag, err := baggage.New(member)
	require.NoError(t, err)
	ctx, span := provider.Tracer("test").Start(baggage.ContextWithBaggage(t.Context(), bag), "parent")
	defer span.End()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, nil)
	require.NoError(t, err)
	client := &http.Client{
		Transport: NewInstrumented(Options{AllowPrivateIPs: true}),
	}
	res, err := client.Do(req)
	require.NoError(t, err)
	err = res.Body.Close()
	require.NoError(t, err)

	got := <-headers
	assert.Empty(t, got.Get("Traceparent"))
	assert.Empty(t, got.Get("Baggage"))

	// The request is still traced on this side, as a child of the caller's span
	ended := recorder.Ended()
	require.Len(t, ended, 1)
	assert.Equal(t, span.SpanContext().SpanID(), ended[0].Parent().SpanID())
}
