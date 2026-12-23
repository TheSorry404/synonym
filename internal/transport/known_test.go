package transport

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	cryptossh "golang.org/x/crypto/ssh"

	"github.com/TheSorry404/synonym/internal/device"
)

const (
	hostKey  = "AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"
	otherKey = "AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJm"
)

func start(key string) []byte {
	blob, _ := base64.StdEncoding.DecodeString(key)
	sum := sha256.Sum256(blob)
	return sum[:4]
}

func hashed(name string) string {
	m := hmac.New(sha1.New, []byte("salt"))
	m.Write([]byte(name))
	b := base64.StdEncoding.EncodeToString
	return "|1|" + b([]byte("salt")) + "|" + b(m.Sum(nil))
}

func TestKnownAs(t *testing.T) {
	line := func(hosts string) string { return hosts + " ssh-ed25519 " + hostKey + "\n" }
	const config = `
Host *
  ServerAliveInterval 30
Host blog work-*
  HostName=203.0.113.180
  IdentityFile ~/.ssh/blog
host Lab
	hostname "lab.example.com"
Match user x
  HostName 203.0.113.180
`
	for name, c := range map[string]struct {
		hosts, config string
		want          string
	}{
		"never been there":       {"example.com ssh-ed25519 " + otherKey + "\n", config, ""},
		"by name":                {"a.example ssh-ed25519 " + otherKey + "\n" + line("blog.example.com"), "", "blog.example.com"},
		"names before addresses": {line("203.0.113.180") + line("blog.example.com,10.0.0.1"), "", "blog.example.com 203.0.113.180 10.0.0.1"},
		"other port":             {line("[blog.example.com]:2222"), "", "blog.example.com=blog.example.com:2222"},
		"two ports":              {line("a.x,[a.x]:2222"), "", "a.x a.x=a.x:2222"},
		"not too many":           {line("a.x,b.x,c.x,d.x,e.x,f.x,g.x,h.x,i.x,j.x,k.x,l.x,m.x,n.x"), "", "a.x b.x c.x d.x e.x f.x g.x h.x i.x j.x k.x l.x"},
		"an option":              {line("-oProxyCommand=x,a.x"), "", "a.x"},
		"with a short name":      {line("203.0.113.180"), config, "blog=203.0.113.180:22 203.0.113.180"},
		"no matter how written":  {line("LAB.example.com"), config, "Lab=LAB.example.com:22 LAB.example.com"},
		"hashed address":         {line(hashed("203.0.113.180")), "", "203.0.113.180"},
		"hashed short name":      {line(hashed("203.0.113.180")), config, "blog=203.0.113.180:22 203.0.113.180"},
		"hashed host in config":  {line(hashed("lab.example.com")), config, "Lab=lab.example.com:22 lab.example.com"},
		"hashed, unknown":        {line(hashed("blog.example.com")), "", ""},
		"not usable":             {"@revoked " + line("a.x") + "@cert-authority " + line("*.x") + "# " + line("b.x") + line("*.y,!z.y") + "short\n\n", "", ""},
		"damaged":                {"a.x ssh-ed25519 ???\n|1|x ssh-ed25519 " + hostKey + "\n", "", ""},
	} {
		var got []string
		for _, p := range knownAs(c.hosts, c.config, start(hostKey), []string{"172.16.0.6", "203.0.113.180"}) {
			s := p.name
			if p.at() != p.name+":22" {
				s += "=" + p.at()
			}
			got = append(got, s)
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("%s: %q instead of %q", name, got, c.want)
		}
	}
	if got := knownAs(line("a.x"), "", nil, nil); got != nil {
		t.Errorf("without a key: %q", got)
	}
}

// sshd starts something that has a host key, like an ssh server.
func sshd(t *testing.T) (port string, key cryptossh.PublicKey) {
	t.Helper()
	_, private, _ := ed25519.GenerateKey(rand.Reader)
	signer, err := cryptossh.NewSignerFromSigner(private)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	config := &cryptossh.ServerConfig{NoClientAuth: true}
	config.AddHostKey(signer)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go cryptossh.NewServerConn(conn, config)
		}
	}()
	_, port, _ = net.SplitHostPort(ln.Addr().String())
	return port, signer.PublicKey()
}

func TestKnown(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	port, key := sshd(t)
	other, _ := sshd(t)
	sum := sha256.Sum256(key.Marshal())
	in := &device.Invite{SSH: &device.SSH{User: "root", Port: 22, Host: sum[:4]}}
	ctx := context.Background()
	known := func(in *device.Invite) (got []string) {
		for _, l := range Known(ctx, in) {
			if l.Kind != "ssh" || l.Path != "" {
				t.Errorf("link: %+v", l)
			}
			got = append(got, l.Name+" "+l.Target)
		}
		return got
	}
	if got := known(in); got != nil {
		t.Errorf("without a file: %q", got)
	}
	os.Mkdir(filepath.Join(home, ".ssh"), 0o700)
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(home, ".ssh", name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Under the first names there is something else now, or nothing at all.
	write("known_hosts", fmt.Sprintf("[127.0.0.1]:%s,[127.0.0.1]:1,192.0.2.1,[localhost]:%s %s", other, port, cryptossh.MarshalAuthorizedKey(key)))
	begin := time.Now()
	if got, want := known(in), []string{"localhost ssh://root@localhost:" + port}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if took := time.Since(begin); took > 2*time.Second {
		t.Errorf("waited %v for names that lead nowhere", took)
	}
	// What the configuration calls it is best, even if only ssh can get there.
	write("config", "Host lab\n  HostName localhost\n  Port "+port+"\nHost far\n  HostName 192.0.2.1\n  ProxyJump lab\n")
	if got, want := known(in), []string{"far root@far", "lab root@lab", "localhost ssh://root@localhost:" + port}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := known(&device.Invite{}); got != nil {
		t.Errorf("without an ssh server: %q", got)
	}
}
