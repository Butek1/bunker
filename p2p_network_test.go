package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCollectLANIPsFiltersNonLAN(t *testing.T) {
	mustCIDR := func(s string) *net.IPNet {
		ip, ipnet, err := net.ParseCIDR(s)
		if err != nil {
			t.Fatalf("ParseCIDR(%q): %v", s, err)
		}
		ipnet.IP = ip
		return ipnet
	}
	addrs := []net.Addr{
		mustCIDR("192.168.1.50/24"),
		mustCIDR("10.0.0.7/8"),
		mustCIDR("192.168.1.50/16"), // дубль
		mustCIDR("172.16.5.4/12"),
		mustCIDR("127.0.0.1/8"),
		mustCIDR("169.254.10.20/16"),
		mustCIDR("8.8.8.8/32"),
		mustCIDR("fd00::1234/64"),
		mustCIDR("fe80::1/64"),
	}
	got := collectLANIPs(addrs)
	want := []string{"10.0.0.7", "172.16.5.4", "192.168.1.50", "fd00::1234"}
	if len(got) != len(want) {
		t.Fatalf("collectLANIPs = %v, ожидалось %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("collectLANIPs = %v, ожидалось %v", got, want)
		}
	}
}

func TestSelfSeedsFilterLANAndExternal(t *testing.T) {
	p := &P2PManager{}
	p.updateSelfAddrs(47600, []string{"192.168.1.50", "10.0.0.7"})
	p.setSelfAddr("203.0.113.10:47600")
	for _, seed := range []string{
		"192.168.1.50:47600",
		"10.0.0.7:47600",
		"127.0.0.1:47600",
		"203.0.113.10:47600",
	} {
		if !p.isSelfSeed(seed) {
			t.Fatalf("собственный адрес %q должен фильтроваться", seed)
		}
	}
	if p.isSelfSeed("192.168.1.60:47600") {
		t.Fatal("чужой LAN-адрес не должен считаться собственным")
	}
	if p.isSelfSeed("203.0.113.10:48000") {
		t.Fatal("тот же IP с другим портом — другой сид")
	}
}

func TestFetchChunkSkipsOwnLANSeedAndUsesServer(t *testing.T) {
	payload := []byte("lan-self-test")
	sum := sha256.Sum256(payload)
	meta := FileMeta{
		ID:          "lanfile1",
		Name:        "lan.bin",
		Size:        int64(len(payload)),
		ChunkSize:   len(payload),
		ChunkHashes: []string{hex.EncodeToString(sum[:])},
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/chunk/"+meta.ID+"/0" {
			_, _ = w.Write(payload)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split host: %v", err)
	}
	port, _ := strconv.Atoi(portStr)

	p := &P2PManager{httpClient: srv.Client()}
	p.SetServer(host, port, "token")
	p.updateSelfAddrs(47600, []string{"192.168.1.50"})
	p.setSelfAddr("203.0.113.10:47600")

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	data, fromPeer, err := p.fetchChunkWithSource(ctx, srv.URL, "token", "p2p-token", &meta,
		[]string{"192.168.1.50:47600"}, 0, nil, false)
	if err != nil {
		t.Fatalf("fetchChunkWithSource: %v", err)
	}
	if fromPeer {
		t.Fatal("чанк должен быть получен от сервера, а не от собственного LAN-сида")
	}
	if string(data) != string(payload) {
		t.Fatalf("данные чанка = %q, ожидалось %q", data, payload)
	}
}

func newTestP2PForStart(t *testing.T) *P2PManager {
	t.Helper()
	return &P2PManager{
		dir:        t.TempDir(),
		httpClient: &http.Client{Timeout: 2 * time.Second},
		states:     make(map[string]*localFileState),
		stateDirty: make(map[string]bool),
		active:     make(map[string]bool),
		jobs:       make(map[string]*downloadJob),
		announceCh: make(chan struct{}, 1),
		stopCh:     make(chan struct{}),
	}
}

func freeWildcardTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("listen free port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestFixedPortAndLiveReconfigure(t *testing.T) {
	port1 := freeWildcardTCPPort(t)
	p := newTestP2PForStart(t)
	p.SetNetworkOptions(port1, false)
	if err := p.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer p.Stop()
	if got := p.ListenPort(); got != port1 {
		t.Fatalf("ListenPort = %d, ожидалось фиксированный %d", got, port1)
	}
	if st := p.NetworkStatus(); !strings.Contains(st, strconv.Itoa(port1)) || !strings.Contains(st, "фиксированный") {
		t.Fatalf("NetworkStatus = %q", st)
	}

	port2 := freeWildcardTCPPort(t)
	p.SetNetworkOptions(port2, false)
	if got := p.ListenPort(); got != port2 {
		t.Fatalf("после смены порта ListenPort = %d, ожидалось %d", got, port2)
	}
	// Старый порт должен освободиться после переключения listener.
	ln, err := net.Listen("tcp", ":"+strconv.Itoa(port1))
	if err != nil {
		t.Fatalf("старый порт %d не освобождён: %v", port1, err)
	}
	_ = ln.Close()
}

func TestDisablingFixedPortSwitchesToRandom(t *testing.T) {
	fixed := freeWildcardTCPPort(t)
	p := newTestP2PForStart(t)
	p.SetNetworkOptions(fixed, false)
	if err := p.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer p.Stop()
	if got := p.ListenPort(); got != fixed {
		t.Fatalf("ListenPort = %d, ожидался %d", got, fixed)
	}
	p.SetNetworkOptions(0, false)
	got := p.ListenPort()
	if got <= 0 || got == fixed {
		t.Fatalf("после отключения фиксированного порта ListenPort = %d, ожидался случайный", got)
	}
	ln, err := net.Listen("tcp", ":"+strconv.Itoa(fixed))
	if err != nil {
		t.Fatalf("фиксированный порт %d не освобождён: %v", fixed, err)
	}
	_ = ln.Close()
}

func TestNormalizeP2PPortConfig(t *testing.T) {
	cfg := &Config{P2PFixedPort: -1, P2PUPnP: true}
	normalizeConfig(cfg)
	if cfg.P2PFixedPort != 0 {
		t.Fatalf("отрицательный порт должен сбрасываться в 0, получено %d", cfg.P2PFixedPort)
	}
	if !cfg.P2PUPnP {
		t.Fatal("P2PUPnP не должен сбрасываться normalizeConfig")
	}
	cfg.P2PFixedPort = 70000
	normalizeConfig(cfg)
	if cfg.P2PFixedPort != 0 {
		t.Fatalf("порт > 65535 должен сбрасываться в 0, получено %d", cfg.P2PFixedPort)
	}
	cfg.P2PFixedPort = 47600
	normalizeConfig(cfg)
	if cfg.P2PFixedPort != 47600 {
		t.Fatalf("корректный порт изменён: %d", cfg.P2PFixedPort)
	}
}

func TestBusyFixedPortFallsBackToFree(t *testing.T) {
	busy, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("listen busy port: %v", err)
	}
	defer busy.Close()
	busyPort := busy.Addr().(*net.TCPAddr).Port

	p := newTestP2PForStart(t)
	p.SetNetworkOptions(busyPort, false)
	if err := p.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer p.Stop()
	got := p.ListenPort()
	if got <= 0 || got == busyPort {
		t.Fatalf("ListenPort = %d, ожидался свободный порт вместо занятого %d", got, busyPort)
	}
	if st := p.NetworkStatus(); !strings.Contains(st, "занят") {
		t.Fatalf("NetworkStatus должен сообщать о занятом порте: %q", st)
	}
}

func TestAnnounceSendsLANIPs(t *testing.T) {
	var mu sync.Mutex
	var body map[string]any
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/announce":
			data, _ := io.ReadAll(io.LimitReader(r.Body, 4096))
			var parsed map[string]any
			_ = json.Unmarshal(data, &parsed)
			mu.Lock()
			body = parsed
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"addr":"203.0.113.10:47600"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	host, portStr, _ := net.SplitHostPort(u.Host)
	port, _ := strconv.Atoi(portStr)

	p := &P2PManager{
		dir:        t.TempDir(),
		httpClient: ts.Client(),
		states:     map[string]*localFileState{},
	}
	p.SetServer(host, port, "token")
	p.mu.Lock()
	p.listenPort = 47600
	p.mu.Unlock()
	meta := FileMeta{ID: "f1", Name: "a.bin", Size: 1, ChunkSize: 1, ChunkHashes: []string{"h"}}
	if err := os.WriteFile(p.dataPath(&meta), []byte("x"), 0o644); err != nil {
		t.Fatalf("write local file: %v", err)
	}
	p.states["f1"] = &localFileState{
		Meta:     meta,
		Chunks:   []int{0},
		Complete: true,
		chunkSet: map[int]bool{0: true},
	}
	p.announceOnce()

	mu.Lock()
	got := body
	mu.Unlock()
	if got == nil {
		t.Fatal("announce не дошёл до сервера")
	}
	if got["port"] != float64(47600) {
		t.Fatalf("port в announce = %v", got["port"])
	}
	if _, ok := got["lan_ips"]; !ok {
		t.Fatalf("в announce отсутствует поле lan_ips: %v", got)
	}
	if addr := p.getSelfAddr(); addr != "203.0.113.10:47600" {
		t.Fatalf("selfAddr = %q", addr)
	}
}
