package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"golang.org/x/time/rate"
)

// TorrentManager — ленивый общий BitTorrent-движок приложения.
// Клиент создаётся только при появлении активного торрент-источника и
// закрывается, когда не остаётся ни одной сессии. Все данные хранятся на диске.
type TorrentManager struct {
	mu        sync.Mutex
	client    *torrent.Client
	storage   storage.ClientImplCloser
	limiter   *rate.Limiter
	limitKBps int
	dataDir   string
	sessions  map[string]*torrentSession
	closing   bool
	wg        sync.WaitGroup
	releaseWG sync.WaitGroup

	streamMu   sync.Mutex
	streamSrv  *http.Server
	streamLn   net.Listener
	streamPort int
}

// torrentManager возвращает общий ленивый торрент-движок приложения.
// Клиент внутри движка не запускается, пока нет активной торрент-сессии.
func (a *App) torrentManager() *TorrentManager {
	if a == nil || a.closing.Load() {
		return nil
	}
	a.torrentMu.Lock()
	defer a.torrentMu.Unlock()
	if a.torrents == nil {
		m := NewTorrentManager(filepath.Join(downloadsDir(), "torrents"))
		if a.cfg != nil {
			m.SetDownloadLimitKBps(a.cfg.TorrentMaxDownloadKBps)
		}
		a.torrents = m
	}
	return a.torrents
}

func (a *App) setTorrentDownloadLimitKBps(kbps int) {
	if a == nil {
		return
	}
	a.torrentMu.Lock()
	m := a.torrents
	a.torrentMu.Unlock()
	if m != nil {
		m.SetDownloadLimitKBps(kbps)
	}
}

func NewTorrentManager(dataDir string) *TorrentManager {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = filepath.Join(downloadsDir(), "torrents")
	}
	return &TorrentManager{
		dataDir:  dataDir,
		sessions: make(map[string]*torrentSession),
	}
}

func (m *TorrentManager) SetDownloadLimitKBps(kbps int) {
	if m == nil {
		return
	}
	if kbps < 0 {
		kbps = 0
	}
	m.mu.Lock()
	m.limitKBps = kbps
	lim := m.limiter
	m.mu.Unlock()
	if lim != nil {
		lim.SetLimit(torrentRateLimit(kbps))
	}
}

func torrentRateLimit(kbps int) rate.Limit {
	if kbps <= 0 {
		return rate.Inf
	}
	return rate.Limit(float64(kbps) * 1024)
}

func (m *TorrentManager) ensureClientLocked() (*torrent.Client, error) {
	if m.client != nil {
		return m.client, nil
	}
	if m.closing {
		return nil, errors.New("torrent manager closed")
	}
	if err := os.MkdirAll(m.dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("не удалось создать папку торрентов: %w", err)
	}
	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = m.dataDir
	// Данные торрентов хранятся на диске в отдельной папке по infohash:
	// разные торренты не перезаписывают файлы друг друга, а скачанные
	// фрагменты автоматически доступны для раздачи другим участникам.
	st := storage.NewFileByInfoHash(m.dataDir)
	cfg.DefaultStorage = st
	// Ограничиваем количество соединений, список пиров и буфер непроверенных
	// данных, чтобы просмотр не создавал лишнюю нагрузку на сеть и память.
	cfg.EstablishedConnsPerTorrent = 24
	cfg.HalfOpenConnsPerTorrent = 8
	cfg.TotalHalfOpenConns = 20
	cfg.TorrentPeersHighWater = 100
	cfg.TorrentPeersLowWater = 20
	cfg.MaxUnverifiedBytes = 32 << 20
	cfg.ListenPort = 0
	// Не открываем порт на роутере через UPnP без явного согласия пользователя.
	cfg.NoDefaultPortForwarding = true
	limiter := rate.NewLimiter(torrentRateLimit(m.limitKBps), 256*1024)
	cfg.DownloadRateLimiter = limiter
	cl, err := torrent.NewClient(cfg)
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("не удалось запустить торрент-движок: %w", err)
	}
	m.client = cl
	m.storage = st
	m.limiter = limiter
	return cl, nil
}

func (m *TorrentManager) closeClientLocked() {
	cl := m.client
	st := m.storage
	m.client = nil
	m.storage = nil
	m.limiter = nil
	if cl != nil {
		_ = cl.Close()
	}
	if st != nil {
		_ = st.Close()
	}
}

// Close останавливает все торрент-сессии и освобождает сетевые/дисковые ресурсы.
func (m *TorrentManager) Close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		return
	}
	m.closing = true
	sessions := make([]*torrentSession, 0, len(m.sessions))
	for key, s := range m.sessions {
		sessions = append(sessions, s)
		delete(m.sessions, key)
	}
	m.mu.Unlock()

	for _, s := range sessions {
		s.cancel()
	}
	m.closeStreamServer()
	// Помечаем сессии закрытыми до ожидания HTTP-обработчиков, чтобы новый
	// запрос уже не мог начать чтение. Затем ждём завершения сессионных
	// горутин и активных потоков, и только после этого закрываем клиент.
	for _, s := range sessions {
		s.mu.Lock()
		s.released = true
		s.mu.Unlock()
	}
	for _, s := range sessions {
		s.streamWG.Wait()
	}
	// Дожидаемся и сессий, которые уже были удалены из карты параллельным
	// Release/ReleasePrefix: их releaseSession ещё может вызывать Drop().
	m.releaseWG.Wait()
	m.wg.Wait()

	m.mu.Lock()
	cl := m.client
	st := m.storage
	m.client = nil
	m.storage = nil
	m.limiter = nil
	m.mu.Unlock()
	if cl != nil {
		_ = cl.Close()
	}
	if st != nil {
		_ = st.Close()
	}
}

// Open создаёт (или переиспользует) сессию торрент-источника и запускает её
// асинхронное разрешение. Ключ обычно соответствует ID файла/комнаты.
// metainfoBytes позволяет локально добавить .torrent, не раскрывая путь.
func (m *TorrentManager) Open(ctx context.Context, key string, src WatchPartySourceInfo, metainfoBytes []byte) (*torrentSession, error) {
	if m == nil {
		return nil, errors.New("нет торрент-движка")
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, errors.New("пустой ключ торрент-сессии")
	}
	if src.Kind != "magnet" && src.Kind != "torrent" {
		return nil, errors.New("неподдерживаемый тип торрент-источника")
	}
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		return nil, errors.New("торрент-движок закрыт")
	}
	if old := m.sessions[key]; old != nil {
		if old.canReuse(src, metainfoBytes) {
			m.mu.Unlock()
			return old, nil
		}
		delete(m.sessions, key)
		m.releaseWG.Add(1)
		m.mu.Unlock()
		m.releaseSession(old)
		m.releaseWG.Done()
		m.mu.Lock()
		if m.closing {
			m.mu.Unlock()
			return nil, errors.New("торрент-движок закрыт")
		}
	}
	if _, err := m.ensureClientLocked(); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	sctx, cancel := context.WithCancel(ctx)
	s := &torrentSession{
		mgr:          m,
		key:          key,
		source:       src,
		ctx:          sctx,
		cancel:       cancel,
		metainfoData: append([]byte(nil), metainfoBytes...),
		localMetaLen: len(metainfoBytes),
		readyCh:      make(chan struct{}),
		done:         make(chan struct{}),
	}
	m.sessions[key] = s
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		defer close(s.done)
		defer close(s.readyCh)
		s.run()
	}()
	return s, nil
}

// Release закрывает сессию по ключу и останавливает движок, если сессий не осталось.
func (m *TorrentManager) Release(key string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	s := m.sessions[key]
	if s != nil {
		delete(m.sessions, key)
		m.releaseWG.Add(1)
	}
	m.mu.Unlock()
	if s != nil {
		m.releaseSession(s)
		m.releaseWG.Done()
	}
	m.stopIfIdle()
}

// ReleasePrefix закрывает все сессии с указанным префиксом ключа. Используется
// при смене/остановке источника, чтобы не задеть параллельно готовящуюся
// сессию для другого источника.
func (m *TorrentManager) ReleasePrefix(prefix string) {
	if m == nil || prefix == "" {
		return
	}
	m.mu.Lock()
	var sessions []*torrentSession
	for key, s := range m.sessions {
		if strings.HasPrefix(key, prefix) {
			sessions = append(sessions, s)
			delete(m.sessions, key)
		}
	}
	if len(sessions) > 0 {
		m.releaseWG.Add(len(sessions))
	}
	m.mu.Unlock()
	for _, s := range sessions {
		m.releaseSession(s)
		m.releaseWG.Done()
	}
	m.stopIfIdle()
}

// ReleaseSession освобождает конкретную сессию, только если она всё ещё
// зарегистрирована под своим ключом (не заменена более новым источником).
func (m *TorrentManager) ReleaseSession(s *torrentSession) {
	if m == nil || s == nil {
		return
	}
	m.mu.Lock()
	if m.sessions[s.key] != s {
		m.mu.Unlock()
		return
	}
	delete(m.sessions, s.key)
	m.releaseWG.Add(1)
	m.mu.Unlock()
	m.releaseSession(s)
	m.releaseWG.Done()
	m.stopIfIdle()
}

// stopIfIdle закрывает торрент-клиент и локальный HTTP-сервер, когда не
// осталось активных сессий.
func (m *TorrentManager) stopIfIdle() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.sessions) != 0 || m.closing {
		return
	}
	// Закрываем потоковый сервер и торрент-клиент под одним m.mu: иначе
	// параллельный Open мог бы успеть создать новый сервер, который затем
	// закрыл бы этот вызов. Порядок блокировок m.mu -> streamMu совпадает с
	// sessionStreamURL.
	if m.streamSrv != nil || m.streamLn != nil {
		m.closeStreamServer()
	}
	if m.client != nil {
		m.closeClientLocked()
	}
}

func (m *TorrentManager) releaseSession(s *torrentSession) {
	if s == nil {
		return
	}
	s.cancel()
	if s.done != nil {
		<-s.done
	}
	s.mu.Lock()
	s.released = true
	s.f = nil
	s.mu.Unlock()
	// Даём активным HTTP-потокам завершиться (их контекст отменён вместе с
	// s.ctx), и только потом удаляем торрент из клиента.
	s.streamWG.Wait()
	s.mu.Lock()
	t := s.t
	s.t = nil
	s.mu.Unlock()
	if t != nil {
		t.Drop()
	}
}

func (m *TorrentManager) fetchMetaInfo(ctx context.Context, rawURL string) (*metainfo.MetaInfo, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("некорректная ссылка на .torrent")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("сервер .torrent ответил %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	return metainfo.Load(bytes.NewReader(data))
}

func (m *TorrentManager) addSpec(spec *torrent.TorrentSpec) (*torrent.Torrent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closing {
		return nil, errors.New("торрент-движок закрыт")
	}
	cl, err := m.ensureClientLocked()
	if err != nil {
		return nil, err
	}
	t, _, err := cl.AddTorrentSpec(spec)
	return t, err
}

func (s *torrentSession) canReuse(src WatchPartySourceInfo, metainfoBytes []byte) bool {
	if s == nil {
		return false
	}
	if len(metainfoBytes) > 0 || s.localMetaLen > 0 {
		return bytes.Equal(s.metainfoData, metainfoBytes)
	}
	return s.source.URL == src.URL
}

// Err возвращает ошибку сессии (для опроса состояния).
func (s *torrentSession) Err() error {
	if s == nil {
		return errors.New("нет торрент-сессии")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// torrentSession — одна активная торрент-загрузка/раздача.
type torrentSession struct {
	mgr    *TorrentManager
	key    string
	source WatchPartySourceInfo
	ctx    context.Context
	cancel context.CancelFunc

	metainfoData []byte
	localMetaLen int

	mu       sync.Mutex
	t        *torrent.Torrent
	f        *torrent.File
	name     string
	size     int64
	err      error
	ready    bool
	readAt   int64 // последняя позиция чтения для оценки буфера
	released bool
	streamWG sync.WaitGroup

	readyCh chan struct{}
	done    chan struct{}
}

func (s *torrentSession) run() {
	var spec *torrent.TorrentSpec
	var err error
	if len(s.metainfoData) > 0 {
		mi, loadErr := metainfo.Load(bytes.NewReader(s.metainfoData))
		if loadErr != nil {
			s.fail(loadErr)
			return
		}
		spec, err = torrent.TorrentSpecFromMetaInfoErr(mi)
	} else if s.source.Kind == "magnet" || strings.HasPrefix(strings.ToLower(strings.TrimSpace(s.source.URL)), "magnet:?") {
		spec, err = torrent.TorrentSpecFromMagnetUri(strings.TrimSpace(s.source.URL))
	} else {
		if s.ctx.Err() != nil {
			return
		}
		mi, fetchErr := s.mgr.fetchMetaInfo(s.ctx, s.source.URL)
		if fetchErr != nil {
			s.fail(fetchErr)
			return
		}
		spec, err = torrent.TorrentSpecFromMetaInfoErr(mi)
	}
	if err != nil {
		s.fail(err)
		return
	}
	if s.ctx.Err() != nil {
		return
	}
	t, err := s.mgr.addSpec(spec)
	if err != nil {
		s.fail(err)
		return
	}
	// Разрешаем отдавать уже имеющиеся на диске проверенные куски другим
	// участникам сразу, не дожидаясь окончания загрузки.
	t.AllowDataUpload()
	s.mu.Lock()
	s.t = t
	s.mu.Unlock()

	// Ждём метаданные (для magnet они приходят от пиров/DHT).
	if t.Info() == nil {
		select {
		case <-t.GotInfo():
		case <-s.ctx.Done():
			return
		}
	}
	if s.ctx.Err() != nil {
		return
	}
	f := chooseTorrentFile(t.Files(), s.source.Name)
	if f == nil {
		s.fail(errors.New("в торренте нет подходящего видеофайла"))
		return
	}
	name := strings.TrimSpace(f.DisplayPath())
	if name == "" {
		name = filepath.Base(f.Path())
	}
	s.mu.Lock()
	s.f = f
	s.name = name
	s.size = f.Length()
	s.ready = true
	s.mu.Unlock()
}

func (s *torrentSession) fail(err error) {
	s.mu.Lock()
	s.err = err
	s.mu.Unlock()
}

func chooseTorrentFile(files []*torrent.File, wantName string) *torrent.File {
	if len(files) == 0 {
		return nil
	}
	if len(files) == 1 {
		return files[0]
	}
	isVideo := func(name string) bool {
		switch strings.ToLower(filepath.Ext(name)) {
		case ".mp4", ".mkv", ".avi", ".mov", ".webm", ".m4v", ".ts", ".mpg", ".mpeg", ".flv", ".wmv":
			return true
		}
		return false
	}
	var videos []*torrent.File
	for _, f := range files {
		if isVideo(f.Path()) {
			videos = append(videos, f)
		}
	}
	if len(videos) > 0 {
		sort.SliceStable(videos, func(i, j int) bool {
			return videos[i].Length() > videos[j].Length()
		})
		return videos[0]
	}
	sort.SliceStable(files, func(i, j int) bool {
		return files[i].Length() > files[j].Length()
	})
	return files[0]
}

// WaitReady ждёт разрешения метаданных и выбора файла.
func (s *torrentSession) WaitReady(ctx context.Context) error {
	if s == nil {
		return errors.New("нет торрент-сессии")
	}
	select {
	case <-s.readyCh:
	case <-ctx.Done():
		return ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	if !s.ready || s.f == nil {
		if s.ctx.Err() != nil {
			return s.ctx.Err()
		}
		return errors.New("торрент-источник не готов")
	}
	return nil
}

// Status возвращает прогресс/буфер/состояние сессии для отображения участникам.
// buffer считается как непрерывный готовый участок файла от текущей позиции
// чтения плеера, а progress — по всем проверенным кускам торрента.
func (s *torrentSession) Status() (progress, buffer int, state, name string, size int64) {
	if s == nil {
		return 0, 0, "idle", "", 0
	}
	s.mu.Lock()
	err := s.err
	ready := s.ready
	f := s.f
	name = s.name
	size = s.size
	readAt := s.readAt
	s.mu.Unlock()
	if err != nil {
		return 0, 0, "error", name, size
	}
	if !ready || f == nil {
		return 0, 0, "loading", name, size
	}
	done := f.BytesCompleted()
	if size <= 0 {
		size = f.Length()
	}
	if size > 0 {
		pct := int(done * 100 / size)
		if pct < 0 {
			pct = 0
		}
		if pct > 100 {
			pct = 100
		}
		progress = pct
	}
	if size > 0 && done >= size {
		return 100, 100, "ready", name, size
	}
	buffer = torrentBufferPct(f, readAt, size)
	return progress, buffer, "buffering", name, size
}

// torrentBufferPct оценивает непрерывный проверенный участок файла от позиции
// чтения. Обходим куски по одному и останавливаемся на первом неполном, не
// выделяя срез состояния всего файла на каждом опросе.
func torrentBufferPct(f *torrent.File, readAt, size int64) int {
	if f == nil || size <= 0 || readAt < 0 || readAt >= size {
		return 0
	}
	info := f.Torrent().Info()
	if info == nil || info.PieceLength <= 0 {
		return 0
	}
	pieceLen := int64(info.PieceLength)
	fileStart := f.Offset()
	fileEnd := fileStart + size
	globalPos := fileStart + readAt
	startPiece := globalPos / pieceLen

	var ready int64
	seen := false
	for p := range f.Pieces() {
		idx := int64(p.Index())
		if idx < startPiece {
			continue
		}
		pStart := idx * pieceLen
		pEnd := pStart + pieceLen
		if pStart < fileStart {
			pStart = fileStart
		}
		if pEnd > fileEnd {
			pEnd = fileEnd
		}
		if pStart >= pEnd {
			continue
		}
		if !p.State().Complete {
			break
		}
		if !seen {
			from := globalPos
			if from < pStart {
				from = pStart
			}
			if from < pEnd {
				ready += pEnd - from
			}
			seen = true
		} else {
			ready += pEnd - pStart
		}
	}
	if !seen {
		return 0
	}
	pct := int(ready * 100 / size)
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	return pct
}

// StreamURL возвращает локальный HTTP-URL для mpv (Range/Seek через torrent.Reader).
func (s *torrentSession) StreamURL() (string, error) {
	if s == nil {
		return "", errors.New("нет торрент-сессии")
	}
	if err := s.WaitReady(context.Background()); err != nil {
		return "", err
	}
	return s.mgr.sessionStreamURL(s)
}

func (m *TorrentManager) sessionStreamURL(s *torrentSession) (string, error) {
	if m == nil || s == nil {
		return "", errors.New("нет торрент-сессии")
	}
	// Держим m.mu, пока проверяем жизнь сессии и запускаем сервер, чтобы
	// Close() не мог создать новый listener после остановки менеджера.
	m.mu.Lock()
	if m.closing || m.sessions[s.key] != s {
		m.mu.Unlock()
		return "", errors.New("торрент-сессия закрыта")
	}
	m.streamMu.Lock()
	if m.streamSrv == nil || m.streamLn == nil {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			m.streamMu.Unlock()
			m.mu.Unlock()
			return "", err
		}
		m.streamLn = ln
		m.streamPort = ln.Addr().(*net.TCPAddr).Port
		m.streamSrv = &http.Server{
			Handler:           http.HandlerFunc(m.serveStream),
			ReadHeaderTimeout: 10 * time.Second,
		}
		srv := m.streamSrv
		go func() {
			_ = srv.Serve(ln)
		}()
	}
	port := m.streamPort
	m.streamMu.Unlock()
	m.mu.Unlock()
	encoded := base64.RawURLEncoding.EncodeToString([]byte(s.key))
	return fmt.Sprintf("http://127.0.0.1:%d/t/%s", port, encoded), nil
}

func (m *TorrentManager) closeStreamServer() {
	m.streamMu.Lock()
	srv := m.streamSrv
	m.streamSrv = nil
	m.streamLn = nil
	m.streamPort = 0
	m.streamMu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
}

func (m *TorrentManager) serveStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	encoded := strings.TrimPrefix(r.URL.Path, "/t/")
	if encoded == "" || encoded == r.URL.Path {
		http.NotFound(w, r)
		return
	}
	keyBytes, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	key := string(keyBytes)
	m.mu.Lock()
	s := m.sessions[key]
	m.mu.Unlock()
	if s == nil {
		http.NotFound(w, r)
		return
	}
	s.mu.Lock()
	if s.released || s.f == nil {
		s.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	f := s.f
	name := s.name
	s.streamWG.Add(1)
	s.mu.Unlock()
	defer s.streamWG.Done()
	s.serveContent(w, r, f, name)
}

// streamReadSeeker проксирует чтение в torrent.Reader и запоминает позицию
// чтения для отображения буфера. Один экземпляр на HTTP-запрос.
type streamReadSeeker struct {
	s   *torrentSession
	r   torrent.Reader
	pos int64
}

func (rs *streamReadSeeker) Read(p []byte) (int, error) {
	n, err := rs.r.Read(p)
	if n > 0 {
		rs.pos += int64(n)
		rs.s.mu.Lock()
		rs.s.readAt = rs.pos
		rs.s.mu.Unlock()
	}
	return n, err
}

func (rs *streamReadSeeker) Seek(offset int64, whence int) (int64, error) {
	pos, err := rs.r.Seek(offset, whence)
	if err == nil && pos >= 0 {
		rs.pos = pos
		rs.s.mu.Lock()
		rs.s.readAt = pos
		rs.s.mu.Unlock()
	}
	return pos, err
}

func (s *torrentSession) serveContent(w http.ResponseWriter, r *http.Request, f *torrent.File, name string) {
	if f == nil {
		http.Error(w, "torrent not ready", http.StatusServiceUnavailable)
		return
	}
	reader := f.NewReader()
	defer reader.Close()
	// Последовательное чтение с упреждающей загрузкой; responsive-режим НЕ
	// включаем, чтобы не отдавать незавершённые/непроверенные куски файла.
	reader.SetReadahead(8 << 20)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stopCancel := context.AfterFunc(s.ctx, cancel)
	defer stopCancel()
	reader.SetContext(ctx)

	rs := &streamReadSeeker{s: s, r: reader}
	serveTorrentHTTP(w, r, name, rs)
}

// serveTorrentHTTP отдаёт поток торрент-файла через http.ServeContent,
// поддерживая Range/HEAD/Seek для mpv и локального прогрева буфера.
func serveTorrentHTTP(w http.ResponseWriter, r *http.Request, name string, content io.ReadSeeker) {
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Cache-Control", "no-store")
	if ext := filepath.Ext(name); ext != "" {
		if ct := mime.TypeByExtension(ext); ct != "" {
			w.Header().Set("Content-Type", ct)
		}
	}
	http.ServeContent(w, r, filepath.Base(name), time.Time{}, content)
}
