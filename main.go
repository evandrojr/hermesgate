package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const version = "0.1.0"

type ChatMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type ChatCompletionRequest struct {
	Model    string        `json:"model"`
	Messages []ChatMessage `json:"messages"`
	Stream   bool          `json:"stream"`
}

type ChatCompletionResponse struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Created int64    `json:"created"`
	Model   string   `json:"model"`
	Choices []Choice `json:"choices"`
	Usage   Usage    `json:"usage"`
}

type Choice struct {
	Index        int         `json:"index"`
	Message      ChatMessage `json:"message"`
	FinishReason string      `json:"finish_reason"`
}

type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type ModelListResponse struct {
	Object string  `json:"object"`
	Data   []Model `json:"data"`
}

type Model struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

// App carries the request-time dependencies of the HTTP handlers.
type App struct {
	hermes *Hermes
	token  string
	pick   string
}

func (a *App) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.token != "" {
			auth := r.Header.Get("Authorization")
			if !strings.HasPrefix(auth, "Bearer ") ||
				subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(auth, "Bearer ")), []byte(a.token)) != 1 {
				w.Header().Set("WWW-Authenticate", `Bearer realm="hermesgate"`)
				writeJSONError(w, http.StatusUnauthorized, "invalid or missing bearer token", "authentication_error")
				return
			}
		}
		next(w, r)
	}
}

// handleModels serves GET /v1/models with only the :free models.
func (a *App) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()

	models, err := a.hermes.ListModels(ctx)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error(), "upstream_error")
		return
	}
	created := time.Now().Unix()
	data := make([]Model, 0, len(models))
	for _, id := range models {
		data = append(data, Model{ID: id, Object: "model", Created: created, OwnedBy: "hermes"})
	}
	writeJSON(w, http.StatusOK, ModelListResponse{Object: "list", Data: data})
}

// handleChat serves POST /v1/chat/completions by running one hermes turn.
func (a *App) handleChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
	var req ChatCompletionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error(), "invalid_request_error")
		return
	}

	prompt := buildPrompt(req.Messages)
	if strings.TrimSpace(prompt) == "" {
		writeJSONError(w, http.StatusBadRequest, "no messages provided", "invalid_request_error")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()

	model, err := a.resolveModel(ctx, req.Model)
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, err.Error(), "model_unavailable")
		return
	}

	content, usage, err := a.hermes.Chat(ctx, model, prompt)
	if err != nil {
		if r.Context().Err() != nil {
			return // client went away
		}
		log.Printf("chat error (model=%s): %v", model, err)
		writeJSONError(w, http.StatusBadGateway, err.Error(), "upstream_error")
		return
	}
	log.Printf("chat ok (model=%s, %d chars, %d tokens)", model, len(content), usage.TotalTokens)
	w.Header().Set("X-Hermesgate-Model", model)

	if req.Stream {
		writeStream(w, model, content, usage)
		return
	}

	writeJSON(w, http.StatusOK, ChatCompletionResponse{
		ID:      fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano()),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   model,
		Choices: []Choice{{
			Index:        0,
			Message:      ChatMessage{Role: "assistant", Content: content},
			FinishReason: "stop",
		}},
		Usage: usage,
	})
}

// resolveModel turns an omitted model or the "auto-free" alias into a picked
// :free model; anything else is passed to hermes unchanged.
func (a *App) resolveModel(ctx context.Context, requested string) (string, error) {
	requested = strings.TrimSpace(requested)
	if requested != "" && !strings.EqualFold(requested, "auto-free") {
		return requested, nil
	}
	return a.hermes.PickFreeModel(ctx, a.pick)
}

// writeStream emits a valid, non-incremental SSE stream: hermes one-shot runs
// only return the final text, so the whole answer is sent as one chunk.
func writeStream(w http.ResponseWriter, model, content string, usage Usage) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming unsupported", "server_error")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	id := fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	created := time.Now().Unix()
	write := func(v any) {
		data, err := json.Marshal(v)
		if err != nil {
			return
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return
		}
		flusher.Flush()
	}

	chunk := func(delta map[string]string, finish any) map[string]any {
		return map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   model,
			"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}},
		}
	}

	write(chunk(map[string]string{"role": "assistant"}, nil))
	write(chunk(map[string]string{"content": content}, nil))
	final := chunk(map[string]string{}, "stop")
	final["usage"] = usage
	write(final)
	fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
}

func messageText(m ChatMessage) string {
	switch c := m.Content.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, p := range c {
			if obj, ok := p.(map[string]any); ok {
				if text, ok := obj["text"].(string); ok && text != "" {
					parts = append(parts, text)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// buildPrompt flattens OpenAI messages into the single prompt hermes -z takes.
// A lone user message is passed through untouched; longer conversations become
// a plain transcript.
func buildPrompt(messages []ChatMessage) string {
	type msg struct{ role, text string }
	var kept []msg
	for _, m := range messages {
		if text := messageText(m); strings.TrimSpace(text) != "" {
			kept = append(kept, msg{m.Role, text})
		}
	}
	if len(kept) == 0 {
		return ""
	}
	if len(kept) == 1 && (kept[0].role == "" || kept[0].role == "user") {
		return kept[0].text
	}

	var b strings.Builder
	for _, m := range kept {
		switch m.role {
		case "system":
			b.WriteString("System: ")
		case "assistant":
			b.WriteString("Assistant: ")
		default:
			b.WriteString("User: ")
		}
		b.WriteString(m.text)
		b.WriteByte('\n')
	}
	return strings.TrimSpace(b.String())
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeJSONError writes an OpenAI-compatible error body.
func writeJSONError(w http.ResponseWriter, status int, message, typ string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{
			"message": message,
			"type":    typ,
			"code":    fmt.Sprint(status),
		},
	})
}

var (
	listenAddr   string
	hermesBinary string
	provider     string
	modelListCmd string
	token        string
	workingDir   string
	pick         string
)

func main() {
	help := flag.Bool("help", false, "Show help")
	h := flag.Bool("h", false, "Show help")
	versionFlag := flag.Bool("version", false, "Print the version and exit")
	autoCfg := flag.Bool("auto-config", false, "Resolve the hermes binary, write the config file and exit")
	listModels := flag.Bool("list-models", false, "Print the :free models and exit")
	configFlag := flag.String("config", "", "Path to config file (default: ~/.hermesgate/config.json)")

	flag.StringVar(&listenAddr, "listen", "127.0.0.1:2212", "Address to listen on (e.g. 127.0.0.1:2212, :2212 for all interfaces)")
	flag.StringVar(&hermesBinary, "hermes-binary", envOr("HERMES_BINARY", "hermes"), "Path to the hermes binary")
	flag.StringVar(&provider, "provider", os.Getenv("HERMES_PROVIDER"), "Provider passed to hermes (empty = hermes' configured provider)")
	flag.StringVar(&modelListCmd, "model-list-cmd", defaultModelListCmd,
		"Shell command template that prints the model list; {hermes}, {provider} and {port} are substituted")
	flag.StringVar(&token, "token", os.Getenv("HERMESGATE_TOKEN"), "Bearer token required for API access (default: $HERMESGATE_TOKEN)")
	flag.StringVar(&workingDir, "dir", "", "Working directory for hermes runs (default: current directory)")
	flag.StringVar(&pick, "pick", "first", "How to pick among :free models: first or round-robin")

	flag.Parse()

	if *help || *h {
		fmt.Println("hermesgate " + version + " - OpenAI-compatible proxy around the hermes CLI")
		fmt.Println("\nUsage:")
		flag.PrintDefaults()
		return
	}
	if *versionFlag {
		fmt.Println(version)
		return
	}

	if pick != "first" && pick != "round-robin" {
		log.Fatalf("invalid -pick %q: want \"first\" or \"round-robin\"", pick)
	}

	// Config file values act as defaults; explicit flags always win.
	cfgPath := *configFlag
	if cfgPath == "" {
		cfgPath = defaultConfigPath()
	}
	set := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if cfg, err := loadConfig(cfgPath); err == nil {
		if !set["listen"] && cfg.Listen != "" {
			listenAddr = cfg.Listen
		}
		if !set["hermes-binary"] && cfg.HermesBinary != "" {
			hermesBinary = cfg.HermesBinary
		}
		if !set["provider"] && cfg.Provider != "" {
			provider = cfg.Provider
		}
		if !set["model-list-cmd"] && cfg.ModelListCmd != "" {
			modelListCmd = cfg.ModelListCmd
		}
		if !set["token"] && cfg.Token != "" {
			token = cfg.Token
		}
		if !set["dir"] && cfg.Dir != "" {
			workingDir = cfg.Dir
		}
		if !set["pick"] && cfg.Pick != "" {
			pick = cfg.Pick
		}
	} else if !os.IsNotExist(err) {
		log.Printf("warning: ignoring config: %v", err)
	}

	if *autoCfg {
		bin := hermesBinary
		if bin == "" {
			bin = "hermes"
		}
		resolved, err := exec.LookPath(bin)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: could not find hermes binary %q in PATH: %v\n", bin, err)
			os.Exit(1)
		}
		if real, err := filepath.EvalSymlinks(resolved); err == nil {
			resolved = real
		}
		hermesBinary = resolved
		cfg := Config{
			Listen:       listenAddr,
			HermesBinary: hermesBinary,
			Provider:     provider,
			Token:        token,
			Dir:          workingDir,
			Pick:         pick,
		}
		// Keep the built-in command out of the file so future default
		// improvements still apply; only persist an override.
		if modelListCmd != defaultModelListCmd {
			cfg.ModelListCmd = modelListCmd
		}
		if err := writeConfig(cfgPath, cfg); err != nil {
			fmt.Fprintf(os.Stderr, "Error: could not write config: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Config written to %s\n", cfgPath)
		return
	}

	hermes := &Hermes{
		Binary:       hermesBinary,
		Provider:     provider,
		ModelListCmd: modelListCmd,
		Dir:          workingDir,
	}

	if *listModels {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		models, err := hermes.ListModels(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		for _, m := range models {
			fmt.Println(m)
		}
		return
	}

	app := &App{hermes: hermes, token: token, pick: pick}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", app.withAuth(app.handleModels))
	mux.HandleFunc("/v1/chat/completions", app.withAuth(app.handleChat))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "ok")
	})

	log.Printf("hermesgate %s listening on %s (hermes=%s provider=%q pick=%s)",
		version, listenAddr, hermesBinary, provider, pick)
	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("Server failed: %v", err)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
