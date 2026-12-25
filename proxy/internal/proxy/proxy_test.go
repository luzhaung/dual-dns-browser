package proxy

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMatchesBypassPattern(t *testing.T) {
	cases := []struct {
		host    string
		pattern string
		want    bool
	}{
		{"www.mabangerp.com", "*.mabangerp.com", true},
		{"mabangerp.com", "*.mabangerp.com", true},
		{"google.com", "*.mabangerp.com", false},
		{"foo.coding.net", ".coding.net", true},
		{"coding.net", ".coding.net", true},
		{"api-lc.com", "*-lc.com", true},
		{"192.168.2.19", "192.168.0.0/16", true},
		{"8.8.8.8", "192.168.0.0/16", false},
		{"intranet", "<local>", true},
		{"www.google.com", "<local>", false},
	}
	for _, tc := range cases {
		ip := net.ParseIP(tc.host)
		got := matchesBypassPattern(tc.host, ip, tc.pattern)
		if got != tc.want {
			t.Errorf("matchesBypassPattern(%q, %q) = %v, want %v", tc.host, tc.pattern, got, tc.want)
		}
	}
}

func TestHandleConnectTLSFallbackOnDirectReset(t *testing.T) {
	// 1. Direct target that accepts TCP then immediately closes on first byte (simulating GFW TLS RST).
	directLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer directLn.Close()
	_, directPort, _ := net.SplitHostPort(directLn.Addr().String())
	var directHits atomic.Int32
	go func() {
		for {
			c, err := directLn.Accept()
			if err != nil {
				return
			}
			directHits.Add(1)
			go func(conn net.Conn) {
				defer conn.Close()
				var buf [64]byte
				_, _ = conn.Read(buf[:])
				// Close without sending any response bytes.
			}(c)
		}
	}()

	// 2. Mock upstream HTTP CONNECT proxy that echoes "UPSTREAM:" + received client hello.
	var upstreamHits atomic.Int32
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		upstreamHits.Add(1)
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		c, br, err := hj.Hijack()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = c.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		var reader io.Reader = c
		if br.Reader.Buffered() > 0 {
			reader = io.MultiReader(br.Reader, c)
		}
		buf := make([]byte, 64)
		n, err := reader.Read(buf)
		if err != nil || n == 0 {
			return
		}
		_, _ = c.Write(append([]byte("UPSTREAM:"), buf[:n]...))
	}))
	defer upstreamSrv.Close()
	upstreamAddr := strings.TrimPrefix(upstreamSrv.URL, "http://")

	// 3. Configure external proxyServer in fallback mode with cached DNS pointing test host to 127.0.0.1.
	resolver := newDNSResolver("8.8.8.8", nil)
	resolver.cache["blocked.example.test"] = cacheEntry{
		ips:     []net.IP{net.ParseIP("127.0.0.1")},
		expires: time.Now().Add(time.Minute),
	}
	ps := &proxyServer{
		dns:           "8.8.8.8",
		color:         "#F05A4F",
		env:           "external",
		resolver:      resolver,
		upstreamMode:  "fallback",
		upstream:      upstreamAddr,
		badUpstreams:  make(map[string]time.Time),
		upstreamHosts: make(map[string]time.Time),
	}
	proxySrv := httptest.NewServer(ps)
	defer proxySrv.Close()
	proxyAddr := strings.TrimPrefix(proxySrv.URL, "http://")

	// Fake TLS ClientHello record: 0x16 0x03 0x01 + length(5) + "HELLO"
	clientHello := []byte{0x16, 0x03, 0x01, 0x00, 0x05, 'H', 'E', 'L', 'L', 'O'}

	doConnect := func() string {
		conn, err := net.DialTimeout("tcp", proxyAddr, 3*time.Second)
		if err != nil {
			t.Fatalf("dial proxy: %v", err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		target := net.JoinHostPort("blocked.example.test", directPort)
		_, err = io.WriteString(conn, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\n")
		if err != nil {
			t.Fatalf("write CONNECT: %v", err)
		}
		br := bufio.NewReader(conn)
		resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
		if err != nil {
			t.Fatalf("read CONNECT resp: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("CONNECT status = %d, want 200", resp.StatusCode)
		}
		if _, err := conn.Write(clientHello); err != nil {
			t.Fatalf("write clientHello: %v", err)
		}
		reply, err := io.ReadAll(br)
		if err != nil {
			t.Fatalf("read reply: %v", err)
		}
		return string(reply)
	}

	// First request: hits direct, sees RST, transparently replays ClientHello via upstream.
	got1 := doConnect()
	want := "UPSTREAM:" + string(clientHello)
	if got1 != want {
		t.Fatalf("first CONNECT reply = %q, want %q", got1, want)
	}
	if directHits.Load() != 1 || upstreamHits.Load() != 1 {
		t.Fatalf("expected direct=1 upstream=1 after first request, got direct=%d upstream=%d", directHits.Load(), upstreamHits.Load())
	}

	// Second request: host is cached in upstreamHosts, goes straight to upstream without probing direct again.
	got2 := doConnect()
	if got2 != want {
		t.Fatalf("second CONNECT reply = %q, want %q", got2, want)
	}
	if directHits.Load() != 1 || upstreamHits.Load() != 2 {
		t.Fatalf("expected direct=1 upstream=2 after second request, got direct=%d upstream=%d", directHits.Load(), upstreamHits.Load())
	}
}

func TestCanceledContextDoesNotBlockUpstream(t *testing.T) {
	ps := &proxyServer{
		dns:           "8.8.8.8",
		color:         "#F05A4F",
		env:           "external",
		upstreamMode:  "fallback",
		upstream:      "127.0.0.1:7890",
		badUpstreams:  make(map[string]time.Time),
		upstreamHosts: make(map[string]time.Time),
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := ps.dialViaUpstream(ctx, "www.google.com", "443")
	if err == nil {
		t.Fatal("expected error for canceled context")
	}
	if ps.upstreamBlocked("127.0.0.1:7890") {
		t.Fatal("canceled context must NOT mark upstream proxy as blocked")
	}
}
