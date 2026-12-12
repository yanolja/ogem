[← Back to README](../README.md)

# SDKs & Development

Use Ogem with our official Go, Python, and JavaScript/TypeScript SDKs, or point existing OpenAI, Anthropic, and Google GenAI SDKs and coding agents directly at Ogem with zero code changes.

---

## 1. Official Ogem SDKs

### Go SDK ([`sdk/go/`](../sdk/go/))

Supports `ChatCompletion`, streaming `ChatCompletionStream`, `CreateResponse`, `Rerank`, `CountTokens`, `Embeddings`, `ListModels` / `GetModel`, `Health`, `Stats`, `CacheStats`, and `TenantUsage`:

```go
package main

import (
	"context"
	"fmt"
	"log"

	ogem "github.com/yanolja/ogem/sdk/go"
)

func main() {
	client, err := ogem.NewClient(ogem.Config{
		BaseURL: "http://localhost:8080",
		APIKey:  "your-api-key",
	})
	if err != nil {
		log.Fatal(err)
	}

	resp, err := client.ChatCompletion(context.Background(), ogem.ChatCompletionRequest{
		Model: "gpt-6.2-sol",
		Messages: []ogem.Message{
			{Role: "user", Content: "Summarize Ogem in one sentence."},
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(resp.Choices[0].Message.Content)
}
```

### Python SDK ([`sdk/python/`](../sdk/python/))

Provides synchronous `Client` and async `AsyncClient`, typed exceptions (`AuthenticationError`, `RateLimitError`, `TenantError`, `StreamError`, etc.), SSE streaming, and automatic `OGEM_BASE_URL` / `OGEM_API_KEY` / `OGEM_TENANT_ID` environment variable resolution:

```python
import ogem

client = ogem.Client(
    base_url="http://localhost:8080",
    api_key="your-api-key",
    tenant_id="your-tenant-id",  # optional
)

response = client.chat.completions.create(
    model="gpt-6.2-astra",
    messages=[
        {"role": "system", "content": "You are a concise engineering assistant."},
        {"role": "user", "content": "Explain speculative request hedging."},
    ],
)
print(response.choices[0].message.content)
```

### JavaScript / TypeScript SDK ([`sdk/javascript/`](../sdk/javascript/))

Targets Node.js `>=18.0.0` (and modern browsers/edge runtimes) with zero polyfills, using native `fetch`, composed `AbortSignal` timeouts, full TypeScript types, and `OGEM_BASE_URL` / `OGEM_API_KEY` / `OGEM_TENANT_ID` auto-configuration:

```bash
npm install @ogem/sdk
```

```typescript
import { Ogem, Models, createUserMessage } from '@ogem/sdk';

const client = new Ogem({
  baseURL: 'http://localhost:8080',
  apiKey: 'your-api-key',
});

const stream = await client.chat.completions.create({
  model: Models.GEMINI_3_8_FLASH,
  messages: [createUserMessage('Write a concise Go concurrency tip.')],
  stream: true,
});

for await (const chunk of stream) {
  process.stdout.write(chunk.choices[0]?.delta?.content ?? '');
}
```

---

## 2. Drop-In Official Third-Party SDKs & Coding Agents

Point any official SDK or CLI directly at Ogem, with no wrapper libraries required:

### OpenAI Python / TypeScript SDKs

```python
from openai import OpenAI

client = OpenAI(base_url="http://localhost:8080/v1", api_key="your-ogem-key")
res = client.chat.completions.create(
    model="claude-sonnet-5-5",
    messages=[{"role": "user", "content": "Route an OpenAI SDK call to Claude."}],
)
```

### Anthropic SDKs & Claude Code

```bash
export ANTHROPIC_BASE_URL="http://localhost:8080"
export ANTHROPIC_API_KEY="your-ogem-key"

# Launch Claude Code or any Anthropic SDK against Ogem
claude
```

### Google GenAI SDKs & Gemini CLI

```bash
export GOOGLE_GEMINI_BASE_URL="http://localhost:8080"
export GEMINI_API_KEY="your-ogem-key"

# Launch Gemini CLI or any Google GenAI SDK against Ogem
gemini
```

---

## 3. Local Development

### Prerequisites

- **Go 1.26+**
- Docker / Docker Compose (optional, for the Valkey + Prometheus stack and multi-arch builds)
- Valkey (optional, for distributed HA state/cache testing)

### Setup, Test, Lint & Security Scans

```bash
git clone https://github.com/yanolja/ogem.git
cd ogem
go mod download
go mod verify

# Formatting check
gofmt -l .

# Full test suite with race detector
go test -race ./...

# Targeted core packages
go test -race ./server ./auth ./routing ./protocol ./mcp ./guardrails ./provider/compat ./provider/modelgarden ./security ./cache ./cost ./config ./sdk/go/...

# Coverage report (unit | integration | e2e)
./scripts/test-coverage.sh

# Linter (golangci-lint v2; v2.15 in CI)
golangci-lint run

# Security static analysis (gosec v2; v2.29.0 in CI)
go run github.com/securego/gosec/v2/cmd/gosec@v2.29.0 ./...

# Go vulnerability check
go run golang.org/x/vuln/cmd/govulncheck@latest ./...
```

### Benchmarks & Static Binary Build

```bash
# Run benchmarks with allocation stats
go test -bench=. -benchmem -run=^$ ./...

# Build static stripped binary (~25 MB RAM, <20 ms cold start)
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o ogem ./cmd/
```

---

## Contributing & License

Ogem is licensed under the [Apache 2.0 License](../LICENSE). Before contributing, please review the [Contributor License Agreement](../CLA.md) and [Code of Conduct](../CODE_OF_CONDUCT.md).

---

## Related Guides

- [Protocols & APIs](protocols-and-apis.md): OpenAI, Anthropic, Gemini, MCP, and Realtime wire reference
- [Providers & KeyPool](providers.md): Native providers, presets, and multi-account `KeyPool`
- [Routing & Reliability](routing-and-reliability.md): Auto-router, preferences, hedging, and circuit breakers
- [Security & Operations](security-and-operations.md): Auth gate, guardrails, caching, and operations
- [Configuration & Deployment](configuration.md): Full `config.yaml`, env vars, and Docker deployment
