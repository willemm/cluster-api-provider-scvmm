package controllers

import (
	"encoding/binary"
	"hash/crc32"
	"testing"

	"github.com/google/uuid"
	. "github.com/onsi/gomega"
)

func TestWriteVHDFooter(t *testing.T) {
	g := NewWithT(t)
	files := testCloudInitFiles()

	fsSize, err := writeISO9660(nil, files, 0)
	g.Expect(err).NotTo(HaveOccurred())

	fh := &memWriterAt{}
	g.Expect(writeVHD(fh, writeISO9660, files)).To(Succeed())

	// A fixed VHD is the raw filesystem followed by a 512 byte footer
	g.Expect(fh.buf).To(HaveLen(fsSize + 512))
	footer := fh.buf[fsSize:]

	g.Expect(string(footer[0:8])).To(Equal("conectix"))
	g.Expect(binary.BigEndian.Uint32(footer[12:])).To(Equal(uint32(0x00010000)), "file format version")
	g.Expect(binary.BigEndian.Uint64(footer[16:])).To(Equal(^uint64(0)), "data offset of a fixed disk")
	g.Expect(binary.BigEndian.Uint64(footer[40:])).To(Equal(uint64(fsSize)), "original size")
	g.Expect(binary.BigEndian.Uint64(footer[48:])).To(Equal(uint64(fsSize)), "current size")
	g.Expect(binary.BigEndian.Uint32(footer[60:])).To(Equal(uint32(2)), "disk type (fixed)")

	// Checksum is the one's complement of the sum of all footer bytes, excluding the checksum field
	sum := uint32(0)
	for i, b := range footer {
		if i < 64 || i >= 68 {
			sum += uint32(b)
		}
	}
	g.Expect(binary.BigEndian.Uint32(footer[64:])).To(Equal(^sum), "footer checksum")

	// The filesystem itself must be intact at the start of the disk
	g.Expect(readISO9660(t, fh.buf[:fsSize])).To(HaveKey("user-data;1"))
}

func TestWriteVHDPropagatesFilesystemErrors(t *testing.T) {
	g := NewWithT(t)
	g.Expect(writeVHD(failingWriterAt{}, writeISO9660, testCloudInitFiles())).NotTo(Succeed())
}

// checkVHDXCRC verifies that the CRC32C stored at offset+4 matches the
// checksum of length bytes starting at offset, computed with that field zeroed.
func checkVHDXCRC(g *WithT, img []byte, offset, length int) {
	region := append([]byte(nil), img[offset:offset+length]...)
	stored := binary.LittleEndian.Uint32(region[4:])
	binary.LittleEndian.PutUint32(region[4:], 0)
	g.Expect(crc32.Checksum(region, crc32.MakeTable(crc32.Castagnoli))).To(Equal(stored), "crc at offset %d", offset)
}

func TestWriteVHDXStructure(t *testing.T) {
	g := NewWithT(t)
	files := testCloudInitFiles()

	fsSize, err := writeVFAT(nil, files, 0)
	g.Expect(err).NotTo(HaveOccurred())

	fh := &memWriterAt{}
	g.Expect(writeVHDX(fh, writeVFAT, files)).To(Succeed())
	img := fh.buf

	g.Expect(string(img[0:8])).To(Equal("vhdxfile"))

	// Two headers with increasing sequence numbers and valid checksums
	for i, off := range []int{64 * 1024, 128 * 1024} {
		g.Expect(string(img[off : off+4])).To(Equal("head"))
		g.Expect(binary.LittleEndian.Uint64(img[off+8:])).To(Equal(uint64(i + 1)))
		g.Expect(binary.LittleEndian.Uint16(img[off+66:])).To(Equal(uint16(1)), "version")
		checkVHDXCRC(g, img, off, 4096)
	}

	// Two region tables, pointing at the BAT (2MB) and metadata (3MB) regions
	for _, off := range []int{192 * 1024, 256 * 1024} {
		g.Expect(string(img[off : off+4])).To(Equal("regi"))
		g.Expect(binary.LittleEndian.Uint32(img[off+8:])).To(Equal(uint32(2)), "entry count")
		checkVHDXCRC(g, img, off, 64*1024)
		batGUID, err := uuid.FromBytes(img[off+16 : off+32])
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(batGUID).To(Equal(GuidBAT))
		g.Expect(binary.LittleEndian.Uint64(img[off+32:])).To(Equal(uint64(2 * 1024 * 1024)))
		mdGUID, err := uuid.FromBytes(img[off+48 : off+64])
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(mdGUID).To(Equal(GuidMetadata))
		g.Expect(binary.LittleEndian.Uint64(img[off+64:])).To(Equal(uint64(3 * 1024 * 1024)))
	}

	// Metadata table and items; disk size is the filesystem size rounded up to a sector
	const md = 3 * 1024 * 1024
	g.Expect(string(img[md : md+8])).To(Equal("metadata"))
	g.Expect(binary.LittleEndian.Uint16(img[md+10:])).To(Equal(uint16(5)), "metadata entry count")
	g.Expect(binary.LittleEndian.Uint32(img[md+64*1024:])).To(Equal(uint32(blockSize)), "block size")
	g.Expect(binary.LittleEndian.Uint64(img[md+64*1024+8:])).To(Equal(uint64(fsSize)), "virtual disk size")
	g.Expect(binary.LittleEndian.Uint32(img[md+64*1024+32:])).To(Equal(uint32(512)), "logical sector size")

	// Block allocation table: the first payload block lives at 4MB and is present
	const bat = 2 * 1024 * 1024
	g.Expect(binary.LittleEndian.Uint64(img[bat:])).To(Equal(uint64(6) | uint64(filesystemStartMB)<<20))

	// The filesystem is embedded at the payload offset
	g.Expect(len(img)).To(BeNumerically(">=", filesystemStart+fsSize))
	label, got := vfatImage{img[filesystemStart : filesystemStart+fsSize]}.read(t)
	g.Expect(label).To(Equal("CIDATA"))
	g.Expect(got).To(Equal(filesByName(files)))
}

func TestWriteVHDXWithISOFilesystem(t *testing.T) {
	g := NewWithT(t)
	files := testCloudInitFiles()

	fsSize, err := writeISO9660(nil, files, 0)
	g.Expect(err).NotTo(HaveOccurred())

	fh := &memWriterAt{}
	g.Expect(writeVHDX(fh, writeISO9660, files)).To(Succeed())
	g.Expect(readISO9660(t, fh.buf[filesystemStart:filesystemStart+fsSize])).To(HaveKey("meta-data;1"))
}

func TestWriteVHDXPropagatesWriteErrors(t *testing.T) {
	g := NewWithT(t)
	g.Expect(writeVHDX(failingWriterAt{}, writeVFAT, testCloudInitFiles())).NotTo(Succeed())
}
