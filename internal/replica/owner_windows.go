package replica

import "os"

func inheritOwner(*os.Root, string, os.FileInfo) {}
