package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeScript drops an executable shell script in a temp dir and returns its path.
func writeScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-hermes")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatalf("writing fake hermes: %v", err)
	}
	return path
}

func newTestHermes(t *testing.T, script string) *Hermes {
	t.Helper()
	return &Hermes{Binary: script, Provider: "nous", ModelListCmd: script}
}

func TestDefaultModelListCmdSendsProxyToken(t *testing.T) {
	if !strings.Contains(defaultModelListCmd, "proxy_token") {
		t.Fatal("default model list command should read the hermes proxy token")
	}
	if !strings.Contains(defaultModelListCmd, "Authorization: Bearer") {
		t.Fatal("default model list command should send the proxy bearer token")
	}
}

func TestParseModelIDsJSON(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{
			name: "openai list",
			in:   `{"object":"list","data":[{"id":"a/one:free"},{"id":"b/two"}]}`,
			want: []string{"a/one:free", "b/two"},
		},
		{
			name: "bare array of strings",
			in:   `["a/one:free","b/two"]`,
			want: []string{"a/one:free", "b/two"},
		},
		{
			name: "models key",
			in:   `{"models":[{"id":"x/y:free"},{"name":"z/w"}]}`,
			want: []string{"x/y:free", "z/w"},
		},
		{
			name: "nested data object",
			in:   `{"data":{"models":[{"id":"nested/model:free"}]}}`,
			want: []string{"nested/model:free"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseModelIDs([]byte(tc.in))
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("parseModelIDs(%s) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestParseModelIDsPlainText(t *testing.T) {
	in := "Available models:\n  stepfun/step-3.7-flash:free\n  other/paid-model\n  - nvidia/nemotron:free\n"
	got := parseModelIDs([]byte(in))
	want := []string{"models:", "stepfun/step-3.7-flash:free", "other/paid-model", "nvidia/nemotron:free"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("parseModelIDs plain text = %v, want %v", got, want)
	}
}

func TestFilterFree(t *testing.T) {
	got := filterFree([]string{"a:free", "b", "a:free", " c:free ", ""})
	want := []string{"a:free", "c:free"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("filterFree = %v, want %v", got, want)
	}
}

func TestListModelsFiltersFree(t *testing.T) {
	script := writeScript(t, `printf '%s' '{"data":[{"id":"a/one:free"},{"id":"b/two"},{"id":"c/three:free"},{"id":"a/one:free"}]}'`)
	h := newTestHermes(t, script)

	models, err := h.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	want := "a/one:free,c/three:free"
	if strings.Join(models, ",") != want {
		t.Fatalf("ListModels = %v, want %s", models, want)
	}
}

func TestListModelsPlainText(t *testing.T) {
	script := writeScript(t, `printf 'free/one:free\npaid/two\nfree/three:free\n'`)
	h := newTestHermes(t, script)

	models, err := h.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if strings.Join(models, ",") != "free/one:free,free/three:free" {
		t.Fatalf("ListModels = %v", models)
	}
}

func TestListModelsEmptyIsNotAnError(t *testing.T) {
	script := writeScript(t, `printf 'only/paid\n'`)
	h := newTestHermes(t, script)

	models, err := h.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if len(models) != 0 {
		t.Fatalf("ListModels = %v, want none", models)
	}
}

func TestListModelsCommandFailure(t *testing.T) {
	script := writeScript(t, `echo 'proxy exploded' >&2; exit 2`)
	h := newTestHermes(t, script)

	_, err := h.ListModels(context.Background())
	if err == nil || !strings.Contains(err.Error(), "proxy exploded") {
		t.Fatalf("ListModels error = %v, want it to mention stderr", err)
	}
}

func TestPickFreeModelFirst(t *testing.T) {
	script := writeScript(t, `printf 'a:free\nb:free\n'`)
	h := newTestHermes(t, script)

	for i := 0; i < 3; i++ {
		got, err := h.PickFreeModel(context.Background(), "first")
		if err != nil {
			t.Fatalf("PickFreeModel: %v", err)
		}
		if got != "a:free" {
			t.Fatalf("PickFreeModel first = %q, want a:free", got)
		}
	}
}

func TestPickFreeModelRoundRobin(t *testing.T) {
	script := writeScript(t, `printf 'a:free\nb:free\n'`)
	h := newTestHermes(t, script)

	var got []string
	for i := 0; i < 4; i++ {
		m, err := h.PickFreeModel(context.Background(), "round-robin")
		if err != nil {
			t.Fatalf("PickFreeModel: %v", err)
		}
		got = append(got, m)
	}
	if strings.Join(got, ",") != "a:free,b:free,a:free,b:free" {
		t.Fatalf("round-robin = %v", got)
	}
}

func TestPickFreeModelNoneAvailable(t *testing.T) {
	script := writeScript(t, `printf 'paid/only\n'`)
	h := newTestHermes(t, script)

	if _, err := h.PickFreeModel(context.Background(), "first"); err == nil {
		t.Fatal("PickFreeModel should fail when there is no :free model")
	}
}

func TestExpandTemplate(t *testing.T) {
	got := expandTemplate(`{hermes} proxy --provider "{provider}" --port {port}`,
		map[string]string{"hermes": "/usr/bin/hermes", "provider": "nous", "port": "1234"})
	want := `/usr/bin/hermes proxy --provider "nous" --port 1234`
	if got != want {
		t.Fatalf("expandTemplate = %q, want %q", got, want)
	}
}

func TestChatReturnsContentAndUsage(t *testing.T) {
	script := writeScript(t, `
usage=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--usage-file" ]; then usage="$a"; fi
  prev="$a"
done
echo "hello from fake hermes"
if [ -n "$usage" ]; then
  printf '%s' '{"input_tokens":10,"output_tokens":3,"total_tokens":13}' > "$usage"
fi
exit 0`)
	h := &Hermes{Binary: script, Provider: "nous"}

	content, usage, err := h.Chat(context.Background(), "some/model:free", "hi")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if content != "hello from fake hermes" {
		t.Fatalf("content = %q", content)
	}
	if usage.PromptTokens != 10 || usage.CompletionTokens != 3 || usage.TotalTokens != 13 {
		t.Fatalf("usage = %+v", usage)
	}
}

func TestChatPassesModelAndProvider(t *testing.T) {
	script := writeScript(t, `echo "args: $*"`)
	h := &Hermes{Binary: script, Provider: "nous"}

	content, _, err := h.Chat(context.Background(), "stepfun/step-3.7-flash:free", "hi")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	for _, want := range []string{"-m stepfun/step-3.7-flash:free", "--provider nous", "-z hi"} {
		if !strings.Contains(content, want) {
			t.Fatalf("hermes args %q missing %q", content, want)
		}
	}
}

func TestChatFailure(t *testing.T) {
	script := writeScript(t, `echo 'model not found' >&2; exit 3`)
	h := &Hermes{Binary: script}

	_, _, err := h.Chat(context.Background(), "nope", "hi")
	if err == nil || !strings.Contains(err.Error(), "model not found") {
		t.Fatalf("Chat error = %v, want it to mention stderr", err)
	}
}
