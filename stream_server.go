package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// localStreamServer — локальный HTTP-сервер (127.0.0.1, случайный порт),
// отдающий видео из ./downloads по мере докачки чанков. Запускается лениво
// при первом открытии потока и останавливается, когда активных потоков нет.
type localStreamServer struct {
	p    *P2PManager
	srv  *http.Server
	ln   net.Listener
	port int
}

// OpenStream возвращает локальный HTTP-URL для воспроизведения файла и
// функцию release, которую нужно вызвать после закрытия плеера.
func (p *P2PManager) OpenStream(id, name string) (string, func(), error) {
	if p == nil {
		return "", nil, errors.New("нет менеджера загрузок")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return "", nil, errors.New("пустой ID файла")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = "video"
	}
	name = safeLocalName(name)

	p.streamMu.Lock()
	srv := p.streamSrv
	created := false
	if srv == nil {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			p.streamMu.Unlock()
			return "", nil, fmt.Errorf("не удалось запустить локальный поток: %w", err)
		}
		tcpAddr, ok := ln.Addr().(*net.TCPAddr)
		if !ok {
			_ = ln.Close()
			p.streamMu.Unlock()
			return "", nil, errors.New("не удалось определить порт локального потока")
		}
		srv = &localStreamServer{
			p:    p,
			ln:   ln,
			port: tcpAddr.Port,
		}
		srv.srv = &http.Server{
			Handler:           http.HandlerFunc(p.handleStreamHTTP),
			ReadHeaderTimeout: 10 * time.Second,
		}
		p.streamSrv = srv
		p.streamRefs = 0
		created = true
	}
	p.streamRefs++
	owner := srv
	p.streamMu.Unlock()

	if created {
		go func() {
			if err := srv.srv.Serve(srv.ln); err != nil &&
				!errors.Is(err, http.ErrServerClosed) &&
				!errors.Is(err, net.ErrClosed) {
				log.Printf("local stream server: %v", err)
			}
		}()
	}

	streamURL := fmt.Sprintf("http://127.0.0.1:%d/stream/%s/%s",
		srv.port, url.PathEscape(id), url.PathEscape(name))
	var once sync.Once
	release := func() {
		once.Do(func() { p.releaseStream(owner) })
	}
	return streamURL, release, nil
}

func (p *P2PManager) releaseStream(owner *localStreamServer) {
	var closeSrv *http.Server
	p.streamMu.Lock()
	if p.streamSrv == owner {
		if p.streamRefs > 0 {
			p.streamRefs--
		}
		if p.streamRefs == 0 {
			p.streamSrv = nil
			closeSrv = owner.srv
		}
	}
	p.streamMu.Unlock()
	if closeSrv != nil {
		_ = closeSrv.Close()
	}
}

// closeStreamServer принудительно останавливает локальный потоковый сервер.
func (p *P2PManager) closeStreamServer() {
	p.streamMu.Lock()
	srv := p.streamSrv
	p.streamSrv = nil
	p.streamRefs = 0
	p.streamMu.Unlock()
	if srv != nil && srv.srv != nil {
		_ = srv.srv.Close()
	}
}

// notifyStreamWaiters будит обработчики потока, ожидающие метаданные или чанк.
func (p *P2PManager) notifyStreamWaiters(id string) {
	p.streamMu.Lock()
	for ch := range p.streamWait[id] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	p.streamMu.Unlock()
}

func (p *P2PManager) streamWaitChannel(id string) chan struct{} {
	ch := make(chan struct{}, 1)
	p.streamMu.Lock()
	if p.streamWait == nil {
		p.streamWait = make(map[string]map[chan struct{}]struct{})
	}
	set := p.streamWait[id]
	if set == nil {
		set = make(map[chan struct{}]struct{})
		p.streamWait[id] = set
	}
	set[ch] = struct{}{}
	p.streamMu.Unlock()
	return ch
}

func (p *P2PManager) streamUnwait(id string, ch chan struct{}) {
	p.streamMu.Lock()
	if set := p.streamWait[id]; set != nil {
		delete(set, ch)
		if len(set) == 0 {
			delete(p.streamWait, id)
		}
	}
	p.streamMu.Unlock()
}

func (p *P2PManager) prioritizeStreamChunk(id string, idx int) {
	if p == nil {
		return
	}
	p.activeMu.Lock()
	job := p.jobs[id]
	p.activeMu.Unlock()
	if job != nil {
		job.prioritize(idx)
	}
}

func (p *P2PManager) streamChunkReady(id string, idx int) bool {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	st := p.states[id]
	if st == nil {
		return false
	}
	if st.Complete {
		return idx >= 0 && idx < len(st.Meta.ChunkHashes)
	}
	if st.chunkSet == nil {
		st.chunkSet = make(map[int]bool, len(st.Chunks))
		for _, i := range st.Chunks {
			st.chunkSet[i] = true
		}
	}
	return st.chunkSet[idx]
}

func (p *P2PManager) waitStreamChunk(ctx context.Context, id string, idx int) error {
	for {
		if p.streamChunkReady(id, idx) {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		ch := p.streamWaitChannel(id)
		if p.streamChunkReady(id, idx) {
			p.streamUnwait(id, ch)
			return nil
		}
		select {
		case <-ctx.Done():
			p.streamUnwait(id, ch)
			return ctx.Err()
		case <-ch:
			p.streamUnwait(id, ch)
		}
	}
}

func streamMetaReady(meta FileMeta) bool {
	if meta.ID == "" || meta.Size < 0 {
		return false
	}
	if meta.Size > 0 && len(meta.ChunkHashes) == 0 {
		return false
	}
	return true
}

func (p *P2PManager) waitStreamMeta(ctx context.Context, id string) (FileMeta, error) {
	for {
		if meta, ok := p.getStateMeta(id); ok && streamMetaReady(meta) {
			if meta.ChunkSize <= 0 {
				meta.ChunkSize = fileChunkSizeDefault
			}
			return meta, nil
		}
		if err := ctx.Err(); err != nil {
			return FileMeta{}, err
		}
		ch := p.streamWaitChannel(id)
		if meta, ok := p.getStateMeta(id); ok && streamMetaReady(meta) {
			p.streamUnwait(id, ch)
			if meta.ChunkSize <= 0 {
				meta.ChunkSize = fileChunkSizeDefault
			}
			return meta, nil
		}
		select {
		case <-ctx.Done():
			p.streamUnwait(id, ch)
			return FileMeta{}, ctx.Err()
		case <-ch:
			p.streamUnwait(id, ch)
		}
	}
}

// openStreamFile ждёт появления файла на диске (его создаёт DownloadFile).
func (p *P2PManager) openStreamFile(ctx context.Context, path string) (*os.File, error) {
	for {
		f, err := os.Open(path)
		if err == nil {
			return f, nil
		}
		if !os.IsNotExist(err) {
			return nil, err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		// Ждём уведомления о готовности файла от DownloadFile.
		key := streamFileWaitKey(path)
		ch := p.streamWaitChannel(key)
		f, err = os.Open(path)
		if err == nil {
			p.streamUnwait(key, ch)
			return f, nil
		}
		select {
		case <-ctx.Done():
			p.streamUnwait(key, ch)
			return nil, ctx.Err()
		case <-ch:
			p.streamUnwait(key, ch)
		}
	}
}

func streamFileWaitKey(path string) string {
	return "\x00file:" + path
}

// notifyStreamFileWaiters будит ожидающих появления файла.
func (p *P2PManager) notifyStreamFileWaiters(path string) {
	p.notifyStreamWaiters(streamFileWaitKey(path))
}

func videoContentType(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".mp4", ".m4v":
		return "video/mp4"
	case ".mkv":
		return "video/x-matroska"
	case ".webm":
		return "video/webm"
	case ".avi":
		return "video/x-msvideo"
	case ".mov":
		return "video/quicktime"
	case ".ts":
		return "video/mp2t"
	case ".flv":
		return "video/x-flv"
	case ".wmv":
		return "video/x-ms-wmv"
	case ".mpg", ".mpeg":
		return "video/mpeg"
	case ".ogv":
		return "video/ogg"
	case ".3gp":
		return "video/3gpp"
	case ".mp3":
		return "audio/mpeg"
	case ".wav":
		return "audio/wav"
	case ".flac":
		return "audio/flac"
	case ".ogg", ".oga", ".opus":
		return "audio/ogg"
	case ".m4a":
		return "audio/mp4"
	case ".aac":
		return "audio/aac"
	case ".wma":
		return "audio/x-ms-wma"
	case ".aiff", ".aif":
		return "audio/aiff"
	case ".ape":
		return "audio/x-ape"
	}
	if ct := mime.TypeByExtension(ext); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

// handleStreamHTTP обслуживает GET/HEAD /stream/{id}/{name} с поддержкой Range.
func (p *P2PManager) handleStreamHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/stream/") {
		http.NotFound(w, r)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/stream/")
	parts := strings.SplitN(rest, "/", 2)
	id := strings.TrimSpace(parts[0])
	if id == "" {
		http.NotFound(w, r)
		return
	}

	meta, err := p.waitStreamMeta(r.Context(), id)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		http.Error(w, "stream unavailable", http.StatusServiceUnavailable)
		return
	}
	localPath := p.dataPath(&meta)
	if meta.P2POnly {
		if src := p.sourcePathByID(meta.ID); src != "" {
			if info, statErr := os.Stat(src); statErr == nil && !info.IsDir() {
				localPath = src
			}
		}
	}
	f, err := p.openStreamFile(r.Context(), localPath)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		http.Error(w, "file unavailable", http.StatusServiceUnavailable)
		return
	}
	defer f.Close()

	name := meta.Name
	if len(parts) == 2 && parts[1] != "" {
		if base := path.Base(parts[1]); base != "." && base != "/" && base != "" {
			name = base
		}
	}
	if ct := videoContentType(meta.Name); ct != "" {
		w.Header().Set("Content-Type", ct)
	} else if ct := videoContentType(name); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Cache-Control", "no-store")

	reader := &streamFileReader{
		p:         p,
		id:        id,
		meta:      meta,
		f:         f,
		ctx:       r.Context(),
		chunkSize: int64(meta.ChunkSize),
	}
	if reader.chunkSize <= 0 {
		reader.chunkSize = int64(fileChunkSizeDefault)
	}
	http.ServeContent(w, r, meta.Name, meta.CreatedAt, reader)
}

// streamFileReader читает байты скачанного файла, дожидаясь нужного чанка
// и повышая его приоритет в активной загрузке.
type streamFileReader struct {
	p         *P2PManager
	id        string
	meta      FileMeta
	f         *os.File
	ctx       context.Context
	pos       int64
	chunkSize int64
}

func (s *streamFileReader) Read(buf []byte) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	size := s.meta.Size
	if s.pos >= size {
		return 0, io.EOF
	}
	cs := s.chunkSize
	if cs <= 0 {
		cs = int64(fileChunkSizeDefault)
	}
	idx := int(s.pos / cs)
	chunkEnd := int64(idx+1) * cs
	if chunkEnd > size {
		chunkEnd = size
	}
	if !s.p.streamChunkReady(s.id, idx) {
		s.p.prioritizeStreamChunk(s.id, idx)
		if err := s.p.waitStreamChunk(s.ctx, s.id, idx); err != nil {
			return 0, err
		}
	}
	n := len(buf)
	if maxRead := chunkEnd - s.pos; int64(n) > maxRead {
		n = int(maxRead)
	}
	if n <= 0 {
		return 0, io.EOF
	}
	nr, err := s.f.ReadAt(buf[:n], s.pos)
	if nr > 0 {
		s.pos += int64(nr)
	}
	if err != nil && errors.Is(err, io.EOF) && nr > 0 {
		err = nil
	}
	// Заранее повышаем приоритет следующего чанка для плавного чтения.
	if int64(idx+1)*cs < size && !s.p.streamChunkReady(s.id, idx+1) {
		s.p.prioritizeStreamChunk(s.id, idx+1)
	}
	return nr, err
}

func (s *streamFileReader) Seek(offset int64, whence int) (int64, error) {
	var abs int64
	switch whence {
	case io.SeekStart:
		abs = offset
	case io.SeekCurrent:
		abs = s.pos + offset
	case io.SeekEnd:
		abs = s.meta.Size + offset
	default:
		return 0, errors.New("invalid whence")
	}
	if abs < 0 {
		return 0, errors.New("negative position")
	}
	s.pos = abs
	return abs, nil
}
