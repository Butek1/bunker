package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const chatTestToken = "chat-test-token"

func newChatTestServer(t *testing.T) (*fileServer, string, *httptest.Server) {
	t.Helper()
	base := t.TempDir()
	uploads := filepath.Join(base, "uploads")
	if err := os.MkdirAll(uploads, 0o755); err != nil {
		t.Fatalf("mkdir uploads: %v", err)
	}
	srv := &fileServer{
		token:        chatTestToken,
		uploadsDir:   uploads,
		baseDir:      base,
		ttl:          time.Hour,
		files:        make(map[string]*FileMeta),
		seeds:        make(map[string]map[string]time.Time),
		seedOwners:   make(map[string]map[string]string),
		watchParties: make(map[string]*wpState),
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return srv, base, ts
}

func chatRequest(t *testing.T, ts *httptest.Server, method, path string, body any, headers map[string]string) (int, []byte) {
	t.Helper()
	code, data, _ := chatRequestWithHeader(t, ts, method, path, body, headers)
	return code, data
}

func chatRequestWithHeader(t *testing.T, ts *httptest.Server, method, path string, body any, headers map[string]string) (int, []byte, http.Header) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, ts.URL+path, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Auth-Token", chatTestToken)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("do request %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, data, resp.Header.Clone()
}

func TestMessagesIsolationDedupeAndPersistence(t *testing.T) {
	_, base, ts := newChatTestServer(t)

	msg := ChannelMessage{
		ID:        "msg1",
		ChannelID: 5,
		Sender:    "Alice",
		Kind:      "text",
		Text:      "привет",
		Time:      time.Now().UTC(),
	}
	if code, data := chatRequest(t, ts, http.MethodPost, "/api/messages?channel=5", msg, nil); code != http.StatusOK {
		t.Fatalf("POST message: %d %s", code, data)
	}
	// Повтор с тем же ID и дубль по тексту/отправителю/времени не добавляются.
	if code, data := chatRequest(t, ts, http.MethodPost, "/api/messages?channel=5", msg, nil); code != http.StatusOK {
		t.Fatalf("POST duplicate id: %d %s", code, data)
	}
	dupText := msg
	dupText.ID = "msg1-dup"
	if code, data := chatRequest(t, ts, http.MethodPost, "/api/messages?channel=5", dupText, nil); code != http.StatusOK {
		t.Fatalf("POST duplicate text: %d %s", code, data)
	}

	// Файловое сообщение и отдельный канал.
	fileMsg := ChannelMessage{
		ID:        "msg2",
		ChannelID: 5,
		Sender:    "Bob",
		Kind:      "file",
		FileID:    "file123",
		FileKind:  "video",
		FileSize:  42,
		FileName:  "movie.mp4",
		Time:      time.Now().UTC().Add(time.Second),
	}
	if code, data := chatRequest(t, ts, http.MethodPost, "/api/messages?channel=5", fileMsg, nil); code != http.StatusOK {
		t.Fatalf("POST file message: %d %s", code, data)
	}
	other := ChannelMessage{ID: "msg3", ChannelID: 6, Sender: "Alice", Kind: "text", Text: "другой канал"}
	if code, data := chatRequest(t, ts, http.MethodPost, "/api/messages?channel=6", other, nil); code != http.StatusOK {
		t.Fatalf("POST other channel: %d %s", code, data)
	}

	code, data := chatRequest(t, ts, http.MethodGet, "/api/messages?channel=5", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET messages: %d %s", code, data)
	}
	var got []ChannelMessage
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal messages: %v (%s)", err, data)
	}
	if len(got) != 2 {
		t.Fatalf("ожидалось 2 сообщения в канале 5, получено %d: %+v", len(got), got)
	}
	if got[0].ID != "msg1" || got[0].Text != "привет" {
		t.Fatalf("первое сообщение: %+v", got[0])
	}
	if got[1].Kind != "file" || got[1].FileID != "file123" || got[1].FileKind != "video" {
		t.Fatalf("файловое сообщение: %+v", got[1])
	}

	// Изоляция канала 6.
	code, data = chatRequest(t, ts, http.MethodGet, "/api/messages?channel=6", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET messages channel 6: %d %s", code, data)
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal channel 6: %v", err)
	}
	if len(got) != 1 || got[0].ID != "msg3" {
		t.Fatalf("канал 6: %+v", got)
	}

	// История сохраняется на диск и читается новым экземпляром сервера.
	srv2 := &fileServer{
		token:        chatTestToken,
		uploadsDir:   filepath.Join(base, "uploads"),
		baseDir:      base,
		ttl:          time.Hour,
		files:        make(map[string]*FileMeta),
		seeds:        make(map[string]map[string]time.Time),
		seedOwners:   make(map[string]map[string]string),
		watchParties: make(map[string]*wpState),
	}
	ts2 := httptest.NewServer(srv2)
	t.Cleanup(ts2.Close)
	code, data = chatRequest(t, ts2, http.MethodGet, "/api/messages?channel=5", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET messages after restart: %d %s", code, data)
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal after restart: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("после перезапуска ожидалось 2 сообщения, получено %d", len(got))
	}
}

func TestAudioFileMessageRoundTrip(t *testing.T) {
	_, _, ts := newChatTestServer(t)
	now := time.Now().UTC()
	for _, msg := range []ChannelMessage{
		{ID: "audio-1", ChannelID: 5, Sender: "Alice", Kind: "audio",
			FileID: "audiofile1", FileKind: "", FileName: "song.mp3", Time: now},
		{ID: "audio-2", ChannelID: 5, Sender: "Bob", Kind: "file",
			FileID: "audiofile2", FileKind: "audio", FileName: "voice.ogg", Time: now.Add(time.Second)},
	} {
		if code, data := chatRequest(t, ts, http.MethodPost, "/api/messages?channel=5", msg, nil); code != http.StatusOK {
			t.Fatalf("POST %s: %d %s", msg.ID, code, data)
		}
	}
	code, data := chatRequest(t, ts, http.MethodGet, "/api/messages?channel=5", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET messages: %d %s", code, data)
	}
	var got []ChannelMessage
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, data)
	}
	if len(got) != 2 {
		t.Fatalf("ожидалось 2 аудиосообщения, получено %d: %+v", len(got), got)
	}
	if got[0].Kind != "audio" || got[0].FileKind != "audio" {
		t.Fatalf("Kind=audio должен сохранить FileKind=audio: %+v", got[0])
	}
	if got[1].Kind != "file" || got[1].FileKind != "audio" {
		t.Fatalf("Kind=file с FileKind=audio изменён: %+v", got[1])
	}
}

func TestMessageEditDeleteAndETag(t *testing.T) {
	srv, base, ts := newChatTestServer(t)
	srv.users = map[string]*serverUser{
		"Alice": {Token: "alice-token"},
		"Bob":   {Token: "bob-token"},
	}
	alice := map[string]string{"X-Auth-Token": "alice-token"}
	bob := map[string]string{"X-Auth-Token": "bob-token"}

	msg := ChannelMessage{
		ID:        "msg-edit",
		ChannelID: 5,
		Sender:    "Alice",
		Kind:      "text",
		Text:      "старый текст",
		Time:      time.Now().UTC(),
	}
	if code, data := chatRequest(t, ts, http.MethodPost, "/api/messages?channel=5", msg, alice); code != http.StatusOK {
		t.Fatalf("POST message: %d %s", code, data)
	}
	code, _, hdr := chatRequestWithHeader(t, ts, http.MethodGet, "/api/messages?channel=5", nil, alice)
	if code != http.StatusOK {
		t.Fatalf("GET messages: %d", code)
	}
	etag1 := hdr.Get("ETag")
	if etag1 == "" {
		t.Fatal("GET messages не вернул ETag")
	}
	if code, _ := chatRequest(t, ts, http.MethodGet, "/api/messages?channel=5", nil, map[string]string{
		"X-Auth-Token": "alice-token", "If-None-Match": etag1,
	}); code != http.StatusNotModified {
		t.Fatalf("условный GET с тем же ETag: ожидался 304, получен %d", code)
	}

	// Чужой пользователь не может редактировать сообщение.
	if code, _ := chatRequest(t, ts, http.MethodPatch, "/api/messages?channel=5", map[string]any{
		"ID": "msg-edit", "Text": "чужое",
	}, bob); code != http.StatusForbidden {
		t.Fatalf("PATCH чужого сообщения: ожидался 403, получен %d", code)
	}
	// Автор редактирует.
	if code, data := chatRequest(t, ts, http.MethodPatch, "/api/messages?channel=5", map[string]any{
		"ID": "msg-edit", "Text": "новый текст",
	}, alice); code != http.StatusOK {
		t.Fatalf("PATCH автором: %d %s", code, data)
	}
	// Пустой текст и несуществующее сообщение отклоняются.
	if code, _ := chatRequest(t, ts, http.MethodPatch, "/api/messages?channel=5", map[string]any{
		"ID": "msg-edit", "Text": "   ",
	}, alice); code != http.StatusBadRequest {
		t.Fatalf("PATCH пустого текста: ожидался 400, получен %d", code)
	}
	if code, _ := chatRequest(t, ts, http.MethodPatch, "/api/messages?channel=5", map[string]any{
		"ID": "missing", "Text": "x",
	}, alice); code != http.StatusNotFound {
		t.Fatalf("PATCH несуществующего: ожидался 404, получен %d", code)
	}
	if code, _ := chatRequest(t, ts, http.MethodPatch, "/api/messages?channel=5", map[string]any{
		"ID": "msg-edit", "Text": "x",
	}, map[string]string{"X-Auth-Token": "alice-token"}); code != http.StatusOK {
		t.Fatalf("повторный PATCH: %d", code)
	}

	// Старый ETag инвалидирован, новый даёт 304; текст сохранён на диск.
	code, data, hdr := chatRequestWithHeader(t, ts, http.MethodGet, "/api/messages?channel=5", nil, map[string]string{
		"X-Auth-Token": "alice-token", "If-None-Match": etag1,
	})
	if code != http.StatusOK {
		t.Fatalf("GET после PATCH: ожидался 200, получен %d %s", code, data)
	}
	etag2 := hdr.Get("ETag")
	if etag2 == "" || etag2 == etag1 {
		t.Fatalf("ETag не изменился после PATCH: %q -> %q", etag1, etag2)
	}
	var got []ChannelMessage
	if err := json.Unmarshal(data, &got); err != nil || len(got) != 1 || got[0].Text != "x" {
		t.Fatalf("сообщение после PATCH: %+v err=%v", got, err)
	}
	if code, _ := chatRequest(t, ts, http.MethodGet, "/api/messages?channel=5", nil, map[string]string{
		"X-Auth-Token": "alice-token", "If-None-Match": etag2,
	}); code != http.StatusNotModified {
		t.Fatalf("условный GET с новым ETag: ожидался 304, получен %d", code)
	}
	rawDisk, err := os.ReadFile(filepath.Join(base, "state", "messages", "5.json"))
	if err != nil {
		t.Fatalf("чтение сохранённой истории: %v", err)
	}
	var persisted []ChannelMessage
	if err := json.Unmarshal(rawDisk, &persisted); err != nil || len(persisted) != 1 || persisted[0].Text != "x" {
		t.Fatalf("история на диске: %+v err=%v", persisted, err)
	}

	// Удалять может только автор.
	if code, _ := chatRequest(t, ts, http.MethodDelete, "/api/messages?channel=5&id=msg-edit", nil, bob); code != http.StatusForbidden {
		t.Fatalf("DELETE чужого сообщения: ожидался 403, получен %d", code)
	}
	if code, data := chatRequest(t, ts, http.MethodDelete, "/api/messages?channel=5&id=msg-edit", nil, alice); code != http.StatusOK {
		t.Fatalf("DELETE автором: %d %s", code, data)
	}
	code, data, hdr = chatRequestWithHeader(t, ts, http.MethodGet, "/api/messages?channel=5", nil, alice)
	if code != http.StatusOK {
		t.Fatalf("GET после DELETE: %d %s", code, data)
	}
	if hdr.Get("ETag") == etag2 {
		t.Fatal("ETag не изменился после DELETE")
	}
	if err := json.Unmarshal(data, &got); err != nil || len(got) != 0 {
		t.Fatalf("история после DELETE: %+v err=%v", got, err)
	}
	if code, _ := chatRequest(t, ts, http.MethodDelete, "/api/messages?channel=5&id=msg-edit", nil, alice); code != http.StatusNotFound {
		t.Fatalf("повторный DELETE: ожидался 404, получен %d", code)
	}
}

func TestDeleteFileAndFileMessageAuthorOnly(t *testing.T) {
	srv, _, ts := newChatTestServer(t)
	srv.users = map[string]*serverUser{
		"Alice": {Token: "alice-token"},
		"Bob":   {Token: "bob-token"},
	}
	alice := map[string]string{"X-Auth-Token": "alice-token"}
	bob := map[string]string{"X-Auth-Token": "bob-token"}
	const channelID = 5

	addFile := func(id, sender string) {
		t.Helper()
		diskName := id + "_clip.mp4"
		if err := os.WriteFile(filepath.Join(srv.uploadsDir, diskName), []byte("data"), 0o644); err != nil {
			t.Fatalf("запись файла: %v", err)
		}
		meta := &FileMeta{
			ID: id, Name: "clip.mp4", Size: 4, CreatedAt: time.Now().UTC(),
			DiskName: diskName, ChannelID: channelID, Sender: sender,
		}
		if err := srv.saveMeta(meta); err != nil {
			t.Fatalf("saveMeta: %v", err)
		}
		srv.mu.Lock()
		srv.seeds[id] = map[string]time.Time{"seed": time.Now()}
		srv.mu.Unlock()
		srv.wpMu.Lock()
		srv.watchParties[id] = &wpState{Active: true, Host: sender}
		srv.wpMu.Unlock()
	}

	// Удаление файла через DELETE /api/files/<id>.
	addFile("file-del", "Alice")
	fileMsg := ChannelMessage{
		ID: "fmsg1", ChannelID: channelID, Sender: "Alice", Kind: "file",
		FileID: "file-del", FileKind: "video", FileName: "clip.mp4", Time: time.Now().UTC(),
	}
	if code, data := chatRequest(t, ts, http.MethodPost, "/api/messages?channel=5", fileMsg, alice); code != http.StatusOK {
		t.Fatalf("POST file message: %d %s", code, data)
	}
	if code, _ := chatRequest(t, ts, http.MethodDelete, "/api/files/file-del?channel=5", nil, bob); code != http.StatusForbidden {
		t.Fatalf("DELETE файла чужим: ожидался 403, получен %d", code)
	}
	if srv.getFile("file-del") == nil {
		t.Fatal("файл удалён после запрещённого запроса")
	}
	if code, data := chatRequest(t, ts, http.MethodDelete, "/api/files/file-del?channel=5", nil, alice); code != http.StatusOK {
		t.Fatalf("DELETE файла автором: %d %s", code, data)
	}
	if srv.getFile("file-del") != nil {
		t.Fatal("метаданные файла остались после удаления")
	}
	if _, err := os.Stat(filepath.Join(srv.uploadsDir, "file-del_clip.mp4")); !os.IsNotExist(err) {
		t.Fatalf("файл на диске остался: %v", err)
	}
	if _, ok := srv.seeds["file-del"]; ok {
		t.Fatal("сиды файла остались после удаления")
	}
	srv.wpMu.Lock()
	_, wpLeft := srv.watchParties["file-del"]
	srv.wpMu.Unlock()
	if wpLeft {
		t.Fatal("watch party осталась после удаления файла")
	}
	code, data, _ := chatRequestWithHeader(t, ts, http.MethodGet, "/api/messages?channel=5", nil, alice)
	if code != http.StatusOK {
		t.Fatalf("GET messages: %d %s", code, data)
	}
	var msgs []ChannelMessage
	if err := json.Unmarshal(data, &msgs); err != nil || len(msgs) != 0 {
		t.Fatalf("связанные сообщения остались: %+v err=%v", msgs, err)
	}
	if code, _ := chatRequest(t, ts, http.MethodDelete, "/api/files/file-del?channel=5", nil, alice); code != http.StatusNotFound {
		t.Fatalf("повторное удаление файла: ожидался 404, получен %d", code)
	}

	// Удаление файла через DELETE сообщения (файловое сообщение).
	addFile("file-msg-del", "Bob")
	fileMsg2 := ChannelMessage{
		ID: "fmsg2", ChannelID: channelID, Sender: "Bob", Kind: "file",
		FileID: "file-msg-del", FileKind: "image", FileName: "clip.mp4", Time: time.Now().UTC(),
	}
	if code, data := chatRequest(t, ts, http.MethodPost, "/api/messages?channel=5", fileMsg2, bob); code != http.StatusOK {
		t.Fatalf("POST file message 2: %d %s", code, data)
	}
	if code, _ := chatRequest(t, ts, http.MethodDelete, "/api/messages?channel=5&id=fmsg2", nil, alice); code != http.StatusForbidden {
		t.Fatalf("DELETE чужого файлового сообщения: ожидался 403, получен %d", code)
	}
	if srv.getFile("file-msg-del") == nil {
		t.Fatal("файл удалён после запрещённого DELETE сообщения")
	}
	if code, data := chatRequest(t, ts, http.MethodDelete, "/api/messages?channel=5&id=fmsg2", nil, bob); code != http.StatusOK {
		t.Fatalf("DELETE файлового сообщения автором: %d %s", code, data)
	}
	if srv.getFile("file-msg-del") != nil {
		t.Fatal("файл остался после удаления файлового сообщения")
	}
	code, data, _ = chatRequestWithHeader(t, ts, http.MethodGet, "/api/messages?channel=5", nil, bob)
	if code != http.StatusOK {
		t.Fatalf("GET messages после удаления файлового сообщения: %d %s", code, data)
	}
	if err := json.Unmarshal(data, &msgs); err != nil || len(msgs) != 0 {
		t.Fatalf("сообщение файла осталось: %+v err=%v", msgs, err)
	}
	// Редактировать файловое сообщение нельзя.
	if code, _ := chatRequest(t, ts, http.MethodPatch, "/api/messages?channel=5", map[string]any{
		"ID": "fmsg2", "Text": "x",
	}, bob); code != http.StatusNotFound {
		t.Fatalf("PATCH удалённого сообщения: ожидался 404, получен %d", code)
	}
}

func TestClearStorageRemovesFileMessages(t *testing.T) {
	api := newWatchPartyTestAPI(t)
	srv := api.srv
	meta := api.upload("/api/upload?name=movie.mp4&channel=7&sender=user1", []byte("video-data"))

	now := time.Now().UTC()
	for _, msg := range []ChannelMessage{
		{ID: "txt-clear", ChannelID: 7, Sender: "user1", Kind: "text", Text: "привет", Time: now},
		{ID: "file-clear", ChannelID: 7, Sender: "user1", Kind: "file", FileID: meta.ID,
			FileKind: "video", FileName: "movie.mp4", Time: now.Add(time.Second)},
	} {
		if status, data := api.request(http.MethodPost, "/api/messages?channel=7", msg); status != http.StatusOK {
			t.Fatalf("POST message %s: status=%d body=%s", msg.ID, status, data)
		}
	}
	getMessages := func() []ChannelMessage {
		t.Helper()
		status, data := api.request(http.MethodGet, "/api/messages?channel=7", nil)
		if status != http.StatusOK {
			t.Fatalf("GET messages: status=%d body=%s", status, data)
		}
		var msgs []ChannelMessage
		if err := json.Unmarshal(data, &msgs); err != nil {
			t.Fatalf("decode messages: %v (%s)", err, data)
		}
		return msgs
	}
	if got := getMessages(); len(got) != 2 {
		t.Fatalf("до очистки ожидалось 2 сообщения, получено %d: %+v", len(got), got)
	}

	if removed := srv.clearStorage(); removed != 1 {
		t.Fatalf("clearStorage должен вернуть 1 файл, получено %d", removed)
	}
	got := getMessages()
	if len(got) != 1 || got[0].ID != "txt-clear" || got[0].Text != "привет" {
		t.Fatalf("после clear в чате не должно быть карточки файла: %+v", got)
	}
	persistedPath := filepath.Join(srv.stateDir(), "messages", "7.json")
	raw, err := os.ReadFile(persistedPath)
	if err != nil {
		t.Fatalf("чтение истории на диске: %v", err)
	}
	var persisted []ChannelMessage
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatalf("decode persisted: %v", err)
	}
	if len(persisted) != 1 || persisted[0].ID != "txt-clear" {
		t.Fatalf("на диске осталась карточка файла: %+v", persisted)
	}
}

func TestReconcileAndDeletePurgeFileMessages(t *testing.T) {
	api := newWatchPartyTestAPI(t)
	srv := api.srv
	keep := api.upload("/api/upload?name=keep.mp4&channel=7&sender=user1", []byte("keep"))
	drop := api.upload("/api/upload?name=drop.mp4&channel=7&sender=user1", []byte("drop"))

	now := time.Now().UTC()
	// Старая осиротевшая карточка на диске, как после очистки старой версией сервера.
	msgDir := filepath.Join(srv.stateDir(), "messages")
	if err := os.MkdirAll(msgDir, 0o755); err != nil {
		t.Fatalf("mkdir messages: %v", err)
	}
	stale := []ChannelMessage{
		{ID: "stale-file", ChannelID: 9, Sender: "user1", Kind: "file",
			FileID: "deleted-long-ago", FileName: "old.mp4", Time: now},
		{ID: "text-9", ChannelID: 9, Sender: "user1", Kind: "text", Text: "остаётся", Time: now.Add(time.Second)},
	}
	encoded, err := json.Marshal(stale)
	if err != nil {
		t.Fatalf("marshal stale: %v", err)
	}
	if err := os.WriteFile(filepath.Join(msgDir, "9.json"), encoded, 0o644); err != nil {
		t.Fatalf("write stale messages: %v", err)
	}

	if removed := srv.reconcileFileMessages(); removed != 1 {
		t.Fatalf("reconcileFileMessages должен удалить 1 сообщение, удалено %d", removed)
	}
	status, data := api.request(http.MethodGet, "/api/messages?channel=9", nil)
	if status != http.StatusOK {
		t.Fatalf("GET channel 9: status=%d body=%s", status, data)
	}
	var got []ChannelMessage
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode channel 9: %v", err)
	}
	if len(got) != 1 || got[0].ID != "text-9" {
		t.Fatalf("после reconcile в канале 9: %+v", got)
	}

	for i, meta := range []FileMeta{keep, drop} {
		msg := ChannelMessage{
			ID: "file-msg-" + meta.ID, ChannelID: 7, Sender: "user1", Kind: "file",
			FileID: meta.ID, FileKind: "video", FileName: meta.Name,
			Time: now.Add(time.Duration(i+1) * time.Second),
		}
		if status, data := api.request(http.MethodPost, "/api/messages?channel=7", msg); status != http.StatusOK {
			t.Fatalf("POST file message: status=%d body=%s", status, data)
		}
	}
	if !srv.deleteFileByID(drop.ID) {
		t.Fatal("deleteFileByID не нашёл файл")
	}
	status, data = api.request(http.MethodGet, "/api/messages?channel=7", nil)
	if status != http.StatusOK {
		t.Fatalf("GET channel 7: status=%d body=%s", status, data)
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode channel 7: %v", err)
	}
	if len(got) != 1 || got[0].FileID != keep.ID {
		t.Fatalf("после удаления drop в канале осталась неверная история: %+v", got)
	}

	// cleanup по TTL тоже убирает карточку удалённого файла.
	srv.mu.Lock()
	srv.files[keep.ID].CreatedAt = time.Now().UTC().Add(-2 * time.Hour)
	srv.mu.Unlock()
	srv.cleanup()
	status, data = api.request(http.MethodGet, "/api/messages?channel=7", nil)
	if status != http.StatusOK {
		t.Fatalf("GET channel 7 после cleanup: status=%d body=%s", status, data)
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode channel 7 after cleanup: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("после cleanup карточки файлов должны быть удалены: %+v", got)
	}
}

func TestProtectedChannelRequiresPasswordOrPresence(t *testing.T) {
	_, _, ts := newChatTestServer(t)

	const channelID = 7
	const password = "s3cret"
	sum := sha256.Sum256([]byte(password))
	code, data := chatRequest(t, ts, http.MethodPost, "/api/channels", map[string]any{
		"channel_id":    channelID,
		"password_hash": hex.EncodeToString(sum[:]),
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("POST /api/channels: %d %s", code, data)
	}

	msg := ChannelMessage{ID: "m1", ChannelID: channelID, Sender: "Alice", Kind: "text", Text: "секрет"}
	// Без пароля и без присутствия — отказ.
	if code, _ := chatRequest(t, ts, http.MethodGet, "/api/messages?channel=7", nil, nil); code != http.StatusForbidden {
		t.Fatalf("GET messages без пароля: ожидался 403, получен %d", code)
	}
	if code, _ := chatRequest(t, ts, http.MethodGet, "/api/files?channel=7", nil, nil); code != http.StatusForbidden {
		t.Fatalf("GET files без пароля: ожидался 403, получен %d", code)
	}
	if code, _ := chatRequest(t, ts, http.MethodPost, "/api/messages?channel=7", msg, nil); code != http.StatusForbidden {
		t.Fatalf("POST message без пароля: ожидался 403, получен %d", code)
	}

	// С верным паролем доступ есть.
	if code, data := chatRequest(t, ts, http.MethodPost, "/api/messages?channel=7", msg, map[string]string{"X-Channel-Password": password}); code != http.StatusOK {
		t.Fatalf("POST message с паролем: %d %s", code, data)
	}
	if code, data := chatRequest(t, ts, http.MethodGet, "/api/messages?channel=7", nil, map[string]string{"X-Channel-Password": password}); code != http.StatusOK {
		t.Fatalf("GET messages с паролем: %d %s", code, data)
	}
	if code, data := chatRequest(t, ts, http.MethodGet, "/api/files?channel=7", nil, map[string]string{"X-Channel-Password": password}); code != http.StatusOK {
		t.Fatalf("GET files с паролем: %d %s", code, data)
	}

	// Неверный пароль.
	if code, _ := chatRequest(t, ts, http.MethodGet, "/api/messages?channel=7", nil, map[string]string{"X-Channel-Password": "wrong"}); code != http.StatusForbidden {
		t.Fatalf("GET messages с неверным паролем: ожидался 403, получен %d", code)
	}

	// Активное присутствие в голосовом канале подтверждает доступ.
	if code, data := chatRequest(t, ts, http.MethodGet, "/api/messages?channel=7", nil, map[string]string{"X-Voice-Channel": "7"}); code != http.StatusOK {
		t.Fatalf("GET messages по присутствию: %d %s", code, data)
	}
	// Переход в другой голосовой канал закрывает доступ.
	if code, _ := chatRequest(t, ts, http.MethodGet, "/api/messages?channel=7", nil, map[string]string{"X-Voice-Channel": "8"}); code != http.StatusForbidden {
		t.Fatalf("GET messages после выхода из канала: ожидался 403, получен %d", code)
	}

	// Незащищённый канал доступен всем.
	if code, data := chatRequest(t, ts, http.MethodGet, "/api/messages?channel=5", nil, nil); code != http.StatusOK {
		t.Fatalf("GET messages незащищённого канала: %d %s", code, data)
	}
}
