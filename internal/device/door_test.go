package device

import (
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	other = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl me@laptop\n"
	borg  = `restrict,command="borg serve --restrict-to-path /backup" ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJm backup` + "\n"
)

func TestRekey(t *testing.T) {
	ours := `restrict,command="/usr/local/bin/syn serve --stdio --door" ssh-ed25519 AAAAours synonym-0123456789ab laptop`
	newer := `restrict,command="env SYNONYM_HOME='/a \"b' /usr/local/bin/syn serve --stdio --door" ssh-ed25519 AAAAnewer synonym-0123456789ab`
	foreign := strings.Replace(ours, "synonym-0123456789ab", "synonym-ffffffffffff", 1)
	for name, c := range map[string]struct {
		file  string
		lines []string
		want  string
	}{
		"a new file":                    {"", []string{ours}, ours + "\n"},
		"nothing to do":                 {other + borg, nil, other + borg},
		"after other keys":              {other + borg, []string{ours}, other + borg + ours + "\n"},
		"no line break at the end":      {strings.TrimSpace(other), []string{ours}, other + ours + "\n"},
		"it stays without line break":   {strings.TrimSpace(other), nil, strings.TrimSpace(other)},
		"replaced":                      {other + ours + "\n" + borg, []string{newer}, other + borg + newer + "\n"},
		"replaced with quotes in it":    {newer + "\n" + other, []string{ours}, other + ours + "\n"},
		"taken out":                     {other + ours + "\n" + borg, nil, other + borg},
		"taken out, the last one":       {ours + "\n", nil, ""},
		"twice":                         {ours + "\n" + other + ours + "\r\n", []string{ours}, other + ours + "\n"},
		"of another account":            {foreign + "\n" + other, nil, foreign + "\n" + other},
		"comments and empty lines":      {"# mine\r\n\n\n" + other + "  \n#" + ours + "\n", []string{ours}, "# mine\r\n\n\n" + other + "  \n#" + ours + "\n"},
		"restricted further by hand":    {`from="10.0.0.1",` + ours + "\n", []string{ours}, `from="10.0.0.1",` + ours + "\n"},
		"a comment that sounds like it": {strings.TrimSpace(other) + " synonym-0123456789ab\n", nil, strings.TrimSpace(other) + " synonym-0123456789ab\n"},
	} {
		if got := string(rekey([]byte(c.file), "synonym-0123456789ab", c.lines)); got != c.want {
			t.Errorf("%s:\n%q\nbecame\n%q\ninstead of\n%q", name, c.file, got, c.want)
		}
	}
}

// TestDoors checks that the file with the keys follows offers and grants, and
// that everything else about it stays the same.
func TestDoors(t *testing.T) {
	dir := t.TempDir()
	machine(t, filepath.Join(dir, "a server's home"))
	t.Setenv("SYNONYM_SSH_DIR", filepath.Join(dir, "ssh"))
	path := filepath.Join(dir, "ssh", "authorized_keys")
	folder := t.TempDir()
	doors := func() (names []string) {
		t.Helper()
		if err := UpdateDoors(); err != nil {
			t.Fatal(err)
		}
		rest, _ := os.ReadFile(path)
		for len(rest) > 0 {
			key, comment, options, more, err := ssh.ParseAuthorizedKey(rest)
			if err != nil {
				t.Fatalf("an ssh server would not understand this: %v\n%s", err, rest)
			}
			rest = more
			if !strings.HasPrefix(comment, "synonym-") {
				continue
			}
			if len(options) != 2 || options[0] != "restrict" || !strings.HasSuffix(options[1], ` serve --stdio --door"`) || key.Type() != "ssh-ed25519" {
				t.Errorf("options %q, key %s", options, key.Type())
			}
			_, name, _ := strings.Cut(comment, " ")
			names = append(names, name)
		}
		return names
	}
	if got := doors(); got != nil {
		t.Errorf("doors for nobody: %v", got)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("made a file without need")
	}

	// A code opens a door and closes it again.
	o, err := NewOffer(folder, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := doors(); len(got) != 1 {
		t.Errorf("doors for a code: %v", got)
	}
	if st, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && st.Mode() != 0o600 {
		t.Errorf("mode of a new file: %v, %v", st.Mode(), err)
	}
	o.Withdraw()
	if got := doors(); len(got) != 0 {
		t.Errorf("doors after the code: %v", got)
	}
	if o, _ = NewOffer(folder, false, false); len(doors()) != 0 {
		t.Error("a door that nobody asked for")
	}
	o.Withdraw()

	// Grants keep theirs, whatever else is in the file.
	if err := errors.Join(os.WriteFile(path, []byte(other+borg), 0), os.Chmod(path, 0o644)); err != nil {
		t.Fatal(err)
	}
	key := func(n byte) string {
		return doorKey(ed25519.NewKeyFromSeed(append(make([]byte, 31), n)).Public().(ed25519.PublicKey))
	}
	for i, name := range []string{"laptop", "my \n\"PC\" 中文", ""} {
		g := Grant{Device: string(rune('a' + i)), Name: name, Folder: folder, Door: key(byte(i)), Since: time.Now()}
		if err := addGrant(g); err != nil {
			t.Fatal(err)
		}
	}
	addGrant(Grant{Device: "direct", Name: "direct", Folder: folder})
	if got := doors(); strings.Join(got, "|") != "laptop|my-PC|" {
		t.Errorf("doors for grants: %q", got)
	}
	data, _ := os.ReadFile(path)
	if !strings.HasPrefix(string(data), other+borg) || strings.Count(string(data), "\n") != 5 {
		t.Errorf("the file is now:\n%s", data)
	}
	if st, _ := os.Stat(path); runtime.GOOS != "windows" && st.Mode() != 0o644 {
		t.Errorf("the mode became %v", st.Mode())
	}
	if gone, err := Revoke(folder); err != nil || len(gone) != 4 || len(doors()) != 0 {
		t.Errorf("revoked %v, %v", gone, err)
	}
	if data, _ := os.ReadFile(path); string(data) != other+borg {
		t.Errorf("not as before:\n%s", data)
	}

	// The real file can be somewhere else, and it can be off limits.
	real := filepath.Join(dir, "dotfiles")
	os.Rename(path, real)
	if os.Symlink(real, path) == nil {
		addGrant(Grant{Device: "a", Name: "laptop", Folder: folder, Door: key(1)})
		doors()
		if data, _ := os.ReadFile(real); !strings.HasPrefix(string(data), other+borg) || len(data) == len(other+borg) {
			t.Errorf("behind the link:\n%s", data)
		}
		if st, err := os.Lstat(path); err != nil || st.Mode()&os.ModeSymlink == 0 {
			t.Error("the link was replaced")
		}
		Revoke(folder)
		doors()
	}
	os.Chmod(real, 0o444)
	os.Remove(path)
	os.Rename(real, path)
	addGrant(Grant{Device: "a", Name: "laptop", Folder: folder, Door: key(1)})
	if err := UpdateDoors(); err == nil && os.Geteuid() != 0 {
		t.Error("changed a file that is protected")
	}
}
