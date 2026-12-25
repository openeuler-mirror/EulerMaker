package gateway

import (
	"net/http"
	"testing"
	"time"
)

func TestHTTPClientBoundsResponseHeadersOnly(t *testing.T) {
	client, err := (Config{}).HTTPClient()
	if err != nil {
		t.Fatal(err)
	}
	transport := client.Transport.(*http.Transport)
	if client.Timeout != 0 || transport.ResponseHeaderTimeout != 30*time.Second {
		t.Fatalf("client timeout=%s header timeout=%s", client.Timeout, transport.ResponseHeaderTimeout)
	}
}
