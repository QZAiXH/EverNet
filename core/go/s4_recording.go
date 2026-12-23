package core

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"time"
)

const (
	waveHeaderSize      = 44
	voiceBytesPerSecond = 16000 * 2
	voiceLimit          = voiceBytesPerSecond * 60
	voiceChunkLimit     = 64 << 10
)

type audioRecording struct {
	id, room       string
	sequence, size int
	wave           []byte
	expiry         *time.Timer
}

func (c *S4Chat) clearRecordingLocked() {
	if r := c.recording; r != nil {
		r.expiry.Stop()
		clear(r.wave)
		c.recording = nil
	}
}

// BeginAudioRecording reserves one bounded buffer per chat session. The WebView
// streams little-endian PCM16 mono at 16 kHz. Only the final length determines
// the WAV header. Expire abandoned recordings even if the page disappears.
func (c *S4Chat) BeginAudioRecording(ctx context.Context, room, mime string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil || c.ctx.Err() != nil || !validS3MatrixID(room, '!') || mime != "audio/wav" || c.recording != nil {
		return "", errInvalidS3Input
	}
	id := rand.Text()
	r := &audioRecording{id: id, room: room, wave: make([]byte, waveHeaderSize+voiceLimit)}
	c.recording = r
	r.expiry = time.AfterFunc(time.Minute+5*time.Second, func() { _ = c.CancelAudioRecording(c.ctx, id) })
	return id, nil
}

func (c *S4Chat) AppendAudioRecordingChunk(ctx context.Context, id string, sequence int, encoded string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.recording
	if r == nil || r.id != id {
		return errInvalidS3Input
	}
	if ctx.Err() != nil || c.ctx.Err() != nil || sequence != r.sequence || len(encoded) > base64.StdEncoding.EncodedLen(voiceChunkLimit) {
		c.clearRecordingLocked()
		return errInvalidS3Input
	}
	var chunk [voiceChunkLimit + 2]byte // includes possible trailing base64 padding
	n, err := base64.StdEncoding.Strict().Decode(chunk[:], []byte(encoded))
	defer clear(chunk[:])
	if err != nil || n == 0 || n%2 != 0 || n > voiceChunkLimit || r.size+n > voiceLimit {
		c.clearRecordingLocked()
		return errInvalidS3Input
	}
	copy(r.wave[waveHeaderSize+r.size:], chunk[:n])
	r.size += n
	r.sequence++
	return nil
}

func (c *S4Chat) CancelAudioRecording(_ context.Context, id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.recording == nil || c.recording.id != id {
		return errInvalidS3Input
	}
	c.clearRecordingLocked()
	return nil
}

func (c *S4Chat) FinishAudioRecordingAndSend(ctx context.Context, id, op string, durationMS int) (S3Operation, error) {
	c.mu.Lock()
	r := c.recording
	if r == nil || r.id != id {
		c.mu.Unlock()
		return S3Operation{}, errInvalidS3Input
	}
	c.recording = nil
	r.expiry.Stop()
	c.mu.Unlock()

	ctx, done := c.request(ctx)
	defer done()
	if ctx.Err() != nil || !validS3Segment(op) || durationMS <= 0 || durationMS > 60000 || durationMS != r.size*1000/voiceBytesPerSecond {
		clear(r.wave)
		return S3Operation{}, errInvalidS3Input
	}
	wave := r.wave[:waveHeaderSize+r.size]
	copy(wave, "RIFF")
	binary.LittleEndian.PutUint32(wave[4:], uint32(len(wave)-8))
	copy(wave[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(wave[16:], 16)
	binary.LittleEndian.PutUint16(wave[20:], 1)
	binary.LittleEndian.PutUint16(wave[22:], 1)
	binary.LittleEndian.PutUint32(wave[24:], 16000)
	binary.LittleEndian.PutUint32(wave[28:], voiceBytesPerSecond)
	binary.LittleEndian.PutUint16(wave[32:], 2)
	binary.LittleEndian.PutUint16(wave[34:], 16)
	copy(wave[36:], "data")
	binary.LittleEndian.PutUint32(wave[40:], uint32(r.size))
	return c.sendAttachment(ctx, r.room, op, "audio", "voice.wav", wave)
}
