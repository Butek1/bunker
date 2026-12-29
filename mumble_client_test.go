package main

import (
	"strings"
	"testing"

	"layeh.com/gumble/gumble"
)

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
