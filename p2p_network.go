package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	upnpLease              = time.Hour
	upnpRetryDelay         = 5 * time.Minute
	upnpDiscoverTimeout    = 2 * time.Second
	upnpSOAPTimeout        = 3 * time.Second
	upnpDeleteTimeout      = time.Second
	upnpMappingDescription = "Bunker P2P"
)

// isLANIP сообщает, годится ли адрес для обмена внутри локальной сети.
// Наружу отдаём только приватные адреса (RFC1918 / ULA), не loopback и не
// link-local, чтобы не раскрывать лишние адреса интерфейсов.
func isLANIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return false
	}
	return ip.IsPrivate()
}

// collectLANIPs фильтрует адреса интерфейсов, убирает дубли и ограничивает
// список разумным размером (обычно 1–2 адреса).
func collectLANIPs(addrs []net.Addr) []string {
	seen := make(map[string]struct{}, len(addrs))
	out := make([]string, 0, 4)
	for _, addr := range addrs {
		var ip net.IP
		switch v := addr.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		default:
			continue
		}
		if !isLANIP(ip) {
			continue
		}
		if v4 := ip.To4(); v4 != nil {
			ip = v4
		}
		s := ip.String()
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	sort.Strings(out)
	if len(out) > 8 {
		out = out[:8]
	}
	return out
}

// localLANIPStrings возвращает приватные адреса активных интерфейсов.
// Вызывается редко (старт и announce раз в 25 секунд), не на каждый чанк.
func localLANIPStrings() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var addrs []net.Addr
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		list, err := iface.Addrs()
		if err != nil {
			continue
		}
		addrs = append(addrs, list...)
	}
	return collectLANIPs(addrs)
}

// updateSelfAddrs обновляет набор собственных адресов, чтобы не качать чанки
// у самого себя (сервер отдаёт список сидов вместе с нашими LAN-адресами).
func (p *P2PManager) updateSelfAddrs(port int, lanIPs []string) {
	if p == nil || port <= 0 {
		return
	}
	portStr := strconv.Itoa(port)
	set := make(map[string]struct{}, len(lanIPs)+5)
	for _, host := range []string{"127.0.0.1", "localhost", "::1"} {
		set[net.JoinHostPort(host, portStr)] = struct{}{}
	}
	cleanLAN := make([]string, 0, len(lanIPs))
	for _, ip := range lanIPs {
		ip = strings.TrimSpace(ip)
		if ip == "" {
			continue
		}
		cleanLAN = append(cleanLAN, ip)
		set[net.JoinHostPort(ip, portStr)] = struct{}{}
	}
	p.mu.Lock()
	p.selfSeeds = set
	p.lanIPs = cleanLAN
	if p.selfAddr != "" {
		set[p.selfAddr] = struct{}{}
	}
	p.mu.Unlock()
}

func (p *P2PManager) isSelfSeed(seed string) bool {
	if p == nil {
		return false
	}
	seed = strings.TrimSpace(seed)
	if seed == "" {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if seed == p.selfAddr {
		return true
	}
	_, ok := p.selfSeeds[seed]
	return ok
}

// SetNetworkOptions применяет настройки фиксированного порта и UPnP.
// До Start() только сохраняет значения; после Start() перезапускает
// listener при смене порта (с откатом на свободный порт, если занят).
func (p *P2PManager) SetNetworkOptions(fixedPort int, upnp bool) {
	if p == nil {
		return
	}
	if fixedPort < 0 || fixedPort > 65535 {
		fixedPort = 0
	}
	p.mu.Lock()
	oldFixed := p.fixedPort
	oldUPnP := p.upnpEnabled
	p.fixedPort = fixedPort
	p.upnpEnabled = upnp
	running := p.seedRunning
	curPort := p.listenPort
	p.mu.Unlock()
	if !running {
		return
	}

	needRelisten := false
	if oldFixed != fixedPort {
		switch {
		case fixedPort > 0:
			needRelisten = curPort != fixedPort
		case oldFixed > 0:
			// Отключили фиксированный порт — освобождаем его и берём случайный.
			needRelisten = curPort == oldFixed
		}
	}
	if needRelisten {
		p.reconfigureSeedListener()
		// reconfigureSeedListener сам обновит UPnP для нового порта.
		return
	}
	if oldUPnP != upnp {
		p.syncUPnPLoop(curPort, upnp)
	}
}

func newSeedHTTPServer(p *P2PManager) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/p2p/chunk/", p.handleSeedChunk)
	return &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
}

// listenSeedListener пытается занять фиксированный порт, а при неудаче
// выбирает случайный свободный — чтобы P2P не переставал работать.
func listenSeedListener(fixedPort int) (net.Listener, int, string, error) {
	note := ""
	if fixedPort > 0 {
		ln, err := net.Listen("tcp", ":"+strconv.Itoa(fixedPort))
		if err == nil {
			if addr, ok := ln.Addr().(*net.TCPAddr); ok {
				return ln, addr.Port, "", nil
			}
			_ = ln.Close()
		}
		note = fmt.Sprintf("фиксированный порт %d занят", fixedPort)
	}
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		return nil, 0, note, err
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		return nil, 0, note, errors.New("не удалось определить порт P2P-сервера")
	}
	if note != "" {
		note += fmt.Sprintf(", выбран свободный %d", addr.Port)
	}
	return ln, addr.Port, note, nil
}

func (p *P2PManager) reconfigureSeedListener() {
	p.seedMu.Lock()
	defer p.seedMu.Unlock()

	p.mu.Lock()
	running := p.seedRunning
	fixedPort := p.fixedPort
	upnpEnabled := p.upnpEnabled
	p.mu.Unlock()
	if !running {
		return
	}

	ln, port, note, err := listenSeedListener(fixedPort)
	if err != nil {
		p.mu.Lock()
		p.listenNote = "не удалось открыть порт P2P: " + err.Error()
		p.mu.Unlock()
		return
	}
	srv := newSeedHTTPServer(p)

	p.mu.Lock()
	old := p.seedServer
	p.seedServer = srv
	p.listenPort = port
	p.listenNote = note
	p.mu.Unlock()

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("p2p seed server: %v", err)
		}
	}()
	if old != nil {
		_ = old.Close()
	}
	lanIPs := localLANIPStrings()
	p.updateSelfAddrs(port, lanIPs)
	p.triggerAnnounce()
	p.syncUPnPLoop(port, upnpEnabled)
}

// NetworkStatus возвращает короткое описание состояния P2P-сети для UI.
func (p *P2PManager) NetworkStatus() string {
	if p == nil {
		return "P2P: недоступен"
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	var parts []string
	switch {
	case !p.seedRunning || p.listenPort <= 0:
		parts = append(parts, "Порт P2P: не запущен")
	case p.fixedPort > 0:
		if p.listenPort == p.fixedPort {
			parts = append(parts, fmt.Sprintf("Порт P2P: %d (фиксированный)", p.listenPort))
		} else {
			parts = append(parts, fmt.Sprintf("Порт P2P: %d (фиксированный %d занят)", p.listenPort, p.fixedPort))
		}
	default:
		parts = append(parts, fmt.Sprintf("Порт P2P: %d (автоматический)", p.listenPort))
	}
	if p.upnpEnabled {
		if p.upnpStatus != "" {
			parts = append(parts, "UPnP: "+p.upnpStatus)
		} else {
			parts = append(parts, "UPnP: запуск…")
		}
	} else {
		parts = append(parts, "UPnP: выключен")
	}
	if len(p.lanIPs) > 0 {
		parts = append(parts, "LAN: "+strings.Join(p.lanIPs, ", "))
	}
	return strings.Join(parts, "; ")
}

func (p *P2PManager) setUPnPStatus(text string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.upnpStatus = text
	p.mu.Unlock()
}

// syncUPnPLoop запускает/останавливает единственную фоновую задачу UPnP
// только когда опция включена. Повторный вызов с теми же параметрами — no-op.
func (p *P2PManager) syncUPnPLoop(port int, enabled bool) {
	if p == nil {
		return
	}
	p.upnpMu.Lock()
	if p.upnpStarted == enabled && p.upnpPort == port {
		p.upnpMu.Unlock()
		return
	}
	if p.upnpCancel != nil {
		p.upnpCancel()
		p.upnpCancel = nil
	}
	p.upnpStarted = enabled
	p.upnpPort = port
	if !enabled || port <= 0 {
		p.upnpMu.Unlock()
		p.setUPnPStatus("")
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.upnpCancel = cancel
	p.upnpWG.Add(1)
	p.upnpMu.Unlock()
	p.setUPnPStatus("поиск роутера…")
	go p.upnpLoop(ctx, port)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (p *P2PManager) upnpLoop(ctx context.Context, port int) {
	defer p.upnpWG.Done()

	var igd *upnpIGD
	mapped := false
	for ctx.Err() == nil {
		if igd == nil {
			dctx, cancel := context.WithTimeout(ctx, upnpDiscoverTimeout)
			g, err := discoverUPnP(dctx)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					break
				}
				p.setUPnPStatus("роутер не найден: " + err.Error())
				if !sleepCtx(ctx, upnpRetryDelay) {
					break
				}
				continue
			}
			igd = g
		}
		mctx, cancel := context.WithTimeout(ctx, upnpSOAPTimeout)
		err := igd.AddPortMapping(mctx, port, port, upnpMappingDescription, upnpLease)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			p.setUPnPStatus(fmt.Sprintf("ошибка проброса порта %d: %v", port, err))
			igd = nil
			if !sleepCtx(ctx, upnpRetryDelay) {
				break
			}
			continue
		}
		mapped = true
		p.setUPnPStatus(fmt.Sprintf("порт %d проброшен на %s", port, igd.LocalIP))
		if !sleepCtx(ctx, upnpLease/2) {
			break
		}
	}
	if mapped && igd != nil {
		dctx, cancel := context.WithTimeout(context.Background(), upnpDeleteTimeout)
		_ = igd.DeletePortMapping(dctx, port, "TCP")
		cancel()
	}
}
