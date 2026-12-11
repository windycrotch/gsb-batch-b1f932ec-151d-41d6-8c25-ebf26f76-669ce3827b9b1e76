package proxy

import (
	"encoding/json"

	"github.com/inja-online/llm-gateway/canonical"
)

// tokensFromChars maps a character count to a rough token estimate
// (~4 chars/token for English-ish chat text and JSON). Any observed
// content yields at least 1 token so an estimated record is never a
// measured-looking 0; zero observed content stays zero.
func tokensFromChars(chars int) int {
	if chars <= 0 {
		return 0
	}
	if t := chars / charsPerTokenEstimate; t >= 1 {
		return t
	}
	return 1
}

// canonicalContentChars counts billable output characters carried by one
// canonical stream event (text, thinking, and tool-call JSON deltas).
func canonicalContentChars(cev canonical.StreamEvent) int {
	switch cev.Type {
	case canonical.EventTextDelta, canonical.EventThinkingDelta:
		return len(cev.Text)
	case canonical.EventJSONDelta:
		return len(cev.PartialJSON)
	}
	return 0
}

// contentCounter estimates generated-content characters in one SSE data
// payload of a passthrough stream. It powers the token estimate used when
// the upstream never reports usage or the stream is cut short.
type contentCounter func(data []byte) int

// openAIStreamContent counts delta content in an OpenAI chat-completions chunk.
func openAIStreamContent(data []byte) int {
	var chunk struct {
		Choices []struct {
			Delta struct {
				Content   *string `json:"content"`
				Reasoning *string `json:"reasoning_content"`
				ToolCalls []struct {
					Function struct {
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if json.Unmarshal(data, &chunk) != nil {
		return 0
	}
	n := 0
	for _, c := range chunk.Choices {
		if c.Delta.Content != nil {
			n += len(*c.Delta.Content)
		}
		if c.Delta.Reasoning != nil {
			n += len(*c.Delta.Reasoning)
		}
		for _, tc := range c.Delta.ToolCalls {
			n += len(tc.Function.Arguments)
		}
	}
	return n
}

// anthropicStreamContent counts delta content in an Anthropic SSE event.
func anthropicStreamContent(data []byte) int {
	var env struct {
		Type  string `json:"type"`
		Delta struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			Thinking    string `json:"thinking"`
			PartialJSON string `json:"partial_json"`
		} `json:"delta"`
	}
	if json.Unmarshal(data, &env) != nil || env.Type != "content_block_delta" {
		return 0
	}
	switch env.Delta.Type {
	case "text_delta":
		return len(env.Delta.Text)
	case "thinking_delta":
		return len(env.Delta.Thinking)
	case "input_json_delta":
		return len(env.Delta.PartialJSON)
	}
	return 0
}

// googleStreamContent counts part text in a Gemini streamGenerateContent chunk.
func googleStreamContent(data []byte) int {
	var env struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if json.Unmarshal(data, &env) != nil {
		return 0
	}
	n := 0
	for _, c := range env.Candidates {
		for _, p := range c.Content.Parts {
			n += len(p.Text)
		}
	}
	return n
}

// responsesStreamContent counts delta text in an OpenAI Responses SSE event.
func responsesStreamContent(data []byte) int {
	var env struct {
		Type  string `json:"type"`
		Delta string `json:"delta"`
	}
	if json.Unmarshal(data, &env) != nil {
		return 0
	}
	switch env.Type {
	case "response.output_text.delta",
		"response.reasoning_summary_text.delta",
		"response.function_call_arguments.delta":
		return len(env.Delta)
	}
	return 0
}
