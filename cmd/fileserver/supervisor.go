package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const defaultProcessRestartDelay = 3 * time.Second

// Ключи управляемых дочерних служб в фиксированном порядке.
var supervisorServiceKeys = []string{"mumble", "mediamtx"}

type processHandle interface {
	PID() int
	Wait() error
	Kill() error
}

// processLauncher запускает процесс и возвращает управляемый дескриптор.
// Используется в тестах для подмены реальных mumble-server.exe/mediamtx.exe.
type processLauncher func(key, exe string, args []string, dir string) (processHandle, error)

type execProcessHandle struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func (h *execProcessHandle) PID() int {
	if h.cmd == nil || h.cmd.Process == nil {
		return 0
	}
	return h.cmd.Process.Pid
}

func (h *execProcessHandle) Wait() error {
	err := h.cmd.Wait()
	if h.done != nil {
		close(h.done)
	}
	return err
}

func (h *execProcessHandle) Kill() error {
	if h.cmd == nil || h.cmd.Process == nil {
		return nil
	}
	return terminateProcess(h.cmd.Process, h.done)
}

// processCommandRunner запускает короткоживущую команду и возвращает её вывод.
type processCommandRunner func(exe string, args []string, dir string) ([]byte, error)

func runHiddenCommand(exe string, args []string, dir string) ([]byte, error) {
	cmd := exec.Command(exe, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.SysProcAttr = hiddenProcessAttr()
	return cmd.CombinedOutput()
}

// launchHiddenProcess запускает дочерний процесс со скрытым окном (Windows CREATE_NO_WINDOW).
func launchHiddenProcess(key, exe string, args []string, dir string) (processHandle, error) {
	cmd := exec.Command(exe, args...)
	cmd.Dir = dir
	cmd.SysProcAttr = hiddenProcessAttr()
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &execProcessHandle{cmd: cmd, done: make(chan struct{})}, nil
}

func serviceDisplayName(key string) string {
	switch key {
	case "mumble":
		return "Mumble"
	case "mediamtx":
		return "MediaMTX"
	default:
		return key
	}
}

type processSpec struct {
	exe  string
	args []string
	dir  string
}

func firstExistingFile(paths ...string) string {
	for _, path := range paths {
		if fileExists(path) {
			return path
		}
	}
	return ""
}

func (s *fileServer) resolveProcessSpec(key string) (processSpec, error) {
	switch key {
	case "mumble":
		return s.resolveMumbleSpec()
	case "mediamtx":
		return s.resolveMediaMTXSpec()
	default:
		return processSpec{}, fmt.Errorf("неизвестная служба %q", key)
	}
}

// resolveMumbleSpec ищет бинарник Mumble в рабочих каталогах сервера.
func (s *fileServer) resolveMumbleSpec() (processSpec, error) {
	return resolveMumbleSpecForOS(runtime.GOOS, s.baseDirPath(), exec.LookPath)
}

func resolveMumbleSpecForOS(goos, dir string, lookPath func(string) (string, error)) (processSpec, error) {
	if goos == "windows" {
		exe := firstExistingFile(
			filepath.Join(dir, "Mumble", "server", "mumble-server.exe"),
			filepath.Join(dir, "Mumble", "server", "murmurd.exe"),
			filepath.Join(dir, "mumble-server.exe"),
			filepath.Join(dir, "murmurd.exe"),
		)
		if exe == "" {
			return processSpec{}, fmt.Errorf("не найден mumble-server.exe (ожидался Mumble\\server\\mumble-server.exe)")
		}
		workDir := filepath.Dir(exe)
		var args []string
		for _, ini := range []string{"mumble-server.ini", "murmur.ini"} {
			if fileExists(filepath.Join(workDir, ini)) {
				args = append(args, "-ini", ini)
				break
			}
		}
		return processSpec{exe: exe, args: args, dir: workDir}, nil
	}

	local := firstExistingFile(
		filepath.Join(dir, "mumble", "mumble-server"),
		filepath.Join(dir, "mumble-server"),
		filepath.Join(dir, "Mumble", "server", "mumble-server"),
	)
	exe := local
	workDir := dir
	if exe != "" {
		workDir = filepath.Dir(exe)
	} else if lookPath != nil {
		if found, err := lookPath("mumble-server"); err == nil {
			exe = found
		}
	}
	if exe == "" {
		return processSpec{}, fmt.Errorf("не найден mumble-server (ожидался ./mumble/mumble-server или ./mumble-server)")
	}
	ini := firstExistingFile(
		filepath.Join(workDir, "mumble-server.ini"),
		filepath.Join(workDir, "murmur.ini"),
		filepath.Join(dir, "mumble", "mumble-server.ini"),
		filepath.Join(dir, "mumble", "murmur.ini"),
		filepath.Join(dir, "mumble-server.ini"),
		filepath.Join(dir, "murmur.ini"),
	)
	var args []string
	if ini != "" {
		args = []string{"-ini", ini}
	}
	// Без -fg mumble-server на Linux демонизируется и сразу завершает
	// родительский процесс, из-за чего супервизор перезапускает его.
	args = append(args, "-fg")
	return processSpec{exe: exe, args: args, dir: workDir}, nil
}

// resolveMediaMTXSpec ищет бинарник MediaMTX в рабочих каталогах сервера.
func (s *fileServer) resolveMediaMTXSpec() (processSpec, error) {
	return resolveMediaMTXSpecForOS(runtime.GOOS, s.baseDirPath(), exec.LookPath)
}

func resolveMediaMTXSpecForOS(goos, dir string, lookPath func(string) (string, error)) (processSpec, error) {
	if goos == "windows" {
		exe := firstExistingFile(
			filepath.Join(dir, "mediamtx_v1.22.0", "mediamtx.exe"),
			filepath.Join(dir, "mediamtx.exe"),
		)
		if exe == "" {
			return processSpec{}, fmt.Errorf("не найден mediamtx.exe (ожидался mediamtx_v1.22.0\\mediamtx.exe)")
		}
		workDir := filepath.Dir(exe)
		var args []string
		if fileExists(filepath.Join(workDir, "mediamtx.yml")) {
			args = append(args, "mediamtx.yml")
		}
		return processSpec{exe: exe, args: args, dir: workDir}, nil
	}

	local := firstExistingFile(
		filepath.Join(dir, "mediaMTX", "mediamtx"),
		filepath.Join(dir, "mediamtx"),
		filepath.Join(dir, "mediamtx_v1.22.0", "mediamtx"),
	)
	exe := local
	workDir := dir
	if exe != "" {
		workDir = filepath.Dir(exe)
	} else if lookPath != nil {
		if found, err := lookPath("mediamtx"); err == nil {
			exe = found
		}
	}
	if exe == "" {
		return processSpec{}, fmt.Errorf("не найден mediamtx (ожидался ./mediaMTX/mediamtx или ./mediamtx)")
	}
	yml := firstExistingFile(
		filepath.Join(workDir, "mediamtx.yml"),
		filepath.Join(dir, "mediaMTX", "mediamtx.yml"),
		filepath.Join(dir, "mediamtx.yml"),
		filepath.Join(dir, "mediamtx_v1.22.0", "mediamtx.yml"),
	)
	var args []string
	if yml != "" {
		args = []string{yml}
	}
	return processSpec{exe: exe, args: args, dir: workDir}, nil
}

type managedProcess struct {
	key     string
	name    string
	wanted  bool
	running bool
	pid     int
	handle  processHandle
	exitCh  chan struct{}
	gen     uint64
}

type processStatus struct {
	Name    string
	Running bool
	PID     int
}

// processSupervisor — потокобезопасный наблюдатель за Mumble и MediaMTX.
type processSupervisor struct {
	srv          *fileServer
	launcher     processLauncher
	restartDelay time.Duration

	mu        sync.Mutex
	processes map[string]*managedProcess
}

func newProcessSupervisor(s *fileServer) *processSupervisor {
	launcher := s.procLauncher
	if launcher == nil {
		launcher = launchHiddenProcess
	}
	delay := s.procRestartDelay
	if delay <= 0 {
		delay = defaultProcessRestartDelay
	}
	p := &processSupervisor{
		srv:          s,
		launcher:     launcher,
		restartDelay: delay,
		processes:    make(map[string]*managedProcess, len(supervisorServiceKeys)),
	}
	for _, key := range supervisorServiceKeys {
		p.processes[key] = &managedProcess{key: key, name: serviceDisplayName(key)}
	}
	return p
}

// supervisor лениво создаёт супервизор для конкретного fileServer.
func (s *fileServer) supervisor() *processSupervisor {
	s.supOnce.Do(func() {
		s.sup = newProcessSupervisor(s)
	})
	return s.sup
}

func (p *processSupervisor) Start(key string) error {
	p.mu.Lock()
	mp := p.processes[key]
	if mp == nil {
		p.mu.Unlock()
		return fmt.Errorf("неизвестная служба %q", key)
	}
	mp.wanted = true
	if mp.running {
		p.mu.Unlock()
		return nil
	}
	err := p.startLocked(mp)
	p.mu.Unlock()
	return err
}

// startLocked запускает процесс; вызывать под p.mu.
func (p *processSupervisor) startLocked(mp *managedProcess) error {
	spec, err := p.srv.resolveProcessSpec(mp.key)
	if err != nil {
		mp.wanted = false
		return fmt.Errorf("%s: %w", mp.name, err)
	}
	if mp.key == "mumble" {
		if err := p.srv.applyPendingSuperUserPassword(); err != nil {
			mp.wanted = false
			return fmt.Errorf("%s: %w", mp.name, err)
		}
	}
	handle, err := p.launcher(mp.key, spec.exe, spec.args, spec.dir)
	if err != nil {
		mp.wanted = false
		return fmt.Errorf("%s: не удалось запустить %s: %w", mp.name, spec.exe, err)
	}
	exitCh := make(chan struct{})
	mp.gen++
	gen := mp.gen
	mp.handle = handle
	mp.running = true
	mp.pid = handle.PID()
	mp.exitCh = exitCh
	go p.watch(mp, handle, gen, exitCh)
	log.Printf("supervisor: %s запущен (PID %d, %s %v, каталог %s)",
		mp.name, mp.pid, spec.exe, spec.args, spec.dir)
	return nil
}

func (p *processSupervisor) watch(mp *managedProcess, handle processHandle, gen uint64, exitCh chan struct{}) {
	err := handle.Wait()
	close(exitCh)

	p.mu.Lock()
	current := mp.handle == handle && mp.gen == gen
	retry := false
	if current {
		mp.running = false
		mp.pid = 0
		mp.handle = nil
		mp.exitCh = nil
		retry = mp.wanted
	}
	p.mu.Unlock()

	if !current {
		return
	}
	if retry {
		log.Printf("supervisor: %s завершился неожиданно (%v), перезапуск через %s",
			mp.name, err, p.restartDelay)
		go p.restartAfterDelay(mp, gen, p.restartDelay)
		return
	}
	if err != nil {
		log.Printf("supervisor: %s остановлен (%v)", mp.name, err)
	} else {
		log.Printf("supervisor: %s остановлен", mp.name)
	}
}

func (p *processSupervisor) restartAfterDelay(mp *managedProcess, deadGen uint64, delay time.Duration) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	<-timer.C

	p.mu.Lock()
	defer p.mu.Unlock()
	if !mp.wanted || mp.running || mp.gen != deadGen {
		return
	}
	if err := p.startLocked(mp); err != nil {
		log.Printf("supervisor: не удалось перезапустить %s: %v", mp.name, err)
	}
}

func (p *processSupervisor) Stop(key string) error {
	p.mu.Lock()
	mp := p.processes[key]
	if mp == nil {
		p.mu.Unlock()
		return fmt.Errorf("неизвестная служба %q", key)
	}
	mp.wanted = false
	handle := mp.handle
	exitCh := mp.exitCh
	mp.handle = nil
	mp.exitCh = nil
	mp.running = false
	mp.pid = 0
	mp.gen++
	p.mu.Unlock()

	if handle == nil {
		return nil
	}
	killErr := handle.Kill()
	if exitCh != nil {
		select {
		case <-exitCh:
		case <-time.After(3 * time.Second):
		}
	}
	if killErr != nil {
		return fmt.Errorf("%s: не удалось остановить процесс: %w", mp.name, killErr)
	}
	return nil
}

func (p *processSupervisor) Restart(key string) error {
	if err := p.Stop(key); err != nil {
		return err
	}
	return p.Start(key)
}

// Reload перезапускает службу только если она была запущена/ожидалась.
func (p *processSupervisor) Reload(key string) error {
	p.mu.Lock()
	mp := p.processes[key]
	wanted := mp != nil && mp.wanted
	p.mu.Unlock()
	if !wanted {
		return nil
	}
	return p.Restart(key)
}

func (p *processSupervisor) StartAll() []error {
	var errs []error
	for _, key := range supervisorServiceKeys {
		if err := p.Start(key); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

func (p *processSupervisor) StopAll() {
	for _, key := range supervisorServiceKeys {
		_ = p.Stop(key)
	}
}

func (p *processSupervisor) RestartAll() []error {
	p.StopAll()
	return p.StartAll()
}

func (p *processSupervisor) Status(key string) processStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	mp := p.processes[key]
	if mp == nil {
		return processStatus{Name: serviceDisplayName(key)}
	}
	return processStatus{Name: mp.name, Running: mp.running, PID: mp.pid}
}

// ---------- HTTPS-слушатель FileServer ----------

// restartHTTPServer аккуратно закрывает старый TLS-слушатель и поднимает новый на addr.
// Позволяет менять file_port без выхода из fileserver.exe.
func (s *fileServer) restartHTTPServer(addr string) error {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		addr = s.httpListenAddr()
	}

	s.httpRestartMu.Lock()
	defer s.httpRestartMu.Unlock()

	s.httpMu.Lock()
	oldSrv := s.httpServer
	oldDone := s.httpDone
	s.httpServer = nil
	s.httpListener = nil
	s.httpDone = nil
	s.httpRunning = false
	s.httpPort = 0
	s.httpMu.Unlock()
	shutdownHTTPServer(oldSrv, oldDone)

	certPath, keyPath := strings.TrimSpace(s.certPath), strings.TrimSpace(s.keyPath)
	if certPath == "" || keyPath == "" {
		base := s.baseDirPath()
		certPath = filepath.Join(base, "server_cert.pem")
		keyPath = filepath.Join(base, "server_key.pem")
	}
	if err := ensureCert(certPath, keyPath); err != nil {
		return fmt.Errorf("сертификат: %w", err)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	actualPort := 0
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok {
		actualPort = tcpAddr.Port
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
	}
	done := make(chan struct{})
	s.httpMu.Lock()
	s.httpServer = srv
	s.httpListener = ln
	s.httpDone = done
	s.httpRunning = true
	s.httpPort = actualPort
	s.httpMu.Unlock()

	go func() {
		defer close(done)
		err := srv.ServeTLS(ln, certPath, keyPath)
		if err != nil {
			_ = ln.Close()
		}
		s.httpMu.Lock()
		if s.httpServer == srv {
			s.httpRunning = false
			s.httpListener = nil
			s.httpPort = 0
		}
		s.httpMu.Unlock()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("HTTPS-сервер остановлен: %v", err)
		}
	}()
	log.Printf("fileserver слушает https://%s (каталог %s)", ln.Addr().String(), s.baseDirPath())
	return nil
}

func shutdownHTTPServer(srv *http.Server, done chan struct{}) {
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := srv.Shutdown(ctx)
		cancel()
		if err != nil {
			_ = srv.Close()
		}
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
}

func (s *fileServer) stopHTTPServer() {
	s.httpRestartMu.Lock()
	defer s.httpRestartMu.Unlock()

	s.httpMu.Lock()
	srv := s.httpServer
	done := s.httpDone
	s.httpServer = nil
	s.httpListener = nil
	s.httpDone = nil
	s.httpRunning = false
	s.httpPort = 0
	s.httpMu.Unlock()
	shutdownHTTPServer(srv, done)
}

func (s *fileServer) httpsInfo() (running bool, port int) {
	s.httpMu.Lock()
	defer s.httpMu.Unlock()
	return s.httpRunning, s.httpPort
}

func (s *fileServer) httpListenAddr() string {
	return fmt.Sprintf(":%d", s.filePortOrDefault())
}

// ---------- Оркестрация трёх служб ----------

func (s *fileServer) startAllServices() []error {
	var errs []error
	if !s.externalHTTP {
		if running, _ := s.httpsInfo(); !running {
			if err := s.restartHTTPServer(s.httpListenAddr()); err != nil {
				errs = append(errs, fmt.Errorf("FileServer: %w", err))
			}
		}
	}
	errs = append(errs, s.supervisor().StartAll()...)
	return errs
}

func (s *fileServer) stopAllServices() {
	s.supervisor().StopAll()
	if !s.externalHTTP {
		s.stopHTTPServer()
	}
}

func (s *fileServer) restartAllServices() []error {
	s.supervisor().StopAll()
	var errs []error
	if !s.externalHTTP {
		if err := s.restartHTTPServer(s.httpListenAddr()); err != nil {
			errs = append(errs, fmt.Errorf("FileServer: %w", err))
		}
	}
	errs = append(errs, s.supervisor().StartAll()...)
	return errs
}

func (s *fileServer) reloadService(key string) error {
	return s.supervisor().Reload(key)
}

// formatStatus выводит состояние FileServer, Mumble и MediaMTX.
func (s *fileServer) formatStatus() string {
	var b strings.Builder

	fmt.Fprintf(&b, "Bunker Server: %s\n", displayServerVersion(ServerVersion))
	httpRunning, httpPort := s.httpsInfo()
	filePort := httpPort
	if filePort == 0 {
		filePort = s.filePortOrDefault()
	}
	if httpRunning {
		fmt.Fprintf(&b, "FileServer: запущен | PID: %d | порт: %d\n", os.Getpid(), filePort)
	} else {
		fmt.Fprintf(&b, "FileServer: остановлен | PID: — | порт: %d\n", filePort)
	}

	s.cfgMu.Lock()
	mumblePort := s.mumblePortOrDefault()
	mtxPort := s.mtxPortOrDefault()
	s.cfgMu.Unlock()

	sup := s.supervisor()
	for _, key := range supervisorServiceKeys {
		st := sup.Status(key)
		port := mumblePort
		if key == "mediamtx" {
			port = mtxPort
		}
		if st.Running {
			fmt.Fprintf(&b, "%s: запущен | PID: %d | порт: %d\n", st.Name, st.PID, port)
		} else {
			fmt.Fprintf(&b, "%s: остановлен | PID: — | порт: %d\n", st.Name, port)
		}
	}
	for _, line := range s.channelCleanupStatusLines() {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}
