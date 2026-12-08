package image

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

const (
	// DefaultMaxImagesPerRequest caps the number of images processed within a
	// single inbound request (including data URLs, cache hits, and fresh fetches).
	DefaultMaxImagesPerRequest = 16

	// DefaultMaxTotalImageBytes caps the cumulative image bytes processed within
	// a single inbound request (40 MiB).
	DefaultMaxTotalImageBytes int64 = 40 << 20
)

// ErrImageBudgetExceeded indicates a request exceeded its cumulative per-request
// image count or total byte budget.
var ErrImageBudgetExceeded = errors.New("request image budget exceeded")

type budgetContextKey struct{}

// Budget is a thread-safe per-request accounting black box that bounds both the
// total number of images and cumulative image bytes processed for one request
// across data URLs, cache hits, and fresh downloads.
type Budget struct {
	mu            sync.Mutex
	maxImages     int
	maxTotalBytes int64
	usedImages    int
	usedBytes     int64
}

// NewBudget constructs a Budget with safe production defaults applied whenever
// maxImages <= 0 or maxTotalBytes <= 0.
func NewBudget(maxImages int, maxTotalBytes int64) *Budget {
	if maxImages <= 0 {
		maxImages = DefaultMaxImagesPerRequest
	}
	if maxTotalBytes <= 0 {
		maxTotalBytes = DefaultMaxTotalImageBytes
	}
	return &Budget{
		maxImages:     maxImages,
		maxTotalBytes: maxTotalBytes,
	}
}

// Consume atomically charges one image slot and sizeBytes against the budget.
// It fails closed without mutating counters if the count or byte limit would be
// exceeded, or if sizeBytes is negative.
func (b *Budget) Consume(sizeBytes int64) error {
	if b == nil {
		return nil
	}
	if sizeBytes < 0 {
		return fmt.Errorf("%w: negative image size", ErrImageBudgetExceeded)
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	maxImages := b.maxImages
	if maxImages <= 0 {
		maxImages = DefaultMaxImagesPerRequest
	}
	maxTotalBytes := b.maxTotalBytes
	if maxTotalBytes <= 0 {
		maxTotalBytes = DefaultMaxTotalImageBytes
	}

	if b.usedImages+1 > maxImages {
		return fmt.Errorf("%w: image count limit %d exceeded", ErrImageBudgetExceeded, maxImages)
	}
	if sizeBytes > maxTotalBytes-b.usedBytes {
		return fmt.Errorf("%w: total byte limit %d exceeded", ErrImageBudgetExceeded, maxTotalBytes)
	}

	b.usedImages++
	b.usedBytes += sizeBytes
	return nil
}

// Remaining reports the currently unconsumed image count and byte allowance
// without mutating the budget.
func (b *Budget) Remaining() (remainingImages int, remainingBytes int64) {
	if b == nil {
		return DefaultMaxImagesPerRequest, DefaultMaxTotalImageBytes
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	maxImages := b.maxImages
	if maxImages <= 0 {
		maxImages = DefaultMaxImagesPerRequest
	}
	maxTotalBytes := b.maxTotalBytes
	if maxTotalBytes <= 0 {
		maxTotalBytes = DefaultMaxTotalImageBytes
	}

	remImages := maxImages - b.usedImages
	if remImages < 0 {
		remImages = 0
	}
	remBytes := maxTotalBytes - b.usedBytes
	if remBytes < 0 {
		remBytes = 0
	}
	return remImages, remBytes
}

// WithBudget attaches b to ctx so Downloader enforces cumulative per-request limits.
func WithBudget(ctx context.Context, b *Budget) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, budgetContextKey{}, b)
}

// BudgetFromContext returns the *Budget attached to ctx via WithBudget, or nil
// when no per-request budget was attached.
func BudgetFromContext(ctx context.Context) *Budget {
	if ctx == nil {
		return nil
	}
	b, _ := ctx.Value(budgetContextKey{}).(*Budget)
	return b
}
