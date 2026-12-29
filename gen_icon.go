//go:build ignore

package main

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"os"
)

func drawTurtle(size int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	// 16x16 pixel-art turtle grid: '.'=transparent, 'S'=shell dark, 'G'=shell bright, 'L'=skin/legs/head, 'E'=eye
	art := []string{
		"................",
		"................",
		".....GGGGGG.....",
		"....GSGGGGSG....",
		"...GSGGGGGGSG...",
		"...GGGGGGGGGG...",
		"..LLGGGGGGGGLL..",
		".LLLLSSSSSSLLLLL",
		".LL.LSSSSSSL.LLL",
		"....LL....LL....",
		"...LLL....LLL...",
		"................",
		"................",
		"................",
		"................",
		"................",
	}
	palette := map[byte]color.NRGBA{
		'G': {R: 46, G: 204, B: 113, A: 255},  // emerald shell
		'S': {R: 26, G: 138, B: 74, A: 255},   // shell trim
		'L': {R: 125, G: 226, B: 162, A: 255}, // head & flippers
	}
	scale := size / 16
	if scale < 1 {
		scale = 1
	}
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			c, ok := palette[art[y][x]]
			if !ok {
				continue
			}
			// Eye pixel on head
			if y == 7 && x == 14 {
				c = color.NRGBA{R: 15, G: 23, B: 42, A: 255}
			}
			for dy := 0; dy < scale; dy++ {
				for dx := 0; dx < scale; dx++ {
					img.SetNRGBA(x*scale+dx, y*scale+dy, c)
				}
			}
		}
	}
	return img
}

func buildICO(sizes []int) []byte {
	var pngs [][]byte
	for _, sz := range sizes {
		var buf bytes.Buffer
		_ = png.Encode(&buf, drawTurtle(sz))
		pngs = append(pngs, buf.Bytes())
	}
	var out bytes.Buffer
	_ = binary.Write(&out, binary.LittleEndian, uint16(0))            // reserved
	_ = binary.Write(&out, binary.LittleEndian, uint16(1))            // type: ICON
	_ = binary.Write(&out, binary.LittleEndian, uint16(len(sizes)))   // count
	offset := uint32(6 + 16*len(sizes))
	for i, sz := range sizes {
		w := byte(sz)
		if sz >= 256 {
			w = 0
		}
		out.WriteByte(w)
		out.WriteByte(w)
		out.WriteByte(0) // palette
		out.WriteByte(0) // reserved
		_ = binary.Write(&out, binary.LittleEndian, uint16(1))             // color planes
		_ = binary.Write(&out, binary.LittleEndian, uint16(32))            // bpp
		_ = binary.Write(&out, binary.LittleEndian, uint32(len(pngs[i])))  // data size
		_ = binary.Write(&out, binary.LittleEndian, offset)                // data offset
		offset += uint32(len(pngs[i]))
	}
	for _, p := range pngs {
		out.Write(p)
	}
	return out.Bytes()
}

// buildRsrcSyso wraps an .ico into a minimal x86_64 Windows COFF .rsrc object file.
func buildRsrcSyso(ico []byte) []byte {
	// Parse ICONDIR entries from ico
	count := int(binary.LittleEndian.Uint16(ico[4:6]))
	type dirEntry struct {
		header []byte
		data   []byte
	}
	entries := make([]dirEntry, count)
	for i := 0; i < count; i++ {
		off := 6 + i*16
		sz := binary.LittleEndian.Uint32(ico[off+8 : off+12])
		dataOff := binary.LittleEndian.Uint32(ico[off+12 : off+16])
		entries[i] = dirEntry{
			header: ico[off : off+12],
			data:   ico[dataOff : dataOff+sz],
		}
	}
	var grp bytes.Buffer
	_ = binary.Write(&grp, binary.LittleEndian, uint16(0))
	_ = binary.Write(&grp, binary.LittleEndian, uint16(1))
	_ = binary.Write(&grp, binary.LittleEndian, uint16(count))
	for i, e := range entries {
		grp.Write(e.header)
		_ = binary.Write(&grp, binary.LittleEndian, uint16(i+1)) // RT_ICON ID 1..N
	}
	grpBytes := grp.Bytes()

	// Build .rsrc section:
	// Root dir (2 types: RT_ICON=3, RT_GROUP_ICON=14)
	// Type 3 dir (count entries: IDs 1..N)
	// Type 14 dir (1 entry: ID 1)
	// Leaf dirs (count + 1)
	// Data entries (count + 1)
	// Raw payloads (entries[0..count-1].data + grpBytes)
	rootSize := 16 + 2*8
	type3Size := 16 + count*8
	type14Size := 16 + 1*8
	totalLeaves := count + 1
	leavesSize := totalLeaves * (16 + 8)
	dataEntriesSize := totalLeaves * 16
	headerTotal := uint32(rootSize + type3Size + type14Size + leavesSize + dataEntriesSize)

	var rsrc bytes.Buffer
	writeDir := func(n int) {
		_ = binary.Write(&rsrc, binary.LittleEndian, uint32(0))
		_ = binary.Write(&rsrc, binary.LittleEndian, uint32(0))
		_ = binary.Write(&rsrc, binary.LittleEndian, uint16(0))
		_ = binary.Write(&rsrc, binary.LittleEndian, uint16(0))
		_ = binary.Write(&rsrc, binary.LittleEndian, uint16(0))
		_ = binary.Write(&rsrc, binary.LittleEndian, uint16(n))
	}
	writeEntry := func(id, sub uint32, isDir bool) {
		_ = binary.Write(&rsrc, binary.LittleEndian, id)
		if isDir {
			sub |= 0x80000000
		}
		_ = binary.Write(&rsrc, binary.LittleEndian, sub)
	}

	// Root
	writeDir(2)
	writeEntry(3, uint32(rootSize), true)
	writeEntry(14, uint32(rootSize+type3Size), true)

	// Type 3 (RT_ICON)
	writeDir(count)
	leafBase := uint32(rootSize + type3Size + type14Size)
	for i := 0; i < count; i++ {
		writeEntry(uint32(i+1), leafBase+uint32(i*24), true)
	}
	// Relocations for the (count+1) DataEntry RVAs
	numRelocs := uint16(totalLeaves)
	relocOff := uint32(20 + 40 + len(rsrcBytes))
	symTabOff := relocOff + uint32(numRelocs)*10

	var coff bytes.Buffer
	// COFF Header (IMAGE_FILE_MACHINE_AMD64 = 0x8664)
	_ = binary.Write(&coff, binary.LittleEndian, uint16(0x8664))
	_ = binary.Write(&coff, binary.LittleEndian, uint16(1)) // NumberOfSections
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0)) // TimeDateStamp
	_ = binary.Write(&coff, binary.LittleEndian, symTabOff) // PointerToSymbolTable
	_ = binary.Write(&coff, binary.LittleEndian, uint32(1)) // NumberOfSymbols
	_ = binary.Write(&coff, binary.LittleEndian, uint16(0)) // SizeOfOptionalHeader
	_ = binary.Write(&coff, binary.LittleEndian, uint16(0)) // Characteristics

	// Section Header: ".rsrc\x00\x00\x00"
	coff.Write([]byte{'.', 'r', 's', 'r', 'c', 0, 0, 0})
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0))              // VirtualSize
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0))              // VirtualAddress
	_ = binary.Write(&coff, binary.LittleEndian, uint32(len(rsrcBytes))) // SizeOfRawData
	_ = binary.Write(&coff, binary.LittleEndian, uint32(20+40))          // PointerToRawData
	_ = binary.Write(&coff, binary.LittleEndian, relocOff)               // PointerToRelocations
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0))              // PointerToLinenumbers
	_ = binary.Write(&coff, binary.LittleEndian, numRelocs)              // NumberOfRelocations
	_ = binary.Write(&coff, binary.LittleEndian, uint16(0))              // NumberOfLinenumbers
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0x40000040))     // INITIALIZED_DATA | MEM_READ

	coff.Write(rsrcBytes)

	// IMAGE_REL_AMD64_ADDR32NB (0x0003) for each DataEntry OffsetToData field
	for i := 0; i < totalLeaves; i++ {
		_ = binary.Write(&coff, binary.LittleEndian, dataEntryBase+uint32(i*16))
		_ = binary.Write(&coff, binary.LittleEndian, uint32(0)) // symbol table index 0 (.rsrc)
		_ = binary.Write(&coff, binary.LittleEndian, uint16(0x0003))
	}

	// Symbol Table: 1 entry (18 bytes) defining ".rsrc" at index 0
	coff.Write([]byte{'.', 'r', 's', 'r', 'c', 0, 0, 0}) // Name
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0)) // Value
	_ = binary.Write(&coff, binary.LittleEndian, int16(1))  // SectionNumber (1 = .rsrc)
	_ = binary.Write(&coff, binary.LittleEndian, uint16(0)) // Type
	coff.WriteByte(3)                                       // StorageClass (IMAGE_SYM_CLASS_STATIC = 3)
	coff.WriteByte(0)                                       // NumberOfAuxSymbols

	// String Table: 4-byte total size header (minimum valid COFF string table)
	_ = binary.Write(&coff, binary.LittleEndian, uint32(4))

	return coff.Bytes()
}
	// Relocations for the (count+1) DataEntry RVAs
	numRelocs := uint16(totalLeaves)
	relocOff := uint32(20 + 40 + len(rsrcBytes))

	var coff bytes.Buffer
	// COFF Header (IMAGE_FILE_MACHINE_AMD64 = 0x8664)
	_ = binary.Write(&coff, binary.LittleEndian, uint16(0x8664))
	_ = binary.Write(&coff, binary.LittleEndian, uint16(1)) // NumberOfSections
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0)) // TimeDateStamp
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0)) // PointerToSymbolTable
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0)) // NumberOfSymbols
	_ = binary.Write(&coff, binary.LittleEndian, uint16(0)) // SizeOfOptionalHeader
	_ = binary.Write(&coff, binary.LittleEndian, uint16(0)) // Characteristics

	// Section Header: ".rsrc\x00\x00\x00"
	coff.Write([]byte{'.', 'r', 's', 'r', 'c', 0, 0, 0})
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0))               // VirtualSize
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0))               // VirtualAddress
	_ = binary.Write(&coff, binary.LittleEndian, uint32(len(rsrcBytes)))  // SizeOfRawData
	_ = binary.Write(&coff, binary.LittleEndian, uint32(20+40))           // PointerToRawData
	_ = binary.Write(&coff, binary.LittleEndian, relocOff)                // PointerToRelocations
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0))               // PointerToLinenumbers
	_ = binary.Write(&coff, binary.LittleEndian, numRelocs)               // NumberOfRelocations
	_ = binary.Write(&coff, binary.LittleEndian, uint16(0))               // NumberOfLinenumbers
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0x40000040))      // INITIALIZED_DATA | MEM_READ

	coff.Write(rsrcBytes)

	// IMAGE_REL_AMD64_ADDR32NB (0x0003) for each DataEntry OffsetToData field
	for i := 0; i < totalLeaves; i++ {
		_ = binary.Write(&coff, binary.LittleEndian, dataEntryBase+uint32(i*16))
		_ = binary.Write(&coff, binary.LittleEndian, uint32(0)) // symbol table index 0 (.rsrc)
		_ = binary.Write(&coff, binary.LittleEndian, uint16(0x0003))
	}
	return coff.Bytes()
}

func main() {
	ico := buildICO([]int{16, 32, 48, 64})
	_ = os.WriteFile("turtle.ico", ico, 0644)
	_ = os.WriteFile("resource_windows_amd64.syso", buildRsrcSyso(ico), 0644)
}
