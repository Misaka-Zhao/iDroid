// SPDX-License-Identifier: GPL-3.0-or-later

package main

// Read-only subset of HFS+ and HFSX for drag-install disk images. On-disk
// offsets and constants follow Apple Technical Note TN1150, HFS Plus Volume
// Format. We need the catalog's leaf chain and the data forks of app files.
// No mounts, journal replay, device nodes or writes back to the image.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"unicode/utf16"

	apfs "github.com/blacktop/go-apfs"
	"github.com/blacktop/go-apfs/types"
)

var errHFS = errors.New("invalid HFS+ catalog")

type hfsVolume struct {
	disk          io.ReaderAt
	block, blocks int64
	children      map[uint64][]apfs.Entry
	files         map[uint64][]byte
}

// UDIF's block tables already delimit the partitions, including those of
// Apple partition maps. Look for the volume header inside each one.
func hfsCatalog(d *udif) (*hfsVolume, error) {
	be := binary.BigEndian
	if len(d.ranges) > 256 {
		return nil, errDMGFormat
	}
	for _, part := range d.ranges {
		if part.length < 1536 || part.start > d.size-part.length {
			continue
		}
		vol := io.NewSectionReader(d, part.start, part.length)
		var hdr [512]byte
		if _, err := vol.ReadAt(hdr[:], 1024); err != nil {
			return nil, err
		}
		sig := string(hdr[:2])
		if sig != "H+" && sig != "HX" {
			continue
		}
		v := &hfsVolume{disk: vol, block: int64(be.Uint32(hdr[40:])),
			blocks: int64(be.Uint32(hdr[44:])), children: make(map[uint64][]apfs.Entry),
			files: make(map[uint64][]byte)}
		if v.block < 512 || v.block&(v.block-1) != 0 || v.blocks > part.length/v.block {
			return nil, errHFS
		}
		catalog, err := v.fork(hdr[272:352])
		if err != nil {
			return nil, err
		}
		if err := v.readCatalog(catalog); err != nil {
			return nil, err
		}
		return v, nil
	}
	return nil, errDMGFormat
}

// Concatenate the extents in an HFSPlusForkData. Never return part of a
// file whose remaining extents would need the extents overflow tree.
type hfsFork struct {
	size  int64
	parts []*io.SectionReader
}

func (v *hfsVolume) fork(desc []byte) (*hfsFork, error) {
	be := binary.BigEndian
	size := be.Uint64(desc)
	n := int64(be.Uint32(desc[12:]))
	if n > v.blocks || size > uint64(n*v.block) {
		return nil, errHFS
	}
	f := &hfsFork{size: int64(size)}
	for pos := 16; pos < 80 && n > 0; pos += 8 {
		start, count := int64(be.Uint32(desc[pos:])), int64(be.Uint32(desc[pos+4:]))
		if count == 0 || count > n || start > v.blocks-count {
			return nil, errHFS
		}
		f.parts = append(f.parts, io.NewSectionReader(v.disk, start*v.block, count*v.block))
		n -= count
	}
	if n != 0 {
		return nil, fmt.Errorf("%w: overflow extents", errDMGFormat)
	}
	return f, nil
}

func (f *hfsFork) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off > f.size {
		return 0, io.EOF
	}
	remaining := f.size - off
	n := 0
	for _, part := range f.parts {
		if off >= part.Size() {
			off -= part.Size()
			continue
		}
		m := min(int64(len(p)-n), part.Size()-off, remaining-int64(n))
		k, err := part.ReadAt(p[n:n+int(m)], off)
		n += k
		if err != nil {
			return n, err
		}
		if n == len(p) {
			return n, nil
		}
		off = 0
	}
	return n, io.EOF
}

func (v *hfsVolume) readCatalog(cat *hfsFork) error {
	be := binary.BigEndian
	var header [40]byte
	if _, err := cat.ReadAt(header[:], 0); err != nil {
		return err
	}
	left := be.Uint32(header[20:])
	first, last := be.Uint32(header[24:]), be.Uint32(header[28:])
	size, total := int64(be.Uint16(header[32:])), be.Uint32(header[36:])
	if header[8] != 1 || size < 4096 || size > 32768 || size&(size-1) != 0 ||
		size*int64(total) > cat.size || first == 0 || last == 0 || left > 200000 {
		return errHFS
	}
	ids := make(map[uint32]bool)
	var prev uint32
	var scanned int64
	for index := first; index != 0; {
		scanned += size
		if index >= total || scanned > 96<<20 {
			return errHFS
		}
		node := make([]byte, size)
		if _, err := cat.ReadAt(node, int64(index)*size); err != nil {
			return err
		}
		n := int(be.Uint16(node[10:]))
		next := be.Uint32(node[:])
		if node[8] != 0xff || be.Uint32(node[4:]) != prev || n == 0 || uint32(n) > left ||
			(index == last) != (next == 0) || 14+2*(n+1) > len(node) {
			return errHFS
		}
		left -= uint32(n)
		// A leaf ends in a backwards table of record offsets followed
		// (in table order) by the offset of its first free byte.
		offset := func(i int) int { return int(be.Uint16(node[len(node)-2*(i+1):])) }
		for i := 0; i < n; i++ {
			a, b := offset(i), offset(i+1)
			if a < 14 || b < a+10 || b > len(node)-2*(n+1) {
				return errHFS
			}
			rec := node[a:b]
			key := int(be.Uint16(rec)) + 2
			chars := int(be.Uint16(rec[6:]))
			if chars > 255 || key != 8+chars*2 || key > len(rec)-2 {
				return errHFS
			}
			entry := rec[key:]
			kind := be.Uint16(entry)
			if kind == 3 || kind == 4 { // thread (reverse index)
				continue
			}
			if (kind != 1 && kind != 2) || len(entry) < 88 || (kind == 2 && len(entry) < 248) || chars == 0 {
				return errHFS
			}
			parent, id := be.Uint32(rec[2:]), be.Uint32(entry[8:])
			if id < 2 || ids[id] || (id == 2 && parent != 1) {
				return errHFS
			}
			ids[id] = true
			units := make([]uint16, chars)
			for j := range units {
				units[j] = be.Uint16(rec[8+2*j:])
			}
			item := apfs.Entry{ID: uint64(id), Name: string(utf16.Decode(units)), Type: uint16(types.DT_DIR)}
			if kind == 2 {
				// The high nibble of fileMode uses BSD's directory entry types.
				item.Type = be.Uint16(entry[42:]) >> 12
				if item.Type == 0 {
					item.Type = uint16(types.DT_REG)
				}
				if item.Type == uint16(types.DT_DIR) {
					return errHFS
				}
				v.files[item.ID] = entry[:248]
			}
			v.children[uint64(parent)] = append(v.children[uint64(parent)], item)
		}
		prev, index = index, next
	}
	if left != 0 || !ids[2] {
		return errHFS
	}
	return nil
}

func (v *hfsVolume) ReadDirID(id uint64) ([]apfs.Entry, error) {
	return v.children[id], nil
}

func (v *hfsVolume) open(item apfs.Entry) (appFile, error) {
	// HFSPlusCatalogFile and HFSPlusBSDInfo. Refuse partial copies of
	// compressed files, resource forks and hard-link records.
	be := binary.BigEndian
	r := v.files[item.ID]
	if len(r) < 248 || r[41]&0x20 != 0 || be.Uint64(r[168:]) != 0 || string(r[48:56]) == "hlnkhfs+" || string(r[48:56]) == "fdrpMACS" {
		return appFile{}, errDMGFormat
	}
	fork, err := v.fork(r[88:168])
	if err != nil {
		return appFile{}, err
	}
	return appFile{fork, fork.size, be.Uint16(r[42:])&0111 != 0}, nil
}
