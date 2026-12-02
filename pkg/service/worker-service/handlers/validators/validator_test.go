package validators

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"project-phoenix/v2/internal/model"
)

func TestExecuteRequestWithRetryResetsRequestBody(t *testing.T) {
	var calls int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()

		if string(body) != `{"ping":true}` {
			t.Fatalf("body = %q, want request payload", body)
		}

		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	req, err := http.NewRequest("POST", server.URL, strings.NewReader(`{"ping":true}`))
	if err != nil {
		t.Fatal(err)
	}

	status, err := NewBaseValidator(false).ExecuteRequestWithRetry(req, "test")
	if err != nil {
		t.Fatal(err)
	}

	if status != model.StatusValid {
		t.Fatalf("status = %q, want %q", status, model.StatusValid)
	}

	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("calls = %d, want 2", got)
	}
}

func TestExecuteRequestWithRetryRetriesTransportTimeout(t *testing.T) {
	var calls int32
	validator := NewBaseValidator(false)
	validator.HTTPClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		if atomic.AddInt32(&calls, 1) == 1 {
			return nil, &url.Error{
				Op:  "Post",
				URL: "https://generativelanguage.googleapis.com/v1beta/models/test:generateContent?key=secret",
				Err: context.DeadlineExceeded,
			}
		}

		return nil, &url.Error{
			Op:  "Post",
			URL: "https://generativelanguage.googleapis.com/v1beta/models/test:generateContent?key=secret",
			Err: context.DeadlineExceeded,
		}
	})

	req, err := http.NewRequest("POST", "https://example.com", strings.NewReader(`{"ping":true}`))
	if err != nil {
		t.Fatal(err)
	}

	status, err := validator.ExecuteRequestWithRetry(req, "test")
	if err == nil {
		t.Fatal("expected error")
	}
	if status != model.StatusError {
		t.Fatalf("status = %q, want %q", status, model.StatusError)
	}
	if got := atomic.LoadInt32(&calls); got != 4 {
		t.Fatalf("calls = %d, want 4", got)
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatalf("error leaked key: %v", err)
	}
	if !strings.Contains(err.Error(), "%5BREDACTED%5D") {
		t.Fatalf("error = %q, want redacted key", err)
	}
}

func TestExecuteRequestWithRetryRetriesHTTP2GoAway(t *testing.T) {
	var calls int32
	validator := NewBaseValidator(false)
	validator.HTTPClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		if atomic.AddInt32(&calls, 1) == 1 {
			return nil, &url.Error{
				Op:  "Post",
				URL: "https://api.mistral.ai/v1/chat/completions",
				Err: errors.New("http2: server sent GOAWAY and closed the connection; LastStreamID=1779, ErrCode=ENHANCE_YOUR_CALM, debug=\"\""),
			}
		}

		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader("{}")),
		}, nil
	})

	req, err := http.NewRequest("POST", "https://api.mistral.ai/v1/chat/completions", strings.NewReader(`{"ping":true}`))
	if err != nil {
		t.Fatal(err)
	}

	status, err := validator.ExecuteRequestWithRetry(req, "test")
	if err != nil {
		t.Fatal(err)
	}
	if status != model.StatusValid {
		t.Fatalf("status = %q, want %q", status, model.StatusValid)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("calls = %d, want 2", got)
	}
}

func TestZAIValidatorUsesLongerTimeout(t *testing.T) {
	if got := NewZAIValidator(false).HTTPClient.Timeout; got != 50*time.Second {
		t.Fatalf("timeout = %v, want 50s", got)
	}
}

func TestZAIValidatorAllowsHTTP2(t *testing.T) {
	transport, ok := NewZAIValidator(false).HTTPClient.Transport.(*http.Transport)
	if !ok {
		t.Fatal("expected HTTP transport")
	}
	if !transport.ForceAttemptHTTP2 {
		t.Fatal("expected ZAI validator to allow HTTP/2")
	}
}

func TestMistralValidatorDisablesHTTP2(t *testing.T) {
	validator := NewOpenAICompatibleValidator(model.ProviderMistral, "https://api.mistral.ai/v1/chat/completions", "mistral-large-latest", "max_tokens", false)
	transport, ok := validator.HTTPClient.Transport.(*http.Transport)
	if !ok {
		t.Fatal("expected HTTP transport")
	}
	if transport.ForceAttemptHTTP2 {
		t.Fatal("expected Mistral validator to disable HTTP/2")
	}
	if transport.TLSNextProto == nil {
		t.Fatal("expected Mistral validator to disable HTTP/2 via TLSNextProto")
	}
	if transport.TLSClientConfig == nil {
		t.Fatal("expected Mistral validator to configure TLS ALPN")
	}
	if got := transport.TLSClientConfig.NextProtos; len(got) != 1 || got[0] != "http/1.1" {
		t.Fatalf("TLS ALPN protocols = %v, want [http/1.1]", got)
	}
}

func TestXAIValidatorUsesLatestGrokModel(t *testing.T) {
	validator := NewXAIValidator(false)
	validator.HTTPClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost {
			t.Fatalf("method = %q, want POST", req.Method)
		}
		if req.URL.String() != "https://api.x.ai/v1/chat/completions" {
			t.Fatalf("URL = %q, want xAI chat completions endpoint", req.URL.String())
		}
		if got := req.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Fatalf("Authorization = %q, want bearer token", got)
		}

		var payload map[string]interface{}
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		if got := payload["model"]; got != "grok-4.7" {
			t.Fatalf("model = %v, want grok-4.7", got)
		}
		if got := payload["max_tokens"]; got != float64(1) {
			t.Fatalf("max_tokens = %v, want 1", got)
		}

		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader(`{"id":"test"}`)),
		}, nil
	})

	status, _, err := validator.Validate("  test-key  ", "test")
	if err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	if status != model.StatusValid {
		t.Fatalf("status = %q, want %q", status, model.StatusValid)
	}
}

func TestDeepSeekValidatorUsesCurrentModelAlias(t *testing.T) {
	validator := NewDeepSeekValidator(false)
	validator.HTTPClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var payload map[string]interface{}
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		if got := payload["model"]; got != "deepseek-flash" {
			t.Fatalf("model = %v, want deepseek-flash", got)
		}

		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader(`{"id":"test"}`)),
		}, nil
	})

	status, _, err := validator.Validate("test-key", "test")
	if err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	if status != model.StatusValid {
		t.Fatalf("status = %q, want %q", status, model.StatusValid)
	}
}

func TestZAIValidatorUsesLatestGLMModel(t *testing.T) {
	validator := NewZAIValidator(false)
	validator.HTTPClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var payload map[string]interface{}
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		if got := payload["model"]; got != "glm-5.3" {
			t.Fatalf("model = %v, want glm-5.3", got)
		}

		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader(`{"id":"test"}`)),
		}, nil
	})

	status, _, err := validator.Validate("test-key", "test")
	if err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	if status != model.StatusValid {
		t.Fatalf("status = %q, want %q", status, model.StatusValid)
	}
}

func TestMoonshotValidatorUsesLatestKimiRequest(t *testing.T) {
	validator := NewMoonshotValidator(false)
	validator.HTTPClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != "https://api.moonshot.ai/v1/chat/completions" {
			t.Fatalf("unexpected endpoint: %s", req.URL)
		}
		var payload map[string]interface{}
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if payload["model"] != "kimi-k3.1-pro" || payload["max_completion_tokens"] != float64(1) || payload["reasoning_effort"] != "low" {
			t.Fatalf("unexpected Kimi validation payload: %v", payload)
		}
		for _, field := range []string{"temperature", "top_p", "max_tokens", "thinking"} {
			if _, exists := payload[field]; exists {
				t.Fatalf("unexpected parameter %s for Kimi K3.1 Pro", field)
			}
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader(`{"id":"test"}`)),
		}, nil
	})
	status, _, err := validator.Validate("test-key", "test")
	if err != nil || status != model.StatusValid {
		t.Fatalf("Validate() = %q, %v; want valid", status, err)
	}
}

func TestFactoryRegistersNewCodingProviders(t *testing.T) {
	factory := NewValidatorFactory(false)
	for _, provider := range []string{
		model.ProviderMiniMax,
		model.ProviderTencent,
		model.ProviderStepFun,
		model.ProviderQwen,
		model.ProviderMistral,
		model.ProviderBytePlus,
	} {
		if _, err := factory.GetValidator(provider); err != nil {
			t.Fatalf("provider %s is not registered: %v", provider, err)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestDetermineStatusFromResponse(t *testing.T) {
	for _, tc := range []struct {
		code int
		want string
	}{
		{200, model.StatusValid}, {401, model.StatusInvalid},
		{400, model.StatusError}, {403, model.StatusError}, {429, model.StatusError}, {500, model.StatusError},
	} {
		got := NewBaseValidator(false).DetermineStatusFromResponse(&http.Response{StatusCode: tc.code})
		if got != tc.want {
			t.Errorf("HTTP %d: got %s, want %s", tc.code, got, tc.want)
		}
	}
}
