package provider

import (
	"context"

	"github.com/yanolja/ogem/openai"
)

// RerankEndpoint is an optional capability interface implemented by providers
// that support document reranking (e.g., Cohere /v2/rerank).
type RerankEndpoint interface {
	Rerank(ctx context.Context, req *openai.RerankRequest) (*openai.RerankResponse, error)
}

// BatchEndpoint is an optional capability interface implemented by providers
// that expose an OpenAI-compatible Batch API (/v1/batches).
type BatchEndpoint interface {
	CreateBatch(ctx context.Context, req *openai.CreateBatchRequest) (*openai.BatchObject, error)
	GetBatch(ctx context.Context, batchID string) (*openai.BatchObject, error)
	ListBatches(ctx context.Context, after *string, limit *int32) (*openai.BatchListResponse, error)
	CancelBatch(ctx context.Context, batchID string) (*openai.BatchObject, error)
}

// TextCompletionEndpoint is an optional capability interface implemented by
// providers that natively support legacy text completions (/v1/completions).
type TextCompletionEndpoint interface {
	GenerateCompletion(ctx context.Context, req *openai.LegacyCompletionRequest) (*openai.LegacyCompletionResponse, error)
}

// ImageEditEndpoint is an optional capability interface implemented by
// providers that natively support multipart image edits (/v1/images/edits).
type ImageEditEndpoint interface {
	EditImage(ctx context.Context, req *openai.ImageEditRequest) (*openai.ImageGenerationResponse, error)
}

// FileStagingEndpoint is an optional capability interface implemented by
// providers that support uploading local files to upstream storage for
// Batch/Fine-Tuning jobs and downloading upstream result file contents.
type FileStagingEndpoint interface {
	UploadUpstreamFile(ctx context.Context, filename string, purpose string, content []byte) (string, error)
	DownloadUpstreamFileContent(ctx context.Context, upstreamFileID string) ([]byte, error)
}
