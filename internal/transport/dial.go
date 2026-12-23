// Package transport reaches the other side of a link.
package transport

import (
	"context"
	"fmt"
	"io"
	"net"

	"github.com/TheSorry404/synonym/internal/device"
	"github.com/TheSorry404/synonym/internal/engine"
	"github.com/TheSorry404/synonym/internal/replica"
)

// Options lets the caller show what is going on. All fields may be nil.
type Options struct {
	Say   func(string)            // something worth telling
	Meter func(sent, total int64) // synonym itself is being sent over
	// Quiet makes ssh fail where it would otherwise ask for a password or
	// whether to trust a host.
	Quiet bool
}

// Dial connects to the synonym on the other side, installing it first where that
// is possible. It may update link if the other side has moved.
func Dial(ctx context.Context, link *replica.Link, opt Options) (io.ReadWriteCloser, error) {
	if opt.Say == nil {
		opt.Say = func(string) {}
	}
	if opt.Meter == nil {
		opt.Meter = func(int64, int64) {}
	}
	switch link.Kind {
	case "ssh":
		// The keep-alive options only matter while ssh is connecting; after
		// that both sides watch the connection themselves.
		argv := []string{"ssh", "-T", "-o", "ConnectTimeout=20"}
		if opt.Quiet {
			argv = []string{"ssh", "-T", "-o", "ConnectTimeout=5", "-o", "BatchMode=yes"}
		}
		return overShell(ctx, link, append(argv, "--", link.Target, "sh"), opt)
	case "command":
		return overShell(ctx, link, append(append([]string(nil), link.Command...), "sh"), opt)
	case "device":
		return device.Dial(ctx, link)
	case "folder":
		near, far := net.Pipe()
		go engine.Serve(ctx, far, engine.ServeOptions{Resolve: func(path string) (string, bool, error) {
			return path, false, nil
		}})
		return near, nil
	}
	return nil, fmt.Errorf("unknown kind of link %q", link.Kind)
}
