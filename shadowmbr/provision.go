package shadowmbr

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"

	diskfs "github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/backend/file"
	"github.com/diskfs/go-diskfs/disk"
	"github.com/diskfs/go-diskfs/filesystem"
	"github.com/diskfs/go-diskfs/partition/gpt"
	"github.com/google/uuid"

	"github.com/open-source-firmware/go-tcg-storage/pkg/core"
)

const (
	// espBootDir / espBootFile point at the UEFI-spec-mandated fallback
	// boot loader location. Provision always writes the supplied EFI
	// payload there.
	espBootDir  = "/EFI/BOOT"
	espBootFile = "BOOTX64.EFI"

	// sectorSize is the logical sector size we force on the backend. Shadow
	// MBR tables are byte-addressable and have no "native" sector size;
	// 512 B is the GPT default and aligns naturally with typical
	// MandatoryWriteGranularity values reported by drives.
	sectorSize = 512

	// gptFirstLBA is a 1 MiB-aligned starting LBA for the first partition.
	// Matches what parted/sgdisk use by default.
	gptFirstLBA uint64 = 1048576 / sectorSize

	// gptReservedTailSectors reserves space for the GPT secondary header
	// and partition entry array at the end of the disk.
	gptReservedTailSectors uint64 = 32 + 2

	// defaultPartitionName is the GPT partition name used when ProvisionOpts
	// leaves it blank. Sized to fit comfortably in the 36-UTF-16-character
	// GPT field.
	defaultPartitionName = "SHADOW"

	// defaultVolumeLabel is the FAT32 volume label used when ProvisionOpts
	// leaves it blank. FAT32 labels are 11 ASCII bytes, padded with spaces.
	defaultVolumeLabel = "SHADOW"

	// defaultPartGUIDNamespace is the UUIDv5 namespace string used to derive
	// a deterministic partition GUID from the drive serial when
	// ProvisionOpts leaves PartitionGUIDNamespace blank.
	defaultPartGUIDNamespace = "shadow-mbr.poc.go-tcgs"
)

// ProvisionOpts customises Provision's GPT/FAT32 layout. A zero value
// produces a sensible, vendor-neutral default layout.
type ProvisionOpts struct {
	// PartitionName is written to the GPT partition entry. Defaults to
	// "SHADOW" when empty.
	PartitionName string

	// VolumeLabel is the FAT32 volume label. Defaults to "SHADOW" when
	// empty. FAT32 truncates / right-pads to 11 bytes.
	VolumeLabel string

	// PartitionGUIDNamespace is the UUIDv5 namespace used to derive a
	// deterministic partition GUID from the drive serial. Empty falls back
	// to "shadow-mbr.poc.go-tcgs"; supplying a project-specific string
	// makes the GUID stable per drive across re-provisioning runs.
	PartitionGUIDNamespace string
}

// partitionNamespace returns the UUIDv5 namespace UUID the caller-supplied
// (or default) namespace string maps to. The result is itself derived from
// the DNS namespace, so the chain is deterministic across machines.
func (o ProvisionOpts) partitionNamespace() uuid.UUID {
	ns := o.PartitionGUIDNamespace
	if ns == "" {
		ns = defaultPartGUIDNamespace
	}
	return uuid.NewSHA1(uuid.NameSpaceDNS, []byte(ns))
}

func (o ProvisionOpts) partitionName() string {
	if o.PartitionName == "" {
		return defaultPartitionName
	}
	return o.PartitionName
}

func (o ProvisionOpts) volumeLabel() string {
	if o.VolumeLabel == "" {
		return defaultVolumeLabel
	}
	return o.VolumeLabel
}

// Provision formats the shadow MBR of the given LockingSP session as a GPT
// disk with a single EFI System Partition, creates a FAT32 filesystem on
// it, and writes the given EFI payload to /EFI/BOOT/BOOTX64.EFI.
//
// Equivalent to ProvisionWithOpts(sess, serial, efiFile, ProvisionOpts{}).
func Provision(sess *core.Session, serial string, efiFile io.Reader) error {
	return ProvisionWithOpts(sess, serial, efiFile, ProvisionOpts{})
}

// ProvisionWithOpts is Provision plus caller-controlled labels and
// partition-GUID namespace. See ProvisionOpts.
//
// If an existing GPT / partition layout is detected, a warning is logged
// but provisioning proceeds and overwrites it.
//
// The partition GUID is derived deterministically from the drive serial so
// that repeated provisioning of the same drive yields the same UUID.
func ProvisionWithOpts(sess *core.Session, serial string, efiFile io.Reader, opts ProvisionOpts) error {
	mf, err := New(sess)
	if err != nil {
		return err
	}
	log.Printf("INFO: shadow MBR reports size=%d bytes, write-granularity=%d, access-granularity=%d",
		mf.info.Size, mf.info.MandatoryWriteGranularity, mf.info.RecommendedAccessGranularity)

	// Read the EFI payload up-front so we can validate size before touching
	// the drive.
	stubBytes, err := io.ReadAll(efiFile)
	if err != nil {
		return fmt.Errorf("read EFI payload: %w", err)
	}
	if len(stubBytes) == 0 {
		return errors.New("EFI payload is empty")
	}

	totalSectors := uint64(mf.Size() / sectorSize)
	if totalSectors <= gptFirstLBA+gptReservedTailSectors {
		return fmt.Errorf("shadow MBR too small for GPT layout: %d bytes", mf.Size())
	}
	lastUsable := totalSectors - gptReservedTailSectors - 1
	partBytes := int64(lastUsable-gptFirstLBA+1) * sectorSize
	// FAT32 overhead: reserve ~1 MiB for the boot sector + reserved
	// sectors + FAT tables + root directory.
	if int64(len(stubBytes)) > partBytes-1<<20 {
		return fmt.Errorf("EFI payload (%d bytes) won't fit in ESP (%d usable bytes)",
			len(stubBytes), partBytes-1<<20)
	}

	backend := file.New(mf, false /* readOnly */)
	d, err := diskfs.OpenBackend(backend, diskfs.WithSectorSize(diskfs.SectorSize512))
	if err != nil {
		return fmt.Errorf("diskfs.OpenBackend: %w", err)
	}

	// Probe for an existing partition table. The call intentionally ignores
	// error content: if it succeeds we warn, if it fails we assume pristine.
	if existing, perr := d.GetPartitionTable(); perr == nil && existing != nil {
		log.Printf("WARN: shadow MBR already has a %q partition table — will be overwritten", existing.Type())
	}
	d.Table = nil

	partGUID := strings.ToUpper(uuid.NewSHA1(opts.partitionNamespace(), []byte(serial)).String())
	log.Printf("INFO: partition GUID derived from serial %q: %s", serial, partGUID)

	gptTable := &gpt.Table{
		LogicalSectorSize:  sectorSize,
		PhysicalSectorSize: sectorSize,
		ProtectiveMBR:      true,
		Partitions: []*gpt.Partition{
			{
				Index: 1,
				Start: gptFirstLBA,
				End:   lastUsable,
				Type:  gpt.EFISystemPartition,
				Name:  opts.partitionName(),
				GUID:  partGUID,
			},
		},
	}
	if err := d.Partition(gptTable); err != nil {
		return fmt.Errorf("write GPT: %w", err)
	}

	fs, err := d.CreateFilesystem(disk.FilesystemSpec{
		Partition:   1,
		FSType:      filesystem.TypeFat32,
		VolumeLabel: opts.volumeLabel(),
	})
	if err != nil {
		return fmt.Errorf("create FAT32: %w", err)
	}

	if err := fs.Mkdir(espBootDir); err != nil {
		return fmt.Errorf("mkdir %s: %w", espBootDir, err)
	}
	bootFilePath := espBootDir + "/" + espBootFile
	f, err := fs.OpenFile(bootFilePath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return fmt.Errorf("open %s: %w", bootFilePath, err)
	}
	n, werr := f.Write(stubBytes)
	if werr != nil {
		return fmt.Errorf("write %s: %w", bootFilePath, werr)
	}
	if n != len(stubBytes) {
		return fmt.Errorf("short write to %s: %d of %d", bootFilePath, n, len(stubBytes))
	}
	log.Printf("INFO: wrote %d bytes to %s on shadow-MBR ESP", n, bootFilePath)
	return nil
}
