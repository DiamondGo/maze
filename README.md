# maze

English | [简体中文](README.zh-CN.md)

[![License: MITNC-1.0](https://img.shields.io/badge/License-MITNC--1.0-red.svg)](https://github.com/the-shop/mitnc/blob/main/LICENSE)

Run each application in its own container with a home directory that contains only the folders you gave it. When an app changes your files, the changes stay with the app until you accept them.

> [!WARNING]
> **This is an early prototype.** Four of five planned steps are done: the file layer, running apps on k3s, connecting apps through `127.0.0.1`, and a CSI driver and controller that handle mounts and background apps. Commands, file formats and on-disk layout will change without a migration path. Use it on test directories only; it refuses to run on your real home directory. Do not rely on it yet to contain untrusted software.

## What it does

- **A private home for every app.** Whatever an app writes to `~/.config`, `~/.local` or anywhere else lands in its own storage. Other apps' files are not just unreadable, they are not there.
- **Folders are shared by declaration.** Each mount is `ro` (read-only), `cow` (changes stay in the app), `propose` (changes can be submitted back) or `rw` (direct writes, one app per folder).
- **Apps reach each other as if on one machine.** On k3s, an unmodified app connects to another app at `127.0.0.1`, but only on ports that both have declared.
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

### On k3s

By default apps run on Docker and have no network. On k3s they can reach what they declare, and nothing else. For development, k3s itself can run in a Docker container, which needs no root and leaves the host's services alone:

```sh
hack/k3s.sh up $MAZE_ROOT                 # list every directory your apps use
bin/maze runtime k3s .k3s/kubeconfig.yaml
bin/maze run demo                         # the same commands as before
hack/k3s.sh down                          # remove it again; your folders are not touched
```

That container is privileged, and `.k3s/kubeconfig.yaml` holds its admin credentials. The API listens on 127.0.0.1 only. k3s makes the kernel load the `br_netfilter` module, which stays loaded until you reboot.

```yaml
kind: App
metadata: {name: web}
spec:
  image: example/web
  listen: [8080]
  connect:
    - {app: db, port: 5432}               # at 127.0.0.1:5432, if db declares listen: [5432]
    - {app: api, port: 8080, as: 9090}    # at 127.0.0.1:9090, because web uses 8080 itself
  internet: none                          # or any: public addresses, not your LAN
```

Names such as `db:5432` work too. Both programs see the other side as local. Many programs do not ask local connections to log in, so only declare connections you trust.

An app does not start until its network isolation has been confirmed. If the cluster does not enforce network policies, it refuses to run.

Services can keep running in the background, using the `command` from their declaration. They come back after a crash or a restart of k3s:

```sh
bin/maze start db
bin/maze logs db --follow
bin/maze stop db                          # its changes can be submitted once it has stopped
```

The CSI driver is the only privileged part in the cluster. Before every mount it checks the Pod against the declaration on your disk, so forging a Pod or editing the declaration in the cluster cannot show an app one more folder. Neither your data nor your declarations live in the cluster, so deleting the whole cluster loses nothing.

### Describing an app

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
| 2 | Run apps on k3s, with only the declared network access | Prototype works |
| 3 | Reach declared services of other apps at `127.0.0.1` | Prototype works |
| 4 | CSI driver and controller: check every Pod before mounting, keep apps running in the background | Prototype works |
| 5 | Grant a single file to a running app | Not started |

Known limits:

- On Docker, apps have no network at all.
- Connections between apps are TCP only. If the other app is not running, a connection succeeds and is then reset, instead of being refused.
- Ports added to a running app work only after you restart it. Removing one takes effect at once, but does not cut existing connections.
- The machine that runs k3s can itself connect to the ports of your apps. Kubernetes requires this.
- A cluster admin can run commands as any app and see everything that app sees, so protect the kubeconfig.
- k3s has only been tested inside Docker, on a single node. Starting and cleaning up an app there takes about 3 seconds.
- On k3s, a prompt that a program prints right at startup without a newline can be missed. Shells redraw theirs.
- Every registered partition must be mounted, or all commands stop with an error.
- GPUs and graphical apps are not supported.
- There is no disk quota, so an app can fill the partition.
- Containers share the host kernel, so a kernel exploit can escape them.
- Merging into NTFS folders and into folders managed by a sync client such as OneDrive is untested.

The full design and the reasons behind it are in [DESIGN.md](DESIGN.md) (Chinese).

## Development

```sh
make k3s-up                                              # optional; the k3s tests are skipped without it
make test                                                # end-to-end tests need Docker and pull alpine
make k3s-down
go test ./internal/merge -run Random -seeds 500          # more randomized merge scenarios
```

The merge tests crash the merge at every step, race it against edits by the folder's owner, and compare random edit sequences with an independent three-way merge model. Tests write to `.test-tmp/` in the repository rather than `/tmp`, so that they run on a real disk filesystem. Tests with a second partition use `/dev/shm`, `/tmp` or `MAZE_TEST_FAR`.

| Package | |
|---|---|
| `internal/fsx` | File operations that never follow symlinks, parallel scan |
| `internal/spec` | YAML parsing and validation |
| `internal/store` | On-disk layout, locks, objects |
| `internal/layer` | What an app changed |
| `internal/merge` | Submit, conflicts, atomic merge, crash recovery, undo |
| `internal/life` | Uninstall, archive, trash, expiry |
| `internal/runtime` | Running apps on Docker or k3s, network policies, the controller, checking Pods |
| `cmd/maze-csi` | The CSI driver on k3s: does the mounting, and is the only privileged part |
| `cmd/maze-node` | Runs inside the k3s Pods without privileges: forwards `127.0.0.1`, checks isolation |

## License

Licensed under [MITNC-1.0](LICENSE) (`SPDX-License-Identifier: LicenseRef-MITNC-1.0`): MIT-style permissive terms for everyone except Anthropic, PBC. See [the-shop/mitnc](https://github.com/the-shop/mitnc). Third-party dependencies retain their own licenses.
