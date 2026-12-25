package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const registerTestMasterToken = "master-test-token"

func newRegisterTestServer(t *testing.T) (*fileServer, *httptest.Server, string) {
	t.Helper()
	return newRegisterTestServerAt(t, filepath.Join("murmur.ini"), filepath.Join("mediamtx.yml"))
}

func newRegisterTestServerAt(t *testing.T, murmurRel, mtxRel string) (*fileServer, *httptest.Server, string) {
	t.Helper()
	dir := t.TempDir()
	uploads := filepath.Join(dir, "uploads")
	if err := os.MkdirAll(uploads, 0o755); err != nil {
		t.Fatalf("mkdir uploads: %v", err)
	}
	murmurPath := filepath.Join(dir, murmurRel)
	if err := os.MkdirAll(filepath.Dir(murmurPath), 0o755); err != nil {
		t.Fatalf("mkdir murmur dir: %v", err)
	}
	if err := os.WriteFile(murmurPath, []byte("# murmur\nport=64738\nserverpassword=oldpass\n"), 0o644); err != nil {
		t.Fatalf("write %s: %v", murmurPath, err)
	}
	mtxPath := filepath.Join(dir, mtxRel)
	if err := os.MkdirAll(filepath.Dir(mtxPath), 0o755); err != nil {
		t.Fatalf("mkdir mediamtx dir: %v", err)
	}
	mtx := "rtspAddress: :8554\n\nauthInternalUsers:\n  - user: any\n    pass:\n    permissions:\n      - action: publish\n\npaths:\n  all_others:\n"
	if err := os.WriteFile(mtxPath, []byte(mtx), 0o644); err != nil {
		t.Fatalf("write %s: %v", mtxPath, err)
	}
	srv := &fileServer{
		token:        registerTestMasterToken,
		uploadsDir:   uploads,
		baseDir:      dir,
		ttl:          time.Hour,
		configPath:   filepath.Join(dir, "fileserver.json"),
		externalHTTP: true,
		mumblePort:   defaultMumblePort,
		mtxPort:      defaultMTXPort,
		filePort:     defaultFilePort,
		users:        make(map[string]*serverUser),
		invites:      make(map[string]*serverInvite),
		files:        make(map[string]*FileMeta),
		seeds:        make(map[string]map[string]time.Time),
		seedOwners:   make(map[string]map[string]string),
		watchParties: make(map[string]*wpState),
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return srv, ts, dir
}

func consoleRun(srv *fileServer, line string) string {
	var buf bytes.Buffer
	srv.executeConsoleCommand(line, &buf)
	return buf.String()
}

func postJSON(t *testing.T, client *http.Client, rawURL, token string, body any) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequest(http.MethodPost, rawURL, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("X-Auth-Token", token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", rawURL, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

func getWithToken(t *testing.T, client *http.Client, rawURL, token string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if token != "" {
		req.Header.Set("X-Auth-Token", token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", rawURL, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

func TestInviteConsoleFullLinkAndDelInvite(t *testing.T) {
	srv, _, dir := newRegisterTestServer(t)

	out := consoleRun(srv, "invite 3")
	linkRe := regexp.MustCompile(`md://[^\s]+`)
	link := linkRe.FindString(out)
	code := link[strings.LastIndex(link, "/")+1:]
	if code == "" || code == link {
		t.Fatalf("не удалось получить код инвайта: %q (output=%s)", link, out)
	}

	// Без publicIP ссылка в invites должна использовать 127.0.0.1 и порты по умолчанию.
	out = consoleRun(srv, "invites")
	wantLink := "md://127.0.0.1:64738:8554:8443/" + code
	if !strings.Contains(out, wantLink) || !strings.Contains(out, "осталось активаций: 3") || !strings.Contains(out, "создан:") {
		t.Fatalf("invites output без publicIP: %s", out)
	}

	// delinvite принимает код без учёта регистра и сохраняет fileserver.json.
	out = consoleRun(srv, "delinvite "+strings.ToLower(code))
	if !strings.Contains(out, "удалён") {
		t.Fatalf("delinvite output: %s", out)
	}
	cfg := loadServerConfig(filepath.Join(dir, "fileserver.json"))
	if _, ok := cfg.Invites[code]; ok {
		t.Fatalf("инвайт не удалён из fileserver.json: %+v", cfg.Invites)
	}
	if out = consoleRun(srv, "invites"); !strings.Contains(out, "Активных инвайтов нет") {
		t.Fatalf("invites после удаления: %s", out)
	}
	if out = consoleRun(srv, "delinvite "+code); !strings.Contains(out, "не найден") {
		t.Fatalf("повторный delinvite output: %s", out)
	}
	if out = consoleRun(srv, "help"); !strings.Contains(out, "delinvite") {
		t.Fatalf("в help нет описания delinvite: %s", out)
	}
}

func TestInviteConsolePortsAndRegisterFlow(t *testing.T) {
	srv, ts, dir := newRegisterTestServer(t)
	client := ts.Client()

	// setip сохраняет внешний IP в fileserver.json.
	out := consoleRun(srv, "setip 95.110.22.33")
	if !strings.Contains(out, "95.110.22.33") {
		t.Fatalf("setip output: %s", out)
	}
	cfg := loadServerConfig(filepath.Join(dir, "fileserver.json"))
	if cfg.PublicIP != "95.110.22.33" {
		t.Fatalf("public_ip не сохранён: %+v", cfg)
	}

	// setports обновляет файлы с .bak копиями.
	out = consoleRun(srv, "setports 64739 18554 9443")
	if !strings.Contains(out, "64739") || !strings.Contains(out, "18554") || !strings.Contains(out, "9443") {
		t.Fatalf("setports output: %s", out)
	}
	cfg = loadServerConfig(filepath.Join(dir, "fileserver.json"))
	if cfg.MumblePort != 64739 || cfg.MTXPort != 18554 || cfg.FilePort != 9443 {
		t.Fatalf("порты не сохранены: %+v", cfg)
	}
	murmur, _ := os.ReadFile(filepath.Join(dir, "murmur.ini"))
	if !strings.Contains(string(murmur), "port=64739") {
		t.Fatalf("murmur.ini не обновлён: %s", murmur)
	}
	if bak, err := os.ReadFile(filepath.Join(dir, "murmur.ini.bak")); err != nil || !strings.Contains(string(bak), "port=64738") {
		t.Fatalf("murmur.ini.bak не создан: %v %s", err, bak)
	}
	mtxData, _ := os.ReadFile(filepath.Join(dir, "mediamtx.yml"))
	if !strings.Contains(string(mtxData), "rtspAddress: :18554") {
		t.Fatalf("mediamtx.yml порт не обновлён: %s", mtxData)
	}
	if bak, err := os.ReadFile(filepath.Join(dir, "mediamtx.yml.bak")); err != nil || !strings.Contains(string(bak), "rtspAddress: :8554") {
		t.Fatalf("mediamtx.yml.bak не создан: %v %s", err, bak)
	}

	// invite 2 создаёт ссылку с 2 активациями и сохраняет её.
	out = consoleRun(srv, "invite 2")
	linkRe := regexp.MustCompile(`md://[^\s]+`)
	link := linkRe.FindString(out)
	if !strings.HasPrefix(link, "md://95.110.22.33:64739:18554:9443/INV-") {
		t.Fatalf("некорректная инвайт-ссылка: %q (output=%s)", link, out)
	}
	code := link[strings.LastIndex(link, "/")+1:]
	cfg = loadServerConfig(filepath.Join(dir, "fileserver.json"))
	if inv := cfg.Invites[code]; inv == nil || inv.UsesLeft != 2 {
		t.Fatalf("инвайт не сохранён: %+v", cfg.Invites)
	}
	out = consoleRun(srv, "invites")
	wantLink := "md://95.110.22.33:64739:18554:9443/" + code
	if !strings.Contains(out, wantLink) || !strings.Contains(out, "осталось активаций: 2") {
		t.Fatalf("invites output: %s", out)
	}

	// Новая регистрация: выдаются персональный токен, пароль MediaMTX и порты.
	status, data := postJSON(t, client, ts.URL+"/api/register", "", registerRequest{
		Nick:       "alice",
		CertFP:     "cert-alice",
		InviteCode: code,
	})
	if status != http.StatusOK {
		t.Fatalf("register alice status %d: %s", status, data)
	}
	var resp registerResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		t.Fatalf("decode register: %v (%s)", err, data)
	}
	if !strings.HasPrefix(resp.Token, "usr_") || resp.MTXAuth == "" || !strings.HasPrefix(resp.MTXAuth, "alice:") {
		t.Fatalf("некорректный ответ регистрации: %+v", resp)
	}
	if resp.MTXPort != 18554 || resp.FilePort != 9443 || resp.MumblePort != 64739 {
		t.Fatalf("некорректные порты в ответе: %+v", resp)
	}
	aliceToken := resp.Token
	cfg = loadServerConfig(filepath.Join(dir, "fileserver.json"))
	if u := cfg.Users["alice"]; u == nil || u.Token != aliceToken || u.CertFP != "cert-alice" || u.MTXPass == "" {
		t.Fatalf("alice не сохранена: %+v", cfg.Users)
	}
	if inv := cfg.Invites[code]; inv == nil || inv.UsesLeft != 1 {
		t.Fatalf("активации инвайта не уменьшены: %+v", cfg.Invites)
	}
	mtxData, _ = os.ReadFile(filepath.Join(dir, "mediamtx.yml"))
	if !strings.Contains(string(mtxData), "user: alice") || !strings.Contains(string(mtxData), "pass: "+cfg.Users["alice"].MTXPass) {
		t.Fatalf("mediamtx.yml не синхронизирован: %s", mtxData)
	}

	// Повторная регистрация с тем же cert_fp возвращает тот же токен.
	status, data = postJSON(t, client, ts.URL+"/api/register", "", registerRequest{
		Nick:       "alice",
		CertFP:     "cert-alice",
		InviteCode: code,
	})
	if status != http.StatusOK {
		t.Fatalf("repeat register status %d: %s", status, data)
	}
	var repeat registerResponse
	_ = json.Unmarshal(data, &repeat)
	if repeat.Token != aliceToken {
		t.Fatalf("ожидался тот же токен: %q != %q", repeat.Token, aliceToken)
	}

	// Чужой cert_fp не может занять тот же ник.
	status, _ = postJSON(t, client, ts.URL+"/api/register", "", registerRequest{
		Nick:       "alice",
		CertFP:     "other-cert",
		InviteCode: code,
	})
	if status != http.StatusForbidden {
		t.Fatalf("при чужом cert_fp ожидался 403, получен %d", status)
	}

	// Второй друг активирует последнюю активацию — инвайт исчезает.
	status, data = postJSON(t, client, ts.URL+"/api/register", "", registerRequest{
		Nick:       "bob",
		CertFP:     "cert-bob",
		InviteCode: code,
	})
	if status != http.StatusOK {
		t.Fatalf("register bob status %d: %s", status, data)
	}
	var bobResp registerResponse
	_ = json.Unmarshal(data, &bobResp)
	cfg = loadServerConfig(filepath.Join(dir, "fileserver.json"))
	if _, exists := cfg.Invites[code]; exists {
		t.Fatalf("исчерпанный инвайт должен быть удалён: %+v", cfg.Invites)
	}

	// Исчерпанный инвайт больше не работает.
	status, _ = postJSON(t, client, ts.URL+"/api/register", "", registerRequest{
		Nick:       "charlie",
		CertFP:     "cert-charlie",
		InviteCode: code,
	})
	if status != http.StatusForbidden {
		t.Fatalf("исчерпанный инвайт должен давать 403, получен %d", status)
	}

	// Регистрация по мастер-токену разрешена.
	status, _ = postJSON(t, client, ts.URL+"/api/register", "", registerRequest{
		Nick:       "dave",
		CertFP:     "cert-dave",
		InviteCode: registerTestMasterToken,
	})
	if status != http.StatusOK {
		t.Fatalf("регистрация по мастер-токену не удалась: %d", status)
	}

	// Пользовательский токен работает для API, а /api/meta отдаёт P2PToken.
	status, data = postJSON(t, ts.Client(), ts.URL+"/api/upload?name=movie.mp4&channel=7&sender=alice", aliceToken, nil)
	if status != http.StatusOK {
		t.Fatalf("upload с токеном alice status %d: %s", status, data)
	}
	var meta FileMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		t.Fatalf("decode upload meta: %v", err)
	}
	status, data = getWithToken(t, client, ts.URL+"/api/meta/"+meta.ID, aliceToken)
	if status != http.StatusOK {
		t.Fatalf("meta status %d: %s", status, data)
	}
	var mr metaResponse
	if err := json.Unmarshal(data, &mr); err != nil {
		t.Fatalf("decode meta response: %v", err)
	}
	if mr.P2PToken == "" || mr.P2PToken != srv.p2pToken(meta.ID) || mr.P2PToken == registerTestMasterToken {
		t.Fatalf("некорректный P2PToken: %q", mr.P2PToken)
	}

	// Пользовательский вывод console users.
	out = consoleRun(srv, "users")
	if !strings.Contains(out, "alice") || !strings.Contains(out, aliceToken) ||
		!strings.Contains(out, cfg.Users["alice"].MTXPass) {
		t.Fatalf("users output: %s", out)
	}

	// Watch Party: alice создаёт, bob присоединяется.
	wpPath := "/api/wp/" + meta.ID
	status, data = postJSON(t, client, ts.URL+wpPath, aliceToken, wpRequest{Nick: "alice", Action: "create", Progress: 100})
	if status != http.StatusOK {
		t.Fatalf("wp create alice: %d %s", status, data)
	}
	status, data = postJSON(t, client, ts.URL+wpPath, bobResp.Token, wpRequest{Nick: "bob", Action: "join", Progress: 100})
	if status != http.StatusOK {
		t.Fatalf("wp join bob: %d %s", status, data)
	}

	// P2P announce alice.
	status, data = postJSON(t, client, ts.URL+"/api/announce", aliceToken, map[string]any{"id": meta.ID, "port": 34567})
	if status != http.StatusOK {
		t.Fatalf("announce alice: %d %s", status, data)
	}
	if seeds := srv.activeSeeds(meta.ID); len(seeds) != 1 || seeds[0] != "127.0.0.1:34567" {
		t.Fatalf("сид alice не добавлен: %v", seeds)
	}

	// deluser немедленно отзывает доступ, удаляет из Watch Party и P2P-сидов.
	out = consoleRun(srv, "deluser alice")
	if !strings.Contains(out, "удалён") {
		t.Fatalf("deluser output: %s", out)
	}
	cfg = loadServerConfig(filepath.Join(dir, "fileserver.json"))
	if _, exists := cfg.Users["alice"]; exists {
		t.Fatalf("alice осталась в fileserver.json: %+v", cfg.Users)
	}
	mtxData, _ = os.ReadFile(filepath.Join(dir, "mediamtx.yml"))
	if strings.Contains(string(mtxData), "user: alice") {
		t.Fatalf("alice осталась в mediamtx.yml: %s", mtxData)
	}
	status, _ = getWithToken(t, client, ts.URL+"/api/files?channel=7", aliceToken)
	if status != http.StatusUnauthorized {
		t.Fatalf("токен удалённого alice должен давать 401, получен %d", status)
	}
	if seeds := srv.activeSeeds(meta.ID); len(seeds) != 0 {
		t.Fatalf("сид alice не удалён: %v", seeds)
	}
	status, data = getWithToken(t, client, ts.URL+"/api/wp/"+meta.ID, bobResp.Token)
	if status != http.StatusOK {
		t.Fatalf("wp get bob: %d %s", status, data)
	}
	var snap wpSnapshot
	_ = json.Unmarshal(data, &snap)
	if !snap.Active || snap.Host != "bob" || snap.Members["alice"] != nil || snap.Members["bob"] == nil {
		t.Fatalf("alice не исключена из Watch Party: %+v", snap)
	}
}

func TestInviteWithIPAndUses(t *testing.T) {
	srv, _, dir := newRegisterTestServer(t)
	out := consoleRun(srv, "invite 203.0.113.7 3")
	linkRe := regexp.MustCompile(`md://[^\s]+`)
	link := linkRe.FindString(out)
	if !strings.HasPrefix(link, "md://203.0.113.7:64738:8554:8443/INV-") {
		t.Fatalf("invite с IP неверен: %q (output=%s)", link, out)
	}
	code := link[strings.LastIndex(link, "/")+1:]
	cfg := loadServerConfig(filepath.Join(dir, "fileserver.json"))
	if cfg.PublicIP != "203.0.113.7" {
		t.Fatalf("public_ip не обновлён invite: %+v", cfg)
	}
	if inv := cfg.Invites[code]; inv == nil || inv.UsesLeft != 3 {
		t.Fatalf("инвайт с 3 активациями не сохранён: %+v", cfg.Invites)
	}
}

func TestRegisterInvalidInviteAndSeedToken(t *testing.T) {
	_, ts, _ := newRegisterTestServer(t)
	client := ts.Client()
	status, _ := postJSON(t, client, ts.URL+"/api/register", "", registerRequest{
		Nick:       "eve",
		CertFP:     "cert-eve",
		InviteCode: "INV-NOPE",
	})
	if status != http.StatusForbidden {
		t.Fatalf("неверный инвайт должен давать 403, получен %d", status)
	}
	status, _ = postJSON(t, client, ts.URL+"/api/register", "", registerRequest{
		Nick:       "eve",
		CertFP:     "cert-eve",
		InviteCode: registerTestMasterToken,
	})
	if status != http.StatusOK {
		t.Fatalf("регистрация eve не удалась: %d", status)
	}
	// Проверяем, что /api/register не требует X-Auth-Token.
	status, _ = postJSON(t, client, ts.URL+"/api/register", "", registerRequest{})
	if status != http.StatusBadRequest {
		t.Fatalf("пустой ник должен давать 400, получен %d", status)
	}
}

func TestResolveListenAddrUsesSavedFilePort(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fileserver.json")
	if err := os.WriteFile(path, []byte(`{"token":"x","file_port":9443}`), 0o644); err != nil {
		t.Fatalf("write fileserver.json: %v", err)
	}
	cfg := loadServerConfig(path)
	if cfg.FilePort != 9443 {
		t.Fatalf("file_port не загружен: %+v", cfg)
	}
	if got := resolveListenAddr(":8443", false, cfg.FilePort); got != ":9443" {
		t.Fatalf("без флага -addr ожидался :9443, получен %q", got)
	}
	if got := resolveListenAddr(":9000", true, cfg.FilePort); got != ":9000" {
		t.Fatalf("явный флаг -addr должен иметь приоритет, получен %q", got)
	}
}

func TestSetMumblePassUpdatesMurmurAndRegisterResponse(t *testing.T) {
	srv, ts, dir := newRegisterTestServer(t)
	murmurPath := filepath.Join(dir, "murmur.ini")
	if err := os.WriteFile(murmurPath, []byte("# murmur\nport=64738\nserverpassword=oldpass\n"), 0o644); err != nil {
		t.Fatalf("write murmur.ini: %v", err)
	}

	out := consoleRun(srv, "setmumblepass NewSecret42")
	if !strings.Contains(out, "сохранён") || !strings.Contains(out, "murmur.ini обновлён") {
		t.Fatalf("setmumblepass output: %s", out)
	}
	cfg := loadServerConfig(filepath.Join(dir, "fileserver.json"))
	if cfg.MumblePass != "NewSecret42" {
		t.Fatalf("mumble_pass не сохранён: %+v", cfg)
	}
	murmur, _ := os.ReadFile(murmurPath)
	if !strings.Contains(string(murmur), "serverpassword=NewSecret42") || strings.Contains(string(murmur), "oldpass") {
		t.Fatalf("serverpassword не обновлён: %s", murmur)
	}
	if bak, err := os.ReadFile(murmurPath + ".bak"); err != nil || !strings.Contains(string(bak), "serverpassword=oldpass") {
		t.Fatalf("murmur.ini.bak не создан: %v %s", err, bak)
	}

	out = consoleRun(srv, "invite")
	code := regexp.MustCompile(`INV-[A-Z0-9]+`).FindString(out)
	if code == "" {
		t.Fatalf("инвайт не создан: %s", out)
	}
	status, data := postJSON(t, ts.Client(), ts.URL+"/api/register", "", registerRequest{
		Nick:       "friend",
		CertFP:     "cert-friend",
		InviteCode: code,
	})
	if status != http.StatusOK {
		t.Fatalf("register status %d: %s", status, data)
	}
	var resp registerResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		t.Fatalf("decode register: %v", err)
	}
	if resp.MumblePass != "NewSecret42" {
		t.Fatalf("mumble_pass не передан в ответе регистрации: %+v", resp)
	}

	out = consoleRun(srv, "setmumblepass off")
	if !strings.Contains(out, "отключён") {
		t.Fatalf("setmumblepass off output: %s", out)
	}
	cfg = loadServerConfig(filepath.Join(dir, "fileserver.json"))
	if cfg.MumblePass != "" {
		t.Fatalf("mumble_pass не очищен: %+v", cfg)
	}
	murmur, _ = os.ReadFile(murmurPath)
	if !strings.Contains(string(murmur), "serverpassword=\n") && !strings.HasSuffix(string(murmur), "serverpassword=") {
		t.Fatalf("serverpassword не очищен: %q", murmur)
	}
	if strings.Contains(string(murmur), "NewSecret42") {
		t.Fatalf("старый пароль остался в murmur.ini: %s", murmur)
	}
}

func TestNestedMumbleAndMediaMTXConfigPaths(t *testing.T) {
	murmurRel := filepath.Join("Mumble", "server", "mumble-server.ini")
	mtxRel := filepath.Join("mediamtx_v1.22.0", "mediamtx.yml")
	srv, ts, dir := newRegisterTestServerAt(t, murmurRel, mtxRel)
	murmurPath := filepath.Join(dir, murmurRel)
	mtxPath := filepath.Join(dir, mtxRel)

	if got := srv.findMurmurIniPath(); got != murmurPath {
		t.Fatalf("findMurmurIniPath вернул %q, ожидался %q", got, murmurPath)
	}
	if got := srv.findMediaMTXYmlPath(); got != mtxPath {
		t.Fatalf("findMediaMTXYmlPath вернул %q, ожидался %q", got, mtxPath)
	}

	out := consoleRun(srv, "setports 64739 18554 9443")
	if !strings.Contains(out, murmurPath) || !strings.Contains(out, murmurPath+".bak") {
		t.Fatalf("setports не вывел путь/bak файла Mumble: %s", out)
	}
	if !strings.Contains(out, mtxPath) || !strings.Contains(out, mtxPath+".bak") {
		t.Fatalf("setports не вывел путь/bak файла MediaMTX: %s", out)
	}
	murmur, _ := os.ReadFile(murmurPath)
	if !strings.Contains(string(murmur), "port=64739") {
		t.Fatalf("порт Mumble не обновлён в %s: %s", murmurPath, murmur)
	}
	mtx, _ := os.ReadFile(mtxPath)
	if !strings.Contains(string(mtx), "rtspAddress: :18554") {
		t.Fatalf("порт MediaMTX не обновлён в %s: %s", mtxPath, mtx)
	}
	if _, err := os.Stat(murmurPath + ".bak"); err != nil {
		t.Fatalf("нет резервной копии Mumble: %v", err)
	}
	if _, err := os.Stat(mtxPath + ".bak"); err != nil {
		t.Fatalf("нет резервной копии MediaMTX: %v", err)
	}

	out = consoleRun(srv, "setmumblepass NestedSecret")
	if !strings.Contains(out, murmurPath) || !strings.Contains(out, murmurPath+".bak") {
		t.Fatalf("setmumblepass не вывел путь/bak файла Mumble: %s", out)
	}
	murmur, _ = os.ReadFile(murmurPath)
	if !strings.Contains(string(murmur), "serverpassword=NestedSecret") {
		t.Fatalf("пароль Mumble не обновлён в %s: %s", murmurPath, murmur)
	}

	out = consoleRun(srv, "invite")
	code := regexp.MustCompile(`INV-[A-Z0-9]+`).FindString(out)
	if code == "" {
		t.Fatalf("инвайт не создан: %s", out)
	}
	status, data := postJSON(t, ts.Client(), ts.URL+"/api/register", "", registerRequest{
		Nick:       "nesteduser",
		CertFP:     "cert-nested",
		InviteCode: code,
	})
	if status != http.StatusOK {
		t.Fatalf("register nesteduser status %d: %s", status, data)
	}
	mtx, _ = os.ReadFile(mtxPath)
	if !strings.Contains(string(mtx), "user: nesteduser") {
		t.Fatalf("пользователь не добавлен в %s: %s", mtxPath, mtx)
	}
	cfg := loadServerConfig(filepath.Join(dir, "fileserver.json"))
	if u := cfg.Users["nesteduser"]; u == nil || !strings.Contains(string(mtx), "pass: "+u.MTXPass) {
		t.Fatalf("пароль MediaMTX пользователя не синхронизирован в %s: %s", mtxPath, mtx)
	}
}
