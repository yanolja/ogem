package provider

import (
	"math"
	"strings"

	"github.com/yanolja/ogem/openai"
)

const (
	constChatCompletionChunk = "chat.completion.chunk"
	constRoleAssistant       = "assistant"
	constRoleUser            = "user"
	constFinishStop          = "stop"
	constFinishLength        = "length"
	constFinishToolCalls     = "tool_calls"
	constFinishContentFilter = "content_filter"

	sseChunkSlabSize = 8
)

var (
	sseConstRoleAssistant       = constRoleAssistant
	sseConstRoleUser            = constRoleUser
	sseConstFinishStop          = constFinishStop
	sseConstFinishLength        = constFinishLength
	sseConstFinishToolCalls     = constFinishToolCalls
	sseConstFinishContentFilter = constFinishContentFilter
	sseConstEmptyString         = ""

	asciiByteStrings = [128]string{
		"\x00", "\x01", "\x02", "\x03", "\x04", "\x05", "\x06", "\x07",
		"\x08", "\t", "\n", "\x0b", "\x0c", "\r", "\x0e", "\x0f",
		"\x10", "\x11", "\x12", "\x13", "\x14", "\x15", "\x16", "\x17",
		"\x18", "\x19", "\x1a", "\x1b", "\x1c", "\x1d", "\x1e", "\x1f",
		" ", "!", "\"", "#", "$", "%", "&", "'",
		"(", ")", "*", "+", ",", "-", ".", "/",
		"0", "1", "2", "3", "4", "5", "6", "7",
		"8", "9", ":", ";", "<", "=", ">", "?",
		"@", "A", "B", "C", "D", "E", "F", "G",
		"H", "I", "J", "K", "L", "M", "N", "O",
		"P", "Q", "R", "S", "T", "U", "V", "W",
		"X", "Y", "Z", "[", "\\", "]", "^", "_",
		"`", "a", "b", "c", "d", "e", "f", "g",
		"h", "i", "j", "k", "l", "m", "n", "o",
		"p", "q", "r", "s", "t", "u", "v", "w",
		"x", "y", "z", "{", "|", "}", "~", "\x7f",
	}
)

type sseChunkSlot struct {
	resp      openai.ChatCompletionStreamResponse
	choice    [1]openai.ChoiceDelta
	content   string
	reasoning string
}

type sseChunkSlab struct {
	slots [sseChunkSlabSize]sseChunkSlot
	used  int
}

func nextSSEChunkSlot(slab **sseChunkSlab) *sseChunkSlot {
	s := *slab
	if s == nil || s.used >= sseChunkSlabSize {
		s = &sseChunkSlab{}
		*slab = s
	}
	slot := &s.slots[s.used]
	s.used++
	return slot
}

type sseStringInterner struct {
	lastID          string
	lastObject      string
	lastModel       string
	lastFingerprint string
}

func (in *sseStringInterner) internID(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	if string(b) == in.lastID {
		return in.lastID
	}
	s := string(b)
	in.lastID = s
	return s
}

func (in *sseStringInterner) internIDStr(s string) string {
	if s == "" {
		return ""
	}
	if s == in.lastID {
		return in.lastID
	}
	in.lastID = s
	return s
}

func (in *sseStringInterner) internObject(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	if string(b) == constChatCompletionChunk {
		return constChatCompletionChunk
	}
	if string(b) == in.lastObject {
		return in.lastObject
	}
	s := string(b)
	in.lastObject = s
	return s
}

func (in *sseStringInterner) internObjectStr(s string) string {
	if s == constChatCompletionChunk {
		return constChatCompletionChunk
	}
	if s == in.lastObject {
		return in.lastObject
	}
	in.lastObject = s
	return s
}

func (in *sseStringInterner) internModel(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	if string(b) == in.lastModel {
		return in.lastModel
	}
	s := string(b)
	in.lastModel = s
	return s
}

func (in *sseStringInterner) internModelStr(s string) string {
	if s == "" {
		return ""
	}
	if s == in.lastModel {
		return in.lastModel
	}
	in.lastModel = s
	return s
}

func (in *sseStringInterner) internFingerprint(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	if string(b) == in.lastFingerprint {
		return in.lastFingerprint
	}
	s := string(b)
	in.lastFingerprint = s
	return s
}

func (in *sseStringInterner) internFingerprintStr(s string) string {
	if s == "" {
		return ""
	}
	if s == in.lastFingerprint {
		return in.lastFingerprint
	}
	in.lastFingerprint = s
	return s
}

func internRoleBytes(b []byte) string {
	switch string(b) {
	case constRoleAssistant:
		return constRoleAssistant
	case constRoleUser:
		return constRoleUser
	case "":
		return ""
	default:
		return string(b)
	}
}

func internFinishReasonBytes(b []byte) string {
	switch string(b) {
	case constFinishStop:
		return constFinishStop
	case constFinishLength:
		return constFinishLength
	case constFinishToolCalls:
		return constFinishToolCalls
	case constFinishContentFilter:
		return constFinishContentFilter
	case "":
		return ""
	default:
		return string(b)
	}
}

// InternTokenBytes converts a streamed text token byte slice to a Go string
// without heap allocation for empty slices, all 128 single-byte ASCII tokens,
// and common short whitespace, punctuation, code, and English BPE tokens.
func InternTokenBytes(b []byte) string {
	n := len(b)
	if n == 0 {
		return ""
	}
	if n == 1 {
		if b[0] < 128 {
			return asciiByteStrings[b[0]]
		}
		return string(b)
	}
	if n <= 6 {
		switch string(b) {
		case "\n\n":
			return "\n\n"
		case "\r\n":
			return "\r\n"
		case "  ":
			return "  "
		case "   ":
			return "   "
		case "    ":
			return "    "
		case ", ":
			return ", "
		case ". ":
			return ". "
		case ": ":
			return ": "
		case "; ":
			return "; "
		case "! ":
			return "! "
		case "? ":
			return "? "
		case " -":
			return " -"
		case "- ":
			return "- "
		case " (":
			return " ("
		case ") ":
			return ") "
		case " \"":
			return " \""
		case "\" ":
			return "\" "
		case " '":
			return " '"
		case "\n-":
			return "\n-"
		case "\n*":
			return "\n*"
		case "\n1":
			return "\n1"
		case "```":
			return "```"
		case "```\n":
			return "```\n"
		case "**":
			return "**"
		case " the":
			return " the"
		case " to":
			return " to"
		case " a":
			return " a"
		case " of":
			return " of"
		case " and":
			return " and"
		case " in":
			return " in"
		case " is":
			return " is"
		case " for":
			return " for"
		case " that":
			return " that"
		case " with":
			return " with"
		case " on":
			return " on"
		case " it":
			return " it"
		case " as":
			return " as"
		case " be":
			return " be"
		case " you":
			return " you"
		case " this":
			return " this"
		case " are":
			return " are"
		case " or":
			return " or"
		case " an":
			return " an"
		case " from":
			return " from"
		case " by":
			return " by"
		case " not":
			return " not"
		case " at":
			return " at"
		case " we":
			return " we"
		case " can":
			return " can"
		case " have":
			return " have"
		case " has":
			return " has"
		case " will":
			return " will"
		case " your":
			return " your"
		case " was":
			return " was"
		case " were":
			return " were"
		case " but":
			return " but"
		case " they":
			return " they"
		case " their":
			return " their"
		case " which":
			return " which"
		case " one":
			return " one"
		case " all":
			return " all"
		case " would":
			return " would"
		case " there":
			return " there"
		case " what":
			return " what"
		case " so":
			return " so"
		case " up":
			return " up"
		case " out":
			return " out"
		case " if":
			return " if"
		case " about":
			return " about"
		case " who":
			return " who"
		case " get":
			return " get"
		case " go":
			return " go"
		case " me":
			return " me"
		case " when":
			return " when"
		case " make":
			return " make"
		case " like":
			return " like"
		case " time":
			return " time"
		case " just":
			return " just"
		case " know":
			return " know"
		case " take":
			return " take"
		case " into":
			return " into"
		case " some":
			return " some"
		case " could":
			return " could"
		case " them":
			return " them"
		case " see":
			return " see"
		case " other":
			return " other"
		case " than":
			return " than"
		case " then":
			return " then"
		case " now":
			return " now"
		case " only":
			return " only"
		case " its":
			return " its"
		case " also":
			return " also"
		case " use":
			return " use"
		case " how":
			return " how"
		case " our":
			return " our"
		case " new":
			return " new"
		case " any":
			return " any"
		case "The":
			return "The"
		case "In":
			return "In"
		case "To":
			return "To"
		case "It":
			return "It"
		case "If":
			return "If"
		case "This":
			return "This"
		case "For":
			return "For"
		case "We":
			return "We"
		case "You":
			return "You"
		case "And":
			return "And"
		case "But":
			return "But"
		case "Not":
			return "Not"
		case "Yes":
			return "Yes"
		case "No":
			return "No"
		case "true":
			return "true"
		case "false":
			return "false"
		case "null":
			return "null"
		case "done.":
			return "done."
		case "func":
			return "func"
		case "return":
			return "return"
		case "if":
			return "if"
		case "else":
			return "else"
		case "for":
			return "for"
		case "var":
			return "var"
		case "const":
			return "const"
		case "type":
			return "type"
		case "import":
			return "import"
		case "nil":
			return "nil"
		case "err":
			return "err"
		case "error":
			return "error"
		case "string":
			return "string"
		case "int":
			return "int"
		case "bool":
			return "bool"
		case "()":
			return "()"
		case "{}":
			return "{}"
		case "[]":
			return "[]"
		case " == ":
			return " == "
		case " != ":
			return " != "
		case " := ":
			return " := "
		case " = ":
			return " = "
		}
	}
	return string(b)
}

func copyBytesToString(b []byte) string {
	return InternTokenBytes(b)
}

func internRolePtr(s string) *string {
	switch s {
	case constRoleAssistant:
		return &sseConstRoleAssistant
	case constRoleUser:
		return &sseConstRoleUser
	case "":
		return &sseConstEmptyString
	default:
		v := s
		return &v
	}
}

func internFinishReasonPtr(s string) *string {
	switch s {
	case constFinishStop:
		return &sseConstFinishStop
	case constFinishLength:
		return &sseConstFinishLength
	case constFinishToolCalls:
		return &sseConstFinishToolCalls
	case constFinishContentFilter:
		return &sseConstFinishContentFilter
	case "":
		return &sseConstEmptyString
	default:
		v := s
		return &v
	}
}

func skipJSONWS(b []byte, i int) int {
	if i < len(b) && b[i] > ' ' {
		return i
	}
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

func matchJSONNull(b []byte, i int) (int, bool) {
	if i+4 <= len(b) && b[i] == 'n' && b[i+1] == 'u' && b[i+2] == 'l' && b[i+3] == 'l' {
		return i + 4, true
	}
	return i, false
}

// ScanJSONStringBytes scans a JSON string literal starting at b[i] == '"'.
// For strings without escape sequences it returns a zero-alloc subslice of b.
// For simple JSON escapes (\", \\, \/, \b, \f, \n, \r, \t) it unescapes into unescapeBuf.
// Returns ok=false on malformed strings or \uXXXX escapes so callers can fall back to full JSON decode.
func ScanJSONStringBytes(b []byte, i int, unescapeBuf *[]byte) ([]byte, int, bool) {
	n := len(b)
	if i >= n || b[i] != '"' {
		return nil, 0, false
	}
	i++
	start := i
	for i < n {
		c := b[i]
		if c == '"' {
			return b[start:i], i + 1, true
		}
		if c == '\\' {
			buf := (*unescapeBuf)[:0]
			buf = append(buf, b[start:i]...)
			for i < n {
				ch := b[i]
				if ch == '"' {
					*unescapeBuf = buf
					return buf, i + 1, true
				}
				if ch < 0x20 {
					return nil, 0, false
				}
				if ch != '\\' {
					buf = append(buf, ch)
					i++
					continue
				}
				i++
				if i >= n {
					return nil, 0, false
				}
				switch b[i] {
				case '"', '\\', '/':
					buf = append(buf, b[i])
				case 'b':
					buf = append(buf, '\b')
				case 'f':
					buf = append(buf, '\f')
				case 'n':
					buf = append(buf, '\n')
				case 'r':
					buf = append(buf, '\r')
				case 't':
					buf = append(buf, '\t')
				default:
					// \uXXXX or invalid escape -> fall back to goccy/go-json
					return nil, 0, false
				}
				i++
			}
			return nil, 0, false
		}
		if c < 0x20 {
			return nil, 0, false
		}
		i++
	}
	return nil, 0, false
}

func scanJSONInt64(b []byte, i int) (int64, int, bool) {
	n := len(b)
	if i >= n {
		return 0, 0, false
	}
	neg := false
	if b[i] == '-' {
		neg = true
		i++
		if i >= n {
			return 0, 0, false
		}
	}
	if b[i] < '0' || b[i] > '9' {
		return 0, 0, false
	}
	if b[i] == '0' && i+1 < n && b[i+1] >= '0' && b[i+1] <= '9' {
		return 0, 0, false
	}
	var val uint64
	for i < n && b[i] >= '0' && b[i] <= '9' {
		d := uint64(b[i] - '0')
		if val > (math.MaxInt64-d)/10 {
			return 0, 0, false
		}
		val = val*10 + d
		i++
	}
	if i < n && (b[i] == '.' || b[i] == 'e' || b[i] == 'E') {
		return 0, 0, false
	}
	if neg {
		return -int64(val), i, true
	}
	return int64(val), i, true
}

// fastParseOpenAISSEChunk parses the common single-choice text/reasoning OpenAI SSE chunk
// without reflection or encoding/json overhead. Returns handled=false for any complex
// chunk (tool_calls, usage, logprobs, audio, multi-choice, \u escapes) or malformed JSON
// so the caller seamlessly falls back to strict goccy/go-json decoding.
func fastParseOpenAISSEChunk(
	raw []byte,
	intern *sseStringInterner,
	slab **sseChunkSlab,
	unescapeBuf *[]byte,
) (resp *openai.ChatCompletionStreamResponse, hasFinish bool, handled bool) {
	n := len(raw)
	i := skipJSONWS(raw, 0)
	if i >= n || raw[i] != '{' {
		return nil, false, false
	}
	i = skipJSONWS(raw, i+1)

	var (
		id          string
		object      string
		created     int64
		model       string
		fingerprint string

		hasChoices      bool
		choiceCount     int
		choiceIndex     int32
		hasRole         bool
		roleStr         string
		hasContent      bool
		contentStr      string
		hasReasoning    bool
		reasoningStr    string
		hasAltReason    bool
		altReasonStr    string
		hasFinishReason bool
		finishReasonStr string
	)

	if i < n && raw[i] == '}' {
		i = skipJSONWS(raw, i+1)
		if i != n {
			return nil, false, false
		}
		slot := nextSSEChunkSlot(slab)
		return &slot.resp, false, true
	}

	for {
		keyBytes, nextI, ok := ScanJSONStringBytes(raw, i, unescapeBuf)
		if !ok {
			return nil, false, false
		}
		i = skipJSONWS(raw, nextI)
		if i >= n || raw[i] != ':' {
			return nil, false, false
		}
		i = skipJSONWS(raw, i+1)
		if i >= n {
			return nil, false, false
		}

		switch string(keyBytes) {
		case "id":
			if next, isNull := matchJSONNull(raw, i); isNull {
				i = next
			} else {
				val, next, ok := ScanJSONStringBytes(raw, i, unescapeBuf)
				if !ok {
					return nil, false, false
				}
				id = intern.internID(val)
				i = next
			}
		case "object":
			if next, isNull := matchJSONNull(raw, i); isNull {
				i = next
			} else {
				val, next, ok := ScanJSONStringBytes(raw, i, unescapeBuf)
				if !ok {
					return nil, false, false
				}
				object = intern.internObject(val)
				i = next
			}
		case "created":
			if next, isNull := matchJSONNull(raw, i); isNull {
				i = next
			} else {
				v, next, ok := scanJSONInt64(raw, i)
				if !ok {
					return nil, false, false
				}
				created = v
				i = next
			}
		case "model":
			if next, isNull := matchJSONNull(raw, i); isNull {
				i = next
			} else {
				val, next, ok := ScanJSONStringBytes(raw, i, unescapeBuf)
				if !ok {
					return nil, false, false
				}
				model = intern.internModel(val)
				i = next
			}
		case "system_fingerprint":
			if next, isNull := matchJSONNull(raw, i); isNull {
				i = next
			} else {
				val, next, ok := ScanJSONStringBytes(raw, i, unescapeBuf)
				if !ok {
					return nil, false, false
				}
				fingerprint = intern.internFingerprint(val)
				i = next
			}
		case "service_tier", "usage":
			next, isNull := matchJSONNull(raw, i)
			if !isNull {
				return nil, false, false
			}
			i = next
		case "obfuscation":
			if next, isNull := matchJSONNull(raw, i); isNull {
				i = next
			} else {
				_, next, ok := ScanJSONStringBytes(raw, i, unescapeBuf)
				if !ok {
					return nil, false, false
				}
				i = next
			}
		case "choices":
			if next, isNull := matchJSONNull(raw, i); isNull {
				i = next
			} else {
				if raw[i] != '[' {
					return nil, false, false
				}
				i = skipJSONWS(raw, i+1)
				if i >= n {
					return nil, false, false
				}
				hasChoices = true
				if raw[i] == ']' {
					i++
				} else {
					if raw[i] != '{' {
						return nil, false, false
					}
					choiceCount = 1
					i = skipJSONWS(raw, i+1)
					if i < n && raw[i] == '}' {
						i++
					} else {
						for {
							ckey, cnext, cok := ScanJSONStringBytes(raw, i, unescapeBuf)
							if !cok {
								return nil, false, false
							}
							i = skipJSONWS(raw, cnext)
							if i >= n || raw[i] != ':' {
								return nil, false, false
							}
							i = skipJSONWS(raw, i+1)
							if i >= n {
								return nil, false, false
							}
							switch string(ckey) {
							case "index":
								v, next, ok := scanJSONInt64(raw, i)
								if !ok || v < math.MinInt32 || v > math.MaxInt32 {
									return nil, false, false
								}
								choiceIndex = int32(v)
								i = next
							case "logprobs":
								next, isNull := matchJSONNull(raw, i)
								if !isNull {
									return nil, false, false
								}
								i = next
							case "finish_reason":
								if next, isNull := matchJSONNull(raw, i); isNull {
									i = next
								} else {
									val, next, ok := ScanJSONStringBytes(raw, i, unescapeBuf)
									if !ok {
										return nil, false, false
									}
									hasFinishReason = true
									finishReasonStr = internFinishReasonBytes(val)
									i = next
								}
							case "delta":
								if next, isNull := matchJSONNull(raw, i); isNull {
									i = next
								} else {
									if raw[i] != '{' {
										return nil, false, false
									}
									i = skipJSONWS(raw, i+1)
									if i < n && raw[i] == '}' {
										i++
									} else {
										for {
											dkey, dnext, dok := ScanJSONStringBytes(raw, i, unescapeBuf)
											if !dok {
												return nil, false, false
											}
											i = skipJSONWS(raw, dnext)
											if i >= n || raw[i] != ':' {
												return nil, false, false
											}
											i = skipJSONWS(raw, i+1)
											if i >= n {
												return nil, false, false
											}
											switch string(dkey) {
											case "role":
												if next, isNull := matchJSONNull(raw, i); isNull {
													i = next
												} else {
													val, next, ok := ScanJSONStringBytes(raw, i, unescapeBuf)
													if !ok {
														return nil, false, false
													}
													hasRole = true
													roleStr = internRoleBytes(val)
													i = next
												}
											case "content":
												if next, isNull := matchJSONNull(raw, i); isNull {
													i = next
												} else {
													val, next, ok := ScanJSONStringBytes(raw, i, unescapeBuf)
													if !ok {
														return nil, false, false
													}
													hasContent = true
													contentStr = copyBytesToString(val)
													i = next
												}
											case "reasoning_content":
												if next, isNull := matchJSONNull(raw, i); isNull {
													i = next
												} else {
													val, next, ok := ScanJSONStringBytes(raw, i, unescapeBuf)
													if !ok {
														return nil, false, false
													}
													hasReasoning = true
													reasoningStr = copyBytesToString(val)
													i = next
												}
											case "reasoning":
												if next, isNull := matchJSONNull(raw, i); isNull {
													i = next
												} else {
													val, next, ok := ScanJSONStringBytes(raw, i, unescapeBuf)
													if !ok {
														return nil, false, false
													}
													hasAltReason = true
													altReasonStr = copyBytesToString(val)
													i = next
												}
											case "refusal", "tool_calls", "function_call", "audio", "thought_signature":
												next, isNull := matchJSONNull(raw, i)
												if !isNull {
													return nil, false, false
												}
												i = next
											default:
												return nil, false, false
											}
											i = skipJSONWS(raw, i)
											if i >= n {
												return nil, false, false
											}
											if raw[i] == ',' {
												i = skipJSONWS(raw, i+1)
												continue
											}
											if raw[i] == '}' {
												i++
												break
											}
											return nil, false, false
										}
									}
								}
							default:
								return nil, false, false
							}
							i = skipJSONWS(raw, i)
							if i >= n {
								return nil, false, false
							}
							if raw[i] == ',' {
								i = skipJSONWS(raw, i+1)
								continue
							}
							if raw[i] == '}' {
								i++
								break
							}
							return nil, false, false
						}
					}
					i = skipJSONWS(raw, i)
					if i >= n || raw[i] != ']' {
						// More than 1 choice or malformed array -> fallback.
						return nil, false, false
					}
					i++
				}
			}
		default:
			return nil, false, false
		}

		i = skipJSONWS(raw, i)
		if i >= n {
			return nil, false, false
		}
		if raw[i] == ',' {
			i = skipJSONWS(raw, i+1)
			continue
		}
		if raw[i] == '}' {
			i = skipJSONWS(raw, i+1)
			break
		}
		return nil, false, false
	}

	if i != n {
		return nil, false, false
	}

	slot := nextSSEChunkSlot(slab)
	slot.resp = openai.ChatCompletionStreamResponse{
		Id:                id,
		Object:            object,
		Created:           created,
		Model:             model,
		SystemFingerprint: fingerprint,
	}

	if hasChoices && choiceCount == 1 {
		slot.choice[0].Index = choiceIndex
		if hasRole {
			slot.choice[0].Delta.Role = internRolePtr(roleStr)
		}
		if hasContent {
			slot.content = contentStr
			slot.choice[0].Delta.Content = &slot.content
		}
		if hasReasoning {
			if reasoningStr == "" && hasAltReason && altReasonStr != "" {
				slot.reasoning = altReasonStr
			} else {
				slot.reasoning = reasoningStr
			}
			slot.choice[0].Delta.ReasoningContent = &slot.reasoning
		} else if hasAltReason {
			slot.reasoning = altReasonStr
			slot.choice[0].Delta.ReasoningContent = &slot.reasoning
		}
		if hasFinishReason {
			slot.choice[0].FinishReason = internFinishReasonPtr(finishReasonStr)
			if strings.TrimSpace(finishReasonStr) != "" {
				hasFinish = true
			}
		}
		slot.resp.Choices = slot.choice[:]
	}

	return &slot.resp, hasFinish, true
}
