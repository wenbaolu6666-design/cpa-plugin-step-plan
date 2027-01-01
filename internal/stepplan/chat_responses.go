package stepplan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	translator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	_ "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator/builtin"
	"github.com/wenbaolu6666-design/cpa-plugin-step-plan/internal/pluginabi"
)

type chatReplyMetadata struct {
	Object  string          `json:"object"`
	Error   json.RawMessage `json:"error"`
	Choices []struct {
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
}

func readChatReplyMetadata(data []byte, expectedObject string) (finished bool, err error) {
	var reply chatReplyMetadata
	if err := json.Unmarshal(data, &reply); err != nil {
		return false, errors.New("invalid Step Plan Chat response JSON")
	}
	if len(reply.Error) != 0 && !bytes.Equal(reply.Error, []byte("null")) {
		return false, errors.New("Step Plan returned an error in its Chat response")
	}
	if reply.Choices == nil || (reply.Object != "" && reply.Object != expectedObject) {
		return false, errors.New("unexpected Step Plan Chat response format")
	}
	for _, choice := range reply.Choices {
		switch choice.FinishReason {
		case "stop", "length", "max_tokens", "tool_calls", "function_call", "content_filter":
			finished = true
		case "":
		default:
			return false, errors.New("unrecognized Step Plan Chat finish reason")
		}
	}
	return finished, nil
}

func chatReplyAsResponses(ctx context.Context, data []byte, model, tier string, original, routed []byte) ([]byte, error) {
	finished, err := readChatReplyMetadata(data, "chat.completion")
	if err != nil {
		return nil, err
	}
	if !finished {
		return nil, io.ErrUnexpectedEOF
	}
	var state any
	converted := translator.TranslateNonStream(ctx, translator.FormatOpenAI, translator.FormatOpenAIResponse,
		model, original, routed, data, &state)
	var result struct {
		Object string          `json:"object"`
		Status string          `json:"status"`
		Output json.RawMessage `json:"output"`
	}
	if json.Unmarshal(converted, &result) != nil || result.Object != "response" ||
		(result.Status != "completed" && result.Status != "incomplete") ||
		len(result.Output) < 2 || result.Output[0] != '[' {
		return nil, errors.New("unable to convert Step Plan Chat reply to Responses")
	}
	var snapshot responseSnapshot
	if json.Unmarshal(converted, &snapshot) != nil || snapshot.checkNames() != nil {
		return nil, errMissingToolName
	}
	converted = normalizeResponsesCompletionPhase(converted)
	return adaptResponsesServiceTier(setResponseModel(converted, model), tier, true), nil
}

func eventData(frame []byte) []byte {
	var data [][]byte
	for _, line := range bytes.Split(frame, []byte("\n")) {
		if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			data = append(data, bytes.TrimSpace(value))
		}
	}
	return bytes.Join(data, []byte("\n"))
}

func chatEventsAsResponses(ctx context.Context, body io.Reader, model, tier string, original, routed []byte, emit func([]byte) error) error {
	var state any
	var finished, terminal bool
	source := translator.FormatOpenAI
	target := translator.FormatOpenAIResponse
	sendFrames := func(frames [][]byte) error {
		for _, frame := range frames {
			if terminal {
				break
			}
			done, err := inspectResponsesFrame(frame)
			if err != nil {
				return err
			}
			terminal = done
			if updated, ok := normalizeResponsesEventPhase(frame); ok {
				frame = updated
			}
			if updated, ok := adaptResponsesEventFields(frame, tier, model, true); ok {
				frame = updated
			}
			frame = append(bytes.Clone(bytes.TrimRight(frame, "\r\n")), '\n', '\n')
			if err := emit(frame); err != nil {
				return err
			}
		}
		return nil
	}
	err := streamEvents(body, tier, model, func(frame []byte) error {
		data := eventData(frame)
		if len(data) == 0 || terminal {
			return nil
		}
		f, err := readChatReplyMetadata(data, "chat.completion.chunk")
		if err != nil {
			return err
		}
		finished = finished || f
		return sendFrames(translator.TranslateStream(ctx, source, target, model, original, routed, data, &state))
	})
	if err != nil || terminal {
		return err
	}
	// A bare [DONE], a usage-only frame, or an error while reading must never
	// become a successful Responses terminal. The translator also checks that
	// all of its output items are finalized before producing one.
	if !finished {
		return io.ErrUnexpectedEOF
	}
	if err := sendFrames(translator.TranslateStream(ctx, source, target, model, original, routed, []byte("[DONE]"), &state)); err != nil {
		return err
	}
	if !terminal {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func (p *Plugin) forwardChatAsResponses(ctx context.Context, body io.ReadCloser, cancel context.CancelFunc,
	id, tier, model string, original, routed []byte,
) {
	err := chatEventsAsResponses(ctx, body, model, tier, original, routed, func(chunk []byte) error {
		return p.call(pluginabi.MethodHostStreamEmit, map[string]any{"stream_id": id, "payload": chunk})
	})
	_ = body.Close()
	cancel()
	if err != nil {
		detail := pluginabi.NewError("upstream_stream", "Step Plan Chat-to-Responses stream ended before completion: "+err.Error(), http.StatusBadGateway)
		_ = p.call(pluginabi.MethodHostStreamClose, map[string]any{"stream_id": id, "error": detail.Message, "error_detail": detail})
		return
	}
	_ = p.call(pluginabi.MethodHostStreamClose, map[string]any{"stream_id": id})
}
