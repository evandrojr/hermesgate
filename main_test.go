package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newTestApp(t *testing.T, listScript, chatScript, token string) *App {
	t.Helper()
	return &App{
		hermes: &Hermes{
			Binary:       chatScript,
			Provider:     "nous",
			ModelListCmd: listScript,
		},
		token: token,
		pick:  "first",
	}
}

func TestHandleModels(t *testing.T) {
	list := writeScript(t, `printf '%s' '{"data":[{"id":"a/one:free"},{"id":"b/two"},{"id":"c/three:free"}]}'`)
	app := newTestApp(t, list, "", "")

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	app.handleModels(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp ModelListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if resp.Object != "list" {
		t.Fatalf("object = %q", resp.Object)
	}
	if len(resp.Data) != 2 || resp.Data[0].ID != "a/one:free" || resp.Data[1].ID != "c/three:free" {
		t.Fatalf("data = %+v", resp.Data)
	}
}

func TestHandleModelsUpstreamFailure(t *testing.T) {
	list := writeScript(t, `exit 1`)
	app := newTestApp(t, list, "", "")

	rec := httptest.NewRecorder()
	app.handleModels(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "upstream_error") {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestHandleModelsRejectsPost(t *testing.T) {
	app := newTestApp(t, "", "", "")
	rec := httptest.NewRecorder()
	app.handleModels(rec, httptest.NewRequest(http.MethodPost, "/v1/models", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}

func TestHandleChat(t *testing.T) {
	list := writeScript(t, `printf 'free/model:free\n'`)
	chat := writeScript(t, `echo "answer from fake"`)
	app := newTestApp(t, list, chat, "")

	body := `{"model":"auto-free","messages":[{"role":"user","content":"hello"}]}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	app.handleChat(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp ChatCompletionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if resp.Object != "chat.completion" || len(resp.Choices) != 1 {
		t.Fatalf("resp = %+v", resp)
	}
	if resp.Model != "free/model:free" {
		t.Fatalf("model = %q, want the picked free model", resp.Model)
	}
	if resp.Choices[0].Message.Content != "answer from fake" {
		t.Fatalf("content = %v", resp.Choices[0].Message.Content)
	}
}

func TestHandleChatExplicitModel(t *testing.T) {
	chat := writeScript(t, `echo "args: $*"`)
	app := newTestApp(t, "", chat, "")

	body := `{"model":"explicit/model:free","messages":[{"role":"user","content":"hello"}]}`
	rec := httptest.NewRecorder()
	app.handleChat(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Hermesgate-Model"); got != "explicit/model:free" {
		t.Fatalf("X-Hermesgate-Model = %q", got)
	}
	if !strings.Contains(rec.Body.String(), "-m explicit/model:free") {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestHandleChatStream(t *testing.T) {
	chat := writeScript(t, `echo "streamed answer"`)
	app := newTestApp(t, "", chat, "")

	body := `{"model":"m:free","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	rec := httptest.NewRecorder()
	app.handleChat(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type = %q", ct)
	}
	out := rec.Body.String()
	for _, want := range []string{`"content":"streamed answer"`, `"finish_reason":"stop"`, "data: [DONE]"} {
		if !strings.Contains(out, want) {
			t.Fatalf("stream %q missing %q", out, want)
		}
	}
}

func TestHandleChatBadRequest(t *testing.T) {
	app := newTestApp(t, "", writeScript(t, `echo x`), "")

	for name, body := range map[string]string{
		"invalid json":  `{`,
		"no messages":   `{"model":"m:free","messages":[]}`,
		"empty content": `{"model":"m:free","messages":[{"role":"user","content":""}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			app.handleChat(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body %s)", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestAuth(t *testing.T) {
	list := writeScript(t, `printf 'a:free\n'`)
	app := newTestApp(t, list, "", "sekret")
	handler := app.withAuth(app.handleModels)

	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token: status = %d, want 401", rec.Code)
	}

	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	handler(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: status = %d, want 401", rec.Code)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer sekret")
	handler(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid token: status = %d, body %s", rec.Code, rec.Body.String())
	}
}

func TestBuildPrompt(t *testing.T) {
	single := buildPrompt([]ChatMessage{{Role: "user", Content: "hello"}})
	if single != "hello" {
		t.Fatalf("single user prompt = %q", single)
	}

	multi := buildPrompt([]ChatMessage{
		{Role: "system", Content: "be brief"},
		{Role: "user", Content: "hi"},
		{Role: "assistant", Content: "hello"},
		{Role: "user", Content: "again"},
	})
	want := "System: be brief\nUser: hi\nAssistant: hello\nUser: again"
	if multi != want {
		t.Fatalf("multi prompt = %q, want %q", multi, want)
	}

	parts := buildPrompt([]ChatMessage{{Role: "user", Content: []any{
		map[string]any{"type": "text", "text": "first"},
		map[string]any{"type": "text", "text": "second"},
	}}})
	if parts != "first\nsecond" {
		t.Fatalf("content parts = %q", parts)
	}
}
