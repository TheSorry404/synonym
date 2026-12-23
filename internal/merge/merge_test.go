package merge

import (
	"fmt"
	"strings"
	"testing"

	"github.com/TheSorry404/synonym/internal/ignore"
	"github.com/TheSorry404/synonym/internal/object"
	"github.com/TheSorry404/synonym/internal/scan"
)

func file(content string) object.Entry {
	return object.Entry{Mode: object.File, Hash: object.Sum(object.Blob, []byte(content)), Size: int64(len(content))}
}

// files builds a path map from "path=content" words; a trailing slash is an
// empty folder and "path*=content" is executable.
func files(spec string) object.Files {
	out := object.Files{}
	for _, w := range strings.Fields(spec) {
		if p, ok := strings.CutSuffix(w, "/"); ok {
			out[p] = object.EmptyDir
			continue
		}
		p, content, _ := strings.Cut(w, "=")
		e := file(content)
		if q, ok := strings.CutSuffix(p, "*"); ok {
			p, e.Mode = q, object.Exec
		}
		out[p] = e
	}
	return out
}

func describe(p *Plan) string {
	var out []string
	add := func(arrow string, cs []Change) {
		for _, c := range cs {
			switch {
			case c.Old == nil:
				out = append(out, arrow+"+"+c.Path)
			case c.New == nil:
				out = append(out, arrow+"-"+c.Path)
			default:
				out = append(out, arrow+"~"+c.Path)
			}
		}
	}
	add("<", p.ToOurs)
	add(">", p.ToTheirs)
	for _, c := range p.Conflicts {
		out = append(out, "!"+c.Path)
	}
	for _, h := range p.Held {
		out = append(out, "?"+h.Path)
	}
	return strings.Join(out, " ")
}

func TestMerge(t *testing.T) {
	for _, c := range []struct{ name, base, ours, theirs, want string }{
		{"nothing changed", "a=1", "a=1", "a=1", ""},
		{"edited here", "a=1", "a=2", "a=1", ">~a"},
		{"edited there", "a=1", "a=1", "a=2", "<~a"},
		{"created here", "", "a=1", "", ">+a"},
		{"created there", "", "", "a=1", "<+a"},
		{"deleted here", "a=1 b=1", "b=1", "a=1 b=1", ">-a"},
		{"deleted there", "a=1 b=1", "a=1 b=1", "b=1", "<-a"},
		{"no common state never deletes", "", "a=1", "b=1", "<+b >+a"},
		{"same edit", "a=1", "a=2", "a=2", ""},
		{"both edited", "a=1", "a=2", "a=3", "!a"},
		{"both created", "", "a=2", "a=3", "!a"},
		{"edit beats delete here", "a=1", "", "a=2", "<+a"},
		{"edit beats delete there", "a=1", "a=2", "", ">+a"},
		{"made executable there", "a=1", "a=1", "a*=1", "<~a"},
		{"content here, bit there", "a=1", "a=2", "a*=1", "<~a >~a"},
		{"empty folder", "", "logs/", "", ">+logs"},
		{"empty folder filled", "logs/", "logs/x=1", "logs/", ">-logs >+logs/x"},
		{"empty folder filled on both sides", "logs/", "logs/x=1", "logs/y=1", "<+logs/y >+logs/x"},
		{"file became folder", "a=1", "a/b=1", "a=1", ">-a >+a/b"},
		{"file became folder, edited there", "a=1", "a/b=1", "a=2", "!a"},
		{"file here, folder there", "", "a=1", "a/b=1 a/c=1", "!a"},
		{"nested clash", "", "a=1", "a/b/c=1", "!a"},
	} {
		plan, err := Merge(files(c.base), Side{Files: files(c.ours)}, Side{Files: files(c.theirs)},
			Options{Text: func(string, object.Entry, object.Entry, object.Entry) (*object.Entry, error) { return nil, nil }})
		if err != nil {
			t.Fatal(err)
		}
		if got := describe(plan); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestChoose(t *testing.T) {
	for _, c := range []struct {
		base, ours, theirs string
		choice             Choice
		want               string
	}{
		{"a=1 b=1", "a=2 b=2", "a=3 b=3", Ours, ">~a >~b"},
		{"a=1", "a=2", "a=3", Theirs, "<~a"},
		{"", "a=1", "a/b=1 a/c=1", Ours, ">+a >-a/b >-a/c"},
		{"", "a=1", "a/b=1 a/c=1", Theirs, "<-a <+a/b <+a/c"},
	} {
		plan, err := Merge(files(c.base), Side{Files: files(c.ours)}, Side{Files: files(c.theirs)},
			Options{Choose: func(string) Choice { return c.choice }})
		if err != nil {
			t.Fatal(err)
		}
		if got := describe(plan); got != c.want {
			t.Errorf("%q %q choice %d: got %q, want %q", c.ours, c.theirs, c.choice, got, c.want)
		}
	}
}

func TestLeftAlone(t *testing.T) {
	skip := func(p string, dir bool) []scan.Skipped {
		return []scan.Skipped{{Path: p, Dir: dir, Reason: scan.Large}}
	}
	rules := func(text string) []ignore.DirRules { return []ignore.DirRules{{Git: text}} }
	for _, c := range []struct {
		name, base   string
		ours, theirs Side
		want         string
	}{
		{"grew past the limit here", "big=1", Side{Skipped: skip("big", false)}, Side{Files: files("big=1")}, ""},
		{"skipped folder there", "", Side{Files: files("env/a=1 x=1")}, Side{Skipped: skip("env", true)}, ">+x"},
		{"ignored here, not yet there", "", Side{Files: files(".gitignore=1"), Rules: rules("*.log")}, Side{Files: files("a.log=1")}, ">+.gitignore"},
		{"ignored and deleted here", "a.log=1", Side{Rules: rules("*.log")}, Side{Files: files("a.log=1")}, ""},
		{"secret there stays there", "", Side{Files: files("a=1")}, Side{Skipped: skip(".env", false)}, ">+a"},
		{"incoming secret", "", Side{}, Side{Files: files(".env=1")}, ""},
	} {
		if c.ours.Files == nil {
			c.ours.Files = object.Files{}
		}
		if c.theirs.Files == nil {
			c.theirs.Files = object.Files{}
		}
		plan, err := Merge(files(c.base), c.ours, c.theirs, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if got := describe(plan); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestNames(t *testing.T) {
	win := Side{Name: "pc", Windows: true, Fold: true}
	linux := Side{Name: "server"}
	for _, c := range []struct{ name, base, here, there, want string }{
		{"characters Windows refuses", "", "", "a:b=1 ok=1", "<+ok ?a:b"},
		{"device names", "", "", "aux.txt=1 sub/NUL=1 auxiliary=1", "<+auxiliary ?aux.txt ?sub/NUL"},
		{"trailing dot", "", "", "a.=1", "?a."},
		{"differs in case", "Readme=1", "Readme=1", "Readme=1 README=2", "?README"},
		{"folder differs in case", "Src/a=1", "Src/a=1", "Src/a=1 src/b=1", "?src/b"},
		{"two new names differ in case", "", "", "A=1 a=2", "<+A ?a"},
		{"renamed to other case", "Readme=1", "Readme=1", "README=1", "<+README <-Readme"},
		{"planted git hook", "", "", ".GIT/hooks/post-checkout=1 .git./config=1 git~1/config=1", "?.GIT/hooks/post-checkout ?.git./config ?git~1/config"},
	} {
		win.Files, linux.Files = files(c.here), files(c.there)
		plan, err := Merge(files(c.base), win, linux, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if got := describe(plan); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestAgree(t *testing.T) {
	got := Agree(files("same=1 conflict=1 gone=1 failed=1"), files("same=2 conflict=2 failed=1 new=1"), files("same=2 conflict=3 failed=2 new=1"))
	want := files("same=2 conflict=1 failed=1 new=1")
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got %v\nwant %v", got, want)
	}
}
