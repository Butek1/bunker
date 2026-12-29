package main

import (
	"encoding/binary"
	"testing"
	"time"
	"unsafe"
)

type staticUserResolver map[uint32]string

func (r staticUserResolver) ResolveUser(session uint32) (string, bool) {
	nick, ok := r[session]
	return nick, ok
}

func TestOnPlaybackVolume100(t *testing.T) {
	e := NewAudioEngine()
	e.SetResolver(staticUserResolver{1: "alice"})

	in := []int16{1000, -1000, 32767, -32768}
	e.AddIncoming(1, in)

	outBytes := make([]byte, len(in)*2)
	e.onPlayback(outBytes, len(in))
	out := unsafe.Slice((*int16)(unsafe.Pointer(&outBytes[0])), len(in))

	for i, want := range in {
		if out[i] != want {
			t.Fatalf("сэмпл %d: получено %d, ожидалось %d", i, out[i], want)
		}
	}
}

func captureFrame(t *testing.T, e *AudioEngine, samples []int16) {
	t.Helper()
	b := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(b[i*2:], uint16(s))
	}
	e.onCapture(nil, b, uint32(len(samples)))
}

func drainSelfBuf(e *AudioEngine) []int16 {
	e.mixMu.Lock()
	defer e.mixMu.Unlock()
	got := append([]int16(nil), e.selfBuf...)
	e.selfBuf = e.selfBuf[:0]
	return got
}

func assertSamples(t *testing.T, got, want []int16) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("длина буфера: получено %d, ожидалось %d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("сэмпл %d: получено %d, ожидалось %d", i, got[i], want[i])
		}
	}
}

func TestOnCaptureVADFadeIn(t *testing.T) {
	e := NewAudioEngine()
	e.SetVoiceSettings(VoiceModeVAD, -45, -35, 0)
	e.SetSelfListen(true)
	drainSelfBuf(e) // предзаполненный кадр тишины

	in := []int16{10000, 10000, 10000, 10000}
	captureFrame(t, e, in)
	want := []int16{0, 2500, 5000, 7500}
	assertSamples(t, drainSelfBuf(e), want)
	if !e.prevTransmitting {
		t.Fatal("после fade-in prevTransmitting должен быть true")
	}
}

func TestOnCaptureVADFadeOut(t *testing.T) {
	e := NewAudioEngine()
	e.SetVoiceSettings(VoiceModeVAD, -45, -35, 0)
	e.SetSelfListen(true)
	drainSelfBuf(e) // предзаполненный кадр тишины

	// Открываем VAD громким кадром (fade-in), затем сбрасываем прослушку.
	captureFrame(t, e, []int16{10000, 10000, 10000, 10000})
	drainSelfBuf(e)

	time.Sleep(time.Millisecond)
	quiet := []int16{100, 100, 100, 100}
	captureFrame(t, e, quiet)
	assertSamples(t, drainSelfBuf(e), []int16{75, 50, 25, 0})
	if e.prevTransmitting {
		t.Fatal("после fade-out prevTransmitting должен быть false")
	}

	// Следующий тихий кадр не отправляется в сеть, но в локальную прослушку
	// идёт нулевая тишина, чтобы поток воспроизведения не прерывался.
	captureFrame(t, e, quiet)
	assertSamples(t, drainSelfBuf(e), []int16{0, 0, 0, 0})
	if e.IsTransmitting() {
		t.Fatal("после закрытия VAD отправка должна быть остановлена")
	}
}

func TestOnCaptureVADFadeInLongFrame(t *testing.T) {
	e := NewAudioEngine()
	e.SetVoiceSettings(VoiceModeVAD, -45, -35, 0)
	e.SetSelfListen(true)
	drainSelfBuf(e) // предзаполненный кадр тишины

	in := make([]int16, 960)
	for i := range in {
		in[i] = 10000
	}
	captureFrame(t, e, in)
	got := drainSelfBuf(e)
	if len(got) != len(in) {
		t.Fatalf("длина буфера: получено %d, ожидалось %d", len(got), len(in))
	}
	for _, want := range []struct {
		idx int
		val int16
	}{{0, 0}, {480, 5000}, {959, 9989}} {
		if got[want.idx] != want.val {
			t.Fatalf("сэмпл %d: получено %d, ожидалось %d", want.idx, got[want.idx], want.val)
		}
	}
}
