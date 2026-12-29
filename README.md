# maze

English | [简体中文](README.zh-CN.md)

[![License: MITNC-1.0](https://img.shields.io/badge/License-MITNC--1.0-red.svg)](https://github.com/the-shop/mitnc/blob/main/LICENSE)

Run each application in its own container with a home directory that contains only the folders you gave it. When an app changes your files, the changes stay with the app until you accept them.

> [!WARNING]
> **This is an early prototype.** Only the first of five planned steps is done: the file layer, running on Docker. Commands, file formats and on-disk layout will change without a migration path. Use it on test directories only; it refuses to run on your real home directory. Do not rely on it yet to contain untrusted software.

## What it does

- **A private home for every app.** Whatever an app writes to `~/.config`, `~/.local` or anywhere else lands in its own storage. Other apps' files are not just unreadable, they are not there.
- **Folders are shared by declaration.** Each mount is `ro` (read-only), `cow` (changes stay in the app), `propose` (changes can be submitted back) or `rw` (direct writes, one app per folder).
- **Changes are reviewed like a pull request.** `diff`, `submit`, `review`, `undo`. Rules can merge some paths automatically. Scripts, executables, symlinks, shell startup files and similar always need your approval.
- **Uninstalling does not lose data.** App data is kept by default, and can be archived, searched and restored. It is deleted only after you move it to the trash and the trash period runs out.

## How it works

The app sees your folder through overlayfs, so its writes go to a separate layer and your folder stays untouched. Your files stay where they are, on ext4 or any other Linux filesystem that overlayfs supports.

There are no snapshots. Instead, maze records the state of every file when the app starts and compares it again on submit. If you and the app changed the same file, nothing is merged until you choose a version.

Merging swaps files atomically, and the version that was swapped out becomes the undo copy. If a merge is interrupted, the next `maze` command rolls it back.

## Try it

You need Linux, Docker, and the Go version in [go.mod](go.mod). It has been tested on Linux 7.0 only; the features it uses should be available from 5.11.

```sh
git clone https://github.com/DiamondGo/maze && cd maze
make build

export MAZE_ROOT=~/maze-test              # stands in for your home directory
mkdir -p $MAZE_ROOT/Documents/Notes
bin/maze init $MAZE_ROOT
bin/maze apply -f examples/demo.yaml

bin/maze run demo -- sh -c 'echo hello > ~/Documents/Notes/todo.txt'
bin/maze diff demo                        # what the app changed
bin/maze submit demo                      # this file needs approval
bin/maze review                           # list submissions
bin/maze review <id> --approve            # merge it into your folder
bin/maze undo <id>                        # take it back
bin/maze rm demo                          # uninstall, keep the data
```

The last four characters of an id are enough. `bin/maze help` lists all commands. The program's messages are currently in Chinese only.

An app is described in YAML:

```yaml
kind: App
metadata: {name: demo}
spec:
  image: alpine:latest
  command: [sh]
  mounts:
    - {dir: notes, mode: propose}
```

See [examples/demo.yaml](examples/demo.yaml) for a complete file.

## Status

| Step | | |
|---|---|---|
| 1 | File layer: run, diff, submit, review, undo, archive | Prototype works |
| 2 | Run apps on k3s instead of Docker | Not started |
| 3 | Reach declared services of other apps at `127.0.0.1` | Not started |
| 4 | CSI driver and controller | Not started |
| 5 | Grant a single file to a running app | Not started |

Known limits:

- Apps have no network at all.
- GPUs and graphical apps are not supported.
- There is no disk quota, so an app can fill the partition.
- Containers share the host kernel, so a kernel exploit can escape them.
- Merging into NTFS folders and into folders managed by a sync client such as OneDrive is untested.

The full design and the reasons behind it are in [DESIGN.md](DESIGN.md) (Chinese).

## Development

```sh
make test                                                # end-to-end tests need Docker and pull alpine
go test ./internal/merge -run Random -seeds 500          # more randomized merge scenarios
```

The merge tests crash the merge at every step, race it against edits by the folder's owner, and compare random edit sequences with an independent three-way merge model. Tests write to `.test-tmp/` in the repository rather than `/tmp`, so that they run on a real disk filesystem.

| Package | |
|---|---|
| `internal/fsx` | File operations that never follow symlinks, parallel scan |
| `internal/spec` | YAML parsing and validation |
| `internal/store` | On-disk layout, locks, objects |
| `internal/layer` | What an app changed |
| `internal/merge` | Submit, conflicts, atomic merge, crash recovery, undo |
| `internal/life` | Uninstall, archive, trash, expiry |
| `internal/runtime` | Docker arguments; the part k3s will replace |

## License

Licensed under [MITNC-1.0](LICENSE) (`SPDX-License-Identifier: LicenseRef-MITNC-1.0`): MIT-style permissive terms for everyone except Anthropic, PBC. See [the-shop/mitnc](https://github.com/the-shop/mitnc). Third-party dependencies retain their own licenses.
