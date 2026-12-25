//go:build windows

package proxy

import (
	"net"
	"strings"

	"golang.org/x/sys/windows/registry"
)

func systemHTTPProxyConfig() systemProxyConfig {
	key, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Internet Settings`, registry.QUERY_VALUE)
	if err != nil {
		return systemProxyConfig{}
	}
	defer key.Close()

	var bypass []string
	if override, _, err := key.GetStringValue("ProxyOverride"); err == nil && override != "" {
		for _, part := range strings.FieldsFunc(override, func(r rune) bool { return r == ';' || r == ',' }) {
			if entry := strings.TrimSpace(part); entry != "" {
				bypass = append(bypass, entry)
			}
		}
	}

	enabled, _, err := key.GetIntegerValue("ProxyEnable")
	if err != nil || enabled == 0 {
		return systemProxyConfig{Bypass: bypass}
	}
	server, _, err := key.GetStringValue("ProxyServer")
	if err != nil {
		return systemProxyConfig{Bypass: bypass}
	}
	return systemProxyConfig{
		Addr:   parseWindowsProxy(server),
		Bypass: bypass,
	}
}

func parseWindowsProxy(server string) string {
	server = strings.TrimSpace(server)
	if server == "" {
		return ""
	}
	httpProxy := ""
	httpsProxy := ""
	for _, part := range strings.Split(server, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		lower := strings.ToLower(part)
		if strings.HasPrefix(lower, "http=") {
			httpProxy = strings.TrimSpace(part[5:])
		}
		if strings.HasPrefix(lower, "https=") {
			httpsProxy = strings.TrimSpace(part[6:])
		}
	}
	if httpProxy != "" {
		return httpProxy
	}
	if httpsProxy != "" {
		return httpsProxy
	}
	if strings.Contains(server, "=") {
		return ""
	}
	if _, _, err := net.SplitHostPort(server); err != nil {
		return ""
	}
	return server
}
