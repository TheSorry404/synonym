package merge

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestTextExamples(t *testing.T) {
	const base = "a\nb\nc\nd\ne\n"
	for _, c := range []struct{ name, ours, theirs, want string }{
		{"different lines", "A\nb\nc\nd\ne\n", "a\nb\nc\nd\nE\n", "A\nb\nc\nd\nE\n"},
		{"same change", "a\nX\nc\nd\ne\n", "a\nX\nc\nd\ne\n", "a\nX\nc\nd\ne\n"},
		{"insert and delete", "a\nnew\nb\nc\nd\ne\n", "a\nb\nc\nd\n", "a\nnew\nb\nc\nd\n"},
		{"same line", "a\nX\nc\nd\ne\n", "a\nY\nc\nd\ne\n", "conflict"},
		{"neighboring lines", "a\nX\nc\nd\ne\n", "a\nb\nY\nd\ne\n", "conflict"},
		{"both append", base + "x\n", base + "y\n", "conflict"},
		{"missing final newline", "a\nb\nc\nd\ne", "A\nb\nc\nd\ne\n", "A\nb\nc\nd\ne"},
		{"one side empty", "", base, ""},
	} {
		got, ok := Text([]byte(base), []byte(c.ours), []byte(c.theirs))
		if !ok {
			got = []byte("conflict")
		}
		if string(got) != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	if _, ok := Text([]byte("a\x00b"), []byte("a\x00c"), []byte("a\x00b\nx")); ok {
		t.Error("binary files must not be merged")
	}
}

func randomLines(rng *rand.Rand, n, alphabet int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("line %d\n", rng.Intn(alphabet))
	}
	return out
}

func edit(rng *rand.Rand, lines []string, next func() string) []string {
	out := append([]string(nil), lines...)
	for range 1 + rng.Intn(3) {
		i := rng.Intn(len(out) + 1)
		switch rng.Intn(3) {
		case 0:
			out = append(out[:i:i], append([]string{next()}, out[i:]...)...)
		case 1:
			if i < len(out) {
				out = append(out[:i:i], out[i+1:]...)
			}
		case 2:
			if i < len(out) {
				out[i] = next()
			}
		}
	}
	return out
}

// TestMatches checks Myers' algorithm against the textbook LCS.
func TestMatches(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for range 4000 {
		a := randomLines(rng, rng.Intn(12), 4)
		b := randomLines(rng, rng.Intn(12), 4)
		ms, ok := matches(a, b)
		if !ok {
			t.Fatal("gave up on a tiny input")
		}
		total, ia, ib := 0, 0, 0
		for _, m := range ms {
			if m.A < ia || m.B < ib || m.N <= 0 || !equal(a[m.A:m.A+m.N], b[m.B:m.B+m.N]) {
				t.Fatalf("bad match %+v for %q and %q", m, a, b)
			}
			ia, ib, total = m.A+m.N, m.B+m.N, total+m.N
		}
		lcs := make([][]int, len(a)+1)
		for i := range lcs {
			lcs[i] = make([]int, len(b)+1)
		}
		for i := range a {
			for j := range b {
				if a[i] == b[j] {
					lcs[i+1][j+1] = lcs[i][j] + 1
				} else {
					lcs[i+1][j+1] = max(lcs[i][j+1], lcs[i+1][j])
				}
			}
		}
		if total != lcs[len(a)][len(b)] {
			t.Fatalf("found %d common lines, longest is %d: %q %q", total, lcs[len(a)][len(b)], a, b)
		}
	}
}

func TestTextLaws(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	join := func(l []string) []byte { return []byte(strings.Join(l, "")) }
	clean, changed := 0, 0
	for round := range 5000 {
		b := randomLines(rng, rng.Intn(14), 5)
		next := func() string { return fmt.Sprintf("line %d\n", rng.Intn(5)) }
		distinct := round%2 == 0
		if distinct {
			id := 0
			next = func() string { id++; return fmt.Sprintf("line %d\n", id) }
			for i := range b {
				b[i] = next()
			}
		}
		base, ours, theirs := join(b), join(edit(rng, b, next)), join(edit(rng, b, next))
		check := func(what string, got []byte, ok bool, want []byte) {
			if !ok || !bytes.Equal(got, want) {
				t.Fatalf("%s: got %q (%v), want %q\nbase %q", what, got, ok, want, base)
			}
		}
		m, ok := Text(base, ours, base)
		check("only ours changed", m, ok, ours)
		m, ok = Text(base, base, theirs)
		check("only theirs changed", m, ok, theirs)
		m, ok = Text(base, ours, ours)
		check("same change", m, ok, ours)
		m1, ok1 := Text(base, ours, theirs)
		m2, ok2 := Text(base, theirs, ours)
		if ok1 != ok2 || !bytes.Equal(m1, m2) {
			t.Fatalf("order matters: %q vs %q", m1, m2)
		}
		if ok1 {
			clean++
			// Merging the result again changes nothing if lines are distinct.
			// With repeated lines it can, so the sync engine remembers merges
			// it has started instead of recomputing them.
			m, ok = Text(base, m1, theirs)
			if distinct {
				check("repeated merge", m, ok, m1)
			} else if ok && !bytes.Equal(m, m1) {
				changed++
			}
		}
	}
	t.Logf("%d of 5000 merged cleanly; merging again changed %d of those with repeated lines", clean, changed)
}

// TestTextAgainstGit compares with git merge-file. All lines are distinct, so
// there is only one way to line the files up and both must agree exactly.
func TestTextAgainstGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	rounds := 240
	if testing.Short() {
		rounds = 40
	}
	const workers = 8
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(w)))
			dir := t.TempDir()
			id := 0
			next := func() string { id++; return fmt.Sprintf("line %d\n", id) }
			for range rounds / workers {
				var b []string
				for range 1 + rng.Intn(12) {
					b = append(b, next())
				}
				texts := map[string]string{
					"base": strings.Join(b, ""), "ours": strings.Join(edit(rng, b, next), ""), "theirs": strings.Join(edit(rng, b, next), ""),
				}
				for name, text := range texts {
					if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
						t.Error(err)
						return
					}
				}
				cmd := exec.Command("git", "merge-file", "-p", "-q", "ours", "base", "theirs")
				cmd.Dir = dir
				want, err := cmd.Output()
				var exit *exec.ExitError
				if err != nil && !errors.As(err, &exit) {
					t.Error(err)
					return
				}
				got, ok := Text([]byte(texts["base"]), []byte(texts["ours"]), []byte(texts["theirs"]))
				if ok != (err == nil) || ok && !bytes.Equal(got, want) {
					t.Errorf("ours: %q (%v)\ngit:  %q (%v)\ninput: %q", got, ok, want, err, texts)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestUnified(t *testing.T) {
	var a, b []string
	for i := range 30 {
		a = append(a, fmt.Sprintf("%d\n", i))
	}
	b = append(b, a...)
	b[2] = "two\n"
	b = append(b[:20], b[21:]...)
	got := Unified("a", "b", []byte(strings.Join(a, "")), []byte(strings.Join(b, "")))
	want := "--- a\n+++ b\n@@ -1,6 +1,6 @@\n 0\n 1\n-2\n+two\n 3\n 4\n 5\n@@ -18,7 +18,6 @@\n 17\n 18\n 19\n-20\n 21\n 22\n 23\n"
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// TestUnifiedApplies feeds random diffs to git apply.
func TestUnifiedApplies(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	rng := rand.New(rand.NewSource(3))
	for range 25 {
		id := 0
		next := func() string { id++; return fmt.Sprintf("line %d\n", id%7) }
		b := randomLines(rng, 1+rng.Intn(40), 7)
		before, after := strings.Join(b, ""), strings.Join(edit(rng, b, next), "")
		if before == after || after == "" {
			continue
		}
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "f"), []byte(before), 0o644)
		cmd := exec.Command("git", "-c", "core.autocrlf=false", "apply", "-p0", "--unidiff-zero", "--whitespace=nowarn", "-")
		cmd.Dir = dir
		cmd.Stdin = strings.NewReader(Unified("f", "f", []byte(before), []byte(after)))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git apply: %v\n%s", err, out)
		}
		if got, _ := os.ReadFile(filepath.Join(dir, "f")); string(got) != after {
			t.Fatalf("patched to %q, want %q", got, after)
		}
	}
}
