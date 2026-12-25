package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	mdns "github.com/miekg/dns"
)

const (
	defaultDNS  = "192.168.2.19"
	defaultPort = 18080
)

type cacheEntry struct {
	ips     []net.IP
	expires time.Time
}

type dnsResolver struct {
	server string
	addr   string
	egress *egressTracker
	mu     sync.Mutex
	cache  map[string]cacheEntry
}

func newDNSResolver(server string, egress *egressTracker) *dnsResolver {
	addr := server
	if _, _, err := net.SplitHostPort(server); err != nil {
		addr = net.JoinHostPort(server, "53")
	}
	return &dnsResolver{
		server: server,
		addr:   addr,
		egress: egress,
		cache:  make(map[string]cacheEntry),
	}
}

func (r *dnsResolver) clearCache() {
	if r == nil {
		return
	}
	r.mu.Lock()
	clear(r.cache)
	r.mu.Unlock()
}

func (r *dnsResolver) invalidate(host string) {
	if r == nil {
		return
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	r.mu.Lock()
	delete(r.cache, host)
	r.mu.Unlock()
}

func (r *dnsResolver) lookup(ctx context.Context, host string) ([]net.IP, error) {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	now := time.Now()
	r.mu.Lock()
	entry, ok := r.cache[host]
	if ok && now.Before(entry.expires) {
		ips := append([]net.IP(nil), entry.ips...)
		r.mu.Unlock()
		return ips, nil
	}
	r.mu.Unlock()

	ips := make([]net.IP, 0, 4)
	var failures []string
	for _, qtype := range []uint16{mdns.TypeA, mdns.TypeAAAA} {
		found, err := r.queryType(ctx, host, qtype)
		if err != nil {
			failures = append(failures, err.Error())
			continue
		}
		ips = append(ips, found...)
	}
	seen := make(map[string]bool)
	unique := ips[:0]
	for _, ip := range ips {
		key := ip.String()
		if seen[key] {
			continue
		}
		seen[key] = true
		unique = append(unique, ip)
	}
	ips = unique
	if len(ips) == 0 {
		if len(failures) > 0 {
			return nil, fmt.Errorf("DNS %s 解析 %s 失败: %s", r.server, host, strings.Join(failures, "; "))
		}
		return nil, fmt.Errorf("DNS %s 没有返回 %s 的地址", r.server, host)
	}
	sort.SliceStable(ips, func(i, j int) bool {
		return ips[i].To4() != nil && ips[j].To4() == nil
	})

	r.mu.Lock()
	r.cache[host] = cacheEntry{
		ips:     append([]net.IP(nil), ips...),
		expires: now.Add(60 * time.Second),
	}
	r.mu.Unlock()
	return ips, nil
}

func (r *dnsResolver) queryType(ctx context.Context, host string, qtype uint16) ([]net.IP, error) {
	name := mdns.Fqdn(host)
	for depth := 0; depth < 8; depth++ {
		answer, err := r.exchange(ctx, name, qtype)
		if err != nil {
			return nil, err
		}
		var ips []net.IP
		nextName := ""
		for _, rr := range answer {
			switch record := rr.(type) {
			case *mdns.A:
				if qtype == mdns.TypeA {
					ips = append(ips, record.A)
				}
			case *mdns.AAAA:
				if qtype == mdns.TypeAAAA {
					ips = append(ips, record.AAAA)
				}
			case *mdns.CNAME:
				if nextName == "" {
					nextName = record.Target
				}
			}
		}
		if len(ips) > 0 {
			return ips, nil
		}
		if nextName == "" {
			return nil, nil
		}
		name = nextName
	}
	return nil, fmt.Errorf("CNAME 层级过深: %s", host)
}

func (r *dnsResolver) exchange(ctx context.Context, name string, qtype uint16) ([]mdns.RR, error) {
	request := new(mdns.Msg)
	request.SetQuestion(name, qtype)
	request.RecursionDesired = true
	request.SetEdns0(4096, false)

	egress := r.egress.current()
	response, err := r.exchangeWithEgress(ctx, request, egress)
	if err != nil && egress != nil && (isBindError(err) || isNetworkRouteError(err)) {
		refreshed := r.egress.refresh()
		if !sameEgressBinding(egress, refreshed) {
			r.clearCache()
			response, err = r.exchangeWithEgress(ctx, request, refreshed)
		}
		if err != nil && isBindError(err) {
			response, err = r.exchangeWithEgress(ctx, request, nil)
		}
	}
	if err != nil {
		return nil, err
	}
	if response.Rcode != mdns.RcodeSuccess {
		return nil, fmt.Errorf("%s %s", name, mdns.RcodeToString[response.Rcode])
	}
	return response.Answer, nil
}

func (r *dnsResolver) exchangeWithEgress(ctx context.Context, request *mdns.Msg, egress *egressBinding) (*mdns.Msg, error) {
	udpDialer := &net.Dialer{Timeout: 4 * time.Second}
	tcpDialer := &net.Dialer{Timeout: 4 * time.Second}
	if egress != nil {
		udpDialer.LocalAddr = egress.udpAddr()
		tcpDialer.LocalAddr = egress.tcpAddr()
	}
	udpClient := &mdns.Client{Net: "udp", Timeout: 4 * time.Second, Dialer: udpDialer}
	response, _, err := udpClient.ExchangeContext(ctx, request, r.addr)
	if err != nil {
		return nil, err
	}
	if response.Truncated {
		tcpClient := &mdns.Client{Net: "tcp", Timeout: 4 * time.Second, Dialer: tcpDialer}
		response, _, err = tcpClient.ExchangeContext(ctx, request, r.addr)
		if err != nil {
			return nil, err
		}
	}
	return response, nil
}

type systemProxyConfig struct {
	Addr   string
	Bypass []string
}

const upstreamHostTTL = 10 * time.Minute

type proxyServer struct {
	dns           string
	color         string
	env           string
	resolver      *dnsResolver
	shutdown      func()
	upstreamMode  string
	upstreamMu    sync.Mutex
	upstream      string
	badUpstreams  map[string]time.Time
	upstreamHosts map[string]time.Time
	egress        *egressTracker
}

// Run starts the local DNS-aware HTTP/HTTPS proxy.
func Run(args []string) {
	fs := flag.NewFlagSet("proxy", flag.ExitOnError)
	dns := fs.String("dns", defaultDNS, "DNS server")
	port := fs.Int("port", defaultPort, "listen port")
	listen := fs.String("listen", "127.0.0.1", "listen address")
	color := fs.String("color", "#2F7BFF", "environment accent color")
	env := fs.String("env", "internal", "environment: internal or external")
	upstream := fs.String("upstream", "fallback", "external upstream proxy: fallback, auto, off, or host:port")
	_ = fs.Parse(args)

	if *dns == "" {
		log.Fatal("--dns 不能为空")
	}
	if *port < 1 || *port > 65535 {
		log.Fatalf("--port 无效: %d", *port)
	}

	envName := strings.ToLower(strings.TrimSpace(*env))
	if envName != "external" {
		envName = "internal"
	}
	upstreamMode := normalizeUpstreamMode(*upstream)
	if envName != "external" {
		upstreamMode = "off"
	}

	var egress *egressTracker
	if envName == "external" {
		egress = newEgressTracker()
	}

	handler := &proxyServer{
		dns:           *dns,
		color:         normalizeColor(*color),
		env:           envName,
		resolver:      newDNSResolver(*dns, egress),
		upstreamMode:  upstreamMode,
		badUpstreams:  make(map[string]time.Time),
		upstreamHosts: make(map[string]time.Time),
		egress:        egress,
	}
	addr := net.JoinHostPort(*listen, strconv.Itoa(*port))
	server := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       90 * time.Second,
		ErrorLog:          log.Default(),
	}
	handler.shutdown = func() {
		go func() {
			_ = server.Shutdown(context.Background())
		}()
	}
	if envName == "external" {
		if currentEgress := egress.current(); currentEgress != nil {
			log.Printf("DNS 代理监听 %s，外网 DNS %s，出口网卡 %s (%s)，已绕过系统 hosts 与本机代理 DNS", addr, *dns, currentEgress.name, currentEgress.ip)
		} else {
			log.Printf("DNS 代理监听 %s，外网 DNS %s，警告: 未找到可用物理网卡，可能受系统 hosts/VPN 影响", addr, *dns)
		}
		if upstreamMode != "off" {
			log.Printf("外网上游代理模式: %s", upstreamMode)
		}
	} else {
		log.Printf("DNS 代理监听 %s，上游 DNS %s", addr, *dns)
	}
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

func (p *proxyServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !r.URL.IsAbs() {
		switch r.URL.Path {
		case "/__ddb/shutdown":
			if r.Method != http.MethodPost {
				http.Error(w, "只支持 POST", http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			if p.shutdown != nil {
				p.shutdown()
			}
			return
		case "/__ddb/health":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":       true,
				"app":      "dualdns",
				"env":      p.env,
				"dns":      p.dns,
				"upstream": p.upstreamSummary(),
				"time":     time.Now().Format(time.RFC3339),
			})
			return
		case "/__ddb/start":
			env := r.URL.Query().Get("env")
			if env != "external" {
				env = "internal"
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = io.WriteString(w, startPage(env, p.dns, p.color))
			return
		case "/__ddb/resolve":
			host := r.URL.Query().Get("host")
			if host == "" {
				http.Error(w, "缺少 host 参数", http.StatusBadRequest)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
			defer cancel()
			ips, err := p.resolve(ctx, host)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"host": host,
				"dns":  p.dns,
				"ips":  ips,
			})
			return
		}
	}

	if r.Method == http.MethodConnect {
		p.handleConnect(w, r)
		return
	}
	p.handleHTTP(w, r)
}

func normalizeColor(value string) string {
	value = strings.TrimSpace(value)
	if len(value) == 7 && value[0] == '#' {
		valid := true
		for _, c := range value[1:] {
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				valid = false
				break
			}
		}
		if valid {
			return value
		}
	}
	return "#2F7BFF"
}

func hexToRgba(value string, alpha float64) string {
	value = strings.TrimPrefix(normalizeColor(value), "#")
	var r, g, b int
	_, _ = fmt.Sscanf(value, "%02x%02x%02x", &r, &g, &b)
	return fmt.Sprintf("rgba(%d, %d, %d, %.2f)", r, g, b, alpha)
}

func startPage(env, dns, color string) string {
	label := "内网环境"
	badge := "内"
	envHint := "公司内部系统"
	if env == "external" {
		label = "外网环境"
		badge = "外"
		envHint = "公网站点"
	}
	accent := normalizeColor(color)
	accentSoft := hexToRgba(accent, 0.14)
	return fmt.Sprintf(`<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>【%s】DualDNS</title>
<style>
  :root { color-scheme: dark; }
  * { box-sizing: border-box; }
  html, body { height: 100%%; margin: 0; }
  body {
    display: grid; place-items: center;
    background:
      radial-gradient(1100px 600px at 20%% -10%%, %s, transparent 62%%),
      #0B1220;
    color: #F7FAFF;
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif;
  }
  .card {
    width: min(760px, calc(100vw - 64px));
    padding: 54px 58px 50px;
    border: 1px solid rgba(255,255,255,.12);
    border-radius: 28px;
    background: rgba(16, 26, 44, .78);
    box-shadow: 0 30px 90px rgba(0,0,0,.38);
    backdrop-filter: blur(18px);
  }
  .badge {
    display: inline-grid; place-items: center;
    width: 58px; height: 58px;
    border-radius: 18px;
    background: %s;
    color: #fff;
    font-size: 27px; font-weight: 800;
    box-shadow: 0 12px 34px %s;
  }
  .eyebrow { margin-top: 26px; color: %s; font-size: 13px; font-weight: 700; letter-spacing: .18em; }
  h1 { margin: 8px 0 0; font-size: clamp(42px, 6vw, 64px); line-height: 1.05; letter-spacing: -.04em; }
  .dns {
    display: inline-flex; align-items: center; gap: 10px;
    margin-top: 26px; padding: 10px 15px;
    border-radius: 10px; border: 1px solid rgba(255,255,255,.12);
    background: rgba(255,255,255,.05);
    color: rgba(255,255,255,.76); font-size: 14px;
  }
  .dns b { color: #fff; font-size: 16px; letter-spacing: .02em; }
  .hint {
    margin-top: 34px; padding-top: 26px;
    border-top: 1px solid rgba(255,255,255,.10);
    color: rgba(255,255,255,.58); font-size: 15px; line-height: 1.7;
  }
  .hint strong { color: rgba(255,255,255,.86); font-weight: 600; }
  .footer { margin-top: 18px; color: rgba(255,255,255,.34); font-size: 12px; }
</style>
</head>
<body>
  <main class="card">
    <div class="badge">%s</div>
    <div class="eyebrow">DUAL DNS BROWSER</div>
    <h1>%s</h1>
    <div class="dns">当前 DNS <b>%s</b></div>
    <div class="hint">
      这个窗口只访问<strong>%s</strong>。在地址栏输入网址即可开始，<br>
      页面四周会保留彩色边框，标签页标题带环境前缀，方便和另一个窗口区分。
    </div>
    <div class="footer">不修改系统 DNS 与 hosts · Cookie 与登录状态独立</div>
  </main>
</body>
</html>`, html.EscapeString(label), accentSoft, accent, accent, accent, badge, html.EscapeString(label), html.EscapeString(dns), html.EscapeString(envHint))
}

func (p *proxyServer) resolve(ctx context.Context, host string) ([]net.IP, error) {
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
		return []net.IP{ip}, nil
	}
	return p.resolver.lookup(ctx, host)
}

func (p *proxyServer) dial(ctx context.Context, host, port string) (net.Conn, bool, error) {
	allowUpstream := p.env == "external" && p.upstreamMode != "off" && !p.shouldBypassUpstream(host)
	if allowUpstream && (p.upstreamMode != "fallback" || p.isUpstreamHost(host)) {
		if conn, upstream, err := p.dialViaUpstream(ctx, host, port); err == nil {
			log.Printf("%s:%s -> 本机代理 %s", host, port, upstream)
			return conn, true, nil
		} else if upstream != "" {
			log.Printf("本机代理 %s 连接 %s:%s 失败: %v，改用直连", upstream, host, port, err)
			p.clearUpstreamHost(host)
		}
	}

	canFallback := allowUpstream && p.upstreamMode == "fallback" && p.hasAvailableUpstream()
	perIPTimeout := 5 * time.Second
	maxIPs := 0
	if canFallback {
		perIPTimeout = 2 * time.Second
		maxIPs = 2
	}

	conn, err := p.dialDirectWithLimits(ctx, host, port, perIPTimeout, maxIPs)
	if err == nil {
		return conn, false, nil
	}
	if ctx.Err() != nil {
		return nil, false, err
	}
	if canFallback {
		if upConn, upstream, upErr := p.dialViaUpstream(ctx, host, port); upErr == nil {
			p.markUpstreamHost(host)
			log.Printf("%s:%s -> 直连失败(%v)，已自动切换本机代理 %s", host, port, err, upstream)
			return upConn, true, nil
		}
	}
	return nil, false, err
}

func (p *proxyServer) dialDirect(ctx context.Context, host, port string) (net.Conn, error) {
	return p.dialDirectWithLimits(ctx, host, port, 5*time.Second, 0)
}

func (p *proxyServer) dialDirectWithLimits(ctx context.Context, host, port string, perIPTimeout time.Duration, maxIPs int) (net.Conn, error) {
	ips, err := p.resolve(ctx, host)
	if err != nil {
		return nil, err
	}
	if maxIPs > 0 && len(ips) > maxIPs {
		ips = ips[:maxIPs]
	}
	egress := p.egress.current()
	var failures []string
	for _, ip := range ips {
		target := net.JoinHostPort(ip.String(), port)
		conn, err := p.dialerFor(ip, egress, perIPTimeout).DialContext(ctx, "tcp", target)
		if err == nil {
			log.Printf("%s:%s -> %s", host, port, ip)
			return conn, nil
		}
		if egress != nil && (isBindError(err) || isNetworkRouteError(err)) {
			refreshed := p.egress.refresh()
			if !sameEgressBinding(egress, refreshed) {
				p.resolver.clearCache()
				egress = refreshed
				conn, err = p.dialerFor(ip, egress, perIPTimeout).DialContext(ctx, "tcp", target)
				if err == nil {
					log.Printf("%s:%s -> %s", host, port, ip)
					return conn, nil
				}
			}
			if isBindError(err) || (isNetworkRouteError(err) && ip.IsPrivate()) {
				conn, err = (&net.Dialer{Timeout: perIPTimeout}).DialContext(ctx, "tcp", target)
				if err == nil {
					log.Printf("%s:%s -> %s (默认路由)", host, port, ip)
					return conn, nil
				}
			}
		}
		failures = append(failures, ip.String()+": "+err.Error())
	}
	p.resolver.invalidate(host)
	if len(failures) == 0 {
		return nil, fmt.Errorf("没有可用地址: %s", host)
	}
	return nil, fmt.Errorf("连接 %s:%s 失败: %s", host, port, strings.Join(failures, "; "))
}

func (p *proxyServer) dialerFor(ip net.IP, egress *egressBinding, timeout time.Duration) *net.Dialer {
	dialer := &net.Dialer{Timeout: timeout}
	if egress == nil || !sameIPFamily(ip, egress.ip) {
		return dialer
	}
	dialer.LocalAddr = egress.tcpAddr()
	return dialer
}

func normalizeUpstreamMode(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case "", "fallback", "smart":
		return "fallback"
	case "auto":
		return "auto"
	case "off", "none", "direct", "disabled":
		return "off"
	default:
		return strings.TrimSpace(value)
	}
}

func normalizeProxyAddr(value string) (string, error) {
	value = strings.TrimSpace(value)
	value = strings.TrimPrefix(value, "http://")
	value = strings.TrimPrefix(value, "https://")
	value = strings.TrimSuffix(value, "/")
	if value == "" {
		return "", errors.New("上游代理地址为空")
	}
	host, port, err := net.SplitHostPort(value)
	if err != nil {
		return "", fmt.Errorf("无效的上游代理地址 %q: %w", value, err)
	}
	if host == "" || port == "" {
		return "", fmt.Errorf("无效的上游代理地址 %q", value)
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return "", fmt.Errorf("无效的上游代理端口 %q", port)
	}
	return net.JoinHostPort(host, port), nil
}

var commonUpstreamAddrs = []string{
	"127.0.0.1:7890",
	"127.0.0.1:7897",
	"127.0.0.1:10809",
	"127.0.0.1:1080",
	"127.0.0.1:6152",
	"127.0.0.1:8889",
}

var systemProxyCache struct {
	mu    sync.Mutex
	value systemProxyConfig
	at    time.Time
}

func cachedSystemProxyConfig() systemProxyConfig {
	systemProxyCache.mu.Lock()
	defer systemProxyCache.mu.Unlock()
	if !systemProxyCache.at.IsZero() && time.Since(systemProxyCache.at) < 30*time.Second {
		return systemProxyCache.value
	}
	systemProxyCache.value = systemHTTPProxyConfig()
	systemProxyCache.at = time.Now()
	return systemProxyCache.value
}

func normalizeHostKey(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]")), ".")
}

func (p *proxyServer) shouldBypassUpstream(host string) bool {
	h := normalizeHostKey(host)
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".local") {
		return true
	}
	ip := net.ParseIP(h)
	if ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()) {
		return true
	}

	patterns := make([]string, 0, 16)
	patterns = append(patterns, cachedSystemProxyConfig().Bypass...)
	for _, key := range []string{"NO_PROXY", "no_proxy"} {
		if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
			for _, part := range strings.Split(raw, ",") {
				if entry := strings.TrimSpace(part); entry != "" {
					patterns = append(patterns, entry)
				}
			}
		}
	}
	for _, pattern := range patterns {
		if matchesBypassPattern(h, ip, pattern) {
			return true
		}
	}
	return false
}

func matchesBypassPattern(host string, ip net.IP, pattern string) bool {
	p := strings.ToLower(strings.TrimSpace(pattern))
	if p == "" {
		return false
	}
	if p == "<local>" {
		return !strings.Contains(host, ".")
	}
	if strings.Contains(p, "/") {
		if ip != nil {
			if _, ipNet, err := net.ParseCIDR(p); err == nil && ipNet.Contains(ip) {
				return true
			}
		}
		return false
	}
	if strings.HasPrefix(p, "*.") {
		suffix := p[2:]
		return suffix != "" && (host == suffix || strings.HasSuffix(host, "."+suffix))
	}
	if strings.HasPrefix(p, ".") {
		suffix := p[1:]
		return suffix != "" && (host == suffix || strings.HasSuffix(host, "."+suffix))
	}
	if strings.Contains(p, "*") {
		return wildcardMatch(host, p)
	}
	return host == p
}

func wildcardMatch(text, pattern string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return text == pattern
	}
	if parts[0] != "" && !strings.HasPrefix(text, parts[0]) {
		return false
	}
	text = text[len(parts[0]):]
	last := parts[len(parts)-1]
	if last != "" {
		if !strings.HasSuffix(text, last) {
			return false
		}
		text = text[:len(text)-len(last)]
	}
	for _, mid := range parts[1 : len(parts)-1] {
		if mid == "" {
			continue
		}
		idx := strings.Index(text, mid)
		if idx < 0 {
			return false
		}
		text = text[idx+len(mid):]
	}
	return true
}

func (p *proxyServer) isUpstreamHost(host string) bool {
	key := normalizeHostKey(host)
	p.upstreamMu.Lock()
	defer p.upstreamMu.Unlock()
	until, ok := p.upstreamHosts[key]
	if !ok {
		return false
	}
	if time.Now().After(until) {
		delete(p.upstreamHosts, key)
		return false
	}
	return true
}

func (p *proxyServer) markUpstreamHost(host string) {
	key := normalizeHostKey(host)
	if key == "" {
		return
	}
	p.upstreamMu.Lock()
	if p.upstreamHosts == nil {
		p.upstreamHosts = make(map[string]time.Time)
	}
	p.upstreamHosts[key] = time.Now().Add(upstreamHostTTL)
	p.upstreamMu.Unlock()
}

func (p *proxyServer) clearUpstreamHost(host string) {
	key := normalizeHostKey(host)
	p.upstreamMu.Lock()
	delete(p.upstreamHosts, key)
	p.upstreamMu.Unlock()
}

func (p *proxyServer) hasAvailableUpstream() bool {
	for _, addr := range p.upstreamCandidates() {
		if !p.upstreamBlocked(addr) {
			return true
		}
	}
	return false
}

func (p *proxyServer) upstreamCandidates() []string {
	if p.env != "external" || p.upstreamMode == "off" {
		return nil
	}

	raw := make([]string, 0, 10)
	if p.upstreamMode != "auto" && p.upstreamMode != "fallback" {
		raw = append(raw, p.upstreamMode)
	} else {
		p.upstreamMu.Lock()
		lastGood := p.upstream
		p.upstreamMu.Unlock()
		if lastGood != "" {
			raw = append(raw, lastGood)
		}
		for _, key := range []string{"DUALDNS_UPSTREAM_PROXY", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
			if value := strings.TrimSpace(os.Getenv(key)); value != "" {
				raw = append(raw, value)
			}
		}
		if value := cachedSystemProxyConfig().Addr; value != "" {
			raw = append(raw, value)
		}
		raw = append(raw, commonUpstreamAddrs...)
	}

	seen := make(map[string]bool, len(raw))
	result := make([]string, 0, len(raw))
	for _, value := range raw {
		addr, err := normalizeProxyAddr(value)
		if err != nil || seen[addr] {
			continue
		}
		seen[addr] = true
		result = append(result, addr)
	}
	return result
}

func (p *proxyServer) upstreamBlocked(addr string) bool {
	p.upstreamMu.Lock()
	defer p.upstreamMu.Unlock()
	until, ok := p.badUpstreams[addr]
	if !ok {
		return false
	}
	if time.Now().After(until) {
		delete(p.badUpstreams, addr)
		return false
	}
	return true
}

func (p *proxyServer) markUpstream(addr string, ok bool) {
	p.upstreamMu.Lock()
	defer p.upstreamMu.Unlock()
	if ok {
		p.upstream = addr
		delete(p.badUpstreams, addr)
		return
	}
	p.badUpstreams[addr] = time.Now().Add(30 * time.Second)
	if p.upstream == addr {
		p.upstream = ""
	}
}

func (p *proxyServer) upstreamSummary() string {
	if p.env != "external" || p.upstreamMode == "off" {
		return "direct"
	}
	p.upstreamMu.Lock()
	defer p.upstreamMu.Unlock()
	if p.upstreamMode == "fallback" {
		if p.upstream != "" {
			return "fallback(" + p.upstream + ")"
		}
		return "fallback"
	}
	if p.upstream != "" {
		return p.upstream
	}
	if p.upstreamMode != "auto" {
		return p.upstreamMode
	}
	return "auto"
}

func (p *proxyServer) dialViaUpstream(ctx context.Context, host, port string) (net.Conn, string, error) {
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	var lastAddr string
	var lastErr error
	for _, upstream := range p.upstreamCandidates() {
		if ctx.Err() != nil {
			return nil, lastAddr, ctx.Err()
		}
		if p.upstreamBlocked(upstream) {
			continue
		}
		lastAddr = upstream
		conn, err := dialHTTPConnect(ctx, upstream, host, port)
		if err == nil {
			p.markUpstream(upstream, true)
			return conn, upstream, nil
		}
		lastErr = err
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, upstream, err
		}
		var statusErr *upstreamStatusError
		if errors.As(err, &statusErr) {
			return nil, upstream, err
		}
		var dialErr *upstreamDialError
		if errors.As(err, &dialErr) {
			p.markUpstream(upstream, false)
			continue
		}
		return nil, upstream, err
	}
	if lastErr == nil {
		lastErr = errors.New("没有找到可用的本机 HTTP 代理")
	}
	return nil, lastAddr, lastErr
}

type upstreamDialError struct {
	err error
}

func (e *upstreamDialError) Error() string {
	return e.err.Error()
}

func (e *upstreamDialError) Unwrap() error {
	return e.err
}

func dialHTTPConnect(ctx context.Context, upstream, host, port string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", upstream)
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		return nil, &upstreamDialError{err: err}
	}

	deadline := time.Now().Add(6 * time.Second)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = conn.SetDeadline(deadline)

	target := net.JoinHostPort(host, port)
	request := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Connection: keep-alive\r\n\r\n", target, target)
	if _, err := io.WriteString(conn, request); err != nil {
		_ = conn.Close()
		return nil, err
	}

	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		_ = conn.Close()
		return nil, &upstreamStatusError{status: response.Status}
	}
	_ = conn.SetDeadline(time.Time{})
	if reader.Buffered() > 0 {
		return &bufferedConn{Conn: conn, reader: reader}, nil
	}
	return conn, nil
}

type upstreamStatusError struct {
	status string
}

func (e *upstreamStatusError) Error() string {
	return "本机代理返回 " + e.status
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.reader.Read(p)
}

func (c *bufferedConn) CloseWrite() error {
	if tcp, ok := c.Conn.(*net.TCPConn); ok {
		return tcp.CloseWrite()
	}
	return nil
}

func splitTarget(target string, defaultPort string) (string, string, error) {
	host, port, err := net.SplitHostPort(target)
	if err == nil {
		if host == "" || port == "" {
			return "", "", fmt.Errorf("无效目标: %s", target)
		}
		return host, port, nil
	}
	if strings.Contains(err.Error(), "missing port in address") {
		host = strings.Trim(target, "[]")
		if host == "" {
			return "", "", fmt.Errorf("无效目标: %s", target)
		}
		return host, defaultPort, nil
	}
	return "", "", err
}

func readInitialClientFlight(conn net.Conn, reader io.Reader, timeout time.Duration) ([]byte, error) {
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()

	buf := make([]byte, 4096)
	n, err := reader.Read(buf)
	if err != nil {
		if ne, ok := err.(net.Error); ok && ne.Timeout() && n == 0 {
			return nil, nil
		}
		return buf[:n], err
	}
	data := append([]byte(nil), buf[:n]...)
	// If this looks like a TLS Handshake record (0x16, version 0x03 0x00..0x04),
	// ensure we capture the complete ClientHello record (e.g. PQ hybrid ~1800 bytes)
	// before forwarding so it can be replayed cleanly on upstream fallback.
	if len(data) >= 5 && data[0] == 0x16 && data[1] == 0x03 && data[2] <= 0x04 {
		recordLen := int(data[3])<<8 | int(data[4])
		totalLen := 5 + recordLen
		if recordLen > 0 && totalLen <= 32768 && len(data) < totalLen {
			rest := make([]byte, totalLen-len(data))
			if _, rerr := io.ReadFull(reader, rest); rerr == nil {
				data = append(data, rest...)
			}
		}
	}
	return data, nil
}

func (p *proxyServer) handleConnect(w http.ResponseWriter, r *http.Request) {
	host, port, err := splitTarget(r.Host, "443")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	upstream, usedUpstream, err := p.dial(ctx, host, port)
	if err != nil {
		log.Printf("CONNECT %s:%s 失败: %v", host, port, err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		http.Error(w, "服务器不支持连接接管", http.StatusInternalServerError)
		return
	}
	client, buffered, err := hijacker.Hijack()
	if err != nil {
		_ = upstream.Close()
		return
	}

	if _, err := client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		_ = client.Close()
		_ = upstream.Close()
		return
	}

	var clientReader io.Reader = client
	if buffered.Reader.Buffered() > 0 {
		clientReader = io.MultiReader(buffered.Reader, client)
	}

	// If direct connection succeeded on an external fallback host, verify the
	// first handshake round-trip (e.g. TLS ClientHello -> ServerHello). When
	// DNS poisoning or DPI resets the direct connection before any server byte
	// arrives, transparently replay the buffered ClientHello via the local
	// upstream proxy so the very first request succeeds without error.
	if !usedUpstream && p.env == "external" && p.upstreamMode == "fallback" && !p.shouldBypassUpstream(host) && p.hasAvailableUpstream() {
		initial, readErr := readInitialClientFlight(client, clientReader, 1500*time.Millisecond)
		if readErr != nil && len(initial) == 0 {
			_ = client.Close()
			_ = upstream.Close()
			return
		}
		if len(initial) > 0 {
			_ = upstream.SetDeadline(time.Now().Add(3 * time.Second))
			_, writeErr := upstream.Write(initial)
			var serverFirst [4096]byte
			var n int
			var firstReadErr error
			if writeErr == nil {
				n, firstReadErr = upstream.Read(serverFirst[:])
			}
			_ = upstream.SetDeadline(time.Time{})

			isTLSClientHello := len(initial) >= 5 && initial[0] == 0x16 && initial[1] == 0x03 && initial[2] <= 0x04
			isTLSAlert := isTLSClientHello && n >= 5 && serverFirst[0] == 0x15

			if writeErr == nil && n > 0 && !isTLSAlert {
				if _, cerr := client.Write(serverFirst[:n]); cerr != nil {
					_ = client.Close()
					_ = upstream.Close()
					return
				}
			} else {
				triggerErr := writeErr
				if triggerErr == nil && isTLSAlert {
					triggerErr = errors.New("收到 TLS Alert")
				}
				if triggerErr == nil {
					triggerErr = firstReadErr
				}
				_ = upstream.Close()
				fbCtx, fbCancel := context.WithTimeout(context.Background(), 12*time.Second)
				upConn, upAddr, upErr := p.dialViaUpstream(fbCtx, host, port)
				fbCancel()
				if upErr != nil {
					log.Printf("CONNECT %s:%s 直连握手失败(%v)，本机代理回退失败: %v", host, port, triggerErr, upErr)
					_ = client.Close()
					return
				}
				if _, werr := upConn.Write(initial); werr != nil {
					_ = upConn.Close()
					_ = client.Close()
					return
				}
				p.markUpstreamHost(host)
				log.Printf("%s:%s -> 直连握手失败(%v)，已自动切换本机代理 %s", host, port, triggerErr, upAddr)
				upstream = upConn
			}
		}
	}

	done := make(chan struct{}, 1)
	go func() {
		_, _ = io.Copy(upstream, clientReader)
		if closer, ok := upstream.(interface{ CloseWrite() error }); ok {
			_ = closer.CloseWrite()
		}
		done <- struct{}{}
	}()

	_, _ = io.Copy(client, upstream)
	_ = client.Close()
	_ = upstream.Close()
	<-done
}

func (p *proxyServer) handleHTTP(w http.ResponseWriter, r *http.Request) {
	if !r.URL.IsAbs() {
		http.Error(w, "这不是代理请求", http.StatusBadRequest)
		return
	}
	host, port, err := splitTarget(r.URL.Host, "80")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	upstream, usedUpstream, err := p.dial(ctx, host, port)
	if err != nil {
		log.Printf("HTTP %s:%s 失败: %v", host, port, err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	out := r.Clone(r.Context())
	out.RequestURI = ""
	out.URL.Scheme = ""
	out.URL.Host = ""
	out.Header = r.Header.Clone()
	removeHopByHopHeaders(out.Header)
	out.Header.Set("Connection", "close")
	out.Close = true

	writeAndRead := func(conn net.Conn) (*http.Response, error) {
		if err := out.Write(conn); err != nil {
			return nil, err
		}
		reader := bufio.NewReader(conn)
		return http.ReadResponse(reader, out)
	}

	resp, err := writeAndRead(upstream)
	if err != nil && !usedUpstream && (r.Body == nil || r.ContentLength == 0) &&
		p.env == "external" && p.upstreamMode == "fallback" && !p.shouldBypassUpstream(host) && p.hasAvailableUpstream() {
		_ = upstream.Close()
		if upConn, upAddr, upErr := p.dialViaUpstream(ctx, host, port); upErr == nil {
			upstream = upConn
			resp, err = writeAndRead(upstream)
			if err == nil {
				p.markUpstreamHost(host)
				log.Printf("HTTP %s:%s -> 直连响应失败，已自动切换本机代理 %s", host, port, upAddr)
			}
		}
	}
	defer upstream.Close()
	if err != nil {
		log.Printf("HTTP %s:%s 转发或读取响应失败: %v", host, port, err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	removeHopByHopHeaders(resp.Header)
	for key, values := range resp.Header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func removeHopByHopHeaders(header http.Header) {
	for _, key := range []string{
		"Connection",
		"Proxy-Connection",
		"Proxy-Authorization",
		"Keep-Alive",
		"Te",
		"Trailer",
		"Transfer-Encoding",
		"Upgrade",
	} {
		header.Del(key)
	}
}
