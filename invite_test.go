package main

import "testing"

func TestParseInviteLinkFull(t *testing.T) {
	link, err := parseInviteLink("md://95.110.22.33:64738:8554:8443/INV-1234")
	if err != nil {
		t.Fatalf("parseInviteLink: %v", err)
	}
	if link.IP != "95.110.22.33" || link.Host != "95.110.22.33" {
		t.Fatalf("некорректный IP: %+v", link)
	}
	if link.MumblePort != 64738 || link.MTXPort != 8554 || link.FilePort != 8443 {
		t.Fatalf("некорректные порты: %+v", link)
	}
	if link.Code != "INV-1234" {
		t.Fatalf("некорректный код: %q", link.Code)
	}
}

func TestParseInviteLinkCustomPortsAndDefaults(t *testing.T) {
	link, err := parseInviteLink(" md://example.com:64739:18554:9443/INV-ABCD/ ")
	if err != nil {
		t.Fatalf("parseInviteLink custom: %v", err)
	}
	if link.Host != "example.com" || link.MumblePort != 64739 || link.MTXPort != 18554 || link.FilePort != 9443 || link.Code != "INV-ABCD" {
		t.Fatalf("некорректный разбор: %+v", link)
	}

	short, err := parseInviteLink("md://95.110.22.33/INV-7777")
	if err != nil {
		t.Fatalf("parseInviteLink short: %v", err)
	}
	if short.Host != "95.110.22.33" ||
		short.MumblePort != InviteDefaultMumblePort ||
		short.MTXPort != InviteDefaultMTXPort ||
		short.FilePort != InviteDefaultFilePort ||
		short.Code != "INV-7777" {
		t.Fatalf("некорректные порты по умолчанию: %+v", short)
	}
}

func TestParseInviteLinkInvalid(t *testing.T) {
	for _, raw := range []string{
		"",
		"http://1.2.3.4/INV-1",
		"md://1.2.3.4",
		"md://1.2.3.4/",
		"md://1.2.3.4:64738/INV-1",
		"md://1.2.3.4:70000:8554:8443/INV-1",
		"md://:64738:8554:8443/INV-1",
	} {
		if link, err := parseInviteLink(raw); err == nil {
			t.Fatalf("ожидалась ошибка для %q, получено %+v", raw, link)
		}
	}
}

func TestMediaIPPreservesCustomPort(t *testing.T) {
	if got := normalizeMediaIP("rtsp://95.110.22.33:18554/"); got != "95.110.22.33:18554" {
		t.Fatalf("normalizeMediaIP потерял кастомный порт: %q", got)
	}
	if got := mediaHostOnly("95.110.22.33:18554"); got != "95.110.22.33" {
		t.Fatalf("mediaHostOnly вернул %q", got)
	}
	if got := screenStreamURL("95.110.22.33:18554", "user1", "u:p"); got != "rtsp://u:p@95.110.22.33:18554/user1_screen" {
		t.Fatalf("screenStreamURL потерял кастомный порт: %q", got)
	}
	if got := screenStreamURL("95.110.22.33", "user1", ""); got != "rtsp://95.110.22.33:8554/user1_screen" {
		t.Fatalf("screenStreamURL должен подставлять порт 8554: %q", got)
	}
}
