# go-tcgs-shadowmbr-poc

Proof-of-concept that exposes the **TCG Storage shadow MBR** of a self-encrypting
drive (SED) as a [go-diskfs](https://github.com/diskfs/go-diskfs) backend, then
uses go-diskfs to partition and format it.

The shadow MBR is a hidden, byte-addressable region on a TCG Opal / Enterprise
drive. When *MBR Done* is `false`, the host sees this region instead of the
real user LBA space — typical use cases are pre-boot authentication shims and
recovery environments. Normally it is populated by flashing a pre-built image
with vendor tooling. This PoC skips the image and drives real filesystem
tooling (GPT + FAT32) directly against the shadow MBR as if it were a disk.

## What it does

1. Opens the drive and starts a Locking SP session as `Admin1`.
2. Queries the shadow-MBR table descriptor (`MBRTableInfo`) to learn its size
   and write granularity.
3. Wraps the table as an `io.ReaderAt` / `io.WriterAt`, chunking each access
   into `MBR_Read` / `MBR_Write` calls sized to the drive's ComPacket budget.
4. Hands that to `go-diskfs` as a backend.
5. If no GPT is present, creates one with a single partition spanning the
   usable area and formats it as FAT32.
6. Drops a `HELLO.TXT` marker into the new filesystem so you can confirm
   round-trip reads after toggling *MBR Done*.

## Upstream dependency

This PoC depends on the `MBR_Read` / `MBR_Write` / `MBR_TableInfo` primitives
from the **`feat/mbr_control` branch** of
[`open-source-firmware/go-tcg-storage`](https://github.com/open-source-firmware/go-tcg-storage/tree/feat/mbr_control).
Those are not yet on `main` upstream; `go.mod` pins the branch tip as a
pseudo-version. To refresh to the current branch HEAD:

```sh
go get github.com/open-source-firmware/go-tcg-storage@<commit-sha-on-branch>
go mod tidy
```

(`go get …@feat/mbr_control` is rejected by the Go toolchain because the
branch name contains a `/`; use the commit SHA instead.)

## Build

```sh
go build .
```

## Run

The tool needs raw access to the SED block device, so it must run as root (or
with `CAP_SYS_RAWIO` + `CAP_SYS_ADMIN`). The Admin1 password must be supplied
via `-password`; there is no default and the program exits non-zero if the
flag is missing or empty.

```sh
sudo ./go-tcgs-shadowmbr-poc -device /dev/nvme1 -password 'hunter2'
```

Note: arguments are visible to other users on the system via `/proc/*/cmdline`
or `ps`. On a shared host, prefer invoking the binary from a wrapper that
injects the password from a secret store rather than pasting it into a shell.

### Flags

| Flag        | Default      | Description                              |
|-------------|--------------|------------------------------------------|
| `-device`   | `/dev/nvme1` | Path to the SED block device             |
| `-password` | *(required)* | Admin1 password for the Locking SP       |
| `-label`    | `SHADOWMBR`  | FAT32 volume label                       |

## Caveats

- Not production code. No recovery, minimal validation, single hard-coded
  workflow.
- The drive must already be activated (LSP transitioned out of manufactured-
  inactive) and the Admin1 credential must be known — this PoC does not take
  ownership or set up authorities.
- Toggling the shadow MBR visible (`MBR Done = false`) and enabled
  (`MBR Enable = true`) is **not** done here; use your normal tooling for that.
- The Admin1 password is passed as a CLI argument and is therefore visible to
  any local user with access to `/proc` — acceptable for a PoC, not for
  production.
