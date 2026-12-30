package opus

import (
	"sync"

	"layeh.com/gopus"
	"layeh.com/gumble/gumble"
)

var Codec gumble.AudioCodec

const ID = 4

func init() {
	Codec = &generator{}
	gumble.RegisterAudioCodec(4, Codec)
}

// generator

type generator struct {
}

func (*generator) ID() int {
	return ID
}

func (*generator) NewEncoder() gumble.AudioEncoder {
	e, _ := gopus.NewEncoder(gumble.AudioSampleRate, gumble.AudioChannels, gopus.Voip)
	e.SetBitrate(gopus.BitrateMaximum)
	return &Encoder{
		Encoder: e,
	}
}

func (*generator) NewDecoder() gumble.AudioDecoder {
	d, _ := gopus.NewDecoder(gumble.AudioSampleRate, gumble.AudioChannels)
	return &Decoder{
		d,
	}
}

// encoder

type Encoder struct {
	*gopus.Encoder
	mu sync.Mutex
}

func (*Encoder) ID() int {
	return ID
}

func (e *Encoder) Encode(pcm []int16, mframeSize, maxDataBytes int) ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.Encoder.Encode(pcm, mframeSize, maxDataBytes)
}

// SetBitrate changes the Opus encoder bitrate. Safe to call while packets are
// being encoded (e.g. live bitrate change from the settings window).
func (e *Encoder) SetBitrate(bitrate int) {
	e.mu.Lock()
	e.Encoder.SetBitrate(bitrate)
	e.mu.Unlock()
}

func (e *Encoder) Reset() {
	e.mu.Lock()
	e.Encoder.ResetState()
	e.mu.Unlock()
}

// decoder

type Decoder struct {
	*gopus.Decoder
}

func (*Decoder) ID() int {
	return 4
}

func (d *Decoder) Decode(data []byte, frameSize int) ([]int16, error) {
	return d.Decoder.Decode(data, frameSize, false)
}

func (d *Decoder) Reset() {
	d.Decoder.ResetState()
}
