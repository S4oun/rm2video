// Package ttskit is shared by the text-to-speech adapters that implement
// ports.SpeechSynth (qwentts, elevenlabs): WAV length, default voices,
// language detection and retries. Both adapters hand the
// pipeline 16-bit PCM WAV, whose length is read exactly from its header.
// See docs/adr/0010-local-tts.md.
package ttskit

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// ErrNotWAV means the audio is not a PCM WAV file this package can measure.
var ErrNotWAV = errors.New("not a PCM WAV file")

// EncodeWAV wraps raw little-endian PCM samples in a WAV header.
func EncodeWAV(pcm []byte, sampleRate, channels, bitsPerSample int) []byte {
	blockAlign := channels * bitsPerSample / 8
	out := make([]byte, 44, 44+len(pcm))
	copy(out[0:], "RIFF")
	binary.LittleEndian.PutUint32(out[4:], uint32(36+len(pcm)))
	copy(out[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(out[16:], 16)
	binary.LittleEndian.PutUint16(out[20:], 1) // PCM
	binary.LittleEndian.PutUint16(out[22:], uint16(channels))
	binary.LittleEndian.PutUint32(out[24:], uint32(sampleRate))
	binary.LittleEndian.PutUint32(out[28:], uint32(sampleRate*blockAlign))
	binary.LittleEndian.PutUint16(out[32:], uint16(blockAlign))
	binary.LittleEndian.PutUint16(out[34:], uint16(bitsPerSample))
	copy(out[36:], "data")
	binary.LittleEndian.PutUint32(out[40:], uint32(len(pcm)))
	return append(out, pcm...)
}

// WAVDuration returns the length in seconds of a PCM WAV file. It reads the
// fmt and data chunks and needs no decoding, so it is exact and cheap.
func WAVDuration(audio []byte) (float64, error) {
	if len(audio) < 12 || string(audio[0:4]) != "RIFF" || string(audio[8:12]) != "WAVE" {
		return 0, fmt.Errorf("%w: no RIFF/WAVE header (%d bytes)", ErrNotWAV, len(audio))
	}
	var sampleRate, blockAlign uint32
	for pos := 12; pos+8 <= len(audio); {
		id := string(audio[pos : pos+4])
		size := int(binary.LittleEndian.Uint32(audio[pos+4 : pos+8]))
		body := pos + 8
		switch id {
		case "fmt ":
			if size < 16 || body+16 > len(audio) {
				return 0, fmt.Errorf("%w: short fmt chunk", ErrNotWAV)
			}
			if format := binary.LittleEndian.Uint16(audio[body:]); format != 1 {
				return 0, fmt.Errorf("%w: audio format %d is not PCM", ErrNotWAV, format)
			}
			sampleRate = binary.LittleEndian.Uint32(audio[body+4:])
			blockAlign = uint32(binary.LittleEndian.Uint16(audio[body+12:]))
		case "data":
			if sampleRate == 0 || blockAlign == 0 {
				return 0, fmt.Errorf("%w: data chunk before a valid fmt chunk", ErrNotWAV)
			}
			if size > len(audio)-body {
				return 0, fmt.Errorf("%w: data chunk declares %d bytes, file has %d", ErrNotWAV, size, len(audio)-body)
			}
			if size == 0 || size%int(blockAlign) != 0 {
				return 0, fmt.Errorf("%w: %d data bytes is not a whole number of %d-byte frames", ErrNotWAV, size, blockAlign)
			}
			return float64(size) / float64(sampleRate*blockAlign), nil
		}
		pos = body + size + size%2 // chunks are word-aligned
	}
	return 0, fmt.Errorf("%w: no data chunk", ErrNotWAV)
}
