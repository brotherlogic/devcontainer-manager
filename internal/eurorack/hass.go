package eurorack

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

const (
	// DefaultHASSRequestTimeout is the default HTTP timeout for Home Assistant requests.
	DefaultHASSRequestTimeout = 15 * time.Second

	maxErrorBodyBytes = 512
)

// PowerController controls power state for the physical Eurorack smart switch.
type PowerController interface {
	TurnOn(ctx context.Context) error
	TurnOff(ctx context.Context) error
}

// HASSConfig configures the Home Assistant REST API client.
type HASSConfig struct {
	BaseURL        string
	Token          string
	EntityID       string
	RequestTimeout time.Duration
}

// Validate checks that required Home Assistant configuration fields are present and valid.
// Returned errors never include Token.
func (c HASSConfig) Validate() error {
	baseURL := strings.TrimSpace(c.BaseURL)
	token := strings.TrimSpace(c.Token)
	entityID := strings.TrimSpace(c.EntityID)

	var missing []string
	if baseURL == "" {
		missing = append(missing, "BaseURL")
	}
	if token == "" {
		missing = append(missing, "Token")
	}
	if entityID == "" {
		missing = append(missing, "EntityID")
	}
	if len(missing) > 0 {
		return fmt.Errorf("home assistant config missing required fields: %s", strings.Join(missing, ", "))
	}

	parsed, err := url.Parse(baseURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("home assistant config invalid BaseURL: must be an http or https URL with host")
	}

	return nil
}

// String formats HASSConfig with Token redacted.
func (c HASSConfig) String() string {
	tokenDisplay := ""
	if strings.TrimSpace(c.Token) != "" {
		tokenDisplay = "[REDACTED]"
	}
	return fmt.Sprintf("HASSConfig{BaseURL: %q, Token: %q, EntityID: %q, RequestTimeout: %s}",
		c.BaseURL, tokenDisplay, c.EntityID, c.RequestTimeout)
}

// HASSClient implements PowerController using the Home Assistant REST API.
type HASSClient struct {
	cfg        HASSConfig
	httpClient *http.Client
}

var _ PowerController = (*HASSClient)(nil)

// NewHASSClient constructs a HASSClient with normalized configuration and a bounded HTTP timeout.
// Configuration validation is performed on TurnOn/TurnOff so callers can construct the client at
// startup and surface clear errors only when Eurorack power control is invoked.
func NewHASSClient(cfg HASSConfig) *HASSClient {
	normalized := HASSConfig{
		BaseURL:        strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
		Token:          strings.TrimSpace(cfg.Token),
		EntityID:       strings.TrimSpace(cfg.EntityID),
		RequestTimeout: cfg.RequestTimeout,
	}
	if normalized.RequestTimeout <= 0 {
		normalized.RequestTimeout = DefaultHASSRequestTimeout
	}

	return &HASSClient{
		cfg: normalized,
		httpClient: &http.Client{
			Timeout: normalized.RequestTimeout,
		},
	}
}

// TurnOn switches the configured Eurorack entity on. It succeeds idempotently if already on.
func (c *HASSClient) TurnOn(ctx context.Context) error {
	return c.callService(ctx, "turn_on")
}

// TurnOff switches the configured Eurorack entity off.
func (c *HASSClient) TurnOff(ctx context.Context) error {
	return c.callService(ctx, "turn_off")
}

type hassServicePayload struct {
	EntityID string `json:"entity_id"`
}

func (c *HASSClient) callService(ctx context.Context, service string) error {
	if c == nil {
		return errors.New("home assistant client is nil")
	}
	if err := c.cfg.Validate(); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	client := c.httpClient
	if client == nil {
		timeout := c.cfg.RequestTimeout
		if timeout <= 0 {
			timeout = DefaultHASSRequestTimeout
		}
		client = &http.Client{Timeout: timeout}
	}

	payload, err := json.Marshal(hassServicePayload{EntityID: c.cfg.EntityID})
	if err != nil {
		return fmt.Errorf("marshaling home assistant payload: %s", redactToken(err.Error(), c.cfg.Token))
	}

	baseURL := strings.TrimRight(strings.TrimSpace(c.cfg.BaseURL), "/")
	endpoint := baseURL + "/api/services/switch/" + service

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("building home assistant %s request: %s", service, redactToken(err.Error(), c.cfg.Token))
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		rawErr := err.Error()
		redacted := redactToken(rawErr, c.cfg.Token)
		if redacted != rawErr {
			return fmt.Errorf("home assistant %s request failed: %s", service, redacted)
		}
		return fmt.Errorf("home assistant %s request failed: %w", service, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil
	}

	bodyBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes+1))
	truncated := len(bodyBytes) > maxErrorBodyBytes
	if truncated {
		bodyBytes = bodyBytes[:maxErrorBodyBytes]
	}

	bodyStr := strings.TrimSpace(redactToken(string(bodyBytes), c.cfg.Token))
	if truncated {
		bodyStr += "..."
	}
	if readErr != nil && bodyStr == "" {
		return fmt.Errorf("home assistant %s failed with status %d (failed reading response body: %s)",
			service, resp.StatusCode, redactToken(readErr.Error(), c.cfg.Token))
	}
	if bodyStr == "" {
		return fmt.Errorf("home assistant %s failed with status %d", service, resp.StatusCode)
	}
	return fmt.Errorf("home assistant %s failed with status %d: %s", service, resp.StatusCode, bodyStr)
}

func redactToken(s, token string) string {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" || s == "" {
		return s
	}
	return strings.ReplaceAll(s, trimmed, "[REDACTED]")
}
