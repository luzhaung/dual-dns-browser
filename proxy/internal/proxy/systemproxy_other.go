//go:build !darwin && !windows

package proxy

func systemHTTPProxyConfig() systemProxyConfig {
	return systemProxyConfig{}
}
