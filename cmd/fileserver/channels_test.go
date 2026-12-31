package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setupChannelFixture(t *testing.T, srv *fileServer, base string, channelID uint32, fileID string) (msgStatePath, diskPath, metaPath, thumbPath string) {
	t.Helper()
	uploads := filepath.Join(base, "uploads")
	disk := fileID + ".bin"
	diskPath = filepath.Join(uploads, disk)
	metaPath = filepath.Join(uploads, fileID+".json")
	thumbPath = filepath.Join(uploads, fileID+"_thumb.jpg")
	msgStatePath = filepath.Join(base, "state", "messages", "5.json")

	meta := &FileMeta{
		ID:          fileID,
		Name:        "video.bin",
		Size:        4,
		ChunkSize:   4,
		ChunkHashes: []string{"abc"},
		CreatedAt:   time.Now(),
		DiskName:    disk,
		ChannelID:   channelID,
		Sender:      "Alice",
	}
	if err := os.WriteFile(diskPath, []byte("data"), 0o644); err != nil {
		t.Fatalf("write disk file: %v", err)
	}
	if data, err := json.Marshal(meta); err == nil {
		_ = os.WriteFile(metaPath, data, 0o644)
	}
	if err := os.WriteFile(thumbPath, []byte("thumb"), 0o644); err != nil {
		t.Fatalf("write thumb: %v", err)
	}
	srv.mu.Lock()
	if srv.files == nil {
		srv.files = make(map[string]*FileMeta)
	}
	if srv.retired == nil {
		srv.retired = make(map[string]*FileMeta)
	}
	srv.files[fileID] = meta
	srv.mu.Unlock()

	srv.wpMu.Lock()
	if srv.watchParties == nil {
		srv.watchParties = make(map[string]*wpState)
	}
	srv.watchParties[fileID] = &wpState{Active: true, Host: "Alice"}
	srv.wpMu.Unlock()

	return msgStatePath, diskPath, metaPath, thumbPath
}

func waitChannelCondition(t *testing.T, timeout time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestChannelCleanupConfigChanttl(t *testing.T) {
	srv, base, _ := newChatTestServer(t)
	srv.configPath = filepath.Join(base, "fileserver.json")

	if err := srv.setChannelCleanupMin(15); err != nil {
		t.Fatalf("setChannelCleanupMin(15): %v", err)
	}
	cfg := loadServerConfig(srv.configPath)
	if cfg.ChannelCleanupMin != 15 {
		t.Fatalf("channel_cleanup_min в файле = %d, ожидалось 15", cfg.ChannelCleanupMin)
	}
	if got := srv.channelCleanupMinutes(); got != 15 {
		t.Fatalf("channelCleanupMinutes() = %d, ожидалось 15", got)
	}
	lines := srv.channelCleanupStatusLines()
	if len(lines) == 0 || !strings.Contains(lines[0], "15 мин") {
		t.Fatalf("status не отражает chanttl: %v", lines)
	}

	// Отрицательное значение нормализуется в -1 (отключено).
	if err := srv.setChannelCleanupMin(-5); err != nil {
		t.Fatalf("setChannelCleanupMin(-5): %v", err)
	}
	cfg = loadServerConfig(srv.configPath)
	if cfg.ChannelCleanupMin != -1 {
		t.Fatalf("channel_cleanup_min = %d, ожидалось -1", cfg.ChannelCleanupMin)
	}
	if lines := srv.channelCleanupStatusLines(); len(lines) == 0 || !strings.Contains(lines[0], "отключена") {
		t.Fatalf("status не отражает отключение: %v", lines)
	}

	// Явный 0 сохраняется и означает немедленную очистку.
	if err := os.WriteFile(srv.configPath, []byte(`{"channel_cleanup_min":0}`), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if cfg := loadServerConfig(srv.configPath); cfg.ChannelCleanupMin != 0 {
		t.Fatalf("явный 0 переопределён: %d", cfg.ChannelCleanupMin)
	}

	// Отсутствующий файл даёт значение по умолчанию.
	def := loadServerConfig(filepath.Join(base, "no-such-config.json"))
	if def.ChannelCleanupMin != defaultChannelCleanupMin {
		t.Fatalf("значение по умолчанию = %d, ожидалось %d", def.ChannelCleanupMin, defaultChannelCleanupMin)
	}

	// Консольная команда chanttl и справка.
	if !strings.Contains(consoleHelp(), "chanttl") {
		t.Fatal("help не описывает команду chanttl")
	}
	var out strings.Builder
	srv.executeConsoleCommand("chanttl 7", &out)
	if got := srv.channelCleanupMinutes(); got != 7 {
		t.Fatalf("chanttl 7 не применился: %d", got)
	}
	if !strings.Contains(out.String(), "7") {
		t.Fatalf("вывод chanttl 7: %q", out.String())
	}
	out.Reset()
	srv.executeConsoleCommand("chanttl off", &out)
	if got := srv.channelCleanupMinutes(); got != -1 {
		t.Fatalf("chanttl off не применился: %d", got)
	}
	if cfg := loadServerConfig(srv.configPath); cfg.ChannelCleanupMin != -1 {
		t.Fatalf("chanttl off не сохранён в fileserver.json: %d", cfg.ChannelCleanupMin)
	}
}

func TestChannelCleanupTimerDeletesDataAndKeepsRetiredSeeds(t *testing.T) {
	srv, base, ts := newChatTestServer(t)
	const channelID = uint32(5)
	const fileID = "filecleanup1"
	msgStatePath, diskPath, metaPath, thumbPath := setupChannelFixture(t, srv, base, channelID, fileID)
	// Используем корректный путь сохранения истории канала 5.
	msgStatePath = filepath.Join(base, "state", "messages", "5.json")

	msg := ChannelMessage{
		ID:        "m-file-1",
		ChannelID: channelID,
		Sender:    "Alice",
		Kind:      "file",
		FileID:    fileID,
		FileKind:  "video",
		FileSize:  4,
		FileName:  "video.bin",
	}
	if code, data := chatRequest(t, ts, http.MethodPost, "/api/messages?channel=5", msg, nil); code != http.StatusOK {
		t.Fatalf("POST message: %d %s", code, data)
	}

	// Сид объявляется до очистки и должен остаться доступным после неё.
	if code, data := chatRequest(t, ts, http.MethodPost, "/api/announce", map[string]any{"id": fileID, "port": 23456}, nil); code != http.StatusOK {
		t.Fatalf("POST announce: %d %s", code, data)
	}

	srv.channelCleanupMin = 1
	srv.channelCleanupUnit = 20 * time.Millisecond

	// Клиент сообщает, что канал 5 исчез (актуальный список пуст).
	if code, data := chatRequest(t, ts, http.MethodPost, "/api/channels/active", map[string]any{"channels": []uint32{}}, nil); code != http.StatusOK {
		t.Fatalf("POST channels/active: %d %s", code, data)
	}

	cleaned := waitChannelCondition(t, 2*time.Second, func() bool {
		srv.mu.Lock()
		_, active := srv.files[fileID]
		_, retired := srv.retired[fileID]
		srv.mu.Unlock()
		srv.wpMu.Lock()
		_, hasWP := srv.watchParties[fileID]
		srv.wpMu.Unlock()
		return !active && retired && !hasWP
	})
	if !cleaned {
		t.Fatal("таймер очистки не сработал")
	}

	if _, err := os.Stat(msgStatePath); !os.IsNotExist(err) {
		t.Fatalf("файл истории канала не удалён: %v", err)
	}
	for _, p := range []string{diskPath, metaPath, thumbPath} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("артефакт файла %s не удалён: %v", p, err)
		}
	}
	srv.wpMu.Lock()
	_, hasWP := srv.watchParties[fileID]
	srv.wpMu.Unlock()
	if hasWP {
		t.Fatal("сеанс Watch Party по удалённому файлу не закрыт")
	}

	code, data := chatRequest(t, ts, http.MethodGet, "/api/messages?channel=5", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET messages после очистки: %d %s", code, data)
	}
	var msgs []ChannelMessage
	if err := json.Unmarshal(data, &msgs); err != nil {
		t.Fatalf("unmarshal messages: %v", err)
	}
	if len(msgs) != 0 {
		t.Fatalf("история канала не очищена: %+v", msgs)
	}

	// Метаданные и список P2P-сидов продолжают отдаваться для retired-файла.
	code, data = chatRequest(t, ts, http.MethodGet, "/api/meta/"+fileID, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET meta retired: %d %s", code, data)
	}
	var mr metaResponse
	if err := json.Unmarshal(data, &mr); err != nil {
		t.Fatalf("unmarshal meta: %v", err)
	}
	foundSeed := false
	for _, seed := range mr.Seeds {
		if strings.HasSuffix(seed, ":23456") {
			foundSeed = true
			break
		}
	}
	if !foundSeed {
		t.Fatalf("список P2P-сидов потерян после очистки: %+v", mr.Seeds)
	}

	// Серверная раздача чанка уже недоступна (404), но объявление сида работает.
	if code, _ := chatRequest(t, ts, http.MethodGet, "/api/chunk/"+fileID+"/0", nil, nil); code != http.StatusNotFound {
		t.Fatalf("GET chunk retired: ожидался 404, получен %d", code)
	}
	if code, data := chatRequest(t, ts, http.MethodPost, "/api/announce", map[string]any{"id": fileID, "port": 23457}, nil); code != http.StatusOK {
		t.Fatalf("POST announce retired: %d %s", code, data)
	}
}

func TestChannelCleanupCancelledWhenChannelReturns(t *testing.T) {
	srv, base, ts := newChatTestServer(t)
	const channelID = uint32(8)
	const fileID = "filecancel1"
	_, diskPath, metaPath, _ := setupChannelFixture(t, srv, base, channelID, fileID)
	msgStatePath := filepath.Join(base, "state", "messages", "8.json")

	msg := ChannelMessage{
		ID:        "m-cancel-1",
		ChannelID: channelID,
		Sender:    "Alice",
		Kind:      "file",
		FileID:    fileID,
		FileKind:  "video",
		FileSize:  4,
		FileName:  "video.bin",
	}
	if code, data := chatRequest(t, ts, http.MethodPost, "/api/messages?channel=8", msg, nil); code != http.StatusOK {
		t.Fatalf("POST message: %d %s", code, data)
	}

	srv.channelCleanupMin = 1
	srv.channelCleanupUnit = 60 * time.Millisecond

	// Канал исчез — таймер запущен.
	if code, data := chatRequest(t, ts, http.MethodPost, "/api/channels/active", map[string]any{"channels": []uint32{}}, nil); code != http.StatusOK {
		t.Fatalf("POST channels/active (empty): %d %s", code, data)
	}
	time.Sleep(15 * time.Millisecond)

	// Канал вернулся — таймер должен быть отменён.
	if code, data := chatRequest(t, ts, http.MethodPost, "/api/channels/active", map[string]any{"channels": []uint32{channelID}}, nil); code != http.StatusOK {
		t.Fatalf("POST channels/active (return): %d %s", code, data)
	}
	time.Sleep(160 * time.Millisecond)

	srv.mu.Lock()
	_, active := srv.files[fileID]
	srv.mu.Unlock()
	if !active {
		t.Fatal("файл удалён несмотря на возврат канала")
	}
	if _, err := os.Stat(diskPath); err != nil {
		t.Fatalf("файл на диске удалён: %v", err)
	}
	if _, err := os.Stat(metaPath); err != nil {
		t.Fatalf("meta-файл удалён: %v", err)
	}
	if _, err := os.Stat(msgStatePath); err != nil {
		t.Fatalf("история канала удалена: %v", err)
	}
	code, data := chatRequest(t, ts, http.MethodGet, "/api/messages?channel=8", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET messages: %d %s", code, data)
	}
	var msgs []ChannelMessage
	if err := json.Unmarshal(data, &msgs); err != nil {
		t.Fatalf("unmarshal messages: %v", err)
	}
	if len(msgs) != 1 || msgs[0].ID != "m-cancel-1" {
		t.Fatalf("история канала потеряна после возврата: %+v", msgs)
	}
}

func TestChannelCleanupDisabledAndImmediateAndStartup(t *testing.T) {
	// -1 отключает автоудаление.
	srv, base, ts := newChatTestServer(t)
	const chOff = uint32(11)
	const fileOff = "fileoff1"
	_, diskOff, _, _ := setupChannelFixture(t, srv, base, chOff, fileOff)
	srv.channelCleanupMin = -1
	srv.channelCleanupUnit = 10 * time.Millisecond
	if code, data := chatRequest(t, ts, http.MethodPost, "/api/channels/active", map[string]any{"channels": []uint32{}}, nil); code != http.StatusOK {
		t.Fatalf("POST channels/active: %d %s", code, data)
	}
	time.Sleep(60 * time.Millisecond)
	if _, err := os.Stat(diskOff); err != nil {
		t.Fatalf("при chanttl off файл удалён: %v", err)
	}

	// 0 удаляет сразу при исчезновении канала.
	srv2, base2, ts2 := newChatTestServer(t)
	const chZero = uint32(12)
	const fileZero = "filezero1"
	_, diskZero, _, _ := setupChannelFixture(t, srv2, base2, chZero, fileZero)
	srv2.channelCleanupMin = 0
	if code, data := chatRequest(t, ts2, http.MethodPost, "/api/channels/active", map[string]any{"channels": []uint32{}}, nil); code != http.StatusOK {
		t.Fatalf("POST channels/active: %d %s", code, data)
	}
	if _, err := os.Stat(diskZero); !os.IsNotExist(err) {
		t.Fatalf("при chanttl 0 файл не удалён сразу: %v", err)
	}

	// При перезапуске осиротевшие данные канала ставятся на очистку.
	srv3, base3, _ := newChatTestServer(t)
	const chStart = uint32(13)
	const fileStart = "filestart1"
	_, diskStart, _, _ := setupChannelFixture(t, srv3, base3, chStart, fileStart)
	srv3.channelCleanupMin = 1
	srv3.channelCleanupUnit = 20 * time.Millisecond
	srv3.startChannelCleanupOnStartup()
	if !waitChannelCondition(t, 2*time.Second, func() bool {
		_, err := os.Stat(diskStart)
		return os.IsNotExist(err)
	}) {
		t.Fatal("осиротевшие данные канала не удалены после запуска сервера")
	}

	// Смена chanttl без живых наблюдателей не запускает очистку данных.
	srv4, base4, _ := newChatTestServer(t)
	const chNoReport = uint32(14)
	const fileNoReport = "filenoreport1"
	_, diskNoReport, _, _ := setupChannelFixture(t, srv4, base4, chNoReport, fileNoReport)
	srv4.configPath = filepath.Join(base4, "fileserver.json")
	srv4.channelCleanupUnit = 20 * time.Millisecond
	if err := srv4.setChannelCleanupMin(1); err != nil {
		t.Fatalf("setChannelCleanupMin: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if _, err := os.Stat(diskNoReport); err != nil {
		t.Fatalf("очистка запущена без отчётов клиентов: %v", err)
	}
}
