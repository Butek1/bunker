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

func streamState(e *AudioEngine, session uint32) (count int, primed, exists bool) {
	e.mixMu.Lock()
	defer e.mixMu.Unlock()
	st := e.streams[session]
	if st == nil {
		return 0, false, false
	}
	return st.count, st.primed, true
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
	countFirst, primedFirst, ok := streamState(e, 1)
	if !ok || primedFirst || countFirst != 480 {
		t.Fatalf("после 480 сэмплов primed=%v count=%d, ожидалось false/480", primedFirst, countFirst)
	}

	e.AddIncoming(1, second) // ровно 960 == порог
	e.onPlayback(outBytes, 480)
	assertSamples(t, out, first)
	countAfterPlay, primedAtThreshold, _ := streamState(e, 1)
	if !primedAtThreshold || countAfterPlay != 480 {
		t.Fatalf("на пороге primed=%v count=%d, ожидалось true/480", primedAtThreshold, countAfterPlay)
	}

	e.onPlayback(outBytes, 480)
	assertSamples(t, out, second)
	countEmpty, primedEmpty, _ := streamState(e, 1)
	if !primedEmpty || countEmpty != 0 {
		t.Fatalf("после опустошения primed=%v count=%d, ожидалось true/0 (микропробел не должен требовать перенабивки)", primedEmpty, countEmpty)
	}

	// Микропробел после набивки: новые сэмплы воспроизводятся сразу, без
	// повторного ожидания всего Jitter Buffer.
	e.AddIncoming(1, first)
	e.onPlayback(outBytes, 480)
	assertSamples(t, out, first)
	countEmpty, primedEmpty, _ = streamState(e, 1)
	if !primedEmpty || countEmpty != 0 {
		t.Fatalf("после микропробела primed=%v count=%d, ожидалось true/0", primedEmpty, countEmpty)
	}

	// Большой накопленный буфер мог долго проигрываться после последнего
	// пакета: давний lastWrite сам по себе не должен сбрасывать primed.
	e.mixMu.Lock()
	e.streams[1].lastWrite = time.Now().Add(-streamIdleReset - time.Millisecond)
	e.mixMu.Unlock()
	e.onPlayback(outBytes, 480)
	assertSilent()
	_, primedAfterOldWrite, _ := streamState(e, 1)
	if !primedAfterOldWrite {
		t.Fatal("давний lastWrite при только что опустевшем кольце не должен сбрасывать primed")
	}

	// Длительный простой (streamIdleReset) пустого кольца сбрасывает primed,
	// и новый поток снова набирает порог.
	e.mixMu.Lock()
	e.streams[1].emptySince = time.Now().Add(-streamIdleReset - time.Millisecond)
	e.mixMu.Unlock()
	e.onPlayback(outBytes, 480)
	assertSilent()
	_, primedAfterIdle, _ := streamState(e, 1)
	if primedAfterIdle {
		t.Fatal("после длительного простоя primed должен сброситься")
	}

	e.AddIncoming(1, first)
	e.onPlayback(outBytes, 480)
	assertSilent()
	countAfterReset, primedAfterReset, _ := streamState(e, 1)
	if primedAfterReset || countAfterReset != 480 {
		t.Fatalf("после сброса primed=%v count=%d, ожидалось false/480", primedAfterReset, countAfterReset)
	}
}

func TestJitterBufferLargeWaitsFullThresholdDuringActiveStream(t *testing.T) {
	e := NewAudioEngine()
	e.SetResolver(staticUserResolver{1: "alice"})
	e.SetJitterBufferMs(2000) // порог 96000 сэмплов

	first := make([]int16, 960)
	for i := range first {
		first[i] = 1000
	}
	second := make([]int16, 960)
	for i := range second {
		second[i] = 2000
	}
	outBytes := make([]byte, 480*2)
	out := unsafe.Slice((*int16)(unsafe.Pointer(&outBytes[0])), 480)

	e.AddIncoming(1, first)
	// Имитируем: первый пакет пришёл давно, но поток продолжает приходить.
	e.mixMu.Lock()
	e.streams[1].lastWrite = time.Now().Add(-unprimedFlushDelay - time.Millisecond)
	e.mixMu.Unlock()
	e.AddIncoming(1, second)

	e.onPlayback(outBytes, 480)
	for i, v := range out {
		if v != 0 {
			t.Fatalf("сэмпл %d: при активном потоке большой Jitter Buffer не должен срабатывать раньше порога, получено %d", i, v)
		}
	}
	_, primed, _ := streamState(e, 1)
	if primed {
		t.Fatal("primed не должен включаться до набора порога, пока пакеты продолжают приходить")
	}
}

func TestJitterBufferLargeShortPhraseFlushedAfterIdle(t *testing.T) {
	e := NewAudioEngine()
	e.SetResolver(staticUserResolver{1: "alice"})
	e.SetJitterBufferMs(2000) // порог 96000 сэмплов

	phrase := make([]int16, 960)
	for i := range phrase {
		phrase[i] = int16(1234 + i)
	}
	outBytes := make([]byte, 480*2)
	out := unsafe.Slice((*int16)(unsafe.Pointer(&outBytes[0])), 480)

	e.AddIncoming(1, phrase)
	e.onPlayback(outBytes, 480)
	for i, v := range out {
		if v != 0 {
			t.Fatalf("сэмпл %d: короткая фраза не должна играть до паузы, получено %d", i, v)
		}
	}

	// Имитируем окончание короткой фразы: новых пакетов нет дольше unprimedFlushDelay.
	e.mixMu.Lock()
	e.streams[1].lastWrite = time.Now().Add(-unprimedFlushDelay - time.Millisecond)
	e.mixMu.Unlock()

	e.onPlayback(outBytes, 480)
	assertSamples(t, out, phrase[:480])
	e.onPlayback(outBytes, 480)
	assertSamples(t, out, phrase[480:])
	count, primed, _ := streamState(e, 1)
	if !primed || count != 0 {
		t.Fatalf("после проигрывания короткой фразы primed=%v count=%d, ожидалось true/0", primed, count)
	}
}

func TestJitterBufferThresholdClampedToStreamRing(t *testing.T) {
	e := NewAudioEngine()
	e.SetResolver(staticUserResolver{1: "alice"})
	e.SetJitterBufferMs(1000) // 48000 сэмплов, больше ёмкости тестового кольца

	st := &mixStream{ring: make([]int16, 480)}
	in := make([]int16, 480)
	for i := range in {
		in[i] = 777
	}
	st.write(in)
	e.mixMu.Lock()
	e.streams[1] = st
	e.mixMu.Unlock()

	outBytes := make([]byte, 480*2)
	out := unsafe.Slice((*int16)(unsafe.Pointer(&outBytes[0])), 480)
	e.onPlayback(outBytes, 480)
	assertSamples(t, out, in)
}

func TestJitterBufferLargeMixedPacketSizesAndPlayback(t *testing.T) {
	const thresholdMs = 2000
	threshold := audioSampleRate * thresholdMs / 1000 // 96000 сэмплов
	const tailSamples = 48000
	total := threshold + tailSamples
	expected := make([]int16, total)
	for i := range expected {
		expected[i] = int16(i%30000 + 1)
	}

	cases := []struct {
		name   string
		frames int
	}{
		{name: "playback_480", frames: 480},
		{name: "playback_2400", frames: 2400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := NewAudioEngine()
			e.SetResolver(staticUserResolver{1: "alice"})
			e.SetJitterBufferMs(thresholdMs)

			outBytes := make([]byte, tc.frames*2)
			out := unsafe.Slice((*int16)(unsafe.Pointer(&outBytes[0])), tc.frames)
			assertSilent := func() {
				t.Helper()
				for i, v := range out {
					if v != 0 {
						t.Fatalf("сэмпл %d: ожидалась тишина до набора порога, получено %d", i, v)
					}
				}
			}

			// Отправитель шлёт чередующиеся пакеты 20 и 40 мс (960/1920 сэмплов).
			packetSizes := []int{960, 1920}
			fed := 0
			playPos := 0
			packetIdx := 0

			for fed < threshold {
				n := packetSizes[packetIdx%2]
				packetIdx++
				if fed+n > threshold {
					n = threshold - fed
				}
				e.AddIncoming(1, expected[fed:fed+n])
				fed += n
				e.onPlayback(outBytes, tc.frames)
				if fed < threshold {
					assertSilent()
					continue
				}
				assertSamples(t, out, expected[playPos:playPos+tc.frames])
				playPos += tc.frames
			}

			// После набивки продолжаем принимать чередующиеся 20/40 мс пакеты и
			// воспроизводить кадрами другого размера: поток не должен обрываться
			// и сэмплы не должны переставляться/теряться.
			for i := 0; i < 20; i++ {
				n := packetSizes[i%2]
				if fed+n > total {
					n = total - fed
				}
				if n <= 0 {
					break
				}
				e.AddIncoming(1, expected[fed:fed+n])
				fed += n

				for consumed := 0; consumed < n; consumed += tc.frames {
					e.onPlayback(outBytes, tc.frames)
					if playPos+tc.frames > total {
						t.Fatalf("воспроизведение вышло за пределы ожидаемых данных: pos=%d total=%d", playPos, total)
					}
					assertSamples(t, out, expected[playPos:playPos+tc.frames])
					playPos += tc.frames
				}
			}
			_, primed, _ := streamState(e, 1)
			if !primed {
				t.Fatal("после непрерывного потока primed должен оставаться true")
			}
		})
	}
}

func TestOpusFrameSizesAndTailPadding(t *testing.T) {
	for _, v := range []int{120, 240, 480, 960, 1920, 2880} {
		if !isValidOpusFrameSize(v) {
			t.Fatalf("длина %d должна быть допустимым кадром Opus", v)
		}
	}
	for _, v := range []int{0, 1, 119, 121, 479, 481, 961, 1441, 2881} {
		if isValidOpusFrameSize(v) {
			t.Fatalf("длина %d не должна быть допустимым кадром Opus", v)
		}
	}
	if got := nextValidOpusFrameSize(1); got != 120 {
		t.Fatalf("nextValidOpusFrameSize(1) = %d, ожидалось 120", got)
	}
	if got := nextValidOpusFrameSize(1440); got != 1920 {
		t.Fatalf("nextValidOpusFrameSize(1440) = %d, ожидалось 1920", got)
	}
	if got := largestValidOpusFrameSize(1440); got != 960 {
		t.Fatalf("largestValidOpusFrameSize(1440) = %d, ожидалось 960", got)
	}
	if got := largestValidOpusFrameSize(119); got != 0 {
		t.Fatalf("largestValidOpusFrameSize(119) = %d, ожидалось 0", got)
	}

	for _, n := range []int{1, 119, 120, 121, 239, 240, 241, 479, 480, 481, 960, 961, 1440, 1920} {
		e := NewAudioEngine()
		mc, p := newTestMumbleClient(e)

		e.outMu.Lock()
		for i := 0; i < n; i++ {
			e.outAccum[i] = int16(i + 1)
		}
		e.outAccumLen = n
		sent := e.flushOutgoingTailLocked(mc)
		e.outMu.Unlock()
		if !sent {
			t.Fatalf("хвост %d сэмплов должен быть отправлен", n)
		}
		if len(p.queue) != 1 {
			t.Fatalf("хвост %d сэмплов: в очереди %d пакетов, ожидался 1", n, len(p.queue))
		}
		pkt := <-p.queue
		wantLen := nextValidOpusFrameSize(n)
		if len(pkt) != wantLen {
			t.Fatalf("хвост %d сэмплов: длина пакета %d, ожидалось %d", n, len(pkt), wantLen)
		}
		for i := 0; i < n; i++ {
			if pkt[i] != int16(i+1) {
				t.Fatalf("хвост %d: сэмпл %d = %d, ожидалось %d", n, i, pkt[i], int16(i+1))
			}
		}
		for i := n; i < wantLen; i++ {
			if pkt[i] != 0 {
				t.Fatalf("хвост %d: добивка в позиции %d = %d, ожидался 0", n, i, pkt[i])
			}
		}
	}
}

func TestSendOutgoingRejectsInvalidOpusFrame(t *testing.T) {
	e := NewAudioEngine()
	mc, p := newTestMumbleClient(e)
	if e.sendOutgoingLocked(mc, make([]int16, 1000)) {
		t.Fatal("кадр недопустимой для Opus длины не должен отправляться")
	}
	if len(p.queue) != 0 {
		t.Fatalf("очередь должна остаться пустой, получено %d", len(p.queue))
	}
}

func TestEnqueueOutgoingSplitsLargeCaptureFrames(t *testing.T) {
	e := NewAudioEngine()
	e.SetPacketDurationMs(20)
	mc, p := newTestMumbleClient(e)

	frame := make([]int16, 1920)
	for i := range frame {
		frame[i] = int16(i + 1)
	}
	e.outMu.Lock()
	e.enqueueOutgoingLocked(mc, frame)
	e.outMu.Unlock()

	if len(p.queue) != 2 {
		t.Fatalf("кадр 40 мс при пакете 20 мс должен дать 2 пакета, получено %d", len(p.queue))
	}
	for part := 0; part < 2; part++ {
		pkt := <-p.queue
		if len(pkt) != 960 {
			t.Fatalf("пакет %d: длина %d, ожидалось 960", part, len(pkt))
		}
		want := frame[part*960 : (part+1)*960]
		assertSamples(t, pkt, want)
	}
	e.outMu.Lock()
	accum := e.outAccumLen
	e.outMu.Unlock()
	if accum != 0 {
		t.Fatalf("после полных пакетов аккумулятор должен быть пуст, осталось %d", accum)
	}
}
