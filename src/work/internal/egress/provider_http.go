package egress

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/we-meet/work/internal/canonical"
	"github.com/we-meet/work/internal/runtime"
)

// HTTPProviderConfig configures the reference openai-compatible transport.
//
// Endpoint is an operational configuration value chosen by the deployed egress,
// never a Runtime-supplied base URL or redirect target (§6.3, §7.1). It must be
// https, except for loopback endpoints used by tests.
type HTTPProviderConfig struct {
	Endpoint string

	// Transport carries the deployed TLS configuration (provider CA, optional
	// client certificate for mTLS). When nil a dedicated transport is built:
	// environment proxies are disabled, the connect timeout is 5s and redirects
	// are never followed.
	Transport http.RoundTripper

	// Credential resolves the per-organization credential at call time
	// (D-08b §7.5). The value is only placed in the Authorization header; it is
	// never logged, stored or echoed in an error. A resolution failure is an
	// unknown outcome, not a rejection: the call may still be in flight.
	Credential func(ctx context.Context, orgID string) (string, error)

	// MaxResponseBytes bounds the provider response body. Defaults to
	// canonical.MaxBodyBytes; a larger body is an unknown outcome, never a
	// truncated answer.
	MaxResponseBytes int64

	// Observer records each upstream HTTP attempt without receiving message
	// bytes, credentials, response bodies or errors.
	Observer ProviderObserver

	// TTFTObserver records the first public-answer delta from an SSE response.
	// It never receives content, credentials or provider metadata.
	TTFTObserver ProviderTTFTObserver

	// StreamOptionsIncludeUsage enables the OpenAI-compatible stream_options
	// extension. Deployments set this only for provider profiles known to support
	// it; unsupported endpoints must not receive an unknown request field.
	StreamOptionsIncludeUsage bool
}

// HTTPProvider is a single-shot openai-compatible transport. It issues exactly
// one HTTP request per Complete call and never retries, follows a redirect,
// switches provider or re-reads a stream.
type HTTPProvider struct {
	endpoint           string
	client             *http.Client
	credential         func(ctx context.Context, orgID string) (string, error)
	maxResponse        int64
	observer           ProviderObserver
	ttftObserver       ProviderTTFTObserver
	streamIncludeUsage bool
}

// NewHTTPProvider validates the endpoint and builds the client whose
// CheckRedirect refuses every redirect. A redirect turns into a non-2xx
// response (http.ErrUseLastResponse) and therefore into an unknown outcome; the
// gateway never chases a Location header, which could move the request to an
// unapproved host or downgrade TLS.
func NewHTTPProvider(config HTTPProviderConfig) (*HTTPProvider, error) {
	endpoint, err := url.Parse(strings.TrimSpace(config.Endpoint))
	if err != nil || endpoint.Host == "" || endpoint.User != nil {
		return nil, errors.New("egress: provider endpoint is not an absolute URL")
	}
	if !secureEndpoint(endpoint) {
		return nil, errors.New("egress: provider endpoint must use https")
	}
	client := &http.Client{
		Transport: config.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	if client.Transport == nil {
		client.Transport = defaultProviderTransport()
	}
	maxResponse := config.MaxResponseBytes
	if maxResponse <= 0 || maxResponse > canonical.MaxBodyBytes {
		maxResponse = canonical.MaxBodyBytes
	}
	if config.Credential == nil {
		return nil, errors.New("egress: provider credential resolver is required")
	}
	return &HTTPProvider{
		endpoint:           endpoint.String(),
		client:             client,
		credential:         config.Credential,
		maxResponse:        maxResponse,
		observer:           config.Observer,
		ttftObserver:       config.TTFTObserver,
		streamIncludeUsage: config.StreamOptionsIncludeUsage,
	}, nil
}

var (
	providerTransportOnce   sync.Once
	sharedProviderTransport *http.Transport
)

// defaultProviderTransport is deliberately independent of http.DefaultTransport
// environment configuration: an egress process must not inherit HTTP_PROXY and
// forward provider traffic through an arbitrary platform proxy (§6.3).
func defaultProviderTransport() *http.Transport {
	providerTransportOnce.Do(func() {
		sharedProviderTransport = &http.Transport{
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          16,
			IdleConnTimeout:       60 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: time.Second,
		}
	})
	return sharedProviderTransport
}

func secureEndpoint(endpoint *url.URL) bool {
	switch endpoint.Scheme {
	case "https":
		return true
	case "http":
		host := endpoint.Hostname()
		if host == "localhost" {
			return true
		}
		ip := net.ParseIP(host)
		return ip != nil && ip.IsLoopback()
	default:
		return false
	}
}

type chatRequest struct {
	Model         string         `json:"model"`
	Messages      []chatMessage  `json:"messages"`
	MaxTokens     int64          `json:"max_tokens"`
	Temperature   float64        `json:"temperature"`
	Stream        bool           `json:"stream"`
	StreamOptions *streamOptions `json:"stream_options,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatUsage struct {
	PromptTokens         *int64 `json:"prompt_tokens"`
	CompletionTokens     *int64 `json:"completion_tokens"`
	PromptCacheHitTokens *int64 `json:"prompt_cache_hit_tokens"`
	PromptTokensDetails  *struct {
		CachedTokens *int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

type chatResponse struct {
	ID      string `json:"id"`
	Choices []struct {
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *chatUsage `json:"usage"`
}

// Complete makes the one permitted upstream request.
func (p *HTTPProvider) Complete(ctx context.Context, request ProviderRequest) (ProviderResponse, error) {
	payload, err := encodeChatRequest(request, p.streamIncludeUsage)
	if err != nil {
		return ProviderResponse{}, &ProviderFailure{Code: "request_encode_failed"}
	}
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(payload))
	if err != nil {
		return ProviderResponse{}, &ProviderFailure{Code: "request_build_failed"}
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Accept", "text/event-stream, application/json")
	credential, err := p.credential(ctx, request.OrgID)
	if err != nil {
		return ProviderResponse{}, &ProviderFailure{Code: "credential_unavailable"}
	}
	if credential != "" {
		httpRequest.Header.Set("Authorization", "Bearer "+credential)
	}

	started := time.Now()
	response, err := p.client.Do(httpRequest)
	if p.observer != nil {
		status := 0
		if response != nil {
			status = response.StatusCode
		}
		p.observer(request.OrgID, request.Provider, request.Model, status)
	}
	if err != nil {
		return ProviderResponse{}, transportFailure(ctx, err)
	}
	defer response.Body.Close()
	if response.StatusCode >= 200 && response.StatusCode <= 299 && isEventStreamResponse(response.Header.Get("Content-Type")) {
		return p.decodeChatStream(ctx, response.Body, request, started, response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, p.maxResponse+1))
	if err != nil {
		// A body cut short by the network is not a provider verdict.
		return ProviderResponse{}, &ProviderFailure{StatusCode: response.StatusCode, Code: "truncated_response"}
	}
	if int64(len(body)) > p.maxResponse {
		return ProviderResponse{}, &ProviderFailure{StatusCode: response.StatusCode, Code: "response_too_large"}
	}

	switch {
	case response.StatusCode >= 200 && response.StatusCode <= 299:
		return decodeChatResponse(body)
	case isValidationRejection(response.StatusCode):
		if errorBodyHasTokens(body) {
			// "rejection with no tokens" is the proof; a body claiming consumed
			// tokens is not that proof.
			return ProviderResponse{}, &ProviderFailure{StatusCode: response.StatusCode, Code: "status_with_usage"}
		}
		return ProviderResponse{}, &ProviderRejection{
			StatusCode: response.StatusCode,
			Code:       rejectionCode(response.StatusCode),
			Evidence:   body,
		}
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		// §7.2/§7.5: an auth failure blocks and alerts, it does not become a
		// rejection or a retry with another key.
		return ProviderResponse{}, &ProviderFailure{StatusCode: response.StatusCode, Code: "auth_blocked"}
	case response.StatusCode >= 300 && response.StatusCode <= 399:
		return ProviderResponse{}, &ProviderFailure{StatusCode: response.StatusCode, Code: "redirect_refused"}
	case response.StatusCode == http.StatusRequestTimeout || response.StatusCode == http.StatusTooManyRequests:
		return ProviderResponse{}, &ProviderFailure{StatusCode: response.StatusCode, Code: "retryable_status"}
	case response.StatusCode >= 500:
		return ProviderResponse{}, &ProviderFailure{StatusCode: response.StatusCode, Code: "server_error"}
	default:
		return ProviderResponse{}, &ProviderFailure{StatusCode: response.StatusCode, Code: "unexpected_status"}
	}
}

// isValidationRejection lists the statuses whose semantic is "the request was
// rejected before execution". 401/403 are excluded on purpose (§7.2) and every
// other status is treated as possibly executed.
func isValidationRejection(status int) bool {
	switch status {
	case http.StatusBadRequest,
		http.StatusNotFound,
		http.StatusRequestEntityTooLarge,
		http.StatusUnprocessableEntity:
		return true
	default:
		return false
	}
}

func rejectionCode(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid_request"
	case http.StatusNotFound:
		return "model_not_found"
	case http.StatusRequestEntityTooLarge:
		return "payload_too_large"
	case http.StatusUnprocessableEntity:
		return "unprocessable"
	default:
		return "rejected"
	}
}

// errorBodyHasTokens reports whether a 4xx body claims consumed tokens or cannot
// prove the absence of usage. Such a body cannot justify rejected_not_executed.
func errorBodyHasTokens(body []byte) bool {
	envelope, ok := uniqueJSONObject(body)
	if !ok {
		return true
	}
	for key, raw := range envelope {
		if key == "usage" {
			continue
		}
		if key != "error" || containsUnknownRejectionJSON(raw) {
			return true
		}
	}
	rawUsage, exists := envelope["usage"]
	if !exists || bytes.Equal(bytes.TrimSpace(rawUsage), []byte("null")) {
		return false
	}
	usage, ok := uniqueJSONObject(rawUsage)
	if !ok {
		return true
	}
	for key := range usage {
		switch key {
		case "prompt_tokens", "completion_tokens", "total_tokens", "prompt_cache_hit_tokens", "prompt_tokens_details":
		default:
			return true
		}
	}
	for _, key := range []string{"prompt_tokens", "completion_tokens", "total_tokens", "prompt_cache_hit_tokens"} {
		raw, present := usage[key]
		if !present || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			continue
		}
		var count int64
		if err := json.Unmarshal(raw, &count); err != nil || count != 0 {
			return true
		}
	}
	rawDetails, present := usage["prompt_tokens_details"]
	if !present || bytes.Equal(bytes.TrimSpace(rawDetails), []byte("null")) {
		return false
	}
	details, ok := uniqueJSONObject(rawDetails)
	if !ok {
		return true
	}
	for key := range details {
		if key != "cached_tokens" {
			return true
		}
	}
	rawCached, present := details["cached_tokens"]
	if !present || bytes.Equal(bytes.TrimSpace(rawCached), []byte("null")) {
		return false
	}
	var cached int64
	return json.Unmarshal(rawCached, &cached) != nil || cached != 0
}

func unknownRejectionMetadataKey(key string) bool {
	switch strings.ToLower(key) {
	case "code", "message", "type", "param", "request_id", "requestid", "status", "detail", "details",
		"title", "instance", "errors", "error", "field", "reason", "trace_id", "traceid", "timestamp",
		"path", "method", "provider", "model", "recommendation", "link":
		return false
	default:
		return true
	}
}

func containsUnknownRejectionJSON(body []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	unknown, err := scanJSONValue(decoder)
	if err != nil || unknown {
		return true
	}
	var trailing any
	return decoder.Decode(&trailing) != io.EOF
}

func scanJSONValue(decoder *json.Decoder) (bool, error) {
	token, err := decoder.Token()
	if err != nil {
		return false, err
	}
	delimiter, ok := token.(json.Delim)
	if !ok {
		return false, nil
	}
	switch delimiter {
	case '{':
		seen := make(map[string]struct{})
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return false, err
			}
			key, ok := keyToken.(string)
			if !ok {
				return false, errors.New("object key is not a string")
			}
			if _, duplicate := seen[key]; duplicate {
				return false, errors.New("duplicate object key")
			}
			seen[key] = struct{}{}
			if unknownRejectionMetadataKey(key) {
				return true, nil
			}
			suspicious, err := scanJSONValue(decoder)
			if err != nil || suspicious {
				return suspicious, err
			}
		}
		_, err = decoder.Token()
		return false, err
	case '[':
		for decoder.More() {
			suspicious, err := scanJSONValue(decoder)
			if err != nil || suspicious {
				return suspicious, err
			}
		}
		_, err = decoder.Token()
		return false, err
	default:
		return false, errors.New("unexpected JSON delimiter")
	}
}

func uniqueJSONObject(body []byte) (map[string]json.RawMessage, bool) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return nil, false
		}
		key, ok := keyToken.(string)
		if !ok {
			return nil, false
		}
		if _, duplicate := fields[key]; duplicate {
			return nil, false
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, false
		}
		fields[key] = value
	}
	if _, err := decoder.Token(); err != nil {
		return nil, false
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, false
	}
	return fields, true
}

func transportFailure(ctx context.Context, err error) *ProviderFailure {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return &ProviderFailure{Code: "deadline_exceeded"}
	case errors.Is(err, context.Canceled):
		return &ProviderFailure{Code: "canceled"}
	}
	var netError net.Error
	if errors.As(err, &netError) && netError.Timeout() {
		return &ProviderFailure{Code: "timeout"}
	}
	return &ProviderFailure{Code: "network_error"}
}

func encodeChatRequest(request ProviderRequest, includeStreamUsage bool) ([]byte, error) {
	messages := make([]chatMessage, 0, len(request.Messages.PriorAnswers)+2)
	if len(request.Messages.SystemTemplate) > 0 {
		messages = append(messages, chatMessage{Role: "system", Content: string(request.Messages.SystemTemplate)})
	}
	for _, answer := range request.Messages.PriorAnswers {
		messages = append(messages, chatMessage{Role: "assistant", Content: string(answer)})
	}
	messages = append(messages, chatMessage{Role: "user", Content: string(request.Messages.Input)})
	var options *streamOptions
	if includeStreamUsage {
		options = &streamOptions{IncludeUsage: true}
	}
	return json.Marshal(chatRequest{
		Model:         request.Model,
		Messages:      messages,
		MaxTokens:     request.Parameters.MaxOutputTokens,
		Temperature:   float64(request.Parameters.TemperatureMilli) / 1000,
		Stream:        true,
		StreamOptions: options,
	})
}

// decodeChatResponse accepts only a complete, single-answer success. A partial
// answer (length, content filter), an empty answer or an unparseable body is an
// unknown outcome: §8.1 does not allow it to become a rejection or a success.
func decodeChatResponse(body []byte) (ProviderResponse, error) {
	var parsed chatResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return ProviderResponse{}, &ProviderFailure{Code: "invalid_response"}
	}
	if len(parsed.Choices) != 1 {
		return ProviderResponse{}, &ProviderFailure{Code: "invalid_response"}
	}
	if parsed.Choices[0].FinishReason != "stop" {
		return ProviderResponse{}, partialAnswerFailure(parsed.Choices[0].FinishReason)
	}
	answer := []byte(parsed.Choices[0].Message.Content)
	if len(answer) == 0 {
		return ProviderResponse{}, &ProviderFailure{Code: "empty_answer"}
	}
	return ProviderResponse{
		Answer:            answer,
		ProviderRequestID: parsed.ID,
		Usage:             normalizeChatUsage(parsed.Usage),
	}, nil
}

// chatUsage maps OpenAI-compatible usage and DeepSeek's top-level cache-hit count.
// Missing or conflicting cache evidence yields unavailable rather than a guessed zero.
func normalizeChatUsage(usage *chatUsage) runtime.Usage {
	if usage == nil || usage.PromptTokens == nil || usage.CompletionTokens == nil {
		return runtime.Usage{Source: runtime.UsageUnavailable}
	}
	var cached *int64
	if usage.PromptTokensDetails != nil {
		cached = usage.PromptTokensDetails.CachedTokens
	}
	if cached != nil && usage.PromptCacheHitTokens != nil && *cached != *usage.PromptCacheHitTokens {
		return runtime.Usage{Source: runtime.UsageUnavailable}
	}
	if cached == nil {
		cached = usage.PromptCacheHitTokens
	}
	if cached == nil {
		return runtime.Usage{Source: runtime.UsageUnavailable}
	}
	for _, count := range []*int64{usage.PromptTokens, usage.CompletionTokens, cached} {
		if *count < 0 || *count > canonical.MaxSafeInteger {
			return runtime.Usage{Source: runtime.UsageUnavailable}
		}
	}
	return runtime.Usage{
		Source:            runtime.UsageProvider,
		InputTokens:       canonical.Int64(*usage.PromptTokens),
		OutputTokens:      canonical.Int64(*usage.CompletionTokens),
		CachedInputTokens: canonical.Int64(*cached),
	}
}
