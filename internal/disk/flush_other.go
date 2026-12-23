//go:build !linux

package disk

import "os"

// FlushesAll says that FlushAll does not exist here.
const FlushesAll = false

// FlushAll is not available.
func FlushAll(*os.File) error { panic("not available") }
