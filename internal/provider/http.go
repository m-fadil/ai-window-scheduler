package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"unicode"
)

const (
	maxResponse     = 1 << 20
	textOutputLimit = 256
	// Responses and reasoning chat models count hidden reasoning against the cap.
	reasoningOutputLimit = 1024
)

func validHeaderCredential(value string) bool {
	for _, r := range value {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return value != ""
}

// NewHTTPClient prevents forwarding provider secrets on redirects.
func NewHTTPClient() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

// CredentialProblem checks local credential availability without spending quota.
func CredentialProblem(dataDir, id string, spec *Spec) string {
	_, problem := InspectCredentials(dataDir, id, spec)
	return problem
}

// InspectCredentials also returns the model when it is stored in the credential file.
func InspectCredentials(dataDir, id string, spec *Spec) (model, problem string) {
	raw, err := readCredential(dataDir, id, spec.Name)
	if err != nil {
		return "", err.Error()
	}
	if spec.Name == customSpec.Name {
		cfg, err := parseCustom(raw)
		if err != nil {
			return "", err.Error()
		}
		return cfg.Model, ""
	}
	if err := validateOperationalCredentials(spec.Name, raw); err != nil {
		return "", err.Error()
	}
	return "", ""
}

// RunNative sends at most one inference request. Any refresh is stored durably
// before inference, and provider error bodies are not logged.
func RunNative(ctx context.Context, client *http.Client, dir, id, name string, p Params) (reply, tokens string, err error) {
	defer func() {
		if err != nil && ctx.Err() != nil {
			err = ctx.Err()
		}
	}()
	raw, err := readCredential(dir, id, name)
	if err != nil {
		return "", "", err
	}
	switch name {
	case "codex":
		return runCodex(ctx, client, dir, id, raw, p)
	case "claude":
		return runClaude(ctx, client, dir, id, raw, p)
	case "custom":
		return runCustom(ctx, client, raw, p.Prompt)
	default:
		return "", "", errors.New("unknown credential provider")
	}
}

func post(ctx context.Context, client *http.Client, endpoint, contentType string, input io.Reader, headers map[string]string) (io.ReadCloser, error) {
	res, err := sendPost(ctx, client, endpoint, contentType, input, headers)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, fmt.Errorf("provider returned HTTP %d", res.StatusCode)
	}
	return res.Body, nil
}

func sendPost(ctx context.Context, client *http.Client, endpoint, contentType string, input io.Reader, headers map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, input)
	if err != nil {
		return nil, errors.New("cannot create provider request")
	}
	req.Header.Set("Content-Type", contentType)
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("provider request transport failed")
	}
	return res, nil
}
