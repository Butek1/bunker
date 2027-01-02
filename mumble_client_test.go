package main

import (
	"strings"
	"testing"
	"time"

	"layeh.com/gumble/gumble"
)

func TestIsSpeakingAndDecayTimeout(t *testing.T) {
	mc := NewMumbleClient(NewAudioEngine())
	const session uint32 = 42

	if mc.IsSpeaking(session) {
		t.Fatal("неизвестная сессия не должна считаться говорящей")
	}
	mc.MarkSpeaking(session)
	if !mc.IsSpeaking(session) {
		t.Fatal("после MarkSpeaking сессия должна считаться говорящей")
	}
	time.Sleep(speakingTimeout + 30*time.Millisecond)
	if mc.IsSpeaking(session) {
		t.Fatalf("индикатор речи должен погаснуть через %v", speakingTimeout)
	}
}

func TestSpeakingTransitionsOnly(t *testing.T) {
	mc := NewMumbleClient(NewAudioEngine())
	type event struct {
		session  uint32
		speaking bool
	}
	var events []event
	mc.SetCallbacks(MumbleCallbacks{
		OnSpeakingChange: func(session uint32, speaking bool) {
			events = append(events, event{session, speaking})
		},
	})

	mc.MarkSpeaking(7)
	mc.MarkSpeaking(7)
	if len(events) != 1 || events[0] != (event{7, true}) {
		t.Fatalf("ожидался один переход true, получено %+v", events)
	}
	mc.expireSpeaking(time.Now().Add(speakingTimeout + time.Millisecond))
	if len(events) != 2 || events[1] != (event{7, false}) {
		t.Fatalf("ожидался переход false при истечении таймаута, получено %+v", events)
	}
}

func TestAudioPacketHasSignal(t *testing.T) {
	if audioPacketHasSignal(nil) || audioPacketHasSignal([]int16{0, 0, 0}) {
		t.Fatal("цифровая тишина не должна считаться голосовой активностью")
	}
	if !audioPacketHasSignal([]int16{0, 1, 0}) {
		t.Fatal("ненулевой пакет должен считаться голосовой активностью")
	}
}

func TestFileKindForNameAudio(t *testing.T) {
	audioExts := []string{
		".mp3", ".wav", ".flac", ".ogg", ".oga", ".opus",
		".m4a", ".aac", ".wma", ".aiff", ".aif", ".ape",
	}
	for _, ext := range audioExts {
		if got := fileKindForName("track" + ext); got != "audio" {
			t.Errorf("fileKindForName(track%s) = %q, ожидалось audio", ext, got)
		}
		if got := fileKindForName("TRACK" + strings.ToUpper(ext)); got != "audio" {
			t.Errorf("fileKindForName(TRACK%s) = %q, ожидалось audio", strings.ToUpper(ext), got)
		}
	}
	if got := fileKindForName("movie.mp4"); got != "video" {
		t.Fatalf("video распознан неверно: %q", got)
	}
	if got := fileKindForName("cover.png"); got != "image" {
		t.Fatalf("image распознан неверно: %q", got)
	}
	if got := fileKindForName("document.pdf"); got != "file" {
		t.Fatalf("обычный файл распознан неверно: %q", got)
	}
}

func TestStreamingStatusCommentAndParsing(t *testing.T) {
	if got := selfComment(UserStatusOnline, false, false); got != "[STATUS:ONLINE]" {
		t.Fatalf("пустой комментарий: %q", got)
	}
	if got := selfComment(UserStatusDND, true, false); got != "[STATUS:DND] [STREAM]" {
		t.Fatalf("видеофлаг: %q", got)
	}
	if got := selfComment(UserStatusAFK, false, true); got != "[STATUS:AFK] [STREAM:AUDIO]" {
		t.Fatalf("аудиофлаг: %q", got)
	}
	both := selfComment(UserStatusOnline, true, true)
	if both != "[STATUS:ONLINE] [STREAM] [STREAM:AUDIO]" {
		t.Fatalf("оба флага: %q", both)
	}

	cases := []struct {
		comment string
		video   bool
		audio   bool
	}{
		{"[STATUS:ONLINE]", false, false},
		{"[STATUS:ONLINE] [STREAM]", true, false},
		{"[STATUS:ONLINE] [STREAM:AUDIO]", false, true},
		{both, true, true},
		{"старый [STREAM:VIDEO] и [STREAM:AUDIO]", true, true},
	}
	for _, tc := range cases {
		video, audio := streamFlagsFromComment(tc.comment)
		if video != tc.video || audio != tc.audio {
			t.Errorf("streamFlagsFromComment(%q) = (%v, %v), ожидалось (%v, %v)",
				tc.comment, video, audio, tc.video, tc.audio)
		}
	}
}

func TestFindChannelForRestore(t *testing.T) {
	root := &gumble.Channel{ID: 0, Name: "Root"}
	a := &gumble.Channel{ID: 10, Name: "Игровая"}
	b := &gumble.Channel{ID: 20, Name: "Кухня"}
	dup1 := &gumble.Channel{ID: 30, Name: "Дубль"}
	dup2 := &gumble.Channel{ID: 31, Name: "Дубль"}
	channels := map[uint32]*gumble.Channel{
		0: root, 10: a, 20: b, 30: dup1, 31: dup2,
	}

	if got := findChannelForRestore(channels, 20, "Старое имя"); got != b {
		t.Fatalf("ожидался канал по ID, получено %v", got)
	}
	if got := findChannelForRestore(channels, 999, "Игровая"); got != a {
		t.Fatalf("ожидался канал по уникальному имени, получено %v", got)
	}
	if got := findChannelForRestore(channels, 999, "Дубль"); got != nil {
		t.Fatalf("неоднозначное имя не должно восстанавливать канал, получено %v", got)
	}
	if got := findChannelForRestore(channels, 999, "Нет такого"); got != nil {
		t.Fatalf("отсутствующий канал не должен находиться, получено %v", got)
	}
	if got := findChannelForRestore(channels, 0, "Root"); got != nil {
		t.Fatalf("корневой канал не должен выбираться для возврата, получено %v", got)
	}
}

func TestDescribeCreateChannelDenied(t *testing.T) {
	permEvent := &gumble.PermissionDeniedEvent{
		Type:       gumble.PermissionDeniedPermission,
		Permission: gumble.PermissionMakeChannel,
	}
	got := describeCreateChannelDenied(permEvent, "Тест", false)
	if !strings.Contains(got, "постоянн") || !strings.Contains(got, "прав") {
		t.Fatalf("неожиданное сообщение для постоянного канала: %q", got)
	}

	tempEvent := &gumble.PermissionDeniedEvent{
		Type: gumble.PermissionDeniedTemporaryChannel,
	}
	got = describeCreateChannelDenied(tempEvent, "Тест", true)
	if !strings.Contains(got, "временные каналы") {
		t.Fatalf("неожиданное сообщение для временного канала: %q", got)
	}
}

func TestHandlePermissionDeniedForPermanentChannel(t *testing.T) {
	mc := NewMumbleClient(NewAudioEngine())
	var status string
	var isErr bool
	mc.SetCallbacks(MumbleCallbacks{
		OnStatusMessage: func(text string, err bool) {
			status = text
			isErr = err
		},
	})
	mc.pendingJoin = "Постоянная"
	mc.pendingTemporary = false

	mc.handlePermissionDenied(&gumble.PermissionDeniedEvent{
		Type:       gumble.PermissionDeniedPermission,
		Permission: gumble.PermissionMakeChannel,
	})

	if !isErr || !strings.Contains(status, "Постоянная") || !strings.Contains(status, "постоянн") {
		t.Fatalf("неожиданный статус: %q (isErr=%v)", status, isErr)
	}
	if mc.pendingJoin != "" || mc.pendingTemporary {
		t.Fatalf("ожидание создания канала должно быть сброшено")
	}
}

func TestOutgoingPipeSendOverflowAndClosed(t *testing.T) {
	p := &outgoingPipe{queue: make(chan gumble.AudioBuffer, 2)}
	a := gumble.AudioBuffer{1}
	b := gumble.AudioBuffer{2}
	c := gumble.AudioBuffer{3}

	if !p.Send(a) || !p.Send(b) {
		t.Fatal("первые кадры должны приниматься в очередь")
	}
	if !p.Send(c) {
		t.Fatal("при переполнении свежий кадр должен приниматься вместо самого старого")
	}
	if len(p.queue) != 2 {
		t.Fatalf("размер очереди %d, ожидалось 2", len(p.queue))
	}
	if got := <-p.queue; got[0] != b[0] {
		t.Fatalf("ожидался второй кадр после вытеснения первого, получено %v", got)
	}
	if got := <-p.queue; got[0] != c[0] {
		t.Fatalf("ожидался третий кадр, получено %v", got)
	}
	if p.Send(nil) || p.Send(gumble.AudioBuffer{}) {
		t.Fatal("пустой буфер не должен приниматься")
	}

	p.closed.Store(true)
	if p.Send(a) {
		t.Fatal("Send после Close должен возвращать false")
	}

	pStop := &outgoingPipe{queue: make(chan gumble.AudioBuffer, 2), stop: make(chan struct{})}
	close(pStop.stop)
	if pStop.Send(a) {
		t.Fatal("Send при закрытом stop должен возвращать false")
	}
}

func TestNewOutgoingPipeForwardsAndCloses(t *testing.T) {
	c := &gumble.Client{}
	p := newOutgoingPipe(c)
	if !p.Send(gumble.AudioBuffer{1, 2, 3}) {
		t.Fatal("кадр должен быть принят новым outgoingPipe")
	}
	p.Close()
	if p.Send(gumble.AudioBuffer{4, 5, 6}) {
		t.Fatal("после Close Send должен возвращать false")
	}
	select {
	case <-p.done:
	default:
		t.Fatal("после Close горутина outgoingPipe должна завершиться")
	}
}

func TestMumbleAudioListenerConsumesStreamPackets(t *testing.T) {
	e := NewAudioEngine()
	mc := NewMumbleClient(e)
	al := &mumbleAudioListener{mc: mc, stop: make(chan struct{})}

	ch := make(chan *gumble.AudioPacket, 4)
	ch <- &gumble.AudioPacket{AudioBuffer: gumble.AudioBuffer{100, 200, 300}}
	ch <- &gumble.AudioPacket{AudioBuffer: gumble.AudioBuffer{0, 0, 0}}
	close(ch)

	al.OnAudioStream(&gumble.AudioStreamEvent{
		User: &gumble.User{Session: 9},
		C:    ch,
	})

	deadline := time.Now().Add(time.Second)
	for {
		e.mixMu.Lock()
		st := e.streams[9]
		var count int
		if st != nil {
			count = st.count
		}
		e.mixMu.Unlock()
		if count == 6 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("пакеты потока не дошли до микшера: count=%d", count)
		}
		time.Sleep(time.Millisecond)
	}
	if !mc.IsSpeaking(9) {
		t.Fatal("ненулевой пакет должен отмечать говорящего")
	}
	al.Stop()
}

func TestLastChannelSurvivesNetworkDisconnectAndClearsExplicitly(t *testing.T) {
	mc := NewMumbleClient(NewAudioEngine())
	mc.lastChannelID = 42
	mc.lastChannelName = "Комната"

	al := &mumbleAudioListener{mc: mc, stop: make(chan struct{})}
	mc.handleDisconnect(&gumble.DisconnectEvent{Client: &gumble.Client{}, Type: gumble.DisconnectError}, al)
	if mc.lastChannelID != 42 || mc.lastChannelName != "Комната" {
		t.Fatalf("сетевой обрыв не должен сбрасывать последний канал: %d %q", mc.lastChannelID, mc.lastChannelName)
	}

	mc.connected = true
	mc.client = &gumble.Client{}
	if err := mc.LeaveChannel(); err != nil {
		t.Fatalf("LeaveChannel вернул ошибку: %v", err)
	}
	if mc.lastChannelID != 0 || mc.lastChannelName != "" {
		t.Fatalf("ручной выход в корень должен сбрасывать последний канал")
	}

	mc.lastChannelID = 7
	mc.lastChannelName = "Ещё одна"
	mc.connected = true
	mc.client = &gumble.Client{}
	if !mc.Disconnect() {
		t.Fatal("Disconnect должен сообщить об отключении")
	}
	if mc.lastChannelID != 0 || mc.lastChannelName != "" {
		t.Fatalf("явное отключение должно сбрасывать последний канал")
	}
}
