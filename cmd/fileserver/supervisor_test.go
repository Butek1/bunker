package main

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type launchedProcess struct {
	Key    string
	Exe    string
	Args   []string
	Dir    string
	Handle *fakeProcessHandle
}

type fakeLauncher struct {
	mu       sync.Mutex
	nextPID  int
	launches []launchedProcess
}

func (f *fakeLauncher) launch(key, exe string, args []string, dir string) (processHandle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextPID++
	h := &fakeProcessHandle{pid: 1000 + f.nextPID, exit: make(chan struct{})}
	f.launches = append(f.launches, launchedProcess{
		Key:    key,
		Exe:    exe,
		Args:   append([]string(nil), args...),
		Dir:    dir,
		Handle: h,
	})
	return h, nil
}

func (f *fakeLauncher) snapshot() []launchedProcess {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]launchedProcess, len(f.launches))
	copy(out, f.launches)
	return out
}

func (f *fakeLauncher) countKey(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, lp := range f.launches {
		if lp.Key == key {
			n++
		}
	}
	return n
}

func (f *fakeLauncher) lastHandle(key string) *fakeProcessHandle {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.launches) - 1; i >= 0; i-- {
		if f.launches[i].Key == key {
			return f.launches[i].Handle
		}
	}
	return nil
}

type fakeProcessHandle struct {
	pid  int
	exit chan struct{}
	once sync.Once
	mu   sync.Mutex
	err  error
}

func (h *fakeProcessHandle) PID() int { return h.pid }

func (h *fakeProcessHandle) Wait() error {
	<-h.exit
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.err
}

func (h *fakeProcessHandle) Kill() error {
	h.finish(errors.New("killed"))
	return nil
}

func (h *fakeProcessHandle) crash(err error) {
	h.finish(err)
}

func (h *fakeProcessHandle) finish(err error) {
	h.once.Do(func() {
		h.mu.Lock()
		h.err = err
		h.mu.Unlock()
		close(h.exit)
	})
}

func (h *fakeProcessHandle) done() bool {
	select {
	case <-h.exit:
		return true
	default:
		return false
	}
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen free port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func freeTCPPorts(t *testing.T, n int) []int {
	t.Helper()
	ports := make([]int, 0, n)
	seen := make(map[int]bool)
	for len(ports) < n {
		p := freeTCPPort(t)
		if seen[p] {
			continue
		}
		seen[p] = true
		ports = append(ports, p)
	}
	return ports
}

func newServiceTestServer(t *testing.T) (*fileServer, string, *fakeLauncher) {
	t.Helper()
	dir := t.TempDir()
	uploads := filepath.Join(dir, "uploads")
	if err := os.MkdirAll(uploads, 0o755); err != nil {
		t.Fatalf("mkdir uploads: %v", err)
	}
	mumbleDir := filepath.Join(dir, "Mumble", "server")
	if err := os.MkdirAll(mumbleDir, 0o755); err != nil {
		t.Fatalf("mkdir mumble dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mumbleDir, "mumble-server.ini"),
		[]byte("# Mumble\nport=64738\nserverpassword=oldpass\n"), 0o644); err != nil {
		t.Fatalf("write mumble-server.ini: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mumbleDir, "mumble-server.exe"), []byte("fake"), 0o644); err != nil {
		t.Fatalf("write mumble-server.exe: %v", err)
	}
	mtxDir := filepath.Join(dir, "mediamtx_v1.22.0")
	if err := os.MkdirAll(mtxDir, 0o755); err != nil {
		t.Fatalf("mkdir mediamtx dir: %v", err)
	}
	mtx := "rtspAddress: :8554\n\nauthInternalUsers:\n  - user: any\n    pass:\n    permissions:\n      - action: publish\n\npaths:\n  all_others:\n"
	if err := os.WriteFile(filepath.Join(mtxDir, "mediamtx.yml"), []byte(mtx), 0o644); err != nil {
		t.Fatalf("write mediamtx.yml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mtxDir, "mediamtx.exe"), []byte("fake"), 0o644); err != nil {
		t.Fatalf("write mediamtx.exe: %v", err)
	}

	launcher := &fakeLauncher{}
	srv := &fileServer{
		uploadsDir:       uploads,
		baseDir:          dir,
		ttl:              time.Hour,
		configPath:       filepath.Join(dir, "fileserver.json"),
		mumblePort:       defaultMumblePort,
		mtxPort:          defaultMTXPort,
		filePort:         defaultFilePort,
		autoStartServers: true,
		procLauncher:     launcher.launch,
		procRestartDelay: 25 * time.Millisecond,
		users:            make(map[string]*serverUser),
		invites:          make(map[string]*serverInvite),
		files:            make(map[string]*FileMeta),
		seeds:            make(map[string]map[string]time.Time),
		seedOwners:       make(map[string]map[string]string),
		watchParties:     make(map[string]*wpState),
	}
	t.Cleanup(func() {
		srv.stopAllServices()
	})
	return srv, dir, launcher
}

func insecureHTTPSClient() *http.Client {
	return &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}
}

func httpsStatusCode(t *testing.T, port int) (int, error) {
	t.Helper()
	client := insecureHTTPSClient()
	resp, err := client.Get(fmt.Sprintf("https://127.0.0.1:%d/", port))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

func waitForCondition(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("условие не выполнилось за %s", timeout)
}

func TestSetupWizardConfiguresAllServicesAndPrintsInvite(t *testing.T) {
	srv, dir, launcher := newServiceTestServer(t)
	srv.users["alice"] = &serverUser{Token: "usr_alice", MTXPass: "mtxpass1"}
	// Токен намеренно пустой — мастер должен сгенерировать его сам.
	srv.token = ""
	filePort := freeTCPPort(t)

	type supwCall struct {
		exe  string
		args []string
		dir  string
	}
	var supwCalls []supwCall
	srv.commandRunner = func(exe string, args []string, dir string) ([]byte, error) {
		supwCalls = append(supwCalls, supwCall{exe: exe, args: append([]string(nil), args...), dir: dir})
		return nil, nil
	}

	input := fmt.Sprintf("203.0.113.10\n64739\n18554\n%d\nSecretPass42\nSuperAdmin42\n512\n", filePort)
	var out bytes.Buffer
	srv.executeConsoleCommandWithInput("setup", &out, strings.NewReader(input))
	text := out.String()
	if !strings.Contains(text, "Сервер готов") {
		t.Fatalf("нет итогового блока setup: %s", text)
	}
	if !strings.Contains(text, "Пароль Mumble: SecretPass42") {
		t.Fatalf("пароль Mumble не выведен: %s", text)
	}
	if len(supwCalls) != 1 {
		t.Fatalf("ожидался один вызов -supw, получено %d: %+v", len(supwCalls), supwCalls)
	}
	call := supwCalls[0]
	if filepath.Base(call.exe) != "mumble-server.exe" {
		t.Fatalf("неверный бинарник для -supw: %q", call.exe)
	}
	joined := strings.Join(call.args, " ")
	if !strings.Contains(joined, "-ini ") || !strings.Contains(joined, "-supw SuperAdmin42") {
		t.Fatalf("неверные аргументы -supw: %v", call.args)
	}
	rawCfg, _ := os.ReadFile(filepath.Join(dir, "fileserver.json"))
	if strings.Contains(string(rawCfg), "SuperAdmin42") || strings.Contains(string(rawCfg), "superuser") {
		t.Fatalf("пароль SuperUser сохранился в fileserver.json: %s", rawCfg)
	}

	cfg := loadServerConfig(filepath.Join(dir, "fileserver.json"))
	if cfg.Token == "" {
		t.Fatalf("мастер-токен не сгенерирован")
	}
	if cfg.PublicIP != "203.0.113.10" || cfg.MumblePort != 64739 || cfg.MTXPort != 18554 || cfg.FilePort != filePort {
		t.Fatalf("настройки setup не сохранены: %+v", cfg)
	}
	if cfg.MumblePass != "SecretPass42" || cfg.MaxStorageMB != 512 {
		t.Fatalf("пароль/лимит setup не сохранены: %+v", cfg)
	}
	if !cfg.AutoStartServers {
		t.Fatalf("setup должен включать auto_start_servers: %+v", cfg)
	}

	murmurData, _ := os.ReadFile(filepath.Join(dir, "Mumble", "server", "mumble-server.ini"))
	if !strings.Contains(string(murmurData), "port=64739") ||
		!strings.Contains(string(murmurData), "serverpassword=SecretPass42") {
		t.Fatalf("mumble-server.ini не обновлён: %s", murmurData)
	}
	mtxData, _ := os.ReadFile(filepath.Join(dir, "mediamtx_v1.22.0", "mediamtx.yml"))
	if !strings.Contains(string(mtxData), "rtspAddress: :18554") ||
		!strings.Contains(string(mtxData), "user: alice") ||
		!strings.Contains(string(mtxData), "pass: mtxpass1") {
		t.Fatalf("mediamtx.yml не обновлён: %s", mtxData)
	}

	launches := launcher.snapshot()
	if len(launches) != 2 {
		t.Fatalf("ожидался запуск Mumble и MediaMTX, получено %d: %+v", len(launches), launches)
	}
	byKey := make(map[string]launchedProcess, len(launches))
	for _, lp := range launches {
		byKey[lp.Key] = lp
	}
	mumble := byKey["mumble"]
	if filepath.Base(mumble.Exe) != "mumble-server.exe" ||
		!strings.HasSuffix(filepath.ToSlash(mumble.Dir), "Mumble/server") ||
		strings.Join(mumble.Args, " ") != "-ini mumble-server.ini" {
		t.Fatalf("неверный запуск Mumble: %+v", mumble)
	}
	mtx := byKey["mediamtx"]
	if filepath.Base(mtx.Exe) != "mediamtx.exe" ||
		!strings.HasSuffix(filepath.ToSlash(mtx.Dir), "mediamtx_v1.22.0") ||
		strings.Join(mtx.Args, " ") != "mediamtx.yml" {
		t.Fatalf("неверный запуск MediaMTX: %+v", mtx)
	}

	link := "md://203.0.113.10:64739:18554:" + fmt.Sprintf("%d/", filePort)
	idx := strings.Index(text, link)
	if idx < 0 {
		t.Fatalf("в выводе нет инвайт-ссылки %q: %s", link, text)
	}
	rest := text[idx+len(link):]
	code := strings.Fields(rest)[0]
	if !strings.HasPrefix(code, "INV-") {
		t.Fatalf("некорректный код инвайта в выводе: %q", code)
	}
	inv := cfg.Invites[code]
	if inv == nil || inv.UsesLeft != 5 {
		t.Fatalf("первый инвайт на 5 активаций не сохранён: %+v", cfg.Invites)
	}

	if running, port := srv.httpsInfo(); !running || port != filePort {
		t.Fatalf("HTTPS-слушатель не поднят на %d: running=%v port=%d", filePort, running, port)
	}
	status, err := httpsStatusCode(t, filePort)
	if err != nil || status != http.StatusUnauthorized {
		t.Fatalf("HTTPS на %d не отвечает: status=%d err=%v", filePort, status, err)
	}
}

func TestSetupWizardDefaultsAndEmptyPasswords(t *testing.T) {
	srv, dir, _ := newServiceTestServer(t)
	filePort := freeTCPPort(t)
	srv.filePort = filePort
	srv.token = ""
	runnerCalled := false
	srv.commandRunner = func(exe string, args []string, dir string) ([]byte, error) {
		runnerCalled = true
		return nil, nil
	}

	// IP задан, порты, пароли и лимит — по Enter (значения по умолчанию).
	input := "198.51.100.7\n" + strings.Repeat("\n", 6)
	var out bytes.Buffer
	srv.executeConsoleCommandWithInput("setup", &out, strings.NewReader(input))

	cfg := loadServerConfig(filepath.Join(dir, "fileserver.json"))
	if cfg.Token == "" || len(cfg.Token) < 32 {
		t.Fatalf("токен не сгенерирован автоматически: %q", cfg.Token)
	}
	if cfg.PublicIP != "198.51.100.7" ||
		cfg.MumblePort != defaultMumblePort ||
		cfg.MTXPort != defaultMTXPort ||
		cfg.FilePort != filePort {
		t.Fatalf("значения по умолчанию не применены: %+v", cfg)
	}
	if cfg.MumblePass != "" {
		t.Fatalf("пустой ввод должен оставлять Mumble без пароля, получен %q", cfg.MumblePass)
	}
	if cfg.MaxStorageMB != 0 {
		t.Fatalf("лимит по умолчанию должен быть 0: %d", cfg.MaxStorageMB)
	}
	if runnerCalled {
		t.Fatal("-supw не должен вызываться без пароля SuperUser")
	}
}

func TestStartAllStopAllRestartAndStatus(t *testing.T) {
	srv, _, launcher := newServiceTestServer(t)
	srv.token = "test-token"
	srv.filePort = freeTCPPort(t)

	out := consoleRun(srv, "startall")
	if !strings.Contains(out, "запущены") {
		t.Fatalf("startall output: %s", out)
	}
	if len(launcher.snapshot()) != 2 {
		t.Fatalf("startall должен запустить 2 процесса: %+v", launcher.snapshot())
	}
	statusOut := consoleRun(srv, "status")
	for _, want := range []string{"FileServer: запущен", "Mumble: запущен", "MediaMTX: запущен", fmt.Sprintf("PID: %d", os.Getpid())} {
		if !strings.Contains(statusOut, want) {
			t.Fatalf("status не содержит %q: %s", want, statusOut)
		}
	}
	for _, h := range []*fakeProcessHandle{launcher.lastHandle("mumble"), launcher.lastHandle("mediamtx")} {
		if !strings.Contains(statusOut, fmt.Sprintf("PID: %d", h.pid)) {
			t.Fatalf("status не содержит PID %d: %s", h.pid, statusOut)
		}
	}
	if status, err := httpsStatusCode(t, srv.filePort); err != nil || status != http.StatusUnauthorized {
		t.Fatalf("FileServer HTTPS не запущен: status=%d err=%v", status, err)
	}

	oldMumble := launcher.lastHandle("mumble")
	oldMTX := launcher.lastHandle("mediamtx")
	out = consoleRun(srv, "restart")
	if !strings.Contains(out, "перезапущены") {
		t.Fatalf("restart output: %s", out)
	}
	if len(launcher.snapshot()) != 4 {
		t.Fatalf("restart должен перезапустить оба процесса, всего запусков %d", len(launcher.snapshot()))
	}
	if !oldMumble.done() || !oldMTX.done() {
		t.Fatalf("старые процессы должны быть остановлены")
	}
	newMumble := launcher.lastHandle("mumble")
	if newMumble == nil || newMumble.pid == oldMumble.pid {
		t.Fatalf("Mumble не перезапустился: old=%d new=%+v", oldMumble.pid, newMumble)
	}

	out = consoleRun(srv, "stopall")
	if !strings.Contains(out, "остановлены") {
		t.Fatalf("stopall output: %s", out)
	}
	if !newMumble.done() {
		t.Fatalf("Mumble не остановлен после stopall")
	}
	statusOut = consoleRun(srv, "status")
	if strings.Contains(statusOut, "запущен |") {
		t.Fatalf("после stopall все службы должны быть остановлены: %s", statusOut)
	}
	if _, err := httpsStatusCode(t, srv.filePort); err == nil {
		t.Fatalf("HTTPS-слушатель должен быть остановлен после stopall")
	}

	out = consoleRun(srv, "startall")
	if !strings.Contains(out, "запущены") {
		t.Fatalf("повторный startall output: %s", out)
	}
	if len(launcher.snapshot()) != 6 {
		t.Fatalf("после повторного startall ожидалось 6 запусков, получено %d", len(launcher.snapshot()))
	}
}

func TestHotRestartHTTPSListenerOnSetPorts(t *testing.T) {
	srv, dir, launcher := newServiceTestServer(t)
	srv.token = "test-token"
	ports := freeTCPPorts(t, 2)
	oldPort, newPort := ports[0], ports[1]
	srv.filePort = oldPort

	if err := srv.restartHTTPServer(fmt.Sprintf(":%d", oldPort)); err != nil {
		t.Fatalf("старт HTTPS на %d: %v", oldPort, err)
	}
	if status, err := httpsStatusCode(t, oldPort); err != nil || status != http.StatusUnauthorized {
		t.Fatalf("старый слушатель не работает: status=%d err=%v", status, err)
	}

	out := consoleRun(srv, fmt.Sprintf("setports 64740 18555 %d", newPort))
	if !strings.Contains(out, "Службы перезапущены") {
		t.Fatalf("setports не перезапустил службы: %s", out)
	}
	cfg := loadServerConfig(filepath.Join(dir, "fileserver.json"))
	if cfg.FilePort != newPort || cfg.MumblePort != 64740 || cfg.MTXPort != 18555 {
		t.Fatalf("новые порты не сохранены: %+v", cfg)
	}
	if running, port := srv.httpsInfo(); !running || port != newPort {
		t.Fatalf("слушатель не переключился на %d: running=%v port=%d", newPort, running, port)
	}
	if status, err := httpsStatusCode(t, newPort); err != nil || status != http.StatusUnauthorized {
		t.Fatalf("новый HTTPS-слушатель не отвечает на %d: status=%d err=%v", newPort, status, err)
	}
	if _, err := httpsStatusCode(t, oldPort); err == nil {
		t.Fatalf("старый HTTPS-порт %d должен быть закрыт", oldPort)
	}
	if len(launcher.snapshot()) != 2 {
		t.Fatalf("setports должен перезапустить Mumble и MediaMTX, запусков %d", len(launcher.snapshot()))
	}
	statusOut := consoleRun(srv, "status")
	if !strings.Contains(statusOut, fmt.Sprintf("FileServer: запущен | PID: %d | порт: %d", os.Getpid(), newPort)) ||
		!strings.Contains(statusOut, "порт: 64740") || !strings.Contains(statusOut, "порт: 18555") {
		t.Fatalf("status показывает неверные порты: %s", statusOut)
	}
}

func TestSupervisorWatchdogRestartsCrashedProcess(t *testing.T) {
	srv, _, launcher := newServiceTestServer(t)
	srv.token = "test-token"
	srv.externalHTTP = true

	if errs := srv.startAllServices(); len(errs) > 0 {
		t.Fatalf("startall errors: %v", errs)
	}
	if launcher.countKey("mumble") != 1 {
		t.Fatalf("Mumble не запущен: %+v", launcher.snapshot())
	}
	first := launcher.lastHandle("mumble")
	first.crash(errors.New("crash for test"))

	waitForCondition(t, 2*time.Second, func() bool {
		return launcher.countKey("mumble") == 2
	})
	second := launcher.lastHandle("mumble")
	if second == nil || second.pid == first.pid {
		t.Fatalf("watchdog не перезапустил Mumble: first=%d second=%+v", first.pid, second)
	}
	status := srv.supervisor().Status("mumble")
	if !status.Running || status.PID != second.pid {
		t.Fatalf("статус Mumble после перезапуска: %+v", status)
	}
}
