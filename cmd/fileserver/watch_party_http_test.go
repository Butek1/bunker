package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const testWatchPartyToken = "test-wp-token"

type watchPartyTestAPI struct {
	t      *testing.T
	base   string
	client *http.Client
	token  string
	srv    *fileServer
}

func newWatchPartyTestAPI(t *testing.T) *watchPartyTestAPI {
	t.Helper()
	uploads := filepath.Join(t.TempDir(), "uploads")
	if err := os.MkdirAll(uploads, 0o755); err != nil {
		t.Fatalf("не удалось создать uploads: %v", err)
	}
	srv := &fileServer{
		token:        testWatchPartyToken,
		uploadsDir:   uploads,
		ttl:          time.Hour,
		files:        make(map[string]*FileMeta),
		seeds:        make(map[string]map[string]time.Time),
		watchParties: make(map[string]*wpState),
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return &watchPartyTestAPI{
		t:      t,
		base:   ts.URL,
		client: ts.Client(),
		token:  testWatchPartyToken,
		srv:    srv,
	}
}

func (api *watchPartyTestAPI) request(method, path string, body any) (int, []byte) {
	api.t.Helper()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			api.t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, api.base+path, reader)
	if err != nil {
		api.t.Fatalf("new request %s %s: %v", method, path, err)
	}
	req.Header.Set("X-Auth-Token", api.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := api.client.Do(req)
	if err != nil {
		api.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		api.t.Fatalf("read body %s %s: %v", method, path, err)
	}
	return resp.StatusCode, data
}

func (api *watchPartyTestAPI) upload(path string, data []byte) FileMeta {
	api.t.Helper()
	req, err := http.NewRequest(http.MethodPost, api.base+path, bytes.NewReader(data))
	if err != nil {
		api.t.Fatalf("new upload request: %v", err)
	}
	req.Header.Set("X-Auth-Token", api.token)
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := api.client.Do(req)
	if err != nil {
		api.t.Fatalf("upload: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		api.t.Fatalf("read upload response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		api.t.Fatalf("upload status %d: %s", resp.StatusCode, body)
	}
	var meta FileMeta
	if err := json.Unmarshal(body, &meta); err != nil {
		api.t.Fatalf("decode FileMeta: %v (%s)", err, body)
	}
	return meta
}

func (api *watchPartyTestAPI) snapshot(method, path string, body any) wpSnapshot {
	api.t.Helper()
	status, data := api.request(method, path, body)
	if status != http.StatusOK {
		api.t.Fatalf("%s %s: status %d body=%s", method, path, status, data)
	}
	var snap wpSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		api.t.Fatalf("decode wpSnapshot: %v (%s)", err, data)
	}
	return snap
}

func approxEqual(got, want, tol float64) bool {
	return math.Abs(got-want) <= tol
}

func requireApprox(t *testing.T, name string, got, want, tol float64) {
	t.Helper()
	if !approxEqual(got, want, tol) {
		t.Fatalf("%s: получено %.4f, ожидалось %.4f (допуск %.4f)", name, got, want, tol)
	}
}

func TestWatchPartyHTTPLifecycle(t *testing.T) {
	api := newWatchPartyTestAPI(t)

	// Без токена API недоступно.
	unauthResp, err := api.client.Get(api.base + "/api/files?channel=7")
	if err != nil {
		t.Fatalf("unauthorized request: %v", err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("без токена ожидался 401, получен %d", unauthResp.StatusCode)
	}

	// 1. Загрузка видео и проверка ленты комнаты.
	uploadPath := "/api/upload?name=" + url.QueryEscape("movie.mp4") +
		"&channel=7&sender=" + url.QueryEscape("user1")
	meta := api.upload(uploadPath, []byte("fake-mp4-payload-for-watch-party-test"))
	if meta.ID == "" || meta.Name != "movie.mp4" || meta.ChannelID != 7 || meta.Sender != "user1" {
		t.Fatalf("некорректные метаданные загрузки: %+v", meta)
	}

	status, data := api.request(http.MethodGet, "/api/files?channel=7", nil)
	if status != http.StatusOK {
		t.Fatalf("GET /api/files status %d: %s", status, data)
	}
	var files []fileListEntry
	if err := json.Unmarshal(data, &files); err != nil {
		t.Fatalf("decode /api/files: %v (%s)", err, data)
	}
	if len(files) != 1 {
		t.Fatalf("в ленте комнаты ожидался 1 файл, получено %d: %s", len(files), data)
	}
	if files[0].ID != meta.ID || files[0].Name != "movie.mp4" || files[0].Sender != "user1" || files[0].ChannelID != 7 {
		t.Fatalf("некорректная запись ленты: %+v", files[0])
	}
	status, data = api.request(http.MethodGet, "/api/files?channel=8", nil)
	if status != http.StatusOK {
		t.Fatalf("GET /api/files?channel=8 status %d: %s", status, data)
	}
	var otherFiles []fileListEntry
	if err := json.Unmarshal(data, &otherFiles); err != nil {
		t.Fatalf("decode /api/files?channel=8: %v (%s)", err, data)
	}
	if len(otherFiles) != 0 {
		t.Fatalf("в чужой комнате не должно быть файлов: %+v", otherFiles)
	}

	id := meta.ID
	wpPath := "/api/wp/" + id

	// 2. user1 создаёт совместный просмотр.
	createSnap := api.snapshot(http.MethodPost, wpPath, wpRequest{
		Nick:     "user1",
		Action:   "create",
		Progress: 100,
		Position: 0,
	})
	if !createSnap.Active || createSnap.Host != "user1" || createSnap.Playing {
		t.Fatalf("некорректный снимок после create: %+v", createSnap)
	}
	requireApprox(t, "create position", createSnap.Position, 0, 1e-6)
	if createSnap.Seq <= 0 {
		t.Fatalf("после create ожидался положительный seq: %+v", createSnap)
	}
	if m := createSnap.Members["user1"]; m == nil || m.Progress != 100 || !m.Ready {
		t.Fatalf("user1 должен быть готов после create: %+v", createSnap.Members)
	}
	lastSeq := createSnap.Seq

	// 3. butek присоединяется и обновляет прогресс загрузки до 100%.
	joinSnap := api.snapshot(http.MethodPost, wpPath, wpRequest{
		Nick:     "butek",
		Action:   "join",
		Progress: 50,
	})
	if joinSnap.Seq <= lastSeq {
		t.Fatalf("seq не увеличился после join: было %d, стало %d", lastSeq, joinSnap.Seq)
	}
	if joinSnap.Host != "user1" || !joinSnap.Active {
		t.Fatalf("некорректный снимок после join: %+v", joinSnap)
	}
	if len(joinSnap.Members) != 2 {
		t.Fatalf("ожидалось 2 участника, получено %+v", joinSnap.Members)
	}
	if m := joinSnap.Members["butek"]; m == nil || m.Progress != 50 || m.Ready {
		t.Fatalf("некорректное состояние butek после join: %+v", joinSnap.Members["butek"])
	}
	lastSeq = joinSnap.Seq

	progressSnap := api.snapshot(http.MethodPost, wpPath, wpRequest{
		Nick:     "butek",
		Action:   "progress",
		Progress: 100,
	})
	if progressSnap.Seq <= lastSeq {
		t.Fatalf("seq не увеличился после progress: было %d, стало %d", lastSeq, progressSnap.Seq)
	}
	if m := progressSnap.Members["butek"]; m == nil || m.Progress != 100 || !m.Ready {
		t.Fatalf("butek должен получить 100%% после progress: %+v", progressSnap.Members["butek"])
	}
	lastSeq = progressSnap.Seq

	// 4. user1 запускает воспроизведение; сервер увеличивает Position во времени.
	const playStart = 12.5
	playSnap := api.snapshot(http.MethodPost, wpPath, wpRequest{
		Nick:     "user1",
		Action:   "play",
		Progress: 100,
		Position: playStart,
	})
	if playSnap.Seq <= lastSeq {
		t.Fatalf("seq не увеличился после play: было %d, стало %d", lastSeq, playSnap.Seq)
	}
	if !playSnap.Playing {
		t.Fatalf("после play ожидалось playing=true: %+v", playSnap)
	}
	requireApprox(t, "play position", playSnap.Position, playStart, 0.25)
	lastSeq = playSnap.Seq

	startedAt := time.Now()
	time.Sleep(1200 * time.Millisecond)
	elapsed := time.Since(startedAt).Seconds()
	getPlaying := api.snapshot(http.MethodGet, wpPath, nil)
	if getPlaying.Seq != lastSeq {
		t.Fatalf("GET не должен менять seq: ожидалось %d, получено %d", lastSeq, getPlaying.Seq)
	}
	if !getPlaying.Playing {
		t.Fatalf("во время воспроизведения ожидалось playing=true: %+v", getPlaying)
	}
	if getPlaying.Position < playStart+1.0 {
		t.Fatalf("Position не увеличилась за %.2f с: старт %.2f, сейчас %.2f", elapsed, playStart, getPlaying.Position)
	}
	if getPlaying.Position > playStart+elapsed+1.0 {
		t.Fatalf("Position увеличилась слишком сильно за %.2f с: старт %.2f, сейчас %.2f", elapsed, playStart, getPlaying.Position)
	}
	expectedPlayingPos := playStart + elapsed
	requireApprox(t, "extrapolated position", getPlaying.Position, expectedPlayingPos, 0.75)

	// 5. Пауза, перемотка на 42.5 с и проверка синхронизации состояния.
	pausePos := getPlaying.Position
	pauseSnap := api.snapshot(http.MethodPost, wpPath, wpRequest{
		Nick:     "user1",
		Action:   "pause",
		Progress: 100,
		Position: pausePos,
	})
	if pauseSnap.Seq <= lastSeq {
		t.Fatalf("seq не увеличился после pause: было %d, стало %d", lastSeq, pauseSnap.Seq)
	}
	if pauseSnap.Playing {
		t.Fatalf("после pause ожидалось playing=false: %+v", pauseSnap)
	}
	requireApprox(t, "pause position", pauseSnap.Position, pausePos, 0.25)
	lastSeq = pauseSnap.Seq

	time.Sleep(150 * time.Millisecond)
	pausedGet := api.snapshot(http.MethodGet, wpPath, nil)
	if pausedGet.Seq != lastSeq || pausedGet.Playing {
		t.Fatalf("после паузы состояние должно оставаться неизменным: %+v", pausedGet)
	}
	requireApprox(t, "paused position stable", pausedGet.Position, pausePos, 0.25)

	const seekPos = 42.5
	seekSnap := api.snapshot(http.MethodPost, wpPath, wpRequest{
		Nick:     "butek",
		Action:   "seek",
		Progress: 100,
		Position: seekPos,
	})
	if seekSnap.Seq <= lastSeq {
		t.Fatalf("seq не увеличился после seek: было %d, стало %d", lastSeq, seekSnap.Seq)
	}
	if seekSnap.Playing {
		t.Fatalf("после seek на паузе ожидалось playing=false: %+v", seekSnap)
	}
	requireApprox(t, "seek position", seekSnap.Position, seekPos, 1e-6)
	if seekSnap.Host != "user1" {
		t.Fatalf("хост должен остаться user1: %+v", seekSnap)
	}
	lastSeq = seekSnap.Seq

	syncSnap := api.snapshot(http.MethodGet, wpPath, nil)
	if syncSnap.Seq != lastSeq || syncSnap.Playing {
		t.Fatalf("состояние не синхронизировано после seek: %+v", syncSnap)
	}
	requireApprox(t, "synced seek position", syncSnap.Position, seekPos, 1e-6)
	if len(syncSnap.Members) != 2 {
		t.Fatalf("ожидались оба участника после seek: %+v", syncSnap.Members)
	}

	// 6. user1 выходит — сеанс остаётся активным, хост переходит к butek.
	leaveSnap := api.snapshot(http.MethodPost, wpPath, wpRequest{
		Nick:   "user1",
		Action: "leave",
	})
	if leaveSnap.Seq <= lastSeq {
		t.Fatalf("seq не увеличился после leave: было %d, стало %d", lastSeq, leaveSnap.Seq)
	}
	if !leaveSnap.Active {
		t.Fatalf("сеанс должен оставаться активным для butek: %+v", leaveSnap)
	}
	if leaveSnap.Host != "butek" {
		t.Fatalf("хост должен перейти к butek: %+v", leaveSnap)
	}
	if len(leaveSnap.Members) != 1 || leaveSnap.Members["butek"] == nil {
		t.Fatalf("после выхода user1 должен остаться только butek: %+v", leaveSnap.Members)
	}
	if leaveSnap.Members["user1"] != nil {
		t.Fatalf("user1 не должен присутствовать после leave: %+v", leaveSnap.Members)
	}
	if leaveSnap.Playing {
		t.Fatalf("сеанс должен оставаться на паузе: %+v", leaveSnap)
	}
	requireApprox(t, "leave position", leaveSnap.Position, seekPos, 1e-6)
	lastSeq = leaveSnap.Seq

	// Повторный вход user1 получает актуальную позицию и состояние.
	rejoinSnap := api.snapshot(http.MethodPost, wpPath, wpRequest{
		Nick:     "user1",
		Action:   "join",
		Progress: 100,
	})
	if rejoinSnap.Seq <= lastSeq {
		t.Fatalf("seq не увеличился после повторного join: было %d, стало %d", lastSeq, rejoinSnap.Seq)
	}
	if !rejoinSnap.Active || rejoinSnap.Host != "butek" || rejoinSnap.Playing {
		t.Fatalf("некорректное состояние после повторного входа user1: %+v", rejoinSnap)
	}
	requireApprox(t, "rejoin position", rejoinSnap.Position, seekPos, 1e-6)
	if len(rejoinSnap.Members) != 2 || rejoinSnap.Members["user1"] == nil {
		t.Fatalf("после повторного входа ожидались оба участника: %+v", rejoinSnap.Members)
	}

	finalSnap := api.snapshot(http.MethodGet, wpPath, nil)
	if finalSnap.Seq != rejoinSnap.Seq || finalSnap.Host != "butek" || finalSnap.Playing {
		t.Fatalf("GET после повторного входа вернул другое состояние: %+v", finalSnap)
	}
	requireApprox(t, "final position", finalSnap.Position, seekPos, 1e-6)
	if len(finalSnap.Members) != 2 {
		t.Fatalf("в финальном снимке ожидались оба участника: %+v", finalSnap.Members)
	}
	for _, nick := range []string{"user1", "butek"} {
		if m := finalSnap.Members[nick]; m == nil || m.Progress != 100 || !m.Ready {
			t.Fatalf("участник %s должен быть готов: %s", nick, fmt.Sprint(finalSnap.Members))
		}
	}
}

func TestWatchPartySingleParticipationOnServer(t *testing.T) {
	api := newWatchPartyTestAPI(t)
	ids := make([]string, 3)
	for i := range ids {
		path := fmt.Sprintf("/api/upload?name=movie%d.mp4&channel=7&sender=user1", i)
		meta := api.upload(path, []byte(fmt.Sprintf("video-payload-%d", i)))
		if meta.ID == "" {
			t.Fatalf("не удалось загрузить видео %d", i)
		}
		ids[i] = meta.ID
	}
	wpA := "/api/wp/" + ids[0]
	wpB := "/api/wp/" + ids[1]
	wpC := "/api/wp/" + ids[2]

	// user1 создаёт просмотр A, butek присоединяется.
	api.snapshot(http.MethodPost, wpA, wpRequest{Nick: "user1", Action: "create", Progress: 100})
	api.snapshot(http.MethodPost, wpA, wpRequest{Nick: "butek", Action: "join", Progress: 100})

	// Создание второго просмотра B исключает user1 из A; хостом A становится butek.
	snapB := api.snapshot(http.MethodPost, wpB, wpRequest{Nick: "user1", Action: "create", Progress: 100})
	if !snapB.Active || snapB.Host != "user1" || len(snapB.Members) != 1 {
		t.Fatalf("некорректный снимок B после create: %+v", snapB)
	}
	snapA := api.snapshot(http.MethodGet, wpA, nil)
	if !snapA.Active {
		t.Fatalf("просмотр A должен оставаться активным для butek: %+v", snapA)
	}
	if snapA.Host != "butek" {
		t.Fatalf("хост A должен перейти к butek: %+v", snapA)
	}
	if len(snapA.Members) != 1 || snapA.Members["butek"] == nil || snapA.Members["user1"] != nil {
		t.Fatalf("user1 должен быть исключён из A: %+v", snapA.Members)
	}

	// user3 создаёт C, user1 входит в C — исключается из B, пустой B удаляется.
	api.snapshot(http.MethodPost, wpC, wpRequest{Nick: "user3", Action: "create", Progress: 100})
	snapC := api.snapshot(http.MethodPost, wpC, wpRequest{Nick: "user1", Action: "join", Progress: 100})
	if !snapC.Active || snapC.Host != "user3" {
		t.Fatalf("некорректный снимок C после join: %+v", snapC)
	}
	if snapC.Members["user1"] == nil || snapC.Members["user3"] == nil || len(snapC.Members) != 2 {
		t.Fatalf("в C должны быть user3 и user1: %+v", snapC.Members)
	}
	snapBAfter := api.snapshot(http.MethodGet, wpB, nil)
	if snapBAfter.Active || len(snapBAfter.Members) != 0 {
		t.Fatalf("просмотр B должен быть удалён после выхода последнего участника: %+v", snapBAfter)
	}

	// Вход butek в C исключает его из A; A становится пустым и деактивируется.
	api.snapshot(http.MethodPost, wpC, wpRequest{Nick: "butek", Action: "join", Progress: 100})
	snapAAfter := api.snapshot(http.MethodGet, wpA, nil)
	if snapAAfter.Active || len(snapAAfter.Members) != 0 {
		t.Fatalf("просмотр A должен быть удалён после исключения butek: %+v", snapAAfter)
	}
	snapCFinal := api.snapshot(http.MethodGet, wpC, nil)
	if !snapCFinal.Active || snapCFinal.Host != "user3" || len(snapCFinal.Members) != 3 {
		t.Fatalf("некорректный финальный снимок C: %+v", snapCFinal)
	}
	if snapCFinal.Members["user1"] == nil || snapCFinal.Members["butek"] == nil || snapCFinal.Members["user3"] == nil {
		t.Fatalf("в C должны быть все три участника: %+v", snapCFinal.Members)
	}
}

func TestWatchPartySourcesStateAndControl(t *testing.T) {
	api := newWatchPartyTestAPI(t)
	meta := api.upload("/api/upload?name=movie.mp4&channel=7&sender=user1", []byte("video"))
	wpPath := "/api/wp/" + meta.ID

	api.snapshot(http.MethodPost, wpPath, wpRequest{Nick: "user1", Action: "create", Progress: 100})
	api.snapshot(http.MethodPost, wpPath, wpRequest{Nick: "butek", Action: "join", Progress: 50})

	// state/buffer/source участника сохраняются в снимке.
	snap := api.snapshot(http.MethodPost, wpPath, wpRequest{
		Nick: "butek", Action: "state", Progress: 40,
		Source: "local", State: "buffering", Buffer: 35,
	})
	m := snap.Members["butek"]
	if m == nil || m.Source != "local" || m.State != "buffering" || m.Buffer != 35 || m.Progress != 40 || !m.Ready {
		t.Fatalf("некорректное состояние участника после state: %+v", m)
	}

	// Любой участник может добавить источник; ID всегда генерирует сервер,
	// а тип нормализуется по URL.
	snap = api.snapshot(http.MethodPost, wpPath, wpRequest{
		Nick: "butek", Action: "source_add",
		SourceInfo: &wpSource{ID: "local", Kind: "bad", URL: "https://example.com/movie.mp4", Name: "Movie"},
	})
	if len(snap.Sources) != 1 {
		t.Fatalf("ожидался 1 источник: %+v", snap.Sources)
	}
	if src := snap.Sources[0]; src.ID != "src1" || src.Kind != "direct" || src.AddedBy != "butek" || src.Name != "Movie" {
		t.Fatalf("некорректный источник после source_add: %+v", src)
	}

	snap = api.snapshot(http.MethodPost, wpPath, wpRequest{
		Nick: "user1", Action: "source_add",
		SourceInfo: &wpSource{ID: "src1", Kind: "magnet", URL: "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=Clip"},
	})
	if len(snap.Sources) != 2 || snap.Sources[1].ID != "src2" || snap.Sources[1].Kind != "magnet" {
		t.Fatalf("некорректный magnet-источник: %+v", snap.Sources)
	}
	snap = api.snapshot(http.MethodPost, wpPath, wpRequest{
		Nick: "butek", Action: "source_add",
		SourceInfo: &wpSource{URL: "https://cdn.example.com/video.torrent?token=1", Kind: "whatever"},
	})
	if len(snap.Sources) != 3 || snap.Sources[2].ID != "src3" || snap.Sources[2].Kind != "torrent" {
		t.Fatalf("некорректный .torrent-источник: %+v", snap.Sources)
	}

	// Дубликат URL не добавляется повторно.
	snap = api.snapshot(http.MethodPost, wpPath, wpRequest{
		Nick: "user1", Action: "source_add",
		SourceInfo: &wpSource{URL: "https://example.com/movie.mp4"},
	})
	if len(snap.Sources) != 3 {
		t.Fatalf("дубликат URL не должен добавляться: %+v", snap.Sources)
	}

	// Некорректная ссылка и действие не-участника отклоняются.
	if status, _ := api.request(http.MethodPost, wpPath, wpRequest{
		Nick: "user1", Action: "source_add",
		SourceInfo: &wpSource{URL: "ftp://example.com/movie.mp4"},
	}); status != http.StatusBadRequest {
		t.Fatalf("некорректный URL источника: ожидался 400, получен %d", status)
	}
	if status, _ := api.request(http.MethodPost, wpPath, wpRequest{
		Nick: "stranger", Action: "source_add",
		SourceInfo: &wpSource{URL: "https://example.com/other.mp4"},
	}); status != http.StatusForbidden {
		t.Fatalf("источник от не-участника: ожидался 403, получен %d", status)
	}
	if status, _ := api.request(http.MethodPost, wpPath, wpRequest{
		Nick: "stranger", Action: "control", FreeControl: boolPtr(true),
	}); status != http.StatusForbidden {
		t.Fatalf("control от не-участника: ожидался 403, получен %d", status)
	}

	// Без свободного управления не-хост не может play/speed/control, но seek разрешён.
	if status, _ := api.request(http.MethodPost, wpPath, wpRequest{Nick: "butek", Action: "play", Position: 1}); status != http.StatusForbidden {
		t.Fatalf("play не-хоста: ожидался 403, получен %d", status)
	}
	if status, _ := api.request(http.MethodPost, wpPath, wpRequest{Nick: "butek", Action: "speed", Speed: 2}); status != http.StatusForbidden {
		t.Fatalf("speed не-хоста: ожидался 403, получен %d", status)
	}
	if status, _ := api.request(http.MethodPost, wpPath, wpRequest{Nick: "butek", Action: "control", FreeControl: boolPtr(true)}); status != http.StatusForbidden {
		t.Fatalf("control не-хоста: ожидался 403, получен %d", status)
	}
	snap = api.snapshot(http.MethodPost, wpPath, wpRequest{Nick: "butek", Action: "seek", Position: 7})
	requireApprox(t, "seek position", snap.Position, 7, 1e-6)

	// Не-хост не может удалить чужой источник.
	if status, _ := api.request(http.MethodPost, wpPath, wpRequest{Nick: "butek", Action: "source_remove", SourceID: "src2"}); status != http.StatusForbidden {
		t.Fatalf("удаление чужого источника: ожидался 403, получен %d", status)
	}

	// Участник выбрал src1; хост удаляет его — ссылка у участника очищается.
	snap = api.snapshot(http.MethodPost, wpPath, wpRequest{
		Nick: "butek", Action: "state", Progress: 100, Source: "src1", State: "ready", Buffer: 80,
	})
	if m := snap.Members["butek"]; m == nil || m.Source != "src1" || m.Buffer != 80 {
		t.Fatalf("участник не выбрал src1: %+v", m)
	}
	snap = api.snapshot(http.MethodPost, wpPath, wpRequest{Nick: "user1", Action: "source_remove", SourceID: "src1"})
	if len(snap.Sources) != 2 || snap.Sources[0].ID != "src2" {
		t.Fatalf("после удаления src1 остались не те источники: %+v", snap.Sources)
	}
	if m := snap.Members["butek"]; m == nil || m.Source != "" || m.State != "idle" || m.Buffer != 0 {
		t.Fatalf("после удаления выбранного источника участник должен вернуться в idle: %+v", m)
	}

	// Хост включает свободное управление: play и удаление источников доступны всем.
	snap = api.snapshot(http.MethodPost, wpPath, wpRequest{
		Nick: "user1", Action: "control", FreeControl: boolPtr(true),
	})
	if !snap.FreeControl {
		t.Fatalf("FreeControl должен включиться: %+v", snap)
	}
	snap = api.snapshot(http.MethodPost, wpPath, wpRequest{Nick: "butek", Action: "play", Position: 3, Progress: 100})
	if !snap.Playing {
		t.Fatalf("при свободном управлении play не-хоста должен работать: %+v", snap)
	}
	snap = api.snapshot(http.MethodPost, wpPath, wpRequest{Nick: "butek", Action: "source_remove", SourceID: "src2"})
	if len(snap.Sources) != 1 || snap.Sources[0].ID != "src3" {
		t.Fatalf("при свободном управлении не-хост должен удалять источники: %+v", snap.Sources)
	}
	// Смена управления остаётся только за хостом.
	if status, _ := api.request(http.MethodPost, wpPath, wpRequest{
		Nick: "butek", Action: "control", FreeControl: boolPtr(false),
	}); status != http.StatusForbidden {
		t.Fatalf("control при свободном управлении всё равно только для хоста: ожидался 403, получен %d", status)
	}
	api.snapshot(http.MethodPost, wpPath, wpRequest{Nick: "user1", Action: "control", FreeControl: boolPtr(false)})
	if status, _ := api.request(http.MethodPost, wpPath, wpRequest{Nick: "butek", Action: "pause", Position: 3}); status != http.StatusForbidden {
		t.Fatalf("pause не-хоста после отключения свободного управления: ожидался 403, получен %d", status)
	}

	// create сбрасывает источники, свободное управление и нумерацию ID.
	snap = api.snapshot(http.MethodPost, wpPath, wpRequest{Nick: "user1", Action: "create", Progress: 100})
	if len(snap.Sources) != 0 || snap.FreeControl {
		t.Fatalf("create должен сбросить источники и управление: %+v", snap)
	}
	snap = api.snapshot(http.MethodPost, wpPath, wpRequest{
		Nick: "user1", Action: "source_add",
		SourceInfo: &wpSource{URL: "https://example.com/one.mp4"},
	})
	if len(snap.Sources) != 1 || snap.Sources[0].ID != "src1" {
		t.Fatalf("после create нумерация источников должна начаться с src1: %+v", snap.Sources)
	}

	// Лимит источников: не более 32.
	for i := 1; i < 32; i++ {
		snap = api.snapshot(http.MethodPost, wpPath, wpRequest{
			Nick: "user1", Action: "source_add",
			SourceInfo: &wpSource{URL: fmt.Sprintf("https://example.com/%d.mp4", i)},
		})
	}
	if len(snap.Sources) != 32 {
		t.Fatalf("ожидалось 32 источника, получено %d", len(snap.Sources))
	}
	if status, _ := api.request(http.MethodPost, wpPath, wpRequest{
		Nick: "user1", Action: "source_add",
		SourceInfo: &wpSource{URL: "https://example.com/too-many.mp4"},
	}); status != http.StatusConflict {
		t.Fatalf("33-й источник: ожидался 409, получен %d", status)
	}
}

func TestWatchPartyServerMembershipGuards(t *testing.T) {
	api := newWatchPartyTestAPI(t)
	meta := api.upload("/api/upload?name=guard.mp4&channel=7&sender=user1", []byte("video"))
	wpPath := "/api/wp/" + meta.ID

	// Запоздалые state/progress не создают пустую комнату.
	if status, _ := api.request(http.MethodPost, wpPath, wpRequest{Nick: "ghost", Action: "state", Progress: 10}); status != http.StatusOK {
		t.Fatalf("state в неактивную комнату: ожидался 200, получен %d", status)
	}
	if status, _ := api.request(http.MethodPost, wpPath, wpRequest{Nick: "ghost", Action: "progress", Progress: 10}); status != http.StatusOK {
		t.Fatalf("progress в неактивную комнату: ожидался 200, получен %d", status)
	}
	if _, exists := api.srv.watchParties[meta.ID]; exists {
		t.Fatal("state/progress не должны создавать запись комнаты")
	}

	api.snapshot(http.MethodPost, wpPath, wpRequest{Nick: "user1", Action: "create", Progress: 100})
	// Действия не-участника отклоняются и не добавляют его в комнату.
	actions := []wpRequest{
		{Nick: "stranger", Action: "state", Source: "local", State: "ready", Progress: 100},
		{Nick: "stranger", Action: "progress", Progress: 50},
		{Nick: "stranger", Action: "play", Position: 1, Progress: 100},
		{Nick: "stranger", Action: "pause", Position: 1, Progress: 100},
		{Nick: "stranger", Action: "seek", Position: 1, Progress: 100},
		{Nick: "stranger", Action: "speed", Position: 1, Speed: 2, Progress: 100},
	}
	for _, req := range actions {
		if status, _ := api.request(http.MethodPost, wpPath, req); status != http.StatusForbidden {
			t.Fatalf("действие %q не-участника: ожидался 403, получен %d", req.Action, status)
		}
	}
	snap := api.snapshot(http.MethodGet, wpPath, nil)
	if snap.Members["stranger"] != nil || len(snap.Members) != 1 || snap.Playing {
		t.Fatalf("не-участник не должен влиять на комнату: %+v", snap)
	}

	// После выхода из комнаты действия бывшего участника тоже отклоняются.
	api.snapshot(http.MethodPost, wpPath, wpRequest{Nick: "butek", Action: "join", Progress: 100})
	api.snapshot(http.MethodPost, wpPath, wpRequest{Nick: "butek", Action: "leave"})
	if status, _ := api.request(http.MethodPost, wpPath, wpRequest{Nick: "butek", Action: "seek", Position: 5, Progress: 100}); status != http.StatusForbidden {
		t.Fatalf("seek после leave: ожидался 403, получен %d", status)
	}
}

func boolPtr(v bool) *bool { return &v }

func TestStorageLimitAndClear(t *testing.T) {
	api := newWatchPartyTestAPI(t)
	srv := api.srv
	payload := bytes.Repeat([]byte("s"), 400*1024)

	oldMeta := api.upload("/api/upload?name=old.mp4&channel=7&sender=user1", payload)
	midMeta := api.upload("/api/upload?name=mid.mp4&channel=7&sender=user1", payload)

	now := time.Now().UTC()
	srv.mu.Lock()
	srv.files[oldMeta.ID].CreatedAt = now.Add(-2 * time.Hour)
	srv.files[midMeta.ID].CreatedAt = now.Add(-time.Hour)
	srv.maxStorageMB = 1
	srv.mu.Unlock()

	oldThumb := filepath.Join(srv.uploadsDir, oldMeta.ID+"_thumb.jpg")
	if err := os.WriteFile(oldThumb, []byte("thumb"), 0o644); err != nil {
		t.Fatalf("не удалось создать превью: %v", err)
	}

	// Третья загрузка превышает лимит 1 МБ и запускает enforceStorageLimit().
	newMeta := api.upload("/api/upload?name=new.mp4&channel=7&sender=user1", payload)

	srv.mu.Lock()
	_, oldExists := srv.files[oldMeta.ID]
	_, midExists := srv.files[midMeta.ID]
	_, newExists := srv.files[newMeta.ID]
	srv.mu.Unlock()
	if oldExists {
		t.Fatal("самый старый файл должен быть удалён при превышении лимита")
	}
	if !midExists || !newExists {
		t.Fatalf("свежие файлы должны остаться: mid=%v new=%v", midExists, newExists)
	}

	oldMain := filepath.Join(srv.uploadsDir, oldMeta.DiskName)
	for _, path := range []string{oldMain, filepath.Join(srv.uploadsDir, oldMeta.ID+".json"), oldThumb} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("артефакт старого файла должен быть удалён: %s (err=%v)", path, err)
		}
	}
	for _, meta := range []FileMeta{midMeta, newMeta} {
		if _, err := os.Stat(filepath.Join(srv.uploadsDir, meta.DiskName)); err != nil {
			t.Fatalf("файл %s должен остаться на диске: %v", meta.ID, err)
		}
		if _, err := os.Stat(filepath.Join(srv.uploadsDir, meta.ID+".json")); err != nil {
			t.Fatalf("метаданные %s должны остаться: %v", meta.ID, err)
		}
	}

	srv.mu.Lock()
	srv.seeds[midMeta.ID] = map[string]time.Time{"127.0.0.1:12345": time.Now()}
	srv.mu.Unlock()
	srv.wpMu.Lock()
	srv.watchParties[midMeta.ID] = &wpState{
		Active:  true,
		Members: map[string]*wpMember{"user1": {Nick: "user1"}},
	}
	srv.wpMu.Unlock()

	if removed := srv.clearStorage(); removed != 2 {
		t.Fatalf("clearStorage должен вернуть 2 удалённых файла, получено %d", removed)
	}
	srv.mu.Lock()
	if len(srv.files) != 0 || len(srv.seeds) != 0 {
		srv.mu.Unlock()
		t.Fatalf("карты files/seeds должны быть очищены")
	}
	srv.mu.Unlock()
	srv.wpMu.Lock()
	if len(srv.watchParties) != 0 {
		srv.wpMu.Unlock()
		t.Fatalf("карта watchParties должна быть очищена")
	}
	srv.wpMu.Unlock()
	entries, err := os.ReadDir(srv.uploadsDir)
	if err != nil {
		t.Fatalf("ReadDir uploads: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("uploads должен быть пуст, осталось файлов: %d", len(entries))
	}
}
