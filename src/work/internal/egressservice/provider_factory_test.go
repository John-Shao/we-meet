package egressservice

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/we-meet/work/internal/egress"
)

func TestFixtureProviderTransportRequiresExplicitOptIn(t *testing.T) {
	t.Setenv(allowInsecureLoopbackTLSEnv, "")
	transport, err := fixtureProviderTransport("https://127.0.0.1:1234/v1/chat/completions")
	if err != nil || transport != nil {
		t.Fatalf("transport=%v err=%v, want default transport", transport, err)
	}
}

func TestFixtureProviderTransportAcceptsOnlyLoopbackHTTPS(t *testing.T) {
	t.Setenv(allowInsecureLoopbackTLSEnv, "1")
	transport, err := fixtureProviderTransport("https://localhost:1234/v1/chat/completions")
	if err != nil {
		t.Fatal(err)
	}
	httpTransport, ok := transport.(*http.Transport)
	if !ok || httpTransport.TLSClientConfig == nil || !httpTransport.TLSClientConfig.InsecureSkipVerify ||
		httpTransport.TLSClientConfig.MinVersion != tls.VersionTLS12 || httpTransport.Proxy != nil {
		t.Fatalf("unexpected fixture transport: %#v", transport)
	}
	for _, endpoint := range []string{
		"https://provider.example.com/v1/chat/completions",
		"http://127.0.0.1:1234/v1/chat/completions",
		"https:///v1/chat/completions",
	} {
		if _, err := fixtureProviderTransport(endpoint); err == nil {
			t.Fatalf("endpoint accepted: %s", endpoint)
		}
	}
}

func TestHTTPProviderFactoryUsesExplicitLoopbackFixtureTLS(t *testing.T) {
	t.Setenv(allowInsecureLoopbackTLSEnv, "1")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-secret" {
			t.Errorf("authorization header missing")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"fixture","choices":[{"message":{"role":"assistant","content":"answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"prompt_cache_hit_tokens":0}}`))
	}))
	defer server.Close()
	provider, err := HTTPProviderFactory(server.URL+"/v1/chat/completions", "fixture-secret")
	if err != nil {
		t.Fatal(err)
	}
	response, err := provider.Complete(context.Background(), egress.ProviderRequest{OrgID: "org", Model: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if string(response.Answer) != "answer" {
		t.Fatalf("answer = %q", response.Answer)
	}
	if !strings.Contains(server.URL, "127.0.0.1") {
		t.Fatalf("fixture server is not loopback: %s", server.URL)
	}
}
