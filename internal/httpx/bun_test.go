package httpx

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestBunRequestHeadMatchesV267Capture(t *testing.T) {
	body := []byte(`{"model":"fixture"}`)
	req, _ := http.NewRequest(http.MethodPost, "https://opencode.ai/inference/openai/v1/chat/completions", nil)
	for name, value := range map[string]string{
		"Authorization": "Bearer public", "Content-Encoding": "gzip", "Content-Type": "application/json",
		"User-Agent": V2UserAgent(),
		"b3":         "trace-span-1-parent", "traceparent": "00-trace-span-01", "x-opencode-client": "cli", "x-opencode-project": "project",
		"x-opencode-session": "session", "x-opencode-session-id": "session", "x-session-affinity": "session", "X-Session-Id": "session",
		"Content-Length": "999", "Host": "ignored.example", "Accept": "*/*",
	} {
		req.Header.Set(name, value)
	}
	head, decompress, err := bunRequestHead(req, body)
	if err != nil {
		t.Fatal(err)
	}
	want := "POST /inference/openai/v1/chat/completions HTTP/1.1\r\n" +
		"Authorization: Bearer public\r\nContent-Encoding: gzip\r\nContent-Type: application/json\r\nUser-Agent: opencode/latest/2.6.7/cli\r\n" +
		"b3: trace-span-1-parent\r\ntraceparent: 00-trace-span-01\r\nx-opencode-client: cli\r\nx-opencode-project: project\r\n" +
		"x-opencode-session: session\r\nx-opencode-session-id: session\r\nx-session-affinity: session\r\nx-session-id: session\r\n" +
		"Connection: keep-alive\r\nAccept: */*\r\nHost: opencode.ai\r\nAccept-Encoding: gzip, deflate, br, zstd\r\nContent-Length: 19\r\n\r\n"
	if string(head) != want || !decompress {
		t.Fatalf("header layout differs from capture:\n%s", head)
	}
}

func TestBunTLSFingerprintMatchesV267Capture(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	hellos := make(chan *tls.ClientHelloInfo, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		server := tls.Server(conn, &tls.Config{GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			hellos <- hello
			return nil, errors.New("ClientHello captured")
		}})
		_ = server.SetDeadline(time.Now().Add(5 * time.Second))
		_ = server.Handshake()
		_ = server.Close()
	}()
	transport, _ := NewBunTransport(BunOptions{})
	defer transport.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+listener.Addr().String(), strings.NewReader(`{}`))
	req.Header.Set("User-Agent", V2UserAgent())
	_, err = transport.RoundTrip(req)
	if err == nil {
		t.Fatal("capture server should stop after ClientHello")
	}
	var hello *tls.ClientHelloInfo
	select {
	case hello = <-hellos:
	case <-ctx.Done():
		t.Fatal("no TLS ClientHello received")
	}
	wantCiphers := []uint16{0x1301, 0x1302, 0x1303, 0xc02b, 0xc02f, 0xc02c, 0xc030, 0xcca9, 0xcca8,
		0xc009, 0xc013, 0xc00a, 0xc014, 0x009c, 0x009d, 0x002f, 0x0035}
	if !reflect.DeepEqual(hello.CipherSuites, wantCiphers) ||
		!reflect.DeepEqual(hello.SupportedCurves, []tls.CurveID{tls.X25519MLKEM768, tls.X25519, tls.CurveP256, tls.CurveP384}) ||
		!reflect.DeepEqual(hello.SupportedVersions, []uint16{tls.VersionTLS13, tls.VersionTLS12}) {
		t.Fatalf("unexpected ClientHello: %x %v %x", hello.CipherSuites, hello.SupportedCurves, hello.SupportedVersions)
	}
	want := []tls.SignatureScheme{0x0403, 0x0804, 0x0401, 0x0503, 0x0805, 0x0501, 0x0806, 0x0601, 0x0807, 0x0603, 0x0201}
	if !reflect.DeepEqual(hello.SignatureSchemes, want) || !reflect.DeepEqual(hello.SupportedProtos, []string{"http/1.1"}) {
		t.Fatalf("TLS fingerprint differs from capture: %v %v", hello.SignatureSchemes, hello.SupportedProtos)
	}
}
