package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// sanitizePasswordLine убирает переводы строк, чтобы пароль не ломал ini-файл.
func sanitizePasswordLine(pass string) string {
	pass = strings.TrimSpace(pass)
	pass = strings.ReplaceAll(pass, "\r", "")
	pass = strings.ReplaceAll(pass, "\n", "")
	return pass
}

func (s *fileServer) setPendingSuperUserPassword(pass string) {
	pass = sanitizePasswordLine(pass)
	s.pendingSuperUserMu.Lock()
	s.pendingSuperUserPass = pass
	s.pendingSuperUserMu.Unlock()
}

func (s *fileServer) takePendingSuperUserPassword() string {
	s.pendingSuperUserMu.Lock()
	defer s.pendingSuperUserMu.Unlock()
	pass := s.pendingSuperUserPass
	s.pendingSuperUserPass = ""
	return pass
}

// applyPendingSuperUserPassword выполняет mumble-server -supw перед первым
// запуском Mumble, если пароль был задан в мастере настройки. Пароль хранится
// только в памяти и не попадает в fileserver.json.
func (s *fileServer) applyPendingSuperUserPassword() error {
	pass := s.takePendingSuperUserPassword()
	if pass == "" {
		return nil
	}
	if err := s.runMumbleSupw(pass); err != nil {
		s.setPendingSuperUserPassword(pass)
		return err
	}
	return nil
}

func (s *fileServer) murmurIniForSpec(spec processSpec) string {
	for _, name := range []string{"mumble-server.ini", "murmur.ini"} {
		path := filepath.Join(spec.dir, name)
		if fileExists(path) {
			return path
		}
	}
	return s.findMurmurIniPath()
}

func (s *fileServer) runMumbleSupw(pass string) error {
	pass = sanitizePasswordLine(pass)
	if pass == "" {
		return fmt.Errorf("пустой пароль SuperUser")
	}
	spec, err := s.resolveMumbleSpec()
	if err != nil {
		return err
	}
	ini := s.murmurIniForSpec(spec)
	args := make([]string, 0, 4)
	if ini != "" {
		args = append(args, "-ini", ini)
	}
	args = append(args, "-supw", pass)
	runner := s.commandRunner
	if runner == nil {
		runner = runHiddenCommand
	}
	out, err := runner(spec.exe, args, spec.dir)
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("mumble-server -supw завершился с ошибкой: %w (%s)", err, msg)
		}
		return fmt.Errorf("mumble-server -supw завершился с ошибкой: %w", err)
	}
	return nil
}

// defaultMurmurIniContent формирует оптимальный конфиг Mumble для нового сервера.
func defaultMurmurIniContent(pass string) string {
	pass = sanitizePasswordLine(pass)
	lines := []string{
		"# Bunker default Mumble configuration",
		"port=10010",
		"users=50",
		"allowchannellistener=false",
		"autobanAttempts=25",
		"autobanTimeframe=60",
		"autobanTime=60",
		"bandwidth=40000",
		"serverpassword=" + pass,
	}
	return strings.Join(lines, "\n") + "\n"
}

func (s *fileServer) defaultMurmurIniPath() string {
	dir := s.baseDirPath()
	if runtime.GOOS != "windows" {
		if dirExists(filepath.Join(dir, "mumble")) || fileExists(filepath.Join(dir, "mumble", "mumble-server")) {
			return filepath.Join(dir, "mumble", "mumble-server.ini")
		}
		return filepath.Join(dir, "mumble-server.ini")
	}
	if dirExists(filepath.Join(dir, "Mumble", "server")) {
		return filepath.Join(dir, "Mumble", "server", "mumble-server.ini")
	}
	return filepath.Join(dir, "mumble-server.ini")
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// ensureDefaultMurmurIni возвращает путь к существующему mumble-server.ini,
// а если его нет — создаёт конфиг по умолчанию с указанным serverpassword.
func (s *fileServer) ensureDefaultMurmurIni(pass string) (string, bool, error) {
	if path := s.findMurmurIniPath(); path != "" {
		return path, false, nil
	}
	path := s.defaultMurmurIniPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", false, err
	}
	if err := os.WriteFile(path, []byte(defaultMurmurIniContent(pass)), 0o600); err != nil {
		return "", false, err
	}
	return path, true, nil
}
