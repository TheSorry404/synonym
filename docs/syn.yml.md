# syn.yml

A file called `syn.yml` in the project's root folder says what to do on the other
side after a sync. `syn init` writes one that fits your project.

It runs on the machine you linked to, in the project folder, after every sync that
changed something there. Nothing in it ever runs on the machine you type `syn` on.

- [One command](#one-command)
- [Build, then start](#build-then-start)
- [Several tasks](#several-tasks)
- [All keys](#all-keys)
- [What happens when something fails](#what-happens-when-something-fails)
- [Details worth knowing](#details-worth-knowing)
- [Recipes](#recipes)

## One command

```yaml
start: npm start
```

`start` is for a program that keeps running. synonym starts it in the background,
where it survives you logging out, restarts it when files change, and restarts it
when it crashes.

```yaml
run: make
```

`run` is for commands that finish. You see their output while they run.

## Build, then start

```yaml
run: go build -o bin/app .
start: ./bin/app
```

If the build fails, the running program is left alone. `run` can be a list:

```yaml
run:
  - run: npm ci
    when: package-lock.json     # only if this file changed
  - npm run build
start: npm start
check: http://localhost:3000    # wait until this answers
```

## Several tasks

```yaml
tasks:
  lint: npm run lint
  api:
    dir: backend
    run: go build -o bin/api .
    start: ./bin/api
    when: backend/
  site:
    dir: frontend
    run: [npm ci, npm run build]
    when: frontend/
  smoke-test:
    needs: [api, site]
    run: ./smoke-test.sh
  reset-data:
    manual: true
    run: ./reset.sh
```

Tasks run at the same time unless one `needs` another. A task with `when` only
runs if a matching file changed. `reset-data` only runs when you say
`syn run reset-data`.

## All keys

| Key | Meaning |
|---|---|
| `run` | A command, or a list of commands that run one after the other. A command in a list can be written as `{run: ..., when: ...}` to make it conditional. |
| `start` | A command that keeps running. It starts after everything in `run` succeeded. |
| `check` | How to tell that `start` is ready: a URL that must answer without an error, a port number that must accept connections, or a command that must succeed. It is tried for a minute. Without it, a program counts as started if it is still there after two seconds. |
| `when` | Files that matter to this task, as a pattern or a list of patterns in the style of `.gitignore`. |
| `needs` | Tasks that have to succeed first. |
| `env` | Environment variables, as `NAME: value`. |
| `env-file` | Files with `NAME=value` lines to load, for example `.env`. |
| `dir` | The folder to work in, inside the project. |
| `timeout` | How long each command in `run` may take, such as `90s` or `1h`. The default is `30m`. |
| `manual` | `true` for tasks that only run with `syn run <name>`. |
| `rollback` | At the top of the file only. `true` means: if anything fails, go back to the last version. See below. |
| `tasks` | Several named tasks. Without it, the whole file is one task called `app`. |

`env`, `env-file` and `dir` can also stand at the top of a file with `tasks`. Then
they apply to all of them.

A task that is only a command can be written in short: `lint: npm run lint`.

## What happens when something fails

The remaining commands of that task are skipped, and so are tasks that need it. A
program that was running before keeps running, unless it was the new version of
that program that did not start.

What failed or was skipped runs again with the next `syn`, even if no matching
file changed since. You do not have to touch a file to try again.

With `rollback: true`, synonym then puts the files on that machine back to how
they were before the sync, and runs the tasks once more, so the last version is up
again. Your changes stay on your side. Files that tasks created are not part of
this, and neither are databases: a migration that already ran has run.

## Details worth knowing

- Commands run in `bash` if there is one and in `sh` otherwise, and stop at the
  first error. They see the same `PATH` as when you log in, so tools installed
  with nvm, pyenv or rustup are found.
- Two extra variables are set: `SYN_TASK` is the name of the task, and
  `SYN_CHANGED_FILES` is the path of a file that lists what the sync changed.
- Files that a task creates in the project folder come back to you with the next
  sync, unless they are ignored. synonym points them out when they first appear;
  `syn ignore /bin/` keeps them where they are.
- To stop a program, synonym asks nicely (`SIGTERM`) and insists after ten
  seconds. Everything the program started is stopped along with it.
- Programs do not come back by themselves after a reboot. To make them, run
  `crontab -e` on the server once and add
  `@reboot ~/.synonym/bin/syn resume`
- If you remove a task from the file, its program is stopped.
- Output is kept on the server, up to 10 MB for each program. `syn logs` shows
  the last 100 lines, `syn logs web -f` keeps following.
- If the connection breaks while commands run, they are stopped, and run again
  with the next `syn`. Programs that were already started keep running.

## Recipes

**Python**

```yaml
run:
  - run: python3 -m venv .venv && .venv/bin/pip install -r requirements.txt
    when: requirements.txt
start: .venv/bin/python app.py
```

**C**

```yaml
run: gcc -O2 -Wall -o app *.c
start: ./app
```

**Docker Compose**

```yaml
run: docker compose up -d --build
```

Compose keeps the containers running, so there is nothing to `start`.

**A static site behind nginx**: no `syn.yml` needed, the files are all there is.

**A service that systemd already manages**

```yaml
run: go build -o bin/app . && sudo systemctl restart app
```

**Tell someone**

```yaml
tasks:
  web:
    start: npm start
  notify:
    needs: web
    run: curl -s -d "deployed" https://ntfy.sh/my-topic
```
