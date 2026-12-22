package eurorack

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHASSClient_TurnOn(t *testing.T) {
	const testToken = "super-secret-ha-token-123"
	const testEntity = "switch.eurorack"

	var (
		gotMethod      string
		gotPath        string
		gotAuth        string
		gotContentType string
		gotBody        map[string]string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotContentType = r.Header.Get("Content-Type")
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading request body: %v", err)
		}
		if err := json.Unmarshal(body, &gotBody); err != nil {
			t.Errorf("unmarshaling request body %q: %v", string(body), err)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	// Include trailing slashes to verify BaseURL normalization prevents //api/...
	var ctrl PowerController = NewHASSClient(HASSConfig{
		BaseURL:  srv.URL + "///",
		Token:    testToken,
		EntityID: testEntity,
	})

	if err := ctrl.TurnOn(context.Background()); err != nil {
		t.Fatalf("TurnOn() unexpected error: %v", err)
	}

	if gotMethod != http.MethodPost {
		t.Errorf("method = %q, want %q", gotMethod, http.MethodPost)
	}
	if gotPath != "/api/services/switch/turn_on" {
		t.Errorf("path = %q, want %q", gotPath, "/api/services/switch/turn_on")
	}
	if gotAuth != "Bearer "+testToken {
		t.Errorf("Authorization header = %q, want %q", gotAuth, "Bearer "+testToken)
	}
	if gotContentType != "application/json" {
		t.Errorf("Content-Type header = %q, want %q", gotContentType, "application/json")
	}
	if gotBody["entity_id"] != testEntity {
		t.Errorf("body entity_id = %q, want %q", gotBody["entity_id"], testEntity)
	}
	if len(gotBody) != 1 {
		t.Errorf("body fields count = %d, want 1 (%v)", len(gotBody), gotBody)
	}
}

func TestHASSClient_TurnOff(t *testing.T) {
	const testToken = "super-secret-ha-token-456"
	const testEntity = "switch.eurorack"

	var (
		gotMethod      string
		gotPath        string
		gotAuth        string
		gotContentType string
		gotBody        map[string]string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotContentType = r.Header.Get("Content-Type")
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading request body: %v", err)
		}
		if err := json.Unmarshal(body, &gotBody); err != nil {
			t.Errorf("unmarshaling request body %q: %v", string(body), err)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	var ctrl PowerController = NewHASSClient(HASSConfig{
		BaseURL:  srv.URL,
		Token:    testToken,
		EntityID: testEntity,
	})

	if err := ctrl.TurnOff(context.Background()); err != nil {
		t.Fatalf("TurnOff() unexpected error: %v", err)
	}

	if gotMethod != http.MethodPost {
		t.Errorf("method = %q, want %q", gotMethod, http.MethodPost)
	}
	if gotPath != "/api/services/switch/turn_off" {
		t.Errorf("path = %q, want %q", gotPath, "/api/services/switch/turn_off")
	}
	if gotAuth != "Bearer "+testToken {
		t.Errorf("Authorization header = %q, want %q", gotAuth, "Bearer "+testToken)
	}
	if gotContentType != "application/json" {
		t.Errorf("Content-Type header = %q, want %q", gotContentType, "application/json")
	}
	if gotBody["entity_id"] != testEntity {
		t.Errorf("body entity_id = %q, want %q", gotBody["entity_id"], testEntity)
	}
	if len(gotBody) != 1 {
		t.Errorf("body fields count = %d, want 1 (%v)", len(gotBody), gotBody)
	}
}

func TestHASSClient_TurnOn_IdempotentAlreadyOn(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		// Home Assistant returns an empty JSON array when the switch is already on.
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	client := NewHASSClient(HASSConfig{
		BaseURL:  srv.URL,
		Token:    "tok-idempotent",
		EntityID: "switch.eurorack",
	})

	for i := 1; i <= 2; i++ {
		if err := client.TurnOn(context.Background()); err != nil {
			t.Fatalf("TurnOn() call %d failed: %v", i, err)
		}
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("server calls = %d, want 2", got)
	}
}

func TestHASSClient_ConfigValidation(t *testing.T) {
	var serverCalled atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverCalled.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	const secretToken = "must-never-appear-in-errors"

	tests := []struct {
		name        string
		cfg         HASSConfig
		wantContain string
	}{
		{
			name: "missing BaseURL",
			cfg: HASSConfig{
				Token:    secretToken,
				EntityID: "switch.eurorack",
			},
			wantContain: "BaseURL",
		},
		{
			name: "missing Token",
			cfg: HASSConfig{
				BaseURL:  srv.URL,
				EntityID: "switch.eurorack",
			},
			wantContain: "Token",
		},
		{
			name: "missing EntityID",
			cfg: HASSConfig{
				BaseURL: srv.URL,
				Token:   secretToken,
			},
			wantContain: "EntityID",
		},
		{
			name: "whitespace only values",
			cfg: HASSConfig{
				BaseURL:  "   ",
				Token:    "\t",
				EntityID: " \n ",
			},
			wantContain: "BaseURL",
		},
		{
			name: "invalid BaseURL missing scheme",
			cfg: HASSConfig{
				BaseURL:  "homeassistant.local:8123",
				Token:    secretToken,
				EntityID: "switch.eurorack",
			},
			wantContain: "BaseURL",
		},
		{
			name: "invalid BaseURL missing host",
			cfg: HASSConfig{
				BaseURL:  "http:///no-host",
				Token:    secretToken,
				EntityID: "switch.eurorack",
			},
			wantContain: "BaseURL",
		},
		{
			name: "invalid BaseURL unsupported scheme",
			cfg: HASSConfig{
				BaseURL:  "ftp://homeassistant.local:8123",
				Token:    secretToken,
				EntityID: "switch.eurorack",
			},
			wantContain: "BaseURL",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			serverCalled.Store(false)
			client := NewHASSClient(tc.cfg)

			for _, call := range []struct {
				op string
				fn func(context.Context) error
			}{
				{op: "TurnOn", fn: client.TurnOn},
				{op: "TurnOff", fn: client.TurnOff},
			} {
				err := call.fn(context.Background())
				if err == nil {
					t.Fatalf("%s() error = nil, want validation error containing %q", call.op, tc.wantContain)
				}
				if !strings.Contains(err.Error(), tc.wantContain) {
					t.Errorf("%s() error = %q, want substring %q", call.op, err.Error(), tc.wantContain)
				}
				if strings.Contains(err.Error(), secretToken) {
					t.Errorf("%s() error leaked token: %q", call.op, err.Error())
				}
			}

			if serverCalled.Load() {
				t.Errorf("server should not be called when config validation fails")
			}
		})
	}
}

func TestHASSClient_HTTPErrorStatusAndTruncation(t *testing.T) {
	const secretToken = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.very-secret-token"
	oversizedBody := "prefix-" + secretToken + "-" + strings.Repeat("x", 1500)

	tests := []struct {
		name       string
		statusCode int
		wantCode   string
		body       string
		checkTrunc bool
	}{
		{
			name:       "HTTP 401 unauthorized echoing token",
			statusCode: http.StatusUnauthorized,
			wantCode:   "401",
			body:       "401: Unauthorized for token " + secretToken,
			checkTrunc: false,
		},
		{
			name:       "HTTP 500 oversized body echoing token",
			statusCode: http.StatusInternalServerError,
			wantCode:   "500",
			body:       oversizedBody,
			checkTrunc: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			client := NewHASSClient(HASSConfig{
				BaseURL:  srv.URL,
				Token:    secretToken,
				EntityID: "switch.eurorack",
			})

			err := client.TurnOn(context.Background())
			if err == nil {
				t.Fatalf("TurnOn() error = nil, want error for status %d", tc.statusCode)
			}
			msg := err.Error()
			if !strings.Contains(msg, tc.wantCode) {
				t.Errorf("error = %q, want status code %q", msg, tc.wantCode)
			}
			if strings.Contains(msg, secretToken) {
				t.Errorf("error leaked token: %q", msg)
			}
			if tc.checkTrunc {
				if len(msg) >= len(oversizedBody) {
					t.Errorf("error length = %d, expected truncation below raw body length %d", len(msg), len(oversizedBody))
				}
				if !strings.Contains(msg, "...") {
					t.Errorf("expected truncation marker '...' in error: %q", msg)
				}
			}
		})
	}
}

func TestHASSClient_TimeoutAndTransportError(t *testing.T) {
	const secretToken = "timeout-secret-token-789"

	t.Run("request timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(300 * time.Millisecond):
				w.WriteHeader(http.StatusOK)
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()

		client := NewHASSClient(HASSConfig{
			BaseURL:        srv.URL,
			Token:          secretToken,
			EntityID:       "switch.eurorack",
			RequestTimeout: 50 * time.Millisecond,
		})

		err := client.TurnOn(context.Background())
		if err == nil {
			t.Fatal("TurnOn() error = nil, want timeout error")
		}
		if strings.Contains(err.Error(), secretToken) {
			t.Errorf("timeout error leaked token: %q", err.Error())
		}
	})

	t.Run("canceled context", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		client := NewHASSClient(HASSConfig{
			BaseURL:  srv.URL,
			Token:    secretToken,
			EntityID: "switch.eurorack",
		})

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := client.TurnOff(ctx)
		if err == nil {
			t.Fatal("TurnOff() error = nil, want context canceled error")
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("errors.Is(err, context.Canceled) = false, err = %v", err)
		}
		if strings.Contains(err.Error(), secretToken) {
			t.Errorf("canceled context error leaked token: %q", err.Error())
		}
	})

	t.Run("transport error on closed server", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		closedURL := srv.URL
		srv.Close()

		client := NewHASSClient(HASSConfig{
			BaseURL:  closedURL,
			Token:    secretToken,
			EntityID: "switch.eurorack",
		})

		err := client.TurnOn(context.Background())
		if err == nil {
			t.Fatal("TurnOn() error = nil, want transport error")
		}
		if strings.Contains(err.Error(), secretToken) {
			t.Errorf("transport error leaked token: %q", err.Error())
		}
	})
}

func TestHASSClient_DefaultTimeoutAndConfigStringRedaction(t *testing.T) {
	const secretToken = "config-string-secret-token"

	client := NewHASSClient(HASSConfig{
		BaseURL:  "http://homeassistant.local:8123",
		Token:    secretToken,
		EntityID: "switch.eurorack",
	})
	if client.httpClient == nil {
		t.Fatal("httpClient is nil")
	}
	if client.httpClient.Timeout != DefaultHASSRequestTimeout {
		t.Errorf("httpClient.Timeout = %v, want %v", client.httpClient.Timeout, DefaultHASSRequestTimeout)
	}
	if DefaultHASSRequestTimeout != 15*time.Second {
		t.Errorf("DefaultHASSRequestTimeout = %v, want 15s", DefaultHASSRequestTimeout)
	}

	s := client.cfg.String()
	if strings.Contains(s, secretToken) {
		t.Errorf("HASSConfig.String() leaked token: %q", s)
	}
	if !strings.Contains(s, "[REDACTED]") {
		t.Errorf("HASSConfig.String() = %q, want [REDACTED]", s)
	}

	emptyCfg := HASSConfig{BaseURL: "http://example.com", EntityID: "switch.eurorack"}
	if strings.Contains(emptyCfg.String(), "[REDACTED]") {
		t.Errorf("empty token HASSConfig.String() = %q, should not contain [REDACTED]", emptyCfg.String())
	}
}
