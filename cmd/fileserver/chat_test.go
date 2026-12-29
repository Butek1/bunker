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
	return resp.StatusCode, data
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
