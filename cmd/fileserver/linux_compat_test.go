package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConsoleMumblePassAndSupw(t *testing.T) {
	srv, dir, launcher := newServiceTestServer(t)
	srv.externalHTTP = true
	if errs := srv.startAllServices(); len(errs) > 0 {
		t.Fatalf("startAllServices: %v", errs)
	}

	out := consoleRun(srv, "mumblepass NewMumblePass")
	if !strings.Contains(out, "сохранён") {
		t.Fatalf("mumblepass output: %s", out)
	}
	cfg := loadServerConfig(filepath.Join(dir, "fileserver.json"))
	if cfg.MumblePass != "NewMumblePass" {
		t.Fatalf("mumble_pass не сохранён: %+v", cfg)
	}
	iniPath := filepath.Join(dir, "Mumble", "server", "mumble-server.ini")
	ini, _ := os.ReadFile(iniPath)
	if !strings.Contains(string(ini), "serverpassword=NewMumblePass") {
		t.Fatalf("serverpassword не обновлён: %s", ini)
	}
	if launcher.countKey("mumble") != 2 || launcher.countKey("mediamtx") != 1 {
		t.Fatalf("mumblepass должен перезапустить только Mumble: mumble=%d mediamtx=%d",
			launcher.countKey("mumble"), launcher.countKey("mediamtx"))
	}

	out = consoleRun(srv, "mumblepass clear")
	if !strings.Contains(out, "отключён") {
		t.Fatalf("mumblepass clear output: %s", out)
	}
	cfg = loadServerConfig(filepath.Join(dir, "fileserver.json"))
	if cfg.MumblePass != "" {
		t.Fatalf("mumble_pass не очищен: %+v", cfg)
	}
	ini, _ = os.ReadFile(iniPath)
	if strings.Contains(string(ini), "NewMumblePass") {
		t.Fatalf("старый пароль остался в ini: %s", ini)
	}
	if launcher.countKey("mumble") != 3 {
		t.Fatalf("mumblepass clear не перезапустил Mumble: %d", launcher.countKey("mumble"))
	}

	var supwArgs []string
	srv.commandRunner = func(exe string, args []string, dir string) ([]byte, error) {
		supwArgs = append([]string(nil), args...)
		return nil, nil
	}
	out = consoleRun(srv, "supw RootSecret99")
	if !strings.Contains(out, "Пароль SuperUser установлен") {
		t.Fatalf("supw output: %s", out)
	}
	if len(supwArgs) == 0 || !strings.Contains(strings.Join(supwArgs, " "), "-supw RootSecret99") {
		t.Fatalf("неверные аргументы supw: %v", supwArgs)
	}
	if strings.Contains(strings.Join(supwArgs, " "), "-fg") {
		t.Fatalf("supw не должен получать -fg: %v", supwArgs)
	}
	if launcher.countKey("mumble") != 4 || launcher.countKey("mediamtx") != 1 {
		t.Fatalf("supw должен перезапустить только Mumble: mumble=%d mediamtx=%d",
			launcher.countKey("mumble"), launcher.countKey("mediamtx"))
	}
	rawCfg, _ := os.ReadFile(filepath.Join(dir, "fileserver.json"))
	if strings.Contains(string(rawCfg), "RootSecret99") {
		t.Fatalf("пароль SuperUser попал в fileserver.json: %s", rawCfg)
	}
}

func TestEnsureDefaultMurmurIni(t *testing.T) {
	dir := t.TempDir()
	srv := &fileServer{baseDir: dir}
	path, created, err := srv.ensureDefaultMurmurIni("DefaultPass77")
	if err != nil {
		t.Fatalf("ensureDefaultMurmurIni: %v", err)
	}
	if !created || path == "" {
		t.Fatalf("ожидалось создание ini: path=%q created=%v", path, created)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read ini: %v", err)
	}
	content := string(raw)
	for _, want := range []string{
		"port=10010",
		"users=50",
		"allowchannellistener=false",
		"autobanAttempts=25",
		"autobanTimeframe=60",
		"autobanTime=60",
		"bandwidth=40000",
		"serverpassword=DefaultPass77",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("в сгенерированном ini нет %q: %s", want, content)
		}
	}
	path2, created2, err := srv.ensureDefaultMurmurIni("OtherPass")
	if err != nil || created2 || path2 != path {
		t.Fatalf("повторный вызов не должен перезаписывать ini: path=%q created=%v err=%v", path2, created2, err)
	}
	raw2, _ := os.ReadFile(path)
	if string(raw2) != content {
		t.Fatalf("существующий ini был изменён: %s", raw2)
	}
}

func TestResolveLinuxServiceSpecs(t *testing.T) {
	dir := t.TempDir()
	mumbleDir := filepath.Join(dir, "mumble")
	mtxDir := filepath.Join(dir, "mediaMTX")
	if err := os.MkdirAll(mumbleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(mtxDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mumbleExe := filepath.Join(mumbleDir, "mumble-server")
	mumbleIni := filepath.Join(mumbleDir, "mumble-server.ini")
	mtxExe := filepath.Join(mtxDir, "mediamtx")
	mtxYml := filepath.Join(mtxDir, "mediamtx.yml")
	for _, f := range []string{mumbleExe, mumbleIni, mtxExe, mtxYml} {
		if err := os.WriteFile(f, []byte("test"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	noLookPath := func(name string) (string, error) {
		t.Fatalf("LookPath не должен вызываться при локальном бинарнике: %s", name)
		return "", os.ErrNotExist
	}
	spec, err := resolveMumbleSpecForOS("linux", dir, noLookPath)
	if err != nil {
		t.Fatalf("resolveMumbleSpecForOS: %v", err)
	}
	if spec.exe != mumbleExe || spec.dir != mumbleDir ||
		strings.Join(spec.args, " ") != "-ini "+mumbleIni+" -fg" {
		t.Fatalf("неверный spec Mumble для Linux: %+v", spec)
	}
	mtxSpec, err := resolveMediaMTXSpecForOS("linux", dir, noLookPath)
	if err != nil {
		t.Fatalf("resolveMediaMTXSpecForOS: %v", err)
	}
	if mtxSpec.exe != mtxExe || mtxSpec.dir != mtxDir ||
		strings.Join(mtxSpec.args, " ") != mtxYml {
		t.Fatalf("неверный spec MediaMTX для Linux: %+v", mtxSpec)
	}

	// Поиск через PATH, если локальных бинарников нет.
	dir2 := t.TempDir()
	ini2 := filepath.Join(dir2, "mumble-server.ini")
	if err := os.WriteFile(ini2, []byte("port=10010\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	lookMumble := func(name string) (string, error) {
		if name == "mumble-server" {
			return "/usr/bin/mumble-server", nil
		}
		return "", os.ErrNotExist
	}
	spec, err = resolveMumbleSpecForOS("linux", dir2, lookMumble)
	if err != nil {
		t.Fatalf("resolve Mumble из PATH: %v", err)
	}
	if spec.exe != "/usr/bin/mumble-server" || spec.dir != dir2 ||
		strings.Join(spec.args, " ") != "-ini "+ini2+" -fg" {
		t.Fatalf("неверный spec Mumble из PATH: %+v", spec)
	}
	lookMTX := func(name string) (string, error) {
		if name == "mediamtx" {
			return "/usr/bin/mediamtx", nil
		}
		return "", os.ErrNotExist
	}
	mtxSpec, err = resolveMediaMTXSpecForOS("linux", dir2, lookMTX)
	if err != nil {
		t.Fatalf("resolve MediaMTX из PATH: %v", err)
	}
	if mtxSpec.exe != "/usr/bin/mediamtx" || mtxSpec.dir != dir2 {
		t.Fatalf("неверный spec MediaMTX из PATH: %+v", mtxSpec)
	}
}

func TestServerNeedsInitialSetup(t *testing.T) {
	if !serverNeedsInitialSetup(false, serverConfig{}) {
		t.Fatal("без fileserver.json нужен мастер настройки")
	}
	if !serverNeedsInitialSetup(true, serverConfig{Users: map[string]*serverUser{}, Invites: map[string]*serverInvite{}}) {
		t.Fatal("пустой конфиг без IP/пользователей/инвайтов должен запускать мастер")
	}
	if serverNeedsInitialSetup(true, serverConfig{PublicIP: "203.0.113.5"}) {
		t.Fatal("настроенный сервер с IP не должен запускать мастер")
	}
	if serverNeedsInitialSetup(true, serverConfig{Users: map[string]*serverUser{"u": {}}}) {
		t.Fatal("сервер с пользователями не должен запускать мастер")
	}
}
