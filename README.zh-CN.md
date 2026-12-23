# synonym

[![ci](https://github.com/TheSorry404/synonym/actions/workflows/ci.yml/badge.svg)](https://github.com/TheSorry404/synonym/actions/workflows/ci.yml)

让一个项目文件夹在两台机器上保持一致，通常是你的电脑和一台服务器，然后顺手在服务器上编译、启动它。

适合那种小项目：犯不着为它建仓库、配远端、写部署流水线，但你总是在一边改、在另一边跑。

[English](README.md)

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

之后只要记住 `syn` 这一条命令。哪边改了都行，改完跑一下。

## 为什么不直接用……

- **rsync / scp**：只会单向复制。服务器上要是也改过同一个文件，就被直接盖掉了。synonym 和 git 一样，记得上次同步后两边共有的样子，所以分得清"我这边删了"和"那边新建了"。
- **git**：功能都有而且更强，但每次同步都要提交一次，还要有远端仓库，服务器上还得有东西去拉。
- **Syncthing、Mutagen**：持续自动同步，也更成熟。如果你想要的是"两个文件夹永远一样，什么都不用管"，请用它们。synonym 是你说同步才同步，告诉你改了什么，能撤销，同步完还能帮你编译和启动。

## 安装

**Linux 和 macOS：**

```sh
curl -fsSL https://github.com/TheSorry404/synonym/releases/latest/download/install.sh | sh
```

**macOS 和 Linux，用 fish 终端的：**

```fish
curl -fsSL https://github.com/TheSorry404/synonym/releases/latest/download/install.fish | source
```

**Windows**，在 PowerShell 里：

```powershell
irm https://github.com/TheSorry404/synonym/releases/latest/download/install.ps1 | iex
```

它只为当前用户装一个文件 `syn`，并加进 `PATH`；用 root 运行时会装到 `/usr/local/bin`。以后再跑一遍同样的命令就是更新。要卸载，删掉这个文件和用户目录下的 `.synonym` 文件夹就行。没有 `curl` 的话，把 `curl -fsSL` 换成 `wget -qO-`。

火绒之类的杀毒软件可能会拦下 PowerShell 这一条，因为"下载脚本并直接执行"也是木马常用的手法。不用为此关掉杀毒软件，也不要把 PowerShell 整个加进信任。在命令提示符（`cmd`）里运行下面这条，不执行任何脚本，装到 Windows 本来就在 `PATH` 里的一个文件夹：

```bat
curl -fLo syn.zip https://github.com/TheSorry404/synonym/releases/latest/download/synonym-windows-amd64.zip && tar -xf syn.zip -C "%LOCALAPPDATA%\Microsoft\WindowsApps" --strip-components 1 synonym-windows-amd64/syn.exe && del syn.zip
```

也可以到 [Releases](https://github.com/TheSorry404/synonym/releases/latest) 下载对应系统的压缩包，把里面的 `syn` 放进 `PATH` 里的任意一个文件夹。

目前没有 apt、yum 或 snap 包。如果 Ubuntu 提示你 `snap install syn`，那是另一个无关的程序。

**服务器上什么都不用装。** `syn link` 会把 synonym 复制过去，放在 `~/.synonym` 里。如果想在服务器上也能直接敲 `syn`，在那边运行一次：

```sh
ln -sf ~/.synonym/bin/syn /usr/local/bin/syn
```

## 连接两台机器

你敲 `syn` 的那台会直接连到另一台，中间不经过任何第三方服务。

**能用 ssh 登录的服务器。** 只要 `ssh root@example.com` 能登上去，这个就能用。密钥、`~/.ssh/config`、输密码，都和平时一样。所有数据都走这条 ssh 连接，不需要再开别的端口。

```sh
syn link root@example.com:~/blog
```

**没有 ssh 的机器**，比如局域网里的另一台电脑。在一直开着的那台上运行：

```console
$ syn pair
On the other machine, in the folder to sync, run:

    syn join 7-tiger-piano
```

配对码只能用一次，十分钟内有效，猜错一次就作废。在同一个网络里，两台机器会自己找到对方。配对之后两边靠密钥互相认识，传输全程加密。

显示配对码的那台会监听 TCP 7420 端口。要从别的网络连过来，得在它的防火墙（云服务器上叫"安全组"）里放行这个端口，并且填它的公网域名或 IP。`syn pair` 只看得到自己的内网地址，那个地址从外面是连不上的：

```sh
syn join example.com 7-tiger-piano
```

如果那台机器有 ssh，用 `syn link` 就不用操心这些。

**任何能打开一个 shell 的东西**，比如容器：

```sh
syn link --via "docker exec -i mybox" /app
```

**另一个文件夹**，比如 U 盘或网络共享：

```sh
syn link /mnt/backup/blog
```

## 同步时会发生什么

| 上次同步之后，某个文件 | synonym 会 |
|---|---|
| 只在一边改了、加了或删了 | 在另一边做同样的事 |
| 两边都改了，但改的地方不同 | 把两边的修改逐行合并 |
| 两边改了同一个地方 | 两边都不动，告诉你 |
| 一边改了，另一边删了 | 保留改过的文件 |

有冲突的文件不会拖住其他文件，synonym 也绝不会往你的文件里写冲突标记。等你有空了再决定：

```sh
syn diff config.json
syn resolve config.json --mine      # 用我的；或者 --theirs 用对方的
```

同步完发现搞砸了，`syn undo` 会把两边都恢复到同步之前。`syn log` 列出最近 30 天的记录，`syn restore` 可以找回文件的旧版本。

`syn status` 只看不做，`syn watch` 会在你干活的时候一直同步。

## 编译和运行

`syn init` 会看一眼你的项目，写好一个 `syn.yml`。最简单的就一行：

```yaml
start: npm start
```

每次同步只要有改动，服务器上就会执行它。`start` 用于一直运行的程序：文件变了会重启，崩溃了也会重启。`run` 用于会结束的命令，比如编译：

```yaml
run: gcc -O2 -o app main.c
start: ./app
```

不够用的时候，还是同一个文件，往下加就行：

```yaml
rollback: true                  # 任何一步失败，就退回上一个版本

tasks:
  deps:
    run: npm ci
    when: package-lock.json     # 只有这个文件变了才执行
  test:
    needs: deps
    run: npm test
  web:
    needs: test
    start: npm start
    check: http://localhost:3000/health
    env-file: .env              # 只放在服务器上
```

全部写法见 [docs/syn.yml.md](docs/syn.yml.md)（英文）。`syn ps` 看状态，`syn logs -f` 看输出，`syn stop` 停掉。

## 哪些文件不会同步

- `.gitignore` 排除的，以及复制过去没有意义的文件夹，比如 `node_modules`、`.venv`、`__pycache__`。
- `.git` 本身。
- 看起来是机密的文件，比如 `.env` 和 `*.pem`。服务器上通常本来就需要另一份。
- 数据库，比如 `*.db` 和 `*.sqlite`。你电脑上的测试数据不会盖掉服务器上的真数据。
- 超过 50 MB 的文件。

后三种在第一次遇到时会告诉你。`syn include data/seed.db` 可以让某个文件照样同步，`syn ignore uploads/` 可以排除更多。两者都写进 `.synignore`，写法和 `.gitignore` 一样，优先级更高。

不同步的文件，也绝不会被覆盖或删除。

## 你可以放心的事

- 覆盖或删除一个文件之前，它的内容一定已经存进那台机器的历史里。
- 第一次同步不会删除任何东西。之后如果某次同步要删掉一边超过一半的文件，会先问你。
- 同步随时可以中断。不会留下写了一半的文件，再跑一次 `syn` 就接着做完。
- `syn.yml` 只在被连接的那台机器上执行，绝不在你敲 `syn` 的这台上执行。用配对码连接的机器，只有你加了 `syn pair --allow-run` 才会执行。

这些都有测试：模拟成千上万次编辑、断线和强行结束进程。原理见 [docs/design.md](docs/design.md)（英文）。

也有做不到的。synonym 只同步两边，不支持三台以上。它不是备份：历史只留 30 天，一边删掉的文件另一边也会删。除了"可执行"以外的权限和文件归属不会同步。通过 ssh 连接的服务器需要是 Linux 或 macOS；Windows 两边都能用，但要用 `syn pair`。

## 自己编译

需要 [Go](https://go.dev/dl/) 1.26 或更新的版本。

```sh
git clone https://github.com/TheSorry404/synonym
cd synonym
go run ./tools/build        # 生成 bin/syn
go test ./...
```

`go install` 也可以，但这样装出来的程序没有带上其他系统的版本，没法把自己装到系统或处理器不同的服务器上。

## 许可证

[MIT](LICENSE)
