package transport

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/TheSorry404/synonym/internal/device"
	"github.com/TheSorry404/synonym/internal/replica"
)

// Known returns links to the machine that made a code if this machine has been
// there before, which ssh notes down in ~/.ssh/known_hosts. The other machine is
// recognized by its host key. The name found there is better than any address in the
// code: ssh trusts it already, and everything in ~/.ssh/config that belongs to it
// applies.
func Known(ctx context.Context, in *device.Invite) []*replica.Link {
	home, err := os.UserHomeDir()
	if err != nil || in.SSH == nil {
		return nil
	}
	dir := filepath.Join(home, ".ssh")
	hosts, _ := os.ReadFile(filepath.Join(dir, "known_hosts"))
	config, _ := os.ReadFile(filepath.Join(dir, "config"))
	places := knownAs(string(hosts), string(config), in.SSH.Host, in.Addrs)

	// The names can be old, or lead to something in front of the server by now.
	// Waiting for one after the other would take long, so ask all of them at once
	// who is there. After the first answer, the others get just a moment.
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	right := make([]bool, len(places))
	var wg sync.WaitGroup
	for i, p := range places {
		wg.Go(func() {
			if right[i] = in.SSH.Leads(ctx, p.at()); right[i] {
				time.AfterFunc(300*time.Millisecond, cancel)
			}
		})
	}
	wg.Wait()
	// Only ssh itself knows how to get past a proxy.
	proxies := strings.Contains(strings.ToLower(string(config)), "proxy")
	var out []*replica.Link
	for i, p := range places {
		if right[i] || proxies && p.name != p.host {
			if link, err := ssh(p.target(in.SSH.User), p.name, ""); err == nil {
				out = append(out, link)
			}
		}
	}
	return out
}

// place is a server in known_hosts.
type place struct {
	name string // what ssh should be told
	host string // where that leads, as far as known_hosts tells
	port string // empty if it is the usual one
}

func (p place) at() string { return net.JoinHostPort(p.host, cmp.Or(p.port, "22")) }

func (p place) target(user string) string {
	if p.port == "" || p.name != p.host { // the configuration has the port, too
		return user + "@" + p.name
	}
	return (&url.URL{Scheme: "ssh", User: url.User(user), Host: p.at()}).String()
}

// knownAs looks for a host key, given by the beginning of its SHA-256. It returns
// what the ssh configuration calls the host, then other names, then addresses. Many
// systems store the names as hashes. Those can only be recognized, so the addresses
// from the code and all hosts from the configuration are tried.
func knownAs(hosts, config string, key []byte, addrs []string) []place {
	aliases, configured := hostsIn(config)
	candidates := append(slices.Clone(addrs), configured...)
	var short, names, numbers []place
	add := func(list *[]place, p place) {
		// All of this ends up on the command line of ssh.
		if device.IsHost(p.name) && device.IsHost(p.host) && !slices.Contains(*list, p) {
			*list = append(*list, p)
		}
	}
	found := func(name string) {
		host, port := name, ""
		if h, p, err := net.SplitHostPort(name); err == nil {
			host, port = h, p
		}
		for _, alias := range aliases[strings.ToLower(host)] {
			add(&short, place{alias, host, port})
		}
		if _, err := netip.ParseAddr(host); err == nil {
			add(&numbers, place{host, host, port})
		} else {
			add(&names, place{host, host, port})
		}
	}
	for line := range strings.Lines(hosts) {
		f := strings.Fields(line)
		if len(f) < 3 || f[0][0] == '#' || f[0][0] == '@' { // revoked keys and authorities
			continue
		}
		blob, err := base64.StdEncoding.DecodeString(f[2])
		if sum := sha256.Sum256(blob); err != nil || len(key) == 0 || !bytes.HasPrefix(sum[:], key) {
			continue
		}
		if salted, ok := strings.CutPrefix(f[0], "|1|"); ok {
			for _, c := range candidates {
				if hashedAs(salted, c) {
					found(c)
				}
			}
			continue
		}
		for name := range strings.SplitSeq(f[0], ",") {
			if !strings.ContainsAny(name, "*?!") {
				found(name)
			}
		}
	}
	all := slices.Concat(short, names, numbers)
	return all[:min(len(all), 12)]
}

// hostsIn reads an ssh configuration: what it calls each host, and all names and
// addresses in it.
func hostsIn(config string) (aliases map[string][]string, all []string) {
	aliases = map[string][]string{}
	var current []string
	for line := range strings.Lines(config) {
		f := strings.FieldsFunc(line, func(c rune) bool { return c <= ' ' || c == '=' || c == '"' })
		if len(f) < 2 {
			continue
		}
		switch strings.ToLower(f[0]) {
		case "host":
			current = nil
			for _, name := range f[1:] {
				if !strings.ContainsAny(name, "*?!") {
					current = append(current, name)
				}
			}
			all = append(all, current...)
		case "match":
			current = nil
		case "hostname":
			host := strings.ToLower(f[1])
			aliases[host] = append(aliases[host], current...)
			all = append(all, f[1])
		}
	}
	return aliases, all
}

func hashedAs(salted, name string) bool {
	salt, hash, _ := strings.Cut(salted, "|")
	s, err1 := base64.StdEncoding.DecodeString(salt)
	h, err2 := base64.StdEncoding.DecodeString(hash)
	m := hmac.New(sha1.New, s)
	m.Write([]byte(name))
	return err1 == nil && err2 == nil && hmac.Equal(m.Sum(nil), h)
}
