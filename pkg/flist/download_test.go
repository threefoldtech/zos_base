package flist

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// shortHubTimeouts shrinks the hub download limits for the duration of a test.
func shortHubTimeouts(t *testing.T, header, total time.Duration) {
	origHeader, origTotal := hubResponseHeaderTimeout, hubDownloadTimeout
	hubResponseHeaderTimeout, hubDownloadTimeout = header, total
	t.Cleanup(func() {
		hubResponseHeaderTimeout, hubDownloadTimeout = origHeader, origTotal
	})
}

func newDownloadTestFlister(t *testing.T) *flistModule {
	return newFlister(t.TempDir(), &StorageMock{}, &testCommander{T: t}, &testSystem{})
}

// A hub that accepts the connection but never answers must not block
// the download (and with it flistd's only worker) forever.
func TestDownloadHubNeverResponds(t *testing.T) {
	shortHubTimeouts(t, 200*time.Millisecond, 2*time.Second)

	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-stop
	}))
	defer srv.Close()
	defer close(stop)

	f := newDownloadTestFlister(t)

	start := time.Now()
	_, _, err := f.downloadFlist(srv.URL+"/test.flist", "")
	require.Error(t, err)
	require.Less(t, time.Since(start), 5*time.Second)
}

// A hub that sends headers and then stalls in the middle of the body must
// be cut off by the overall download deadline.
func TestDownloadHubStallsMidBody(t *testing.T) {
	shortHubTimeouts(t, 200*time.Millisecond, time.Second)

	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial"))
		w.(http.Flusher).Flush()
		<-stop
	}))
	defer srv.Close()
	defer close(stop)

	f := newDownloadTestFlister(t)

	start := time.Now()
	_, _, err := f.downloadFlist(srv.URL+"/test.flist", "")
	require.Error(t, err)
	require.Less(t, time.Since(start), 5*time.Second)
}

// Each retry must use a new connection: the old code reused one already-used
// connection for every attempt, so retries could never succeed.
func TestDownloadRetriesOnNewConnection(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("flist-content"))
	}))
	defer srv.Close()

	f := newDownloadTestFlister(t)

	hash, path, err := f.downloadFlist(srv.URL+"/test.flist", "")
	require.NoError(t, err)
	require.NotEmpty(t, hash)
	require.FileExists(t, string(path))
	require.Equal(t, 2, calls)
}
