package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"
)

var (
	httpsURLMu        sync.Mutex
	httpsURLCached    string
	httpsURLCheckedAt time.Time
)

// tailscaleHTTPSURL is the address `tailscale serve` gives this app, from `tailscale serve status --json`: the
// web handler on port 443 that proxies `/` to the app's port. Rechecked at most once a minute until found, so
// `tailscale serve` set up later is picked up.
func tailscaleHTTPSURL() string {
	httpsURLMu.Lock()
	defer httpsURLMu.Unlock()
	if httpsURLCached != "" || time.Since(httpsURLCheckedAt) < time.Minute {
		return httpsURLCached
	}
	httpsURLCheckedAt = time.Now()
	executable := tailscaleExecutable()
	if executable == "" {
		return ""
	}
	result := runProcess(executable, []string{"serve", "status", "--json"}, "")
	if result.status != 0 {
		return ""
	}
	var status struct {
		Web map[string]struct {
			Handlers map[string]struct {
				Proxy string `json:"Proxy"`
			} `json:"Handlers"`
		} `json:"Web"`
	}
	if json.Unmarshal([]byte(result.output), &status) != nil {
		return ""
	}
	targets := map[string]bool{fmt.Sprintf("http://127.0.0.1:%d", port): true, fmt.Sprintf("http://localhost:%d", port): true}
	for hostPort, web := range status.Web {
		if strings.HasSuffix(hostPort, ":443") && targets[strings.TrimRight(web.Handlers["/"].Proxy, "/")] {
			httpsURLCached = "https://" + strings.TrimSuffix(hostPort, ":443")
			logEvent("tailscale serve url=" + httpsURLCached)
		}
	}
	return httpsURLCached
}

// parseMAC accepts aa:bb:cc:dd:ee:ff or aa-bb-cc-dd-ee-ff.
func parseMAC(value string) ([]byte, bool) {
	hex := strings.NewReplacer(":", "", "-", "").Replace(value)
	if len(hex) != 12 {
		return nil, false
	}
	mac := make([]byte, 6)
	for i := range mac {
		if _, err := fmt.Sscanf(hex[i*2:i*2+2], "%02x", &mac[i]); err != nil {
			return nil, false
		}
	}
	return mac, true
}

// sendWakeOnLAN sends a magic packet (6 x 0xFF, then the MAC 16 times) to UDP 7 and 9 on the limited broadcast
// address and on the broadcast address of every up IPv4 interface. Go enables SO_BROADCAST on UDP sockets.
func sendWakeOnLAN(mac []byte) ([]string, error) {
	packet := make([]byte, 0, 102)
	for i := 0; i < 6; i++ {
		packet = append(packet, 0xFF)
	}
	for i := 0; i < 16; i++ {
		packet = append(packet, mac...)
	}
	targets := []net.IP{net.IPv4bcast}
	interfaces, _ := net.Interfaces()
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addresses, _ := iface.Addrs()
		for _, address := range addresses {
			ipNet, ok := address.(*net.IPNet)
			if !ok || ipNet.IP.To4() == nil {
				continue
			}
			ip, mask := ipNet.IP.To4(), ipNet.Mask
			if len(mask) == 16 {
				mask = mask[12:]
			}
			broadcast := make(net.IP, 4)
			for i := range broadcast {
				broadcast[i] = ip[i] | ^mask[i]
			}
			duplicate := false
			for _, existing := range targets {
				duplicate = duplicate || existing.Equal(broadcast)
			}
			if !duplicate {
				targets = append(targets, broadcast)
			}
		}
	}
	connection, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	var sent []string
	var lastError error
	for _, target := range targets {
		for _, udpPort := range []int{7, 9} {
			if _, err := connection.WriteToUDP(packet, &net.UDPAddr{IP: target, Port: udpPort}); err != nil {
				lastError = err
			} else {
				sent = append(sent, fmt.Sprintf("%s:%d", target, udpPort))
			}
		}
	}
	if len(sent) == 0 {
		if lastError == nil {
			lastError = errors.New("no broadcast addresses")
		}
		return nil, lastError
	}
	return sent, nil
}
