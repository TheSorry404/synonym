package device

import (
	"bytes"
	"errors"
	"math/big"
	"math/rand/v2"
	"net"
	"net/netip"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func randomInvite(r *rand.Rand) *Invite {
	some := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(r.Uint32())
		}
		return b
	}
	in := &Invite{Seed: some(seedSize), Port: DefaultPort}
	for range r.IntN(4) {
		in.Addrs = append(in.Addrs, net.IP(some(4)).String())
	}
	if r.IntN(3) == 0 {
		in.Addrs = append(in.Addrs, "blog.example.com", "2001:db8::7")
	}
	if r.IntN(3) == 0 {
		in.Port = 1 + r.IntN(65535)
	}
	if r.IntN(3) > 0 {
		in.SSH = &SSH{User: []string{"root", "ubuntu", "me.too-1"}[r.IntN(3)], Port: 22, Host: some(hostSize), Door: r.IntN(2) == 0}
		if r.IntN(2) == 0 {
			in.SSH.Port = 1 + r.IntN(65535)
		}
	}
	return in
}

func TestInvite(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	word := regexp.MustCompile(`^[0-9A-Za-z]+$`)
	for range 2000 {
		in := randomInvite(r)
		code := in.String()
		if !word.MatchString(code) {
			t.Fatalf("%s cannot be selected with a double click", code)
		}
		got, err := ParseInvite(code)
		if err != nil || !reflect.DeepEqual(got, in) {
			t.Fatalf("%+v %+v\nbecame %+v %+v\n%v", in, in.SSH, got, got.SSH, err)
		}
		// Part of a code, or one with a wrong letter, is noticed.
		at := r.IntN(len(code))
		for _, bad := range []string{code[:at], code[at+1:], code[:at] + "x" + code[at+1:], code + "0", strings.ToLower(code)} {
			if bad == code {
				continue
			}
			if got, err := ParseInvite(bad); err == nil {
				t.Fatalf("%s was accepted instead of %s: %+v", bad, code, got)
			}
		}
	}
	in := &Invite{Seed: bytes.Repeat([]byte{255}, seedSize), Addrs: []string{"172.16.0.6", "203.0.113.180"}, Port: DefaultPort,
		SSH: &SSH{User: "ubuntu", Port: 22, Host: []byte{255, 255, 255, 255}, Door: true}}
	if line := "  syn join " + in.String(); len(line) > 80 {
		t.Errorf("%d characters do not fit into a line:\n%s", len(line), line)
	}
}

// TestInviteForm keeps codes readable for later versions. If this fails, the
// version in the code has to change.
func TestInviteForm(t *testing.T) {
	const code = "3IippuUalaAX8CnVLD18pRbgJPaF6GheJFUmrWkRiIYEYd6n2bnxQR9v4uUspH0zI2"
	want := &Invite{
		Seed:  []byte("0123456789abcdef"),
		Addrs: []string{"10.0.0.1", "203.0.113.9", "x.example"},
		Port:  DefaultPort,
		SSH:   &SSH{User: "me", Port: 2222, Host: []byte{1, 2, 3, 4}, Door: true},
	}
	if got := want.String(); got != code {
		t.Errorf("got %s", got)
	}
	if got, err := ParseInvite(code); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, %v", got, err)
	}
	if got := shortCode(want.Seed); got != "98-falcon-apple" {
		t.Errorf("the short code of this seed was a different one: %s", got)
	}
}

// encode makes a code from raw contents, with a correct checksum.
func encode(data []byte) string {
	return new(big.Int).SetBytes(append(data, checksum(data)...)).Text(62)
}

func TestHostileInvites(t *testing.T) {
	head := func(flags byte) []byte {
		return append([]byte{inviteVersion | flags}, bytes.Repeat([]byte{7}, seedSize)...)
	}
	for name, data := range map[string][]byte{
		"an option as user":      append(append(head(flagSSH), 1, 2, 3, 4), "-oProxyCommand=evil"...),
		"no user":                append(head(flagSSH), 1, 2, 3, 4),
		"an option as host":      append(head(0), "   -oProxyCommand=evil"...),
		"a command as host":      append(head(0), "   x;reboot"...),
		"a user in the host":     append(head(0), "   root@example.com"...),
		"a line break":           append(head(0), "   a\nb"...),
		"a port that is none":    append(head(0), "  70000"...),
		"a negative port":        append(head(0), "  -1"...),
		"a missing address":      append(head(2), 1, 2, 3, 4),
		"a missing host key":     append(head(flagSSH), 1, 2),
		"an address with a zone": append(head(0), "   fe80::1%eth0"...),
	} {
		if got, err := ParseInvite(encode(data)); err == nil {
			t.Errorf("%s was accepted: %+v %+v", name, got, got.SSH)
		}
	}
	newer := head(0)
	newer[0] += 1 << 4
	if _, err := ParseInvite(encode(newer)); !errors.Is(err, ErrNewerInvite) {
		t.Errorf("a code of a later version: %v", err)
	}
	for _, s := range []string{"", "7-tiger-piano", "192.168.1.20", strings.Repeat("9", 24), strings.Repeat("z", 901), "-" + strings.Repeat("9", 60)} {
		if _, err := ParseInvite(s); !errors.Is(err, ErrNoInvite) {
			t.Errorf("%q: %v", s, err)
		}
	}
}

func FuzzParseInvite(f *testing.F) {
	r := rand.New(rand.NewPCG(3, 4))
	for range 20 {
		n, _ := new(big.Int).SetString(randomInvite(r).String(), 62)
		all := n.Bytes()
		f.Add(all[:len(all)-2])
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) == 0 || data[0] == 0 || len(data) > 600 {
			return
		}
		in, err := ParseInvite(encode(data))
		if err != nil {
			return
		}
		for _, a := range in.Addrs {
			if !IsHost(a) {
				t.Errorf("address %q", a)
			}
		}
		if in.SSH != nil && !userForm.MatchString(in.SSH.User) {
			t.Errorf("user %q", in.SSH.User)
		}
		again, err := ParseInvite(in.String())
		if err != nil || !reflect.DeepEqual(again, in) {
			t.Errorf("%+v became %+v, %v", in, again, err)
		}
	})
}

func TestAddresses(t *testing.T) {
	for _, a := range Addresses() {
		if ip, err := netip.ParseAddr(a); err != nil || ip.IsLoopback() {
			t.Errorf("%q", a)
		}
	}
	for host, want := range map[string]bool{
		"192.168.1.5": true, "10.1.2.3": true, "172.16.0.6": true, "100.100.1.1": true, "169.254.1.1": true, "127.0.0.1": true, "fd00::1": true,
		"203.0.113.180": false, "2001:db8::1": false, "example.com": false,
	} {
		if got := Private(host); got != want {
			t.Errorf("%s: private is %v", host, got)
		}
	}
	for said, want := range map[string]string{
		"203.0.113.9": "203.0.113.9", "192.168.1.1": "", "": "", "<html>": "", "0.0.0.0": "", "2001:db8::1": "", "203.0.113.9 x": "",
	} {
		if got := publicOnly(said); got != want {
			t.Errorf("%q: %q", said, got)
		}
	}
}
