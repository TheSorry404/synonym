package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/TheSorry404/synonym/internal/disk"
	"github.com/TheSorry404/synonym/internal/ignore"
	"github.com/TheSorry404/synonym/internal/merge"
	"github.com/TheSorry404/synonym/internal/object"
	"github.com/TheSorry404/synonym/internal/replica"
	"github.com/TheSorry404/synonym/internal/tasks"
	"github.com/TheSorry404/synonym/internal/wire"
)

// Session is a connection to the other side of a folder.
type Session struct {
	Here  *replica.Replica
	There Remote
	Meter func(Meter) // progress, may be nil

	conn *wire.Conn
	stop func()
	ctx  context.Context
}

// Meet starts talking to the other end of a stream. The stream is closed with the
// session, or as soon as ctx ends.
func Meet(ctx context.Context, stream io.ReadWriteCloser) (*Session, error) {
	conn := wire.New(stream)
	ctx, gone := context.WithCancelCause(ctx)
	s := &Session{conn: conn, ctx: ctx}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	s.stop = func() {
		stop()
		gone(nil)
	}
	if err := conn.AwaitGreeting(); err != nil {
		s.Close()
		return nil, err
	}
	conn.KeepAlive(pingEvery)
	conn.Watch(silenceLimit, func() { gone(ErrGone) })
	return s, nil
}

// Open brings together a folder here and one on the other side. It can be called
// again to go on with another folder here.
func (s *Session) Open(here *replica.Replica, path string, create bool) error {
	if s.Here != nil {
		s.Here.Unlock()
	}
	s.Here, s.There = here, Remote{}
	return s.call("open", openParams{wire.Protocol, Version, MachineName(), here.ID, path, create}, &s.There, nil)
}

// Connect opens the folder at path on the other end of a stream.
func Connect(ctx context.Context, stream io.ReadWriteCloser, here *replica.Replica, path string, create bool) (*Session, error) {
	s, err := Meet(ctx, stream)
	if err != nil {
		return nil, err
	}
	if err := s.Open(here, path, create); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// Claim uses a pairing code on the other side. It returns the folder that was
// offered there and proof that this is the machine that made the code.
func (s *Session) Claim(id string) (folder string, proof []byte, err error) {
	var r claimReply
	err = s.call("claim", claimParams{id, MachineName()}, &r, nil)
	return r.Folder, r.Proof, err
}

// Close ends the session and gives up the lock on the folder here.
func (s *Session) Close() error {
	s.stop()
	if s.Here != nil {
		s.Here.Unlock()
	}
	return s.conn.Close()
}

// otherName is what the history calls the other side.
func (s *Session) otherName() string {
	if s.Here.Link != nil {
		return s.Here.Link.Name
	}
	return s.There.Name
}

func (s *Session) call(method string, params, result any, on func(wire.Type, []byte) error) error {
	if err := s.conn.Ask(method, params); err != nil {
		return s.lost(err)
	}
	return s.lost(s.conn.Await(result, on))
}

// lost turns errors caused by an interruption into the reason for it.
func (s *Session) lost(err error) error {
	if err != nil && s.ctx.Err() != nil {
		return context.Cause(s.ctx)
	}
	return err
}

func (s *Session) meter(m Meter) {
	if s.Meter != nil {
		s.Meter(m)
	}
}

// receive handles the frames that come before a reply: objects and progress.
func (s *Session) receive(recv *wire.Receiver) func(wire.Type, []byte) error {
	return func(t wire.Type, data []byte) error {
		switch t {
		case wire.Object:
			return recv.Frame(data)
		case wire.Progress:
			var m Meter
			if json.Unmarshal(data, &m) == nil {
				m.Stage = "scan-there"
				s.meter(m)
			}
			return nil
		}
		return fmt.Errorf("unexpected message %q", t)
	}
}

// Comparison is the state of both sides and what a sync would do about it.
type Comparison struct {
	Plan    *merge.Plan
	Here    merge.Side
	There   merge.Side
	Base    object.Files
	BaseID  object.Hash
	thereID object.Hash
	merges  map[string]startedMerge
	settled bool // both sides and their records already agree
}

// startedMerge remembers a line-by-line merge, so that a sync cut off halfway
// finishes it the same way. Computing it again from a half-finished state could
// give a different text when lines repeat.
type startedMerge struct {
	Ours   object.Entry `json:"ours"`
	Theirs object.Entry `json:"theirs"`
	Merged object.Entry `json:"merged"`
}

func (s *Session) mergesPath() string {
	return filepath.Join(s.Here.Dir, "merges-"+s.There.ID+".json")
}

// Compare looks at both sides. Both stay locked until Release or Close.
func (s *Session) Compare(ctx context.Context, choose func(string) merge.Choice) (*Comparison, error) {
	if err := s.Here.Lock(ctx); err != nil {
		return nil, err
	}
	reply, base, err := s.scanAgreed()
	if err != nil {
		return nil, err
	}
	c := &Comparison{BaseID: s.Here.Base(s.There.ID), Base: base, thereID: reply.Tree, merges: map[string]startedMerge{}}
	theirs, err := s.Here.Load(reply.Tree)
	if err != nil {
		return nil, err
	}
	c.Here = merge.Side{Name: "this machine", Files: s.Here.Files, Skipped: s.Here.Last.Skipped, Rules: s.Here.Last.Rules, Fold: s.Here.Fold, Windows: s.Here.Windows}
	c.There = merge.Side{Name: s.There.Name, Files: theirs, Skipped: reply.Skipped, Rules: reply.Rules, Fold: s.There.Fold, Windows: s.There.Windows}
	c.settled = reply.Base == c.BaseID && !c.BaseID.IsZero()

	first, err := merge.Merge(c.Base, c.Here, c.There, merge.Options{Choose: choose})
	if err != nil {
		return nil, err
	}
	if len(first.Texts) == 0 {
		c.Plan = first
		return c, nil
	}
	// Some files changed on both sides. Get their contents and try to combine.
	var want []wire.Item
	for _, t := range first.Texts {
		want = append(want, wire.Item{Hash: t.Theirs.Hash, Path: t.Path, Size: t.Theirs.Size}, wire.Item{Hash: t.Base.Hash, Path: t.Path, Size: t.Base.Size})
	}
	if err := s.fetch(want); err != nil {
		return nil, err
	}
	started := map[string]startedMerge{}
	if data, err := os.ReadFile(s.mergesPath()); err == nil {
		json.Unmarshal(data, &started)
	}
	c.Plan, err = merge.Merge(c.Base, c.Here, c.There, merge.Options{Choose: choose, Text: func(path string, base, ours, theirs object.Entry) (*object.Entry, error) {
		if m, ok := started[path]; ok && (ours == m.Merged && theirs == m.Theirs || ours == m.Ours && theirs == m.Merged) {
			c.merges[path] = m
			return &m.Merged, nil
		}
		var texts [3][]byte
		for i, e := range []object.Entry{base, ours, theirs} {
			var err error
			if texts[i], err = s.Here.Store.Get(e.Hash); err != nil {
				return nil, nil // not available, so it stays a conflict
			}
		}
		text, ok := merge.Text(texts[0], texts[1], texts[2])
		if !ok {
			return nil, nil
		}
		h, err := s.Here.Store.Put(object.Blob, text)
		if err != nil {
			return nil, err
		}
		e := object.Entry{Mode: merge.MergeMode(&base, &ours, &theirs), Hash: h, Size: int64(len(text))}
		c.merges[path] = startedMerge{ours, theirs, e}
		return &e, nil
	}})
	return c, err
}

// scanBoth scans the two sides at the same time. The trees of the other side are
// in the local store when it returns. With rules, only the sides that have some
// are scanned, and reply is updated in place.
func (s *Session) scanBoth(reply *scanReply, ours, theirs []ignore.DirRules) error {
	again := ours != nil || theirs != nil
	here := make(chan error, 1)
	if again && theirs == nil {
		return s.Here.Scan(ours, s.scanMeter())
	}
	if err := s.conn.Ask("scan", scanParams{s.Here.Base(s.There.ID), theirs}); err != nil {
		return s.lost(err)
	}
	go func() {
		if again && ours == nil {
			here <- nil
			return
		}
		here <- s.Here.Scan(ours, s.scanMeter())
	}()
	// Objects may arrive while the local scan is writing to the same store.
	// The store allows that; only its flush would cut a batch in two, which is
	// harmless.
	recv := &wire.Receiver{Sink: s.Here}
	defer recv.Close()
	*reply = scanReply{}
	err := s.lost(s.conn.Await(reply, s.receive(recv)))
	return errors.Join(<-here, err)
}

func (s *Session) scanMeter() func(int, int64) {
	return func(files int, bytes int64) { s.meter(Meter{Stage: "scan-here", Files: files, Bytes: bytes}) }
}

// scanAgreed scans both sides under one set of ignore rules. If an ignore file
// changed on one side, both sides already follow the new version in this sync.
func (s *Session) scanAgreed() (*scanReply, object.Files, error) {
	reply := &scanReply{}
	if err := s.scanBoth(reply, nil, nil); err != nil {
		return nil, nil, err
	}
	base, err := s.commonBase(s.Here.Base(s.There.ID), reply.Base)
	if err != nil {
		return nil, nil, err
	}
	// New rules can uncover folders with ignore files of their own, so this may
	// take more than one step.
	for range 5 {
		ours, theirs := s.agreeOnRules(base, s.Here.Last.Rules, reply.Rules)
		if ours == nil && theirs == nil {
			break
		}
		if err := s.scanBoth(reply, ours, theirs); err != nil {
			return nil, nil, err
		}
	}
	return reply, base, nil
}

// agreeOnRules merges the ignore files of both sides. It returns the rules a
// side has to be scanned with again, or nil if the side already used them.
// Where the files conflict each side keeps its own, and a path that either of
// them excludes is left alone.
func (s *Session) agreeOnRules(base object.Files, ours, theirs []ignore.DirRules) (newOurs, newTheirs []ignore.DirRules) {
	type pair struct{ o, t ignore.DirRules }
	dirs := map[string]*pair{}
	at := func(dir string) *pair {
		if dirs[dir] == nil {
			dirs[dir] = &pair{ignore.DirRules{Dir: dir}, ignore.DirRules{Dir: dir}}
		}
		return dirs[dir]
	}
	for _, r := range ours {
		at(r.Dir).o = r
	}
	for _, r := range theirs {
		at(r.Dir).t = r
	}
	settle := func(dir, name string, o, t *string) (changedOurs, changedTheirs bool) {
		if *o == *t {
			return false, false
		}
		var b []byte
		if e, ok := base[strings.TrimPrefix(dir+"/"+name, "/")]; ok {
			var err error
			if b, err = s.Here.Store.Get(e.Hash); err != nil {
				return false, false
			}
		}
		m, ok := merge.Text(b, []byte(*o), []byte(*t))
		if !ok {
			return false, false
		}
		changedOurs, changedTheirs = *o != string(m), *t != string(m)
		*o, *t = string(m), string(m)
		return changedOurs, changedTheirs
	}
	var again [2]bool
	for dir, p := range dirs {
		o1, t1 := settle(dir, ignore.GitFile, &p.o.Git, &p.t.Git)
		o2, t2 := settle(dir, ignore.SynFile, &p.o.Syn, &p.t.Syn)
		again[0] = again[0] || o1 || o2
		again[1] = again[1] || t1 || t2
	}
	for _, p := range dirs {
		if again[0] {
			newOurs = append(newOurs, p.o)
		}
		if again[1] {
			newTheirs = append(newTheirs, p.t)
		}
	}
	return newOurs, newTheirs
}

// commonBase loads the state both sides agreed on last time.
func (s *Session) commonBase(here, there object.Hash) (object.Files, error) {
	if here.IsZero() || there.IsZero() {
		return object.Files{}, nil
	}
	mine, err := s.Here.Load(here)
	if err != nil {
		return object.Files{}, nil // lost; start over as if newly linked
	}
	if here == there {
		return mine, nil
	}
	// An interrupted sync left the records different.
	recv := &wire.Receiver{Sink: s.Here}
	defer recv.Close()
	if err := s.call("trees", treesParams{there, here}, nil, s.receive(recv)); err != nil {
		var re *wire.RemoteError
		if errors.As(err, &re) {
			return object.Files{}, nil
		}
		return nil, err
	}
	theirs, err := s.Here.Load(there)
	if err != nil {
		return object.Files{}, nil
	}
	return merge.Common(mine, theirs), nil
}

// fetch gets the contents that are not here yet.
func (s *Session) fetch(items []wire.Item) error {
	var need []wire.Item
	var total, got int64
	seen := map[object.Hash]bool{}
	for _, it := range items {
		if !seen[it.Hash] && !s.Here.HasContent(it.Hash) {
			seen[it.Hash] = true
			need = append(need, it)
			total += it.Size
		}
	}
	if len(need) == 0 {
		return nil
	}
	recv := &wire.Receiver{Sink: s.Here, Got: func(n int64) {
		got += n
		s.meter(Meter{Stage: "receive", Files: len(need), Bytes: got, Total: total})
	}}
	defer recv.Close()
	return s.call("get", need, nil, s.receive(recv))
}

// send gives the other side the contents it is missing.
func (s *Session) send(items []wire.Item) error {
	byHash := map[object.Hash]wire.Item{}
	var ask hashes
	for _, it := range items {
		if _, ok := byHash[it.Hash]; !ok {
			byHash[it.Hash] = it
			ask.Hashes = append(ask.Hashes, it.Hash)
		}
	}
	if len(ask.Hashes) == 0 {
		return nil
	}
	var missing hashes
	if err := s.call("missing", ask, &missing, nil); err != nil {
		return err
	}
	var need []wire.Item
	var total int64
	for _, h := range missing.Hashes {
		need = append(need, byHash[h])
		total += byHash[h].Size
	}
	return s.put(need, func(sent int64) { s.meter(Meter{Stage: "send", Files: len(need), Bytes: sent, Total: total}) })
}

func (s *Session) put(items []wire.Item, progress func(int64)) error {
	if len(items) == 0 {
		return nil
	}
	if err := s.conn.Ask("put", nothing{}); err != nil {
		return s.lost(err)
	}
	var sent int64
	if err := s.conn.SendObjects(s.Here, items, func(n int64) {
		sent += n
		if progress != nil {
			progress(sent)
		}
	}); err != nil {
		return s.lost(err)
	}
	if err := s.conn.Send(wire.Done, nothing{}); err != nil {
		return s.lost(err)
	}
	return s.lost(s.conn.Await(nil, nil))
}

func contents(changes []merge.Change) []wire.Item {
	var out []wire.Item
	for _, c := range changes {
		if c.New != nil && c.New.Mode != object.Dir && (c.Old == nil || c.Old.Hash != c.New.Hash) {
			out = append(out, wire.Item{Hash: c.New.Hash, Path: c.Path, Size: c.New.Size})
		}
	}
	return out
}

// Report is what a sync did.
type Report struct {
	ID        string
	Sent      []merge.Change // made on the other side
	Received  []merge.Change // made here
	Conflicts []merge.Conflict
	Held      []merge.Held
	Combined  []string
	FailedHere,
	FailedThere []replica.Failure
	Here, There merge.Side
	HasTasks    bool // the other side has, or just lost, a syn.yml
	HadTasks    bool // it had one before this sync
}

// ChangedThere lists the paths that were changed on the other side.
func (r *Report) ChangedThere() []string { return touched(r.Sent, r.FailedThere) }

// Deletion describes a sync that would delete a large part of a folder.
type Deletion struct {
	There        bool
	Count, Total int
}

// ErrDeclined means the user did not confirm a large deletion.
var ErrDeclined = errors.New("stopped; nothing was changed")

// deletions counts files that would disappear for good. A file whose content
// turns up under another name was moved, not deleted.
func deletions(files object.Files, changes []merge.Change) int {
	added := map[object.Hash]bool{}
	for _, c := range changes {
		if c.New != nil && c.Old == nil {
			added[c.New.Hash] = true
		}
	}
	n := 0
	for _, c := range changes {
		if c.New == nil && c.Old.Mode != object.Dir && !added[c.Old.Hash] {
			n++
		}
	}
	return n
}

// Sync carries out a comparison. Both sides stay locked. confirm is asked before more than half of the
// files on a side are deleted.
func (s *Session) Sync(ctx context.Context, c *Comparison, confirm func(Deletion) bool) (*Report, error) {
	plan := c.Plan
	r := &Report{ID: replica.RandomID(), Sent: plan.ToTheirs, Received: plan.ToOurs, Conflicts: plan.Conflicts, Held: plan.Held, Combined: plan.Combined, Here: c.Here, There: c.There}
	for i, side := range []struct {
		files   object.Files
		changes []merge.Change
	}{{c.Here.Files, plan.ToOurs}, {c.There.Files, plan.ToTheirs}} {
		if n := deletions(side.files, side.changes); 2*n > len(side.files) {
			if confirm == nil || !confirm(Deletion{There: i == 1, Count: n, Total: len(side.files)}) {
				return nil, ErrDeclined
			}
		}
	}

	_, had := c.There.Files[tasks.FileName]
	r.HadTasks = had
	if plan.Empty() {
		r.HasTasks = had
		base := merge.Agree(c.Base, c.Here.Files, c.There.Files)
		tree, err := s.Here.PutTree(base)
		if err != nil {
			return nil, err
		}
		if c.settled && tree == c.BaseID {
			return r, nil
		}
		return r, s.commit(tree, object.Hash{}, commitParams{})
	}

	if err := s.fetch(contents(plan.ToOurs)); err != nil {
		return nil, err
	}
	if err := s.send(contents(plan.ToTheirs)); err != nil {
		return nil, err
	}
	if len(c.merges) > 0 {
		data, err := json.Marshal(c.merges)
		if err != nil {
			return nil, err
		}
		if err := errors.Join(s.Here.Store.Flush(), disk.WriteFile(s.mergesPath(), data, 0o600)); err != nil {
			return nil, err
		}
	}

	before := s.Here.Tree
	var there applyReply
	s.meter(Meter{Stage: "apply"})
	if len(plan.ToTheirs) > 0 {
		if err := s.call("apply", applyParams{plan.ToTheirs}, &there, nil); err != nil {
			return nil, err
		}
	}
	r.FailedThere = there.Failed
	failed, err := s.Here.Apply(plan.ToOurs)
	if err != nil {
		return nil, err
	}
	r.FailedHere = failed

	theirs := c.There.Files
	dropped := map[string]bool{}
	for _, f := range there.Failed {
		dropped[f.Path] = true
	}
	for _, ch := range plan.ToTheirs {
		switch {
		case dropped[ch.Path]:
		case ch.New == nil:
			delete(theirs, ch.Path)
		default:
			theirs[ch.Path] = *ch.New
		}
	}
	for _, ch := range plan.ToTheirs { // see Apply: filled folders are not empty
		for d := filepath.ToSlash(filepath.Dir(ch.Path)); d != "." && ch.New != nil; d = filepath.ToSlash(filepath.Dir(d)) {
			if theirs[d] == object.EmptyDir {
				delete(theirs, d)
			}
		}
	}
	_, has := theirs[tasks.FileName]
	r.HasTasks = had || has

	theirTree, err := s.Here.PutTree(theirs)
	if err != nil {
		return nil, err
	}
	base, err := s.Here.PutTree(merge.Agree(c.Base, s.Here.Files, theirs))
	if err != nil {
		return nil, err
	}
	known := theirTree
	if len(plan.ToTheirs) > 0 && there.Tree != theirTree {
		known = object.Hash{} // they have something else; send everything
	}
	in, out := len(r.Received)-len(r.FailedHere), len(r.Sent)-len(r.FailedThere)
	if err := s.commit(base, known, commitParams{ID: r.ID, Kind: "sync", In: out, Out: in}); err != nil {
		return nil, err
	}
	return r, s.record(replica.Event{
		ID: r.ID, Kind: "sync", Before: before, Base: c.BaseID, PeerBefore: c.thereID, PeerAfter: theirTree, In: in, Out: out,
	})
}

// record adds an event to the history here.
func (s *Session) record(e replica.Event) error {
	e.With, e.Peer, e.After = s.otherName(), s.There.ID, s.Here.Tree
	err := s.Here.Record(e)
	if err == nil && s.Here.GCDue() {
		_, err = s.Here.GC()
	}
	return err
}

// commit records the new agreed state on both sides.
func (s *Session) commit(base, known object.Hash, p commitParams) error {
	list, err := s.Here.TreesBeyond(base, known)
	if err != nil {
		return err
	}
	items := make([]wire.Item, len(list))
	for i, h := range list {
		items[i].Hash = h
	}
	if err := s.put(items, nil); err != nil {
		return err
	}
	if err := s.Here.Store.Flush(); err != nil {
		return err
	}
	p.Base = base
	if err := s.call("commit", p, nil, nil); err != nil {
		return err
	}
	if err := s.Here.SetBase(s.There.ID, base); err != nil {
		return err
	}
	os.Remove(s.mergesPath())
	s.Here.ClearIncoming()
	return nil
}

// Release lets go of both folders, so others can work on them while the session
// stays open.
func (s *Session) Release() error {
	s.Here.Unlock()
	return s.call("unlock", nothing{}, nil, nil)
}

// Contents returns the two versions of a file, for showing a difference.
func (s *Session) Contents(ours, theirs *object.Entry, path string) (a, b []byte, err error) {
	read := func(e *object.Entry) ([]byte, error) {
		if e == nil {
			return nil, nil
		}
		if err := s.fetch([]wire.Item{{Hash: e.Hash, Path: path, Size: e.Size}}); err != nil {
			return nil, err
		}
		f, err := s.Here.OpenContent(e.Hash, path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		var buf bytes.Buffer
		_, err = io.Copy(&buf, f)
		return buf.Bytes(), err
	}
	if a, err = read(ours); err != nil {
		return nil, nil, err
	}
	b, err = read(theirs)
	return a, b, err
}

// UndoReport is what an undo did.
type UndoReport struct {
	Event                   replica.Event
	Here, There             []string // paths put back
	KeptHere, KeptThere     []string // changed since, so left alone
	FailedHere, FailedThere []replica.Failure
	HasTasks                bool
}

// Undo puts both sides back to how they were before a sync. With onlyThere the
// folder here is not touched; that is how a failed deployment is rolled back.
func (s *Session) Undo(ctx context.Context, e replica.Event, onlyThere bool) (*UndoReport, error) {
	if err := s.Here.Lock(ctx); err != nil {
		return nil, err
	}
	reply, base, err := s.scanAgreed()
	if err != nil {
		return nil, err
	}
	baseID := s.Here.Base(s.There.ID)
	var there revertReply
	if err := s.call("revert", revertParams{e.ID}, &there, nil); err != nil {
		return nil, err
	}
	before := s.Here.Tree
	out := &UndoReport{Event: e, There: there.Reverted, KeptThere: there.Kept, FailedThere: there.Failed}
	if !onlyThere {
		if out.Here, out.KeptHere, out.FailedHere, err = s.Here.Revert(e); err != nil {
			return nil, err
		}
	}
	// The undone paths go back to the common state from before the sync, so the
	// next sync sees the same differences as that one did.
	old, err := s.Here.Load(e.Base)
	if err != nil {
		old = object.Files{}
	}
	for _, p := range append(append([]string(nil), out.Here...), out.There...) {
		if b, ok := old[p]; ok {
			base[p] = b
		} else {
			delete(base, p)
		}
	}
	tree, err := s.Here.PutTree(base)
	if err != nil {
		return nil, err
	}
	id := replica.RandomID()
	if err := s.commit(tree, object.Hash{}, commitParams{ID: id, Kind: "undo", Undoes: e.ID, In: len(out.There), Out: len(out.Here)}); err != nil {
		return nil, err
	}
	if theirs, err := s.Here.Load(reply.Tree); err == nil {
		_, out.HasTasks = theirs[tasks.FileName]
	}
	return out, s.record(replica.Event{
		ID: id, Kind: "undo", Undoes: e.ID, Before: before, Base: baseID, In: len(out.Here), Out: len(out.There),
	})
}

// FetchFor gets the contents these changes need, as far as the other side has
// them.
func (s *Session) FetchFor(changes []merge.Change) error { return s.fetch(contents(changes)) }

// Run runs tasks on the other side.
func (s *Session) Run(changed, only []string, all, force bool, emit func(tasks.Event)) (*RunReply, error) {
	var out RunReply
	err := s.call("run", runParams{changed, only, all, force}, &out, func(t wire.Type, data []byte) error {
		var e tasks.Event
		if t == wire.Output && json.Unmarshal(data, &e) == nil {
			emit(e)
		}
		return nil
	})
	return &out, err
}

// Tasks lists the tasks on the other side.
func (s *Session) Tasks() ([]tasks.Info, error) {
	var out infos
	err := s.call("tasks", nothing{}, &out, nil)
	return out.Tasks, err
}

// StopTasks stops services on the other side; an empty name means all.
func (s *Session) StopTasks(name string) ([]string, error) {
	var p, out names
	if name != "" {
		p.Names = []string{name}
	}
	err := s.call("stop", p, &out, nil)
	return out.Names, err
}

// Logs copies the output of a task on the other side to w.
func (s *Session) Logs(name string, lines int, follow bool, w io.Writer) error {
	return s.call("logs", logsParams{name, lines, follow}, nil, func(t wire.Type, data []byte) error {
		if t == wire.Output {
			_, err := w.Write(data)
			return err
		}
		return nil
	})
}

// Extra lists paths under dir that an ignore rule would have to name to keep
// files made by tasks where they are: a folder if everything in it is new.
func Extra(made []string, before object.Files) []string {
	folders := map[string]bool{}
	for p := range before {
		for d := filepath.ToSlash(filepath.Dir(p)); d != "."; d = filepath.ToSlash(filepath.Dir(d)) {
			folders[d] = true
		}
	}
	var out []string
	seen := map[string]bool{}
	for _, p := range made {
		name := p
		for i := range p {
			if p[i] == '/' && !folders[p[:i]] {
				name = p[:i+1]
				break
			}
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

// Ignored builds the matcher for the rules here.
func Ignored(r *replica.Replica) *ignore.Matcher { return ignore.New(r.Last.Rules) }

// LastUndoable finds the newest change that has not been undone.
func LastUndoable(events []replica.Event) (replica.Event, bool) {
	undone := map[string]bool{}
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		switch {
		case e.Kind == "undo":
			undone[e.Undoes] = true
		case (e.Kind == "sync" || e.Kind == "restore") && !undone[e.ID]:
			return e, true
		}
	}
	return replica.Event{}, false
}
