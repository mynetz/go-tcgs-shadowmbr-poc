package main

import (
	"bytes"
	"testing"
)

// TestBuildStagedImage verifies that the in-memory image builder produces
// a non-empty, correctly-sized buffer with the EFI stub present at the
// expected location, both with the default cluster heuristic and with
// caller-supplied overrides. This sanity check runs without any drive
// access.
func TestBuildStagedImage(t *testing.T) {
	// Minimal PE/COFF stub that's large enough to round-trip through FAT32.
	stub := bytes.Repeat([]byte("MZ stub payload "), 4096) // 64 KiB
	stub[0], stub[1] = 'M', 'Z'

	const sz = int64(16) << 20 // 16 MiB

	// Default heuristic (spc=0).
	img, err := buildStagedImage(sz, "TESTSERIAL000000", stub, 0)
	if err != nil {
		t.Fatalf("buildStagedImage(spc=0): %v", err)
	}
	if int64(len(img)) != sz {
		t.Fatalf("image size = %d, want %d", len(img), sz)
	}

	// "EFI PART" signature must appear at LBA 1 (offset 512).
	gptSig := img[512 : 512+8]
	if string(gptSig) != "EFI PART" {
		t.Fatalf("GPT signature missing at offset 512: %q", gptSig)
	}

	// The stub bytes should appear somewhere in the image (not necessarily
	// contiguously — FAT may fragment them — but for a 64 KiB stub on a
	// fresh FS they will be contiguous starting at the first cluster).
	if !bytes.Contains(img, stub[:1024]) {
		t.Fatalf("first 1 KiB of stub not found in image")
	}

	// Override path: 8, 32, 64 sectors/cluster (4 KiB / 16 KiB / 32 KiB).
	// Verifies the vendored fat32.CreateWithOpts patch produces a usable
	// image at every supported cluster size.
	for _, spc := range []uint8{8, 32, 64} {
		img2, err := buildStagedImage(sz, "TESTSERIAL000000", stub, spc)
		if err != nil {
			t.Fatalf("buildStagedImage(spc=%d): %v", spc, err)
		}
		if int64(len(img2)) != sz {
			t.Errorf("spc=%d: image size %d, want %d", spc, len(img2), sz)
		}
		if string(img2[512:520]) != "EFI PART" {
			t.Errorf("spc=%d: GPT signature missing", spc)
		}
		// Check BPB.SectorsPerCluster — at offset partition_start + 13
		// within the boot sector. partition_start = 1 MiB = 0x100000.
		// Boot sector layout: jump(3) + oem(8) + bpb(...). The bpb starts
		// at offset 11; the SectorsPerCluster field lives at bpb+2 =
		// boot_offset+13.
		got := img2[0x100000+13]
		if got != spc {
			t.Errorf("spc=%d: BPB SectorsPerCluster = %d, want %d", spc, got, spc)
		}
	}
}
