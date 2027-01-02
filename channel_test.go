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
	"sync"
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

func TestMergeServerMessagesMapsAudioKind(t *testing.T) {
	a := &App{
		cfg:         &Config{Nickname: "Alice"},
		chatHistory: make(map[uint32][]ChatMessage),
	}
	now := time.Now().Local().Truncate(time.Second)
	serverMsgs := []ChatMessage{
		{ID: "srv-audio", ChannelID: 1, Sender: "Bob", Kind: "audio",
			FileID: "a1", FileName: "song.mp3", Time: now},
	}
	a.mergeServerMessages(1, serverMsgs)
	hist := a.chatHistory[1]
	if len(hist) != 1 {
		t.Fatalf("ожидалось 1 сообщение, получено %d: %+v", len(hist), hist)
	}
	if hist[0].Kind != "file" || hist[0].FileKind != "audio" || hist[0].FileID != "a1" {
		t.Fatalf("аудиосообщение нормализовано неверно: %+v", hist[0])
	}
}

func TestMergeServerMessagesSyncsEditDeleteAndLocal(t *testing.T) {
	a := &App{
		cfg:         &Config{Nickname: "Alice"},
		chatHistory: make(map[uint32][]ChatMessage),
	}
	now := time.Now().Local().Truncate(time.Second)
	a.chatHistory[1] = []ChatMessage{
		{ID: "mumble-in", ChannelID: 1, Sender: "Bob", Kind: "text", Text: "из mumble", Time: now.Add(-10 * time.Second)},
		{ID: "local-self", ChannelID: 1, Sender: "Alice", Kind: "text", Text: "привет", Time: now, IsSelf: true, Synced: false},
		{ID: "srv-edit", ChannelID: 1, Sender: "Alice", Kind: "text", Text: "старое", Time: now.Add(time.Second), IsSelf: true, Synced: true},
		{ID: "srv-gone", ChannelID: 1, Sender: "Bob", Kind: "text", Text: "удалили", Time: now.Add(2 * time.Second), Synced: true},
		{ID: "mumble-echo", ChannelID: 1, Sender: "Bob", Kind: "text", Text: "эхо", Time: now.Add(3 * time.Second)},
	}
	serverMsgs := []ChatMessage{
		{ID: "srv-text", ChannelID: 1, Sender: "Alice", Kind: "text", Text: "привет", Time: now.Add(2 * time.Second)},
		{ID: "srv-edit", ChannelID: 1, Sender: "Alice", Kind: "text", Text: "новое", Time: now.Add(time.Second)},
	}
	changed, added := a.mergeServerMessages(1, serverMsgs)
	if !changed || added {
		t.Fatalf("mergeServerMessages: changed=%v added=%v, ожидалось true/false", changed, added)
	}
	hist := a.chatHistory[1]
	if len(hist) != 4 {
		t.Fatalf("ожидалось 4 сообщения, получено %d: %+v", len(hist), hist)
	}
	byID := make(map[string]ChatMessage, len(hist))
	for _, m := range hist {
		byID[m.ID] = m
	}
	if _, ok := byID["mumble-in"]; !ok {
		t.Fatal("локальное входящее сообщение Mumble удалено")
	}
	if _, ok := byID["mumble-echo"]; !ok {
		t.Fatal("локальное сообщение без серверного подтверждения удалено")
	}
	if _, ok := byID["srv-gone"]; ok {
		t.Fatal("серверное удалённое сообщение осталось в истории")
	}
	m, ok := byID["srv-text"]
	if !ok || m.Text != "привет" || !m.Synced || !m.IsSelf {
		t.Fatalf("своё локальное сообщение не сопоставлено с серверным: %+v", byID)
	}
	if edit, ok := byID["srv-edit"]; !ok || edit.Text != "новое" {
		t.Fatalf("отредактированное сообщение не обновлено: %+v", byID)
	}

	// Повторное слияние с тем же ответом ничего не меняет.
	changed, added = a.mergeServerMessages(1, serverMsgs)
	if changed || added {
		t.Fatalf("повторное слияние: changed=%v added=%v", changed, added)
	}
}

func TestMergeFeedFilesPrunesRemovedServerFiles(t *testing.T) {
	now := time.Now().Local().Truncate(time.Second)
	a := &App{
		cfg:             &Config{Nickname: "Alice"},
		chatHistory:     make(map[uint32][]ChatMessage),
		fileCards:       make(map[string]*fileCardRuntime),
		wpSessions:      make(map[string]*watchPartyState),
		viewedChannelID: 1,
	}
	a.chatHistory[1] = []ChatMessage{
		{ID: "f1", ChannelID: 1, Sender: "Alice", Kind: "file", FileID: "f1", FileKind: "video", FileName: "a.mp4", Time: now.Add(-10 * time.Second), Synced: true},
		{ID: "f2", ChannelID: 1, Sender: "Bob", Kind: "file", FileID: "f2", FileKind: "video", FileName: "b.mp4", Time: now.Add(-9 * time.Second), Synced: true},
		{ID: "new", ChannelID: 1, Sender: "Bob", Kind: "file", FileID: "new", FileKind: "image", FileName: "n.png", Time: now.Add(5 * time.Second), Synced: true},
		{ID: "local", ChannelID: 1, Sender: "Bob", Kind: "file", FileID: "local", FileKind: "file", FileName: "l.bin", Time: now.Add(6 * time.Second), Synced: false},
	}
	old := time.Now().UTC().Add(-time.Minute)
	a.fileCards["f1"] = &fileCardRuntime{Meta: &FileMeta{ID: "f1", ChannelID: 1, CreatedAt: old}}
	a.fileCards["f2"] = &fileCardRuntime{Meta: &FileMeta{ID: "f2", ChannelID: 1, CreatedAt: old}}
	a.wpSessions["f2"] = &watchPartyState{FileID: "f2"}
	a.wpSessions["f1"] = &watchPartyState{FileID: "f1"}

	before := now
	changed := a.mergeFeedFiles(1, []FileMeta{
		{ID: "f1", Name: "a.mp4", Size: 10, ChannelID: 1, Sender: "Alice", CreatedAt: old},
	}, before)
	if !changed {
		t.Fatal("mergeFeedFiles не вернул changed=true")
	}
	hist := a.chatHistory[1]
	byID := make(map[string]ChatMessage, len(hist))
	for _, m := range hist {
		byID[m.ID] = m
	}
	if _, ok := byID["f2"]; ok {
		t.Fatal("удалённый с сервера файл f2 остался в истории")
	}
	if _, ok := byID["new"]; !ok {
		t.Fatal("свежий файл new удалён как гонка со снимком")
	}
	if _, ok := byID["local"]; !ok {
		t.Fatal("локальный несинхронизированный файл удалён")
	}
	if m, ok := byID["f1"]; !ok || !m.Synced || m.FileSize != 10 {
		t.Fatalf("f1 не обновлён: %+v", byID)
	}
	if _, ok := a.fileCards["f2"]; ok {
		t.Fatal("карточка удалённого файла f2 осталась")
	}
	if _, ok := a.fileCards["f1"]; !ok {
		t.Fatal("карточка f1 удалена")
	}
	if _, ok := a.wpSessions["f2"]; ok {
		t.Fatal("wp-сессия удалённого файла f2 осталась")
	}
	if _, ok := a.wpSessions["f1"]; !ok {
		t.Fatal("wp-сессия f1 удалена")
	}
}

func TestP2PMessagesETagAndMutations(t *testing.T) {
	const token = "tok"
	var mu sync.Mutex
	etag := "v1"
	var patchBody ChatMessage
	var deletePath, deleteQuery, filePath, fileQuery string
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Auth-Token") != token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.URL.Path == "/api/messages" && r.Method == http.MethodGet:
			mu.Lock()
			cur := etag
			mu.Unlock()
			if r.Header.Get("If-None-Match") == cur {
				w.Header().Set("ETag", cur)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", cur)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[{"ID":"m1","ChannelID":3,"Sender":"Alice","Kind":"text","Text":"hi","Time":"2026-01-01T00:00:00Z"}]`))
		case r.URL.Path == "/api/messages" && r.Method == http.MethodPatch:
			_ = json.NewDecoder(r.Body).Decode(&patchBody)
			if patchBody.ID == "missing" {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			if patchBody.ID == "locked" {
				http.Error(w, "channel password required", http.StatusForbidden)
				return
			}
			if patchBody.ID == "other" {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/api/messages" && r.Method == http.MethodDelete:
			deletePath = r.URL.Path
			deleteQuery = r.URL.RawQuery
			w.WriteHeader(http.StatusOK)
		case strings.HasPrefix(r.URL.Path, "/api/files/"):
			filePath = r.URL.EscapedPath()
			fileQuery = r.URL.RawQuery
			w.WriteHeader(http.StatusOK)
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

	const ch = uint32(3)
	msgs, err := p.FetchMessages(ch)
	if err != nil || len(msgs) != 1 || msgs[0].ID != "m1" {
		t.Fatalf("FetchMessages: msgs=%+v err=%v", msgs, err)
	}
	if p.messagesETag(ch) != "v1" {
		t.Fatalf("ETag не сохранён после GET: %q", p.messagesETag(ch))
	}
	msgs, changed, err := p.FetchMessagesIfChanged(ch)
	if err != nil || changed || msgs != nil {
		t.Fatalf("304: msgs=%+v changed=%v err=%v", msgs, changed, err)
	}
	mu.Lock()
	etag = "v2"
	mu.Unlock()
	msgs, changed, err = p.FetchMessagesIfChanged(ch)
	if err != nil || !changed || len(msgs) != 1 {
		t.Fatalf("200 после изменения: msgs=%+v changed=%v err=%v", msgs, changed, err)
	}
	if p.messagesETag(ch) != "v2" {
		t.Fatalf("ETag не обновлён: %q", p.messagesETag(ch))
	}
	p.ResetMessagesETag(ch)
	if p.messagesETag(ch) != "" {
		t.Fatal("ResetMessagesETag не очистил ETag")
	}
	if _, changed, err = p.FetchMessagesIfChanged(ch); err != nil || !changed {
		t.Fatalf("после сброса ETag ожидался полный ответ: changed=%v err=%v", changed, err)
	}

	ctx := context.Background()
	if err := p.EditMessage(ctx, ch, "m1", "новый"); err != nil {
		t.Fatalf("EditMessage: %v", err)
	}
	if patchBody.ID != "m1" || patchBody.Text != "новый" || patchBody.ChannelID != ch || patchBody.Kind != "text" {
		t.Fatalf("тело PATCH: %+v", patchBody)
	}
	if err := p.EditMessage(ctx, ch, "missing", "x"); err == nil || !isHTTPStatus(err, http.StatusNotFound) {
		t.Fatalf("404 EditMessage: %v", err)
	}
	if err := p.EditMessage(ctx, ch, "locked", "x"); !errors.Is(err, ErrChannelPasswordRequired) {
		t.Fatalf("403 пароля канала: %v", err)
	}
	if err := p.EditMessage(ctx, ch, "other", "x"); err == nil || !isHTTPStatus(err, http.StatusForbidden) {
		t.Fatalf("403 чужого сообщения: %v", err)
	}
	if err := p.DeleteMessage(ctx, ch, "m1"); err != nil {
		t.Fatalf("DeleteMessage: %v", err)
	}
	if deletePath != "/api/messages" || deleteQuery != "channel=3&id=m1" {
		t.Fatalf("DELETE сообщения: path=%q query=%q", deletePath, deleteQuery)
	}
	if err := p.DeleteFile(ctx, ch, "f 1"); err != nil {
		t.Fatalf("DeleteFile: %v", err)
	}
	if filePath != "/api/files/f%201" || fileQuery != "channel=3" {
		t.Fatalf("DELETE файла: path=%q query=%q", filePath, fileQuery)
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
