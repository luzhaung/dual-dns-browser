package proxy

import (
	"errors"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"time"
)

const egressRefreshTTL = 5 * time.Second

type egressBinding struct {
	name string
	ip   net.IP
}

type egressTracker struct {
	mu      sync.Mutex
	detect  func() *egressBinding
	binding *egressBinding
	checked time.Time
}

func newEgressTracker() *egressTracker {
	tracker := &egressTracker{detect: detectEgressBinding}
	tracker.refreshLocked(false)
	return tracker
}

func (t *egressTracker) current() *egressBinding {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.checked.IsZero() || time.Since(t.checked) >= egressRefreshTTL {
		t.refreshLocked(true)
	}
	return t.binding
}

func (t *egressTracker) refresh() *egressBinding {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.refreshLocked(true)
}

func (t *egressTracker) refreshLocked(logChanges bool) *egressBinding {
	prev := t.binding
	next := t.detect()
	t.binding = next
	t.checked = time.Now()
	if logChanges && !sameEgressBinding(prev, next) {
		log.Printf("外网出口网卡已更新: %s -> %s", formatEgressBinding(prev), formatEgressBinding(next))
	}
	return t.binding
}

func sameEgressBinding(a, b *egressBinding) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.name == b.name && a.ip.Equal(b.ip)
}

func formatEgressBinding(b *egressBinding) string {
	if b == nil || b.ip == nil {
		return "无物理网卡（系统默认路由）"
	}
	return b.name + " (" + b.ip.String() + ")"
}

func isBindError(err error) bool {
	if err == nil {
		return false
	}
	var sysErr *os.SyscallError
	if errors.As(err, &sysErr) && strings.EqualFold(sysErr.Syscall, "bind") {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "bind:") ||
		strings.Contains(msg, "can't assign requested address") ||
		strings.Contains(msg, "cannot assign requested address") ||
		strings.Contains(msg, "not valid in its context")
}

func isNetworkRouteError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "network is unreachable") ||
		strings.Contains(msg, "no route to host") ||
		strings.Contains(msg, "network is down") ||
		strings.Contains(msg, "host is unreachable") ||
		strings.Contains(msg, "unreachable network") ||
		strings.Contains(msg, "unreachable host")
}

func (b *egressBinding) udpAddr() *net.UDPAddr {
	if b == nil || b.ip == nil {
		return nil
	}
	return &net.UDPAddr{IP: b.ip}
}

func (b *egressBinding) tcpAddr() *net.TCPAddr {
	if b == nil || b.ip == nil {
		return nil
	}
	return &net.TCPAddr{IP: b.ip}
}

func sameIPFamily(a, b net.IP) bool {
	return (a.To4() != nil) == (b.To4() != nil)
}

// detectEgressBinding finds the physical adapter used for normal internet
// access. Binding outbound sockets to its address keeps external traffic away
// from a VPN/TUN adapter and from host-name overrides such as /etc/hosts.
func detectEgressBinding() *egressBinding {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil
	}

	type candidate struct {
		name  string
		ip    net.IP
		score int
	}
	var best *candidate
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if isVirtualInterface(iface.Name) {
			continue
		}
		addresses, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, address := range addresses {
			ipNet, ok := address.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipNet.IP.To4()
			if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
				continue
			}
			item := &candidate{name: iface.Name, ip: ip, score: interfaceScore(iface.Name)}
			if best == nil || item.score > best.score {
				best = item
			}
			break
		}
	}
	if best == nil {
		return nil
	}
	return &egressBinding{name: best.name, ip: best.ip}
}

func isVirtualInterface(name string) bool {
	name = strings.ToLower(name)
	for _, prefix := range []string{
		"utun", "tun", "tap", "tailscale", "wg", "zt", "ipsec", "ppp",
		"bridge", "vmnet", "vmenet", "vboxnet", "docker", "veth", "br-",
		"awdl", "llw", "anpi", "ap1", "gif", "stf", "lo",
	} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func interfaceScore(name string) int {
	lower := strings.ToLower(name)
	switch {
	case lower == "en0":
		return 100
	case strings.HasPrefix(lower, "en"):
		return 90
	case lower == "wi-fi" || lower == "wifi" || lower == "wlan":
		return 95
	case lower == "ethernet":
		return 85
	case strings.HasPrefix(lower, "eth") || strings.HasPrefix(lower, "wlan"):
		return 80
	default:
		return 10
	}
}
