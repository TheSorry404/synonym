package merge

import "bytes"

// maxEdits bounds the work spent on comparing two texts. Files further apart
// than this are treated as having nothing in common.
const maxEdits = 4000

// IsText reports whether data can be merged line by line.
func IsText(data []byte) bool {
	return bytes.IndexByte(data[:min(len(data), 8000)], 0) < 0
}

func splitLines(data []byte) []string {
	var out []string
	for len(data) > 0 {
		i := bytes.IndexByte(data, '\n') + 1
		if i == 0 {
			i = len(data)
		}
		out = append(out, string(data[:i]))
		data = data[i:]
	}
	return out
}

// match is a run of equal lines: a[A:A+N] equals b[B:B+N].
type match struct{ A, B, N int }

// matches finds the common lines of a and b with Myers' algorithm. The second
// result is false if they are too different to compare.
func matches(a, b []string) ([]match, bool) {
	start := 0
	for start < len(a) && start < len(b) && a[start] == b[start] {
		start++
	}
	endA, endB := len(a), len(b)
	for endA > start && endB > start && a[endA-1] == b[endB-1] {
		endA--
		endB--
	}
	var out []match
	add := func(x, y, n int) {
		if n == 0 {
			return
		}
		if k := len(out); k > 0 && out[k-1].A+out[k-1].N == x && out[k-1].B+out[k-1].N == y {
			out[k-1].N += n
			return
		}
		out = append(out, match{x, y, n})
	}
	add(0, 0, start)
	mid, ok := myers(a[start:endA], b[start:endB])
	if !ok {
		return nil, false
	}
	for _, m := range mid {
		add(start+m.A, start+m.B, m.N)
	}
	add(endA, endB, len(a)-endA)
	return out, true
}

func myers(a, b []string) ([]match, bool) {
	n, m := len(a), len(b)
	if n == 0 || m == 0 {
		return nil, true
	}
	limit := min(n+m, maxEdits)
	v := make([]int, 2*limit+2)
	var trace [][]int
	for d := 0; d <= limit; d++ {
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || k != d && v[limit+k-1] < v[limit+k+1] {
				x = v[limit+k+1]
			} else {
				x = v[limit+k-1] + 1
			}
			y := x - k
			for x < n && y < m && a[x] == b[y] {
				x++
				y++
			}
			v[limit+k] = x
			if x >= n && y >= m {
				return backtrack(trace, limit, d, n, m), true
			}
		}
		// Only the diagonals touched so far matter to the way back.
		trace = append(trace, append([]int(nil), v[limit-d:limit+d+1]...))
	}
	return nil, false
}

func backtrack(trace [][]int, limit, d, x, y int) []match {
	var rev []match
	for ; d > 0; d-- {
		prev := trace[d-1] // holds diagonals -(d-1)..d-1
		at := func(k int) int {
			if k < -(d-1) || k > d-1 {
				return -1
			}
			return prev[k+d-1]
		}
		k := x - y
		var pk int
		if k == -d || k != d && at(k-1) < at(k+1) {
			pk = k + 1
		} else {
			pk = k - 1
		}
		px := at(pk)
		py := px - pk
		// The step from (px,py) is one insertion or deletion, then a run.
		sx, sy := px, py
		if pk == k+1 {
			sy++
		} else {
			sx++
		}
		if x > sx {
			rev = append(rev, match{sx, sy, x - sx})
		}
		x, y = px, py
	}
	if x > 0 {
		rev = append(rev, match{0, 0, x})
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

// Text merges two versions of a file that started from base. It reports false
// when both sides changed the same or neighboring lines.
func Text(base, ours, theirs []byte) ([]byte, bool) {
	if !IsText(base) || !IsText(ours) || !IsText(theirs) {
		return nil, false
	}
	b, o, t := splitLines(base), splitLines(ours), splitLines(theirs)
	mo, ok1 := matches(b, o)
	mt, ok2 := matches(b, t)
	if !ok1 || !ok2 {
		return nil, false
	}
	// Where each base line went, or -1 if it was changed or removed.
	toO, toT := lineMap(len(b), mo), lineMap(len(b), mt)

	var out bytes.Buffer
	ib, io, it := 0, 0, 0
	for {
		// Copy lines that all three still share.
		for ib < len(b) && toO[ib] == io && toT[ib] == it {
			out.WriteString(b[ib])
			ib, io, it = ib+1, io+1, it+1
		}
		if ib == len(b) && io == len(o) && it == len(t) {
			return out.Bytes(), true
		}
		// Find the next line all three share; what lies before it changed.
		nb := ib
		for nb < len(b) && (toO[nb] < io || toT[nb] < it) {
			nb++
		}
		no, nt := len(o), len(t)
		if nb < len(b) {
			no, nt = toO[nb], toT[nb]
		}
		cb, co, ct := b[ib:nb], o[io:no], t[it:nt]
		switch {
		case equal(co, ct), equal(cb, ct):
			write(&out, co)
		case equal(cb, co):
			write(&out, ct)
		default:
			return nil, false
		}
		ib, io, it = nb, no, nt
	}
}

func lineMap(n int, ms []match) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = -1
	}
	for _, m := range ms {
		for i := 0; i < m.N; i++ {
			out[m.A+i] = m.B + i
		}
	}
	return out
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func write(out *bytes.Buffer, lines []string) {
	for _, l := range lines {
		out.WriteString(l)
	}
}
