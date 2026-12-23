package transport

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
)

// The release program carries copies of itself for the systems people have
// servers on. They are built with "-tags agent", which leaves out these copies,
// and put into the payload folder by tools/build.

// programID names the version of synonym that has to run on the other side.
var programID = sync.OnceValues(func() (string, error) {
	if id, err := payloads.ReadFile("payload/id.txt"); err == nil {
		return strings.TrimSpace(string(id)), nil
	}
	// Built without payloads, for example with "go install".
	self, err := own()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(self)
	return hex.EncodeToString(sum[:6]), nil
})

func own() ([]byte, error) {
	path, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

// program returns synonym for another machine, compressed with gzip.
func program(goos, goarch string) ([]byte, error) {
	if gz, err := payloads.ReadFile("payload/syn-" + goos + "-" + goarch + ".gz"); err == nil {
		return gz, nil
	}
	if goos != runtime.GOOS || goarch != runtime.GOARCH {
		if _, err := payloads.ReadFile("payload/id.txt"); err != nil {
			return nil, fmt.Errorf("this build of synonym cannot install itself on a %s/%s machine, because it was built without the programs for other systems. Use a release from https://github.com/TheSorry404/synonym/releases, or build one with: go run ./tools/build", goos, goarch)
		}
		return nil, fmt.Errorf("there is no synonym for %s/%s yet", goos, goarch)
	}
	self, err := own()
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	w, _ := gzip.NewWriterLevel(&out, gzip.BestSpeed)
	if _, err := io.Copy(w, bytes.NewReader(self)); err != nil {
		return nil, err
	}
	err = w.Close()
	return out.Bytes(), err
}
