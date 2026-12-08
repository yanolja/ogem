# vClaude Provider (Claude on Vertex AI)

This directory contains the Vertex AI Claude provider (`vclaude`) and the generator script that derives `vclaude.go` from the direct Anthropic Claude provider (`provider/claude/claude.go`).

## Code Generation

To regenerate `provider/vclaude/vclaude.go` from the project root:

```bash
python3 provider/vclaude/vclaude_generator.py \
  --srcs provider/claude/claude.go \
  --outs provider/vclaude/vclaude.go
```

## Configuration & Authentication

The `vclaude` provider uses Google Cloud Application Default Credentials (ADC) and requires:

- `GOOGLE_CLOUD_PROJECT`: Your GCP project ID with Vertex AI Claude models enabled.
- Standard GCP ADC (`gcloud auth application-default login` or `GOOGLE_APPLICATION_CREDENTIALS`).

### Example `config.yaml` Snippet

```yaml
providers:
  vclaude:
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
