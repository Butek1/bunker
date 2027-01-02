package main

import (
	"encoding/binary"
	"testing"
	"time"
	"unsafe"

	"layeh.com/gumble/gumble"
)

type staticUserResolver map[uint32]string

func (r staticUserResolver) ResolveUser(session uint32) (string, bool) {
	nick, ok := r[session]
	return nick, ok
}

func TestOnPlaybackVolume100(t *testing.T) {
	e := NewAudioEngine()
	e.SetResolver(staticUserResolver{1: "alice"})
	e.SetJitterBufferMs(10) // порог 480 сэмплов

	in := make([]int16, 480)
	copy(in, []int16{1000, -1000, 32767, -32768})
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

// newTestMumbleClient подключает к движку тестовый MumbleClient с буферизованной
// очередью исходящего аудио (без сети и фоновых горутин).
func newTestMumbleClient(e *AudioEngine) (*MumbleClient, *outgoingPipe) {
	mc := &MumbleClient{
		audio:     e,
		connected: true,
		client:    &gumble.Client{},
	}
	mc.stateMu.Lock()
	mc.selfChannel = 1
	mc.stateMu.Unlock()
	p := &outgoingPipe{queue: make(chan gumble.AudioBuffer, 32)}
	mc.outMu.Lock()
	mc.outgoing = p
	mc.outMu.Unlock()
	e.SetClient(mc)
	return mc, p
}

// primeAlwaysTransmit включает режим непрерывной передачи без первого fade-in.
func primeAlwaysTransmit(e *AudioEngine) {
	e.SetVoiceSettings(VoiceModeAlways, -45, -35, 0)
	e.vadMu.Lock()
	e.prevTransmitting = true
	e.vadMu.Unlock()
}

func TestOnCapturePacketAggregation20ms(t *testing.T) {
	e := NewAudioEngine()
	primeAlwaysTransmit(e)
	e.SetPacketDurationMs(20)
	_, p := newTestMumbleClient(e)

	first := make([]int16, audioPeriodFrames)
	second := make([]int16, audioPeriodFrames)
	for i := range first {
		first[i] = int16(1000 + i%100)
		second[i] = int16(-1000 - i%100)
	}

	captureFrame(t, e, first)
	if len(p.queue) != 0 {
		t.Fatalf("после первого 10-мс кадра пакет 20 мс ещё не должен отправляться, в очереди %d", len(p.queue))
	}
	captureFrame(t, e, second)
	if len(p.queue) != 1 {
		t.Fatalf("ожидался 1 пакет 20 мс, получено %d", len(p.queue))
	}
	pkt := <-p.queue
	if len(pkt) != 960 {
		t.Fatalf("длина пакета 20 мс: получено %d, ожидалось 960", len(pkt))
	}
	for i, want := range first {
		if pkt[i] != want {
			t.Fatalf("сэмпл %d: получено %d, ожидалось %d", i, pkt[i], want)
		}
	}
	for i, want := range second {
		if pkt[480+i] != want {
			t.Fatalf("сэмпл %d: получено %d, ожидалось %d", 480+i, pkt[480+i], want)
		}
	}
}

func TestOnCapturePacketAggregation40ms(t *testing.T) {
	e := NewAudioEngine()
	primeAlwaysTransmit(e)
	e.SetPacketDurationMs(40)
	_, p := newTestMumbleClient(e)

	want := make([]int16, 0, 1920)
	for k := 0; k < 4; k++ {
		frame := make([]int16, audioPeriodFrames)
		for i := range frame {
			frame[i] = int16(k*100 + i%100)
		}
		want = append(want, frame...)
		captureFrame(t, e, frame)
		if k < 3 && len(p.queue) != 0 {
			t.Fatalf("после %d кадров пакет 40 мс ещё не должен отправляться", k+1)
		}
	}
	if len(p.queue) != 1 {
		t.Fatalf("ожидался 1 пакет 40 мс, получено %d", len(p.queue))
	}
	pkt := <-p.queue
	if len(pkt) != 1920 {
		t.Fatalf("длина пакета 40 мс: получено %d, ожидалось 1920", len(pkt))
	}
	for i := range want {
		if pkt[i] != want[i] {
			t.Fatalf("сэмпл %d: получено %d, ожидалось %d", i, pkt[i], want[i])
		}
	}
}

func TestOnCaptureFlushesPartialTailOnStop(t *testing.T) {
	e := NewAudioEngine()
	primeAlwaysTransmit(e)
	e.SetPacketDurationMs(20)
	_, p := newTestMumbleClient(e)

	frame := make([]int16, audioPeriodFrames)
	for i := range frame {
		frame[i] = int16(500 + i%50)
	}
	captureFrame(t, e, frame)
	if len(p.queue) != 0 {
		t.Fatalf("неполный пакет не должен отправляться до fade-out/остановки")
	}
	e.StopCapture()
	if len(p.queue) < 1 {
		t.Fatalf("при остановке захвата неполный хвост должен отправляться")
	}
	tail := <-p.queue
	if len(tail) != audioPeriodFrames {
		t.Fatalf("длина хвоста: получено %d, ожидалось %d", len(tail), audioPeriodFrames)
	}
	for i, want := range frame {
		if tail[i] != want {
			t.Fatalf("сэмпл %d: получено %d, ожидалось %d", i, tail[i], want)
		}
	}
}

func TestJitterBufferRangeAndRingCapacity(t *testing.T) {
	if maxPendingSamples < audioSampleRate*35/10 {
		t.Fatalf("ёмкость кольца %d меньше 3.5 с при 48 кГц", maxPendingSamples)
	}
	if got := len(newMixStream().ring); got != maxPendingSamples {
		t.Fatalf("ring mixStream: получено %d, ожидалось %d", got, maxPendingSamples)
	}

	e := NewAudioEngine()
	e.SetJitterBufferMs(2500)
	if got := e.JitterBufferMs(); got != 2500 {
		t.Fatalf("SetJitterBufferMs(2500) = %d", got)
	}
	e.SetJitterBufferMs(5000)
	if got := e.JitterBufferMs(); got != maxJitterBufferMs {
		t.Fatalf("SetJitterBufferMs(5000) = %d, ожидалось %d", got, maxJitterBufferMs)
	}
	e.SetJitterBufferMs(1)
	if got := e.JitterBufferMs(); got != minJitterBufferMs {
		t.Fatalf("SetJitterBufferMs(1) = %d, ожидалось %d", got, minJitterBufferMs)
	}
}

func TestJitterBuffer2500msPrimesAndPlays(t *testing.T) {
	e := NewAudioEngine()
	e.SetResolver(staticUserResolver{1: "alice"})
	e.SetJitterBufferMs(2500)

	count := audioSampleRate * 2500 / 1000
	in := make([]int16, count)
	for i := range in {
		in[i] = 1000
	}
	e.AddIncoming(1, in)

	outBytes := make([]byte, 480*2)
	e.onPlayback(outBytes, 480)
	out := unsafe.Slice((*int16)(unsafe.Pointer(&outBytes[0])), 480)
	if out[0] != 1000 {
		t.Fatalf("на пороге 2500 мс ожидалось воспроизведение, получено %d", out[0])
	}
}

func TestJitterBufferPrimingAndReset(t *testing.T) {
	e := NewAudioEngine()
	e.SetResolver(staticUserResolver{1: "alice"})
	e.SetJitterBufferMs(20) // порог 960 сэмплов

	first := make([]int16, 480)
	second := make([]int16, 480)
	for i := range first {
		first[i] = int16(1000 + i)
		second[i] = int16(-1000 - i)
	}
	outBytes := make([]byte, 480*2)
	out := unsafe.Slice((*int16)(unsafe.Pointer(&outBytes[0])), 480)
	assertSilent := func() {
		t.Helper()
		for i, v := range out {
			if v != 0 {
				t.Fatalf("сэмпл %d: ожидалась тишина до набора порога, получено %d", i, v)
			}
		}
	}

	e.AddIncoming(1, first)
	e.onPlayback(outBytes, 480)
	assertSilent()
	e.mixMu.Lock()
	st := e.streams[1]
	countFirst := st.count
	primedFirst := st.primed
	e.mixMu.Unlock()
	if primedFirst || countFirst != 480 {
		t.Fatalf("после 480 сэмплов primed=%v count=%d, ожидалось false/480", primedFirst, countFirst)
	}

	e.AddIncoming(1, second) // ровно 960 == порог
	e.onPlayback(outBytes, 480)
	for i, want := range first {
		if out[i] != want {
			t.Fatalf("сэмпл %d: получено %d, ожидалось %d", i, out[i], want)
		}
	}
	e.mixMu.Lock()
	st = e.streams[1]
	primedAtThreshold := st.primed
	countAfterPlay := st.count
	e.mixMu.Unlock()
	if !primedAtThreshold || countAfterPlay != 480 {
		t.Fatalf("на пороге primed=%v count=%d, ожидалось true/480", primedAtThreshold, countAfterPlay)
	}

	e.onPlayback(outBytes, 480)
	for i, want := range second {
		if out[i] != want {
			t.Fatalf("сэмпл %d: получено %d, ожидалось %d", i, out[i], want)
		}
	}
	e.mixMu.Lock()
	st = e.streams[1]
	countEmpty := st.count
	primedEmpty := st.primed
	e.mixMu.Unlock()
	if primedEmpty || countEmpty != 0 {
		t.Fatalf("после опустошения primed=%v count=%d, ожидалось false/0", primedEmpty, countEmpty)
	}

	// После опустошения новые сэмплы снова ждут набивку порога.
	e.AddIncoming(1, first)
	e.onPlayback(outBytes, 480)
	assertSilent()
}
