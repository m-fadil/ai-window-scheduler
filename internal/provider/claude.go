package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

const (
	claudeURL      = "https://api.anthropic.com/v1/messages"
	claudeTokenURL = "https://api.anthropic.com/v1/oauth/token"
	claudeClientID = "9d1c250a-e61b-44d9-88ed-5944d1962f5e"
)

var errClaudeReimport = errors.New("Anthropic rejected the refresh token; reauthenticate and run awsched account credentials replace")

var claudeSpec = &Spec{Name: "claude", DefaultModel: "claude-haiku-4-5", credentialFilename: ".credentials.json"}

type claudeAuth struct {
	APIKey           string `json:"api_key"`
	AnthropicKey     string `json:"ANTHROPIC_API_KEY"`
	ReimportRequired bool   `json:"_awsched_reimport_required"`
	OAuth            struct {
		Access    string   `json:"accessToken"`
		Refresh   string   `json:"refreshToken"`
		ExpiresAt int64    `json:"expiresAt"`
		Scopes    []string `json:"scopes"`
	} `json:"claudeAiOauth"`
}

func parseClaudeAuth(raw json.RawMessage) (claudeAuth, error) {
	var a claudeAuth
	if json.Unmarshal(raw, &a) != nil {
		return a, errors.New("invalid Claude credential fields")
	}
	if a.APIKey == "" {
		a.APIKey = a.AnthropicKey
	}
	if a.APIKey != "" {
		if !strings.HasPrefix(a.APIKey, "sk-ant-api") || !validHeaderCredential(a.APIKey) {
			return a, errors.New("invalid Claude Console API key")
		}
		return a, nil
	}
	if a.ReimportRequired {
		return a, errClaudeReimport
	}
	o := &a.OAuth
	if !strings.HasPrefix(o.Access, "sk-ant-oat") || !validHeaderCredential(o.Access) ||
		!strings.HasPrefix(o.Refresh, "sk-ant-ort") || !validHeaderCredential(o.Refresh) || o.ExpiresAt <= 0 {
		return a, errors.New("provide a Claude Console API key or Claude Code claudeAiOauth with accessToken, refreshToken and expiresAt (milliseconds)")
	}
	if !slices.Contains(o.Scopes, "user:inference") {
		return a, errors.New("Claude Code OAuth requires the user:inference scope")
	}
	return a, nil
}

func (a *claudeAuth) needsRefresh() bool {
	return a.APIKey == "" && a.OAuth.ExpiresAt <= time.Now().Add(time.Minute).UnixMilli()
}

func (a *claudeAuth) refresh(ctx context.Context, client *http.Client, latest json.RawMessage) ([]byte, error) {
	var err error
	*a, err = parseClaudeAuth(latest)
	if err != nil || !a.needsRefresh() {
		return nil, err
	}
	// Reserve space before exchanging a potentially single-use refresh token.
	if len(latest) > maxCredentials-maxRefreshGrowth {
		return nil, errors.New("Claude credentials leave no room for token rotation; remove unused metadata and reimport")
	}
	var fields, nested map[string]json.RawMessage
	if json.Unmarshal(latest, &fields) != nil || json.Unmarshal(fields["claudeAiOauth"], &nested) != nil {
		return nil, errors.New("invalid stored Claude OAuth credentials")
	}
	payload, _ := json.Marshal(map[string]string{
		"grant_type": "refresh_token", "client_id": claudeClientID, "refresh_token": a.OAuth.Refresh,
	})
	body, err := postRefresh(ctx, client, claudeTokenURL, "application/json", bytes.NewReader(payload), errClaudeReimport)
	if errors.Is(err, errClaudeReimport) {
		fields["_awsched_reimport_required"] = json.RawMessage("true")
		a.ReimportRequired = true
		return json.Marshal(fields)
	}
	if err != nil {
		return nil, fmt.Errorf("Claude token refresh: %w", err)
	}
	defer body.Close()
	var result struct {
		Access    string `json:"access_token"`
		Refresh   string `json:"refresh_token"`
		ExpiresIn int64  `json:"expires_in"`
		Scope     string `json:"scope"`
	}
	data, err := readBounded(body, maxRefreshResponse)
	if err != nil || json.Unmarshal(data, &result) != nil || result.ExpiresIn <= 0 || result.ExpiresIn > 365*24*60*60 ||
		!strings.HasPrefix(result.Access, "sk-ant-oat") || !validHeaderCredential(result.Access) ||
		(result.Refresh != "" && (!strings.HasPrefix(result.Refresh, "sk-ant-ort") || !validHeaderCredential(result.Refresh))) {
		return nil, errors.New("invalid Claude token refresh response")
	}
	a.OAuth.Access = result.Access
	nested["accessToken"], _ = json.Marshal(result.Access)
	nested["expiresAt"], _ = json.Marshal(time.Now().UnixMilli() + result.ExpiresIn*1000)
	if result.Refresh != "" {
		nested["refreshToken"], _ = json.Marshal(result.Refresh)
	}
	if result.Scope != "" {
		a.OAuth.Scopes = strings.Fields(result.Scope)
		nested["scopes"], _ = json.Marshal(a.OAuth.Scopes)
	}
	fields["claudeAiOauth"], _ = json.Marshal(nested)
	return json.Marshal(fields)
}

func runClaude(ctx context.Context, client *http.Client, dir, id string, raw json.RawMessage, p Params) (string, string, error) {
	a, err := parseClaudeAuth(raw)
	if err != nil {
		return "", "", err
	}
	if !p.NoRefresh && a.needsRefresh() {
		err = updateCredential(ctx, dir, id, claudeSpec.Name, func(latest json.RawMessage) ([]byte, error) {
			return a.refresh(ctx, client, latest)
		})
		if err != nil {
			return "", "", err
		}
		if a.ReimportRequired {
			return "", "", errClaudeReimport
		}
	}
	headers := map[string]string{"anthropic-version": "2023-06-01"}
	if a.APIKey != "" {
		headers["x-api-key"] = a.APIKey
	} else {
		if !slices.Contains(a.OAuth.Scopes, "user:inference") {
			return "", "", errors.New("refreshed Claude token no longer permits inference")
		}
		headers["Authorization"] = "Bearer " + a.OAuth.Access
		headers["anthropic-beta"] = "oauth-2025-04-20"
	}
	model := p.Model
	if model == "haiku" {
		model = claudeSpec.DefaultModel
	}
	data, _ := json.Marshal(map[string]any{
		"model": model, "max_tokens": textOutputLimit,
		"messages": []map[string]string{{"role": "user", "content": p.Prompt}},
	})
	body, err := post(ctx, client, claudeURL, "application/json", bytes.NewReader(data), headers)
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
