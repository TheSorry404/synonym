package device

import (
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/TheSorry404/synonym/internal/engine"
)

// Searching works by shouting: a small UDP packet to everyone on the local
// network asks for a pairing number or a device, and only the machine that
// matches answers. The answer is a hint about where to connect, nothing more;
// who is really there is checked after connecting.

type search struct {
	App    string `json:"app"`
	Number string `json:"number,omitempty"`
	Device string `json:"device,omitempty"`
}

type found struct {
	App  string `json:"app"`
	Name string `json:"name"`
	Port int    `json:"port"`
}

// Found is a machine that answered a search.
type Found struct{ Name, Addr string }

const app = "synonym/1"

func answerSearches(ctx context.Context, port int, self *Identity) {
	conn, err := net.ListenPacket("udp4", ":"+strconv.Itoa(port))
	if err != nil {
		return // an address has to be typed, then
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	buf := make([]byte, 512)
	var next time.Time
	for {
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			time.Sleep(50 * time.Millisecond)
			continue
		}
		// Only neighbors get an answer, and not too many, so this cannot be
		// used to flood someone else.
		ip := from.(*net.UDPAddr).IP
		if !(ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()) || time.Now().Before(next) {
			continue
		}
		var q search
		if json.Unmarshal(buf[:n], &q) != nil || q.App != app {
			continue
		}
		match := q.Device != "" && q.Device == self.ID
		if o := currentOffer(); q.Number != "" && o != nil {
			_, number, _ := ParseCode(o.Code)
			match = match || number == q.Number
		}
		if !match {
			continue
		}
		next = time.Now().Add(20 * time.Millisecond)
		data, _ := json.Marshal(found{app, engine.MachineName(), port})
		conn.WriteTo(data, from)
	}
}

// Search asks the local network for a machine that waits under a pairing number,
// or for a certain device.
func Search(ctx context.Context, number, device string) []Found {
	conn, err := net.ListenPacket("udp4", ":0")
	if err != nil {
		return nil
	}
	defer conn.Close()
	question, _ := json.Marshal(search{app, number, device})
	targets := broadcastAddrs()
	var out []Found
	seen := map[string]bool{}
	buf := make([]byte, 512)
	for range 3 { // packets get lost
		for _, ip := range targets {
			conn.WriteTo(question, &net.UDPAddr{IP: ip, Port: DefaultPort})
		}
		until := time.Now().Add(700 * time.Millisecond)
		conn.SetReadDeadline(until)
		for time.Now().Before(until) {
			n, from, err := conn.ReadFrom(buf)
			if ctx.Err() != nil {
				return out
			}
			if err != nil {
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					break
				}
				continue // Windows reports unreachable targets here
			}
			var f found
			if json.Unmarshal(buf[:n], &f) != nil || f.App != app || f.Port < 1 || f.Port > 65535 {
				continue
			}
			addr := net.JoinHostPort(from.(*net.UDPAddr).IP.String(), strconv.Itoa(f.Port))
			if !seen[addr] {
				seen[addr] = true
				out = append(out, Found{clean(f.Name), addr})
			}
		}
		if len(out) > 0 {
			break
		}
	}
	return out
}

// broadcastAddrs returns the address that reaches everyone on each network this
// machine is on, and the machine itself.
func broadcastAddrs() []net.IP {
	out := []net.IP{net.IPv4bcast, net.IPv4(127, 0, 0, 1)}
	for _, n := range localNets() {
		ip, mask := n.IP.To4(), n.Mask
		b := make(net.IP, 4)
		for i := range b {
			b[i] = ip[i] | ^mask[i]
		}
		out = append(out, b)
	}
	return out
}

func localNets() []*net.IPNet {
	var out []*net.IPNet
	eachNet(func(_ net.Interface, n *net.IPNet) { out = append(out, n) })
	return out
}

func eachNet(f func(net.Interface, *net.IPNet)) {
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && len(n.Mask) == 4 && n.IP.IsGlobalUnicast() {
				f(i, n)
			}
		}
	}
}

var (
	// Addresses from providers that have too few of them, and of some VPNs.
	shared = netip.MustParsePrefix("100.64.0.0/10")
	// Proxy programs invent addresses in this range.
	invented = netip.MustParsePrefix("198.18.0.0/15")
	// Networks between a machine and its own containers or virtual machines.
	inside = regexp.MustCompile(`(?i)^(docker|podman|br-|veth|virbr|lxc|lxd|cni|cali|flannel|kube|vmnet|vmware|vboxnet|virtualbox)`)
)

// Private reports whether an address only means something on its own network.
func Private(host string) bool {
	ip, err := netip.ParseAddr(host)
	return err == nil && (ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLoopback() || shared.Contains(ip))
}

// Addresses returns where other machines on the same networks can reach this one,
// the most likely address first. A server in a data center often does not know
// its public address; see PublicAddress.
func Addresses() []string {
	var out []string
	add := func(ip net.IP) {
		a, _ := netip.AddrFromSlice(ip)
		if a = a.Unmap(); a.IsGlobalUnicast() && !invented.Contains(a) && !slices.Contains(out, a.String()) {
			out = append(out, a.String())
		}
	}
	// Connecting a UDP socket sends nothing; it only makes the system choose
	// the interface it would use.
	chosen := func(network, somewhere string) {
		if conn, err := net.Dial(network, somewhere); err == nil {
			add(conn.LocalAddr().(*net.UDPAddr).IP)
			conn.Close()
		}
	}
	chosen("udp4", "192.0.2.1:9")
	eachNet(func(i net.Interface, n *net.IPNet) {
		if !inside.MatchString(i.Name) {
			add(n.IP)
		}
	})
	if len(out) == 0 {
		chosen("udp6", "[2001:db8::1]:9")
	}
	return out
}
