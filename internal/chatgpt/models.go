package chatgpt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

type Model struct {
	ID             string `json:"slug"`
	Name           string `json:"display_name"`
	Visibility     string `json:"visibility"`
	SupportedInAPI *bool  `json:"supported_in_api,omitempty"`
	ContextWindow  int64  `json:"context_window"`
}

// CheckAccount validates a saved sign-in without changing the selected account
// or using inference tokens. Expired access tokens are refreshed as needed.
func (c *Client) CheckAccount(ctx context.Context, id string) error {
	if id == "" {
		return errors.New("ChatGPT account ID is required")
	}
	account := *c
	account.accountID = id
	_, err := account.Models(ctx)
	return err
}

func (c *Client) Models(ctx context.Context) ([]Model, error) {
	token, err := c.AccessToken(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "GET", c.BaseURL()+"/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, errors.New("could not load ChatGPT models")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, ResponseError(resp.StatusCode, "")
	}
	var catalog struct {
		Models []Model `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&catalog); err != nil {
		return nil, errors.New("invalid ChatGPT model catalog")
	}
	var models []Model
	seen := map[string]bool{}
	for _, model := range catalog.Models {
		model.ID = strings.TrimSpace(model.ID)
		model.Name = strings.TrimSpace(model.Name)
		if model.Visibility != "list" || model.ID == "" || seen[model.ID] {
			continue
		}
		if model.SupportedInAPI != nil && !*model.SupportedInAPI {
			continue
		}
		seen[model.ID] = true
		models = append(models, model)
	}
	if len(models) == 0 {
		return nil, errors.New("ChatGPT returned no available models for this account")
	}
	return models, nil
}

// CheckConnection probes the requested registration without changing the selected
// account. Models uses no inference tokens and refreshes expiring tokens first.
func (c *Client) CheckConnection(ctx context.Context, accountID string) error {
	pinned := *c
	pinned.accountID = accountID
	_, err := pinned.Models(ctx)
	return err
}

// ResponseError keeps credentials and arbitrary server response bodies out of logs.
func ResponseError(status int, code string) error {
	switch code {
	case "subscription_sharing_usage_limit_exceeded", "subscription_sharing_usage_unavailable":
		return errors.New("ChatGPT plan usage is unavailable or its limit was reached. Manage usage at " + UsageURL + " or switch with `pearl provider openrouter`")
	}
	switch status {
	case 401:
		return signInRequired("ChatGPT session was rejected; run `pearl auth login chatgpt`")
	case 403:
		return signInRequired("ChatGPT plan access was denied; check account permissions or sign in again")
	case 429:
		return errors.New("ChatGPT usage limit reached; retry later or manage usage at " + UsageURL)
	default:
		detail := ""
		if status > 0 {
			detail = fmt.Sprintf("HTTP %d", status)
		}
		if len(code) <= 128 && code != "" && strings.IndexFunc(code, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.')
		}) < 0 {
			if detail != "" {
				detail += ", "
			}
			detail += "code=" + code
		}
		if detail != "" {
			return fmt.Errorf("ChatGPT request failed (%s); retry or check account access", detail)
		}
		return errors.New("ChatGPT request failed; retry or check account access")
	}
}
