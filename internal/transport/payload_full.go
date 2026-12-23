//go:build !agent

package transport

import "embed"

//go:embed payload
var payloads embed.FS
