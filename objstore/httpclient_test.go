package objstore

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Following a redirect would send the object and the signed URL to a host the DSN doesn't name
func TestHTTPBackendsDoNotFollowRedirects(t *testing.T) {
	var redirected atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirected.Add(1)
	}))
	t.Cleanup(target.Close)

	newRedirectServer := func() *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
		}))
	}

	// The clients are the ones the DSN constructors set
	s3FromDSN, err := newS3BackendFromDSN("s3://key:secret@s3.us-east-1.amazonaws.com/bucket")
	require.NoError(t, err)
	s3Server := newRedirectServer()
	t.Cleanup(s3Server.Close)
	s3 := newTestS3Backend(t, s3Server, s3Config{Session: "session"})
	s3.httpClient = s3FromDSN.httpClient

	vercelFromDSN, err := newVercelBlobBackendFromDSN("vercelblob:?token=vercel_blob_rw_storeid_secret", "")
	require.NoError(t, err)
	vercel := newTestVercelBlobBackend(t, newRedirectServer(), accessPrivate, "")
	vercel.httpClient = vercelFromDSN.httpClient

	for name, backend := range map[string]Backend{"s3": s3, "vercelblob": vercel} {
		t.Run(name, func(t *testing.T) {
			_, err := backend.Put(t.Context(), "key", strings.NewReader("content"), 100, "")
			require.ErrorContains(t, err, "307")

			_, err = backend.Exists(t.Context(), "key")
			require.ErrorContains(t, err, "307")

			err = backend.Delete(t.Context(), "key")
			require.ErrorContains(t, err, "307")
		})
	}

	// Vercel Blob reads go to the domain of the store, which can't be pointed at a test server
	t.Run("s3 get", func(t *testing.T) {
		_, _, err := s3.Get(t.Context(), "key")
		require.ErrorContains(t, err, "307")
	})

	assert.Zero(t, redirected.Load())
}
