package stepplan

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginabi"
	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginapi"
)

const maxResponseBytes = 16 << 20

type executionRequest struct {
	pluginapi.ExecutorRequest
	StreamID string `json:"stream_id"`
}

func (p *Plugin) execute(raw []byte, stream bool) (any, error) {
	var in executionRequest
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	key := readKey(in.StorageJSON, in.AuthMetadata)
	if !requirePlanCredential(in.AuthProvider, key) {
		return nil, pluginabi.NewError("unauthorized", "A Step Plan account is required", http.StatusUnauthorized)
	}
	model := strings.TrimPrefix(strings.TrimSpace(in.Model), modelPrefix)
	if !modelIDPattern.MatchString(model) {
		return nil, pluginabi.NewError("model_not_found", "Invalid Step Plan model ID", http.StatusNotFound)
	}
	if stream && in.StreamID == "" {
		return nil, fmt.Errorf("CPA did not provide a stream identifier")
	}
	rawBody, err := requestBody(in.Payload, model, stream)
	if err != nil {
		return nil, pluginabi.NewError("invalid_request", err.Error(), http.StatusBadRequest)
	}
	ctx, cancel := context.WithTimeout(p.ctx, 10*time.Minute)
	response, err := p.openCompletion(ctx, key, rawBody, stream)
	if err != nil {
		cancel()
		return nil, err
	}
	headers := responseHeaders(response.Header)
	if stream {
		go p.forwardStream(response.Body, cancel, in.StreamID)
		return struct {
			Headers http.Header `json:"headers,omitempty"`
		}{headers}, nil
	}
	defer cancel()
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil || len(data) > maxResponseBytes {
		return nil, pluginabi.NewError("upstream_response", "Unable to read Step Plan response", http.StatusBadGateway)
	}
	return pluginapi.ExecutorResponse{Payload: data, Headers: headers}, nil
}

func requestBody(raw []byte, model string, stream bool) ([]byte, error) {
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil || body == nil {
		return nil, fmt.Errorf("expected a Chat Completions JSON object")
	}
	body["model"], _ = json.Marshal(model)
	if stream {
		body["stream"] = json.RawMessage("true")
		var opts map[string]json.RawMessage
		if len(body["stream_options"]) != 0 {
			if err := json.Unmarshal(body["stream_options"], &opts); err != nil {
				return nil, fmt.Errorf("stream_options must be an object")
			}
		}
		if opts == nil {
			opts = make(map[string]json.RawMessage)
		}
		opts["include_usage"] = json.RawMessage("true")
		encoded, err := json.Marshal(opts)
		if err != nil {
			return nil, err
		}
		body["stream_options"] = encoded
	} else {
		body["stream"] = json.RawMessage("false")
		delete(body, "stream_options")
	}
	return json.Marshal(body)
}

func (p *Plugin) openCompletion(ctx context.Context, key string, body []byte, stream bool) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", p.apiBase+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Step-Client", clientName)
	req.Header.Set("X-Step-Client-Version", Version)
	req.Header.Set("Accept", "application/json")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	response, err := p.client.Do(req)
	if err != nil {
		return nil, pluginabi.NewError("upstream_transport", "Unable to reach Step Plan model endpoint", http.StatusBadGateway)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		response.Body.Close()
		return nil, upstreamError(response.StatusCode, "model request failed")
	}
	if stream && !strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		response.Body.Close()
		return nil, pluginabi.NewError("upstream_response", "Step Plan did not return an event stream", http.StatusBadGateway)
	}
	return response, nil
}

func responseHeaders(source http.Header) http.Header {
	out := make(http.Header)
	for _, name := range []string{"Content-Type", "X-Request-Id", "Retry-After"} {
		if value := source.Get(name); value != "" {
			out.Set(name, value)
		}
	}
	return out
}

func (p *Plugin) forwardStream(body io.ReadCloser, cancel context.CancelFunc, id string) {
	defer cancel()
	defer body.Close()
	err := streamEvents(body, func(chunk []byte) error {
		return p.call(pluginabi.MethodHostStreamEmit, map[string]any{"stream_id": id, "payload": chunk})
	})
	end := map[string]any{"stream_id": id}
	if err != nil {
		detail := pluginabi.NewError("upstream_stream", "Step Plan stream ended before completion", http.StatusBadGateway)
		end["error"], end["error_detail"] = detail.Message, detail
	}
	_ = p.call(pluginabi.MethodHostStreamClose, end)
}

func streamEvents(body io.Reader, emit func([]byte) error) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 32<<10), maxResponseBytes)
	var event bytes.Buffer
	for scanner.Scan() {
		line := scanner.Bytes()
		if payload, ok := bytes.CutPrefix(line, []byte("data:")); ok && bytes.Equal(bytes.TrimSpace(payload), []byte("[DONE]")) {
			return nil
		}
		if len(line) == 0 {
			if event.Len() > 0 {
				event.WriteByte('\n')
				if err := emit(event.Bytes()); err != nil {
					return err
				}
				event.Reset()
			}
			continue
		}
		if event.Len()+len(line)+1 > maxResponseBytes {
			return fmt.Errorf("Step Plan stream event is too large")
		}
		event.Write(line)
		event.WriteByte('\n')
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}
