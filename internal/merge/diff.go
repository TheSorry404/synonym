package merge

import (
	"bytes"
	"fmt"
	"strings"
)

// Unified renders the difference between two texts in the usual patch format.
func Unified(nameA, nameB string, a, b []byte) string {
	if bytes.Equal(a, b) {
		return ""
	}
	header := fmt.Sprintf("--- %s\n+++ %s\n", nameA, nameB)
	if !IsText(a) || !IsText(b) {
		return header + fmt.Sprintf("binary files differ (%d and %d bytes)\n", len(a), len(b))
	}
	la, lb := splitLines(a), splitLines(b)
	ms, ok := matches(la, lb)
	if !ok {
		ms = nil
	}
	type op struct {
		kind byte
		line string
	}
	var ops []op
	ia, ib := 0, 0
	for _, m := range append(ms, match{len(la), len(lb), 0}) {
		for ; ia < m.A; ia++ {
			ops = append(ops, op{'-', la[ia]})
		}
		for ; ib < m.B; ib++ {
			ops = append(ops, op{'+', lb[ib]})
		}
		for i := 0; i < m.N; i++ {
			ops = append(ops, op{' ', la[ia]})
			ia++
			ib++
		}
	}
	const context = 3
	var out strings.Builder
	out.WriteString(header)
	lineA, lineB := 1, 1
	for i := 0; i < len(ops); {
		// Skip to the next change, keeping a few lines before it.
		next := i
		for next < len(ops) && ops[next].kind == ' ' {
			next++
		}
		if next == len(ops) {
			break
		}
		from := max(i, next-context)
		lineA, lineB = lineA+from-i, lineB+from-i
		// Extend over changes that are close together.
		end, quiet := next, 0
		for j := next; j < len(ops) && quiet <= 2*context; j++ {
			if ops[j].kind == ' ' {
				quiet++
			} else {
				quiet = 0
				end = j + 1
			}
		}
		to := min(len(ops), end+context)
		na, nb := 0, 0
		var body strings.Builder
		for _, o := range ops[from:to] {
			if o.kind != '+' {
				na++
			}
			if o.kind != '-' {
				nb++
			}
			body.WriteByte(o.kind)
			body.WriteString(strings.TrimRight(o.line, "\r\n"))
			body.WriteByte('\n')
			if !strings.HasSuffix(o.line, "\n") {
				body.WriteString("\\ No newline at end of file\n")
			}
		}
		fmt.Fprintf(&out, "@@ -%s +%s @@\n%s", span(lineA, na), span(lineB, nb), body.String())
		lineA, lineB = lineA+na, lineB+nb
		i = to
	}
	return out.String()
}

func span(line, n int) string {
	if n == 0 {
		line--
	}
	if n == 1 {
		return fmt.Sprint(line)
	}
	return fmt.Sprintf("%d,%d", line, n)
}
