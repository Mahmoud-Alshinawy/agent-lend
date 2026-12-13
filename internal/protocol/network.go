package protocol

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/platform"
)

const tailscaleDetectTimeout = 3 * time.Second

// cgnatPrefix is 100.64.0.0/10 (Tailscale IPv4 range), excluded from LAN IP detection.
var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

// DetectedEndpoints holds auto-detected LAN and Tailscale addresses for the local host.
type DetectedEndpoints struct {
	LANIPs          []string
	PreferredLAN    string
	TailscaleIP     string
	TailscaleDNS    string
	TailscaleOnline bool
}

// FormatEndpoint formats host and port as a host:port endpoint string.
func FormatEndpoint(host string, port int) string {
	if host == "" {
		return ""
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// DetectEndpoints auto-detects local LAN IPv4 addresses and Tailscale status.
func DetectEndpoints(ctx context.Context) DetectedEndpoints {
	return detectEndpoints(
		ctx,
		runtime.GOOS,
		localIPv4Addrs,
		exec.LookPath,
		os.Stat,
		os.Getenv,
		runCommandOutput,
	)
}

func detectEndpoints(
	ctx context.Context,
	goos string,
	listAddrs func() ([]netip.Addr, error),
	lookPath func(string) (string, error),
	stat func(string) (os.FileInfo, error),
	getenv func(string) string,
	runCmd func(ctx context.Context, name string, args ...string) ([]byte, error),
) DetectedEndpoints {
	var out DetectedEndpoints

	if addrs, err := listAddrs(); err == nil {
		out.LANIPs, out.PreferredLAN = selectLANIPs(addrs)
	}

	bin, ok := FindTailscaleBinary(goos, lookPath, stat, getenv)
	if !ok {
		return out
	}

	tctx, cancel := context.WithTimeout(ctx, tailscaleDetectTimeout)
	defer cancel()

	raw, err := runCmd(tctx, bin, "status", "--json")
	if err != nil {
		return out
	}
	ip, dns, online, err := ParseTailscaleStatus(raw)
	if err != nil {
		return out
	}
	out.TailscaleIP = ip
	out.TailscaleDNS = dns
	out.TailscaleOnline = online
	return out
}

// FindTailscaleBinary locates the tailscale CLI across Linux, macOS, and Windows standard paths.
func FindTailscaleBinary(
	goos string,
	lookPath func(string) (string, error),
	stat func(string) (os.FileInfo, error),
	getenv func(string) string,
) (string, bool) {
	if p, err := lookPath("tailscale"); err == nil && p != "" {
		return p, true
	}

	var candidates []string
	switch goos {
	case "darwin":
		candidates = []string{
			"/Applications/Tailscale.app/Contents/MacOS/Tailscale",
			"/opt/homebrew/bin/tailscale",
			"/usr/local/bin/tailscale",
		}
	case "windows":
		if pf := getenv("ProgramFiles"); pf != "" {
			candidates = append(candidates, filepath.Join(pf, "Tailscale", "tailscale.exe"))
		}
		if pfx86 := getenv("ProgramFiles(x86)"); pfx86 != "" {
			candidates = append(candidates, filepath.Join(pfx86, "Tailscale", "tailscale.exe"))
		}
		if local := getenv("LocalAppData"); local != "" {
			candidates = append(candidates, filepath.Join(local, "Tailscale", "tailscale.exe"))
		}
	default:
		candidates = []string{
			"/usr/bin/tailscale",
			"/usr/local/bin/tailscale",
		}
	}

	for _, c := range candidates {
		if info, err := stat(c); err == nil && !info.IsDir() {
			return c, true
		}
	}
	return "", false
}

type tailscaleStatusJSON struct {
	BackendState string `json:"BackendState"`
	Self         *struct {
		TailscaleIPs []string `json:"TailscaleIPs"`
		DNSName      string   `json:"DNSName"`
		Online       bool     `json:"Online"`
	} `json:"Self"`
}

// ParseTailscaleStatus parses the output of `tailscale status --json`.
func ParseTailscaleStatus(data []byte) (ip, dns string, online bool, err error) {
	var st tailscaleStatusJSON
	if err := json.Unmarshal(data, &st); err != nil {
		return "", "", false, fmt.Errorf("parse tailscale status: %w", err)
	}
	if st.Self == nil {
		return "", "", false, nil
	}
	for _, candidate := range st.Self.TailscaleIPs {
		addr, err := netip.ParseAddr(candidate)
		if err != nil {
			continue
		}
		if addr.Is4() {
			ip = addr.String()
			break
		}
		if ip == "" {
			ip = addr.String()
		}
	}
	dns = strings.TrimSuffix(st.Self.DNSName, ".")
	online = strings.EqualFold(st.BackendState, "Running") && (st.Self.Online || ip != "")
	return ip, dns, online, nil
}

func selectLANIPs(addrs []netip.Addr) (all []string, preferred string) {
	var privateIPs []string
	var otherIPs []string

	for _, addr := range addrs {
		if !addr.Is4() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
			continue
		}
		if cgnatPrefix.Contains(addr) {
			continue
		}
		s := addr.String()
		if addr.IsPrivate() {
			privateIPs = append(privateIPs, s)
		} else {
			otherIPs = append(otherIPs, s)
		}
	}

	all = append(privateIPs, otherIPs...)
	if len(all) > 0 {
		preferred = all[0]
	}
	return all, preferred
}

func localIPv4Addrs() ([]netip.Addr, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil {
				continue
			}
			if addr, ok := netip.AddrFromSlice(ip); ok {
				out = append(out, addr.Unmap())
			}
		}
	}
	// Ask the OS which local address it would use off-link. Connecting a
	// UDP socket to a documentation address sends no packets. Only reorder
	// enumerated addresses; selectLANIPs still applies its normal exclusions.
	if conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 443}); err == nil {
		preferRoute(out, conn.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap())
		_ = conn.Close()
	}
	return out, nil
}

func preferRoute(addrs []netip.Addr, source netip.Addr) {
	for i, a := range addrs {
		if a == source {
			copy(addrs[1:i+1], addrs[:i])
			addrs[0] = source
			return
		}
	}
}

func runCommandOutput(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	platform.BackgroundCommand(cmd)
	return cmd.Output()
}
