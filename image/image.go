package image

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
)

type CacheManager interface {
	Get(ctx context.Context, key string) ([]byte, error)
	Set(ctx context.Context, key string, value []byte, ttl time.Duration) error
}

type Downloader struct {
	cache  CacheManager
	client *http.Client
	policy Policy
}

type ImageData struct {
	Data     []byte
	MimeType string
	Size     int64
}

// NewDownloader creates a Downloader configured with the fail-safe DefaultPolicy
// (HTTPS-only, public IPs only, 20 MiB limit, bounded redirects, raster image MIME allowlist).
func NewDownloader(cache CacheManager) *Downloader {
	return NewDownloaderWithPolicy(cache, DefaultPolicy())
}

// NewDownloaderWithPolicy creates a Downloader enforcing policy.
func NewDownloaderWithPolicy(cache CacheManager, policy Policy) *Downloader {
	p := policy.normalized()
	return &Downloader{
		cache:  cache,
		client: newHTTPClient(p),
		policy: p,
	}
}

// NewRequestBudget returns a fresh per-request *Budget initialized from d's policy.
func (d *Downloader) NewRequestBudget() *Budget {
	if d == nil {
		return NewBudget(DefaultMaxImagesPerRequest, DefaultMaxTotalImageBytes)
	}
	return NewBudget(d.policy.MaxImagesPerRequest, d.policy.MaxTotalBytes)
}

// Download fetches, validates, and budgets imageURL (alias of ProcessImageURL).
func (d *Downloader) Download(ctx context.Context, imageURL string) (*ImageData, error) {
	return d.ProcessImageURL(ctx, imageURL)
}

func (d *Downloader) ProcessImageURL(ctx context.Context, imageURL string) (*ImageData, error) {
	if strings.HasPrefix(imageURL, "data:") {
		return d.processDataURL(ctx, imageURL)
	}

	return d.downloadAndCache(ctx, imageURL)
}

func (d *Downloader) processDataURL(ctx context.Context, dataURL string) (*ImageData, error) {
	budget := BudgetFromContext(ctx)
	if budget != nil {
		if remImages, _ := budget.Remaining(); remImages <= 0 {
			return nil, fmt.Errorf("%w: image count limit exceeded", ErrImageBudgetExceeded)
		}
	}

	parts := strings.SplitN(dataURL, ",", 2)
	if len(parts) != 2 {
		return nil, fmt.Errorf("invalid data URL format")
	}

	header := parts[0]
	data := parts[1]

	var rawMime string
	if strings.Contains(header, ";") {
		mimeTypePart := strings.Split(header, ";")[0]
		rawMime = strings.TrimPrefix(mimeTypePart, "data:")
	} else {
		rawMime = strings.TrimPrefix(header, "data:")
	}

	mimeType, ok := normalizeImageMimeType(rawMime)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedMediaType, rawMime)
	}

	maxBytes := d.policy.MaxBytes
	var imageData []byte
	var err error

	if strings.Contains(header, "base64") {
		if int64(base64.StdEncoding.DecodedLen(len(data))) > maxBytes+3 {
			return nil, fmt.Errorf("%w: limit is %d bytes", ErrImageTooLarge, maxBytes)
		}
		imageData, err = base64.StdEncoding.DecodeString(data)
		if err != nil {
			return nil, fmt.Errorf("failed to decode base64 data: %w", err)
		}
	} else {
		if int64(len(data)) > maxBytes {
			return nil, fmt.Errorf("%w: limit is %d bytes", ErrImageTooLarge, maxBytes)
		}
		imageData = []byte(data)
	}

	if int64(len(imageData)) > maxBytes {
		return nil, fmt.Errorf("%w: limit is %d bytes", ErrImageTooLarge, maxBytes)
	}

	if budget != nil {
		if err := budget.Consume(int64(len(imageData))); err != nil {
			return nil, err
		}
	}

	return &ImageData{
		Data:     imageData,
		MimeType: mimeType,
		Size:     int64(len(imageData)),
	}, nil
}

func (d *Downloader) downloadAndCache(ctx context.Context, imageURL string) (*ImageData, error) {
	if _, err := validateURL(imageURL, d.policy); err != nil {
		return nil, err
	}

	budget := BudgetFromContext(ctx)
	cacheKey := d.generateCacheKey(imageURL)

	if d.cache != nil {
		if cached, err := d.cache.Get(ctx, cacheKey); err == nil {
			if img, err := d.deserializeImageData(cached); err == nil {
				if budget != nil {
					if err := budget.Consume(img.Size); err != nil {
						return nil, err
					}
				}
				return img, nil
			}
		}
	}

	if budget != nil {
		if remImages, _ := budget.Remaining(); remImages <= 0 {
			return nil, fmt.Errorf("%w: image count limit exceeded", ErrImageBudgetExceeded)
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, imageURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := d.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to download image: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to download image: HTTP %d", resp.StatusCode)
	}

	mimeType, ok := normalizeImageMimeType(resp.Header.Get("Content-Type"))
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedMediaType, resp.Header.Get("Content-Type"))
	}

	maxBytes := d.policy.MaxBytes
	if resp.ContentLength > maxBytes {
		return nil, fmt.Errorf("%w: content length %d exceeds limit %d", ErrImageTooLarge, resp.ContentLength, maxBytes)
	}

	readLimit := maxBytes
	cappedByBudget := false
	if budget != nil {
		remImages, remBytes := budget.Remaining()
		if remImages <= 0 {
			return nil, fmt.Errorf("%w: image count limit exceeded", ErrImageBudgetExceeded)
		}
		if resp.ContentLength >= 0 && resp.ContentLength > remBytes {
			return nil, fmt.Errorf("%w: content length %d exceeds remaining budget %d", ErrImageBudgetExceeded, resp.ContentLength, remBytes)
		}
		if remBytes < readLimit {
			readLimit = remBytes
			cappedByBudget = true
		}
	}

	limited := io.LimitReader(resp.Body, readLimit+1)
	imageData, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("failed to read image data: %w", err)
	}
	if int64(len(imageData)) > maxBytes {
		return nil, fmt.Errorf("%w: response exceeds %d bytes", ErrImageTooLarge, maxBytes)
	}
	if cappedByBudget && int64(len(imageData)) > readLimit {
		return nil, fmt.Errorf("%w: response exceeds remaining byte budget %d", ErrImageBudgetExceeded, readLimit)
	}

	if err := validateSniffedContent(imageData, mimeType); err != nil {
		return nil, err
	}

	if budget != nil {
		if err := budget.Consume(int64(len(imageData))); err != nil {
			return nil, err
		}
	}

	result := &ImageData{
		Data:     imageData,
		MimeType: mimeType,
		Size:     int64(len(imageData)),
	}

	if d.cache != nil {
		if serialized, err := d.serializeImageData(result); err == nil {
			// Best-effort cache population; download already succeeded.
			_ = d.cache.Set(ctx, cacheKey, serialized, d.policy.effectiveCacheTTL())
		}
	}

	return result, nil
}

func (d *Downloader) generateCacheKey(imageURL string) string {
	hasher := sha256.New()
	hasher.Write([]byte(imageURL))
	hash := hex.EncodeToString(hasher.Sum(nil))
	return fmt.Sprintf("ogem:image:%s", hash)
}

func (d *Downloader) serializeImageData(img *ImageData) ([]byte, error) {
	header := fmt.Sprintf("%s:%d:", img.MimeType, img.Size)
	result := make([]byte, len(header)+len(img.Data))
	copy(result, []byte(header))
	copy(result[len(header):], img.Data)
	return result, nil
}

func (d *Downloader) deserializeImageData(data []byte) (*ImageData, error) {
	headerEnd := -1
	colonCount := 0
	for i, b := range data {
		if b == ':' {
			colonCount++
			if colonCount == 2 {
				headerEnd = i
				break
			}
		}
	}

	if headerEnd == -1 {
		return nil, fmt.Errorf("invalid cached image data format")
	}

	header := string(data[:headerEnd])
	parts := strings.Split(header, ":")
	if len(parts) != 2 {
		return nil, fmt.Errorf("invalid cached image header format")
	}

	mimeType, ok := normalizeImageMimeType(parts[0])
	if !ok {
		return nil, fmt.Errorf("invalid cached image mime type")
	}
	imageData := data[headerEnd+1:]
	if int64(len(imageData)) > d.policy.MaxBytes {
		return nil, ErrImageTooLarge
	}

	return &ImageData{
		Data:     imageData,
		MimeType: mimeType,
		Size:     int64(len(imageData)),
	}, nil
}

// allowedImageMimeTypes is the closed set of raster image media types permitted by Ogem.
var allowedImageMimeTypes = map[string]struct{}{
	"image/jpeg": {},
	"image/png":  {},
	"image/gif":  {},
	"image/webp": {},
	"image/bmp":  {},
	"image/tiff": {},
	"image/avif": {},
}

func normalizeImageMimeType(raw string) (string, bool) {
	if raw == "" {
		return "", false
	}
	mediaType, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return "", false
	}
	mediaType = strings.ToLower(mediaType)
	_, ok := allowedImageMimeTypes[mediaType]
	return mediaType, ok
}

// validateSniffedContent verifies that data begins with a real image file signature
// consistent with the declared raster image media type.
func validateSniffedContent(data []byte, declaredMime string) error {
	if len(data) == 0 {
		return fmt.Errorf("%w: empty image body", ErrUnsupportedMediaType)
	}
	switch declaredMime {
	case "image/tiff":
		if len(data) >= 4 && ((data[0] == 'I' && data[1] == 'I' && data[2] == 0x2a && data[3] == 0x00) ||
			(data[0] == 'M' && data[1] == 'M' && data[2] == 0x00 && data[3] == 0x2a)) {
			return nil
		}
		return fmt.Errorf("%w: body does not match image/tiff signature", ErrUnsupportedMediaType)
	case "image/avif":
		if len(data) >= 12 && string(data[4:8]) == "ftyp" {
			return nil
		}
		return fmt.Errorf("%w: body does not match image/avif signature", ErrUnsupportedMediaType)
	default:
		detected, _, _ := mime.ParseMediaType(http.DetectContentType(data))
		detected = strings.ToLower(detected)
		if !IsImageMimeType(detected) {
			return fmt.Errorf("%w: body detected as %q", ErrUnsupportedMediaType, detected)
		}
		return nil
	}
}

// IsImageMimeType reports whether mimeType belongs to the closed allowlist of raster image types.
func IsImageMimeType(mimeType string) bool {
	_, ok := normalizeImageMimeType(mimeType)
	return ok
}

func ConvertToBase64DataURL(img *ImageData) string {
	encoded := base64.StdEncoding.EncodeToString(img.Data)
	return fmt.Sprintf("data:%s;base64,%s", img.MimeType, encoded)
}
