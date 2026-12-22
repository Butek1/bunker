// Command fileserver — лёгкий HTTPS-сервер файлов и WebSeed для MiniDiscord.
//
// Запускается рядом с mumble-server.exe и mediamtx.exe на мини-ПК:
//
//	fileserver.exe -token secret
//
// Умеет принимать файлы потоково, хранить их чанками по 1 МБ с SHA256,
// отдавать чанки как надёжный WebSeed-источник и собирать адреса живых
// P2P-сидов (TTL 60 секунд). Старые файлы удаляются раз в час.
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"hash"
	"io"
	"log"
	"math/big"
	"mime"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	chunkSize  = 1 << 20 // 1 МБ
	seedTTL    = 60 * time.Second
	copyBuffer = 64 * 1024
)

// FileMeta — метаданные загруженного файла (хранятся в uploads/<id>.json).
type FileMeta struct {
	ID          string    `json:"ID"`
	Name        string    `json:"Name"`
	Size        int64     `json:"Size"`
	ChunkSize   int       `json:"ChunkSize"`
	ChunkHashes []string  `json:"ChunkHashes"`
	CreatedAt   time.Time `json:"CreatedAt"`
	DiskName    string    `json:"DiskName"`
}

// metaResponse — ответ /api/meta/{id}: метаданные плюс живые P2P-сиды.
type metaResponse struct {
	FileMeta
	Seeds []string `json:"Seeds"`
}

// fileServer хранит метаданные и сидов в памяти, а файлы — на диске.
type fileServer struct {
	token      string
	uploadsDir string
	ttl        time.Duration

	mu    sync.Mutex
	files map[string]*FileMeta
	seeds map[string]map[string]time.Time
}

func main() {
	log.SetFlags(log.LstdFlags)

	addr := flag.String("addr", ":8443", "адрес HTTPS-сервера")
	dir := flag.String("dir", ".", "рабочая папка (uploads, сертификаты)")
	tokenFlag := flag.String("token", "", "токен X-Auth-Token (иначе fileserver.json или случайный)")
	ttl := flag.Duration("ttl", 48*time.Hour, "срок хранения файлов")
	flag.Parse()

	base, err := filepath.Abs(*dir)
	if err != nil {
		log.Fatalf("не удалось определить рабочую папку: %v", err)
	}
	uploadsDir := filepath.Join(base, "uploads")
	if err := os.MkdirAll(uploadsDir, 0o755); err != nil {
		log.Fatalf("не удалось создать %s: %v", uploadsDir, err)
	}

	certPath := filepath.Join(base, "server_cert.pem")
	keyPath := filepath.Join(base, "server_key.pem")
	if err := ensureCert(certPath, keyPath); err != nil {
		log.Fatalf("не удалось подготовить сертификат: %v", err)
	}

	token, source := resolveToken(*tokenFlag, base)
	if source == "generated" {
		log.Printf("сгенерирован случайный токен: %s", token)
	} else {
		log.Printf("токен взят из %s: %s", source, token)
	}

	s := &fileServer{
		token:      token,
		uploadsDir: uploadsDir,
		ttl:        *ttl,
		files:      make(map[string]*FileMeta),
		seeds:      make(map[string]map[string]time.Time),
	}
	s.loadMeta()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go s.cleanupLoop(ctx)

	srv := &http.Server{
		Addr:              *addr,
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	log.Printf("fileserver слушает https://%s (каталог %s)", *addr, base)
	if err := srv.ListenAndServeTLS(certPath, keyPath); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("сервер остановлен: %v", err)
	}
	log.Printf("fileserver остановлен")
}

// ---------- HTTP ----------

func (s *fileServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	switch {
	case r.URL.Path == "/api/upload":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleUpload(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/meta/"):
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleMeta(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/chunk/"):
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleChunk(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/thumb/"):
		s.handleThumb(w, r)
	case r.URL.Path == "/api/announce":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleAnnounce(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *fileServer) authorized(r *http.Request) bool {
	got := r.Header.Get("X-Auth-Token")
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) == 1
}

// handleUpload потоково принимает файл и сохраняет его чанками по 1 МБ.
// Имя можно передать в ?name=..., заголовке X-File-Name или multipart-частью.
func (s *fileServer) handleUpload(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" {
		name = strings.TrimSpace(r.Header.Get("X-File-Name"))
	}

	body := io.Reader(r.Body)
	if mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err == nil && strings.HasPrefix(mediaType, "multipart/") {
		mr, err := r.MultipartReader()
		if err != nil {
			http.Error(w, "bad multipart: "+err.Error(), http.StatusBadRequest)
			return
		}
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				http.Error(w, "bad multipart: "+err.Error(), http.StatusBadRequest)
				return
			}
			if part.FileName() != "" {
				if name == "" {
					name = part.FileName()
				}
				body = part
				break
			}
		}
		if body == r.Body {
			http.Error(w, "multipart: нет файловой части", http.StatusBadRequest)
			return
		}
	}

	name = sanitizeName(name)
	if name == "" {
		name = "file"
	}

	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		id = randomID()
	} else if !validID(id) {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	if s.getFile(id) != nil {
		http.Error(w, "file already exists", http.StatusConflict)
		return
	}

	diskName := id + "_" + name
	finalPath := filepath.Join(s.uploadsDir, diskName)
	tmpPath := finalPath + ".part"

	f, err := os.Create(tmpPath)
	if err != nil {
		http.Error(w, "cannot create file", http.StatusInternalServerError)
		return
	}

	hasher := newChunkHasher(chunkSize)
	size, copyErr := io.CopyBuffer(io.MultiWriter(f, hasher), body, make([]byte, copyBuffer))
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(tmpPath)
		http.Error(w, "upload failed: "+copyErr.Error(), http.StatusInternalServerError)
		return
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		http.Error(w, "cannot finish file", http.StatusInternalServerError)
		return
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		http.Error(w, "cannot save file", http.StatusInternalServerError)
		return
	}

	meta := &FileMeta{
		ID:          id,
		Name:        name,
		Size:        size,
		ChunkSize:   chunkSize,
		ChunkHashes: hasher.Finish(),
		CreatedAt:   time.Now().UTC(),
		DiskName:    diskName,
	}
	if err := s.saveMeta(meta); err != nil {
		_ = os.Remove(finalPath)
		http.Error(w, "cannot save metadata", http.StatusInternalServerError)
		return
	}

	log.Printf("upload: %s (%s, %d байт, чанков: %d) от %s", id, name, size, len(meta.ChunkHashes), remoteIP(r))
	writeJSON(w, http.StatusOK, meta)
}

// handleMeta отдаёт метаданные файла и список активных P2P-сидов.
func (s *fileServer) handleMeta(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/meta/")
	if !validID(id) {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	meta := s.getFile(id)
	if meta == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, metaResponse{
		FileMeta: *meta,
		Seeds:    s.activeSeeds(id),
	})
}

// handleChunk отдаёт байтовый диапазон одного чанка (WebSeed).
func (s *fileServer) handleChunk(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/chunk/")
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 {
		http.Error(w, "bad path", http.StatusBadRequest)
		return
	}
	id := parts[0]
	index, err := strconv.Atoi(parts[1])
	if err != nil || !validID(id) {
		http.Error(w, "bad path", http.StatusBadRequest)
		return
	}

	meta := s.getFile(id)
	if meta == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if index < 0 || index >= len(meta.ChunkHashes) {
		http.Error(w, "chunk out of range", http.StatusRequestedRangeNotSatisfiable)
		return
	}

	offset := int64(index) * int64(meta.ChunkSize)
	length := int64(meta.ChunkSize)
	if offset+length > meta.Size {
		length = meta.Size - offset
	}
	if length <= 0 {
		http.Error(w, "empty chunk", http.StatusRequestedRangeNotSatisfiable)
		return
	}

	f, err := os.Open(filepath.Join(s.uploadsDir, filepath.Base(meta.DiskName)))
	if err != nil {
		http.Error(w, "file unavailable", http.StatusInternalServerError)
		return
	}
	defer f.Close()

	buf := make([]byte, length)
	n, readErr := f.ReadAt(buf, offset)
	if readErr != nil && readErr != io.EOF {
		http.Error(w, "read failed", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(n))
	w.Header().Set("X-Chunk-Index", strconv.Itoa(index))
	w.Header().Set("X-Chunk-SHA256", meta.ChunkHashes[index])
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf[:n])
}

// handleAnnounce запоминает, что клиент раздаёт файл на указанном порту.
func (s *fileServer) handleAnnounce(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID   string `json:"id"`
		Port int    `json:"port"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if !validID(req.ID) || req.Port <= 0 || req.Port > 65535 {
		http.Error(w, "bad announce", http.StatusBadRequest)
		return
	}
	if s.getFile(req.ID) == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	addr := net.JoinHostPort(remoteIP(r), strconv.Itoa(req.Port))
	s.mu.Lock()
	if s.seeds[req.ID] == nil {
		s.seeds[req.ID] = make(map[string]time.Time)
	}
	s.seeds[req.ID][addr] = time.Now()
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"addr":  addr,
		"seeds": len(s.activeSeeds(req.ID)),
	})
}

// ---------- Метаданные и сиды ----------

func (s *fileServer) getFile(id string) *FileMeta {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.files[id]
}

func (s *fileServer) saveMeta(meta *FileMeta) error {
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.uploadsDir, meta.ID+".json.tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(s.uploadsDir, meta.ID+".json")); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	s.mu.Lock()
	s.files[meta.ID] = meta
	s.mu.Unlock()
	return nil
}

func (s *fileServer) loadMeta() {
	entries, err := os.ReadDir(s.uploadsDir)
	if err != nil {
		log.Printf("не удалось прочитать %s: %v", s.uploadsDir, err)
		return
	}
	loaded := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.uploadsDir, entry.Name()))
		if err != nil {
			continue
		}
		var meta FileMeta
		if err := json.Unmarshal(data, &meta); err != nil {
			continue
		}
		if !validID(meta.ID) || meta.DiskName == "" || meta.ChunkSize <= 0 {
			continue
		}
		s.files[meta.ID] = &meta
		loaded++
	}
	log.Printf("загружено файлов: %d", loaded)
}

func (s *fileServer) activeSeeds(id string) []string {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()

	live := make([]string, 0, len(s.seeds[id]))
	for addr, seen := range s.seeds[id] {
		if now.Sub(seen) > seedTTL {
			delete(s.seeds[id], addr)
			continue
		}
		live = append(live, addr)
	}
	sort.Strings(live)
	return live
}

// ---------- Очистка ----------

func (s *fileServer) cleanupLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	s.cleanup()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.cleanup()
		}
	}
}

// cleanup удаляет файлы и метаданные старше ttl.
func (s *fileServer) cleanup() {
	cutoff := time.Now().Add(-s.ttl)

	s.mu.Lock()
	expired := make([]*FileMeta, 0)
	for id, meta := range s.files {
		if meta.CreatedAt.Before(cutoff) {
			expired = append(expired, meta)
			delete(s.files, id)
			delete(s.seeds, id)
		}
	}
	s.mu.Unlock()

	for _, meta := range expired {
		_ = os.Remove(filepath.Join(s.uploadsDir, filepath.Base(meta.DiskName)))
		_ = os.Remove(filepath.Join(s.uploadsDir, meta.ID+".json"))
		log.Printf("cleanup: удалён %s (%s)", meta.ID, meta.Name)
	}
}

// ---------- Чанки ----------

type chunkHasher struct {
	chunkSize int
	hash      hash.Hash
	filled    int
	hashes    []string
}

func newChunkHasher(size int) *chunkHasher {
	return &chunkHasher{chunkSize: size, hash: sha256.New()}
}

func (c *chunkHasher) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		n := c.chunkSize - c.filled
		if n > len(p) {
			n = len(p)
		}
		c.hash.Write(p[:n])
		c.filled += n
		written += n
		p = p[n:]
		if c.filled == c.chunkSize {
			c.hashes = append(c.hashes, hex.EncodeToString(c.hash.Sum(nil)))
			c.hash.Reset()
			c.filled = 0
		}
	}
	return written, nil
}

// Finish возвращает хеши всех чанков, включая последний неполный.
func (c *chunkHasher) Finish() []string {
	if c.filled > 0 {
		c.hashes = append(c.hashes, hex.EncodeToString(c.hash.Sum(nil)))
		c.hash.Reset()
		c.filled = 0
	}
	return c.hashes
}

// ---------- Сертификат и токен ----------

// ensureCert создаёт самоподписанный сертификат, если файлов ещё нет.
func ensureCert(certPath, keyPath string) error {
	if fileExists(certPath) && fileExists(keyPath) {
		return nil
	}

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return err
	}

	ips := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, addr := range addrs {
			if ipNet, ok := addr.(*net.IPNet); ok && ipNet.IP.To4() != nil && !ipNet.IP.IsLoopback() {
				ips = append(ips, ipNet.IP.To4())
			}
		}
	}
	dnsNames := []string{"localhost"}
	if hostname, err := os.Hostname(); err == nil && hostname != "" {
		dnsNames = append(dnsNames, hostname)
	}

	template := x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "MiniDiscord FileServer"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
		IPAddresses:           ips,
	}

	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &priv.PublicKey, priv)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return err
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certPEM, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		return err
	}
	log.Printf("создан самоподписанный сертификат: %s", certPath)
	return nil
}

// resolveToken берёт токен из флага, fileserver.json или генерирует новый.
func resolveToken(flagToken, base string) (token, source string) {
	if token := strings.TrimSpace(flagToken); token != "" {
		return token, "флага -token"
	}

	path := filepath.Join(base, "fileserver.json")
	if data, err := os.ReadFile(path); err == nil {
		var cfg struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(data, &cfg); err == nil {
			if token := strings.TrimSpace(cfg.Token); token != "" {
				return token, path
			}
		}
	}
	return randomToken(), "generated"
}

func randomToken() string {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

func randomID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(buf)
}

// ---------- Утилиты ----------

func validID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

func sanitizeName(name string) string {
	name = filepath.Base(strings.TrimSpace(name))
	var b strings.Builder
	for _, r := range name {
		switch {
		case r < 0x20, r == '<', r == '>', r == ':', r == '"', r == '/', r == '\\', r == '|', r == '?', r == '*':
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}
	out := strings.Trim(b.String(), " .")
	if runes := []rune(out); len(runes) > 120 {
		out = string(runes[:120])
	}
	return out
}

func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func (s *fileServer) handleThumb(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/thumb/")
	if !validID(id) {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	thumbPath := filepath.Join(s.uploadsDir, id+"_thumb.jpg")
	switch r.Method {
	case http.MethodPost:
		data, err := io.ReadAll(io.LimitReader(r.Body, 512*1024))
		if err != nil || len(data) == 0 {
			http.Error(w, "bad thumb", http.StatusBadRequest)
			return
		}
		if err := os.WriteFile(thumbPath, data, 0o644); err != nil {
			http.Error(w, "write error", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		data, err := os.ReadFile(thumbPath)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(data)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
