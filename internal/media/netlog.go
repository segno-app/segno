package media

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// NetLog, when set (main, SEGNO_LOG_LEVEL=debug), gets one debug line per web request Segno makes itself (tracker,
// Deezer, iTunes), to show that nothing is asked at random. Never the API key or the tracker's image signature: only
// method, host, path, query (without its values for a signed address), status, size and time.
var NetLog *slog.Logger

// loggingTransport writes those lines around next (nil: the default transport).
type loggingTransport struct{ next http.RoundTripper }

func (l loggingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	next := l.next
	if next == nil {
		next = http.DefaultTransport
	}
	start := time.Now()
	resp, err := next.RoundTrip(r)
	if NetLog != nil && NetLog.Enabled(context.Background(), slog.LevelDebug) {
		query := r.URL.RawQuery
		if r.Context().Value(secretQueryKey{}) != nil {
			query = redactQuery(r.URL.Query())
		}
		attrs := []any{"method", r.Method, "host", r.URL.Host, "path", r.URL.Path, "query", query,
			"ms", time.Since(start).Milliseconds()}
		if err != nil {
			attrs = append(attrs, "err", err.Error())
		} else {
			attrs = append(attrs, "status", resp.StatusCode, "bytes", resp.ContentLength)
		}
		NetLog.Debug("web request", attrs...)
	}
	return resp, err
}

type secretQueryKey struct{}

// withSecretQuery marks a request whose query values are a credential (the tracker's signed image addresses).
func withSecretQuery(ctx context.Context) context.Context {
	return context.WithValue(ctx, secretQueryKey{}, true)
}

// redactQuery keeps the parameter names and drops their values ("e=…&h=…&u=…").
func redactQuery(q url.Values) string {
	names := make([]string, 0, len(q))
	for k := range q {
		names = append(names, k+"=…")
	}
	sort.Strings(names)
	return strings.Join(names, "&")
}

// webClient is the client of the built-in web sources (Deezer, iTunes) and of the tracker's images on other hosts.
var webClient = &http.Client{Transport: loggingTransport{next: publicTransport}}
