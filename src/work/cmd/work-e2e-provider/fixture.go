package main

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

const fixtureCompletionPath = "/v1/chat/completions"

type fixtureProvider struct {
	server    *httptest.Server
	endpoint  string
	hits      atomic.Int64
	canceled  atomic.Int64
	closeOnce sync.Once
}

func newFixtureProvider(fault, endpoint, model string) (*fixtureProvider, error) {
	if fault != "success" && fault != "timeout" && fault != "receipt-loss" {
		return nil, errors.New("invalid fixture fault")
	}
	address := "127.0.0.1:0"
	path := fixtureCompletionPath
	tlsEnabled := true
	if endpoint != "" {
		if !validEndpoint(endpoint, "fixture") {
			return nil, errors.New("invalid fixture endpoint")
		}
		parsed, err := parseFixtureEndpoint(endpoint)
		if err != nil {
			return nil, err
		}
		address = parsed.Host
		tlsEnabled = parsed.Scheme == "https"
		path = parsed.EscapedPath()
		if path == "" {
			path = "/"
		}
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return nil, err
	}
	fixture := &fixtureProvider{}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != path {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		fixture.hits.Add(1)
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20))
		if fault == "timeout" {
			timer := time.NewTimer(100 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-r.Context().Done():
				fixture.canceled.Add(1)
				return
			case <-timer.C:
				fixture.canceled.Add(1)
				w.WriteHeader(http.StatusGatewayTimeout)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "chatcmpl-work-e2e-fixture", "object": "chat.completion", "created": 1, "model": model,
			"choices": []any{map[string]any{
				"index": 0, "finish_reason": "stop",
				"message": map[string]any{"role": "assistant", "content": "Fixture provider E2E answer."},
			}},
			"usage": map[string]any{
				"prompt_tokens": 12, "completion_tokens": 4, "total_tokens": 16,
				"prompt_cache_hit_tokens": 3,
				"prompt_tokens_details":   map[string]any{"cached_tokens": 3},
			},
		})
	}))
	_ = server.Listener.Close()
	server.Listener = listener
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	if tlsEnabled {
		server.StartTLS()
	} else {
		server.Start()
	}
	fixture.server = server
	if endpoint == "" {
		fixture.endpoint = server.URL + fixtureCompletionPath
	} else {
		fixture.endpoint = endpoint
	}
	return fixture, nil
}

func parseFixtureEndpoint(endpoint string) (*url.URL, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return nil, err
	}
	return parsed, nil
}

func (f *fixtureProvider) Endpoint() string { return f.endpoint }

func (f *fixtureProvider) Hits() int64 { return f.hits.Load() }

func (f *fixtureProvider) Canceled() int64 { return f.canceled.Load() }

func (f *fixtureProvider) Close() {
	if f == nil || f.server == nil {
		return
	}
	f.closeOnce.Do(func() {
		f.server.CloseClientConnections()
		f.server.Close()
	})
}

func writeFixtureSecret(dir string) (string, error) {
	path := filepath.Join(dir, "provider.key")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := io.WriteString(file, "fixture-only-not-a-credential\n"); err != nil {
		_ = file.Close()
		return "", err
	}
	if err := file.Close(); err != nil {
		return "", err
	}
	return path, nil
}
