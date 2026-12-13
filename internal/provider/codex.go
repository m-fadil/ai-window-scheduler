package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	codexTokenURL      = "https://auth.openai.com/oauth/token"
	codexClientID      = "app_EMoamEEZ73f0CkXaXp7hrann"
	openAIResource     = "https://api.openai.com/v1"
	openAITokenURL     = "https://auth.openai.com/api/accounts/oauth/token"
	chatGPTScope       = "chatgpt.tokens.use.direct"
	maxRefreshResponse = 32 << 10
	// Allow for JSON escaping, scope splitting and added metadata.
	maxRefreshGrowth = 8*maxRefreshResponse + 1024
)

var codexSpec = &Spec{Name: "codex", DefaultModel: "gpt-6.2-sol", credentialFilename: "auth.json"}

var errCodexReimport = errors.New("OpenAI rejected the refresh token; reauthenticate and run awsched account credentials replace")

type codexAuth struct {
	APIKey           string      `json:"api_key"`
	OpenAIKey        string      `json:"OPENAI_API_KEY"`
	ClientID         string      `json:"client_id"`
	AccessToken      string      `json:"access_token"`
	RefreshToken     string      `json:"refresh_token"`
	ExpiresIn        int64       `json:"expires_in"`
	SavedAt          time.Time   `json:"saved_at"`
	Scopes           []string    `json:"scopes"`
	AuthMode         string      `json:"auth_mode"`
	LastRefresh      string      `json:"last_refresh"`
	Codex            codexTokens `json:"tokens"`
	ReimportRequired bool        `json:"_awsched_reimport_required"`
}

func (a codexAuth) expiresSoon(now time.Time) bool {
	if a.Codex.AccountID != "" {
		return a.Codex.expiresSoon(a.LastRefresh, now)
	}
	return !a.SavedAt.Add(time.Duration(a.ExpiresIn) * time.Second).After(now.Add(time.Minute))
}

// Other providers also issue sk- keys. Never send those to OpenAI.
func validOpenAIToken(token string) bool {
	return !strings.HasPrefix(token, "sk-ant-") && !strings.HasPrefix(token, "sk-or-") &&
		!strings.HasPrefix(token, "sk-kimi-") && validHeaderCredential(token)
}

func parseCodexAuth(raw json.RawMessage) (codexAuth, error) {
	var a codexAuth
	if json.Unmarshal(raw, &a) != nil {
		return a, errors.New("invalid native provider credential fields")
	}
	if a.ReimportRequired {
		return a, errCodexReimport
	}
	if a.AuthMode == "chatgpt" || (a.AuthMode == "" && a.Codex.AccessToken != "") {
		if !validOpenAIToken(a.Codex.AccessToken) || a.Codex.RefreshToken == "" || !validHeaderCredential(a.Codex.AccountID) {
			return a, errors.New("Codex auth.json needs tokens.access_token, tokens.refresh_token and tokens.account_id")
		}
		a.APIKey = ""
		return a, nil
	}
	if a.APIKey == "" {
		a.APIKey = a.OpenAIKey
	}
	if a.APIKey != "" {
		if !strings.HasPrefix(a.APIKey, "sk-") || !validOpenAIToken(a.APIKey) {
			return a, errors.New("invalid OpenAI API key")
		}
		return a, nil
	}
	if !strings.HasPrefix(a.ClientID, "oaiapp_") || !validOpenAIToken(a.AccessToken) || a.RefreshToken == "" ||
		a.SavedAt.IsZero() || a.ExpiresIn <= 0 || a.ExpiresIn > 365*24*60*60 || !slices.Contains(a.Scopes, chatGPTScope) {
		return a, errors.New("OpenAI needs a Codex auth.json, API key or Sign in with ChatGPT plan-use grant")
	}
	// Only the validated top-level grant can supply headers for this mode.
	a.Codex = codexTokens{}
	return a, nil
}

func runCodex(ctx context.Context, client *http.Client, dir, id string, raw json.RawMessage, p Params) (string, string, error) {
	a, err := parseCodexAuth(raw)
	if err != nil {
		return "", "", err
	}
	if !p.NoRefresh && a.APIKey == "" && a.expiresSoon(time.Now()) {
		refreshRejected := false
		if err := updateCredential(ctx, dir, id, codexSpec.Name, func(latest json.RawMessage) ([]byte, error) {
			var err error
			a, err = parseCodexAuth(latest)
			if err != nil || a.APIKey != "" || !a.expiresSoon(time.Now()) {
				return nil, err
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(latest, &fields); err != nil {
				return nil, errors.New("invalid stored OAuth credentials")
			}
			compact, err := json.Marshal(fields)
			if err != nil {
				return nil, err
			}
			if len(compact) > maxCredentials-maxRefreshGrowth {
				return nil, errors.New("Codex credentials leave no room for token rotation; remove unused metadata and reimport")
			}
			if a.Codex.AccountID != "" {
				a.Codex, err = refreshCodex(ctx, client, fields, a.Codex)
			} else {
				a, err = refreshChatGPT(ctx, client, fields, a)
			}
			if errors.Is(err, errCodexReimport) {
				fields["_awsched_reimport_required"] = json.RawMessage("true")
				refreshRejected, err = true, nil
			}
			if err != nil {
				return nil, err
			}
			return json.Marshal(fields)
		}); err != nil {
			return "", "", err
		}
		if refreshRejected {
			return "", "", errCodexReimport
		}
	}
	if a.APIKey != "" {
		return runOpenAI(ctx, client, a.APIKey, "", p)
	}
	if a.Codex.AccountID != "" {
		return runOpenAI(ctx, client, a.Codex.AccessToken, a.Codex.AccountID, p)
	}
	if !slices.Contains(a.Scopes, chatGPTScope) {
		return "", "", errors.New("refreshed token no longer permits ChatGPT plan usage")
	}
	return runOpenAI(ctx, client, a.AccessToken, "", p)
}

type codexTokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	AccountID    string `json:"account_id"`
}

func (t codexTokens) expiresSoon(lastRefresh string, now time.Time) bool {
	// The JWT expiry is advisory only; the provider authenticates the token.
	if _, rest, ok := strings.Cut(t.AccessToken, "."); ok {
		payload, _, _ := strings.Cut(rest, ".")
		if raw, err := base64.RawURLEncoding.DecodeString(payload); err == nil {
			var claims struct {
				Exp int64 `json:"exp"`
			}
			if json.Unmarshal(raw, &claims) == nil && claims.Exp > 0 {
				return !time.Unix(claims.Exp, 0).After(now.Add(time.Minute))
			}
		}
	}
	last, err := time.Parse(time.RFC3339Nano, lastRefresh)
	return err != nil || !last.Add(7*24*time.Hour).After(now)
}

func refreshCodex(ctx context.Context, client *http.Client, raw map[string]json.RawMessage, tokens codexTokens) (codexTokens, error) {
	var nested map[string]json.RawMessage
	if json.Unmarshal(raw["tokens"], &nested) != nil || nested == nil {
		return tokens, errors.New("invalid stored Codex credentials")
	}
	payload, _ := json.Marshal(map[string]string{
		"grant_type": "refresh_token", "client_id": codexClientID, "refresh_token": tokens.RefreshToken,
	})
	body, err := postRefresh(ctx, client, codexTokenURL, "application/json", bytes.NewReader(payload), errCodexReimport)
	if err != nil {
		return tokens, fmt.Errorf("Codex token refresh: %w", err)
	}
	defer body.Close()
	var result struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
	}
	data, err := readBounded(body, maxRefreshResponse)
	if err != nil || json.Unmarshal(data, &result) != nil || !validOpenAIToken(result.AccessToken) {
		return tokens, errors.New("invalid Codex token refresh response")
	}
	tokens.AccessToken = result.AccessToken
	nested["access_token"], _ = json.Marshal(result.AccessToken)
	if result.RefreshToken != "" {
		tokens.RefreshToken = result.RefreshToken
		nested["refresh_token"], _ = json.Marshal(result.RefreshToken)
	}
	if result.IDToken != "" {
		nested["id_token"], _ = json.Marshal(result.IDToken)
	}
	raw["tokens"], _ = json.Marshal(nested)
	raw["last_refresh"], _ = json.Marshal(time.Now().UTC())
	return tokens, nil
}

func refreshChatGPT(ctx context.Context, client *http.Client, raw map[string]json.RawMessage, a codexAuth) (codexAuth, error) {
	values := url.Values{
		"grant_type": {"refresh_token"}, "client_id": {a.ClientID},
		"refresh_token": {a.RefreshToken}, "resource": {openAIResource},
	}
	body, err := postRefresh(ctx, client, openAITokenURL, "application/x-www-form-urlencoded", strings.NewReader(values.Encode()), errCodexReimport)
	if err != nil {
		return a, fmt.Errorf("ChatGPT token refresh: %w", err)
	}
	defer body.Close()
	var result struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		Scope        string `json:"scope"`
	}
	data, err := readBounded(body, maxRefreshResponse)
	if err != nil || json.Unmarshal(data, &result) != nil || !validOpenAIToken(result.AccessToken) || result.ExpiresIn <= 0 || result.ExpiresIn > 365*24*60*60 {
		return a, errors.New("invalid ChatGPT token refresh response")
	}
	a.AccessToken, a.ExpiresIn, a.SavedAt = result.AccessToken, result.ExpiresIn, time.Now().UTC()
	if result.RefreshToken != "" {
		a.RefreshToken = result.RefreshToken
	}
	if result.Scope != "" {
		a.Scopes = strings.Fields(result.Scope)
	}
	for field, value := range map[string]any{"access_token": a.AccessToken, "refresh_token": a.RefreshToken,
		"expires_in": a.ExpiresIn, "saved_at": a.SavedAt, "scopes": a.Scopes} {
		raw[field], _ = json.Marshal(value)
	}
	return a, nil
}

func postRefresh(ctx context.Context, client *http.Client, endpoint, contentType string, input io.Reader, rejected error) (io.ReadCloser, error) {
	res, err := sendPost(ctx, client, endpoint, contentType, input, nil)
	if err != nil {
		return nil, err
	}
	if res.StatusCode == http.StatusOK {
		return res.Body, nil
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusBadRequest || res.StatusCode == http.StatusUnauthorized {
		var failure struct {
			Error json.RawMessage `json:"error"`
		}
		if data, err := readBounded(res.Body, maxRefreshResponse); err == nil && json.Unmarshal(data, &failure) == nil {
			var code string
			if json.Unmarshal(failure.Error, &code) != nil {
				var detail struct{ Code string }
				_ = json.Unmarshal(failure.Error, &detail)
				code = detail.Code
			}
			switch code {
			case "invalid_grant", "invalid_refresh_token", "token_expired", "refresh_token_expired", "refresh_token_invalidated", "refresh_token_reused":
				return nil, rejected
			}
		}
	}
	return nil, fmt.Errorf("provider returned HTTP %d", res.StatusCode)
}

func runOpenAI(ctx context.Context, client *http.Client, token, accountID string, p Params) (string, string, error) {
	payload := map[string]any{
		"model": p.Model, "store": false, "stream": true,
		"input": []map[string]any{{"type": "message", "role": "user",
			"content": []map[string]string{{"type": "input_text", "text": p.Prompt}}}},
	}
	if p.Effort != "" && p.Effort != "off" {
		payload["reasoning"] = map[string]string{"effort": p.Effort}
	}
	endpoint := openAIResource + "/responses"
	headers := map[string]string{"Authorization": "Bearer " + token, "Accept": "text/event-stream"}
	if accountID != "" {
		endpoint = "https://chatgpt.com/backend-api/codex/responses"
		headers["ChatGPT-Account-ID"] = accountID
		payload["instructions"] = "Respond to the user's request. No tools are provided."
	} else {
		// The private Codex backend rejects max_output_tokens.
		payload["max_output_tokens"] = reasoningOutputLimit
	}
	data, _ := json.Marshal(payload)
	body, err := post(ctx, client, endpoint, "application/json", bytes.NewReader(data), headers)
	if err != nil {
		return "", "", err
	}
	defer body.Close()
	return readOpenAIStream(body)
}

func readOpenAIStream(body io.Reader) (string, string, error) {
	scanner := bufio.NewScanner(io.LimitReader(body, maxResponse))
	scanner.Buffer(make([]byte, 4096), maxResponse)
	var payload, reply strings.Builder
	for scanner.Scan() {
		line := scanner.Text()
		if data, ok := strings.CutPrefix(line, "data:"); ok {
			if payload.Len() > 0 {
				payload.WriteByte('\n')
			}
			payload.WriteString(strings.TrimPrefix(data, " "))
			continue
		}
		if line != "" || payload.Len() == 0 {
			continue
		}
		var event struct {
			Type     string `json:"type"`
			Delta    string `json:"delta"`
			Response struct {
				Usage struct {
					Total int64 `json:"total_tokens"`
				} `json:"usage"`
			} `json:"response"`
		}
		if payload.String() == "[DONE]" || json.Unmarshal([]byte(payload.String()), &event) != nil {
			return "", "", errors.New("invalid or incomplete OpenAI stream")
		}
		payload.Reset()
		switch event.Type {
		case "response.output_text.delta":
			reply.WriteString(event.Delta)
		case "response.failed", "response.incomplete", "error":
			return "", "", errors.New("OpenAI response failed or was incomplete")
		case "response.completed":
			if strings.TrimSpace(reply.String()) == "" {
				return "", "", errors.New("OpenAI returned no reply text")
			}
			return reply.String(), FormatInt(event.Response.Usage.Total), nil
		}
	}
	return "", "", errors.New("OpenAI stream ended without a completed response")
}
