package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const createNoWindow = 0x08000000 // CREATE_NO_WINDOW: без консоли, но SDL-окно ffplay видно

// streamEncoders — список поддерживаемых кодировщиков для UI и настроек.
var streamEncoders = []string{
	"x264",
	"x265",
	"NVENC H.264",
	"NVENC H.265",
	"AMF H.264",
}

// isSupportedEncoder сообщает, поддерживается ли указанное имя кодировщика.
func isSupportedEncoder(name string) bool {
	for _, e := range streamEncoders {
		if e == name {
			return true
		}
	}
	return false
}

// codecArgs возвращает аргументы ffmpeg (<CodecArgs>) для выбранного кодировщика.
func codecArgs(encoder string) ([]string, error) {
	switch encoder {
	case "x264", "":
		return []string{"-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency"}, nil
	case "x265":
		return []string{"-c:v", "libx265", "-preset", "ultrafast", "-tune", "zerolatency"}, nil
	case "NVENC H.264":
		return []string{"-c:v", "h264_nvenc", "-preset", "p1", "-tune", "ull", "-zerolatency", "1"}, nil
	case "NVENC H.265":
		return []string{"-c:v", "hevc_nvenc", "-preset", "p1", "-tune", "ull", "-zerolatency", "1"}, nil
	case "AMF H.264":
		return []string{"-c:v", "h264_amf", "-usage", "ultralowlatency"}, nil
	default:
		return nil, fmt.Errorf("неизвестный кодировщик: %s", encoder)
	}
}

// getBinaryPath ищет бинарник сначала рядом с exe, затем в системном PATH.
// Если файл не найден ни там, ни там — возвращает понятную ошибку.
func getBinaryPath(name string) (string, error) {
	if exe, err := os.Executable(); err == nil {
		local := filepath.Join(filepath.Dir(exe), name)
		if info, statErr := os.Stat(local); statErr == nil && !info.IsDir() {
			return local, nil
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	return "", fmt.Errorf(
		"не найден %s.\n\nПоложите %s рядом с MiniDiscord.exe или добавьте папку с ним в системную переменную PATH.",
		name, name)
}

// normalizeMediaIP приводит введённый пользователем адрес MediaMTX к виду "host".
func normalizeMediaIP(ip string) string {
	ip = strings.TrimSpace(ip)
	if ip == "" {
		ip = "127.0.0.1"
	}
	ip = strings.TrimPrefix(ip, "rtsp://")
	ip = strings.TrimPrefix(ip, "http://")
	ip = strings.TrimSuffix(ip, "/")
	ip = strings.TrimSuffix(ip, ":8554")
	return ip
}

// screenStreamURL строит RTSP-адрес трансляции экрана пользователя.
// auth в формате "user:pass"; пустая строка — без авторизации.
func screenStreamURL(mediaIP, nick, auth string) string {
	host := normalizeMediaIP(mediaIP)
	nick = strings.TrimSpace(nick)
	path := url.PathEscape(nick) + "_screen"

	userinfo := ""
	auth = strings.TrimSpace(auth)
	if auth != "" {
		if i := strings.Index(auth, ":"); i >= 0 {
			userinfo = url.UserPassword(auth[:i], auth[i+1:]).String() + "@"
		} else {
			userinfo = url.User(auth).String() + "@"
		}
	}
	return fmt.Sprintf("rtsp://%s%s:8554/%s", userinfo, host, path)
}

// screenStreamDisplayURL — тот же адрес, но без логина/пароля: для интерфейса.
func screenStreamDisplayURL(mediaIP, nick string) string {
	return screenStreamURL(mediaIP, nick, "")
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// StreamSettings — параметры запуска трансляции экрана.
type StreamSettings struct {
	FPS       int
	Bitrate   int
	Encoder   string
	MediaIP   string
	MediaAuth string // "user:pass" для MediaMTX, пусто — без авторизации
	Nick      string
}

// buildFFmpegArgs собирает аргументы ffmpeg для захвата экрана и отправки по RTSP.
func buildFFmpegArgs(s StreamSettings) (args []string, target string, err error) {
	fps := clampInt(s.FPS, 5, 60)
	bitrate := clampInt(s.Bitrate, 500, 10000)
	codec, err := codecArgs(s.Encoder)
	if err != nil {
		return nil, "", err
	}
	if strings.TrimSpace(s.Nick) == "" {
		return nil, "", errors.New("не указан ник для трансляции")
	}
	target = screenStreamURL(s.MediaIP, s.Nick, s.MediaAuth)

	args = []string{
		"-f", "gdigrab",
		"-framerate", strconv.Itoa(fps),
		"-video_size", "1920x1080",
		"-fflags", "nobuffer",
		"-flags", "low_delay",
		"-i", "desktop",
	}
	args = append(args, codec...)
	args = append(args,
		"-pix_fmt", "yuv420p",
		"-g", strconv.Itoa(fps),
		"-bf", "0",
		"-b:v", fmt.Sprintf("%dk", bitrate),
		"-f", "rtsp",
		"-rtsp_transport", "tcp",
		target,
	)
	return args, target, nil
}

// buildFFplayArgs собирает аргументы ffplay для просмотра чужого стрима.
func buildFFplayArgs(targetNick, mediaIP, mediaAuth string) ([]string, string) {
	targetNick = strings.TrimSpace(targetNick)
	target := screenStreamURL(mediaIP, targetNick, mediaAuth)
	args := []string{
		"-x", "1280",
		"-y", "720",
		"-loglevel", "quiet",
		"-fflags", "nobuffer",
		"-flags", "low_delay",
		"-framedrop",
		"-probesize", "32768",
		"-analyzeduration", "0",
		// RTSP-демультиплексор ffplay понимает -timeout (мкс), а не -rw_timeout:
		// последний приводит к ошибке «Option rw_timeout not found» и мгновенному выходу.
		"-timeout", "3000000",
		"-rtsp_transport", "tcp",
		"-window_title", "Экран: " + targetNick,
		target,
	}
	return args, target
}

// limitedBuffer — потокобезопасный буфер, хранящий только последние max байт.
// Нужен, чтобы длительный стрим не копил весь журнал ffmpeg в памяти.
type limitedBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.max <= 0 {
		return len(p), nil
	}
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.max {
		b.buf = append(b.buf[:0], b.buf[len(b.buf)-b.max:]...)
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// runningProc описывает один запущенный процесс ffmpeg/ffplay.
type runningProc struct {
	cmd         *exec.Cmd
	done        chan struct{}
	intentional atomic.Bool
	stderr      *limitedBuffer
}

// Streamer управляет ffmpeg (трансляция своего экрана) и ffplay (просмотр чужих стримов).
type Streamer struct {
	mu      sync.Mutex
	stream  *runningProc
	viewers map[string]*runningProc

	// OnStreamExit вызывается, если ffmpeg завершился НЕ по нашей команде останова.
	OnStreamExit func(err error, logTail string)
	// OnViewerExit вызывается, когда окно ffplay закрылось (err != nil при ошибке запуска/потока).
	OnViewerExit func(target string, err error, logTail string)
}

// NewStreamer создаёт менеджер трансляций.
func NewStreamer() *Streamer {
	return &Streamer{viewers: make(map[string]*runningProc)}
}

// IsStreaming сообщает, запущен ли сейчас ffmpeg.
func (s *Streamer) IsStreaming() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stream != nil
}

// StartStream запускает ffmpeg для захвата экрана и возвращает RTSP-адрес
// трансляции без логина/пароля (для подписи в интерфейсе).
func (s *Streamer) StartStream(settings StreamSettings) (string, error) {
	ffmpegPath, err := getBinaryPath("ffmpeg.exe")
	if err != nil {
		return "", err
	}
	args, _, err := buildFFmpegArgs(settings)
	if err != nil {
		return "", err
	}
	displayURL := screenStreamDisplayURL(settings.MediaIP, settings.Nick)

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.stream != nil {
		return displayURL, errors.New("трансляция уже запущена")
	}

	cmd := exec.Command(ffmpegPath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	stderr := &limitedBuffer{max: 8192}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("не удалось запустить ffmpeg: %w", err)
	}

	p := &runningProc{cmd: cmd, done: make(chan struct{}), stderr: stderr}
	s.stream = p

	go func() {
		waitErr := cmd.Wait()
		close(p.done)

		s.mu.Lock()
		if s.stream == p {
			s.stream = nil
		}
		cb := s.OnStreamExit
		s.mu.Unlock()

		if p.intentional.Load() {
			return
		}
		if cb != nil {
			cb(waitErr, stderr.String())
		}
	}()

	return displayURL, nil
}

// StopStream останавливает текущую трансляцию (если она запущена) и ждёт завершения ffmpeg.
func (s *Streamer) StopStream() {
	s.mu.Lock()
	p := s.stream
	s.stream = nil
	s.mu.Unlock()
	if p == nil {
		return
	}
	p.intentional.Store(true)
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	<-p.done
}

// WatchStream открывает окно ffplay для просмотра стрима пользователя targetNick.
func (s *Streamer) WatchStream(targetNick, mediaIP, mediaAuth string) error {
	targetNick = strings.TrimSpace(targetNick)
	if targetNick == "" {
		return errors.New("не указан пользователь для просмотра")
	}
	ffplayPath, err := getBinaryPath("ffplay.exe")
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if p := s.viewers[targetNick]; p != nil {
		// Уже смотрим этот стрим — второе окно не открываем.
		return nil
	}

	args, _ := buildFFplayArgs(targetNick, mediaIP, mediaAuth)
	cmd := exec.Command(ffplayPath, args...)
	// Не используем HideWindow (SW_HIDE скрывает и SDL-окно), но подавляем
	// консольное окно ffplay через CREATE_NO_WINDOW.
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow}
	stderr := &limitedBuffer{max: 4096}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("не удалось запустить ffplay: %w", err)
	}

	p := &runningProc{cmd: cmd, done: make(chan struct{}), stderr: stderr}
	if s.viewers == nil {
		s.viewers = make(map[string]*runningProc)
	}
	s.viewers[targetNick] = p

	go func() {
		waitErr := cmd.Wait()
		close(p.done)

		s.mu.Lock()
		if s.viewers[targetNick] == p {
			delete(s.viewers, targetNick)
		}
		cb := s.OnViewerExit
		s.mu.Unlock()

		if p.intentional.Load() {
			return
		}
		if cb != nil {
			cb(targetNick, waitErr, stderr.String())
		}
	}()

	return nil
}

// IsWatching сообщает, открыто ли окно просмотра для пользователя.
func (s *Streamer) IsWatching(targetNick string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.viewers[targetNick] != nil
}

// StopViewer закрывает окно ffplay для указанного пользователя.
func (s *Streamer) StopViewer(targetNick string) {
	targetNick = strings.TrimSpace(targetNick)
	if targetNick == "" {
		return
	}
	s.mu.Lock()
	p := s.viewers[targetNick]
	if p != nil {
		delete(s.viewers, targetNick)
	}
	s.mu.Unlock()
	if p == nil {
		return
	}
	p.intentional.Store(true)
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	select {
	case <-p.done:
	case <-time.After(2 * time.Second):
	}
}

// SyncActiveStreams закрывает просмотрщики пользователей, у которых
// трансляция больше не активна.
func (s *Streamer) SyncActiveStreams(streamingNicks map[string]bool) {
	s.mu.Lock()
	var stale []string
	for nick := range s.viewers {
		if !streamingNicks[nick] {
			stale = append(stale, nick)
		}
	}
	s.mu.Unlock()
	for _, nick := range stale {
		s.StopViewer(nick)
	}
}

// StopAllViewers закрывает все окна ffplay.
func (s *Streamer) StopAllViewers() {
	s.mu.Lock()
	viewers := s.viewers
	s.viewers = make(map[string]*runningProc)
	s.mu.Unlock()

	for _, p := range viewers {
		p.intentional.Store(true)
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
	}
	for _, p := range viewers {
		select {
		case <-p.done:
		case <-time.After(2 * time.Second):
		}
	}
}
