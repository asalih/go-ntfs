package parser

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math/rand"
	"testing"

	"github.com/alecthomas/assert"
)

const (
	compressed_cluster_size = 512
	compressed_unit_size    = 16 // In clusters
	compressed_unit_bytes   = compressed_unit_size * compressed_cluster_size
)

// Builds a compressed file on a small disk. Neighboring runs are merged
// in the same way as they are merged in a real runlist.
type compressedFile struct {
	disk    []byte
	content []byte
	runs    []*Run
	last    int64 // End of the last run on the disk (0 for a hole).
	lcn     int64
	rand    *rand.Rand
}

func newCompressedFile() *compressedFile {
	return &compressedFile{
		// The first cluster is not used, so no run starts at 0.
		disk: make([]byte, compressed_cluster_size),
		rand: rand.New(rand.NewSource(1)),
	}
}

func (self *compressedFile) random(length int) []byte {
	result := make([]byte, length)
	self.rand.Read(result)
	return result
}

// Store the data in pieces of so many clusters. There is a gap on the
// disk before each piece but the first.
func (self *compressedFile) store(data []byte, pieces ...int) {
	for idx, length := range append(pieces, 0) {
		size := length * compressed_cluster_size
		if idx == len(pieces) {
			size = len(data)
		}
		if size == 0 {
			break
		}

		if idx > 0 {
			self.disk = append(self.disk, self.random(compressed_cluster_size)...)
		}

		start := int64(len(self.disk) / compressed_cluster_size)
		self.disk = append(self.disk, data[:size]...)
		clusters := int64(size / compressed_cluster_size)
		data = data[size:]

		if self.last == start {
			self.runs[len(self.runs)-1].Length += clusters
		} else {
			self.runs = append(self.runs, &Run{
				Offset:            start,
				RelativeUrnOffset: start - self.lcn,
				Length:            clusters,
			})
			self.lcn = start
		}
		self.last = start + clusters
	}
}

func (self *compressedFile) addHole(clusters int64) {
	if len(self.runs) > 0 && self.last == 0 {
		self.runs[len(self.runs)-1].Length += clusters
		return
	}
	self.runs = append(self.runs, &Run{Offset: self.lcn, Length: clusters})
	self.last = 0
}

// A unit without any data.
func (self *compressedFile) hole() *compressedFile {
	self.content = append(self.content, make([]byte, compressed_unit_bytes)...)
	self.addHole(compressed_unit_size)
	return self
}

// A unit which can not be compressed is stored as it is.
func (self *compressedFile) stored(pieces ...int) *compressedFile {
	data := self.random(compressed_unit_bytes)
	self.content = append(self.content, data...)
	self.store(data, pieces...)
	return self
}

// A compressed unit has 9 clusters of data: The first chunk is stored
// and the second one is a repeated pattern.
func (self *compressedFile) compressed(pieces ...int) *compressedFile {
	first, pattern := self.random(LZNT1_CHUNK_SIZE), self.random(16)
	self.content = append(self.content, first...)
	self.content = append(self.content,
		bytes.Repeat(pattern, LZNT1_CHUNK_SIZE/len(pattern))...)

	data := make([]byte, 9*compressed_cluster_size)
	copy(data, append(storedChunk(first), patternChunk(pattern)...))
	self.store(data, pieces...)
	self.addHole(compressed_unit_size - 9)
	return self
}

func storedChunk(data []byte) []byte {
	return append([]byte{0xff, 0x3f}, data...)
}

// 16 literals and a back reference for the rest of the chunk.
func patternChunk(pattern []byte) []byte {
	length := uint16(LZNT1_CHUNK_SIZE - len(pattern) - 3)
	result := append([]byte{0x14, 0xb0, 0}, pattern[:8]...)
	result = append(append(result, 0), pattern[8:]...)
	return append(result, 1, byte(length), byte(length>>8)|0xf0)
}

// Open the runs through real attributes, so reading takes the same path
// as for a file. Each attribute has so many of the runs.
func (self *compressedFile) open(
	size, initialized_size int64, split ...int) io.ReaderAt {

	ntfs := newNTFSContext(bytes.NewReader(self.disk), "Test")
	ntfs.ClusterSize = compressed_cluster_size

	attributes := []*NTFS_ATTRIBUTE{}
	vcn := int64(0)
	runs := self.runs

	for _, count := range append(split, len(runs)) {
		if count > len(runs) {
			count = len(runs)
		}

		buf := make([]byte, 64)
		lcn, start := int64(0), vcn
		for _, run := range runs[:count] {
			item := make([]byte, 7)
			binary.LittleEndian.PutUint16(item[1:], uint16(run.Length))
			if run.RelativeUrnOffset == 0 {
				item[0] = 0x02
				item = item[:3]
			} else {
				item[0] = 0x42
				binary.LittleEndian.PutUint32(
					item[3:], uint32(run.Offset-lcn))
				lcn = run.Offset
			}
			buf = append(buf, item...)
			vcn += run.Length
		}
		buf = append(buf, 0)
		runs = runs[count:]

		binary.LittleEndian.PutUint32(buf[0:], ATTR_TYPE_DATA)
		binary.LittleEndian.PutUint32(buf[4:], uint32(len(buf)))
		buf[8] = 1                                 // Not resident
		binary.LittleEndian.PutUint16(buf[12:], 1) // Compressed
		binary.LittleEndian.PutUint64(buf[16:], uint64(start))
		binary.LittleEndian.PutUint64(buf[24:], uint64(vcn-1))
		binary.LittleEndian.PutUint16(buf[32:], 64)
		if len(attributes) == 0 {
			binary.LittleEndian.PutUint16(buf[34:], 4)
			binary.LittleEndian.PutUint64(buf[48:], uint64(size))
			binary.LittleEndian.PutUint64(buf[56:], uint64(initialized_size))
		}
		attributes = append(attributes, NewNTFS_ATTRIBUTE(
			bytes.NewReader(buf), 0, ntfs.Profile))
	}

	return &RangeReader{runs: joinAllVCNs(ntfs, attributes)}
}

// Read the file from start to end like a consumer does.
func readAll(reader io.ReaderAt, step int) ([]byte, error) {
	result := []byte{}
	buf := make([]byte, step)
	for {
		n, err := reader.ReadAt(buf, int64(len(result)))
		result = append(result, buf[:n]...)
		if err == io.EOF || (err == nil && n == 0) {
			return result, nil
		}
		if err != nil {
			return result, err
		}
	}
}

func checkContent(t *testing.T, reader io.ReaderAt, expected []byte) {
	for _, step := range []int{1 << 20, compressed_unit_bytes, 777} {
		data, err := readAll(reader, step)
		assert.NoError(t, err)
		assert.Equal(t, len(expected), len(data))
		assert.True(t, bytes.Equal(expected, data), "Wrong content")
	}

	random := rand.New(rand.NewSource(1))
	for i := 0; i < 200; i++ {
		offset := random.Intn(len(expected))
		buf := make([]byte, 1+random.Intn(2*compressed_unit_bytes))
		end := offset + len(buf)
		if end > len(expected) {
			end = len(expected)
		}

		n, err := reader.ReadAt(buf, int64(offset))
		assert.NoError(t, err)
		assert.True(t, bytes.Equal(expected[offset:end], buf[:n]),
			fmt.Sprintf("ReadAt %d bytes at %d", len(buf), offset))
	}
}

var compressedLayouts = []struct {
	name  string
	build func(file *compressedFile)
}{
	{"no holes", func(f *compressedFile) {
		f.compressed().stored().compressed().compressed().stored()
	}},
	{"hole at the start", func(f *compressedFile) {
		f.hole().hole().compressed().stored()
	}},
	{"hole after a compressed unit", func(f *compressedFile) {
		f.compressed().hole().compressed()
	}},
	{"large hole after a compressed unit", func(f *compressedFile) {
		f.stored().compressed().hole().hole().hole().stored().compressed()
	}},
	{"hole after a stored unit", func(f *compressedFile) {
		f.compressed().stored().hole().compressed()
	}},
	{"hole at the end", func(f *compressedFile) {
		f.compressed().hole().hole()
	}},
	{"only a hole", func(f *compressedFile) {
		f.hole().hole()
	}},
	{"fragmented compressed unit", func(f *compressedFile) {
		f.compressed(2, 3).compressed(8).hole().compressed(1, 1, 1)
	}},
	{"fragmented stored unit", func(f *compressedFile) {
		f.stored(5).compressed().stored(1, 7).hole().stored(8)
	}},
	{"run over the end of a unit", func(f *compressedFile) {
		f.stored(5).stored(3).compressed(4).hole().stored(15).compressed()
	}},
}

func TestCompressedFile(t *testing.T) {
	for _, layout := range compressedLayouts {
		t.Run(layout.name, func(t *testing.T) {
			file := newCompressedFile()
			layout.build(file)
			size := len(file.content)

			// The file ends with the last unit or inside of it.
			for _, size := range []int{size, size - 1, size - 5001} {
				expected := file.content[:size]
				checkContent(t, file.open(
					int64(size), int64(size)), expected)

				// The attribute is split at each possible place.
				for i := 1; i < len(file.runs); i++ {
					checkContent(t, file.open(
						int64(size), int64(size), i), expected)
				}
			}
		})
	}
}

// Data after the initialized size reads as zeros, also when there is
// something else on the disk.
func TestCompressedFileInitializedSize(t *testing.T) {
	file := newCompressedFile().
		compressed().hole().stored(3).compressed(2)
	size := len(file.content)

	for _, initialized_size := range []int{1, 5000, compressed_unit_bytes,
		compressed_unit_bytes + 1, 2*compressed_unit_bytes + 7,
		3*compressed_unit_bytes + 5000, size - 1} {
		expected := make([]byte, size)
		copy(expected, file.content[:initialized_size])
		checkContent(t, file.open(
			int64(size), int64(initialized_size)), expected)
	}
}

// All the data of a compressed unit must be reported as data, also when
// the unit is stored in more than one run.
func TestCompressedFileRanges(t *testing.T) {
	file := newCompressedFile().
		compressed().hole().compressed(2, 3).stored(4)
	size := int64(len(file.content))

	for _, rng := range file.open(size, size).(RangeReaderAt).Ranges() {
		data := file.content[rng.Offset : rng.Offset+rng.Length]
		assert.Equal(t, rng.IsSparse,
			bytes.Equal(data, make([]byte, len(data))))
	}
}

// The rest of a unit after the end marker reads as zeros, as with the
// NTFS drivers of Linux.
func TestCompressedFileEndMarker(t *testing.T) {
	for _, chunks := range []int{0, 1} {
		file := newCompressedFile().compressed().stored()
		copy(file.disk[compressed_cluster_size+
			chunks*(2+LZNT1_CHUNK_SIZE):], []byte{0, 0})

		size := len(file.content)
		expected := append([]byte{}, file.content...)
		copy(expected[chunks*LZNT1_CHUNK_SIZE:],
			make([]byte, compressed_unit_bytes-chunks*LZNT1_CHUNK_SIZE))
		checkContent(t, file.open(int64(size), int64(size)), expected)
	}
}

// A damaged file must not look like a shorter one.
func TestCompressedFileDamaged(t *testing.T) {
	second_chunk := compressed_cluster_size + 2 + LZNT1_CHUNK_SIZE

	for _, testcase := range []struct {
		name   string
		damage func(file *compressedFile)
	}{
		{"back reference before the chunk", func(f *compressedFile) {
			copy(f.disk[second_chunk+2:], []byte{1, 0xff, 0xff})
		}},
		{"back reference is too long", func(f *compressedFile) {
			f.disk[second_chunk+2+18+1]++
		}},
		{"runlist ends too early", func(f *compressedFile) {
			f.runs = f.runs[:len(f.runs)-1]
		}},
		{"runlist ends inside a unit", func(f *compressedFile) {
			f.runs = f.runs[:1]
		}},
		{"no runs", func(f *compressedFile) {
			f.runs = nil
		}},
		{"disk is too short", func(f *compressedFile) {
			f.disk = f.disk[:second_chunk]
		}},
	} {
		t.Run(testcase.name, func(t *testing.T) {
			file := newCompressedFile().compressed().stored()
			expected := file.content
			size := int64(len(expected))
			testcase.damage(file)

			for _, step := range []int{1 << 20, 777} {
				data, err := readAll(file.open(size, size), step)
				assert.Error(t, err)
				assert.True(t, bytes.HasPrefix(expected, data))
			}
		})
	}
}

// Random damage must not cause a panic, an endless loop or data which is
// too short without an error.
func TestCompressedFileRandomDamage(t *testing.T) {
	random := rand.New(rand.NewSource(1))

	for i := 0; i < 3000; i++ {
		file := newCompressedFile().compressed(2, 3).hole().compressed()
		size := int64(len(file.content))

		for j := 0; j <= random.Intn(4); j++ {
			offset := random.Intn(len(file.disk))
			if random.Intn(2) == 0 {
				offset = compressed_cluster_size + random.Intn(4)
			}
			file.disk[offset] = byte(random.Intn(256))
		}

		data, err := readAll(file.open(size, size), 5000)
		if err == nil {
			assert.Equal(t, int(size), len(data))
		}
	}
}

func TestCompressedRunsDamaged(t *testing.T) {
	disk := &NullReader{}

	for _, unit := range []int64{0, -1, 1, 16, 1 << 40, -1 << 63} {
		for _, length := range []int64{-1, -1 << 63, 1 << 62} {
			runs := []*Run{
				{Offset: 10, RelativeUrnOffset: 10, Length: 9},
				{Offset: 10, Length: length},
				{Offset: 20, RelativeUrnOffset: 10, Length: length},
				{Offset: 30, RelativeUrnOffset: 10, Length: 3},
			}
			reader := NewCompressedRangeReader(
				runs, compressed_cluster_size, disk, unit)
			buf := make([]byte, 100)
			reader.ReadAt(buf, 0)
			reader.ReadAt(buf, 9*compressed_cluster_size)
		}
	}
}

func TestLZNT1Damaged(t *testing.T) {
	pattern := []byte("0123456789abcdef")
	chunk := patternChunk(pattern)
	expected := bytes.Repeat(pattern, LZNT1_CHUNK_SIZE/len(pattern))

	data, err := LZNT1Decompress(chunk)
	assert.NoError(t, err)
	assert.Equal(t, expected, data)

	// The input ends inside of the chunk.
	for i := 2; i < len(chunk); i++ {
		_, err := LZNT1Decompress(chunk[:i:i])
		assert.Error(t, err)
	}

	// A back reference is cut by the end of the chunk.
	_, err = LZNT1Decompress([]byte{0x01, 0xb0, 1, 0})
	assert.Error(t, err)

	// A short chunk is padded when there is a chunk after it.
	data, err = LZNT1Decompress(append(
		[]byte{0x02, 0xb0, 0, 'a', 'b'}, chunk...))
	assert.NoError(t, err)
	assert.Equal(t, 2*LZNT1_CHUNK_SIZE, len(data))
	assert.True(t, bytes.Equal(expected, data[LZNT1_CHUNK_SIZE:]))
}
