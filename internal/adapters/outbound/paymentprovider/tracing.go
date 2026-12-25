package paymentprovider

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

type realURLKey struct{}

// tracedTransport is otelhttp around base, with the provider's hold id masked
// in what the span records (url.full, the span name): the id is a provider
// reference this context never exposes. The request on the wire is unchanged.
func tracedTransport(base http.RoundTripper) http.RoundTripper {
	restore := roundTripper(func(r *http.Request) (*http.Response, error) {
		if real, ok := r.Context().Value(realURLKey{}).(*url.URL); ok {
			r = r.Clone(r.Context())
			r.URL = real
		}
		return base.RoundTrip(r)
	})
	traced := otelhttp.NewTransport(restore, otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
		return r.Method + " " + r.URL.Path
	}))
	return roundTripper(func(r *http.Request) (*http.Response, error) {
		masked := r.Clone(context.WithValue(r.Context(), realURLKey{}, r.URL))
		masked.URL.Path, masked.URL.RawPath = maskHoldID(r.URL.EscapedPath()), ""
		return traced.RoundTrip(masked)
	})
}

// maskHoldID replaces the segment after "authorizations" with "{id}".
func maskHoldID(path string) string {
	parts := strings.Split(path, "/")
	for i := 1; i < len(parts); i++ {
		if parts[i-1] == "authorizations" && parts[i] != "" {
			parts[i] = "{id}"
		}
	}
	return strings.Join(parts, "/")
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
