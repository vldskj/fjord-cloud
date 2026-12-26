package imageprobe

import (
	"bytes"
	"encoding/binary"
	"errors"
)

// HeaderLen is how many leading bytes of a file ReadHeader looks at: enough for a qcow2 version 3 header's
// feature bits and for the magic of a VDI image at 0x40.
const HeaderLen = 512

// ErrUploadFormat is returned for a file, uploaded or at a URL, whose disk size is not known before it is converted
// (compressed files and the other disk formats qemu knows), and for a qcow2 that reads other files: a backing file
// or an external data file would be opened inside the importer.
var ErrUploadFormat = errors.New("only qcow2, raw and iso files are taken")

// Magic numbers at offset 0 of the files ReadHeader refuses.
var unsizedMagics = [][]byte{
	{0x1f, 0x8b},                      // gzip
	{0xfd, '7', 'z', 'X', 'Z', 0x00},  // xz
	{0x28, 0xb5, 0x2f, 0xfd},          // zstd
	[]byte("BZh"),                     // bzip2
	[]byte("KDMV"),                    // vmdk sparse extent
	[]byte("COWD"),                    // vmdk, older
	[]byte("# Disk DescriptorFile"),   // vmdk descriptor, which names its extent files
	[]byte("vhdxfile"),                // vhdx
	[]byte("conectix"),                // vhd (dynamic disks keep a copy of the footer at the start)
	[]byte("QED\x00"),                 // qed
	[]byte("WithoutFreeSpace"),        // parallels
	[]byte("WithouFreSpacExt"),        // parallels
	[]byte("Bochs Virtual HD Image"),  // bochs
	[]byte("LUKS\xba\xbe"),            // luks
	[]byte("#!/bin/sh\n#V2.0 Format"), // cloop
}

// vdiMagic is the VDI image signature at offset 0x40.
var vdiMagic = []byte{0x7f, 0x10, 0xda, 0xbe}

// ReadHeader returns the virtual disk size of an uploaded file from its first bytes: the size in a qcow2
// header, or the file's own size for raw disks and ISO images.
func ReadHeader(header []byte, fileBytes int64) (int64, error) {
	if len(header) >= 4 && bytes.Equal(header[:4], qcow2Magic) {
		return checkedQCOW2Size(header)
	}
	for _, magic := range unsizedMagics {
		if bytes.HasPrefix(header, magic) {
			return 0, ErrUploadFormat
		}
	}
	if len(header) >= 0x44 && bytes.Equal(header[0x40:0x44], vdiMagic) {
		return 0, ErrUploadFormat
	}
	if isVMDKDescriptor(header) {
		return 0, ErrUploadFormat
	}
	return fileBytes, nil
}

// isVMDKDescriptor says whether a file starts as qemu's vmdk_probe wants a descriptor to: with its version, after
// nothing but comments and blank lines.
func isVMDKDescriptor(header []byte) bool {
	for {
		header = bytes.TrimLeft(header, " \t\r\n")
		if !bytes.HasPrefix(header, []byte("#")) {
			return bytes.HasPrefix(header, []byte("version="))
		}
		_, header, _ = bytes.Cut(header, []byte("\n"))
	}
}

// checkedQCOW2Size reads the virtual size of a qcow2 header that reads no other file.
func checkedQCOW2Size(header []byte) (int64, error) {
	size, ok := qcow2Size(header)
	if !ok || qcow2ReadsOtherFiles(header) {
		return 0, ErrUploadFormat
	}
	return size, nil
}

// qcow2ReadsOtherFiles says whether a qcow2 names a backing file or an external data file, or is cut off before it
// could say so.
func qcow2ReadsOtherFiles(header []byte) bool {
	if len(header) < qcow2HeaderLen || !bytes.Equal(header[:4], qcow2Magic) {
		return false
	}
	if binary.BigEndian.Uint64(header[8:16]) != 0 {
		return true
	}
	// Version 3 headers carry incompatible feature bits at 72; bit 2 is an external data file.
	const externalDataFile = 1 << 2
	return binary.BigEndian.Uint32(header[4:8]) >= 3 &&
		(len(header) < 80 || binary.BigEndian.Uint64(header[72:80])&externalDataFile != 0)
}

// qcow2Size reads the virtual size of a qcow2 header: magic "QFI\xfb" at offset 0, big-endian size at 24.
func qcow2Size(header []byte) (int64, bool) {
	if len(header) < qcow2HeaderLen || !bytes.Equal(header[:4], qcow2Magic) {
		return 0, false
	}
	size := binary.BigEndian.Uint64(header[24:32])
	if size == 0 || size > 1<<50 {
		return 0, false
	}
	return int64(size), true
}
