package controllers

import (
	"encoding/binary"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
)

// readISO9660 parses the root directory of an ISO9660 image written by
// writeISO9660, following the ISO9660 on-disk layout.
func readISO9660(t *testing.T, img []byte) map[string][]byte {
	t.Helper()
	g := NewWithT(t)
	const ss = 2048

	g.Expect(len(img) % ss).To(Equal(0))
	g.Expect(img[16*ss]).To(Equal(byte(1)), "primary volume descriptor type")
	g.Expect(string(img[16*ss+1 : 16*ss+6])).To(Equal("CD001"))
	g.Expect(strings.TrimSpace(string(img[16*ss+40:16*ss+72]))).To(Equal("cidata"), "volume label")
	g.Expect(binary.LittleEndian.Uint32(img[16*ss+80:])).To(Equal(uint32(len(img)/ss)), "volume space size")
	g.Expect(binary.BigEndian.Uint32(img[16*ss+84:])).To(Equal(uint32(len(img)/ss)), "volume space size (big endian)")
	g.Expect(img[17*ss]).To(Equal(byte(255)), "volume descriptor set terminator")

	files := map[string][]byte{}
	dir := img[18*ss : 19*ss]
	for off := 0; off < ss && dir[off] != 0; {
		recLen := int(dir[off])
		flags := dir[off+25]
		idLen := int(dir[off+32])
		id := string(dir[off+33 : off+33+idLen])
		if flags&2 == 0 {
			loc := int(binary.LittleEndian.Uint32(dir[off+2:]))
			size := int(binary.LittleEndian.Uint32(dir[off+10:]))
			g.Expect(binary.BigEndian.Uint32(dir[off+6:])).To(Equal(uint32(loc)), "location (big endian) of %s", id)
			g.Expect(binary.BigEndian.Uint32(dir[off+14:])).To(Equal(uint32(size)), "length (big endian) of %s", id)
			g.Expect(len(img)).To(BeNumerically(">=", loc*ss+size))
			files[id] = img[loc*ss : loc*ss+size]
		}
		off += recLen
	}
	return files
}

func TestWriteISO9660(t *testing.T) {
	g := NewWithT(t)
	files := testCloudInitFiles()

	size, err := writeISO9660(nil, files, 0)
	g.Expect(err).NotTo(HaveOccurred())

	fh := &memWriterAt{}
	written, err := writeISO9660(fh, files, 0)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(written).To(Equal(size), "size query must match the real size")
	g.Expect(fh.buf).To(HaveLen(size))

	got := readISO9660(t, fh.buf)
	g.Expect(got).To(HaveLen(len(files)))
	for name, contents := range filesByName(files) {
		// Files carry the ISO9660 version suffix, which cloud-init's NoCloud datasource ignores
		g.Expect(got).To(HaveKey(name + ";1"))
		g.Expect(got[name+";1"]).To(Equal(contents), name)
	}
}

func TestWriteISO9660EmptyFile(t *testing.T) {
	g := NewWithT(t)
	files := []CloudInitFile{
		{Filename: "meta-data", Contents: []byte("instance-id: vm-1\n")},
		{Filename: "user-data", Contents: nil},
	}

	fh := &memWriterAt{}
	size, err := writeISO9660(fh, files, 0)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(fh.buf).To(HaveLen(size))

	got := readISO9660(t, fh.buf)
	g.Expect(got["meta-data;1"]).To(Equal(files[0].Contents))
	g.Expect(got["user-data;1"]).To(BeEmpty())
}

func TestWriteISO9660PropagatesWriteErrors(t *testing.T) {
	_, err := writeISO9660(failingWriterAt{}, testCloudInitFiles(), 0)
	NewWithT(t).Expect(err).To(HaveOccurred())
}

// vfatImage is a minimal FAT12 reader, used to verify images written by writeVFAT.
type vfatImage struct {
	img []byte
}

func (v vfatImage) fatEntry(fat []byte, n int) int {
	off := n * 3 / 2
	val := int(fat[off]) | int(fat[off+1])<<8
	if n%2 == 0 {
		return val & 0xfff
	}
	return val >> 4
}

func vfatShortNameChecksum(name [11]byte) byte {
	sum := byte(0)
	for _, c := range name {
		sum = ((sum & 1) << 7) + (sum >> 1) + c
	}
	return sum
}

// read returns the volume label and all files (by their long file name).
func (v vfatImage) read(t *testing.T) (string, map[string][]byte) {
	t.Helper()
	g := NewWithT(t)
	img := v.img

	bytesPerSector := int(binary.LittleEndian.Uint16(img[11:]))
	sectorsPerCluster := int(img[13])
	reserved := int(binary.LittleEndian.Uint16(img[14:]))
	numFATs := int(img[16])
	rootEntries := int(binary.LittleEndian.Uint16(img[17:]))
	totalSectors := int(binary.LittleEndian.Uint16(img[19:]))
	fatSectors := int(binary.LittleEndian.Uint16(img[22:]))

	g.Expect(bytesPerSector).To(Equal(512))
	g.Expect(sectorsPerCluster).To(Equal(1))
	g.Expect(numFATs).To(Equal(1))
	g.Expect(string(img[54:62])).To(Equal("FAT12   "))
	g.Expect(len(img)).To(Equal(totalSectors * bytesPerSector))
	g.Expect(strings.TrimSpace(string(img[43:54]))).To(Equal("cidata"), "boot sector volume label")

	fat := img[reserved*bytesPerSector : (reserved+fatSectors)*bytesPerSector]
	g.Expect(v.fatEntry(fat, 0)).To(Equal(0xff8), "FAT media descriptor entry")
	g.Expect(v.fatEntry(fat, 1)).To(Equal(0xfff), "FAT reserved entry")

	rootStart := (reserved + numFATs*fatSectors) * bytesPerSector
	dataStart := rootStart + rootEntries*32

	label := ""
	files := map[string][]byte{}
	var lfn [][]byte
	for off := rootStart; off < dataStart && img[off] != 0; off += 32 {
		entry := img[off : off+32]
		switch attr := entry[11]; {
		case attr == 0x0f:
			lfn = append(lfn, entry)
		case attr&0x08 != 0:
			label = strings.TrimSpace(string(entry[:11]))
		default:
			var short [11]byte
			copy(short[:], entry[:11])
			// Long name entries are stored last-part-first, so assemble them in reverse
			name := ""
			for i := len(lfn) - 1; i >= 0; i-- {
				g.Expect(lfn[i][13]).To(Equal(vfatShortNameChecksum(short)), "long name checksum")
				for _, pos := range []int{1, 3, 5, 7, 9, 14, 16, 18, 20, 22, 24, 28, 30} {
					ch := binary.LittleEndian.Uint16(lfn[i][pos:])
					if ch == 0 {
						break
					}
					name += string(rune(ch))
				}
			}
			lfn = nil

			cluster := int(binary.LittleEndian.Uint16(entry[26:]))
			size := int(binary.LittleEndian.Uint32(entry[28:]))
			var data []byte
			for ; cluster >= 2 && cluster < 0xff8; cluster = v.fatEntry(fat, cluster) {
				start := dataStart + (cluster-2)*bytesPerSector
				data = append(data, img[start:start+bytesPerSector]...)
			}
			g.Expect(len(data)).To(BeNumerically(">=", size))
			files[name] = data[:size]
		}
	}
	return label, files
}

func TestWriteVFAT(t *testing.T) {
	g := NewWithT(t)
	files := testCloudInitFiles()

	size, err := writeVFAT(nil, files, 0)
	g.Expect(err).NotTo(HaveOccurred())

	fh := &memWriterAt{}
	written, err := writeVFAT(fh, files, 0)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(written).To(Equal(size), "size query must match the real size")
	g.Expect(fh.buf).To(HaveLen(size))

	label, got := vfatImage{fh.buf}.read(t)
	g.Expect(label).To(Equal("CIDATA"))
	g.Expect(got).To(Equal(filesByName(files)))
}

func TestWriteVFATRespectsOffset(t *testing.T) {
	g := NewWithT(t)
	const offset = 4096

	fh := &memWriterAt{}
	size, err := writeVFAT(fh, testCloudInitFiles(), offset)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(fh.buf).To(HaveLen(offset + size))
	g.Expect(fh.buf[:offset]).To(Equal(make([]byte, offset)), "nothing may be written before the offset")

	_, got := vfatImage{fh.buf[offset:]}.read(t)
	g.Expect(got).To(Equal(filesByName(testCloudInitFiles())))
}

func TestWriteVFATExactSectorMultiple(t *testing.T) {
	g := NewWithT(t)
	files := []CloudInitFile{
		{Filename: "meta-data", Contents: make([]byte, 512)},
		{Filename: "user-data", Contents: make([]byte, 1024)},
	}
	for i := range files {
		for j := range files[i].Contents {
			files[i].Contents[j] = byte(i + j)
		}
	}

	fh := &memWriterAt{}
	_, err := writeVFAT(fh, files, 0)
	g.Expect(err).NotTo(HaveOccurred())

	_, got := vfatImage{fh.buf}.read(t)
	g.Expect(got).To(Equal(filesByName(files)))
}

func TestWriteVFATPropagatesWriteErrors(t *testing.T) {
	_, err := writeVFAT(failingWriterAt{}, testCloudInitFiles(), 0)
	NewWithT(t).Expect(err).To(HaveOccurred())
}
