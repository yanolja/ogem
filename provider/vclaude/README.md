# vClaude Provider (Claude on Vertex AI)

> [!WARNING]
> **Deprecated:** `vclaude` has been merged into the unified **`vertex`** provider (`providers.vertex`), which natively routes `claude-*` models alongside Gemini and Imagen on Google Cloud Vertex AI (using `VERTEX_CLAUDE_REGION`, with legacy alias `VCLAUDE_REGION`). Please configure Claude-on-Vertex models under `providers.vertex` for all new deployments; `providers.vclaude` and the `vclaude` provider name remain supported as a backwards-compatible legacy alias. See [`provider/vertex/README.md`](../vertex/README.md) and [`docs/providers.md`](../../docs/providers.md).

This directory contains the legacy Vertex AI Claude provider package (`vclaude`), maintained directly in Go with real upstream SSE streaming (`Messages.NewStreaming`), prompt caching (`cache_control`), thinking/reasoning token forwarding, and SSRF-safe multimodal image handling.

## Configuration & Authentication

Both unified `vertex` and the legacy `vclaude` alias use Google Cloud Application Default Credentials (ADC) and require:

- `GOOGLE_CLOUD_PROJECT`: Your GCP project ID with Vertex AI Claude models enabled.
- `VERTEX_CLAUDE_REGION` *(optional, default `us-east5`; legacy alias `VCLAUDE_REGION`)*: Region used for Claude-on-Vertex auto-discovery.
- Standard GCP ADC (`gcloud auth application-default login` or `GOOGLE_APPLICATION_CREDENTIALS`).

### Recommended `config.yaml` Snippet (`providers.vertex`)

Configure `claude-*` models directly under `providers.vertex` (existing `providers.vclaude` configs continue working as a backwards-compatible alias):

```yaml
providers:
  vertex:
    regions:
      us-east5:
        models:
          - name: "claude-opus-5-5"
            rate_key: "claude-opus-5-5"
            rpm: 200
            tpm: 1_000_000
          - name: "claude-sonnet-5-5"
            rate_key: "claude-sonnet-5-5"
            rpm: 500
            tpm: 2_000_000
          - name: "claude-haiku-5-5"
            rate_key: "claude-haiku-5-5"
            rpm: 1_000
            tpm: 4_000_000
          - name: "claude-sonnet-4-6"
            rate_key: "claude-sonnet-4-6"
            rpm: 500
            tpm: 2_000_000
```

Works seamlessly via both OpenAI (`/v1/chat/completions`, `/v1/responses`) and native Anthropic (`/v1/messages`, `/v1/messages/count_tokens`) endpoints.
