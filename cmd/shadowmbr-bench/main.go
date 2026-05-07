// shadowmbr-bench exercises two distinct shadow-MBR write strategies
// against a TCG Opal SED so they can be compared on real hardware in one
// run. It is the empirical companion to shadowmbr-demo's "does it work at
// all?" round-trip: where the demo just creates a GPT+FAT32+marker, this
// tool measures how long each phase takes and lets you sweep across
// different FAT32 cluster sizes to find the right trade-off for your
// workload.
//
// It is intended for running on a developer workstation as root against a
// single drive that has been freshly reverted (MSID is the active SID
// password).
//
// Two phases:
//
//   - Provision (en-bloc): format a RAM-backed disk image with
//     GPT+FAT32+/EFI/BOOT/BOOTX64.EFI, then upload the whole buffer to the
//     shadow MBR with one sequential pass of MBR_Writes. Mirrors the
//     legacy sedutil-cli "loadPBAimage" upload.
//
//   - Update (overlay): mount the freshly-uploaded FAT32 directly against
//     the live shadow MBR via shadowmbr.MBRFile, then write a second copy
//     of the EFI payload to /EFI/BOOT/UPDATE.EFI. This exercises the
//     random-access many-small-writes path that any in-place updater will
//     use.
//
// Both phases share the same Admin1 LockingSP session. Either can be
// disabled with -no-provision / -no-update if you only want one.
//
// Use with care: a successful run leaves the target drive with locking
// enabled and a non-default Admin1 password. Recover with `sedutil-cli
// --revertNoErase` (using the same plaintext password) or pass
// -revert-on-exit.
//
// Examples:
//
//	# Single run with default cluster heuristic (worst case on small drives):
//	sudo go run ./cmd/shadowmbr-bench \
//	    -device /dev/nvme1 -stub /tmp/STUB.EFI -confirm
//
//	# Single run with 32 KiB clusters:
//	sudo go run ./cmd/shadowmbr-bench \
//	    -device /dev/nvme1 -stub /tmp/STUB.EFI \
//	    -sectors-per-cluster 64 -confirm
//
//	# Cluster-size benchmark sweep (skips spc=1 worst case):
//	sudo go run ./cmd/shadowmbr-bench \
//	    -device /dev/nvme1 -stub /tmp/STUB.EFI \
//	    -bench 8,32,64 \
//	    -log-file /tmp/shadowmbr-bench.log -confirm
package main

import (
	"crypto/sha1"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	diskfs "github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/backend/file"
	"github.com/diskfs/go-diskfs/filesystem/fat32"
	"github.com/diskfs/go-diskfs/partition/gpt"
	"github.com/google/uuid"
	"golang.org/x/crypto/pbkdf2"

	"github.com/open-source-firmware/go-tcg-storage/pkg/core"
	"github.com/open-source-firmware/go-tcg-storage/pkg/core/stream"
	"github.com/open-source-firmware/go-tcg-storage/pkg/core/table"
	"github.com/open-source-firmware/go-tcg-storage/pkg/core/uid"

	"github.com/mynetz/go-tcgs-shadowmbr-poc/shadowmbr"
)

const (
	// passLength / hashIters / hashSaltWidth match sedutil-cli's PBKDF2
	// password derivation so the resulting Admin1 PIN is recoverable with
	// `sedutil-cli --revertNoErase <plaintext-password> /dev/<dev>`.
	passLength    = 32
	hashIters     = 75000
	hashSaltWidth = 20

	// partGUIDNamespace is the UUIDv5 namespace used to derive the GPT
	// partition GUID from the drive serial. Same constant as
	// shadowmbr.ProvisionWithOpts's default, so re-provisioning the same
	// drive yields a stable partition UUID.
	partGUIDNamespace = "shadow-mbr.poc.go-tcgs"

	// fat32SectorSize is what go-diskfs hard-codes for FAT32. It refuses
	// any other value at Create() time.
	fat32SectorSize = 512

	// gptFirstLBA places the partition at the conventional 1 MiB boundary.
	gptFirstLBA = (1 << 20) / fat32SectorSize // 2048

	// gptReservedTailSectors leaves room for the secondary GPT header and
	// partition entries (32 entry sectors + 1 header sector) plus 1 spare.
	gptReservedTailSectors = 34

	// espBootDir / espBootFile are the UEFI fallback boot loader location.
	// The provision phase writes the supplied stub here so the resulting
	// FAT32 is bootable without further configuration.
	espBootDir  = "/EFI/BOOT"
	espBootFile = "BOOTX64.EFI"

	// updateBootFile is what the update phase writes a second time,
	// exercising the overlay update path without overwriting the file the
	// provision phase produced.
	updateBootFile = "UPDATE.EFI"

	// fatLabel is the FAT32 volume label used for the staged image.
	fatLabel = "SHADOW"

	// partName is the GPT partition name used for the staged image.
	partName = "SHADOW"

	// progressInterval is how often non-verbose runs emit a one-line
	// progress update inside long-running phases. Frequent enough to
	// reassure the operator the run isn't hung; rare enough not to flood
	// the log file.
	progressInterval = 5 * time.Second
)

// CLI flags.
var (
	deviceFlag        = flag.String("device", "", "target SED device (e.g. /dev/nvme1) — required")
	stubFlag          = flag.String("stub", "", "path to PE/COFF EFI stub — required")
	passwordFlag      = flag.String("password", "shadowmbr-poc", "plaintext drive password (PBKDF2-hashed sedutil-style)")
	confirmFlag       = flag.Bool("confirm", false, "required: confirm that the target device will be re-provisioned")
	traceIOFlag       = flag.Bool("trace-io", false, "log every MBR_Read / MBR_Write call with offset, length, duration")
	skipLockFlag      = flag.Bool("skip-lock-range", false, "skip EnableAndLockGlobalLockingRange")
	skipMBREnable     = flag.Bool("skip-mbr-enable", false, "skip MBRControl_Set (Enable=1, Done=1)")
	revertOnExit      = flag.Bool("revert-on-exit", false, "after both phases, revert the LockingSP")
	logFileFlag       = flag.String("log-file", "", "if set, also write all log output to this file (truncated)")
	noProvisionFlag   = flag.Bool("no-provision", false, "skip the provision (en-bloc) phase")
	noUpdateFlag      = flag.Bool("no-update", false, "skip the update (overlay) phase")
	sectorsPerCluster = flag.Uint("sectors-per-cluster", 0, "FAT32 SectorsPerCluster (power of two; 0 = go-diskfs default heuristic, which picks 1 for ≤260 MB partitions)")
	benchFlag         = flag.String("bench", "", "comma-separated list of SectorsPerCluster values to benchmark (e.g. '8,32,64'). Each iteration reverts the LockingSP and re-provisions. Implies single-drive sweep; ignores -sectors-per-cluster")
)

func main() {
	flag.Parse()

	if err := setupLogging(); err != nil {
		fmt.Fprintf(os.Stderr, "log setup: %v\n", err)
		os.Exit(2)
	}

	if *deviceFlag == "" || *stubFlag == "" {
		fmt.Fprintln(os.Stderr, "error: -device and -stub are required")
		flag.Usage()
		os.Exit(2)
	}
	if !*confirmFlag {
		fmt.Fprintln(os.Stderr, "error: re-run with -confirm to acknowledge that the drive will be re-provisioned")
		os.Exit(2)
	}
	if os.Geteuid() != 0 && runtime.GOOS == "linux" {
		log.Println("WARN: not running as root; opening the SED almost certainly requires CAP_SYS_RAWIO")
	}

	if err := run(); err != nil {
		log.Fatalf("FATAL: %v", err)
	}
	log.Printf("OK: all selected phases completed")
}

// setupLogging wires log output to stderr (always) plus an optional file.
func setupLogging() error {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	log.SetPrefix("shadowmbr-bench: ")
	if *logFileFlag == "" {
		return nil
	}
	f, err := os.OpenFile(*logFileFlag, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("open %q: %w", *logFileFlag, err)
	}
	log.SetOutput(io.MultiWriter(os.Stderr, f))
	log.Printf("INFO: logging to stderr and %q", *logFileFlag)
	return nil
}

// benchResult is one row in the benchmark summary table.
type benchResult struct {
	sectorsPerCluster uint8
	clusterBytes      int
	provision         time.Duration
	update            updateResult
	total             time.Duration
	err               error
}

// run is the top-level orchestrator.
func run() error {
	overallStart := time.Now()

	stub, err := os.ReadFile(*stubFlag)
	if err != nil {
		return fmt.Errorf("read EFI stub %q: %w", *stubFlag, err)
	}
	if len(stub) == 0 {
		return fmt.Errorf("EFI stub %q is empty", *stubFlag)
	}
	if !looksLikeEFIStub(stub) {
		return fmt.Errorf("file %q does not start with PE/COFF \"MZ\" magic", *stubFlag)
	}
	log.Printf("INFO: loaded EFI stub %q (%d bytes)", *stubFlag, len(stub))

	tcg, err := core.NewCore(*deviceFlag)
	if err != nil {
		return fmt.Errorf("core.NewCore(%q): %w", *deviceFlag, err)
	}
	defer func() {
		if cerr := tcg.Close(); cerr != nil {
			log.Printf("WARN: tcg.Close: %v", cerr)
		}
	}()
	logIdentity(tcg)

	if tcg.Locking == nil || !tcg.Locking.LockingSupported || !tcg.Locking.MBRShadowing {
		return errors.New("drive does not support both Locking and MBR Shadowing")
	}
	if tcg.BlockSID != nil && tcg.BlockSID.SIDAuthenticationBlockedState {
		return errors.New("Block-SID is active; cannot take ownership")
	}

	pwHash := hashPassword([]byte(*passwordFlag), tcg.Identity.SerialNumber)
	log.Printf("INFO: hashed password (PBKDF2-SHA1, %d iters, salt=serial padded to %d bytes)", hashIters, hashSaltWidth)

	cs, err := newControlSession(tcg)
	if err != nil {
		return fmt.Errorf("newControlSession: %w", err)
	}
	logTPerProperties(cs)

	plan, err := buildIterationPlan()
	if err != nil {
		return err
	}
	log.Printf("INFO: iteration plan: %d run(s), sectorsPerCluster values=%v", len(plan), plan)

	results := make([]benchResult, 0, len(plan))
	for i, spc := range plan {
		log.Printf("####################################################################")
		log.Printf("### iteration %d/%d: sectorsPerCluster=%d (%d B clusters)",
			i+1, len(plan), spc, int(spc)*fat32SectorSize)
		log.Printf("####################################################################")
		res := runIteration(cs, tcg.Identity.SerialNumber, pwHash, stub, spc, i == 0)
		results = append(results, res)
		if res.err != nil {
			log.Printf("ERROR: iteration sectorsPerCluster=%d failed: %v", spc, res.err)
		}
	}

	if len(results) > 1 {
		printBenchSummary(results)
	}

	log.Printf("INFO: total elapsed: %s", time.Since(overallStart))
	return nil
}

// buildIterationPlan returns the list of sectorsPerCluster values to run.
// If -bench is set, parses its comma-separated list. Otherwise returns a
// single value from -sectors-per-cluster (0 = go-diskfs default heuristic).
func buildIterationPlan() ([]uint8, error) {
	if *benchFlag != "" {
		var out []uint8
		for _, s := range strings.Split(*benchFlag, ",") {
			s = strings.TrimSpace(s)
			if s == "" {
				continue
			}
			n, err := strconv.ParseUint(s, 10, 8)
			if err != nil {
				return nil, fmt.Errorf("-bench: invalid value %q: %w", s, err)
			}
			if n == 0 {
				return nil, fmt.Errorf("-bench: 0 is not allowed (use a positive power of two)")
			}
			out = append(out, uint8(n))
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("-bench: no values parsed")
		}
		return out, nil
	}
	return []uint8{uint8(*sectorsPerCluster)}, nil
}

// runIteration executes one full provision+update cycle for a given
// cluster size. firstIter controls whether to take ownership (always
// needed on the first iteration) vs. expect an already-activated drive.
//
// Each iteration ends with RevertLockingSP(keep=true) so the next
// iteration starts from a clean Manufactured-Inactive state at the
// LockingSP level. The AdminSP keeps our pwHash, which is what the
// take-ownership probe in takeOwnership() detects on subsequent runs.
func runIteration(cs *core.ControlSession, serial string, pwHash []byte, stub []byte, spc uint8, firstIter bool) benchResult {
	res := benchResult{sectorsPerCluster: spc, clusterBytes: int(spc) * fat32SectorSize}
	iterStart := time.Now()

	// On the first iteration the drive comes in freshly reverted (SID =
	// MSID), so we run the full take-ownership flow to set SID to our
	// pwHash. On subsequent iterations the previous iteration ended with
	// RevertLockingSP(keep=true), which reverts the LockingSP back to
	// Manufactured-Inactive but does not reset the SID password — the
	// AdminSP keeps the pwHash we set in iteration 1. The takeOwnership
	// probe handles either case idempotently.
	if firstIter {
		if err := takeOwnership(cs, pwHash); err != nil {
			res.err = fmt.Errorf("takeOwnership: %w", err)
			res.total = time.Since(iterStart)
			return res
		}
	} else {
		log.Printf("INFO: subsequent iteration — skipping takeOwnership (SID already = pwHash)")
	}
	if err := activateLockingSP(cs, pwHash); err != nil {
		res.err = fmt.Errorf("activateLockingSP: %w", err)
		res.total = time.Since(iterStart)
		return res
	}

	ls, err := openLockingSP(cs, pwHash)
	if err != nil {
		res.err = fmt.Errorf("openLockingSP: %w", err)
		res.total = time.Since(iterStart)
		return res
	}
	defer func() {
		if cerr := ls.Close(); cerr != nil && !errors.Is(cerr, core.ErrSessionAlreadyClosed) {
			log.Printf("WARN: ls.Close: %v", cerr)
		}
	}()

	if !*skipLockFlag {
		t0 := time.Now()
		if err := enableAndLockGlobalLockingRange(ls); err != nil {
			res.err = fmt.Errorf("EnableAndLockGlobalLockingRange: %w", err)
			res.total = time.Since(iterStart)
			return res
		}
		log.Printf("INFO: enabled+locked global range (%s)", time.Since(t0))
	}

	if !*skipMBREnable {
		t0 := time.Now()
		yes := true
		reset := []table.ResetType{table.ResetPowerOff}
		if err := table.MBRControl_Set(ls, &table.MBRControl{
			Enable: &yes, Done: &yes, MBRDoneOnReset: &reset,
		}); err != nil {
			res.err = fmt.Errorf("MBRControl_Set: %w", err)
			res.total = time.Since(iterStart)
			return res
		}
		log.Printf("INFO: MBRControl_Set Enable=1 Done=1 (%s)", time.Since(t0))
	}

	if !*noProvisionFlag {
		log.Printf("=== provision en-bloc (spc=%d) ===", spc)
		dur, err := phaseProvision(ls, serial, stub, spc)
		if err != nil {
			res.err = fmt.Errorf("provision: %w", err)
			res.total = time.Since(iterStart)
			return res
		}
		res.provision = dur
	} else {
		log.Println("INFO: skipping provision phase (per --no-provision)")
	}

	if !*noUpdateFlag {
		log.Printf("=== update overlay (spc=%d) ===", spc)
		ov, err := phaseUpdate(ls, stub)
		if err != nil {
			res.err = fmt.Errorf("update: %w", err)
			res.update = ov
			res.total = time.Since(iterStart)
			return res
		}
		res.update = ov
	} else {
		log.Println("INFO: skipping update phase (per --no-update)")
	}

	// Revert before returning so the next iteration sees a fresh drive.
	t0 := time.Now()
	if err := table.RevertLockingSP(ls, true); err != nil {
		log.Printf("WARN: RevertLockingSP failed at end of iteration: %v", err)
	} else {
		log.Printf("INFO: LockingSP reverted (kept global range key) (%s)", time.Since(t0))
	}

	res.total = time.Since(iterStart)
	return res
}

// printBenchSummary writes a human-readable comparison table for benchmark
// results. Logged at INFO level so it lands in -log-file as well.
func printBenchSummary(results []benchResult) {
	log.Printf("====================================================================")
	log.Printf("=== BENCHMARK SUMMARY ===")
	log.Printf("====================================================================")
	log.Printf("%-6s %-9s %-12s %-12s %-12s %-12s %-12s %-12s",
		"spc", "cluster", "provision", "U mount", "U mkdir", "U open", "U write", "TOTAL")
	for _, r := range results {
		var clusterDesc string
		if r.clusterBytes >= 1024 {
			clusterDesc = fmt.Sprintf("%dKiB", r.clusterBytes>>10)
		} else {
			clusterDesc = fmt.Sprintf("%dB", r.clusterBytes)
		}
		if r.err != nil {
			log.Printf("%-6d %-9s ERR: %v", r.sectorsPerCluster, clusterDesc, r.err)
			continue
		}
		log.Printf("%-6d %-9s %-12s %-12s %-12s %-12s %-12s %-12s",
			r.sectorsPerCluster,
			clusterDesc,
			fmtDur(r.provision),
			fmtDur(r.update.mount),
			fmtDur(r.update.mkdir),
			fmtDur(r.update.openFile),
			fmtDur(r.update.writeFile),
			fmtDur(r.total),
		)
	}
	log.Printf("====================================================================")
}

// fmtDur produces a compact, fixed-width-friendly duration string.
func fmtDur(d time.Duration) string {
	if d == 0 {
		return "-"
	}
	switch {
	case d >= time.Minute:
		m := int(d / time.Minute)
		s := d - time.Duration(m)*time.Minute
		return fmt.Sprintf("%dm%02ds", m, int(s.Seconds()))
	case d >= time.Second:
		return fmt.Sprintf("%.2fs", d.Seconds())
	case d >= time.Millisecond:
		return fmt.Sprintf("%dms", d.Milliseconds())
	default:
		return d.String()
	}
}

// phaseProvision formats a RAM-backed disk image with the GPT+FAT32+stub
// layout, then sequentially uploads the whole image to the shadow MBR in
// granularity-aligned chunks. Mirrors the legacy sedutil-cli "loadPBA"
// upload pattern: one big sequential blast, no random access.
//
// sectorsPerCluster controls FAT32 cluster size (see buildStagedImage). It
// has no effect on the upload throughput here (writes are bulk uploads
// chunked by MBRFile.WriteChunkSize), but it shapes the resulting FAT32
// layout — and therefore the update phase's mount/file-write performance.
//
// Returns the elapsed upload time (excluding image build).
func phaseProvision(sess *core.Session, serial string, stub []byte, sectorsPerCluster uint8) (time.Duration, error) {
	mf, err := shadowmbr.New(sess)
	if err != nil {
		return 0, err
	}
	info := mf.Info()
	log.Printf("INFO: shadow MBR size=%d (%.2f MiB) writeGran=%d accessGran=%d readChunk=%d writeChunk=%d",
		info.Size, float64(info.Size)/(1<<20),
		info.MandatoryWriteGranularity, info.RecommendedAccessGranularity,
		mf.ReadChunkSize(), mf.WriteChunkSize())

	// Use the full shadow MBR capacity for the staged image, matching what
	// shadowmbr.Provision lays out on the live drive.
	imageBytes := int64(info.Size)
	log.Printf("INFO: staged image size: %d bytes (%.2f MiB), sectorsPerCluster=%d (%d B clusters)",
		imageBytes, float64(imageBytes)/(1<<20),
		sectorsPerCluster, int(sectorsPerCluster)*fat32SectorSize)

	t0 := time.Now()
	image, err := buildStagedImage(imageBytes, serial, stub, sectorsPerCluster)
	if err != nil {
		return 0, fmt.Errorf("buildStagedImage: %w", err)
	}
	log.Printf("PHASE buildStagedImage: %s — %d bytes ready", time.Since(t0), len(image))

	stats := newIOStats("provision")
	mf.OnIO = stats.tracer(*traceIOFlag)
	defer stats.logSummary()

	t0 = time.Now()
	chunk := int(mf.WriteChunkSize())
	if chunk <= 0 {
		return 0, fmt.Errorf("invalid WriteChunkSize=%d", chunk)
	}
	written := 0
	for written < len(image) {
		end := written + chunk
		if end > len(image) {
			end = len(image)
		}
		gran := int(info.MandatoryWriteGranularity)
		if gran > 1 {
			rem := (end - written) % gran
			if rem != 0 {
				return 0, fmt.Errorf("provision: tail chunk %d bytes not a multiple of granularity %d (this is a bug)",
					end-written, gran)
			}
		}
		n, err := mf.WriteAt(image[written:end], int64(written))
		if err != nil {
			return 0, fmt.Errorf("WriteAt(off=%d, len=%d) after %d bytes: %w", written, end-written, written, err)
		}
		if n != end-written {
			return 0, fmt.Errorf("short WriteAt(off=%d): %d of %d", written, n, end-written)
		}
		written += n
	}
	dur := time.Since(t0)
	log.Printf("PHASE upload: %s for %d bytes — %.2f MiB/s",
		dur, written, float64(written)/(1<<20)/dur.Seconds())
	return dur, nil
}

// updateResult captures the update phase's per-step timings for the
// benchmark summary. Zero-valued on error.
type updateResult struct {
	getTable  time.Duration
	mount     time.Duration
	mkdir     time.Duration
	openFile  time.Duration
	writeFile time.Duration
	clusterB  int // bytes per cluster reported by the mounted FS (best-effort log)
}

// phaseUpdate mounts the live shadow MBR via go-diskfs and writes a
// second copy of the EFI payload to /EFI/BOOT/UPDATE.EFI without
// re-formatting. This exercises the random-access many-small-writes path
// any in-place updater will use.
func phaseUpdate(sess *core.Session, stub []byte) (updateResult, error) {
	var res updateResult
	mf, err := shadowmbr.New(sess)
	if err != nil {
		return res, err
	}
	info := mf.Info()
	log.Printf("INFO: shadow MBR size=%d (%.2f MiB) writeGran=%d accessGran=%d readChunk=%d writeChunk=%d",
		info.Size, float64(info.Size)/(1<<20),
		info.MandatoryWriteGranularity, info.RecommendedAccessGranularity,
		mf.ReadChunkSize(), mf.WriteChunkSize())
	stats := newIOStats("update")
	mf.OnIO = stats.tracer(*traceIOFlag)
	defer stats.logSummary()

	backend := file.New(mf, false)
	d, err := diskfs.OpenBackend(backend, diskfs.WithSectorSize(diskfs.SectorSize512))
	if err != nil {
		return res, fmt.Errorf("diskfs.OpenBackend: %w", err)
	}

	t0 := time.Now()
	tbl, err := d.GetPartitionTable()
	if err != nil {
		return res, fmt.Errorf("GetPartitionTable: %w", err)
	}
	res.getTable = time.Since(t0)
	log.Printf("PHASE GetPartitionTable: %s — found %q", res.getTable, tbl.Type())
	parts := tbl.GetPartitions()
	for i, p := range parts {
		log.Printf("       partition %d: start=%d size=%d", i+1, p.GetStart(), p.GetSize())
	}

	t0 = time.Now()
	fs, err := d.GetFilesystem(1)
	if err != nil {
		return res, fmt.Errorf("GetFilesystem(1): %w", err)
	}
	res.mount = time.Since(t0)
	log.Printf("PHASE GetFilesystem(1): %s — type=%v label=%q", res.mount, fs.Type(), fs.Label())
	if fat32fs, ok := fs.(*fat32.FileSystem); ok {
		res.clusterB = fat32fs.BytesPerCluster()
		log.Printf("INFO: mounted FAT32 reports BytesPerCluster=%d", res.clusterB)
	}

	t0 = time.Now()
	if err := fs.Mkdir(espBootDir); err != nil {
		log.Printf("INFO: Mkdir(%s) returned %v (likely already exists, %s)", espBootDir, err, time.Since(t0))
	} else {
		res.mkdir = time.Since(t0)
		log.Printf("PHASE fs.Mkdir(%s): %s", espBootDir, res.mkdir)
	}

	target := espBootDir + "/" + updateBootFile
	t0 = time.Now()
	f, err := fs.OpenFile(target, os.O_CREATE|os.O_RDWR|os.O_TRUNC)
	if err != nil {
		return res, fmt.Errorf("OpenFile(%s): %w", target, err)
	}
	res.openFile = time.Since(t0)
	log.Printf("PHASE fs.OpenFile(%s): %s", target, res.openFile)

	t0 = time.Now()
	n, err := f.Write(stub)
	if err != nil {
		return res, fmt.Errorf("Write(%s): %w (after %d bytes)", target, err, n)
	}
	if n != len(stub) {
		return res, fmt.Errorf("short write to %s: %d of %d", target, n, len(stub))
	}
	res.writeFile = time.Since(t0)
	log.Printf("PHASE f.Write(%d bytes): %s — %.2f MiB/s",
		n, res.writeFile, float64(n)/(1<<20)/res.writeFile.Seconds())
	return res, nil
}

// buildStagedImage formats a GPT-partitioned FAT32 image of exactly size
// bytes in memory, writes the EFI stub at /EFI/BOOT/BOOTX64.EFI, and
// returns the raw bytes. The GPT partition GUID is derived from the drive
// serial so the result matches what shadowmbr.Provision produces.
//
// sectorsPerCluster overrides the FAT32 cluster-size heuristic (see
// fat32.CreateOpts). 0 keeps go-diskfs's default (which picks 1 for
// partitions ≤ 260 MB — i.e. 512 B clusters, the worst case for this
// workload).
func buildStagedImage(size int64, serial string, stub []byte, sectorsPerCluster uint8) ([]byte, error) {
	buf := newBufferBackend(size)

	d, err := diskfs.OpenBackend(buf, diskfs.WithSectorSize(diskfs.SectorSize512))
	if err != nil {
		return nil, fmt.Errorf("diskfs.OpenBackend(buffer): %w", err)
	}
	d.Size = size

	totalSectors := size / fat32SectorSize
	if totalSectors <= int64(gptFirstLBA+gptReservedTailSectors) {
		return nil, fmt.Errorf("staged image too small: %d sectors", totalSectors)
	}
	lastUsable := uint64(totalSectors) - gptReservedTailSectors - 1

	ns := uuid.NewSHA1(uuid.NameSpaceDNS, []byte(partGUIDNamespace))
	partGUID := strings.ToUpper(uuid.NewSHA1(ns, []byte(serial)).String())
	gptTable := &gpt.Table{
		LogicalSectorSize:  fat32SectorSize,
		PhysicalSectorSize: fat32SectorSize,
		ProtectiveMBR:      true,
		Partitions: []*gpt.Partition{
			{
				Index: 1,
				Start: gptFirstLBA,
				End:   lastUsable,
				Type:  gpt.EFISystemPartition,
				Name:  partName,
				GUID:  partGUID,
			},
		},
	}
	if err := d.Partition(gptTable); err != nil {
		return nil, fmt.Errorf("d.Partition: %w", err)
	}

	// Format FAT32 directly via fat32.CreateWithOpts so we can pass the
	// cluster-size override. disk.CreateFilesystem doesn't expose this
	// knob, so we replicate its partition-byte-range calculation inline.
	part, err := d.GetPartition(1)
	if err != nil {
		return nil, fmt.Errorf("GetPartition(1): %w", err)
	}
	partStart := part.GetStart()
	partSize := part.GetSize()
	fs, err := fat32.CreateWithOpts(d.Backend, partSize, partStart, fat32SectorSize, fatLabel, false,
		fat32.CreateOpts{SectorsPerCluster: sectorsPerCluster})
	if err != nil {
		return nil, fmt.Errorf("fat32.CreateWithOpts(spc=%d): %w", sectorsPerCluster, err)
	}
	if err := fs.Mkdir(espBootDir); err != nil {
		return nil, fmt.Errorf("Mkdir(%s): %w", espBootDir, err)
	}
	target := espBootDir + "/" + espBootFile
	f, err := fs.OpenFile(target, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return nil, fmt.Errorf("OpenFile(%s): %w", target, err)
	}
	n, err := f.Write(stub)
	if err != nil {
		return nil, fmt.Errorf("Write(%s): %w", target, err)
	}
	if n != len(stub) {
		return nil, fmt.Errorf("short Write(%s): %d of %d", target, n, len(stub))
	}
	return buf.Bytes(), nil
}

// ioStats accumulates per-phase IO totals; printed by phase helpers via
// (*ioStats).logSummary at the end of each phase.
type ioStats struct {
	phase                       string
	reads, writes               atomic.Uint64
	readBytes, writeBytes       atomic.Uint64
	readNanos, writeNanos       atomic.Int64
	maxReadNanos, maxWriteNanos atomic.Int64
	firstWriteAt, lastWriteAt   atomic.Int64

	// nextProgressNs is the wall-clock UnixNano deadline for the next
	// PROGRESS line. CAS-bumped by tracer() so concurrent callers don't
	// double-print.
	nextProgressNs atomic.Int64
}

func newIOStats(phase string) *ioStats {
	s := &ioStats{phase: phase}
	s.nextProgressNs.Store(time.Now().Add(progressInterval).UnixNano())
	return s
}

// tracer returns an IOTraceFunc that always accumulates per-call counters
// and (when verbose) also logs each call.
func (s *ioStats) tracer(verbose bool) shadowmbr.IOTraceFunc {
	return func(op string, off int64, length int, dur time.Duration, err error) {
		if verbose {
			marker := ""
			if err != nil {
				marker = fmt.Sprintf(" ERR=%v", err)
			}
			log.Printf("IO[%s] %5s off=0x%08x len=%5d dur=%s%s",
				s.phase, op, off, length, dur, marker)
		}
		ns := int64(dur)
		switch op {
		case "read":
			s.reads.Add(1)
			s.readBytes.Add(uint64(length))
			s.readNanos.Add(ns)
			updateMax(&s.maxReadNanos, ns)
		case "write":
			s.writes.Add(1)
			s.writeBytes.Add(uint64(length))
			s.writeNanos.Add(ns)
			updateMax(&s.maxWriteNanos, ns)
			now := time.Now().UnixNano()
			if s.firstWriteAt.Load() == 0 {
				s.firstWriteAt.Store(now)
			}
			s.lastWriteAt.Store(now)
		}
		s.maybeLogProgress()
	}
}

// maybeLogProgress emits a single PROGRESS line if the throttle interval
// has elapsed since the last one. Safe to call from any goroutine.
//
// The line includes call counts and rolling rates so both bulk-write
// phases (provision's sequential MBR_Write loop) and random-access phases
// (update's go-diskfs-driven traffic) produce a reassuring heartbeat.
func (s *ioStats) maybeLogProgress() {
	now := time.Now().UnixNano()
	deadline := s.nextProgressNs.Load()
	if now < deadline {
		return
	}
	if !s.nextProgressNs.CompareAndSwap(deadline, now+int64(progressInterval)) {
		return
	}
	rN, wN := s.reads.Load(), s.writes.Load()
	rB, wB := s.readBytes.Load(), s.writeBytes.Load()
	rT := time.Duration(s.readNanos.Load())
	wT := time.Duration(s.writeNanos.Load())
	rRate := mibPerSec(rB, rT)
	wRate := mibPerSec(wB, wT)
	log.Printf("PROGRESS[%s] reads=%d (%d B, %.2f MiB/s) writes=%d (%d B, %.2f MiB/s)",
		s.phase, rN, rB, rRate, wN, wB, wRate)
}

// mibPerSec computes a rate in MiB/s, returning 0 when total time is zero.
func mibPerSec(bytes uint64, dur time.Duration) float64 {
	if dur <= 0 {
		return 0
	}
	return float64(bytes) / (1 << 20) / dur.Seconds()
}

// updateMax is a CAS loop that stores ns into target if it is larger than
// the current value.
func updateMax(target *atomic.Int64, ns int64) {
	for {
		cur := target.Load()
		if ns <= cur {
			return
		}
		if target.CompareAndSwap(cur, ns) {
			return
		}
	}
}

func (s *ioStats) logSummary() {
	rN, wN := s.reads.Load(), s.writes.Load()
	rB, wB := s.readBytes.Load(), s.writeBytes.Load()
	rT, wT := time.Duration(s.readNanos.Load()), time.Duration(s.writeNanos.Load())
	rMax := time.Duration(s.maxReadNanos.Load())
	wMax := time.Duration(s.maxWriteNanos.Load())
	avgR := time.Duration(0)
	if rN > 0 {
		avgR = time.Duration(s.readNanos.Load() / int64(rN))
	}
	avgW := time.Duration(0)
	if wN > 0 {
		avgW = time.Duration(s.writeNanos.Load() / int64(wN))
	}
	log.Printf("STATS[%s] reads:  count=%d bytes=%d total=%s avg=%s max=%s",
		s.phase, rN, rB, rT, avgR, rMax)
	log.Printf("STATS[%s] writes: count=%d bytes=%d total=%s avg=%s max=%s",
		s.phase, wN, wB, wT, avgW, wMax)
}

func looksLikeEFIStub(b []byte) bool { return len(b) >= 2 && b[0] == 'M' && b[1] == 'Z' }

// hashPassword derives an Admin1 PIN from a plaintext password using the
// same PBKDF2-SHA1 parameters as sedutil-cli, so the resulting PIN is
// recoverable with `sedutil-cli --revertNoErase <plaintext> /dev/<dev>`.
func hashPassword(password []byte, serial string) []byte {
	salt := fmt.Sprintf("%-*s", hashSaltWidth, serial)
	return pbkdf2.Key(password, []byte(salt[:hashSaltWidth]), hashIters, passLength, sha1.New)
}

func newControlSession(tcg *core.Core) (*core.ControlSession, error) {
	comID, _, err := core.FindComID(tcg.DriveIntf, tcg.Level0Discovery)
	if err != nil {
		return nil, fmt.Errorf("core.FindComID: %w", err)
	}
	cs, err := core.NewControlSession(tcg.DriveIntf, tcg.Level0Discovery,
		core.WithComID(comID),
		core.WithMaxComPacketSize(2048),
		core.WithoutExtendedProperties())
	if err != nil {
		return nil, fmt.Errorf("core.NewControlSession: %w", err)
	}
	return cs, nil
}

// takeOwnership ensures the AdminSP's SID password equals newPwHash.
//
// First it tries to open an AdminSP session with newPwHash; if that
// succeeds the drive is already owned by us and we return without touching
// anything. Otherwise it runs the canonical "read MSID, authenticate as
// SID with MSID, set SID to newPwHash" flow. This makes the function
// idempotent across tool re-invocations: a drive previously claimed by us
// (and reverted only at the LockingSP level) is recognised and skipped.
func takeOwnership(cs *core.ControlSession, newPwHash []byte) error {
	probe, err := cs.NewSession(uid.AdminSP, core.WithPassword(newPwHash))
	if err == nil {
		_ = probe.Close()
		log.Printf("INFO: AdminSP already accepts our pwHash; skipping take-ownership")
		return nil
	}
	log.Printf("INFO: pwHash probe failed (%v); falling back to MSID take-ownership", err)

	t0 := time.Now()
	as, err := cs.NewSession(uid.AdminSP)
	if err != nil {
		return fmt.Errorf("anonymous AdminSP session: %w", err)
	}
	msid, err := table.Admin_C_PIN_MSID_GetPIN(as)
	if err != nil {
		_ = as.Close()
		return fmt.Errorf("MSID GetPIN: %w", err)
	}
	_ = as.Close()
	log.Printf("INFO: read MSID (%d bytes) (%s)", len(msid), time.Since(t0))

	t0 = time.Now()
	as, err = cs.NewSession(uid.AdminSP, core.WithPassword(msid))
	if err != nil {
		return fmt.Errorf("AdminSP session with MSID: %w", err)
	}
	defer func() { _ = as.Close() }()
	if err := table.Admin_C_Pin_SID_SetPIN(as, newPwHash); err != nil {
		return fmt.Errorf("SetPIN(SID): %w", err)
	}
	log.Printf("INFO: SID PIN set (%s)", time.Since(t0))
	return nil
}

func activateLockingSP(cs *core.ControlSession, pwHash []byte) error {
	t0 := time.Now()
	as, err := cs.NewSession(uid.AdminSP, core.WithPassword(pwHash))
	if err != nil {
		return fmt.Errorf("AdminSP session: %w", err)
	}
	defer func() { _ = as.Close() }()
	lcs, err := table.Admin_SP_GetLifeCycleState(as, uid.LockingSP)
	if err != nil {
		return fmt.Errorf("GetLifeCycleState(LockingSP): %w", err)
	}
	log.Printf("INFO: LockingSP lifecycle = %s", lcs)
	if lcs == table.Manufactured {
		log.Println("INFO: LockingSP already activated; nothing to do")
		return nil
	}
	if lcs != table.ManufacturedInactive {
		return fmt.Errorf("unexpected LockingSP lifecycle %q (need Manufactured-Inactive)", lcs)
	}
	if err := table.LockingSPActivate(as); err != nil {
		return fmt.Errorf("LockingSPActivate: %w", err)
	}
	log.Printf("INFO: LockingSP activated (%s)", time.Since(t0))
	return nil
}

func openLockingSP(cs *core.ControlSession, pwHash []byte) (*core.Session, error) {
	ls, err := cs.NewSession(uid.LockingSP, core.WithPassword(pwHash), core.WithAuthority(uid.LockingAuthorityAdmin1))
	if err != nil {
		return nil, fmt.Errorf("LockingSP session: %w", err)
	}
	log.Printf("INFO: LockingSP authenticated as Admin1")
	return ls, nil
}

// enableAndLockGlobalLockingRange enables and locks the LockingSP's global
// locking range. The exact token sequence mirrors what sedutil-cli emits.
func enableAndLockGlobalLockingRange(ls *core.Session) error {
	mc := table.NewSetCall(ls, uid.GlobalRangeRowUID)
	mc.Token(stream.StartName)
	mc.Token(stream.ReadLockEnabled)
	mc.Token(stream.OpalTrue)
	mc.Token(stream.EndName)
	mc.Token(stream.StartName)
	mc.Token(stream.WriteLockEnabled)
	mc.Token(stream.OpalTrue)
	mc.Token(stream.EndName)
	mc.Token(stream.StartName)
	mc.Token(stream.TokenType(0x07)) // ReadLocked
	mc.Token(stream.OpalTrue)
	mc.Token(stream.EndName)
	mc.Token(stream.StartName)
	mc.Token(stream.TokenType(0x08)) // WriteLocked
	mc.Token(stream.OpalTrue)
	mc.Token(stream.EndName)
	mc.EndList()
	mc.EndOptionalParameter()
	_, err := ls.ExecuteMethod(mc)
	return err
}

func logIdentity(c *core.Core) {
	log.Printf("INFO: drive identity: %s", c.Identity.String())
	if c.Locking != nil {
		log.Printf("INFO: drive locking flags: LockingSupported=%v LockingEnabled=%v Locked=%v MBREnabled=%v MBRDone=%v MBRShadowing=%v",
			c.Locking.LockingSupported, c.Locking.LockingEnabled, c.Locking.Locked,
			c.Locking.MBREnabled, c.Locking.MBRDone, c.Locking.MBRShadowing)
	}
	if c.Geometry != nil {
		log.Printf("INFO: drive geometry: LBlockSize=%d AlignGran=%d LowestAlignedLBA=%d Align=%v",
			c.Geometry.LogicalBlockSize, c.Geometry.AlignmentGranularity,
			c.Geometry.LowestAlignedLBA, c.Geometry.Align)
	}
}

func logTPerProperties(cs *core.ControlSession) {
	tp := cs.TPerProperties
	hp := cs.HostProperties
	log.Printf("INFO: TPer  Max(Ind/Agg)TokenSize=%d/%d MaxPacketSize=%d MaxComPacketSize=%d MaxResponseComPacketSize=%v MaxAuthentications=%v",
		tp.MaxIndTokenSize, tp.MaxAggTokenSize, tp.MaxPacketSize, tp.MaxComPacketSize,
		derefU(tp.MaxResponseComPacketSize), derefU(tp.MaxAuthentications))
	log.Printf("INFO: Host  Max(Ind/Agg)TokenSize=%d/%d MaxPacketSize=%d MaxComPacketSize=%d MaxResponseComPacketSize=%v",
		hp.MaxIndTokenSize, hp.MaxAggTokenSize, hp.MaxPacketSize, hp.MaxComPacketSize,
		derefU(hp.MaxResponseComPacketSize))
	log.Printf("INFO: TPer  SessionTimeout def=%v max=%v min=%v",
		derefU(tp.DefSessionTimeout), derefU(tp.MaxSessionTimeout), derefU(tp.MinSessionTimeout))
}

func derefU(p *uint) any {
	if p == nil {
		return "nil"
	}
	return *p
}
