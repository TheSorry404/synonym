# synonym

[![ci](https://github.com/TheSorry404/synonym/actions/workflows/ci.yml/badge.svg)](https://github.com/TheSorry404/synonym/actions/workflows/ci.yml)

Keeps a project folder the same on two machines, usually your computer and a
server, and then builds and starts the project there.

It is for side projects that are not worth a repository, a remote and a
deployment pipeline, but that you still edit in one place and run in another.

[中文说明](README.zh-CN.md)

```console
$ cd blog
$ syn link root@example.com:~/blog
Installing synonym on example.com (linux/amd64, 3.8 MB)
Connected /home/me/blog to example.com:/root/blog (new).
The first sync will send 12 files (3.2 MB) and delete nothing.
To build or start this project on example.com after each sync: syn init

Run syn to sync.

$ syn init
Found package.json, so this goes into syn.yml:

    start: npm start

Change it as you like. It takes effect with the next syn.

$ syn
To example.com:
  + index.html
  + package.json
  + server.js
  ...
Synced with example.com: 13 sent, 0 received, 1.6s.
Running syn.yml on example.com
  $ npm start
  running after 2.2s
```

From then on, `syn` is the only command you need. Run it after you changed
something, on either side.

## Why not just...

- **rsync or scp** copy in one direction. If a file changed on the server, they
  overwrite it. synonym remembers what both sides had in common after the last
  sync, like git does, so it can tell "deleted here" from "created there".
- **git** does all this and more, but needs a commit for every sync, a remote to
  push to, and something on the server that pulls.
- **Syncthing** and **Mutagen** sync continuously and are more mature. If you
  want folders that are always the same without doing anything, use one of them.
  synonym syncs when you say so, shows what it did, can take it back, and runs
  your build afterwards.

## Install

Download the program for your computer from the
[releases](https://github.com/TheSorry404/synonym/releases/latest). It is a
single file.

**Linux and macOS** (replace `linux-amd64` with `linux-arm64`, `darwin-arm64` for
newer Macs or `darwin-amd64` for older ones):

```sh
curl -L https://github.com/TheSorry404/synonym/releases/latest/download/synonym-linux-amd64.tar.gz | tar xz
sudo mv synonym-linux-amd64/syn /usr/local/bin/
```

**Windows**: unpack `synonym-windows-amd64.zip` and put `syn.exe` in a folder
that is on your `PATH`.

You do not install anything on the server. synonym copies itself there, into
`~/.synonym`.

## Connect two machines

**A server you reach with ssh.** If `ssh root@example.com` works, this does too.
Your keys, your `~/.ssh/config` and password prompts are used as usual.

```sh
syn link root@example.com:~/blog
```

**Any other machine**, such as a PC on your network. On the one that stays on:

```console
$ syn pair
On the other machine, in the folder to sync, run:

    syn join 7-tiger-piano
```

The code works once and for ten minutes, and a wrong guess voids it. On the same
network the machines find each other; otherwise add the address:
`syn join 203.0.113.7 7-tiger-piano`. After that they recognize each other by
their keys and talk over an encrypted connection.

**Anything that can start a shell**, for example a container:

```sh
syn link --via "docker exec -i mybox" /app
```

**Another folder**, for example on a USB drive or a network share:

```sh
syn link /mnt/backup/blog
```

## What a sync does

| Since the last sync, a file was | synonym |
|---|---|
| changed, added or deleted on one side | does the same on the other |
| changed on both sides, in different places | combines both changes, line by line |
| changed on both sides, in the same place | leaves both versions alone and tells you |
| changed on one side and deleted on the other | keeps the changed file |

A file that is left alone does not hold up the others, and synonym never writes
conflict markers into your files. You decide when you have time:

```sh
syn diff config.json
syn resolve config.json --mine      # or --theirs
```

If something turns out to be broken, `syn undo` puts both sides back to how they
were before the last sync. `syn log` lists the last 30 days, and `syn restore`
gets old versions of files back.

`syn status` shows what a sync would do, and `syn watch` keeps syncing while you
work.

## Build and run

`syn init` looks at the project and writes a `syn.yml`. The simplest one is:

```yaml
start: npm start
```

The commands run on the server after every sync that changed something. `start` is
for a program that keeps running: it is restarted when files change and when it
crashes. `run` is for commands that finish, such as a compiler:

```yaml
run: gcc -O2 -o app main.c
start: ./app
```

When that is no longer enough, the same file grows with you:

```yaml
rollback: true                  # if anything fails, go back to the last version

tasks:
  deps:
    run: npm ci
    when: package-lock.json     # only if this file changed
  test:
    needs: deps
    run: npm test
  web:
    needs: test
    start: npm start
    check: http://localhost:3000/health
    env-file: .env              # lives on the server only
```

[docs/syn.yml.md](docs/syn.yml.md) describes all of it. `syn ps`, `syn logs -f`
and `syn stop` do what you expect.

## What is not synced

- What your `.gitignore` excludes, and folders that never make sense to copy,
  such as `node_modules`, `.venv` and `__pycache__`.
- `.git` itself.
- Files that look secret, such as `.env` and `*.pem`. The server usually needs
  different ones anyway.
- Databases, such as `*.db` and `*.sqlite`. The data on your server is safe from
  the test data on your computer.
- Files over 50 MB.

synonym tells you about the last three when it first sees them. `syn include
data/seed.db` syncs a file anyway, and `syn ignore uploads/` leaves more alone.
Both write to `.synignore`, which works like `.gitignore` and takes precedence.

Files that are not synced are never overwritten or deleted either.

## What you can rely on

- Before a file is overwritten or deleted, its content is stored in the history
  of that machine.
- The first sync never deletes anything. A later one that would delete more than
  half of the files on a side asks first.
- A sync can be interrupted at any moment. No file is ever half written, and
  running `syn` again finishes the job.
- Only the machine that is linked to runs `syn.yml`, never the one you type `syn`
  on. A machine that was paired with a code only does it if you allowed that with
  `syn pair --allow-run`.

These are tested by simulating thousands of edits, cut connections and killed
processes; see [docs/design.md](docs/design.md) for how it works.

There are limits. synonym syncs two sides, not three or more. It is not a backup:
the history is deleted after 30 days, and a file you delete on one side is deleted
on the other. Ownership and permissions other than "executable" are not synced.
A server needs Linux or macOS to be reached with ssh; Windows works on both sides
with `syn pair`.

## Build it yourself

You need [Go](https://go.dev/dl/) 1.26 or later.

```sh
git clone https://github.com/TheSorry404/synonym
cd synonym
go run ./tools/build        # makes bin/syn
go test ./...
```

`go install` works as well, but the result cannot install itself on a server with
a different operating system or processor, because it lacks the programs for them.

## License

[MIT](LICENSE)
