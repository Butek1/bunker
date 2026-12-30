package gumble

import (
	"sync"
	"time"
)

// Config holds the Mumble configuration used by Client. A single Config should
// not be shared between multiple Client instances.
type Config struct {
	// User name used when authenticating with the server.
	Username string
	// Password used when authenticating with the server. A password is not
	// usually required to connect to a server.
	Password string
	// The initial access tokens to the send to the server. Access tokens can be
	// resent to the server using:
	//  client.Send(config.Tokens)
	Tokens AccessTokens

	// Version is the protocol version announced to the server in the initial
	// handshake. If zero, ClientVersion is used.
	Version uint32

	// ForceTCP disables UDP audio transport and sends voice only over
	// TLS/TCP. This fork already tunnels all audio over TLS/TCP; the flag is
	// preserved for compatibility and future UDP transport support.
	ForceTCP bool

	// AudioInterval is the interval at which audio packets are sent. Valid
	// values are: 10ms, 20ms, 40ms, and 60ms.
	AudioInterval time.Duration
	// AudioDataBytes is the number of bytes that an audio frame can use.
	AudioDataBytes int

	// audioMu guards live updates of audio parameters while the outgoing
	// audio goroutine is encoding packets.
	audioMu sync.RWMutex

	// The event listeners used when client events are triggered.
	Listeners      Listeners
	AudioListeners AudioListeners
}

// NewConfig returns a new Config struct with default values set.
func NewConfig() *Config {
	return &Config{
		AudioInterval:  AudioDefaultInterval,
		AudioDataBytes: AudioDefaultDataBytes,
	}
}

// Attach is an alias of c.Listeners.Attach.
func (c *Config) Attach(l EventListener) Detacher {
	return c.Listeners.Attach(l)
}

// AttachAudio is an alias of c.AudioListeners.Attach.
func (c *Config) AttachAudio(l AudioListener) Detacher {
	return c.AudioListeners.Attach(l)
}

// SetAudioInterval updates the outgoing audio interval in a thread-safe way.
func (c *Config) SetAudioInterval(interval time.Duration) {
	c.audioMu.Lock()
	c.AudioInterval = interval
	c.audioMu.Unlock()
}

// SetAudioDataBytes updates the maximum outgoing audio payload size in a
// thread-safe way so live bitrate changes do not race with packet encoding.
func (c *Config) SetAudioDataBytes(n int) {
	c.audioMu.Lock()
	c.AudioDataBytes = n
	c.audioMu.Unlock()
}

// audioDataBytes returns the current maximum outgoing audio payload size.
func (c *Config) audioDataBytes() int {
	c.audioMu.RLock()
	n := c.AudioDataBytes
	c.audioMu.RUnlock()
	return n
}

// AudioFrameSize returns the appropriate audio frame size, based off of the
// audio interval.
func (c *Config) AudioFrameSize() int {
	c.audioMu.RLock()
	interval := c.AudioInterval
	c.audioMu.RUnlock()
	return int(interval/AudioDefaultInterval) * AudioDefaultFrameSize
}
