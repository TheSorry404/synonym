// Command build makes a complete syn. The program that ends up on your machine
// carries compressed copies of itself for the systems servers usually run, so
// that it can install itself there.
//
//	go run ./tools/build               a program for this machine, in bin/
//	go run ./tools/build -all          everything for a release, in dist/
//	go run ./tools/build -for linux/amd64    only able to install itself there,
//	                                         which is quicker to build
package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

const payload = "internal/transport/payload"

var (
	agents   = strings.Fields("linux/amd64 linux/arm64 linux/arm darwin/arm64")
	releases = strings.Fields("windows/amd64 windows/arm64 darwin/amd64 darwin/arm64 linux/amd64 linux/arm64 linux/arm")
)

func main() {
	log.SetFlags(0)
	version := flag.String("version", "dev", "version to put into the program")
	all := flag.Bool("all", false, "build archives for all systems")
	only := flag.String("for", "", "systems it can install itself on, instead of all")
	flag.Parse()
	if *only != "" {
		agents = strings.Split(*only, ",")
	}

	built := make([][]byte, len(agents))
	each(agents, func(i int, target string) {
		built[i] = compress(compile(target, *version, true))
	})
	id := sha256.New()
	old, _ := filepath.Glob(payload + "/*.gz")
	for _, f := range old {
		check(os.Remove(f))
	}
	for i, target := range agents {
		id.Write(built[i])
		check(os.WriteFile(filepath.Join(payload, "syn-"+strings.ReplaceAll(target, "/", "-")+".gz"), built[i], 0o644))
	}
	check(os.WriteFile(payload+"/id.txt", []byte(hex.EncodeToString(id.Sum(nil)[:6])+"\n"), 0o644))

	if !*all {
		target := runtime.GOOS + "/" + runtime.GOARCH
		path := filepath.Join("bin", "syn"+exe(target))
		check(os.MkdirAll("bin", 0o755))
		data := compile(target, *version, false)
		check(os.WriteFile(path, data, 0o755))
		log.Printf("%s  %.1f MB", path, float64(len(data))/1e6)
		return
	}
	others := notices()
	check(os.RemoveAll("dist"))
	check(os.MkdirAll("dist", 0o755))
	sums := make([]string, len(releases))
	each(releases, func(i int, target string) {
		name, data := pack(target, compile(target, *version, false), others)
		check(os.WriteFile(filepath.Join("dist", name), data, 0o644))
		sum := sha256.Sum256(data)
		sums[i] = hex.EncodeToString(sum[:]) + "  " + name + "\n"
		log.Printf("dist/%s  %.1f MB", name, float64(len(data))/1e6)
	})
	sort.Strings(sums)
	check(os.WriteFile("dist/SHA256SUMS", []byte(strings.Join(sums, "")), 0o644))
	for _, name := range []string{"install.sh", "install.fish", "install.ps1"} {
		script, err := os.ReadFile(name)
		check(err)
		check(os.WriteFile(filepath.Join("dist", name), script, 0o644))
	}
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

// each works on a few targets at a time; the compiler is parallel by itself.
func each(targets []string, f func(int, string)) {
	slots := make(chan struct{}, 3)
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer wg.Done()
			f(i, t)
			<-slots
		}()
	}
	wg.Wait()
}

func exe(target string) string {
	if strings.HasPrefix(target, "windows/") {
		return ".exe"
	}
	return ""
}

func compile(target, version string, agent bool) []byte {
	dir, err := os.MkdirTemp("", "synonym-build-")
	check(err)
	defer os.RemoveAll(dir)
	goos, goarch, _ := strings.Cut(target, "/")
	out := filepath.Join(dir, "syn")
	args := []string{"build", "-trimpath", "-o", out,
		"-ldflags", "-s -w -buildid= -X github.com/TheSorry404/synonym/internal/engine.Version=" + version}
	if agent {
		args = append(args, "-tags", "agent")
	}
	cmd := exec.Command("go", append(args, "./cmd/syn")...)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+goos, "GOARCH="+goarch, "GOARM=6")
	if msg, err := cmd.CombinedOutput(); err != nil {
		log.Fatalf("%s: %v\n%s", target, err, msg)
	}
	data, err := os.ReadFile(out)
	check(err)
	return data
}

func compress(data []byte) []byte {
	var out bytes.Buffer
	w, err := gzip.NewWriterLevel(&out, gzip.BestCompression)
	check(err)
	_, err = w.Write(data)
	check(err)
	check(w.Close())
	return out.Bytes()
}

// notices collects the licenses of everything that is compiled into the program.
// They ask to be passed on along with it.
func notices() []byte {
	dirs := map[string]string{} // by name
	for _, goos := range []string{"linux", "darwin", "windows"} {
		cmd := exec.Command("go", "list", "-deps", "-f", "{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}}|{{.Dir}}{{end}}{{end}}", "./cmd/syn")
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+goos)
		out, err := cmd.Output()
		check(err)
		for _, line := range strings.Split(string(out), "\n") {
			if name, dir, ok := strings.Cut(strings.TrimSpace(line), "|"); ok {
				dirs[name] = dir
			}
		}
	}
	root, err := exec.Command("go", "env", "GOROOT").Output()
	check(err)
	dirs["The Go standard library"] = strings.TrimSpace(string(root))
	names := make([]string, 0, len(dirs))
	for name := range dirs {
		names = append(names, name)
	}
	sort.Strings(names)
	var out bytes.Buffer
	fmt.Fprintln(&out, "synonym contains the following software.")
	for _, name := range names {
		found := false
		for _, file := range []string{"LICENSE", "NOTICE", "PATENTS"} {
			text, err := os.ReadFile(filepath.Join(dirs[name], file))
			if err != nil {
				continue
			}
			found = found || file == "LICENSE"
			line := strings.Repeat("=", 78)
			fmt.Fprintf(&out, "\n%s\n%s: %s\n%s\n\n", line, name, file, line)
			out.Write(bytes.TrimSpace(bytes.ReplaceAll(text, []byte("\r\n"), []byte("\n"))))
			out.WriteString("\n")
		}
		if !found {
			log.Fatalf("%s has no license in %s", name, dirs[name])
		}
	}
	return out.Bytes()
}

// pack puts the program and its papers into an archive.
func pack(target string, program, others []byte) (name string, data []byte) {
	// No version in the name, so that a link to the latest release never changes.
	base := "synonym-" + strings.ReplaceAll(target, "/", "-")
	type file struct {
		name string
		mode int64
		data []byte
	}
	files := []file{{"syn" + exe(target), 0o755, program}}
	for _, f := range []string{"README.md", "README.zh-CN.md", "LICENSE"} {
		text, err := os.ReadFile(f)
		check(err)
		files = append(files, file{f, 0o644, text})
	}
	files = append(files, file{"THIRD-PARTY-LICENSES.txt", 0o644, others})
	now := time.Now()
	var out bytes.Buffer
	if strings.HasPrefix(target, "windows/") {
		w := zip.NewWriter(&out)
		for _, f := range files {
			h := &zip.FileHeader{Name: base + "/" + f.name, Method: zip.Deflate, Modified: now}
			h.SetMode(os.FileMode(f.mode))
			e, err := w.CreateHeader(h)
			check(err)
			_, err = e.Write(f.data)
			check(err)
		}
		check(w.Close())
		return base + ".zip", out.Bytes()
	}
	gz := gzip.NewWriter(&out)
	w := tar.NewWriter(gz)
	for _, f := range files {
		check(w.WriteHeader(&tar.Header{Name: base + "/" + f.name, Mode: f.mode, Size: int64(len(f.data)), ModTime: now, Format: tar.FormatPAX}))
		_, err := io.Copy(w, bytes.NewReader(f.data))
		check(err)
	}
	check(w.Close())
	check(gz.Close())
	return fmt.Sprintf("%s.tar.gz", base), out.Bytes()
}
