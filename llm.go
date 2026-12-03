// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type toolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type toolDefinition struct {
	Type     string `json:"type"`
	Function struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Parameters  map[string]any `json:"parameters"`
	} `json:"function"`
}

func functionTool(name, description string, properties map[string]any, required ...string) toolDefinition {
	tool := toolDefinition{Type: "function"}
	tool.Function.Name = name
	tool.Function.Description = description
	tool.Function.Parameters = map[string]any{
		"type": "object", "properties": properties, "additionalProperties": false,
	}
	if len(required) > 0 {
		tool.Function.Parameters["required"] = required
	}
	return tool
}

type chatClient struct {
	endpoint string
	key      string
	model    string
	http     *http.Client
}

func newChatClient(baseURL, key, model string) (*chatClient, error) {
	if strings.TrimSpace(model) == "" {
		return nil, errors.New("set OPENAI_MODEL to a model that supports function calling")
	}
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	base, err := url.Parse(baseURL)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Hostname() == "" ||
		base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return nil, errors.New("OPENAI_BASE_URL must be an HTTP(S) API base URL")
	}
	if strings.EqualFold(base.Hostname(), "api.openai.com") && key == "" {
		return nil, errors.New("set OPENAI_API_KEY to use api.openai.com")
	}
	return &chatClient{
		endpoint: strings.TrimRight(base.String(), "/") + "/chat/completions",
		key:      key,
		model:    strings.TrimSpace(model),
		http: &http.Client{
			Timeout:       60 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (c *chatClient) complete(ctx context.Context, messages []message, tools []toolDefinition) (message, error) {
	request := struct {
		Model    string           `json:"model"`
		Messages []message        `json:"messages"`
		Tools    []toolDefinition `json:"tools"`
	}{c.model, messages, tools}
	body, err := json.Marshal(request)
	if err != nil {
		return message{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return message{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return message{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return message{}, fmt.Errorf("chat completions returned HTTP %d", resp.StatusCode)
	}
	const maxResponseBytes = 256 * 1024
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return message{}, err
	}
	if len(data) > maxResponseBytes {
		return message{}, fmt.Errorf("chat completion exceeds %d bytes", maxResponseBytes)
	}
	var completion struct {
		Choices []struct {
			Message      message `json:"message"`
			FinishReason string  `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(data, &completion); err != nil {
		return message{}, fmt.Errorf("decode chat completion: %w", err)
	}
	if len(completion.Choices) == 0 {
		return message{}, errors.New("chat completion contains no choices")
	}
	choice := completion.Choices[0]
	if choice.FinishReason == "length" || choice.FinishReason == "content_filter" {
		return message{}, fmt.Errorf("chat completion stopped with %q", choice.FinishReason)
	}
	if choice.Message.Role != "assistant" {
		return message{}, errors.New("chat completion has no assistant message")
	}
	return choice.Message, nil
}
