package gumble

import (
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"layeh.com/gumble/gumble/varint"
)

type testAudioEncoder struct {
	mu      sync.Mutex
	encoded int
	resets  int
}

func (e *testAudioEncoder) ID() int { return 4 }

func (e *testAudioEncoder) Encode(pcm []int16, frameSize, maxDataBytes int) ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if frameSize != len(pcm) {
		return nil, errors.New("test encoder: frameSize mismatch")
	}
	if frameSize > maxDataBytes {
		frameSize = maxDataBytes
	}
	out := make([]byte, frameSize)
	for i := 0; i < frameSize && i < len(pcm); i++ {
		out[i] = byte(pcm[i])
	}
	e.encoded++
	return out, nil
}

func (e *testAudioEncoder) Reset() {
	e.mu.Lock()
	e.resets++
	e.mu.Unlock()
}

func (e *testAudioEncoder) resetCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.resets
}

func TestAudioOutgoingSendsImmediatelyAndResetsEncoder(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()

	enc := &testAudioEncoder{}
	c := &Client{
		Conn:         NewConn(clientConn),
		Config:       NewConfig(),
		AudioEncoder: enc,
	}
	server := NewConn(serverConn)

	type readResult struct {
		ptype uint16
		data  []byte
		err   error
	}
	packets := make(chan readResult, 4)
	go func() {
		for {
			ptype, data, err := server.ReadPacket()
			packets <- readResult{ptype: ptype, data: data, err: err}
			if err != nil {
				return
			}
		}
	}()

	out := c.AudioOutgoing()
	_ = serverConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	// Первый кадр должен уйти сразу, без ожидания следующего кадра.
	out <- AudioBuffer{0x11, 0x22, 0x33}
	got := <-packets
	if got.err != nil {
		t.Fatalf("чтение первого аудиопакета: %v", got.err)
	}
	if got.ptype != 1 {
		t.Fatalf("тип пакета %d, ожидался UDPTunnel (1)", got.ptype)
	}
	if len(got.data) < 4 {
		t.Fatalf("слишком короткий аудиопакет: %v", got.data)
	}
	if got.data[0] != byte(4<<5) {
		t.Fatalf("format/target байт = %#x, ожидалось %#x", got.data[0], byte(4<<5))
	}
	rest := got.data[1:]
	seq, n := varint.Decode(rest)
	if n <= 0 {
		t.Fatal("не удалось прочитать sequence")
	}
	rest = rest[n:]
	length, n := varint.Decode(rest)
	if n <= 0 {
		t.Fatal("не удалось прочитать length")
	}
	if length&0x2000 != 0 {
		t.Fatal("обычный кадр не должен иметь флаг final")
	}
	payload := rest[n:]
	if int(length) != len(payload) {
		t.Fatalf("length=%d, фактическая длина payload=%d", length, len(payload))
	}
	if seq != 0 {
		t.Fatalf("sequence=%d, ожидалось 0", seq)
	}
	if len(payload) != 3 || payload[0] != 0x11 || payload[1] != 0x22 || payload[2] != 0x33 {
		t.Fatalf("payload=%v, ожидалось [0x11 0x22 0x33]", payload)
	}

	_ = serverConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	out <- AudioBuffer{0x44, 0x55}
	got = <-packets
	if got.err != nil {
		t.Fatalf("чтение второго аудиопакета: %v", got.err)
	}
	rest = got.data[1:]
	seq, n = varint.Decode(rest)
	if n <= 0 || seq != 1 {
		t.Fatalf("sequence второго пакета=%d (n=%d), ожидалось 1", seq, n)
	}
	rest = rest[n:]
	length, n = varint.Decode(rest)
	if n <= 0 || int(length) != 2 || len(rest[n:]) != 2 || rest[n] != 0x44 || rest[n+1] != 0x55 {
		t.Fatalf("некорректный второй аудиопакет: length=%d data=%v", length, rest[n:])
	}

	close(out)
	deadline := time.Now().Add(time.Second)
	for enc.resetCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("после закрытия AudioOutgoing кодер должен сброситься")
		}
		time.Sleep(time.Millisecond)
	}
}

type testAudioDecoder struct {
	calls    int
	resets   int
	lastSize int
}

func (d *testAudioDecoder) ID() int { return 4 }

func (d *testAudioDecoder) Decode(data []byte, frameSize int) ([]int16, error) {
	if len(data) == 0 {
		return nil, errors.New("test decoder: empty packet")
	}
	d.calls++
	// Первый байт полезной нагрузки задаёт длительность кадра в мс.
	ms := int(data[0])
	n := ms * AudioSampleRate / 1000
	if n <= 0 || n > frameSize {
		return nil, errors.New("test decoder: invalid frame duration")
	}
	d.lastSize = n
	out := make([]int16, n)
	for i := range out {
		out[i] = int16(ms*100 + i%10)
	}
	return out, nil
}

func (d *testAudioDecoder) Reset() { d.resets++ }

type testAudioCodec struct {
	newDecoders int
	decoder     *testAudioDecoder
}

func (c *testAudioCodec) ID() int { return 4 }

func (c *testAudioCodec) NewEncoder() AudioEncoder {
	return &testAudioEncoder{}
}

func (c *testAudioCodec) NewDecoder() AudioDecoder {
	c.newDecoders++
	c.decoder = &testAudioDecoder{}
	return c.decoder
}

type testAudioListener struct {
	events chan *AudioStreamEvent
}

func (l *testAudioListener) OnAudioStream(e *AudioStreamEvent) {
	l.events <- e
}

func buildUDPTunnel(session uint32, seq int64, payload []byte) []byte {
	var header [1 + varint.MaxVarintLen*3]byte
	header[0] = byte(4 << 5)
	n := 1
	n += varint.Encode(header[n:], int64(session))
	n += varint.Encode(header[n:], seq)
	n += varint.Encode(header[n:], int64(len(payload)))
	out := append([]byte(nil), header[:n]...)
	out = append(out, payload...)
	return out
}

func TestHandleUDPTunnelMixedPacketSizesKeepsDecoderAndBuffers(t *testing.T) {
	codec := &testAudioCodec{}
	c := &Client{
		Config:     NewConfig(),
		Users:      Users{7: &User{Session: 7}},
		audioCodec: codec,
	}
	listener := &testAudioListener{events: make(chan *AudioStreamEvent, 4)}
	c.Config.AttachAudio(listener)

	if err := c.handleUDPTunnel(buildUDPTunnel(7, 1, []byte{20})); err != nil {
		t.Fatalf("handleUDPTunnel (20 мс): %v", err)
	}
	var ev *AudioStreamEvent
	select {
	case ev = <-listener.events:
	case <-time.After(time.Second):
		t.Fatal("OnAudioStream не был вызван для первого потока")
	}
	if ev == nil || ev.C == nil || ev.User == nil || ev.User.Session != 7 {
		t.Fatalf("некорректное событие потока: %+v", ev)
	}

	var pkt *AudioPacket
	select {
	case pkt = <-ev.C:
	case <-time.After(time.Second):
		t.Fatal("первый пакет не доставлен в поток")
	}
	if len(pkt.AudioBuffer) != 960 {
		t.Fatalf("длина первого пакета %d, ожидалось 960 (20 мс)", len(pkt.AudioBuffer))
	}

	// Второй пакет другой длительности (40 мс) должен пройти через тот же
	// декодер и тот же поток, без повторного OnAudioStream и сброса декодера.
	if err := c.handleUDPTunnel(buildUDPTunnel(7, 2, []byte{40})); err != nil {
		t.Fatalf("handleUDPTunnel (40 мс): %v", err)
	}
	select {
	case extra := <-listener.events:
		t.Fatalf("для существующего потока не ожидалось нового OnAudioStream: %+v", extra)
	default:
	}
	select {
	case pkt = <-ev.C:
	case <-time.After(time.Second):
		t.Fatal("второй пакет не доставлен в поток")
	}
	if len(pkt.AudioBuffer) != 1920 {
		t.Fatalf("длина второго пакета %d, ожидалось 1920 (40 мс)", len(pkt.AudioBuffer))
	}
	if codec.newDecoders != 1 {
		t.Fatalf("создано декодеров %d, ожидался 1", codec.newDecoders)
	}
	if codec.decoder == nil || codec.decoder.calls != 2 || codec.decoder.resets != 0 {
		t.Fatalf("декодер должен переиспользоваться без сброса: %+v", codec.decoder)
	}

	// Закрытие потока пользователя должно закрыть канал слушателя.
	c.volatile.Lock()
	c.closeAudioStreamsForUserLocked(c.Users[7])
	c.volatile.Unlock()
	select {
	case _, ok := <-ev.C:
		if ok {
			t.Fatal("канал потока должен быть закрыт после удаления пользователя")
		}
	case <-time.After(time.Second):
		t.Fatal("канал потока не закрылся")
	}
}

func TestEnqueueAudioPacketEvictsOldest(t *testing.T) {
	ch := make(chan *AudioPacket, 3)
	p1 := &AudioPacket{}
	p2 := &AudioPacket{}
	p3 := &AudioPacket{}
	p4 := &AudioPacket{}
	enqueueAudioPacket(ch, p1)
	enqueueAudioPacket(ch, p2)
	enqueueAudioPacket(ch, p3)
	enqueueAudioPacket(ch, p4)

	if got := <-ch; got != p2 {
		t.Fatal("при переполнении должен вытесняться самый старый пакет")
	}
	if got := <-ch; got != p3 {
		t.Fatal("второй оставшийся пакет должен быть p3")
	}
	if got := <-ch; got != p4 {
		t.Fatal("последний пакет должен быть p4")
	}
}
