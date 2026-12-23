# synonym

[![ci](https://github.com/TheSorry404/synonym/actions/workflows/ci.yml/badge.svg)](https://github.com/TheSorry404/synonym/actions/workflows/ci.yml)

Keeps a project folder the same on two machines, usually your computer and a
server, and then builds and starts the project there.

It is for side projects that are not worth a repository, a remote and a
deployment pipeline, but that you still edit in one place and run in another.

[中文说明](README.zh-CN.md)

On the server, in the folder for the project:

```console
$ syn pair
On the other machine, go to the folder for this project and paste this line:

  syn join 3IippuUalaAX8CnVLD18pRbgJPaF6GheJFUmrWkRiIYEYd6n2bnxQR9v4uUspH0zI2
```

On your computer, paste it:

```console
$ syn join 3IippuUalaAX8CnVLD18pRbgJPaF6GheJFUmrWkRiIYEYd6n2bnxQR9v4uUspH0zI2
Connected /home/me/blog to server:/root/blog.
To server:
  + index.html
  + package.json
  + server.js
  ...
Synced with server: 12 sent, 0 received, 1.6s.
```

That was all. The line says where the server is and lets your computer in, once.
From then on, `syn` is the only command you need. Run it on your computer after you
changed something, on either side.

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

## Connect two machines

The machine you type `syn` on connects directly to the other one. Nothing goes
through a service in between.

### With a code

Install synonym on both machines. Run `syn pair` on the one that is always on, in
the folder for the project, and paste the line it shows on the other one. The code
works once and for ten minutes.

You do not have to be in the right folder when you paste. If there are other files
where you are, the project gets a new folder of its own, unless you want it to be
mixed with them. The first sync never deletes anything.

How the two get together depends on the machine that shows the code:

- **It has an ssh server**, like almost every server. Everything goes through that, so
  no other port has to be open. If your computer can log in there already, synonym
  uses that login. If not, for example because the server is new, the code brings its
  own key: `syn pair` adds a line to `~/.ssh/authorized_keys` that lets it in. This
  key can sync that one folder and nothing else, and `syn unlink` on the server takes
  it out again.
- **It has none**, like most PCs. Then it listens on TCP port 7420. On the same
  network that works right away. From anywhere else, that port has to be open in its
  firewall, which cloud providers call a security group.

If there is neither ssh nor an open port, the other machine cannot get in, whatever is
in the code. Turn it around, then: `syn pair` on the machine that can be reached, and
`syn join` on the other.

A machine in a data center or behind a router does not know its own public address.
`syn pair` asks `checkip.amazonaws.com` and `icanhazip.com` for it. If you would
rather say it yourself, or use a name: `syn pair --address example.com`.

### With your ssh login

If `ssh root@example.com` works, this does too, and nothing has to be installed or
run on the server first. synonym copies itself there, into `~/.synonym`. Your keys,
your `~/.ssh/config` and password prompts are used as usual.

```sh
syn link root@example.com:~/blog
```

This only connects the two and says what the first `syn` will do. If you want to
type `syn` on the server, too, run this there once:

```sh
ln -sf ~/.synonym/bin/syn /usr/local/bin/syn
```

### With something else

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

`syn init` looks at the project and writes a `syn.yml`:

```console
$ syn init
Found package.json, so this goes into syn.yml:

    start: npm start

Change it as you like. It takes effect with the next syn.

$ syn
To server:
  + syn.yml
Synced with server: 1 sent, 0 received, 0.4s.
Running syn.yml on server
  $ npm start
  running after 2.2s
```

The simplest one has a single line:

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
- Only the other machine runs `syn.yml`, never the one you type `syn` on. If yours
  has no ssh login of its own there, it first has to be allowed: run
  `syn pair --allow-run` on the other machine, in the folder.

These are tested by simulating thousands of edits, cut connections and killed
processes; see [docs/design.md](docs/design.md) for how it works.

There are limits. synonym syncs two sides, not three or more. It is not a backup:
the history is deleted after 30 days, and a file you delete on one side is deleted
on the other. Ownership and permissions other than "executable" are not synced.
Windows works on both sides, too, but not as a server that is reached with ssh.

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
