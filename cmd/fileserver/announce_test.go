package main

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestAnnounceAcceptsLANIPsAndMetaReturnsThem(t *testing.T) {
	api := newWatchPartyTestAPI(t)
	meta := api.upload("/api/upload?name=lan.bin&channel=7&sender=alice", []byte("lan-data"))

	status, data := api.request(http.MethodPost, "/api/announce", map[string]any{
		"id":   meta.ID,
		"port": 34567,
		"lan_ips": []string{
			"192.168.1.50",
			"192.168.1.50", // дубль
			"10.1.2.3",
			"fd00::1",
			"8.8.8.8",     // публичный — не LAN
			"169.254.1.1", // link-local — не LAN
			"127.0.0.1",   // loopback — не LAN
			"not-an-ip",
		},
	})
	if status != http.StatusOK {
		t.Fatalf("announce status %d: %s", status, data)
	}

	seeds := api.srv.activeSeeds(meta.ID)
	want := map[string]bool{
		"127.0.0.1:34567":    true, // внешний адрес глазами сервера (httptest)
		"192.168.1.50:34567": true,
		"10.1.2.3:34567":     true,
		"[fd00::1]:34567":    true,
	}
	if len(seeds) != len(want) {
		t.Fatalf("activeSeeds = %v, ожидалось %d адресов", seeds, len(want))
	}
	for _, seed := range seeds {
		if !want[seed] {
			t.Fatalf("неожиданный сид %q в %v", seed, seeds)
		}
	}

	status, data = api.request(http.MethodGet, "/api/meta/"+meta.ID, nil)
	if status != http.StatusOK {
		t.Fatalf("meta status %d: %s", status, data)
	}
	var mr metaResponse
	if err := json.Unmarshal(data, &mr); err != nil {
		t.Fatalf("decode meta: %v", err)
	}
	if len(mr.Seeds) != len(want) {
		t.Fatalf("meta.Seeds = %v, ожидалось %d адресов", mr.Seeds, len(want))
	}
	for _, seed := range mr.Seeds {
		if !want[seed] {
			t.Fatalf("неожиданный сид %q в meta.Seeds %v", seed, mr.Seeds)
		}
	}
}
