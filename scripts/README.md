# AI Model Pricing Scraper

This Python script collects pricing metadata from AI provider pricing documentation and maintains fallback pricing tables for Ogem's `cost/` package.

## Supported Providers

- **OpenAI**: https://openai.com/api/pricing/ (`gpt-6.2-astra`, `gpt-6.2-sol`, `gpt-6-luna`, `gpt-5.4`, `gpt-5.4-mini`, `text-embedding-3-large`, `text-embedding-3-small`, `gpt-image-1.5`, `gpt-4o-transcribe`, `gpt-4o-mini-tts`)
- **Anthropic**: https://www.anthropic.com/pricing (`claude-fable-5-2`, `claude-opus-5-5`, `claude-sonnet-5-5`, `claude-haiku-5-5`, `claude-sonnet-4-6`, `claude-haiku-4-5`)
- **Google Cloud Vertex AI / Gemini**: https://cloud.google.com/vertex-ai/generative-ai/pricing (`gemini-4-carbon`, `gemini-4-neon`, `gemini-3.8-flash`, `gemini-3.5-flash-lite`, `gemini-embedding-2`)
- **xAI / Mistral / Cohere / Groq / Azure OpenAI**: Curated fallback tables & provider documentation

## Installation

```bash
pip install -r requirements.txt
```

## Usage

### Basic Usage

Collect all providers and output JSON:
```bash
python3 scrape_pricing.py
```

### Specific Provider

Collect only OpenAI pricing:
```bash
python3 scrape_pricing.py --provider openai
```

### Output Formats

Output as YAML:
```bash
python3 scrape_pricing.py --output yaml
```

Output as Go code for `cost/`:
```bash
python3 scrape_pricing.py --output go
```

### Save to File

Save pricing data to JSON:
```bash
python3 scrape_pricing.py --output json --file pricing_data.json
```

Generate Go pricing definitions and save to a file:
```bash
python3 scrape_pricing.py --output go --file updated_pricing.go
```

## Output Structure

### JSON Format
```json
{
  "scraped_at": "2026-12-08T09:00:00.000000",
  "providers": {
    "openai": {
      "provider": "openai",
      "url": "https://openai.com/api/pricing/",
      "scraped_at": "2026-12-08T09:00:02.000000",
      "models": {
        "gpt-6.2-astra": {
          "input_price_per_1m": 5.0,
          "output_price_per_1m": 15.0,
          "source": "openai_pricing"
        }
      }
    }
  }
}
```

### Go Format
```go
// Auto-generated pricing data
// Generated at: 2026-12-08T09:00:05.000000

var modelPricing = map[string]ModelPricing{
    "gpt-6.2-astra": {
        InputTokenPrice:  5.000,
        OutputTokenPrice: 15.000,
    },
    "claude-sonnet-5-5": {
        InputTokenPrice:  3.000,
        OutputTokenPrice: 15.000,
    },
    "gemini-4-carbon": {
        InputTokenPrice:  2.500,
        OutputTokenPrice: 10.000,
    },
}
```

## Features

- **Automatic Rate Limiting**: 2-second delays between provider requests
- **Fallback Data**: Uses curated December 2026 pricing when live fetching is unavailable
- **Multiple Formats**: JSON, YAML, and Go code generation
- **Error Handling**: Graceful handling of network errors and parsing failures
- **Reasoning & Cached Token Support**: Handles separate reasoning and cached-input pricing for models such as `gemini-4-carbon`, `grok-4.20-reasoning`, `gpt-6.2-astra`, and `claude-opus-5-5`

## Example Commands

Update pricing in `cost/`:
```bash
# Generate Go pricing code
python3 scrape_pricing.py --output go > temp_pricing.go

# Review the diff and merge verified updates into cost/
```

Monitor pricing changes:
```bash
# Save current pricing snapshot
python3 scrape_pricing.py --file current_pricing.json

# Compare with previous pricing snapshot
diff previous_pricing.json current_pricing.json
```

See [TROUBLESHOOTING.md](TROUBLESHOOTING.md) if a provider page returns HTTP `403` or renders pricing client-side.
