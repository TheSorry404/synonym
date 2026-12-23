package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/TheSorry404/synonym/internal/merge"
	"github.com/TheSorry404/synonym/internal/object"
	"github.com/TheSorry404/synonym/internal/replica"
	"github.com/TheSorry404/synonym/internal/tasks"
	"github.com/TheSorry404/synonym/internal/wire"
)

// ServeOptions limits what the asking side may do.
type ServeOptions struct {
	// Resolve turns the requested path into a folder and says whether syn.yml
	// may be run there, or it refuses. Nil allows everything the user running
	// this can do; that is right for ssh, where the asker already has a shell.
	Resolve func(path string) (folder string, tasks bool, err error)
	// Claim uses a pairing code that waits on this machine. Nil if the asker has
	// no business with codes.
	Claim func(id, name string) (folder string, proof []byte, err error)
	// Gone is called when the other side has gone silent, before Serve
	// returns. Serve itself may be stuck writing to a dead connection.
	Gone func()
}

type server struct {
	conn    *wire.Conn
	opt     ServeOptions
	asker   openParams
	folder  *replica.Replica
	noTasks bool
	locked  bool
	before  object.Hash // tree found by the scan
}

// Both sides send a sign of life this often, and give up on a peer that has
// been silent for this long.
const (
	pingEvery    = 10 * time.Second
	silenceLimit = 45 * time.Second
)

// ErrGone means the other side has gone silent.
var ErrGone = errors.New("the other side stopped answering")

type refusal struct{ code, msg string }

func (r *refusal) Error() string { return r.msg }

// Serve answers one connection until it ends.
func Serve(ctx context.Context, stream io.ReadWriteCloser, opt ServeOptions) error {
	conn := wire.New(stream)
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	s := &server{conn: conn, opt: opt}
	defer s.unlock()
	if err := conn.Greet(); err != nil {
		return err
	}
	ctx, gone := context.WithCancelCause(ctx)
	defer gone(nil)
	conn.KeepAlive(pingEvery)
	conn.Watch(silenceLimit, func() {
		if opt.Gone != nil {
			opt.Gone()
		}
		gone(ErrGone)
		conn.Close()
	})
	for {
		t, data, err := conn.Recv()
		if errors.Is(err, io.EOF) || ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if err != nil {
			return err
		}
		if t != wire.Request {
			return fmt.Errorf("unexpected message %q", t)
		}
		var call wire.Call
		if err := json.Unmarshal(data, &call); err != nil {
			return err
		}
		result, err := s.handle(ctx, call)
		var reply wire.Reply
		if err != nil {
			reply.Error = err.Error()
			var r *refusal
			if errors.As(err, &r) {
				reply.Code = r.code
			}
		} else if reply.Result, err = json.Marshal(result); err != nil {
			return err
		}
		if err := conn.Send(wire.Response, reply); err != nil {
			return err
		}
	}
}

func (s *server) unlock() {
	if s.locked {
		s.folder.Unlock()
		s.locked = false
	}
}

func (s *server) lock(ctx context.Context) error {
	if s.locked {
		return nil
	}
	if err := s.folder.Lock(ctx); err != nil {
		return err
	}
	s.locked = true
	return nil
}

func decode[T any](raw json.RawMessage) (v T, err error) {
	return v, json.Unmarshal(raw, &v)
}

func (s *server) handle(ctx context.Context, call wire.Call) (any, error) {
	if call.Method == "open" {
		p, err := decode[openParams](call.Params)
		if err != nil {
			return nil, err
		}
		return s.open(p)
	}
	if call.Method == "claim" && s.opt.Claim != nil {
		p, err := decode[claimParams](call.Params)
		if err != nil {
			return nil, err
		}
		folder, proof, err := s.opt.Claim(p.ID, p.Name)
		return claimReply{folder, proof}, err
	}
	if s.folder == nil {
		return nil, errors.New("no folder is open")
	}
	switch call.Method {
	case "scan":
		p, err := decode[scanParams](call.Params)
		if err != nil {
			return nil, err
		}
		return s.scan(ctx, p)
	case "unlock":
		s.unlock()
		return nothing{}, nil
	case "run":
		p, err := decode[runParams](call.Params)
		if err != nil {
			return nil, err
		}
		return s.run(ctx, p)
	case "tasks":
		return infos{tasks.List(s.taskDir())}, nil
	case "stop":
		p, err := decode[names](call.Params)
		if err != nil {
			return nil, err
		}
		if s.noTasks {
			return nil, noTasks()
		}
		name := ""
		if len(p.Names) > 0 {
			name = p.Names[0]
		}
		stopped, err := tasks.Stop(ctx, s.taskDir(), name)
		return names{stopped}, err
	case "logs":
		p, err := decode[logsParams](call.Params)
		if err != nil {
			return nil, err
		}
		lctx, cancel := s.untilHangup(ctx, p.Follow)
		defer cancel()
		return nothing{}, tasks.Logs(lctx, s.taskDir(), p.Name, p.Lines, p.Follow, outputWriter{s.conn})
	}

	// Everything below works on the state found by the last scan.
	if !s.locked || s.folder.Last == nil {
		return nil, errors.New("the folder has not been scanned")
	}
	switch call.Method {
	case "trees":
		p, err := decode[treesParams](call.Params)
		if err != nil {
			return nil, err
		}
		return nothing{}, s.sendTrees(p.Root, p.Known)
	case "missing":
		p, err := decode[hashes](call.Params)
		if err != nil {
			return nil, err
		}
		out := hashes{}
		for _, h := range p.Hashes {
			if !s.folder.HasContent(h) {
				out.Hashes = append(out.Hashes, h)
			}
		}
		return out, nil
	case "put":
		return s.put()
	case "get":
		items, err := decode[[]wire.Item](call.Params)
		if err != nil {
			return nil, err
		}
		return nothing{}, s.conn.SendObjects(s.folder, items, nil)
	case "apply":
		p, err := decode[applyParams](call.Params)
		if err != nil {
			return nil, err
		}
		failed, err := s.folder.Apply(p.Changes)
		return applyReply{failed, s.folder.Tree}, err
	case "commit":
		p, err := decode[commitParams](call.Params)
		if err != nil {
			return nil, err
		}
		return nothing{}, s.commit(p)
	case "revert":
		p, err := decode[revertParams](call.Params)
		if err != nil {
			return nil, err
		}
		return s.revert(p.ID)
	}
	return nil, fmt.Errorf("unknown request %q", call.Method)
}

// expandHome resolves a path the way scp does: relative to the home folder.
func expandHome(path string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	switch {
	case path == "~" || path == "":
		return home, nil
	case strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`):
		return filepath.Join(home, path[2:]), nil
	case filepath.IsAbs(path):
		return filepath.Clean(path), nil
	}
	return filepath.Join(home, path), nil
}

func (s *server) open(p openParams) (*Remote, error) {
	if p.Protocol != wire.Protocol {
		return nil, &refusal{codeProtocol, fmt.Sprintf("the two sides run incompatible versions of synonym (%s there, %s here); update both", p.Version, Version)}
	}
	s.noTasks = false
	var path string
	var err error
	if s.opt.Resolve != nil {
		var allowed bool
		path, allowed, err = s.opt.Resolve(p.Path)
		s.noTasks = !allowed
	} else {
		path, err = expandHome(p.Path)
	}
	if err != nil {
		return nil, &refusal{codeRefused, err.Error()}
	}
	out := &Remote{Protocol: wire.Protocol, Version: Version, Name: MachineName(), OS: runtime.GOOS, NoTasks: s.noTasks}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if !p.Create {
			return nil, fmt.Errorf("the folder %s does not exist on %s", path, out.Name)
		}
		if err := os.MkdirAll(path, 0o755); err != nil {
			return nil, err
		}
		out.Created = true
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	for _, e := range entries[:min(len(entries), 1000)] {
		out.Names = append(out.Names, e.Name())
	}
	s.unlock()
	s.folder = nil
	if s.folder, err = replica.Create(path); err != nil {
		return nil, err
	}
	s.asker = p
	out.ID, out.Root, out.Windows, out.Fold = s.folder.ID, s.folder.Root, s.folder.Windows, s.folder.Fold
	return out, nil
}

func (s *server) progress(stage string) func(int, int64) {
	last := time.Now()
	return func(files int, bytes int64) {
		if time.Since(last) > 200*time.Millisecond {
			last = time.Now()
			s.conn.Send(wire.Progress, Meter{Stage: stage, Files: files, Bytes: bytes})
		}
	}
}

func (s *server) scan(ctx context.Context, p scanParams) (*scanReply, error) {
	if err := s.lock(ctx); err != nil {
		return nil, err
	}
	if err := s.folder.Scan(p.Rules, s.progress("scan")); err != nil {
		return nil, err
	}
	s.before = s.folder.Tree
	if err := s.sendTrees(s.folder.Tree, p.Known); err != nil {
		return nil, err
	}
	return &scanReply{s.folder.Tree, s.folder.Base(s.asker.ID), s.folder.Last.Skipped, s.folder.Last.Rules}, nil
}

func (s *server) sendTrees(root, known object.Hash) error {
	list, err := s.folder.TreesBeyond(root, known)
	if err != nil {
		return err
	}
	items := make([]wire.Item, len(list))
	for i, h := range list {
		items[i].Hash = h
	}
	return s.conn.SendObjects(s.folder, items, nil)
}

// put receives objects until the asker says it is done.
func (s *server) put() (any, error) {
	recv := &wire.Receiver{Sink: s.folder}
	defer recv.Close()
	var failed error
	for {
		t, data, err := s.conn.Recv()
		if err != nil {
			return nil, err
		}
		switch {
		case t == wire.Done:
			return nothing{}, failed
		case t != wire.Object:
			return nil, fmt.Errorf("unexpected message %q", t)
		case failed == nil:
			// After an error, keep reading so the asker can finish sending.
			failed = recv.Frame(data)
		}
	}
}

func (s *server) commit(p commitParams) error {
	if _, err := s.folder.Load(p.Base); err != nil {
		return fmt.Errorf("the agreed state did not arrive: %w", err)
	}
	if err := s.folder.Store.Flush(); err != nil {
		return err
	}
	old := s.folder.Base(s.asker.ID)
	if err := s.folder.SetBase(s.asker.ID, p.Base); err != nil {
		return err
	}
	s.folder.ClearIncoming()
	if p.Kind == "" {
		return nil
	}
	err := s.folder.Record(replica.Event{
		ID: p.ID, Kind: p.Kind, With: s.asker.Name, Peer: s.asker.ID, Undoes: p.Undoes,
		Before: s.before, After: s.folder.Tree, Base: old, In: p.In, Out: p.Out,
	})
	s.before = s.folder.Tree
	if err == nil && s.folder.GCDue() {
		_, err = s.folder.GC()
	}
	return err
}

func (s *server) revert(id string) (*revertReply, error) {
	events, err := s.folder.History()
	if err != nil {
		return nil, err
	}
	for _, e := range events {
		if e.ID == id && e.Peer == s.asker.ID {
			reverted, kept, failed, err := s.folder.Revert(e)
			return &revertReply{reverted, kept, failed}, err
		}
	}
	return nil, errors.New("this sync is no longer in the history on " + MachineName())
}

func noTasks() error {
	return &refusal{codeRefused, "this machine may not run commands on " + MachineName() + ". To allow it, run there, in the folder: syn pair --allow-run"}
}

func (s *server) taskDir() string { return filepath.Join(s.folder.Dir, "tasks") }

type outputWriter struct{ conn *wire.Conn }

func (w outputWriter) Write(p []byte) (int, error) {
	if err := w.conn.SendRaw(wire.Output, p); err != nil {
		return 0, err
	}
	return len(p), w.conn.Flush()
}

// untilHangup returns a context that ends when the asker disconnects. The
// watcher must only run while the asker is silent, waiting for a reply.
func (s *server) untilHangup(ctx context.Context, watch bool) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	if watch {
		go func() {
			s.conn.WaitHangup()
			cancel()
		}()
	}
	return ctx, cancel
}

func (s *server) run(ctx context.Context, p runParams) (*RunReply, error) {
	if s.noTasks {
		return nil, noTasks()
	}
	before := s.folder.Files.Clone()
	s.unlock() // tasks can take long, and they have a lock of their own
	cfg, err := tasks.Load(s.folder.Root)
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		cfg = &tasks.Config{} // still stops services from an earlier syn.yml
	}
	out := &RunReply{Rollback: cfg.Rollback}
	rctx, cancel := s.untilHangup(ctx, true)
	defer cancel()
	out.Results, err = tasks.Run(rctx, cfg, tasks.Options{
		Root: s.folder.Root, State: s.taskDir(),
		Changed: p.Changed, Only: p.Only, All: p.All, Force: p.Force,
		Emit: func(e tasks.Event) { s.conn.Send(wire.Output, e) },
	})
	if err != nil {
		return nil, err
	}
	if len(out.Results) > 0 && len(before) > 0 {
		out.Made = s.made(rctx, before)
	}
	return out, nil
}

// made lists files that appeared or changed since before.
func (s *server) made(ctx context.Context, before object.Files) []string {
	if s.lock(ctx) != nil {
		return nil
	}
	defer s.unlock()
	if s.folder.Scan(nil, nil) != nil {
		return nil
	}
	var out []string
	for _, c := range replica.Diff(before, s.folder.Files) {
		if c.New != nil && c.New.Mode != object.Dir {
			out = append(out, c.Path)
		}
	}
	return out
}

func touched(changes []merge.Change, failed []replica.Failure) []string {
	bad := map[string]bool{}
	for _, f := range failed {
		bad[f.Path] = true
	}
	var out []string
	for _, c := range changes {
		if !bad[c.Path] {
			out = append(out, c.Path)
		}
	}
	return out
}
