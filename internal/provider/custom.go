package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

var customSpec = &Spec{Name: "custom", credentialFilename: "custom-credentials.json"}

type customConfig struct {
	BaseURL string `json:"base_url"`
	Model   string `json:"model"`
	APIKey  string `json:"api_key"`

	endpoint string
}

func parseCustom(raw json.RawMessage) (customConfig, error) {
	var cfg customConfig
	if json.Unmarshal(raw, &cfg) != nil {
		return cfg, errors.New("invalid custom provider credentials")
	}
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" ||
		u.User != nil || u.ForceQuery || u.RawQuery != "" || strings.Contains(cfg.BaseURL, "#") {
		return cfg, errors.New("custom base_url must be an HTTP(S) API base URL without userinfo, query, or fragment")
	}
	cfg.Model = strings.TrimSpace(cfg.Model)
	if cfg.Model == "" {
		return cfg, errors.New("custom model is required")
	}
	if !validHeaderCredential(cfg.APIKey) {
		return cfg, errors.New("custom api_key must be a non-empty bearer token without whitespace or control characters")
	}
	cfg.endpoint = strings.TrimRight(u.String(), "/") + "/chat/completions"
	return cfg, nil
}

func runCustom(ctx context.Context, client *http.Client, raw json.RawMessage, prompt string) (string, string, error) {
	cfg, err := parseCustom(raw)
	if err != nil {
		return "", "", err
	}
	payload := map[string]any{
		"model": cfg.Model, "stream": false,
		"messages": []map[string]string{{"role": "user", "content": prompt}},
	}
	// Gateways often namespace models (e.g. openai/o3-mini). Use the legacy
	// field for generic Chat Completions servers, but not OpenAI reasoning models.
	model := cfg.Model[strings.LastIndexByte(cfg.Model, '/')+1:]
	family, _, _ := strings.Cut(model, "-")
	if family == "o1" || family == "o3" || family == "o4" || strings.HasPrefix(model, "gpt-5") || strings.HasPrefix(model, "gpt-6") {
		payload["max_completion_tokens"] = reasoningOutputLimit
	} else {
		payload["max_tokens"] = textOutputLimit
	}
	data, _ := json.Marshal(payload)
	body, err := post(ctx, client, cfg.endpoint, "application/json", bytes.NewReader(data), map[string]string{
		"Authorization": "Bearer " + cfg.APIKey, "Accept": "application/json",
	})
	if err != nil {
		return "", "", err
	}
	defer body.Close()
	var completion struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Error json.RawMessage `json:"error"`
		Usage *struct {
			Total int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	data, err = readBounded(body, maxResponse)
	if err != nil || json.Unmarshal(data, &completion) != nil || len(completion.Choices) == 0 ||
		(len(completion.Error) != 0 && string(completion.Error) != "null") {
		return "", "", errors.New("custom provider returned an invalid chat completion")
	}
	choice := completion.Choices[0]
	if choice.FinishReason != "stop" || strings.TrimSpace(choice.Message.Content) == "" {
		return "", "", errors.New("custom provider returned no completed text reply")
	}
	tokens := ""
	if completion.Usage != nil {
		tokens = FormatInt(completion.Usage.Total)
	}
	return choice.Message.Content, tokens, nil
}
