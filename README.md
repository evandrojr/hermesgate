# hermesgate

A small OpenAI-compatible HTTP proxy around the [hermes](https://hermesagent.com) CLI.
It exposes the models whose id ends in `:free`, picks one when a client does not
care which, and turns `POST /v1/chat/completions` into a one-shot `hermes -z` run.

Inspired by [opengate](https://github.com/evandrojr/opengate), which does the same
for the opencode CLI.

## Quick start

```sh
go build -o hermesgate .
./hermesgate -list-models        # print the :free models and exit
./hermesgate                    # serve on 127.0.0.1:2212
```

Point any OpenAI client at it:

```sh
curl http://127.0.0.1:2212/v1/models

curl -X POST http://127.0.0.1:2212/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"auto-free","messages":[{"role":"user","content":"Say OK"}]}'
```

## API

| Endpoint | Behavior |
| --- | --- |
| `GET /v1/models` | OpenAI model list containing only ids ending in `:free` |
| `POST /v1/chat/completions` | Runs one hermes turn; supports `stream: false` and basic SSE |
| `GET /healthz` | `ok` |

If `-token` (or `$HERMESGATE_TOKEN`) is set, every `/v1/*` request must send
`Authorization: Bearer <token>`.

### Chat requests

- `messages` are flattened into one prompt. A single user message is passed
  through unchanged; longer conversations become a `System:/User:/Assistant:`
  transcript.
- `model` omitted or `auto-free` → a `:free` model is picked (see below).
- Any other `model` value is passed to `hermes -m` unchanged.
- `stream: true` returns valid SSE, but the content arrives as one chunk: a
  one-shot hermes run only prints its final answer, so there is nothing to
  stream incrementally.
- Token usage comes from hermes' `--usage-file` ledger and is reported in the
  OpenAI `usage` object.

## :free selection

The owner's request: *"listar os modelos que terminam com `:free` e pegar um deles"*
— list the models whose id ends with `:free` and pick one.

- `ListModels()` runs `-model-list-cmd`, parses ids from JSON (OpenAI
  `{"data":[{"id":...}]}`, bare arrays, `{"models":[...]}`, nested id/model/name
  keys) or from plain text (one id per line, last token wins), keeps only ids
  ending in `:free`, and de-duplicates them.
- `PickFreeModel()` returns the first one by default. With
  `-pick round-robin` it rotates through the list on each request.
- If the command finds no `:free` model, `/v1/models` returns an empty list and
  a chat that asked for `auto-free` gets HTTP 503.

The list is live provider data, so it changes over time. On this machine, at the
time of writing, the subscription proxy listed 421 models and exactly one ended
in `:free`: `upstage/solar-mini-4-5:free`. The configured default model,
`stepfun/step-3.7-flash:free`, was no longer served under that exact id.

## What was learned about the hermes CLI

Checked against `hermes` **v0.23.6 (2026.9.24)** on 2026-12-20.

- **`hermes model` is the interactive picker, not a lister.** It calls
  `_require_tty()` and exits when stdin is not a terminal. It must not be used
  from scripts. `hermes model --help` only shows picker options (`--refresh`,
  OAuth/portal flags).
- **There is no `hermes models` or `hermes model list` command** in this
  version.
- **`hermes config get model.default`** prints the current model
  (`stepfun/step-3.7-flash:free` here). `hermes config get model` prints
  `default`, `provider` and `base_url`. Read-only, but only the current model.
- **`hermes proxy start` is the working, non-interactive source of the full
  list.** The subscription proxy is an OpenAI-compatible pass-through and
  `/v1/models` is one of its allowed paths. Verified with:

  ```sh
  hermes proxy start --provider nous --port 38645 &
  curl -s http://127.0.0.1:38645/v1/models
  kill %1
  ```

  It returned the provider's complete model list as JSON (`data[].id`).
  `hermes proxy providers` lists `nous` and `xai`; `hermes proxy status` shows
  which are logged in.
- **`hermes usage --json`** does not list models and, for the `nous` provider,
  answers `No account usage available ... no usage endpoint`.
- **`hermes status --full`, `hermes portal info` and `hermes auth list`** show
  the active model/provider and login state, but not the catalog.
- **One-shot chat:** `hermes -z "prompt" -m MODEL --provider P --usage-file FILE`
  prints only the final response on stdout (verified: `OK`, exit 0) and writes a
  JSON ledger (`input_tokens`, `output_tokens`, `total_tokens`, `model`,
  `session_id`, ...) to the usage file. `hermes chat -q` / `--query-file` are the
  documented equivalents.

Because there is no stable hermes command for this, the model source is
configurable. The default `-model-list-cmd` starts the proxy on an ephemeral
port, fetches `/v1/models`, and stops it again:

```
"{hermes}" proxy start --provider "{provider}" --port {port} >/dev/null 2>&1 & h=$!;
trap "kill $h 2>/dev/null" EXIT; i=0;
while [ $i -lt 75 ]; do
  curl -sf -m 2 http://127.0.0.1:{port}/v1/models && exit 0;
  kill -0 $h 2>/dev/null || exit 1; i=$((i+1)); sleep 0.2;
done; exit 1
```

(one line in the code). Placeholders: `{hermes}`, `{provider}`, `{port}`.
`hermes proxy start` requires its own bearer token, which it creates in
`${HERMES_HOME:-$HOME/.hermes}/proxy_token`; the default command reads that
file and sends `Authorization: Bearer <token>` to `/v1/models`. Without the
header the proxy answers 401 and the model list fails.
The command runs through `/bin/sh -c` (or `cmd /C` on Windows), so any shell
pipeline works. It needs `curl` on `PATH`.

## Flags

```
-listen            address to listen on                 (default 127.0.0.1:2212)
-hermes-binary     hermes executable                   (default "hermes", $HERMES_BINARY)
-provider          provider passed to hermes           (default "", $HERMES_PROVIDER; hermes then uses its own config)
-model-list-cmd    model list command template         (default: subscription proxy, see above)
-token             bearer token for the API            (default "", $HERMESGATE_TOKEN)
-dir               working directory for hermes runs   (default: current directory)
-pick              :free choice: first | round-robin   (default "first")
-config            config file path                    (default ~/.hermesgate/config.json)
-auto-config       resolve the hermes binary, write the config and exit
-list-models       print the :free models and exit
-version           print the version and exit
```

Explicit flags override the config file; the config file overrides built-in
defaults.

## Configuration

`~/.hermesgate/config.json` (read/written by `config.go`, 0600):

```json
{
  "listen": "127.0.0.1:2212",
  "hermesBinary": "/home/me/.local/bin/hermes",
  "provider": "nous",
  "pick": "first"
}
```

Omitted keys keep their built-in defaults (`modelListCmd` stays the proxy
command unless you override it). Create the file with
`./hermesgate -auto-config` (add flags to override values).

## Files

| File | Purpose |
| --- | --- |
| `main.go` | flags, config precedence, HTTP server, OpenAI request/response shapes |
| `config.go` | load/write `~/.hermesgate/config.json` |
| `hermes.go` | model listing/parsing/filtering, picking, one-shot chat runs |
| `hermes_test.go` | fake-hermes tests for parsing, filtering, picking, chat |
| `main_test.go` | handler tests for `/v1/models`, chat, streaming and auth |

## Testing

```sh
go vet ./...
go test ./...
```
