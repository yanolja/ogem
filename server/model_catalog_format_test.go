package server

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// 0.1/1e6 is 1.0000000000000001e-07 in float64. The list showed it as
// "0.00000010000000000000001", and the web UI read it back as a price.
func TestFormatPerTokenUSDStringDropsFloatNoise(t *testing.T) {
	assert.Equal(t, "0.0000001", formatPerTokenUSDString(0.1))
	assert.Equal(t, "0.0000002", formatPerTokenUSDString(0.2))
	assert.Equal(t, "0.0000021", formatPerTokenUSDString(2.1))
	assert.Equal(t, "0.000002", formatPerTokenUSDString(2))
	assert.Equal(t, "0.00000002", formatPerTokenUSDString(0.02))
	assert.Equal(t, "0.000075", formatPerTokenUSDString(75))
	assert.Equal(t, "0", formatPerTokenUSDString(0))
}

// A speech model takes text and returns audio; a transcription model takes audio and
// returns text. Neither is a chat model, and the web UI offered both in Chat.
func TestAudioModelsHaveOneWayModalities(t *testing.T) {
	in, out, _ := inferModelModalitiesAndParams("gpt-4o-mini-tts", "openai")
	assert.Equal(t, []string{"text"}, in)
	assert.Equal(t, []string{"audio"}, out)

	in, out, _ = inferModelModalitiesAndParams("tts-1-hd", "openai")
	assert.Equal(t, []string{"text"}, in)
	assert.Equal(t, []string{"audio"}, out)

	in, out, _ = inferModelModalitiesAndParams("gpt-4o-transcribe", "openai")
	assert.Equal(t, []string{"audio"}, in)
	assert.Equal(t, []string{"text"}, out)

	in, out, _ = inferModelModalitiesAndParams("whisper-1", "openai")
	assert.Equal(t, []string{"audio"}, in)
	assert.Equal(t, []string{"text"}, out)

	in, out, _ = inferModelModalitiesAndParams("gpt-5.4", "openai")
	assert.Equal(t, []string{"text", "image"}, in)
	assert.Equal(t, []string{"text"}, out)
}
