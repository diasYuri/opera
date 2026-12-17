# Custom providers

Opera reads custom provider definitions from `~/.opera/providers.json`.
The file is optional; built-in providers remain available. Its top-level object
contains a `providers` array. Provider names are stable lowercase identifiers
and are selected as `custom:<name>`. Keep `name` stable because Opera records
the provider ID in run metadata and checkpoints.

```json
{
  "providers": [
    {
      "name": "acme",
      "baseUrl": "https://api.acme.example/v1",
      "providerType": "openai",
      "apiKeyHelper": "/usr/local/bin/acme-api-key",
      "apiKeyHeader": "X-API-Key",
      "headers": {
        "X-Tenant-ID": "tenant-123",
        "HTTP-Referer": "https://app.example"
      },
      "models": [
        {
          "id": "acme-reasoner",
          "name": "Acme Reasoner",
          "thinkingLevel": ["low", "medium", "high"],
          "input": ["text", "image"],
          "cost": {"input": 2.0, "output": 8.0, "cacheRead": 0.2, "cacheWrite": 2.5},
          "contextWindow": 128000,
          "maxTokens": 8192
        }
      ]
    }
  ]
}
```

`providerType` is `openai` or `anthropic`. `openai` uses Y's OpenAI-compatible
Chat Completions adapter; `anthropic` uses Anthropic Messages. `thinkingLevel`
lists the levels accepted by that model. `input` contains one or both of `text`
and `image`. Cost values are USD per million tokens. Provider names and model
IDs within each provider must be unique. `baseUrl` must use HTTPS, except for
loopback HTTP endpoints. `contextWindow` and `maxTokens` must be positive, and
`maxTokens` cannot exceed `contextWindow`.

`apiKeyHeader` is optional. When set, Opera sends the configured API key as the
raw value of that header and removes the SDK's default `Authorization` or
`X-API-Key` header. When omitted, the provider keeps its normal SDK authentication
header. `headers` is an optional map of additional fixed headers sent with every
inference request; its values override headers with the same name from the
protocol adapter. Do not put secrets in `headers`: those values are stored in
plain text in `providers.json`; use `apiKey` or `apiKeyHelper` for the API key.

Configure exactly one of `apiKey` or `apiKeyHelper`. `apiKey` is a literal key
stored in this private file. `apiKeyHelper` is an absolute executable path, without
shell syntax or arguments. Opera invokes it only when a provider request needs a
credential, with a 10-second deadline. Stderr is discarded, stdout is limited to
64 KiB, and surrounding whitespace is removed. The helper must write only the
key to stdout. Helpers run as the current user and are trusted code.

Protect the directory and file before storing keys:

```sh
mkdir -p ~/.opera
chmod 700 ~/.opera
chmod 600 ~/.opera/providers.json
# If settings.json already exists:
chmod 600 ~/.opera/settings.json
```

On Windows, use an ACL granting access only to the current user. `config show`
and `doctor` do not display API keys or run helpers. `opera models --provider
custom:acme` lists the configured model metadata without contacting the endpoint.
`opera run "..." --provider custom:acme --model acme-reasoner` selects the
custom provider directly.
