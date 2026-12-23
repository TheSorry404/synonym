package device

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"io"
	"math/big"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Invite is all that another machine needs to find this one and to be let in.
// People pass it on as one long code.
type Invite struct {
	Seed  []byte
	Addrs []string // where this machine may be: addresses and names
	Port  int      // where it listens itself
	SSH   *SSH     // nil if it has no ssh server
}

// SSH says how to use the ssh server of the machine that waits.
type SSH struct {
	User string
	Port int
	// Host is the beginning of the host key's SHA-256. The other machine may
	// know this server already and have a login of its own.
	Host []byte
	// Door means that the code itself can log in; see door.go.
	Door bool
}

const hostSize = 4

// The long code is a number written with digits and letters, so that a double
// click selects all of it and no shell minds it. The number consists of
//
//	1 byte    version, and flags for what follows
//	16 bytes  seed
//	4 bytes   for each IPv4 address
//	4 bytes   host key, if there is an ssh server
//	text      user, ssh port, port, other addresses; what is usual is left out
//	2 bytes   checksum, to notice when part of the code was not copied
//
// It has to fit into a line of 80 characters.

const (
	inviteVersion = 1 << 4
	flagAddrs     = 3
	flagSSH       = 1 << 2
	flagDoor      = 1 << 3
	sshPort       = 22
)

func checksum(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:2]
}

func (in *Invite) String() string {
	head, rest := byte(inviteVersion), []string{"", "", ""}
	data := append([]byte{0}, in.Seed...)
	for _, a := range in.Addrs {
		if ip, err := netip.ParseAddr(a); err == nil && ip.Is4() && head&flagAddrs < flagAddrs {
			head++
			data = append(data, ip.AsSlice()...)
		} else {
			rest = append(rest, a)
		}
	}
	number := func(n, usual int) string {
		if n == usual {
			return ""
		}
		return strconv.Itoa(n)
	}
	if s := in.SSH; s != nil {
		head |= flagSSH
		if s.Door {
			head |= flagDoor
		}
		data = append(data, s.Host...)
		rest[0], rest[1] = s.User, number(s.Port, sshPort)
	}
	rest[2] = number(in.Port, DefaultPort)
	data[0] = head
	data = append(data, strings.TrimRight(strings.Join(rest, " "), " ")...)
	return new(big.Int).SetBytes(append(data, checksum(data)...)).Text(62)
}

// Reasons why something is not a long code.
var (
	ErrNoInvite    = errors.New("this is not a code from syn pair")
	ErrCutOff      = errors.New("this code is not complete. Copy the whole line that syn pair shows")
	ErrNewerInvite = errors.New("this code comes from a newer version of synonym; update this machine first")
)

var (
	inviteForm = regexp.MustCompile(`^[0-9A-Za-z]{25,900}$`)
	userForm   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+@-]{0,99}$`)
	nameForm   = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_.-]{0,252})$`)
)

// IsHost reports whether s can be the name or address of a machine. What comes
// out of a code ends up on the command line of ssh, so this is strict.
func IsHost(s string) bool {
	ip, err := netip.ParseAddr(s)
	return err == nil && ip.Zone() == "" || nameForm.MatchString(s)
}

// ParseInvite reads a long code.
func ParseInvite(code string) (*Invite, error) {
	if !inviteForm.MatchString(code) {
		return nil, ErrNoInvite
	}
	n, _ := new(big.Int).SetString(code, 62)
	all := n.Bytes()
	if len(all) < 1+seedSize+2 {
		return nil, ErrCutOff
	}
	data, sum := all[:len(all)-2], all[len(all)-2:]
	if !bytes.Equal(checksum(data), sum) {
		return nil, ErrCutOff
	}
	head := data[0]
	if head&^15 != inviteVersion {
		return nil, ErrNewerInvite
	}
	data = data[1:]
	short := false
	take := func(n int) []byte {
		if short = short || len(data) < n; short {
			return nil
		}
		part := data[:n:n]
		data = data[n:]
		return part
	}
	in := &Invite{Seed: take(seedSize), Port: DefaultPort}
	for range head & flagAddrs {
		if ip, ok := netip.AddrFromSlice(take(4)); ok {
			in.Addrs = append(in.Addrs, ip.String())
		}
	}
	if head&flagSSH != 0 {
		in.SSH = &SSH{Port: sshPort, Host: take(hostSize), Door: head&flagDoor != 0}
	}
	if short {
		return nil, ErrNoInvite
	}
	rest := append(strings.Split(string(data), " "), "", "")
	port := func(s string, p *int) bool {
		if s == "" {
			return true
		}
		n, err := strconv.Atoi(s)
		*p = n
		return err == nil && n > 0 && n < 1<<16
	}
	ok := port(rest[2], &in.Port)
	if in.SSH != nil {
		in.SSH.User = rest[0]
		ok = ok && userForm.MatchString(rest[0]) && port(rest[1], &in.SSH.Port)
	}
	for _, a := range rest[3:] {
		if a != "" {
			ok = ok && IsHost(a)
			in.Addrs = append(in.Addrs, a)
		}
	}
	if !ok {
		return nil, ErrNoInvite
	}
	return in, nil
}

// Machines that tell everyone who asks from which address they came. Two, run by
// different companies, in case one does not answer.
var addressServices = []string{"checkip.amazonaws.com", "icanhazip.com"}

// PublicAddress finds out which address this machine has on the internet. In a
// data center or behind a router it does not know that itself. It returns "" if
// nobody could tell.
func PublicAddress(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	answers := make(chan string, len(addressServices))
	for _, host := range addressServices {
		go func() { answers <- askAddress(ctx, host) }()
	}
	for range addressServices {
		if a := <-answers; a != "" {
			return a
		}
	}
	return ""
}

// askAddress makes the simplest possible web request. It does not use a proxy,
// because then the answer would be the proxy's address.
func askAddress(ctx context.Context, host string) string {
	d := &tls.Dialer{}
	conn, err := d.DialContext(ctx, "tcp4", net.JoinHostPort(host, "443"))
	if err != nil {
		return ""
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	if _, err := io.WriteString(conn, "GET / HTTP/1.0\r\nHost: "+host+"\r\nUser-Agent: synonym\r\n\r\n"); err != nil {
		return ""
	}
	reply, _ := io.ReadAll(io.LimitReader(conn, 16<<10))
	_, body, _ := strings.Cut(string(reply), "\r\n\r\n")
	return publicOnly(strings.TrimSpace(body))
}

func publicOnly(s string) string {
	ip, err := netip.ParseAddr(s)
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || Private(s) {
		return ""
	}
	return ip.String()
}
