package egress_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/we-meet/work/internal/egress"
	"github.com/we-meet/work/internal/runtime"
)

func TestHTTPProviderStreamsPublicAnswerAndObservesTTFTOnce(t *testing.T) {
	stream := strings.Join([]string{
		": keepalive\r\n\r\n",
		"data: {\"id\":\"stream-1\",\r\n",
		"data: \"choices\":[{\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"private reasoning\"},\"finish_reason\":null}]}\r\n\r\n",
		"data: {\"id\":\"stream-1\",\"choices\":[{\"delta\":{\"content\":\"你\"},\"finish_reason\":null}]}\n\n",
		"data: {\"id\":\"stream-1\",\"choices\":[{\"delta\":{\"content\":\"好\"},\"finish_reason\":null}]}\n\n",
		"data: {\"id\":\"stream-1\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n",
		"data: {\"id\":\"stream-1\",\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":4,\"prompt_cache_hit_tokens\":3,\"prompt_tokens_details\":{\"cached_tokens\":3}}}\n\n",
		"data: [DONE]\n\n",
	}, "")
	var requests atomic.Int32
	var samples atomic.Int32
	provider, err := egress.NewHTTPProvider(egress.HTTPProviderConfig{
		Endpoint: "https://provider.example/v1/chat/completions",
		Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			requests.Add(1)
			if request.Header.Get("Accept") != "text/event-stream, application/json" {
				t.Errorf("Accept = %q", request.Header.Get("Accept"))
			}
			var body struct {
				Stream        bool `json:"stream"`
				StreamOptions struct {
					IncludeUsage bool `json:"include_usage"`
				} `json:"stream_options"`
			}
			if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if !body.Stream || !body.StreamOptions.IncludeUsage {
				t.Fatalf("stream request = %+v", body)
			}
			return streamHTTPResponse(&oneByteReader{reader: strings.NewReader(stream)}), nil
		}),
		Credential:                func(context.Context, string) (string, error) { return testAPIKey, nil },
		StreamOptionsIncludeUsage: true,
		TTFTObserver: func(orgID, providerName, model string, ttft time.Duration) {
			samples.Add(1)
			if orgID != "org_ttft" || providerName != "deepseek" || model != "fixture-model" || ttft < 0 {
				t.Errorf("TTFT labels/duration = %q/%q/%q/%s", orgID, providerName, model, ttft)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	response, err := provider.Complete(context.Background(), egress.ProviderRequest{
		OrgID: "org_ttft", Provider: "deepseek", Model: "fixture-model",
		Messages: egress.MessageInput{Input: []byte("private prompt")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if string(response.Answer) != "你好" || response.ProviderRequestID != "stream-1" {
		t.Fatalf("response = %+v", response)
	}
	if strings.Contains(string(response.Answer), "reasoning") {
		t.Fatal("reasoning reached the public answer")
	}
	if response.Usage.Source != runtime.UsageProvider || response.Usage.InputTokens == nil ||
		*response.Usage.InputTokens != 12 || response.Usage.OutputTokens == nil || *response.Usage.OutputTokens != 4 ||
		response.Usage.CachedInputTokens == nil || *response.Usage.CachedInputTokens != 3 {
		t.Fatalf("usage = %+v", response.Usage)
	}
	if requests.Load() != 1 || samples.Load() != 1 {
		t.Fatalf("requests=%d TTFT samples=%d, want 1/1", requests.Load(), samples.Load())
	}
}

func TestHTTPProviderJSONFallbackDoesNotObserveTTFT(t *testing.T) {
	var samples atomic.Int32
	provider, err := egress.NewHTTPProvider(egress.HTTPProviderConfig{
		Endpoint: "https://provider.example/v1/chat/completions",
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(string(completionBody("fallback", true)))),
			}, nil
		}),
		Credential:   func(context.Context, string) (string, error) { return testAPIKey, nil },
		TTFTObserver: func(string, string, string, time.Duration) { samples.Add(1) },
	})
	if err != nil {
		t.Fatal(err)
	}
	response, err := provider.Complete(context.Background(), egress.ProviderRequest{})
	if err != nil || string(response.Answer) != "fallback" {
		t.Fatalf("response=%+v err=%v", response, err)
	}
	if samples.Load() != 0 {
		t.Fatalf("JSON fallback produced %d TTFT samples", samples.Load())
	}
}

func TestHTTPProviderStreamingFailureSemantics(t *testing.T) {
	cases := []struct {
		name       string
		stream     string
		wantCode   string
		wantSample int32
	}{
		{
			name: "reasoning_only",
			stream: `data: {"id":"x","choices":[{"delta":{"reasoning_content":"private"},"finish_reason":"stop"}]}

data: [DONE]

`,
			wantCode: "empty_answer",
		},
		{
			name: "partial_length",
			stream: `data: {"id":"x","choices":[{"delta":{"content":"partial"},"finish_reason":"length"}]}

data: [DONE]

`,
			wantCode: "partial_answer_length", wantSample: 1,
		},
		{
			name: "content_filter",
			stream: `data: {"id":"x","choices":[{"delta":{"content":"partial"},"finish_reason":"content_filter"}]}

data: [DONE]

`,
			wantCode: "partial_answer_content_filter", wantSample: 1,
		},
		{
			name: "missing_finish",
			stream: `data: {"id":"x","choices":[{"delta":{"content":"partial"},"finish_reason":null}]}

data: [DONE]

`,
			wantCode: "truncated_response", wantSample: 1,
		},
		{
			name:     "unterminated_finish_event",
			stream:   `data: {"id":"x","choices":[{"delta":{"content":"partial"},"finish_reason":"stop"}]}`,
			wantCode: "truncated_response",
		},
		{
			name: "missing_done",
			stream: `data: {"id":"x","choices":[{"delta":{"content":"partial"},"finish_reason":"stop"}]}

`,
			wantCode: "truncated_response", wantSample: 1,
		},
		{
			name: "done_without_finish",
			stream: `data: {"id":"x","choices":[{"delta":{"content":"partial"},"finish_reason":null}]}

data: [DONE]

`,
			wantCode: "truncated_response", wantSample: 1,
		},
		{
			name: "invalid_event",
			stream: `data: not-json

`,
			wantCode: "invalid_response",
		},
		{
			name: "nonzero_choice_index",
			stream: `data: {"id":"x","choices":[{"index":1,"delta":{"content":"other"},"finish_reason":null}]}

data: [DONE]

`,
			wantCode: "invalid_response",
		},
		{
			name: "multiple_choices",
			stream: `data: {"id":"x","choices":[{"index":0,"delta":{"content":"a"},"finish_reason":null},{"index":1,"delta":{"content":"b"},"finish_reason":null}]}

data: [DONE]

`,
			wantCode: "invalid_response",
		},
		{
			name: "conflicting_ids",
			stream: `data: {"id":"x","choices":[{"delta":{"content":"a"},"finish_reason":null}]}

data: {"id":"y","choices":[{"delta":{},"finish_reason":"stop"}]}

`,
			wantCode: "invalid_response", wantSample: 1,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var samples atomic.Int32
			provider := newStreamTestProvider(t, strings.NewReader(testCase.stream), 0, func(string, string, string, time.Duration) {
				samples.Add(1)
			})
			_, err := provider.Complete(context.Background(), egress.ProviderRequest{})
			var failure *egress.ProviderFailure
			if !errors.As(err, &failure) || failure.Code != testCase.wantCode {
				t.Fatalf("err = %v, want code %s", err, testCase.wantCode)
			}
			if samples.Load() != testCase.wantSample {
				t.Fatalf("samples = %d, want %d", samples.Load(), testCase.wantSample)
			}
		})
	}
}

func TestHTTPProviderStreamingIgnoresNonterminalUsage(t *testing.T) {
	stream := `data: {"id":"x","choices":[{"delta":{"content":"answer"},"finish_reason":null}],"usage":{"prompt_tokens":1,"completion_tokens":1,"prompt_cache_hit_tokens":0}}

data: {"id":"x","choices":[{"delta":{},"finish_reason":"stop"}]}

data: [DONE]

`
	provider := newStreamTestProvider(t, strings.NewReader(stream), 0, nil)
	response, err := provider.Complete(context.Background(), egress.ProviderRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if response.Usage.Source != runtime.UsageUnavailable {
		t.Fatalf("nonterminal usage was accepted: %+v", response.Usage)
	}
}

func TestHTTPProviderStreamingRejectsConflictingTerminalUsage(t *testing.T) {
	stream := `data: {"id":"x","choices":[{"delta":{"content":"answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":4,"prompt_cache_hit_tokens":3}}

data: {"id":"x","choices":[],"usage":{"prompt_tokens":12,"completion_tokens":5,"prompt_cache_hit_tokens":3}}

data: [DONE]

`
	provider := newStreamTestProvider(t, strings.NewReader(stream), 0, nil)
	_, err := provider.Complete(context.Background(), egress.ProviderRequest{})
	var failure *egress.ProviderFailure
	if !errors.As(err, &failure) || failure.Code != "invalid_response" {
		t.Fatalf("err = %v, want invalid_response", err)
	}
}

func TestHTTPProviderStreamUsageOptionRequiresExplicitCapability(t *testing.T) {
	provider, err := egress.NewHTTPProvider(egress.HTTPProviderConfig{
		Endpoint: "https://provider.example/v1/chat/completions",
		Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			var body map[string]json.RawMessage
			if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if _, exists := body["stream_options"]; exists {
				t.Fatal("stream_options sent without explicit capability")
			}
			return streamHTTPResponse(strings.NewReader(`data: {"id":"x","choices":[{"delta":{"content":"answer"},"finish_reason":"stop"}]}

data: [DONE]

`)), nil
		}),
		Credential: func(context.Context, string) (string, error) { return testAPIKey, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Complete(context.Background(), egress.ProviderRequest{}); err != nil {
		t.Fatal(err)
	}
}

func TestHTTPProviderStreamingEnforcesRawResponseBound(t *testing.T) {
	stream := `data: {"id":"x","choices":[{"delta":{"content":"answer"},"finish_reason":"stop"}]}

data: [DONE]

`
	provider := newStreamTestProvider(t, strings.NewReader(stream), int64(len(stream)-1), nil)
	_, err := provider.Complete(context.Background(), egress.ProviderRequest{})
	var failure *egress.ProviderFailure
	if !errors.As(err, &failure) || failure.Code != "response_too_large" {
		t.Fatalf("err = %v, want response_too_large", err)
	}

	provider = newStreamTestProvider(t, strings.NewReader(stream), int64(len(stream)), nil)
	response, err := provider.Complete(context.Background(), egress.ProviderRequest{})
	if err != nil || string(response.Answer) != "answer" {
		t.Fatalf("exact-bound response=%+v err=%v", response, err)
	}
}

func TestHTTPProviderStreamingBodyCutIsUnknown(t *testing.T) {
	provider := newStreamTestProvider(t, &cutReader{reader: strings.NewReader(`data: {"id":"x","choices":[{"delta":{"content":"partial"},"finish_reason":null}]}`)}, 0, nil)
	_, err := provider.Complete(context.Background(), egress.ProviderRequest{})
	var failure *egress.ProviderFailure
	if !errors.As(err, &failure) || failure.Code != "truncated_response" || failure.StatusCode != http.StatusOK {
		t.Fatalf("err = %v, want truncated_response with status 200", err)
	}
}

func TestHTTPProviderStreamingCancellationPreservesHTTPStatus(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	provider, err := egress.NewHTTPProvider(egress.HTTPProviderConfig{
		Endpoint: "https://provider.example/v1/chat/completions",
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return streamHTTPResponse(strings.NewReader(`data: {"id":"x","choices":[{"delta":{"content":"answer"},"finish_reason":"stop"}]}

data: [DONE]

`)), nil
		}),
		Credential: func(context.Context, string) (string, error) { return testAPIKey, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = provider.Complete(ctx, egress.ProviderRequest{})
	var failure *egress.ProviderFailure
	if !errors.As(err, &failure) || failure.Code != "canceled" || failure.StatusCode != http.StatusOK {
		t.Fatalf("err = %v, want canceled with status 200", err)
	}
}

func newStreamTestProvider(t *testing.T, body io.Reader, maxBytes int64, observer egress.ProviderTTFTObserver) *egress.HTTPProvider {
	t.Helper()
	provider, err := egress.NewHTTPProvider(egress.HTTPProviderConfig{
		Endpoint: "https://provider.example/v1/chat/completions",
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return streamHTTPResponse(body), nil
		}),
		Credential:       func(context.Context, string) (string, error) { return testAPIKey, nil },
		MaxResponseBytes: maxBytes,
		TTFTObserver:     observer,
	})
	if err != nil {
		t.Fatal(err)
	}
	return provider
}

func streamHTTPResponse(body io.Reader) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}},
		Body:       io.NopCloser(body),
	}
}

type oneByteReader struct {
	reader io.Reader
}

func (r *oneByteReader) Read(buffer []byte) (int, error) {
	if len(buffer) > 1 {
		buffer = buffer[:1]
	}
	return r.reader.Read(buffer)
}

type cutReader struct {
	reader io.Reader
	read   bool
}

func (r *cutReader) Read(buffer []byte) (int, error) {
	if r.read {
		return 0, errors.New("connection cut")
	}
	r.read = true
	return r.reader.Read(buffer)
}
