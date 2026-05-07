# go-tcgs-shadowmbr-poc

Proof-of-concept that exposes the **TCG Storage shadow MBR** of a self-encrypting
drive (SED) as a [go-diskfs](https://github.com/diskfs/go-diskfs) backend, then
uses go-diskfs to partition, format, and update it.

The shadow MBR is a hidden, byte-addressable region on a TCG Opal / Enterprise
drive. When *MBR Done* is `false`, the host sees this region instead of the
real user LBA space — typical use cases are pre-boot authentication shims and
recovery environments. Normally it is populated by flashing a pre-built image
with vendor tooling. This PoC skips the image and drives real filesystem
tooling (GPT + FAT32) directly against the shadow MBR as if it were a disk.

## Repository layout

```
shadowmbr/                 — package: MBRFile go-diskfs backend + Provision()
cmd/shadowmbr-demo/        — minimal one-shot demonstrator (HELLO.TXT marker)
cmd/shadowmbr-bench/       — provisioning + update workload bench / sweep
vendor/                    — vendored deps, including a patched go-diskfs/fat32
```

## What's in here

### `shadowmbr` — the go-diskfs backend

`shadowmbr.MBRFile` wraps a go-tcg-storage LockingSP session's shadow MBR byte
table as an `io.ReaderAt` + `io.WriterAt` + `io.Seeker`, satisfying go-diskfs's
`backend.Storage` interface. It splits MBR_Read / MBR_Write call sizing
**independently per direction**:

  - writes are bounded by `TPerProperties.MaxIndTokenSize` (drive's receive
    capacity);
  - reads are bounded by `HostProperties.MaxIndTokenSize` (host's receive
    capacity advertised back to the drive).

Treating both directions the same — as the upstream library's
`SuggestBufferSize` does — causes `RESPONSE_OVERFLOW` errors on drives where
the host's advertised buffer is smaller than the drive's, which is the
common case in practice.

`shadowmbr.New()` also tolerates drives that fail to populate column 7 of
their `Locking_MBRTable` row in the Base TableTable (some firmware leaves
the shadow MBR size field absent or zero). On such drives it logs a warning
and falls back to the Opal-mandated minimum 256 MiB.

`shadowmbr.Provision()` is a one-shot helper that formats the shadow MBR as a
GPT disk with a single FAT32 ESP and writes a supplied EFI payload to
`/EFI/BOOT/BOOTX64.EFI`. Use `shadowmbr.ProvisionWithOpts` to override the
partition name, FAT label, or partition-GUID namespace.

### `cmd/shadowmbr-demo` — minimal demonstrator

Roughly the original PoC. Opens the drive, authenticates as Admin1, creates
a GPT + FAT32 layout if none exists, writes a tiny `HELLO.TXT` marker. Useful
for "does this drive talk to me at all?" round-trip testing.

### `cmd/shadowmbr-bench` — workload benchmark

Exercises two distinct shadow-MBR write strategies in one run so they can
be compared on real hardware. Empirical companion to `shadowmbr-demo`'s
"does it work?" check: where the demo just creates a marker, the bench
measures how long each phase takes.

  - **Provision (en-bloc):** format a RAM-backed disk image with the full
    GPT+FAT32 layout, then upload the whole buffer to the shadow MBR with
    one sequential pass of MBR_Writes. This mirrors the legacy
    `sedutil-cli --loadPBAimage` upload pattern: bulk, sequential, no random
    access.

  - **Update (overlay):** mount the freshly-uploaded FAT32 directly via
    `shadowmbr.MBRFile` and write a second copy of the EFI payload to
    `/EFI/BOOT/UPDATE.EFI`. This is the random-access many-small-writes
    path any in-place updater will use.

Run `-bench` with a comma-separated list of `SectorsPerCluster` values and
the tool sweeps each one (taking ownership the first time, reverting the
LockingSP between iterations) and prints a comparison table at the end.

## Cluster size matters

go-diskfs's FAT32 module picks 512 B clusters (1 sector/cluster) for any
partition ≤ 260 MB. Combined with the per-cluster file-data write loop in
go-diskfs (`fat12.WriteAt(p[:bytesPerCluster], clusterStart)`), this means
**every 512 bytes of file data become a separate MBR_Write call** on a
typical 128 MiB shadow MBR. At ~33 ms per TCG round-trip, writing a 10 MiB
EFI payload takes ~11 minutes.

This PoC's vendored go-diskfs has a small additive patch:
`fat32.CreateWithOpts` accepts an explicit `SectorsPerCluster`. Setting it
to 64 (32 KiB clusters, the FAT32 spec maximum) reduces per-file-write
round-trips by 64×.

Measured on one NVMe Opal drive (256 MiB shadow MBR, 10 MiB EFI payload):

| `SectorsPerCluster` | cluster size | provision en-bloc | update mount | update file write | total |
|---|---|---|---|---|---|
| 1 (default heuristic) | 512 B | 3:21 | 1:14 | **11:21** | ~16 m |
| 8 | 4 KiB | 2:58 | 9.4 s | 1:25 | ~5 m |
| 32 | 16 KiB | 2:58 | 2.4 s | 23 s | ~3.5 m |
| 64 | 32 KiB | 2:58 | 1.3 s | **12 s** | ~3.3 m |

Provision time is bounded by raw upload throughput (drive-bound) and is
unaffected by cluster size. The update phase scales linearly with cluster
size — at 64 sectors/cluster it is at the architectural floor (one TCG
round-trip per cluster). 64 is the practical maximum: at 128 the cluster
size (65 536 B) exceeds the FAT32 spec's 65 528 B cap.

## Upstream dependency

This PoC depends on the `MBR_Read` / `MBR_Write` / `MBR_TableInfo` primitives
from the **`feat/mbr_control` branch** of
[`open-source-firmware/go-tcg-storage`](https://github.com/open-source-firmware/go-tcg-storage/tree/feat/mbr_control).
Those are not yet on `main` upstream; `go.mod` pins the branch tip as a
pseudo-version. To refresh to the current branch HEAD:

```sh
go get github.com/open-source-firmware/go-tcg-storage@<commit-sha-on-branch>
go mod tidy
go mod vendor
# re-apply the fat32.CreateWithOpts patch (see vendor/.../fat32/fat32.go)
```

(`go get …@feat/mbr_control` is rejected by the Go toolchain because the
branch name contains a `/`; use the commit SHA instead.)

## Vendored go-diskfs patch

`vendor/github.com/diskfs/go-diskfs/filesystem/fat32/fat32.go` contains a
small additive patch on top of upstream v1.9.1 that adds:

  - `fat32.CreateOpts{SectorsPerCluster uint8}`
  - `fat32.CreateWithOpts(b, size, start, blocksize, label, reproducible, opts)`

`fat32.Create()` is unchanged (it now delegates to `CreateWithOpts` with a
zero-valued `CreateOpts`). All existing call sites continue to work.

The patch validates that the requested cluster size is a power of two and
falls within FAT32's 128..65528 byte range; out-of-range values are
rejected with an explicit error.

## Build

```sh
go build ./...
```

## Run

Both binaries need raw access to the SED block device, so they must run as
root (or with `CAP_SYS_RAWIO` + `CAP_SYS_ADMIN`).

### Demo (read-only-style: just creates a marker on a fresh drive)

```sh
sudo ./shadowmbr-demo -device /dev/nvme1 -password 'hunter2'
```

The demo expects the drive to already be in a state where Admin1 can
authenticate (LockingSP activated, password set). Use `sedutil-cli` or the
bench tool's first-iteration take-ownership flow to get there.

### Bench (full provision + update + cluster sweep)

```sh
# Single run with go-diskfs's default cluster heuristic:
sudo ./shadowmbr-bench \
    -device /dev/nvme1 \
    -stub /tmp/STUB.EFI \
    -confirm

# Single run with 32 KiB clusters (recommended):
sudo ./shadowmbr-bench \
    -device /dev/nvme1 \
    -stub /tmp/STUB.EFI \
    -sectors-per-cluster 64 \
    -confirm

# Cluster-size sweep:
sudo ./shadowmbr-bench \
    -device /dev/nvme1 \
    -stub /tmp/STUB.EFI \
    -bench 8,32,64 \
    -log-file /tmp/bench.log \
    -confirm
```

The bench takes ownership using PBKDF2-SHA1 sedutil-style hashing, so the
resulting Admin1 PIN is recoverable with
`sedutil-cli --revertNoErase <plaintext-password> /dev/nvme1`.
Default `-password` is `shadowmbr-poc`.

Note: arguments are visible to other users on the system via `/proc/*/cmdline`
or `ps`. On a shared host, prefer invoking the binary from a wrapper that
injects the password from a secret store rather than pasting it into a shell.

### Bench flags

| Flag | Default | Description |
|---|---|---|
| `-device` | (required) | Path to the SED block device |
| `-stub` | (required) | Path to a PE/COFF EFI payload |
| `-password` | `shadowmbr-poc` | Plaintext drive password (PBKDF2-SHA1 hashed) |
| `-confirm` | `false` | Required: confirms the drive will be re-provisioned |
| `-sectors-per-cluster` | `0` | FAT32 SectorsPerCluster (0 = default heuristic) |
| `-bench` | (empty) | Comma-separated list for cluster-size sweep |
| `-no-provision` | `false` | Skip the provision (en-bloc) phase |
| `-no-update` | `false` | Skip the update (overlay) phase |
| `-skip-lock-range` | `false` | Skip enabling the global locking range |
| `-skip-mbr-enable` | `false` | Skip MBRControl_Set (Enable=1, Done=1) |
| `-revert-on-exit` | `false` | RevertLockingSP after the last iteration |
| `-trace-io` | `false` | Log every MBR_Read / MBR_Write call |
| `-log-file` | (empty) | Tee log output to a file |

## Caveats

- Not production code. No recovery, minimal validation.
- The bench tool will lock the drive (it enables and sets the global
  locking range read+write-locked). Recover with `sedutil-cli --revertNoErase`
  using the same plaintext password the bench was invoked with, or pass
  `-revert-on-exit` to do that automatically at the end of the run.
- The Admin1 password is passed as a CLI argument and is therefore visible
  to any local user with access to `/proc` — acceptable for a PoC, not for
  production.
- The cluster-size measurements above are from one drive. Throughput is
  drive-bound; absolute numbers will differ on other hardware. The
  *relative* speedup from larger cluster sizes should be roughly
  comparable.
