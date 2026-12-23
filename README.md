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

**Linux and macOS:**

```sh
curl -fsSL https://github.com/TheSorry404/synonym/releases/latest/download/install.sh | sh
```

**macOS and Linux, if you use fish:**

```fish
curl -fsSL https://github.com/TheSorry404/synonym/releases/latest/download/install.fish | source
```

**Windows**, in PowerShell:

```powershell
irm https://github.com/TheSorry404/synonym/releases/latest/download/install.ps1 | iex
```

This installs a single file, `syn`, for your user and puts it on your `PATH`. If
root runs it, `syn` goes into `/usr/local/bin`. The same command updates it later. To
remove synonym, delete that file and the folder `.synonym` in your home folder.
Without `curl`, use `wget -qO-` in place of `curl -fsSL`.

Antivirus programs may stop scripts that PowerShell downloads and runs, and they
have good reasons. Do not switch yours off. In the Command Prompt (`cmd`), this works
without a script. It uses a folder that Windows has on your `PATH` anyway:

```bat
curl -fLo syn.zip https://github.com/TheSorry404/synonym/releases/latest/download/synonym-windows-amd64.zip && tar -xf syn.zip -C "%LOCALAPPDATA%\Microsoft\WindowsApps" --strip-components 1 synonym-windows-amd64/syn.exe && del syn.zip
```

Or take the archive for your system from the
[releases](https://github.com/TheSorry404/synonym/releases/latest) and put `syn`
into any folder on your `PATH`.

There is no apt, yum or snap package. If Ubuntu suggests `snap install syn`, that is
a different program.

**You do not install anything on the server.** `syn link` copies synonym there, into
`~/.synonym`. If you want to type `syn` there, too, run this on it once:

```sh
ln -sf ~/.synonym/bin/syn /usr/local/bin/syn
```

## Connect two machines

The machine you type `syn` on connects directly to the other one. Nothing goes
through a service in between.

**A server you reach with ssh.** If `ssh root@example.com` works, this does too.
Your keys, your `~/.ssh/config` and password prompts are used as usual. Everything
goes through that ssh connection, so no other port has to be open.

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
network the machines find each other. After that they recognize each other by their
keys and talk over an encrypted connection.

The machine that showed the code listens on TCP port 7420. To join it from another
network, open that port in its firewall (cloud providers call it a security group)
and type its public name or address. `syn pair` can only show the one it has inside
its own network, which does not work from outside:

```sh
syn join example.com 7-tiger-piano
```

If the machine has ssh, `syn link` spares you all of this.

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
