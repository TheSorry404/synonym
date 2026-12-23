# How synonym works

This is for people who want to know whether they can trust it, or who want to
change it.

## The idea

git merges two branches by comparing both with their common ancestor. synonym does
the same with two folders. The ancestor, called the *base* in the code, is the
state both sides had in common after the last sync.

For every path there are three versions: base, ours, theirs.

| base | ours | theirs | result |
|---|---|---|---|
| A | A | B | take theirs |
| A | B | A | take ours |
| A | B | B | nothing to do |
| A | – | A | delete there |
| A | – | B | an edit beats a deletion: restore it here |
| – | A | B | conflict |
| A | B | C | try to merge line by line, otherwise a conflict |

Without the base, "deleted here" and "created there" look the same. That is the
problem with copying tools, and the reason synonym keeps state at all.

**The base only moves forward for paths where both sides really are the same after
a sync.** Conflicts, files that could not be written and files held back for some
other reason simply keep their old base. So there is no separate list of conflicts
that could get out of step: the next sync looks again and finds the same
difference, or finds that it is gone.

If the base is lost, or the two sides remember different ones because a sync was
cut off in its last step, only what both agree on is used. A path without a base
can never lead to a deletion.

## A sync, step by step

1. The side you type `syn` on connects and both sides lock their folder.
2. Both scan. Files whose size and timestamps match the index are not read again.
   The state of a folder is a tree of hashes, like in git, so the two sides only
   exchange the parts of the tree that differ from the base.
3. The ignore files of both sides are merged first, and both sides are scanned
   under the result. Otherwise a new rule would look like a deletion to the side
   that does not have it yet.
4. The asking side plans the merge. If files have to be merged line by line, it
   fetches their contents and plans again.
5. New contents are sent in both directions, to a waiting area outside the
   project.
6. The other side applies its changes, then this side does.
7. Both record the new base and an entry in their history.
8. If there is a `syn.yml`, the other side runs it.

### Applying changes

First, the contents that are about to be replaced or deleted go into the history.
Then all new contents are written to a temporary folder and flushed to disk, and
only then renamed into place, so the files switch over in one quick burst. Just
before that, each file is checked once more: if it is no longer what the scan saw,
it is left alone and reported. The names are flushed, too, before the new base is
recorded. All writing goes through Go's `os.Root`, so a symbolic link in the
project cannot lead outside of it.

### Being cut off

Up to step 5 nothing in the project has changed. After that, the next sync sees
files that are already the same on both sides, and does the rest.

One case needs help. A line-by-line merge that was applied on one side only would
be computed again from a different starting point, and with repeated lines the
result can be different. So merges are written down before step 6 and reused.

A connection can also die without anyone noticing, for example when a laptop loses
its network. Both sides send a sign of life every 10 seconds and give up after 45
seconds of silence. Otherwise the folder on the server would stay locked until TCP
gives up.

## What is stored

Everything lives in `~/.synonym` on each machine, and nothing in the project
except the `.synignore` and `syn.yml` that you write yourself. `syn pair` can also
add lines to `~/.ssh/authorized_keys`; see below.

```
~/.synonym/
  bin/syn-<id>            the program, on machines you linked to
  device.pem              this machine's key, if you use pairing
  grants.json             who may sync which folder
  offer.json              the code that is waiting to be used
  folders/<name>-<id>/
    folder.json           where the folder is and what it is linked to
    index                 size, timestamps and hash of every file
    base-<peer>           hash of the state agreed on with the other side
    history.jsonl         one line per sync
    store/                contents and trees, by hash
    tasks/                state and output of syn.yml
```

The store keeps small contents in compressed packs and large ones in files of
their own. A file up to 256 KB is stored when it is scanned; a larger one only
before it is replaced or deleted. Once a week, contents that no longer belong to
the last 30 days of history are deleted. The last 20 entries are always kept.

Locks are held by the operating system, not marked by a file, so they disappear
with the process that holds them, whatever happens to it.

## Talking to the other side

Both ends speak a small protocol of framed messages over any two-way stream. One
side asks, the other answers.

**ssh and other commands.** synonym runs `ssh host sh` and types a command into
that shell: run `~/.synonym/bin/syn-<id>`, or say what kind of system this is.
`<id>` is a hash of the program, so both sides always run the same version. If it
is missing, the right program is sent through the same connection, and versions
that nobody used for a week are deleted. This works with everything that can start
a shell, and does not depend on quoting rules.

**Paired machines** talk over TLS 1.3. Each has an Ed25519 key, and only accepts the
key it was paired with. Certificate authorities are not involved. The connection goes
to TCP port 7420 or through a door in the ssh server, see below.

## Pairing

### What is in a code

The long code is a number written with digits and letters:

| | |
|---|---|
| 1 byte | version and flags |
| 16 bytes | random seed |
| 4 bytes each | up to three IPv4 addresses |
| 4 bytes | beginning of the SHA-256 of the ssh host key |
| text | user name, and ports and names if they are unusual |
| 2 bytes | checksum, to notice a code that was not copied completely |

Everything secret is derived from the seed with HKDF: the short code, the key for the
door, and the proof that the right machine answered. The seed is used for one
pairing, which has to happen within ten minutes.

### The ways in

`syn join` tries these in order.

1. **A login of its own.** If the host key is in `~/.ssh/known_hosts`, this machine
   has been there before. A server can be in there under several names, and some may
   be out of date, so all are asked for their host key at the same time, which needs no
   login. Then synonym runs `ssh` under a name that still leads there, without asking
   anyone for a password, and claims the code in that session. The result is the same
   as with `syn link`. No key is added on the server.
2. **The door.** Most servers can be reached on one port only, the one of ssh. While a
   code is waiting, there is a line like this in `~/.ssh/authorized_keys` of the
   account that runs `syn pair`:

   ```
   restrict,command="/usr/local/bin/syn serve --stdio --door" ssh-ed25519 AAAA... synonym-0a1b2c3d4e5f waiting-for-a-code
   ```

   Whoever has the key gets to talk to that one program, whatever they ask for. No
   shell, no files, no forwarding. The program does what the server on port 7420
   does, so everything that follows is the same: TLS, the key exchange, and access to
   one folder. ssh only carries it past the firewall. This is why it does not matter
   that the joining machine has never seen the server's host key.

   After pairing, the line for the code is replaced by one for the key of the machine
   that joined. `syn pair` checks that the door really opens before it shows the code.
   Other lines in the file are never changed.
3. **Port 7420**, directly.

2 and 3 are tried at all addresses at once, but the code is only used on one
connection at a time, because it works once. Before any of this, `syn join` checks that
the folder here can be used, so that a code is not wasted on the wrong folder.

### The short code

`7-tiger-piano` is short enough to type, so it must not be possible to try many. It
is used in a password-authenticated key exchange
([pake](https://github.com/schollz/pake)), which means that

- someone who listens in learns nothing they could test guesses against,
- someone who connects gets one guess out of 65536, and then the code is void,
- someone in the middle fails even with the right code passing through them,
  because the TLS keys of both ends are part of the exchange.

The number in front is not secret. It is used to find the right machine on the
local network. A long code ends in the same exchange, with the short code that
belongs to it.

### Asking for the address

A machine in a data center or behind a router only knows its private address. If that
is all it has, `syn pair` asks `checkip.amazonaws.com` and `icanhazip.com` from which
address it came. The request contains nothing else. `--address` avoids it.

## Who may do what

- A machine that can log in with ssh can do anything there already, so synonym
  adds no restrictions.
- A machine that was paired through a door or directly can sync the one folder it was
  paired for. It can only run `syn.yml` if that was allowed with `--allow-run`,
  because whoever can change `syn.yml` and have it run can do anything on that
  machine.
- Whoever gets hold of a long code before it is used can pair instead of you. It is
  void after that, so you would notice. Treat it like a password for ten minutes.
- `syn.yml` never runs on the machine that starts the sync. Otherwise a server
  that was broken into could take over the machines that sync with it.

## Tests

- Merging is compared with `git merge-file` and ignore rules with
  `git check-ignore`, on thousands of random inputs.
- A model test makes random edits on both sides, cuts the connection at random
  points and at the worst ones, undoes syncs, and checks after each step: nothing
  is lost that is not in a store, ignored files are untouched, both sides end up
  the same.
- Processes are killed in the middle of real syncs.
- Pairing is tested against wrong codes, a machine in the middle, unknown
  machines, and garbage, and with an ssh server that is part of the tests.
- In CI, all of it runs on Linux, macOS and Windows, and against a real ssh server,
  with and without a login, and a bare Alpine container.
- The installers run in CI, too, with every shell they know. After a release, the
  commands from the README are run on new machines.

## Where things are

| Package | Job |
|---|---|
| `object` | hashes, file modes, trees |
| `store` | contents by hash |
| `ignore` | which files take part |
| `scan` | reading a folder |
| `merge` | planning a sync; no input or output |
| `replica` | one folder on one machine: state, history, applying changes |
| `wire` | messages |
| `engine` | the two sides of a sync |
| `transport` | ssh, commands, installing itself |
| `device` | pairing and direct connections |
| `tasks` | `syn.yml` |
| `cli` | the `syn` command |
