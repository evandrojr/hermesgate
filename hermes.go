package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
)

// defaultModelListCmd is the model source hermesgate uses unless -model-list-cmd
// overrides it. Hermes has no non-interactive model-list command (`hermes model`
// is the interactive picker and refuses a non-TTY stdin), but its subscription
// proxy exposes the provider's OpenAI-compatible /v1/models. This command starts
// that proxy on a short-lived free port, fetches the list and stops it again.
//
// Placeholders: {hermes}, {provider}, {port}.
const defaultModelListCmd = `"{hermes}" proxy start --provider "{provider}" --port {port} >/dev/null 2>&1 & h=$!; trap "kill $h 2>/dev/null" EXIT; i=0; while [ $i -lt 75 ]; do tok="$(cat "${HERMES_HOME:-$HOME/.hermes}/proxy_token" 2>/dev/null)" || tok=""; set --; [ -n "$tok" ] && set -- -H "Authorization: Bearer $tok"; curl -sf -m 2 "$@" http://127.0.0.1:{port}/v1/models && exit 0; kill -0 $h 2>/dev/null || exit 1; i=$((i+1)); sleep 0.2; done; exit 1`

// Hermes wraps the hermes CLI: listing the models it can reach, picking a
// :free one and running a one-shot prompt.
type Hermes struct {
	Binary       string
	Provider     string
	ModelListCmd string
	Dir          string

	roundRobin atomic.Uint64
}

// ListModels runs the configured model-list command and returns every model
// id that ends in ":free", in source order, without duplicates. An empty list
// is not an error; a failing command is.
func (h *Hermes) ListModels(ctx context.Context) ([]string, error) {
	if strings.TrimSpace(h.ModelListCmd) == "" {
		return nil, errors.New("no model list command configured")
	}

	vars := map[string]string{
		"hermes":   h.Binary,
		"provider": h.Provider,
	}
	if strings.Contains(h.ModelListCmd, "{port}") {
		port, err := freePort()
		if err != nil {
			return nil, fmt.Errorf("finding a free port for the model list command: %w", err)
		}
		vars["port"] = strconv.Itoa(port)
	}

	cmd := shellCommand(ctx, expandTemplate(h.ModelListCmd, vars))
	if h.Dir != "" {
		cmd.Dir = h.Dir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("model list command failed: %w (stderr: %s)",
			err, firstNonEmpty(strings.TrimSpace(stderr.String()), strings.TrimSpace(stdout.String())))
	}

	return filterFree(parseModelIDs(stdout.Bytes())), nil
}

// PickFreeModel lists the :free models and returns one of them: the first by
// default, or the next one in rotation when pick is "round-robin".
func (h *Hermes) PickFreeModel(ctx context.Context, pick string) (string, error) {
	models, err := h.ListModels(ctx)
	if err != nil {
		return "", err
	}
	if len(models) == 0 {
		return "", errors.New("no models ending in :free are available")
	}
	if strings.EqualFold(strings.TrimSpace(pick), "round-robin") {
		n := h.roundRobin.Add(1) - 1
		return models[int(n%uint64(len(models)))], nil
	}
	return models[0], nil
}

// Chat runs a single non-interactive hermes turn and returns the final
// response text plus the token usage hermes recorded for it.
func (h *Hermes) Chat(ctx context.Context, model, prompt string) (string, Usage, error) {
	var usage Usage

	args := make([]string, 0, 8)
	if model != "" {
		args = append(args, "-m", model)
	}
	if h.Provider != "" {
		args = append(args, "--provider", h.Provider)
	}

	// hermes writes a JSON usage ledger here when -z finishes; it is optional
	// and best-effort, so a failure only costs the usage numbers.
	usagePath := ""
	if f, err := os.CreateTemp("", "hermesgate-usage-*.json"); err == nil {
		usagePath = f.Name()
		_ = f.Close()
		_ = os.Remove(usagePath) // let hermes create it
		args = append(args, "--usage-file", usagePath)
		defer os.Remove(usagePath)
	}

	args = append(args, "-z", prompt)

	cmd := exec.CommandContext(ctx, h.Binary, args...)
	if h.Dir != "" {
		cmd.Dir = h.Dir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	content := strings.TrimSpace(stdout.String())
	if usagePath != "" {
		usage = readUsageFile(usagePath)
	}

	if runErr != nil {
		if ctx.Err() != nil {
			return "", usage, fmt.Errorf("hermes aborted: %w", ctx.Err())
		}
		detail := firstNonEmpty(strings.TrimSpace(stderr.String()), content)
		if detail != "" {
			return "", usage, fmt.Errorf("hermes execution failed: %w: %s", runErr, truncate(detail, 2000))
		}
		return "", usage, fmt.Errorf("hermes execution failed: %w", runErr)
	}
	return content, usage, nil
}

// readUsageFile parses hermes' --usage-file ledger into OpenAI usage fields.
func readUsageFile(path string) Usage {
	data, err := os.ReadFile(path)
	if err != nil {
		return Usage{}
	}
	var ledger struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
		TotalTokens  int `json:"total_tokens"`
	}
	if err := json.Unmarshal(data, &ledger); err != nil {
		return Usage{}
	}
	usage := Usage{
		PromptTokens:     ledger.InputTokens,
		CompletionTokens: ledger.OutputTokens,
		TotalTokens:      ledger.TotalTokens,
	}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
	return usage
}

// parseModelIDs extracts model ids from either JSON or plain text output.
// JSON shapes understood: OpenAI {"data":[{"id":...}]}, bare arrays of ids or
// objects, {"models":[...]}, and nested objects carrying id/model/name keys.
func parseModelIDs(raw []byte) []string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}

	var v any
	if err := json.Unmarshal(trimmed, &v); err == nil {
		var ids []string
		collectIDs(v, &ids)
		if len(ids) > 0 {
			return ids
		}
	}

	var ids []string
	for _, line := range strings.Split(string(trimmed), "\n") {
		line = strings.TrimSpace(line)
		line = strings.TrimPrefix(line, "- ")
		line = strings.TrimPrefix(line, "* ")
		line = strings.TrimPrefix(line, "• ")
		line = strings.Trim(line, "\"'`,[]")
		if line == "" {
			continue
		}
		// Model ids never contain whitespace; the id is the last token of a
		// line, which tolerates "  provider   model-id" style output.
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		ids = append(ids, fields[len(fields)-1])
	}
	return ids
}

func collectIDs(v any, out *[]string) {
	switch t := v.(type) {
	case string:
		*out = append(*out, t)
	case []any:
		for _, item := range t {
			collectIDs(item, out)
		}
	case map[string]any:
		for _, key := range []string{"id", "model", "name"} {
			if s, ok := t[key].(string); ok && s != "" {
				*out = append(*out, s)
				return
			}
		}
		for _, key := range []string{"data", "models", "model_list", "items", "results"} {
			if child, ok := t[key]; ok {
				collectIDs(child, out)
				return
			}
		}
	}
}

// filterFree keeps ids ending in ":free" (the marker the owner asked for) and
// removes duplicates while preserving order.
func filterFree(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	free := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if !strings.HasSuffix(id, ":free") || seen[id] {
			continue
		}
		seen[id] = true
		free = append(free, id)
	}
	return free
}

func expandTemplate(tmpl string, vars map[string]string) string {
	pairs := make([]string, 0, len(vars)*2)
	for key, value := range vars {
		pairs = append(pairs, "{"+key+"}", value)
	}
	return strings.NewReplacer(pairs...).Replace(tmpl)
}

// shellCommand runs a command template through the platform shell so users can
// put pipes and loops in -model-list-cmd.
func shellCommand(ctx context.Context, script string) *exec.Cmd {
	if runtime.GOOS == "windows" {
		return exec.CommandContext(ctx, "cmd", "/C", script)
	}
	return exec.CommandContext(ctx, "/bin/sh", "-c", script)
}

func freePort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
