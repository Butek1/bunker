//go:build !windows

package main

import (
	"errors"
	"sync"
)

// windowAudioCapture — заглушка для платформ без WASAPI Process Loopback.
type windowAudioCapture struct {
	pipePath string
	stopOnce sync.Once
	stopFn   func()
}

func (c *windowAudioCapture) PipePath() string {
	if c == nil {
		return ""
	}
	return c.pipePath
}

func (c *windowAudioCapture) Stop() {
	if c == nil {
		return
	}
	c.stopOnce.Do(func() {
		if c.stopFn != nil {
			c.stopFn()
		}
	})
}

func findWindowPIDByTitle(string) uint32 {
	return 0
}

func startWindowAudioCapture(pid uint32) (*windowAudioCapture, error) {
	if pid == 0 {
		return nil, errors.New("некорректный PID окна для захвата звука")
	}
	return nil, errors.New("захват звука окна доступен только в Windows")
}
