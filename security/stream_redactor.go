package security

import (
	"sync"
	"unicode/utf8"
)

// DefaultStreamLookaheadBytes is the default bounded lookahead window retained by
// StreamPIIRedactor to catch PII split across streaming SSE token boundaries.
const DefaultStreamLookaheadBytes = 64

// StreamPIIRedactor incrementally detects and redacts PII across streaming text deltas
// (such as SSE chunks) using a bounded lookahead buffer.
type StreamPIIRedactor struct {
	masker         *PIIMasker
	lookaheadBytes int
	maxHoldback    int

	mu         sync.Mutex
	buf        string
	offset     int
	detections []PIIDetection
}

// NewStreamPIIRedactor constructs a streaming PII redactor backed by masker.
// If lookaheadBytes <= 0, DefaultStreamLookaheadBytes (64) is used.
// If masker is nil or disabled, Push/Flush pass chunks through immediately.
func NewStreamPIIRedactor(masker *PIIMasker, lookaheadBytes int) *StreamPIIRedactor {
	if lookaheadBytes <= 0 {
		lookaheadBytes = DefaultStreamLookaheadBytes
	}
	maxHoldback := lookaheadBytes * 2
	if maxHoldback < DefaultStreamLookaheadBytes {
		maxHoldback = DefaultStreamLookaheadBytes
	}
	return &StreamPIIRedactor{
		masker:         masker,
		lookaheadBytes: lookaheadBytes,
		maxHoldback:    maxHoldback,
	}
}

// Push appends chunk to the internal lookahead buffer and returns any safe,
// redacted prefix that can be flushed downstream immediately.
func (r *StreamPIIRedactor) Push(chunk string) string {
	if r == nil || chunk == "" {
		return ""
	}
	if r.masker == nil || r.masker.config == nil || !r.masker.config.Enabled {
		return chunk
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.buf += chunk
	if len(r.buf) <= r.lookaheadBytes {
		return ""
	}

	cut := r.computeSafeCut(r.buf)
	if cut <= 0 {
		return ""
	}

	prefix := r.buf[:cut]
	r.buf = r.buf[cut:]

	masked, detections, err := r.masker.maskText(prefix)
	if err != nil {
		// Fail safe: never lose offset accounting; still advance offset.
		r.offset += len(prefix)
		return prefix
	}
	r.recordDetectionsLocked(detections)
	r.offset += len(prefix)
	return masked
}

// Flush redacts and emits all remaining buffered bytes at the end of the stream.
// Safe to call multiple times; subsequent calls return "".
func (r *StreamPIIRedactor) Flush() string {
	if r == nil {
		return ""
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.buf == "" {
		return ""
	}

	remaining := r.buf
	r.buf = ""

	if r.masker == nil || r.masker.config == nil || !r.masker.config.Enabled {
		r.offset += len(remaining)
		return remaining
	}

	masked, detections, err := r.masker.maskText(remaining)
	if err != nil {
		r.offset += len(remaining)
		return remaining
	}
	r.recordDetectionsLocked(detections)
	r.offset += len(remaining)
	return masked
}

// Detections returns a copy of all PII detections observed across pushed chunks so far.
func (r *StreamPIIRedactor) Detections() []PIIDetection {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]PIIDetection, len(r.detections))
	copy(out, r.detections)
	return out
}

func (r *StreamPIIRedactor) recordDetectionsLocked(detections []PIIDetection) {
	for _, d := range detections {
		d.Position += r.offset
		r.detections = append(r.detections, d)
	}
}

func (r *StreamPIIRedactor) computeSafeCut(buf string) int {
	cut := len(buf) - r.lookaheadBytes
	cut = alignUTF8Start(buf, cut)

	extended := false
	// Pass 1: if a complete match straddles cut and ends strictly before len(buf),
	// extend cut to include the full match so it is redacted intact.
	for _, pattern := range r.masker.patterns {
		indices := pattern.regex.FindAllStringIndex(buf, -1)
		for _, idx := range indices {
			start, end := idx[0], idx[1]
			if start < cut && end > cut && end < len(buf) {
				cut = end
				extended = true
			}
		}
	}

	// Pass 2: if a match reaches the very end of buf, it may still be growing
	// (e.g. "alice@example.co" before "m"). Hold it back while within maxHoldback.
	if len(buf) < r.maxHoldback {
		for _, pattern := range r.masker.patterns {
			indices := pattern.regex.FindAllStringIndex(buf, -1)
			for _, idx := range indices {
				start, end := idx[0], idx[1]
				if start < cut && end == len(buf) {
					cut = start
					extended = false
				}
			}
		}
	}

	cut = alignUTF8Start(buf, cut)

	// Avoid splitting a non-whitespace token in half when not already aligned to a match boundary.
	if !extended && cut > 0 && cut < len(buf) && !isStreamDelimiter(buf[cut-1]) && !isStreamDelimiter(buf[cut]) {
		wsCut := cut
		for wsCut > 0 && !isStreamDelimiter(buf[wsCut-1]) {
			wsCut--
		}
		if wsCut > 0 && len(buf)-wsCut <= r.maxHoldback {
			cut = wsCut
		} else if wsCut == 0 && len(buf) <= r.maxHoldback {
			cut = 0
		}
	}

	return cut
}

func alignUTF8Start(s string, pos int) int {
	if pos <= 0 {
		return 0
	}
	if pos >= len(s) {
		return len(s)
	}
	for pos > 0 && !utf8.RuneStart(s[pos]) {
		pos--
	}
	return pos
}

func isStreamDelimiter(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}
