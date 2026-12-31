package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestParseSSDPLocation(t *testing.T) {
	resp := []byte("HTTP/1.1 200 OK\r\nCACHE-CONTROL: max-age=120\r\nLOCATION: http://192.168.1.1:1900/rootDesc.xml\r\nST: upnp:rootdevice\r\n\r\n")
	if got := parseSSDPLocation(resp); got != "http://192.168.1.1:1900/rootDesc.xml" {
		t.Fatalf("parseSSDPLocation = %q", got)
	}
	if got := parseSSDPLocation([]byte("HTTP/1.1 200 OK\r\n\r\n")); got != "" {
		t.Fatalf("пустой LOCATION = %q", got)
	}
}

func TestParseUPnPDescriptionFindsWANService(t *testing.T) {
	desc := `<?xml version="1.0"?>
<root xmlns="urn:schemas-upnp-org:device-1-0">
  <specVersion><major>1</major><minor>0</minor></specVersion>
  <URLBase>http://192.168.1.1:1900/</URLBase>
  <device>
    <deviceType>urn:schemas-upnp-org:device:InternetGatewayDevice:1</deviceType>
    <deviceList>
      <device>
        <deviceType>urn:schemas-upnp-org:device:WANDevice:1</deviceType>
        <deviceList>
          <device>
            <deviceType>urn:schemas-upnp-org:device:WANConnectionDevice:1</deviceType>
            <serviceList>
              <service>
                <serviceType>urn:schemas-upnp-org:service:WANIPConnection:1</serviceType>
                <controlURL>/ctl/IPConn</controlURL>
              </service>
            </serviceList>
          </device>
        </deviceList>
      </device>
    </deviceList>
  </device>
</root>`
	igd, err := parseUPnPDescription("http://192.168.1.1:1900/rootDesc.xml", []byte(desc), nil)
	if err != nil {
		t.Fatalf("parseUPnPDescription: %v", err)
	}
	if igd.serviceType != "urn:schemas-upnp-org:service:WANIPConnection:1" {
		t.Fatalf("serviceType = %q", igd.serviceType)
	}
	if got := igd.controlURL.String(); got != "http://192.168.1.1:1900/ctl/IPConn" {
		t.Fatalf("controlURL = %q", got)
	}
}

func TestUPnPAddAndDeletePortMapping(t *testing.T) {
	type call struct {
		soapAction string
		body       string
	}
	var calls []call
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("метод = %s, ожидался POST", r.Method)
		}
		data, _ := io.ReadAll(io.LimitReader(r.Body, 8192))
		calls = append(calls, call{soapAction: r.Header.Get("SOAPAction"), body: string(data)})
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()
	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	igd := &upnpIGD{
		serviceType: "urn:schemas-upnp-org:service:WANIPConnection:1",
		controlURL:  u,
		LocalIP:     "192.168.1.50",
		client:      ts.Client(),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := igd.AddPortMapping(ctx, 47600, 47600, "Bunker P2P", time.Hour); err != nil {
		t.Fatalf("AddPortMapping: %v", err)
	}
	if err := igd.DeletePortMapping(ctx, 47600, "TCP"); err != nil {
		t.Fatalf("DeletePortMapping: %v", err)
	}
	if len(calls) != 2 {
		t.Fatalf("вызовов = %d, ожидалось 2", len(calls))
	}
	if !strings.Contains(calls[0].soapAction, "#AddPortMapping") ||
		!strings.Contains(calls[0].body, "<NewExternalPort>47600</NewExternalPort>") ||
		!strings.Contains(calls[0].body, "<NewInternalClient>192.168.1.50</NewInternalClient>") ||
		!strings.Contains(calls[0].body, "<NewLeaseDuration>3600</NewLeaseDuration>") ||
		!strings.Contains(calls[0].body, "<NewProtocol>TCP</NewProtocol>") {
		t.Fatalf("некорректный AddPortMapping-запрос: %+v", calls[0])
	}
	if !strings.Contains(calls[1].soapAction, "#DeletePortMapping") ||
		!strings.Contains(calls[1].body, "<NewExternalPort>47600</NewExternalPort>") {
		t.Fatalf("некорректный DeletePortMapping-запрос: %+v", calls[1])
	}
}

func TestUPnPErrorResponseIsReported(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`<s:Envelope><s:Body><s:Fault><detail><UPnPError><errorCode>714</errorCode><errorDescription>NoSuchEntryInArray</errorDescription></UPnPError></detail></s:Fault></s:Body></s:Envelope>`))
	}))
	defer ts.Close()
	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	igd := &upnpIGD{
		serviceType: "urn:schemas-upnp-org:service:WANIPConnection:1",
		controlURL:  u,
		LocalIP:     "192.168.1.50",
		client:      ts.Client(),
	}
	err = igd.AddPortMapping(context.Background(), 47600, 47600, "Bunker P2P", time.Hour)
	if err == nil || !strings.Contains(err.Error(), "714") {
		t.Fatalf("ожидалась ошибка UPnP с кодом 714, получено: %v", err)
	}
}
