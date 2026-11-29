package egress

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"mime"
	"reflect"
	"strings"
	"time"
)

type chatStreamChunk struct {
	ID      string `json:"id"`
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *chatUsage `json:"usage"`
}

func isEventStreamResponse(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	return err == nil && strings.EqualFold(mediaType, "text/event-stream")
}

func (p *HTTPProvider) decodeChatStream(ctx context.Context, body io.Reader, request ProviderRequest, started time.Time, statusCode int) (ProviderResponse, error) {
	limited := &countingReader{reader: io.LimitReader(body, p.maxResponse+1)}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 32*1024), int(p.maxResponse)+1)
	scanner.Split(scanSSELines)

	var answer strings.Builder
	var requestID string
	var usage *chatUsage
	var finishReason string
	var dataLines []string
	sampled := false
	done := false

	processEvent := func() error {
		if len(dataLines) == 0 {
			return nil
		}
		data := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		if data == "[DONE]" {
			done = true
			return nil
		}
		var chunk chatStreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return &ProviderFailure{StatusCode: statusCode, Code: "invalid_response"}
		}
		if chunk.ID != "" {
			if requestID != "" && requestID != chunk.ID {
				return &ProviderFailure{StatusCode: statusCode, Code: "invalid_response"}
			}
			requestID = chunk.ID
		}
		if len(chunk.Choices) > 1 {
			return &ProviderFailure{StatusCode: statusCode, Code: "invalid_response"}
		}
		terminal := false
		if len(chunk.Choices) == 1 {
			choice := chunk.Choices[0]
			if choice.Index != 0 {
				return &ProviderFailure{StatusCode: statusCode, Code: "invalid_response"}
			}
			if finishReason != "" {
				return &ProviderFailure{StatusCode: statusCode, Code: "invalid_response"}
			}
			content := choice.Delta.Content
			if content != "" {
				answer.WriteString(content)
				if !sampled && p.ttftObserver != nil {
					ttft := time.Since(started)
					if ttft < 0 {
						ttft = 0
					}
					p.ttftObserver(request.OrgID, request.Provider, request.Model, ttft)
					sampled = true
				}
			}
			if choice.FinishReason != "" {
				finishReason = choice.FinishReason
				terminal = true
			}
		}
		if chunk.Usage != nil && (terminal || (finishReason != "" && len(chunk.Choices) == 0)) {
			if usage != nil && !reflect.DeepEqual(usage, chunk.Usage) {
				return &ProviderFailure{StatusCode: statusCode, Code: "invalid_response"}
			}
			usage = chunk.Usage
		}
		return nil
	}

	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return ProviderResponse{}, streamTransportFailure(ctx, err, statusCode)
		}
		if limited.count > p.maxResponse {
			return ProviderResponse{}, &ProviderFailure{StatusCode: statusCode, Code: "response_too_large"}
		}
		line := scanner.Text()
		if line == "" {
			if err := processEvent(); err != nil {
				return ProviderResponse{}, err
			}
			if done {
				break
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			value := strings.TrimPrefix(line, "data:")
			if strings.HasPrefix(value, " ") {
				value = value[1:]
			}
			dataLines = append(dataLines, value)
		}
	}
	if err := scanner.Err(); err != nil {
		if ctx.Err() != nil {
			return ProviderResponse{}, streamTransportFailure(ctx, ctx.Err(), statusCode)
		}
		if limited.count > p.maxResponse {
			return ProviderResponse{}, &ProviderFailure{StatusCode: statusCode, Code: "response_too_large"}
		}
		return ProviderResponse{}, &ProviderFailure{StatusCode: statusCode, Code: "truncated_response"}
	}
	if limited.count > p.maxResponse {
		return ProviderResponse{}, &ProviderFailure{StatusCode: statusCode, Code: "response_too_large"}
	}
	if !done || finishReason == "" {
		return ProviderResponse{}, &ProviderFailure{StatusCode: statusCode, Code: "truncated_response"}
	}
	if finishReason != "stop" {
		failure := partialAnswerFailure(finishReason)
		failure.StatusCode = statusCode
		return ProviderResponse{}, failure
	}
	if answer.Len() == 0 {
		return ProviderResponse{}, &ProviderFailure{StatusCode: statusCode, Code: "empty_answer"}
	}
	return ProviderResponse{
		Answer:            []byte(answer.String()),
		ProviderRequestID: requestID,
		Usage:             normalizeChatUsage(usage),
	}, nil
}

func scanSSELines(data []byte, atEOF bool) (advance int, token []byte, err error) {
	for i, value := range data {
		switch value {
		case '\n':
			return i + 1, dropCarriageReturn(data[:i]), nil
		case '\r':
			if i+1 < len(data) {
				if data[i+1] == '\n' {
					return i + 2, data[:i], nil
				}
				return i + 1, data[:i], nil
			}
			if atEOF {
				return i + 1, data[:i], nil
			}
			return 0, nil, nil
		}
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

func dropCarriageReturn(line []byte) []byte {
	if len(line) > 0 && line[len(line)-1] == '\r' {
		return line[:len(line)-1]
	}
	return line
}

type countingReader struct {
	reader io.Reader
	count  int64
}

func (r *countingReader) Read(buffer []byte) (int, error) {
	n, err := r.reader.Read(buffer)
	r.count += int64(n)
	return n, err
}

func streamTransportFailure(ctx context.Context, err error, statusCode int) *ProviderFailure {
	failure := transportFailure(ctx, err)
	failure.StatusCode = statusCode
	return failure
}

func partialAnswerFailure(reason string) *ProviderFailure {
	code := "partial_answer"
	switch reason {
	case "length":
		code = "partial_answer_length"
	case "content_filter":
		code = "partial_answer_content_filter"
	}
	return &ProviderFailure{Code: code}
}
