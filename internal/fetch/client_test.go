package fetch

import (
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestDefaultClientSpeaksOnlyHTTP1OverTLS guards against offering "h2" in
// TLS while sending HTTP/1.1: a server that picks h2 then hangs up, which is
// what the real CDN did once DefaultTransport had been used.
func TestDefaultClientSpeaksOnlyHTTP1OverTLS(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, r.Proto)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	// Any request through DefaultTransport makes its TLS config offer h2.
	if resp, err := http.DefaultClient.Get(srv.URL); err == nil {
		resp.Body.Close()
	}

	client := newDefaultClient()
	tr := client.Transport.(*http.Transport)
	if tr.TLSClientConfig == nil {
		tr.TLSClientConfig = &tls.Config{}
	}
	tr.TLSClientConfig.RootCAs = srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.Proto != "HTTP/1.1" || string(body) != "HTTP/1.1" {
		t.Fatalf("got %s, server saw %s", resp.Proto, body)
	}
}
