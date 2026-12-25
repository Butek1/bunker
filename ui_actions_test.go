package main

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
)

func TestRegisterWithFileServerForbiddenNickTaken(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "forbidden: cert_fp mismatch", http.StatusForbidden)
	}))
	defer ts.Close()

	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("parse test url: %v", err)
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split test host: %v", err)
	}
	port, _ := strconv.Atoi(portStr)

	a := &App{cfg: DefaultConfig()}
	srv := ServerEntry{MediaMTXIP: host, FileServerPort: port, InviteCode: "INV-TEST"}
	_, err = a.registerWithFileServer(srv, "user1")
	if err == nil {
		t.Fatalf("ожидалась ошибка 403")
	}
	want := "ник «user1» уже занят другим пользователем — выберите другое имя"
	if err.Error() != want {
		t.Fatalf("неожиданный текст ошибки: %q", err.Error())
	}
	if !isNickTakenError(err) {
		t.Fatalf("ошибка должна опознаваться как занятый ник")
	}
}

func TestRegisterWithFileServerSuccess(t *testing.T) {
	var got clientRegisterRequest
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/register" || r.Method != http.MethodPost {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_ = json.NewEncoder(w).Encode(clientRegisterResponse{
			Nick:       got.Nick,
			Token:      "usr_token",
			MTXAuth:    got.Nick + ":pass",
			MumblePort: 64738,
			MTXPort:    8554,
			FilePort:   8443,
			MumblePass: "mumble-secret",
		})
	}))
	defer ts.Close()

	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("parse test url: %v", err)
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split test host: %v", err)
	}
	port, _ := strconv.Atoi(portStr)

	a := &App{cfg: DefaultConfig()}
	srv := ServerEntry{MediaMTXIP: host, FileServerPort: port, InviteCode: "INV-TEST"}
	resp, err := a.registerWithFileServer(srv, "user1")
	if err != nil {
		t.Fatalf("регистрация не удалась: %v", err)
	}
	if got.Nick != "user1" || got.InviteCode != "INV-TEST" {
		t.Fatalf("неверный запрос регистрации: %+v", got)
	}
	if resp.Token != "usr_token" || resp.MumblePass != "mumble-secret" {
		t.Fatalf("неверный ответ регистрации: %+v", resp)
	}
}
