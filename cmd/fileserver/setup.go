package main

import (
	"bufio"
	"crypto/rand"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// runSetup — интерактивный мастер первичной настройки серверного узла.
// Читает ответы из in (подменяется в тестах), печатает шаги и итоговый блок в out.
func (s *fileServer) runSetup(in io.Reader, out io.Writer) {
	if in == nil {
		in = strings.NewReader("")
	}
	if out == nil {
		out = io.Discard
	}
	reader := bufio.NewReader(in)

	fmt.Fprintln(out, "=== Мастер первичной настройки fileserver ===")

	curIP, curMumblePort, curMTXPort, curFilePort, _ := s.setupDefaults()
	ipHint := curIP
	if ipHint == "" {
		ipHint = localIP()
	}
	publicIP := promptSetupLine(reader, out, "1/6. Внешний IP или домен", ipHint)
	if publicIP == "" {
		publicIP = ipHint
	}
	mumblePort := promptSetupPort(reader, out, "2/6. Порт Mumble", curMumblePort)
	mtxPort := promptSetupPort(reader, out, "3/6. Порт MediaMTX", curMTXPort)
	filePort := promptSetupPort(reader, out, "4/6. Порт FileServer (HTTPS)", curFilePort)
	mumblePass := promptSetupLine(reader, out, "5/6. Пароль сервера Mumble (serverpassword, Enter — сгенерировать)", "")
	if mumblePass == "" {
		mumblePass = randomPassword(12)
		fmt.Fprintf(out, "    Сгенерирован пароль Mumble: %s\n", mumblePass)
	} else if strings.EqualFold(mumblePass, "off") {
		mumblePass = ""
	}
	limitMB := promptSetupLimit(reader, out, "6/6. Лимит хранилища файлов в МБ (0 — без лимита)", 0)

	// Применяем настройки.
	s.mu.Lock()
	s.maxStorageMB = limitMB
	s.mu.Unlock()

	s.cfgMu.Lock()
	if strings.TrimSpace(s.token) == "" {
		s.token = randomToken()
	}
	s.publicIP = publicIP
	s.mumblePort = mumblePort
	s.mtxPort = mtxPort
	s.filePort = filePort
	s.mumblePass = mumblePass
	s.autoStartServers = true
	snap := s.configSnapshotLocked()
	usersSnap := cloneUsers(s.users)
	s.cfgMu.Unlock()

	if err := s.persistConfigSnapshot(snap); err != nil {
		fmt.Fprintf(out, "Ошибка сохранения fileserver.json: %v\n", err)
	}

	// Конфигурация Mumble: порт + serverpassword.
	if murmurPath := s.findMurmurIniPath(); murmurPath != "" {
		if err := updateMurmurIni(murmurPath, mumblePort); err != nil {
			fmt.Fprintf(out, "Ошибка обновления %s: %v\n", murmurPath, err)
		} else if err := updateMurmurPassword(murmurPath, mumblePass); err != nil {
			fmt.Fprintf(out, "Ошибка обновления пароля в %s: %v\n", murmurPath, err)
		} else {
			fmt.Fprintf(out, "%s обновлён (порт %d, пароль Mumble)\n", murmurPath, mumblePort)
		}
	} else {
		fmt.Fprintln(out, "Внимание: конфигурационный файл Mumble не найден.")
	}

	// Конфигурация MediaMTX: порт + пользователи.
	if mtxPath := s.findMediaMTXYmlPath(); mtxPath != "" {
		if err := updateMediaMTXPorts(mtxPath, mtxPort); err != nil {
			fmt.Fprintf(out, "Ошибка обновления %s: %v\n", mtxPath, err)
		} else if err := updateMediaMTXUsers(mtxPath, usersSnap); err != nil {
			fmt.Fprintf(out, "Ошибка синхронизации пользователей в %s: %v\n", mtxPath, err)
		} else {
			fmt.Fprintf(out, "%s обновлён (порт %d, пользователи синхронизированы)\n", mtxPath, mtxPort)
		}
	} else {
		fmt.Fprintln(out, "Внимание: конфигурационный файл MediaMTX не найден.")
	}

	// Перезапускаем все три службы на новых портах.
	if errs := s.restartAllServices(); len(errs) > 0 {
		for _, err := range errs {
			fmt.Fprintf(out, "Не удалось перезапустить службу: %v\n", err)
		}
	}

	// Сразу создаём первую инвайт-ссылку на 5 активаций.
	code, link, err := s.createInvite("", 5)
	if err != nil {
		fmt.Fprintf(out, "Ошибка создания инвайта: %v\n", err)
		return
	}

	passText := mumblePass
	if passText == "" {
		passText = "(без пароля)"
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, "================ Сервер готов ================")
	fmt.Fprintf(out, "Внешний адрес: %s\n", publicIP)
	fmt.Fprintf(out, "Порты: Mumble %d | MediaMTX %d | FileServer %d\n", mumblePort, mtxPort, filePort)
	fmt.Fprintf(out, "Пароль Mumble: %s\n", passText)
	fmt.Fprintf(out, "Токен сервера: %s\n", snap.Token)
	fmt.Fprintf(out, "Инвайт-ссылка (5 активаций):\n%s\n", link)
	fmt.Fprintf(out, "Код инвайта: %s\n", code)
	fmt.Fprintln(out, "Отправьте друзьям инвайт-ссылку и пароль Mumble.")
	fmt.Fprintln(out, "==============================================")
}

func (s *fileServer) setupDefaults() (publicIP string, mumblePort, mtxPort, filePort int, mumblePass string) {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	return strings.TrimSpace(s.publicIP),
		s.mumblePortOrDefault(),
		s.mtxPortOrDefault(),
		s.filePortOrDefault(),
		s.mumblePass
}

func promptSetupLine(r *bufio.Reader, out io.Writer, label, def string) string {
	if def != "" {
		fmt.Fprintf(out, "%s [%s]: ", label, def)
	} else {
		fmt.Fprintf(out, "%s: ", label)
	}
	line, _ := r.ReadString('\n')
	line = strings.TrimSpace(strings.TrimRight(line, "\r\n"))
	if line == "" {
		return def
	}
	return line
}

func promptSetupPort(r *bufio.Reader, out io.Writer, label string, def int) int {
	for {
		raw := promptSetupLine(r, out, label, strconv.Itoa(def))
		port, err := strconv.Atoi(strings.TrimSpace(raw))
		if err == nil && validPort(port) {
			return port
		}
		fmt.Fprintln(out, "    Ошибка: укажите целое число порта 1..65535.")
	}
}

func promptSetupLimit(r *bufio.Reader, out io.Writer, label string, def int64) int64 {
	for {
		raw := promptSetupLine(r, out, label, strconv.FormatInt(def, 10))
		value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err == nil && value >= 0 {
			return value
		}
		fmt.Fprintln(out, "    Ошибка: укажите целое число МБ >= 0.")
	}
}

// randomPassword генерирует безопасный пароль заданной длины (буквы и цифры).
func randomPassword(length int) string {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789"
	if length <= 0 {
		length = 12
	}
	out := make([]byte, length)
	limit := 256 - (256 % len(alphabet))
	for i := range out {
		var b [1]byte
		for {
			if _, err := rand.Read(b[:]); err != nil {
				out[i] = alphabet[int(time.Now().UnixNano()+int64(i))%len(alphabet)]
				break
			}
			v := int(b[0])
			if v < limit {
				out[i] = alphabet[v%len(alphabet)]
				break
			}
		}
	}
	return string(out)
}
