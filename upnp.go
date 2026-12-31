package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Минимальный клиент UPnP IGD (SSDP + SOAP) на стандартной библиотеке:
// без внешних зависимостей, один UDP-сокет на поиск и один HTTP-запрос
// AddPortMapping при старте/продлении.

type upnpService struct {
	ServiceType string `xml:"serviceType"`
	ControlURL  string `xml:"controlURL"`
}

type upnpDevice struct {
	DeviceType string        `xml:"deviceType"`
	Services   []upnpService `xml:"serviceList>service"`
	Devices    []upnpDevice  `xml:"deviceList>device"`
}

type upnpRoot struct {
	URLBase string     `xml:"URLBase"`
	Device  upnpDevice `xml:"device"`
}

type upnpIGD struct {
	location    string
	serviceType string
	controlURL  *url.URL
	LocalIP     string
	client      *http.Client
}

func upnpHTTPClient() *http.Client {
	return &http.Client{
		Timeout: upnpSOAPTimeout,
		// Запросы к роутеру редкие (старт/продление аренды), поэтому
		// keep-alive не нужен и не держит лишние соединения/горутины.
		Transport: &http.Transport{
			Proxy:             nil,
			DisableKeepAlives: true,
		},
	}
}

// parseSSDPLocation достаёт заголовок LOCATION из ответа SSDP.
func parseSSDPLocation(resp []byte) string {
	lines := strings.Split(string(resp), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if len(line) < 9 || !strings.EqualFold(line[:9], "location:") {
			continue
		}
		loc := strings.TrimSpace(line[9:])
		if loc != "" {
			return loc
		}
	}
	return ""
}

func findWANService(dev *upnpDevice, want string) *upnpService {
	if dev == nil {
		return nil
	}
	for i := range dev.Services {
		st := strings.TrimSpace(dev.Services[i].ServiceType)
		if !strings.Contains(st, want) {
			continue
		}
		if strings.TrimSpace(dev.Services[i].ControlURL) == "" {
			continue
		}
		if strings.ContainsAny(st, "\"<>\r\n") {
			continue
		}
		return &dev.Services[i]
	}
	for i := range dev.Devices {
		if svc := findWANService(&dev.Devices[i], want); svc != nil {
			return svc
		}
	}
	return nil
}

func parseUPnPDescription(location string, data []byte, client *http.Client) (*upnpIGD, error) {
	var root upnpRoot
	if err := xml.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("разбор описания UPnP: %w", err)
	}
	svc := findWANService(&root.Device, ":WANIPConnection:")
	if svc == nil {
		svc = findWANService(&root.Device, ":WANPPPConnection:")
	}
	if svc == nil {
		return nil, errors.New("в описании роутера нет WANIPConnection/WANPPPConnection")
	}
	locURL, err := url.Parse(location)
	if err != nil {
		return nil, fmt.Errorf("некорректный адрес описания UPnP: %w", err)
	}
	base := locURL
	if raw := strings.TrimSpace(root.URLBase); raw != "" {
		if u, err := url.Parse(raw); err == nil {
			base = u
		}
	}
	ref, err := url.Parse(strings.TrimSpace(svc.ControlURL))
	if err != nil {
		return nil, fmt.Errorf("некорректный controlURL UPnP: %w", err)
	}
	ctrl := base.ResolveReference(ref)
	if ctrl.Scheme != "http" && ctrl.Scheme != "https" {
		return nil, errors.New("неподдерживаемая схема controlURL UPnP")
	}
	if client == nil {
		client = upnpHTTPClient()
	}
	return &upnpIGD{
		location:    location,
		serviceType: strings.TrimSpace(svc.ServiceType),
		controlURL:  ctrl,
		client:      client,
	}, nil
}

func localIPForRemote(remote net.IP) string {
	if remote != nil {
		if conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: remote, Port: 9}); err == nil {
			ip := ""
			if a, ok := conn.LocalAddr().(*net.UDPAddr); ok && a.IP != nil && !a.IP.IsUnspecified() {
				ip = a.IP.String()
			}
			_ = conn.Close()
			if ip != "" {
				return ip
			}
		}
	}
	for _, ip := range localLANIPStrings() {
		if parsed := net.ParseIP(ip); parsed != nil && parsed.To4() != nil {
			return ip
		}
	}
	if conn, err := net.Dial("udp4", "8.8.8.8:80"); err == nil {
		ip := ""
		if a, ok := conn.LocalAddr().(*net.UDPAddr); ok && a.IP != nil && !a.IP.IsUnspecified() {
			ip = a.IP.String()
		}
		_ = conn.Close()
		if ip != "" {
			return ip
		}
	}
	return ""
}

func fetchUPnPIGD(ctx context.Context, location string, remote net.IP, client *http.Client) (*upnpIGD, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("описание UPnP: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return nil, err
	}
	igd, err := parseUPnPDescription(location, data, client)
	if err != nil {
		return nil, err
	}
	igd.LocalIP = localIPForRemote(remote)
	if igd.LocalIP == "" {
		return nil, errors.New("не удалось определить локальный IP для проброса порта")
	}
	return igd, nil
}

// discoverUPnP ищет интернет-шлюз (IGD) через SSDP и читает его описание.
func discoverUPnP(ctx context.Context) (*upnpIGD, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()

	dst := &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 1900}
	searches := []string{
		"M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMAN: \"ssdp:discover\"\r\nMX: 1\r\nST: urn:schemas-upnp-org:device:InternetGatewayDevice:1\r\n\r\n",
		"M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMAN: \"ssdp:discover\"\r\nMX: 1\r\nST: urn:schemas-upnp-org:device:InternetGatewayDevice:2\r\n\r\n",
	}
	for _, search := range searches {
		if _, err := conn.WriteToUDP([]byte(search), dst); err != nil {
			return nil, err
		}
	}

	deadline := time.Now().Add(upnpDiscoverTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetReadDeadline(deadline)
	client := upnpHTTPClient()
	buf := make([]byte, 4096)
	var lastErr error
	seenLocations := make(map[string]bool)
	for {
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, errors.New("роутер с UPnP не ответил")
		}
		loc := parseSSDPLocation(buf[:n])
		if loc == "" || seenLocations[loc] {
			continue
		}
		seenLocations[loc] = true
		fetchCtx, cancel := context.WithTimeout(ctx, upnpDiscoverTimeout)
		igd, err := fetchUPnPIGD(fetchCtx, loc, from.IP, client)
		cancel()
		if err == nil {
			return igd, nil
		}
		lastErr = err
		if len(seenLocations) >= 4 {
			return nil, lastErr
		}
	}
}

func upnpXMLEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func (g *upnpIGD) soapCall(ctx context.Context, action, body string) error {
	if g == nil || g.controlURL == nil {
		return errors.New("UPnP не настроен")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.controlURL.String(), strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPAction", `"`+g.serviceType+"#"+action+`"`)
	client := g.client
	if client == nil {
		client = upnpHTTPClient()
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("UPnP %s: HTTP %d%s", action, resp.StatusCode, upnpSOAPErrorDetail(data))
	}
	return nil
}

// upnpSOAPErrorDetail вытаскивает короткий код/описание ошибки из SOAP-ответа.
func upnpSOAPErrorDetail(data []byte) string {
	text := string(data)
	code := xmlTagValue(text, "errorCode")
	desc := xmlTagValue(text, "errorDescription")
	switch {
	case code != "" && desc != "":
		return " (" + code + ": " + desc + ")"
	case code != "":
		return " (" + code + ")"
	case desc != "":
		return " (" + desc + ")"
	default:
		return ""
	}
}

func xmlTagValue(body, tag string) string {
	open := "<" + tag + ">"
	closeTag := "</" + tag + ">"
	i := strings.Index(body, open)
	if i < 0 {
		return ""
	}
	rest := body[i+len(open):]
	j := strings.Index(rest, closeTag)
	if j < 0 {
		return ""
	}
	v := strings.TrimSpace(rest[:j])
	if len(v) > 120 {
		v = v[:120]
	}
	return v
}

// AddPortMapping просит роутер пробросить внешний TCP-порт на внутренний.
func (g *upnpIGD) AddPortMapping(ctx context.Context, externalPort, internalPort int, description string, lease time.Duration) error {
	if externalPort <= 0 || externalPort > 65535 || internalPort <= 0 || internalPort > 65535 {
		return errors.New("некорректный порт UPnP")
	}
	leaseSec := int(lease / time.Second)
	if leaseSec <= 0 {
		leaseSec = int(upnpLease / time.Second)
	}
	st := upnpXMLEscape(g.serviceType)
	body := fmt.Sprintf(`<?xml version="1.0"?>`+
		`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">`+
		`<s:Body><u:AddPortMapping xmlns:u="%s">`+
		`<NewRemoteHost></NewRemoteHost>`+
		`<NewExternalPort>%d</NewExternalPort>`+
		`<NewProtocol>TCP</NewProtocol>`+
		`<NewInternalPort>%d</NewInternalPort>`+
		`<NewInternalClient>%s</NewInternalClient>`+
		`<NewEnabled>1</NewEnabled>`+
		`<NewPortMappingDescription>%s</NewPortMappingDescription>`+
		`<NewLeaseDuration>%d</NewLeaseDuration>`+
		`</u:AddPortMapping></s:Body></s:Envelope>`,
		st, externalPort, internalPort, upnpXMLEscape(g.LocalIP), upnpXMLEscape(description), leaseSec)
	return g.soapCall(ctx, "AddPortMapping", body)
}

// DeletePortMapping удаляет проброс при выключении UPnP/закрытии клиента.
func (g *upnpIGD) DeletePortMapping(ctx context.Context, externalPort int, protocol string) error {
	if externalPort <= 0 || externalPort > 65535 {
		return errors.New("некорректный порт UPnP")
	}
	if protocol == "" {
		protocol = "TCP"
	}
	st := upnpXMLEscape(g.serviceType)
	body := fmt.Sprintf(`<?xml version="1.0"?>`+
		`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">`+
		`<s:Body><u:DeletePortMapping xmlns:u="%s">`+
		`<NewRemoteHost></NewRemoteHost>`+
		`<NewExternalPort>%d</NewExternalPort>`+
		`<NewProtocol>%s</NewProtocol>`+
		`</u:DeletePortMapping></s:Body></s:Envelope>`,
		st, externalPort, upnpXMLEscape(protocol))
	return g.soapCall(ctx, "DeletePortMapping", body)
}
