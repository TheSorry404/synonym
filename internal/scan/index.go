package scan

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"os"

	"github.com/TheSorry404/synonym/internal/disk"
	"github.com/TheSorry404/synonym/internal/ignore"
	"github.com/TheSorry404/synonym/internal/object"
)

// Stat is what the file system says about a file without opening it. If it has
// not changed, neither has the content.
type Stat struct {
	Size  int64
	MTime int64
	CTime int64  // 0 where the system does not provide it
	Ino   uint64 // 0 where the system does not provide it
}

// IndexEntry remembers the result of reading a file.
type IndexEntry struct {
	Stat
	Mode  object.Mode
	Hash  object.Hash
	Class ignore.Decision
	// Fresh marks a file that was read so soon after it changed that a second
	// change could have left the same timestamp. It is read again next time.
	Fresh bool
}

// Index maps paths to what was found in them last time.
type Index map[string]IndexEntry

const indexMagic = "SYNINDX1"

// LoadIndex reads an index. A missing or damaged file gives an empty index,
// which only costs time: every file is read again.
func LoadIndex(path string) Index {
	data, err := os.ReadFile(path)
	n := len(data) - sha256.Size
	if err != nil || n < len(indexMagic) || string(data[:len(indexMagic)]) != indexMagic {
		return Index{}
	}
	if sum := sha256.Sum256(data[:n]); string(sum[:]) != string(data[n:]) {
		return Index{}
	}
	ix, err := decodeIndex(data[len(indexMagic):n])
	if err != nil {
		return Index{}
	}
	return ix
}

func decodeIndex(data []byte) (Index, error) {
	bad := errors.New("damaged index")
	varint := func() int64 {
		v, n := binary.Varint(data)
		if n <= 0 {
			data = nil
			return 0
		}
		data = data[n:]
		return v
	}
	ix := Index{}
	for len(data) > 0 {
		n := varint()
		if n <= 0 || int64(len(data)) < n {
			return nil, bad
		}
		path := string(data[:n])
		data = data[n:]
		var e IndexEntry
		if len(data) < 3+len(e.Hash) {
			return nil, bad
		}
		e.Mode, e.Class, e.Fresh = object.Mode(data[0]), ignore.Decision(data[1]), data[2] == 1
		copy(e.Hash[:], data[3:])
		data = data[3+len(e.Hash):]
		e.Size, e.MTime, e.CTime, e.Ino = varint(), varint(), varint(), uint64(varint())
		ix[path] = e
	}
	return ix, nil
}

// Save writes the index, replacing the old file in one step.
func (ix Index) Save(path string) error {
	data := []byte(indexMagic)
	for p, e := range ix {
		data = binary.AppendVarint(data, int64(len(p)))
		data = append(data, p...)
		fresh := byte(0)
		if e.Fresh {
			fresh = 1
		}
		data = append(data, byte(e.Mode), byte(e.Class), fresh)
		data = append(data, e.Hash[:]...)
		for _, v := range []int64{e.Size, e.MTime, e.CTime, int64(e.Ino)} {
			data = binary.AppendVarint(data, v)
		}
	}
	sum := sha256.Sum256(data)
	return disk.WriteFile(path, append(data, sum[:]...), 0o600)
}
