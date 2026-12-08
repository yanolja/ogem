# Vertex AI Gemini Provider

This directory contains the Google Cloud Vertex AI Gemini provider (`vertex`) and the generator script that derives `vertex.go` from the Google AI Studio provider (`provider/studio/studio.go`).

## Code Generation

To regenerate `provider/vertex/vertex.go` from the project root:

```bash
python3 provider/vertex/vertex_generator.py \
  --srcs provider/studio/studio.go \
  --outs provider/vertex/vertex.go
```

## Configuration & Authentication

The `vertex` provider authenticates via Google Cloud Application Default Credentials (ADC) and requires:

- `GOOGLE_CLOUD_PROJECT`: Your GCP project ID with Vertex AI enabled.
- Standard GCP ADC (`gcloud auth application-default login` or `GOOGLE_APPLICATION_CREDENTIALS`).

### Example `config.yaml` Snippet

The `default` region acts as a template whose models are copied into every concrete region. At least one real GCP region (e.g., `us-central1`, `europe-west4`) must be defined:

```yaml
providers:
  vertex:
    regions:
      default:
        models:
          - name: "gemini-3.8-flash"
            rate_key: "gemini-3.8-flash"
            rpm: 2_000
            tpm: 4_000_000
          - name: "gemini-3.5-flash-lite"
            rate_key: "gemini-3.5-flash-lite"
            rpm: 4_000
            tpm: 8_000_000
          - name: "gemini-embedding-2"
            rate_key: "gemini-embedding-2"
            rpm: 3_000
            tpm: 5_000_000
      us-central1:
        models:
          - name: "gemini-4-carbon"
            rate_key: "gemini-4-carbon"
            rpm: 500
            tpm: 4_000_000
          - name: "gemini-4-neon"
            rate_key: "gemini-4-neon"
            rpm: 1_000
            tpm: 4_000_000
      europe-west4:
        models:
          - name: "gemini-4-carbon"
            rate_key: "gemini-4-carbon"
            rpm: 500
            tpm: 4_000_000
```

Works with speculative multi-region hedging (`hedge.enabled: true`) and both OpenAI (`/v1/chat/completions`, `/v1/responses`, `/v1/embeddings`) and Anthropic (`/v1/messages`) endpoints.
