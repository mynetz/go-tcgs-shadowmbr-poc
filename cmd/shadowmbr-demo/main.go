// shadowmbr-demo is a small one-shot demonstrator for the shadow-MBR ↔
// go-diskfs adapter. It opens a TCG Opal SED, authenticates as Admin1
// against the LockingSP, and:
//
//  1. queries the shadow-MBR table descriptor (size, granularity);
//  2. wraps the table as a go-diskfs backend via shadowmbr.MBRFile;
//  3. if no GPT is present, creates a GPT + FAT32 layout and drops a small
//     marker file so a follow-up boot with MBR Done = false can verify
//     the host sees what was written;
//  4. exits.
//
// The drive must already be in a state where Admin1 can authenticate
// (LockingSP activated, password set). Use sedutil-cli or your own tool
// to take ownership before running this.
package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"os"

	diskfs "github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/backend/file"
	"github.com/diskfs/go-diskfs/disk"
	"github.com/diskfs/go-diskfs/filesystem"
	"github.com/diskfs/go-diskfs/partition/gpt"

	"github.com/open-source-firmware/go-tcg-storage/pkg/cmdutil"
	"github.com/open-source-firmware/go-tcg-storage/pkg/core"
	"github.com/open-source-firmware/go-tcg-storage/pkg/core/table"
	"github.com/open-source-firmware/go-tcg-storage/pkg/core/uid"

	"github.com/mynetz/go-tcgs-shadowmbr-poc/shadowmbr"
)

func main() {
	device := flag.String("device", "/dev/nvme1", "Path to SED device")
	password := flag.String("password", "", "Admin1 password (LockingSP) — required")
	label := flag.String("label", "SHADOW", "FAT32 volume label")
	flag.Parse()

	if *password == "" {
		fmt.Fprintln(os.Stderr, "shadowmbr-demo: -password is required")
		flag.Usage()
		os.Exit(2)
	}

	if err := run(*device, *password, *label); err != nil {
		log.Fatalf("shadowmbr-demo: %v", err)
	}
}

func run(device, password, label string) error {
	fmt.Printf("[1/6] Opening %s\n", device)
	coreObj, err := core.NewCore(device)
	if err != nil {
		return fmt.Errorf("core.NewCore: %w", err)
	}

	comID, _, err := core.FindComID(coreObj.DriveIntf, coreObj.Level0Discovery)
	if err != nil {
		return fmt.Errorf("core.FindComID: %w", err)
	}
	cs, err := core.NewControlSession(coreObj.DriveIntf, coreObj.Level0Discovery, core.WithComID(comID))
	if err != nil {
		return fmt.Errorf("core.NewControlSession: %w", err)
	}

	fmt.Printf("[2/6] Authenticating as Admin1\n")
	pe := cmdutil.PasswordEmbed{Password: password, Hash: "dta"}
	pwhash, err := pe.GenerateHash(coreObj)
	if err != nil {
		return fmt.Errorf("GenerateHash: %w", err)
	}
	sess, err := cs.NewSession(uid.LockingSP)
	if err != nil {
		return fmt.Errorf("cs.NewSession: %w", err)
	}
	defer func() {
		if cerr := sess.Close(); cerr != nil {
			log.Printf("warning: session.Close: %v", cerr)
		}
	}()
	if err := table.ThisSP_Authenticate(sess, uid.LockingAuthorityAdmin1, pwhash); err != nil {
		return fmt.Errorf("Admin1 authenticate: %w", err)
	}

	fmt.Printf("[3/6] Inspecting shadow MBR\n")
	mf, err := shadowmbr.New(sess)
	if err != nil {
		return err
	}
	info := mf.Info()
	fmt.Printf("       size: %d bytes (%.2f MiB)\n", info.Size, float64(info.Size)/(1<<20))
	fmt.Printf("       mandatory write granularity: %d\n", info.MandatoryWriteGranularity)
	fmt.Printf("       recommended access granularity: %d\n", info.RecommendedAccessGranularity)
	fmt.Printf("       read chunk: %d B   write chunk: %d B\n", mf.ReadChunkSize(), mf.WriteChunkSize())

	backend := file.New(mf, false)
	dsk, err := diskfs.OpenBackend(backend, diskfs.WithSectorSize(diskfs.SectorSize512))
	if err != nil {
		return fmt.Errorf("diskfs.OpenBackend: %w", err)
	}

	fmt.Printf("[4/6] Checking for existing GPT\n")
	if tbl, err := dsk.GetPartitionTable(); err == nil && tbl != nil {
		fmt.Printf("       found existing %s table\n", tbl.Type())
		if gtbl, ok := tbl.(*gpt.Table); ok && len(gtbl.Partitions) > 0 {
			fmt.Printf("       %d partition(s) present, nothing to do\n", numPopulated(gtbl))
			printGPT(gtbl)
			return nil
		}
		fmt.Printf("       table is present but empty — will (re)initialize\n")
	} else if err != nil {
		fmt.Printf("       no usable partition table (%v) — creating GPT\n", err)
	}

	fmt.Printf("[5/6] Creating GPT with one FAT32 partition\n")
	if err := createGPT(dsk, info.Size); err != nil {
		return fmt.Errorf("createGPT: %w", err)
	}

	fmt.Printf("[6/6] Formatting partition 1 as FAT32 (label=%q)\n", label)
	fs, err := dsk.CreateFilesystem(disk.FilesystemSpec{
		Partition:   1,
		FSType:      filesystem.TypeFat32,
		VolumeLabel: label,
	})
	if err != nil {
		return fmt.Errorf("CreateFilesystem: %w", err)
	}
	fmt.Printf("       filesystem created: type=%v label=%q\n", fs.Type(), fs.Label())

	if err := writeMarkerFile(fs); err != nil {
		return fmt.Errorf("write marker file: %w", err)
	}
	fmt.Printf("       marker file written — demo succeeded\n")
	return nil
}

// numPopulated counts partitions with a non-zero type (the gpt.Table keeps
// Unused entries to fill out the array).
func numPopulated(t *gpt.Table) int {
	n := 0
	for _, p := range t.Partitions {
		if p.Type != gpt.Unused {
			n++
		}
	}
	return n
}

func printGPT(t *gpt.Table) {
	for i, p := range t.Partitions {
		if p.Type == gpt.Unused {
			continue
		}
		fmt.Printf("       [%d] type=%s name=%q LBA %d..%d (%d bytes)\n",
			i+1, p.Type, p.Name, p.Start, p.End, p.Size)
	}
}

func createGPT(dsk *disk.Disk, sizeBytes uint32) error {
	const sector = 512
	// GPT reserves sector 0 (protective MBR), sector 1 (primary header),
	// sectors 2..33 (primary entries, 128 * 128 B = 16 KiB), and a matching
	// 33 sectors at the end of the disk (secondary entries + header). Use
	// sector 2048 as the partition start for the usual 1 MiB alignment.
	firstLBA := uint64(2048)
	lastLBA := uint64(sizeBytes/sector) - 34

	if lastLBA <= firstLBA {
		return errors.New("disk too small for GPT + aligned partition")
	}

	t := &gpt.Table{
		LogicalSectorSize:  sector,
		PhysicalSectorSize: sector,
		ProtectiveMBR:      true,
		Partitions: []*gpt.Partition{
			{
				Index: 1,
				Start: firstLBA,
				End:   lastLBA,
				Type:  gpt.MicrosoftBasicData,
				Name:  "shadow-mbr-fat32",
			},
		},
	}
	return dsk.Partition(t)
}

func writeMarkerFile(fs filesystem.FileSystem) error {
	f, err := fs.OpenFile("/HELLO.TXT", os.O_CREATE|os.O_RDWR)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write([]byte("Hello from the TCG shadow MBR PoC.\n"))
	return err
}
