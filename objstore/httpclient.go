package objstore

import (
	"net/http"
	"time"
)

// Create the client the HTTP backends send their requests with
func newHTTPClient() *http.Client {
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			// Never follow redirects
			return http.ErrUseLastResponse
		},
	}

	// An application can replace the default transport with one of another type, which is then used as it is
	transport, ok := http.DefaultTransport.(*http.Transport)
	if ok {
		transport = transport.Clone()
		if transport.ResponseHeaderTimeout == 0 {
			// The exchange as a whole has no limit, because how long it takes depends on the size of the object, so callers set one with the deadline of their context
			transport.ResponseHeaderTimeout = time.Minute
		}
		client.Transport = transport
	}

	return client
}
