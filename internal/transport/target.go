package transport

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/TheSorry404/synonym/internal/replica"
)

var drive = regexp.MustCompile(`^[A-Za-z]:([\\/]|$)`)

// Parse reads a destination the way scp and git do:
//
//	user@host:folder            over ssh, relative to the home folder there
//	ssh://user@host:2222/folder over ssh, for unusual ports
//	folder                      on this machine, or a mounted drive
func Parse(where string) (*replica.Link, error) {
	if strings.HasPrefix(where, "ssh://") {
		u, err := url.Parse(where)
		if err != nil {
			return nil, err
		}
		path := u.Path
		if strings.HasPrefix(path, "/~") {
			path = path[1:]
		}
		if u.Hostname() == "" || strings.Trim(path, "/") == "" {
			return nil, errors.New("write it like this: ssh://user@host:2222/path/to/folder")
		}
		u.Path = ""
		return ssh(u.String(), u.Hostname(), path)
	}
	host, path := "", where
	if !drive.MatchString(where) || runtime.GOOS != "windows" {
		rest, prefix := where, ""
		if at := strings.IndexByte(where, '['); at >= 0 {
			if end := strings.IndexByte(where, ']'); end > at { // an IPv6 address
				prefix, rest = where[:end+1], where[end+1:]
			}
		}
		if h, p, ok := strings.Cut(rest, ":"); ok && !strings.ContainsAny(h, `/\`) {
			host, path = prefix+h, p
		}
	}
	if host != "" {
		if path == "" {
			return nil, fmt.Errorf("say which folder on %s, for example %s:~/%s", host, host, "myproject")
		}
		name := host[strings.LastIndexByte(host, '@')+1:]
		return ssh(strings.NewReplacer("[", "", "]", "").Replace(host), strings.Trim(name, "[]"), path)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	return &replica.Link{Kind: "folder", Path: abs, Name: filepath.Base(abs)}, nil
}

func ssh(target, name, path string) (*replica.Link, error) {
	if strings.HasPrefix(target, "-") || name == "" {
		return nil, fmt.Errorf("%q is not a host name", target)
	}
	return &replica.Link{Kind: "ssh", Target: target, Name: name, Path: path}, nil
}

// Via describes a folder reached through a command such as "docker exec -i box".
func Via(command, path string) (*replica.Link, error) {
	args, err := splitCommand(command)
	if err != nil {
		return nil, err
	}
	if len(args) == 0 || path == "" {
		return nil, errors.New(`write it like this: syn link --via "docker exec -i mybox" /path/in/the/container`)
	}
	name := args[len(args)-1]
	for i := len(args) - 1; i > 0 && strings.HasPrefix(name, "-"); i-- {
		name = args[i-1]
	}
	return &replica.Link{Kind: "command", Command: args, Name: filepath.Base(name), Path: path}, nil
}

// splitCommand splits a command line at spaces, except inside quotes.
func splitCommand(s string) ([]string, error) {
	var out []string
	var cur strings.Builder
	quote, started := rune(0), false
	for _, c := range s {
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			} else {
				cur.WriteRune(c)
			}
		case c == '"' || c == '\'':
			quote, started = c, true
		case c == ' ' || c == '\t' || c == '\n':
			if started {
				out = append(out, cur.String())
				cur.Reset()
				started = false
			}
		default:
			cur.WriteRune(c)
			started = true
		}
	}
	if quote != 0 {
		return nil, errors.New("a quote in the command is not closed")
	}
	if started {
		out = append(out, cur.String())
	}
	return out, nil
}
