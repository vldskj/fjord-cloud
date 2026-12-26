package imageprobe

import (
	"errors"
	"strings"
	"testing"
)

// What qemu takes for a format of its own is not raw. Its probes look at the first 512 bytes.
func TestReadHeaderRefusesOtherDiskFormats(t *testing.T) {
	for _, start := range []string{
		"version=1\n", "version=3\r\n", "# any\nversion=1\n", "#\n#\n  \n \r\n# x\nversion=2\n", "\nversion=1\n",
		"COWD", "QED\x00", "WithoutFreeSpace", "WithouFreSpacExt", "Bochs Virtual HD Image", "LUKS\xba\xbe", "#!/bin/sh\n#V2.0 Format\n",
	} {
		header := append([]byte(start), make([]byte, HeaderLen-len(start))...)
		if _, err := ReadHeader(header, 1<<20); !errors.Is(err, ErrUploadFormat) {
			t.Errorf("%q: %v", start, err)
		}
	}
	for _, start := range []string{"", "# a script\necho version=1\n", "   ", "#" + strings.Repeat("x", HeaderLen-1), "\xeb\x63\x90"} {
		header := append([]byte(start), make([]byte, HeaderLen-len(start))...)
		if size, err := ReadHeader(header, 1<<20); err != nil || size != 1<<20 {
			t.Errorf("%q: %d, %v", start, size, err)
		}
	}
}
