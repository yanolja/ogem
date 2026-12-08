# Pricing Scraper Troubleshooting Guide

## Provider Pricing Page 403 / Client-Side Rendering Issues

### Problem
Some provider marketing pages (such as OpenAI's web pricing page) return `403 Forbidden` or serve client-side JavaScript bundles when fetched from automated HTTP clients.

### Root Causes
1. **HTTP Access Controls / Anti-Bot Policies**: Marketing pages frequently block non-browser user agents or automated scraping.
2. **JavaScript-Rendered Tables**: Pricing tables may be hydrated asynchronously on the client rather than embedded in static HTML.
3. **Markup Changes**: Provider documentation periodically reorganizes HTML structure without notice.

### Recommended Approaches

#### 1. Use Curated Fallback Data (Default & Recommended)
When a live page fetch returns `403` or cannot be parsed, `scrape_pricing.py` automatically falls back to curated, version-controlled December 2026 pricing tables so CI and local development remain deterministic.

Representative December 2026 frontier models tracked in Ogem's pricing catalog (`cost/`):
- **OpenAI**: `gpt-6.2-astra`, `gpt-6.2-sol`, `gpt-6-luna`, `gpt-5.4`, `gpt-5.4-mini`, `text-embedding-3-large`, `text-embedding-3-small`, `gpt-image-1.5`, `gpt-4o-transcribe`, `gpt-4o-mini-tts`
- **Anthropic**: `claude-fable-5-2`, `claude-opus-5-5`, `claude-sonnet-5-5`, `claude-haiku-5-5`, `claude-sonnet-4-6`, `claude-haiku-4-5`
- **Google Gemini / Vertex**: `gemini-4-carbon`, `gemini-4-neon`, `gemini-3.8-flash`, `gemini-3.5-flash-lite`, `gemini-embedding-2`
- **xAI**: `grok-4.7`, `grok-4.20-reasoning`, `grok-code-fast`
- **Mistral**: `mistral-large-4-0`, `mistral-medium-3-5`, `mistral-small-2603`
- **Cohere**: `command-a-plus-05-2026`, `command-a-03-2025`, `embed-v4.0`, `rerank-v4.0-pro`, `rerank-v4.0-fast`
- **Groq**: `openai/gpt-oss-120b`, `openai/gpt-oss-20b`, `qwen/qwen3.8-27b`, `whisper-large-v3-turbo`

#### 2. Optional Playwright Setup (For Static/JS Pages Allowing Automated Access)
If you want Playwright available for publicly accessible JS-rendered provider pricing tables:

```bash
pip install playwright
playwright install chromium

# Install OS libraries on Debian/Ubuntu if Chromium fails to launch
sudo playwright install-deps
```

> Do not attempt to defeat anti-bot gates or CAPTCHA challenges. If a provider blocks automated scraping, verify pricing manually from the official pricing page or use official provider metadata APIs and update the curated tables directly.

### Testing Commands

```bash
# Run for a single provider (falls back gracefully if blocked)
python3 scrape_pricing.py --provider openai

# Run for all providers
python3 scrape_pricing.py

# Emit JSON or Go pricing code
python3 scrape_pricing.py --provider openai --output json
python3 scrape_pricing.py --output go
```

### Common Errors and Solutions

| Error | Cause | Solution |
|---|---|---|
| `403 Forbidden` | Provider marketing site blocks automated clients | Rely on curated fallback data and verify manually on official docs |
| `Playwright dependencies missing` | System shared libraries not installed | Run `sudo playwright install-deps` or run without Playwright |
| `ImportError: playwright` | Optional dependency not installed | `pip install playwright` (optional) |
| `Timeout` | Transient network/upstream latency | Retry or rely on curated fallback data |

### Best Practices for Keeping Pricing Accurate
1. Review official provider pricing pages on a monthly cadence or whenever adding a new frontier model.
2. Prefer official provider model-catalog APIs or maintained open-source pricing registries where available.
3. Run `go test -race ./cost/...` after updating pricing tables in `cost/` to verify calculations and unit tests.
