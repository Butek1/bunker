package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"layeh.com/gumble/gumble"
)

func TestBuildProtectedChannelACL(t *testing.T) {
	ch := &gumble.Channel{ID: 42, Name: "secret"}
	acl := buildProtectedChannelACL(ch, "pass")
	if acl == nil {
		t.Fatal("ожидался непустой ACL")
	}
	if acl.Channel != ch || !acl.Inherits {
		t.Fatalf("неверный канал/наследование: %+v", acl)
	}
	if len(acl.Rules) != 2 {
		t.Fatalf("ожидалось 2 правила, получено %d", len(acl.Rules))
	}
	deny := acl.Rules[0]
	if deny.Group == nil || deny.Group.Name != gumble.ACLGroupEveryone ||
		!deny.AppliesCurrent || !deny.Denied.Has(gumble.PermissionEnter) {
		t.Fatalf("правило запрета для all неверно: %+v", deny)
	}
	allow := acl.Rules[1]
	if allow.Group == nil || allow.Group.Name != "#pass" ||
		!allow.AppliesCurrent || !allow.Granted.Has(gumble.PermissionEnter) {
		t.Fatalf("правило разрешения для #pass неверно: %+v", allow)
	}
	if buildProtectedChannelACL(ch, "   ") != nil {
		t.Fatal("пустой пароль не должен создавать ACL")
	}
	if buildProtectedChannelACL(nil, "pass") != nil {
		t.Fatal("nil-канал не должен создавать ACL")
	}
}

func TestConfigureRequestAddsVoiceChannelAndPassword(t *testing.T) {
	p := &P2PManager{states: map[string]*localFileState{}}
	p.SetVoiceChannel(9)
	p.SetChannelPassword(7, "pw")

	req := httptest.NewRequest(http.MethodGet, "/api/files?channel=7", nil)
	p.configureRequest(req, 7, "")
	if got := req.Header.Get("X-Voice-Channel"); got != "9" {
		t.Fatalf("X-Voice-Channel=%q, ожидалось 9", got)
	}
	if got := req.Header.Get("X-Channel-Password"); got != "pw" {
		t.Fatalf("X-Channel-Password=%q, ожидалось pw", got)
	}

	// Для корневого канала пароль не отправляется.
	req2 := httptest.NewRequest(http.MethodGet, "/api/messages?channel=0", nil)
	p.configureRequest(req2, 0, "")
	if got := req2.Header.Get("X-Channel-Password"); got != "" {
		t.Fatalf("для корня не ожидался пароль, получено %q", got)
	}
	if got := req2.Header.Get("X-Voice-Channel"); got != "9" {
		t.Fatalf("X-Voice-Channel=%q, ожидалось 9", got)
	}

	// Явный пароль имеет приоритет над сохранённым.
	req3 := httptest.NewRequest(http.MethodGet, "/api/messages?channel=7", nil)
	p.configureRequest(req3, 7, "override")
	if got := req3.Header.Get("X-Channel-Password"); got != "override" {
		t.Fatalf("X-Channel-Password=%q, ожидалось override", got)
	}
}

func makeTestLocalState(t *testing.T, p *P2PManager, id string, channelID uint32, data []byte) {
	t.Helper()
	sum := sha256.Sum256(data)
	meta := FileMeta{
		ID:          id,
		Name:        id + ".bin",
		Size:        int64(len(data)),
		ChunkSize:   fileChunkSizeDefault,
		ChunkHashes: []string{hex.EncodeToString(sum[:])},
		ChannelID:   channelID,
	}
	if err := os.WriteFile(p.dataPath(&meta), data, 0o644); err != nil {
		t.Fatalf("write %s: %v", id, err)
	}
	p.states[id] = &localFileState{
		Meta:     meta,
		Chunks:   []int{0},
		Complete: true,
		P2PToken: "p2p-token-" + id,
		chunkSet: map[int]bool{0: true},
	}
}

func TestGlobalSeedingIgnoresCurrentChannel(t *testing.T) {
	p := &P2PManager{
		dir:    t.TempDir(),
		states: map[string]*localFileState{},
	}
	makeTestLocalState(t, p, "file-a", 3, []byte("alpha"))
	makeTestLocalState(t, p, "file-b", 7, []byte("beta"))

	// Переключаемся в другой канал — локальный индекс остаётся глобальным.
	p.SetVoiceChannel(99)
	ids := p.localIDs()
	got := strings.Join(ids, ",")
	if got != "file-a,file-b" {
		t.Fatalf("localIDs=%q, ожидались file-a,file-b", got)
	}

	for _, id := range ids {
		req := httptest.NewRequest(http.MethodGet, "/p2p/chunk/"+id+"/0", nil)
		req.Header.Set("X-Auth-Token", "p2p-token-"+id)
		rec := httptest.NewRecorder()
		p.handleSeedChunk(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("отдача %s: код %d (%s)", id, rec.Code, rec.Body.String())
		}
		if rec.Body.Len() == 0 {
			t.Fatalf("пустой чанк для %s", id)
		}
	}
}

func TestMergeServerMessagesDeduplicates(t *testing.T) {
	a := &App{
		cfg:         &Config{Nickname: "Alice"},
		chatHistory: make(map[uint32][]ChatMessage),
	}
	now := time.Now().Local().Truncate(time.Second)
	a.chatHistory[1] = []ChatMessage{
		{ID: "local-text", ChannelID: 1, Sender: "Alice", Kind: "text", Text: "привет", Time: now, IsSelf: true},
		{ID: "local-file", ChannelID: 1, Sender: "Bob", Kind: "file", FileID: "f1", FileKind: "video", FileName: "v.mp4", Time: now},
	}
	serverMsgs := []ChatMessage{
		{ID: "srv-text", ChannelID: 1, Sender: "Alice", Kind: "text", Text: "привет", Time: now.Add(2 * time.Second)},
		{ID: "srv-new", ChannelID: 1, Sender: "Alice", Kind: "text", Text: "новое", Time: now.Add(3 * time.Second)},
		{ID: "srv-file1", ChannelID: 1, Sender: "Bob", Kind: "file", FileID: "f1", FileKind: "video", FileName: "v.mp4", Time: now},
		{ID: "srv-file2", ChannelID: 1, Sender: "Bob", Kind: "file", FileID: "f2", FileKind: "image", FileName: "i.png", Time: now.Add(4 * time.Second)},
	}
	a.mergeServerMessages(1, serverMsgs)
	hist := a.chatHistory[1]
	if len(hist) != 4 {
		t.Fatalf("ожидалось 4 уникальных сообщения, получено %d: %+v", len(hist), hist)
	}
	// Дубликат текста обновил ID и время локальной записи, не создавая новую.
	if hist[1].ID != "srv-text" || hist[1].Text != "привет" || !hist[1].IsSelf {
		t.Fatalf("дедупликация текста: %+v", hist[1])
	}
	// Файл f1 не продублирован, f2 добавлен.
	files := map[string]int{}
	for _, m := range hist {
		if m.Kind == "file" {
			files[m.FileID]++
		}
	}
	if files["f1"] != 1 || files["f2"] != 1 {
		t.Fatalf("файлы после слияния: %+v", files)
	}
	// Повторное слияние идемпотентно.
	a.mergeServerMessages(1, serverMsgs)
	if len(a.chatHistory[1]) != 4 {
		t.Fatalf("повторное слияние продублировало историю: %d", len(a.chatHistory[1]))
	}
}

func TestP2PProtectedChannelRequests(t *testing.T) {
	const (
		token    = "tok"
		password = "secret"
		channel  = 7
	)
	sum := sha256.Sum256([]byte(password))
	wantHash := hex.EncodeToString(sum[:])
	var registeredHash string
	allow := func(r *http.Request) bool {
		return r.Header.Get("X-Channel-Password") == password ||
			r.Header.Get("X-Voice-Channel") == "7"
	}
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Auth-Token") != token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		ch := r.URL.Query().Get("channel")
		switch r.URL.Path {
		case "/api/channels":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			registeredHash, _ = body["password_hash"].(string)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/messages":
			if r.Method == http.MethodGet {
				if ch == "7" && !allow(r) {
					http.Error(w, "channel password required", http.StatusForbidden)
					return
				}
				w.WriteHeader(http.StatusOK)
				if ch == "7" {
					_, _ = w.Write([]byte(`[{"ID":"m1","ChannelID":7,"Sender":"Bob","Kind":"text","Text":"hi","Time":"2026-01-01T00:00:00Z"}]`))
				} else {
					_, _ = w.Write([]byte(`[]`))
				}
				return
			}
			if r.Method == http.MethodPost {
				if ch == "7" && !allow(r) {
					http.Error(w, "channel password required", http.StatusForbidden)
					return
				}
				_, _ = io.Copy(io.Discard, r.Body)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{}`))
				return
			}
			http.Error(w, "method", http.StatusMethodNotAllowed)
		case "/api/files":
			if ch == "7" && !allow(r) {
				http.Error(w, "channel password required", http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)

	hostPort := strings.TrimPrefix(ts.URL, "https://")
	host, portStr, err := net.SplitHostPort(hostPort)
	if err != nil {
		t.Fatalf("разбор адреса тестового сервера: %v", err)
	}
	port := 0
	for _, c := range portStr {
		port = port*10 + int(c-'0')
	}
	p := &P2PManager{
		host:             host,
		port:             port,
		token:            token,
		httpClient:       ts.Client(),
		dir:              t.TempDir(),
		states:           map[string]*localFileState{},
		announceCh:       make(chan struct{}, 1),
		stopCh:           make(chan struct{}),
		channelPasswords: map[uint32]string{},
	}

	ctx := context.Background()
	if err := p.RegisterChannel(ctx, channel, password); err != nil {
		t.Fatalf("RegisterChannel: %v", err)
	}
	if registeredHash != wantHash {
		t.Fatalf("хэш пароля %q, ожидался %q", registeredHash, wantHash)
	}

	// Без пароля и без присутствия — ошибка пароля.
	p.SetVoiceChannel(0)
	if _, err := p.FetchMessages(channel); !errors.Is(err, ErrChannelPasswordRequired) {
		t.Fatalf("FetchMessages без доступа: %v", err)
	}
	if _, err := p.FetchFiles(channel); !errors.Is(err, ErrChannelPasswordRequired) {
		t.Fatalf("FetchFiles без доступа: %v", err)
	}
	if err := p.SaveMessage(ctx, ChatMessage{ChannelID: channel, Sender: "Alice", Kind: "text", Text: "x"}); !errors.Is(err, ErrChannelPasswordRequired) {
		t.Fatalf("SaveMessage без доступа: %v", err)
	}

	// Присутствие в голосовом канале открывает доступ.
	p.SetVoiceChannel(channel)
	msgs, err := p.FetchMessages(channel)
	if err != nil || len(msgs) != 1 || msgs[0].Text != "hi" {
		t.Fatalf("FetchMessages по присутствию: msgs=%+v err=%v", msgs, err)
	}
	if err := p.SaveMessage(ctx, ChatMessage{ChannelID: channel, Sender: "Alice", Kind: "text", Text: "ok"}); err != nil {
		t.Fatalf("SaveMessage по присутствию: %v", err)
	}

	// Вне канала неверный пароль не принимается, верный — сохраняется.
	p.SetVoiceChannel(0)
	if err := p.ValidateChannelPassword(channel, "wrong"); !errors.Is(err, ErrChannelPasswordRequired) {
		t.Fatalf("ValidateChannelPassword неверный: %v", err)
	}
	if err := p.ValidateChannelPassword(channel, password); err != nil {
		t.Fatalf("ValidateChannelPassword верный: %v", err)
	}
	if p.ChannelPassword(channel) != password {
		t.Fatalf("пароль канала не сохранён: %q", p.ChannelPassword(channel))
	}
	if _, err := p.FetchFiles(channel); err != nil {
		t.Fatalf("FetchFiles с сохранённым паролем: %v", err)
	}
	if err := p.SaveMessage(ctx, ChatMessage{ChannelID: channel, Sender: "Alice", Kind: "text", Text: "ok"}); err != nil {
		t.Fatalf("SaveMessage с сохранённым паролем: %v", err)
	}
}
