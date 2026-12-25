//go:build darwin

package proxy

import (
	"net"
	"os/exec"
	"strings"
)

func systemHTTPProxyConfig() systemProxyConfig {
	output, err := exec.Command("scutil", "--proxy").Output()
	if err != nil {
		return systemProxyConfig{}
	}

	values := make(map[string]string)
	var bypass []string
	inExceptions := false
	for _, rawLine := range strings.Split(string(output), "\n") {
		line := strings.TrimSpace(rawLine)
		if inExceptions {
			if line == "}" {
				inExceptions = false
				continue
			}
			if _, val, ok := strings.Cut(line, ":"); ok {
				if entry := strings.TrimSpace(val); entry != "" {
					bypass = append(bypass, entry)
				}
			}
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k := strings.TrimSpace(key)
		v := strings.TrimSpace(value)
		if k == "ExceptionsList" && strings.Contains(v, "{") {
			inExceptions = true
			continue
		}
		values[k] = v
	}

	host := values["HTTPSProxy"]
	port := values["HTTPSPort"]
	enabled := values["HTTPSEnable"] == "1"
	if host == "" || port == "" || !enabled {
		host = values["HTTPProxy"]
		port = values["HTTPPort"]
		enabled = values["HTTPEnable"] == "1"
	}
	addr := ""
	if host != "" && port != "" && enabled {
		addr = net.JoinHostPort(host, port)
	}
	return systemProxyConfig{
		Addr:   addr,
		Bypass: bypass,
	}
}
