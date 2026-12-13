package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

const claudeURL = "https://api.anthropic.com/v1/messages"

var claudeSpec = &Spec{Name: "claude", DefaultModel: "claude-haiku-4-5", credentialFilename: ".credentials.json"}

func claudeAPIKey(raw json.RawMessage) (string, error) {
	var auth struct {
		APIKey       string          `json:"api_key"`
		AnthropicKey string          `json:"ANTHROPIC_API_KEY"`
		ClaudeOAuth  json.RawMessage `json:"claudeAiOauth"`
	}
	if json.Unmarshal(raw, &auth) != nil {
		return "", errors.New("invalid native provider credential fields")
	}
	if auth.APIKey == "" {
		auth.APIKey = auth.AnthropicKey
	}
	if auth.APIKey == "" && len(auth.ClaudeOAuth) != 0 {
		return "", errors.New("imported Claude Code OAuth cannot be used for Claude Messages; supply a Claude Console API key explicitly")
	}
	if !strings.HasPrefix(auth.APIKey, "sk-ant-api") || !validHeaderCredential(auth.APIKey) {
		return "", errors.New("Claude Messages requires a Claude Console API key; Claude Code OAuth is not used")
	}
	return auth.APIKey, nil
}

func runClaude(ctx context.Context, client *http.Client, raw json.RawMessage, p Params) (string, string, error) {
	key, err := claudeAPIKey(raw)
	if err != nil {
		return "", "", err
	}
	model := p.Model
	if model == "haiku" {
		model = claudeSpec.DefaultModel
	}
	data, _ := json.Marshal(map[string]any{
		"model": model, "max_tokens": textOutputLimit,
		"messages": []map[string]string{{"role": "user", "content": p.Prompt}},
	})
	body, err := post(ctx, client, claudeURL, "application/json", bytes.NewReader(data), map[string]string{
		"x-api-key": key, "anthropic-version": "2023-06-01",
	})
	if err != nil {
		return "", "", err
	}
	defer body.Close()
	var msg struct {
		Type       string `json:"type"`
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Usage struct {
			Input      int64 `json:"input_tokens"`
			Output     int64 `json:"output_tokens"`
			CacheRead  int64 `json:"cache_read_input_tokens"`
			CacheWrite int64 `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	}
	data, err = readBounded(body, maxResponse)
	if err != nil || json.Unmarshal(data, &msg) != nil || msg.Type != "message" || msg.StopReason != "end_turn" {
		return "", "", errors.New("Claude returned an invalid or incomplete message")
	}
	var text strings.Builder
	for _, part := range msg.Content {
		if part.Type == "text" {
			text.WriteString(part.Text)
		}
	}
	if strings.TrimSpace(text.String()) == "" {
		return "", "", errors.New("Claude returned no reply text")
	}
	u := msg.Usage
	return text.String(), FormatInt(u.Input + u.Output + u.CacheRead + u.CacheWrite), nil
}
