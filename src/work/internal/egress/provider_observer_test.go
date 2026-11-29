package egress_test

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/we-meet/work/internal/egress"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestProviderObserverRecordsOnlyUpstreamAttempts(t *testing.T) {
	var observed atomic.Int32
	var status atomic.Int32
	provider, err := egress.NewHTTPProvider(egress.HTTPProviderConfig{
		Endpoint: "https://provider.example/v1/chat/completions",
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("transport failed")
		}),
		Credential: func(context.Context, string) (string, error) { return "secret", nil },
		Observer: func(orgID, providerName, model string, code int) {
			if orgID != "org_observer" || providerName != "aliyun" || model != "fixture" {
				t.Errorf("observer labels = %q/%q/%q", orgID, providerName, model)
			}
			status.Store(int32(code))
			observed.Add(1)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = provider.Complete(context.Background(), egress.ProviderRequest{
		OrgID: "org_observer", Provider: "aliyun", Model: "fixture",
		Messages: egress.MessageInput{Input: []byte("private prompt")},
	})
	if err == nil {
		t.Fatal("transport failure accepted")
	}
	if observed.Load() != 1 || status.Load() != 0 {
		t.Fatalf("observed=%d status=%d, want 1/0", observed.Load(), status.Load())
	}
}

func TestProviderObserverSkipsCredentialFailure(t *testing.T) {
	var observed atomic.Int32
	provider, err := egress.NewHTTPProvider(egress.HTTPProviderConfig{
		Endpoint: "https://provider.example/v1/chat/completions",
		Credential: func(context.Context, string) (string, error) {
			return "", errors.New("credential unavailable")
		},
		Observer: func(string, string, string, int) { observed.Add(1) },
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = provider.Complete(context.Background(), egress.ProviderRequest{})
	if err == nil {
		t.Fatal("credential failure accepted")
	}
	if observed.Load() != 0 {
		t.Fatalf("observed=%d, want 0 because no HTTP attempt occurred", observed.Load())
	}
}
