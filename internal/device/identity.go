// Package device connects two machines directly, without ssh.
//
// Every machine has a key pair. Pairing with a one-time code exchanges the
// public keys; from then on each side only talks to a peer that proves it has
// the key it paired with.
package device

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"time"

	"github.com/TheSorry404/synonym/internal/disk"
	"github.com/TheSorry404/synonym/internal/replica"
)

// Identity is this machine's key pair.
type Identity struct {
	ID   string // hash of the public key
	cert tls.Certificate
}

func idOf(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}

func homeFile(name string) (string, error) {
	home, err := replica.Home()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, name), os.MkdirAll(home, 0o700)
}

// alone runs do while no other synonym process works on the same file.
func alone(path string, do func() error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lock, err := replica.WaitLock(ctx, path+".lock")
	if err != nil {
		return err
	}
	defer lock.Unlock()
	return do()
}

// Self loads this machine's identity, creating it the first time.
func Self() (*Identity, error) {
	path, err := homeFile("device.pem")
	if err != nil {
		return nil, err
	}
	var data []byte
	err = alone(path, func() (err error) {
		data, err = os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			if data, err = newKey(); err == nil {
				err = disk.WriteFile(path, data, 0o600)
			}
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	cert, err := tls.X509KeyPair(data, data)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, err
	}
	return &Identity{ID: idOf(leaf), cert: cert}, nil
}

func newKey() ([]byte, error) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	// TLS wants a certificate, but only the key in it means anything here.
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "synonym"},
		NotBefore:    time.Unix(0, 0),
		NotAfter:     time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, pub, key)
	if err != nil {
		return nil, err
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return append(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...), nil
}

// The two things a connection can be for, agreed on during the TLS handshake.
const (
	protoSync = "synonym-sync/1"
	protoPair = "synonym-pair/1"
)

// config builds TLS settings. Certificate authorities play no role: check, if
// given, decides about the peer by its key, and otherwise the caller must look
// at the key before trusting the connection.
func (id *Identity) config(check func(peer string) error, protos ...string) *tls.Config {
	return &tls.Config{
		Certificates:           []tls.Certificate{id.cert},
		MinVersion:             tls.VersionTLS13,
		NextProtos:             protos,
		ClientAuth:             tls.RequireAnyClientCert,
		InsecureSkipVerify:     true, // see above
		SessionTicketsDisabled: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("the other side did not identify itself")
			}
			if check == nil {
				return nil
			}
			return check(idOf(cs.PeerCertificates[0]))
		},
	}
}

// mustBe accepts one machine only.
func mustBe(device string) func(string) error {
	return func(peer string) error {
		if peer != device {
			return ErrStranger
		}
		return nil
	}
}

// Grant lets a paired machine sync a folder here.
type Grant struct {
	Device string    `json:"device"`
	Name   string    `json:"name"`
	Folder string    `json:"folder"`
	Run    bool      `json:"run"` // may also run syn.yml
	Since  time.Time `json:"since"`
	// Door is the ssh key of the machine if it comes in through a door.
	Door string `json:"door,omitempty"`
}

// Grants lists who may sync what.
func Grants() ([]Grant, error) {
	path, err := homeFile("grants.json")
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Grant
	return out, json.Unmarshal(data, &out)
}

func editGrants(edit func([]Grant) []Grant) error {
	path, err := homeFile("grants.json")
	if err != nil {
		return err
	}
	return alone(path, func() error {
		list, err := Grants()
		if err != nil {
			return err
		}
		data, err := json.MarshalIndent(edit(list), "", "  ")
		if err != nil {
			return err
		}
		return disk.WriteFile(path, data, 0o600)
	})
}

func addGrant(g Grant) error {
	return editGrants(func(list []Grant) []Grant {
		out := []Grant{}
		for _, old := range list {
			if old.Device != g.Device || old.Folder != g.Folder {
				out = append(out, old)
			}
		}
		return append(out, g)
	})
}

// AllowRun lets all machines that are paired with a folder run its syn.yml, and
// returns those that could not do so before.
func AllowRun(folder string) (now []Grant, err error) {
	err = editGrants(func(list []Grant) []Grant {
		for i, g := range list {
			if g.Folder == folder && !g.Run {
				list[i].Run = true
				now = append(now, g)
			}
		}
		return list
	})
	return now, err
}

// Revoke takes back all grants for a folder and returns them.
func Revoke(folder string) (gone []Grant, err error) {
	err = editGrants(func(list []Grant) []Grant {
		out := []Grant{}
		for _, g := range list {
			if g.Folder == folder {
				gone = append(gone, g)
			} else {
				out = append(out, g)
			}
		}
		return out
	})
	return gone, err
}
