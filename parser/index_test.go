package parser

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/alecthomas/assert"
)

const (
	test_cluster_size = 1024
	test_record_size  = 4096
	test_dir_id       = 5
	test_first_ext_id = 10
	test_first_file   = 100
)

func putAll(buf []byte, values map[int]interface{}) {
	for offset, value := range values {
		w := &bytes.Buffer{}
		binary.Write(w, binary.LittleEndian, value)
		copy(buf[offset:], w.Bytes())
	}
}

func makeTestRecord(id int, attributes ...[]byte) []byte {
	result := make([]byte, test_record_size)
	putAll(result, map[int]interface{}{
		0:  []byte("FILE"),
		20: uint16(56), // Attribute_offset
		22: uint16(3),  // ALLOCATED, DIRECTORY
		24: uint32(test_record_size),
		28: uint32(test_record_size),
		44: uint32(id),
	})
	copy(result[56:], bytes.Join(attributes, nil))
	return result
}

func makeTestResident(attr_type uint32, name string, data []byte) []byte {
	result := make([]byte, 32+(len(data)+7)/8*8)
	putAll(result, map[int]interface{}{
		0:  attr_type,
		4:  uint32(len(result)),
		9:  uint8(len(name)),
		10: uint16(24),
		16: uint32(len(data)),
		20: uint16(32),
		24: utf16Bytes(name),
		32: data,
	})
	return result
}

// One part of the $INDEX_ALLOCATION attribute. Every cluster is a run
// of its own, because the clusters are in reverse order on the disk.
func makeTestIndexPart(vcn_start, vcn_end, total int) []byte {
	runs := []byte{}
	previous := 0
	for vcn := vcn_start; vcn <= vcn_end; vcn++ {
		lcn := total - vcn
		delta := uint16(int16(lcn - previous))
		runs = append(runs, 0x21, 1, byte(delta), byte(delta>>8))
		previous = lcn
	}

	result := make([]byte, 72+(len(runs)+8)/8*8)
	putAll(result, map[int]interface{}{
		0:  uint32(ATTR_TYPE_INDEX_ALLOCATION),
		4:  uint32(len(result)),
		8:  uint8(1), // Non resident
		9:  uint8(4),
		10: uint16(64),
		16: uint64(vcn_start),
		24: uint64(vcn_end),
		32: uint16(72),
		64: utf16Bytes("$I30"),
		72: runs,
	})

	// Only the first part has the size of the stream.
	if vcn_start == 0 {
		size := uint64(total * test_cluster_size)
		putAll(result, map[int]interface{}{40: size, 48: size, 56: size})
	}
	return result
}

// An index block with one file name.
func makeTestIndexBlock(id int, name string) []byte {
	result := make([]byte, 0x1000)
	entry_size := (16 + 66 + 2*len(name) + 7) / 8 * 8
	filetime := uint64(132223104000000000) // 2020-01-01
	putAll(result, map[int]interface{}{
		0:       []byte("INDX"),
		24:      uint32(40),                   // Offset_to_index_entry
		28:      uint32(40 + entry_size + 16), // Offset_to_end_index_entry
		32:      uint32(0x1000 - 24),
		64:      uint64(id),
		72:      uint16(entry_size),
		80 + 8:  []uint64{filetime, filetime, filetime, filetime},
		80 + 64: uint8(len(name)),
		80 + 65: uint8(1), // Win32
		80 + 66: utf16Bytes(name),
	})
	return result
}

func utf16Bytes(name string) []byte {
	result := []byte{}
	for _, c := range []byte(name) {
		result = append(result, c, 0)
	}
	return result
}

// Build a folder with one file name in each index block. The
// $INDEX_ALLOCATION attribute is split into parts of part_size clusters,
// so an index block of 4 clusters can start in one part and end in
// another.
func makeSplitFolder(files, part_size int) (*NTFSContext, int) {
	index := []byte{}
	mft := make([]byte, (test_first_file+files)*test_record_size)
	add_record := func(id int, attributes ...[]byte) {
		copy(mft[id*test_record_size:], makeTestRecord(id, attributes...))
	}

	for i := 0; i < files; i++ {
		index = append(index, makeTestIndexBlock(
			test_first_file+i, fmt.Sprintf("file %d", i))...)
		add_record(test_first_file + i)
	}

	// Cluster 0 of the disk is not used.
	total := len(index) / test_cluster_size
	disk := make([]byte, (total+1)*test_cluster_size)
	for vcn := 0; vcn < total; vcn++ {
		copy(disk[(total-vcn)*test_cluster_size:],
			index[vcn*test_cluster_size:(vcn+1)*test_cluster_size])
	}

	// Each part is in an MFT entry of its own.
	parts := 0
	attribute_list := []byte{}
	for vcn := 0; vcn < total; vcn += part_size {
		vcn_end := vcn + part_size - 1
		if vcn_end >= total {
			vcn_end = total - 1
		}

		id := test_first_ext_id + parts
		add_record(id, makeTestIndexPart(vcn, vcn_end, total))

		entry := make([]byte, 40)
		putAll(entry, map[int]interface{}{
			0:  uint32(ATTR_TYPE_INDEX_ALLOCATION),
			4:  uint16(len(entry)),
			6:  uint8(4),
			7:  uint8(26),
			8:  uint64(vcn),
			16: uint64(id),
			26: utf16Bytes("$I30"),
		})
		attribute_list = append(attribute_list, entry...)
		parts++
	}

	index_root := make([]byte, 48)
	putAll(index_root, map[int]interface{}{
		16: []uint32{16, 32, 32},
	})
	add_record(test_dir_id,
		makeTestResident(ATTR_TYPE_ATTRIBUTE_LIST, "", attribute_list),
		makeTestResident(ATTR_TYPE_INDEX_ROOT, "$I30", index_root))

	ntfs := newNTFSContext(bytes.NewReader(disk), "test")
	ntfs.MFTReader = bytes.NewReader(mft)
	ntfs.ClusterSize = test_cluster_size
	ntfs.RecordSize = test_record_size

	return ntfs, parts
}

// The $INDEX_ALLOCATION attribute of a large and fragmented folder is
// split into several VCN attributes. Every file must still be found.
func TestSplitIndexAllocation(t *testing.T) {
	for _, test_case := range []struct {
		files, part_size, parts int
	}{
		{1, 5, 1}, {4, 5, 4}, {40, 5, 32}, {4, 1, 16},
	} {
		ntfs, parts := makeSplitFolder(
			test_case.files, test_case.part_size)
		assert.Equal(t, test_case.parts, parts)

		dir, err := ntfs.GetMFT(test_dir_id)
		assert.NoError(t, err)

		names := []string{}
		for i := 0; i < test_case.files; i++ {
			name := fmt.Sprintf("file %d", i)
			names = append(names, name)

			mft_entry, err := dir.Open(ntfs, name)
			assert.NoError(t, err, "%v in %v parts", name, parts)
			assert.Equal(t, uint32(test_first_file+i),
				mft_entry.Record_number())
		}

		// Each name is listed once and in the order of the index.
		listed := []string{}
		for _, record := range dir.Dir(ntfs) {
			listed = append(listed, record.File().Name())
		}
		assert.Equal(t, names, listed)

		listed = []string{}
		for _, info := range ExtractI30List(ntfs, dir) {
			if !info.IsSlack {
				listed = append(listed, info.Name)
			}
		}
		assert.Equal(t, names, listed)
	}
}

// The next part of a stream has the same type and name, and starts
// after the previous one.
func TestFindNextVCN(t *testing.T) {
	part := func(attr_type, start, end uint64) *attrInfo {
		return &attrInfo{attr_type: attr_type, vcn_start: start, vcn_end: end}
	}
	first := part(ATTR_TYPE_DATA, 0, 9)
	single := part(ATTR_TYPE_DATA, 10, 10)
	last := part(ATTR_TYPE_DATA, 11, 20)
	empty := part(ATTR_TYPE_DATA, 0, 0xffffffffffffffff)
	attributes := []*attrInfo{
		part(ATTR_TYPE_INDEX_ALLOCATION, 10, 12), first, single, last, empty}

	next, err := findNextVCN(attributes, first)
	assert.NoError(t, err)
	assert.True(t, next == single)

	next, err = findNextVCN(attributes, single)
	assert.NoError(t, err)
	assert.True(t, next == last)

	for _, attr := range []*attrInfo{last, empty} {
		_, err = findNextVCN(attributes, attr)
		assert.Error(t, err)
	}
}
