package impl

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"unicode/utf16"
)

// Pure-Go Excel 97-2003 (.xls, BIFF8 inside an OLE2 Compound Binary File)
// writer and reader. Supports multiple worksheets, UTF-16LE shared strings
// (with CONTINUE records when SST exceeds the 8224-byte BIFF8 record limit),
// and IEEE-754 numeric cells.

const (
	maxXLSRows      = 65536
	maxXLSCols      = 256
	biffMaxDataLen  = 8224
	oleSectorSize   = 512
	oleMiniCutoff   = 4096
	oleEndOfChain   = uint32(0xFFFFFFFE)
	oleFreeSect     = uint32(0xFFFFFFFF)
	oleFATSect      = uint32(0xFFFFFFFD)
	oleDIFATSect    = uint32(0xFFFFFFFC)
	oleNoStream     = uint32(0xFFFFFFFF)
	biffRecBOF      = 0x0809
	biffRecEOF      = 0x000A
	biffRecContinue = 0x003C
	biffRecWindow1  = 0x003D
	biffRecCodepage = 0x0042
	biffRecBoundSht = 0x0085
	biffRecFont     = 0x0031
	biffRecXF       = 0x00E0
	biffRecSST      = 0x00FC
	biffRecLabelSST = 0x00FD
	biffRecDim      = 0x0200
	biffRecNumber   = 0x0203
	biffRecLabel    = 0x0204
	biffRecBoolErr  = 0x0205
	biffRecRK       = 0x027E
	biffRecMulRK    = 0x00BD
)

var ole2Magic = []byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}

// writeXLS writes sheets as a valid OLE2 / BIFF8 .xls workbook.
func writeXLS(sheets []outSheet) ([]byte, error) {
	if len(sheets) == 0 {
		sheets = []outSheet{{name: "Sheet1"}}
	}

	// Build shared string table (SST) from all non-empty, non-numeric cells.
	var sstList []string
	sstIndex := map[string]uint32{}
	var totalStrings uint32
	intern := func(s string) uint32 {
		totalStrings++
		if idx, ok := sstIndex[s]; ok {
			return idx
		}
		idx := uint32(len(sstList))
		sstIndex[s] = idx
		sstList = append(sstList, s)
		return idx
	}

	// Pre-build worksheet substreams while interning strings.
	sheetStreams := make([][]byte, len(sheets))
	for i, s := range sheets {
		if len(s.rows) > maxXLSRows {
			return nil, fmt.Errorf("worksheet %q: more than %d rows", s.name, maxXLSRows)
		}
		var sb bytes.Buffer
		// Worksheet BOF (0x0010 = worksheet)
		writeBIFFBOF(&sb, 0x0010)
		maxCols := 0
		for _, row := range s.rows {
			if len(row) > maxXLSCols {
				return nil, fmt.Errorf("worksheet %q: more than %d columns", s.name, maxXLSCols)
			}
			if len(row) > maxCols {
				maxCols = len(row)
			}
		}
		// DIMENSIONS
		var dim [14]byte
		binary.LittleEndian.PutUint32(dim[0:4], 0)
		binary.LittleEndian.PutUint32(dim[4:8], uint32(len(s.rows)))
		binary.LittleEndian.PutUint16(dim[8:10], 0)
		binary.LittleEndian.PutUint16(dim[10:12], uint16(maxCols))
		writeBIFFRecord(&sb, biffRecDim, dim[:])

		for r, row := range s.rows {
			for c, v := range row {
				if v == "" {
					continue
				}
				if xlsxNumber.MatchString(v) {
					if f, err := strconv.ParseFloat(v, 64); err == nil {
						var rec [14]byte
						binary.LittleEndian.PutUint16(rec[0:2], uint16(r))
						binary.LittleEndian.PutUint16(rec[2:4], uint16(c))
						binary.LittleEndian.PutUint16(rec[4:6], 0x000F)
						binary.LittleEndian.PutUint64(rec[6:14], math.Float64bits(f))
						writeBIFFRecord(&sb, biffRecNumber, rec[:])
						continue
					}
				}
				idx := intern(v)
				var rec [10]byte
				binary.LittleEndian.PutUint16(rec[0:2], uint16(r))
				binary.LittleEndian.PutUint16(rec[2:4], uint16(c))
				binary.LittleEndian.PutUint16(rec[4:6], 0x000F)
				binary.LittleEndian.PutUint32(rec[6:10], idx)
				writeBIFFRecord(&sb, biffRecLabelSST, rec[:])
			}
		}
		writeBIFFRecord(&sb, biffRecEOF, nil)
		sheetStreams[i] = sb.Bytes()
	}

	// Build Workbook Globals substream.
	var globals bytes.Buffer
	writeBIFFBOF(&globals, 0x0005) // Workbook Globals
	// CODEPAGE = 1200 (UTF-16LE)
	writeBIFFRecord(&globals, biffRecCodepage, []byte{0xB0, 0x04})
	// WINDOW1
	var win1 [18]byte
	binary.LittleEndian.PutUint16(win1[0:2], 0x00F0)   // xWn
	binary.LittleEndian.PutUint16(win1[2:4], 0x0060)   // yWn
	binary.LittleEndian.PutUint16(win1[4:6], 0x3800)   // dxWn
	binary.LittleEndian.PutUint16(win1[6:8], 0x2000)   // dyWn
	binary.LittleEndian.PutUint16(win1[8:10], 0x0038)  // grbit
	binary.LittleEndian.PutUint16(win1[10:12], 0x0000) // itabCur
	binary.LittleEndian.PutUint16(win1[12:14], 0x0000) // itabFirst
	binary.LittleEndian.PutUint16(win1[14:16], 0x0001) // ctabSel
	binary.LittleEndian.PutUint16(win1[16:18], 0x0258) // wTabRatio
	writeBIFFRecord(&globals, biffRecWindow1, win1[:])

	// Minimal FONT records (4 records; index 4 is reserved in BIFF8).
	fontRec := encodeBIFFFont("Arial")
	for range 4 {
		writeBIFFRecord(&globals, biffRecFont, fontRec)
	}
	// Minimal XF records (15 style XFs + 1 default cell XF at index 15).
	var styleXF, cellXF [20]byte
	binary.LittleEndian.PutUint16(styleXF[4:6], 0xFFF5)
	binary.LittleEndian.PutUint16(cellXF[4:6], 0x0001)
	for range 15 {
		writeBIFFRecord(&globals, biffRecXF, styleXF[:])
	}
	writeBIFFRecord(&globals, biffRecXF, cellXF[:])

	// BOUNDSHEET records (record their lbPlyPos byte offsets so we can patch them).
	boundOffsets := make([]int, len(sheets))
	for i, s := range sheets {
		name := s.name
		if name == "" {
			name = "Sheet" + strconv.Itoa(i+1)
		}
		bs := encodeBIFFBoundSheet(name)
		// +4 skips the BIFF record header (id + len); lbPlyPos is at payload offset 0..3.
		boundOffsets[i] = globals.Len() + 4
		writeBIFFRecord(&globals, biffRecBoundSht, bs)
	}

	// SST record (with CONTINUE records when > 8224 bytes).
	writeBIFFSST(&globals, totalStrings, sstList)
	writeBIFFRecord(&globals, biffRecEOF, nil)

	// Patch BOUNDSHEET offsets now that Workbook Globals length is final.
	wbBytes := globals.Bytes()
	cursor := len(wbBytes)
	for i, ss := range sheetStreams {
		binary.LittleEndian.PutUint32(wbBytes[boundOffsets[i]:boundOffsets[i]+4], uint32(cursor))
		cursor += len(ss)
	}

	var workbook bytes.Buffer
	workbook.Grow(cursor)
	workbook.Write(wbBytes)
	for _, ss := range sheetStreams {
		workbook.Write(ss)
	}

	return wrapOLE2Workbook(workbook.Bytes()), nil
}

func writeBIFFRecord(w *bytes.Buffer, id uint16, data []byte) {
	var hdr [4]byte
	binary.LittleEndian.PutUint16(hdr[0:2], id)
	binary.LittleEndian.PutUint16(hdr[2:4], uint16(len(data)))
	w.Write(hdr[:])
	if len(data) > 0 {
		w.Write(data)
	}
}

func writeBIFFBOF(w *bytes.Buffer, docType uint16) {
	var b [16]byte
	binary.LittleEndian.PutUint16(b[0:2], 0x0600)   // BIFF8
	binary.LittleEndian.PutUint16(b[2:4], docType)  // 0x0005 globals, 0x0010 worksheet
	binary.LittleEndian.PutUint16(b[4:6], 0x0DBB)   // build
	binary.LittleEndian.PutUint16(b[6:8], 0x07CC)   // year
	binary.LittleEndian.PutUint32(b[8:12], 0)       // file history flags
	binary.LittleEndian.PutUint32(b[12:16], 0x0006) // lowest BIFF version
	writeBIFFRecord(w, biffRecBOF, b[:])
}

func encodeBIFFFont(name string) []byte {
	u16 := utf16.Encode([]rune(name))
	buf := make([]byte, 16+len(u16)*2)
	binary.LittleEndian.PutUint16(buf[0:2], 200)    // 10pt
	binary.LittleEndian.PutUint16(buf[4:6], 0x7FFF) // automatic color
	binary.LittleEndian.PutUint16(buf[6:8], 400)    // normal weight
	buf[14] = byte(len(u16))
	buf[15] = 0x01 // UTF-16LE
	for i, c := range u16 {
		binary.LittleEndian.PutUint16(buf[16+i*2:18+i*2], c)
	}
	return buf
}

func encodeBIFFBoundSheet(name string) []byte {
	u16 := utf16.Encode([]rune(name))
	if len(u16) > 31 {
		u16 = u16[:31]
	}
	buf := make([]byte, 8+len(u16)*2)
	// bytes 0..3: lbPlyPos (patched later)
	buf[4] = 0x00 // visible
	buf[5] = 0x00 // worksheet
	buf[6] = byte(len(u16))
	buf[7] = 0x01 // UTF-16LE
	for i, c := range u16 {
		binary.LittleEndian.PutUint16(buf[8+i*2:10+i*2], c)
	}
	return buf
}

func writeBIFFSST(w *bytes.Buffer, total uint32, strs []string) {
	var cur bytes.Buffer
	recID := uint16(biffRecSST)
	var hdr [8]byte
	binary.LittleEndian.PutUint32(hdr[0:4], total)
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(len(strs)))
	cur.Write(hdr[:])

	flush := func() {
		writeBIFFRecord(w, recID, cur.Bytes())
		cur.Reset()
		recID = biffRecContinue
	}

	for _, s := range strs {
		u16 := utf16.Encode([]rune(s))
		if len(u16) > 32767 {
			u16 = u16[:32767]
		}
		// Need at least 3 bytes (cch + flags) + 2 bytes if non-empty to start in current record.
		minStart := 3
		if len(u16) > 0 {
			minStart = 5
		}
		if cur.Len()+minStart > biffMaxDataLen {
			flush()
		}
		var sh [3]byte
		binary.LittleEndian.PutUint16(sh[0:2], uint16(len(u16)))
		sh[2] = 0x01 // UTF-16LE
		cur.Write(sh[:])

		pos := 0
		for pos < len(u16) {
			availChars := (biffMaxDataLen - cur.Len()) / 2
			if availChars <= 0 {
				flush()
				cur.WriteByte(0x01) // CONTINUE string flags: UTF-16LE
				availChars = (biffMaxDataLen - cur.Len()) / 2
			}
			take := min(len(u16)-pos, availChars)
			for i := 0; i < take; i++ {
				var c [2]byte
				binary.LittleEndian.PutUint16(c[:], u16[pos+i])
				cur.Write(c[:])
			}
			pos += take
		}
	}
	flush()
}

// wrapOLE2Workbook wraps a BIFF8 Workbook stream in a valid v3 OLE2 Compound
// Binary File with a single Root Entry and Workbook stream.
func wrapOLE2Workbook(wb []byte) []byte {
	// Pad stream to at least 4096 bytes (mini-stream cutoff) and a multiple of
	// 512 bytes so it always lives in standard FAT sectors.
	streamSize := len(wb)
	if streamSize < oleMiniCutoff {
		streamSize = oleMiniCutoff
	}
	wbSectors := (streamSize + oleSectorSize - 1) / oleSectorSize
	paddedWB := make([]byte, wbSectors*oleSectorSize)
	copy(paddedWB, wb)

	dirSector := uint32(wbSectors)
	entriesPerFAT := oleSectorSize / 4 // 128

	// Compute FAT and DIFAT sector counts iteratively until fixed point.
	numFATSectors := 1
	numDIFATSectors := 0
	for {
		totalSectors := wbSectors + 1 + numFATSectors + numDIFATSectors
		needFAT := (totalSectors + entriesPerFAT - 1) / entriesPerFAT
		needDIFAT := 0
		if needFAT > 109 {
			needDIFAT = (needFAT - 109 + 126) / 127
		}
		if needFAT == numFATSectors && needDIFAT == numDIFATSectors {
			break
		}
		numFATSectors, numDIFATSectors = needFAT, needDIFAT
	}

	fatStart := dirSector + 1
	difatStart := fatStart + uint32(numFATSectors)
	totalSectors := int(difatStart) + numDIFATSectors

	// Build FAT table.
	fat := make([]uint32, numFATSectors*entriesPerFAT)
	for i := range fat {
		fat[i] = oleFreeSect
	}
	for i := 0; i < wbSectors-1; i++ {
		fat[i] = uint32(i + 1)
	}
	fat[wbSectors-1] = oleEndOfChain
	fat[dirSector] = oleEndOfChain
	for i := 0; i < numFATSectors; i++ {
		fat[int(fatStart)+i] = oleFATSect
	}
	for i := 0; i < numDIFATSectors; i++ {
		fat[int(difatStart)+i] = oleDIFATSect
	}

	out := make([]byte, (1+totalSectors)*oleSectorSize)

	// OLE2 Header (sector -1, bytes 0..511)
	copy(out[0:8], ole2Magic)
	binary.LittleEndian.PutUint16(out[24:26], 0x003E) // minor version
	binary.LittleEndian.PutUint16(out[26:28], 0x0003) // major version 3
	binary.LittleEndian.PutUint16(out[28:30], 0xFFFE) // little-endian
	binary.LittleEndian.PutUint16(out[30:32], 0x0009) // 512-byte sectors
	binary.LittleEndian.PutUint16(out[32:34], 0x0006) // 64-byte mini sectors
	binary.LittleEndian.PutUint32(out[44:48], uint32(numFATSectors))
	binary.LittleEndian.PutUint32(out[48:52], dirSector)
	binary.LittleEndian.PutUint32(out[56:60], oleMiniCutoff)
	binary.LittleEndian.PutUint32(out[60:64], oleEndOfChain) // first MiniFAT sector
	binary.LittleEndian.PutUint32(out[64:68], 0)             // num MiniFAT sectors
	if numDIFATSectors > 0 {
		binary.LittleEndian.PutUint32(out[68:72], difatStart)
		binary.LittleEndian.PutUint32(out[72:76], uint32(numDIFATSectors))
	} else {
		binary.LittleEndian.PutUint32(out[68:72], oleEndOfChain)
		binary.LittleEndian.PutUint32(out[72:76], 0)
	}
	for i := 0; i < 109; i++ {
		val := oleFreeSect
		if i < numFATSectors {
			val = fatStart + uint32(i)
		}
		binary.LittleEndian.PutUint32(out[76+i*4:80+i*4], val)
	}

	// Copy Workbook sectors starting at sector 0 (file offset 512).
	copy(out[oleSectorSize:], paddedWB)

	// Directory sector (Root Entry + Workbook).
	dirOff := (1 + int(dirSector)) * oleSectorSize
	writeOLEDirEntry(out[dirOff:dirOff+128], "Root Entry", 5, oleNoStream, oleNoStream, 1, oleEndOfChain, 0)
	writeOLEDirEntry(out[dirOff+128:dirOff+256], "Workbook", 2, oleNoStream, oleNoStream, oleNoStream, 0, uint32(streamSize))

	// FAT sectors.
	fatOff := (1 + int(fatStart)) * oleSectorSize
	for i, entry := range fat {
		binary.LittleEndian.PutUint32(out[fatOff+i*4:fatOff+i*4+4], entry)
	}

	// DIFAT sectors (only for huge workbooks > 109 FAT sectors).
	for d := 0; d < numDIFATSectors; d++ {
		off := (1 + int(difatStart) + d) * oleSectorSize
		for j := 0; j < 127; j++ {
			fatIdx := 109 + d*127 + j
			val := oleFreeSect
			if fatIdx < numFATSectors {
				val = fatStart + uint32(fatIdx)
			}
			binary.LittleEndian.PutUint32(out[off+j*4:off+j*4+4], val)
		}
		nextDIFAT := oleEndOfChain
		if d+1 < numDIFATSectors {
			nextDIFAT = difatStart + uint32(d+1)
		}
		binary.LittleEndian.PutUint32(out[off+508:off+512], nextDIFAT)
	}

	return out
}

func writeOLEDirEntry(dst []byte, name string, objType byte, left, right, child, startSec, size uint32) {
	u16 := utf16.Encode([]rune(name))
	for i, c := range u16 {
		binary.LittleEndian.PutUint16(dst[i*2:i*2+2], c)
	}
	// Null terminator included in cb (length in bytes).
	binary.LittleEndian.PutUint16(dst[64:66], uint16((len(u16)+1)*2))
	dst[66] = objType
	dst[67] = 1 // black
	binary.LittleEndian.PutUint32(dst[68:72], left)
	binary.LittleEndian.PutUint32(dst[72:76], right)
	binary.LittleEndian.PutUint32(dst[76:80], child)
	binary.LittleEndian.PutUint32(dst[116:120], startSec)
	binary.LittleEndian.PutUint32(dst[120:124], size)
}

// readXLS reads worksheets from an OLE2 / BIFF8 .xls workbook.
func readXLS(data []byte) ([]*sheet, error) {
	wb, err := extractOLE2Workbook(data)
	if err != nil {
		return nil, fmt.Errorf("body is not a valid xls workbook: %w", err)
	}
	return parseBIFF8Workbook(wb)
}

func extractOLE2Workbook(data []byte) ([]byte, error) {
	if len(data) < oleSectorSize || !bytes.HasPrefix(data, ole2Magic) {
		return nil, fmt.Errorf("missing OLE2 header")
	}
	secShift := binary.LittleEndian.Uint16(data[30:32])
	if secShift != 9 {
		return nil, fmt.Errorf("unsupported OLE2 sector shift %d", secShift)
	}
	numFATSectors := int(binary.LittleEndian.Uint32(data[44:48]))
	dirStart := binary.LittleEndian.Uint32(data[48:52])
	difatStart := binary.LittleEndian.Uint32(data[68:72])
	numDIFAT := int(binary.LittleEndian.Uint32(data[72:76]))

	sector := func(id uint32) ([]byte, error) {
		off := (1 + int(id)) * oleSectorSize
		if off < oleSectorSize || off+oleSectorSize > len(data) {
			return nil, fmt.Errorf("sector %d out of range", id)
		}
		return data[off : off+oleSectorSize], nil
	}

	var fatSectors []uint32
	for i := 0; i < 109 && len(fatSectors) < numFATSectors; i++ {
		s := binary.LittleEndian.Uint32(data[76+i*4 : 80+i*4])
		if s == oleFreeSect {
			break
		}
		fatSectors = append(fatSectors, s)
	}
	curDIFAT := difatStart
	for d := 0; d < numDIFAT && curDIFAT != oleEndOfChain && curDIFAT != oleFreeSect; d++ {
		buf, err := sector(curDIFAT)
		if err != nil {
			return nil, err
		}
		for j := 0; j < 127 && len(fatSectors) < numFATSectors; j++ {
			s := binary.LittleEndian.Uint32(buf[j*4 : j*4+4])
			if s == oleFreeSect {
				break
			}
			fatSectors = append(fatSectors, s)
		}
		curDIFAT = binary.LittleEndian.Uint32(buf[508:512])
	}

	fat := make([]uint32, 0, len(fatSectors)*128)
	for _, fs := range fatSectors {
		buf, err := sector(fs)
		if err != nil {
			return nil, err
		}
		for j := 0; j < 128; j++ {
			fat = append(fat, binary.LittleEndian.Uint32(buf[j*4:j*4+4]))
		}
	}

	readChain := func(start uint32, size int) ([]byte, error) {
		var out bytes.Buffer
		cur := start
		visited := 0
		for cur != oleEndOfChain && cur != oleFreeSect {
			if visited > len(fat) {
				return nil, fmt.Errorf("FAT cycle detected")
			}
			buf, err := sector(cur)
			if err != nil {
				return nil, err
			}
			out.Write(buf)
			if int(cur) >= len(fat) {
				break
			}
			cur = fat[cur]
			visited++
		}
		b := out.Bytes()
		if size > 0 && size < len(b) {
			return b[:size], nil
		}
		return b, nil
	}

	dirBytes, err := readChain(dirStart, 0)
	if err != nil {
		return nil, err
	}
	for off := 0; off+128 <= len(dirBytes); off += 128 {
		entry := dirBytes[off : off+128]
		if entry[66] != 2 { // stream
			continue
		}
		cb := int(binary.LittleEndian.Uint16(entry[64:66]))
		if cb < 2 || cb > 64 {
			continue
		}
		u16 := make([]uint16, (cb/2)-1)
		for i := range u16 {
			u16[i] = binary.LittleEndian.Uint16(entry[i*2 : i*2+2])
		}
		name := string(utf16.Decode(u16))
		if name == "Workbook" || name == "Book" {
			start := binary.LittleEndian.Uint32(entry[116:120])
			size := int(binary.LittleEndian.Uint32(entry[120:124]))
			return readChain(start, size)
		}
	}
	return nil, fmt.Errorf("no Workbook stream in OLE2 container")
}

func parseBIFF8Workbook(wb []byte) ([]*sheet, error) {
	type boundSheet struct {
		offset int
		name   string
	}
	var boundSheets []boundSheet
	var sst []string

	// Parse Workbook Globals substream.
	pos := 0
	for pos+4 <= len(wb) {
		id := binary.LittleEndian.Uint16(wb[pos : pos+2])
		ln := int(binary.LittleEndian.Uint16(wb[pos+2 : pos+4]))
		pos += 4
		if pos+ln > len(wb) {
			break
		}
		payload := wb[pos : pos+ln]
		pos += ln

		switch id {
		case biffRecBoundSht:
			if len(payload) >= 8 {
				off := int(binary.LittleEndian.Uint32(payload[0:4]))
				cch := int(payload[6])
				flags := payload[7]
				name := decodeBIFFString(payload[8:], cch, flags&0x01 != 0)
				boundSheets = append(boundSheets, boundSheet{offset: off, name: name})
			}
		case biffRecSST:
			chunks := [][]byte{payload}
			for pos+4 <= len(wb) && binary.LittleEndian.Uint16(wb[pos:pos+2]) == biffRecContinue {
				cln := int(binary.LittleEndian.Uint16(wb[pos+2 : pos+4]))
				pos += 4
				if pos+cln > len(wb) {
					break
				}
				chunks = append(chunks, wb[pos:pos+cln])
				pos += cln
			}
			sst = parseBIFFSST(chunks)
		case biffRecEOF:
			goto sheetsLoop
		}
	}

sheetsLoop:
	var sheets []*sheet
	for _, bs := range boundSheets {
		s := &sheet{name: bs.name, cells: map[cellRef]string{}}
		p := bs.offset
		for p+4 <= len(wb) {
			id := binary.LittleEndian.Uint16(wb[p : p+2])
			ln := int(binary.LittleEndian.Uint16(wb[p+2 : p+4]))
			p += 4
			if p+ln > len(wb) {
				break
			}
			payload := wb[p : p+ln]
			p += ln

			switch id {
			case biffRecLabelSST:
				if len(payload) >= 10 {
					r := int(binary.LittleEndian.Uint16(payload[0:2])) + 1
					c := int(binary.LittleEndian.Uint16(payload[2:4])) + 1
					idx := int(binary.LittleEndian.Uint32(payload[6:10]))
					if idx >= 0 && idx < len(sst) {
						s.set(cellRef{r, c}, sst[idx])
					}
				}
			case biffRecNumber:
				if len(payload) >= 14 {
					r := int(binary.LittleEndian.Uint16(payload[0:2])) + 1
					c := int(binary.LittleEndian.Uint16(payload[2:4])) + 1
					f := math.Float64frombits(binary.LittleEndian.Uint64(payload[6:14]))
					s.set(cellRef{r, c}, strconv.FormatFloat(f, 'f', -1, 64))
				}
			case biffRecRK:
				if len(payload) >= 10 {
					r := int(binary.LittleEndian.Uint16(payload[0:2])) + 1
					c := int(binary.LittleEndian.Uint16(payload[2:4])) + 1
					rk := binary.LittleEndian.Uint32(payload[6:10])
					s.set(cellRef{r, c}, strconv.FormatFloat(decodeRK(rk), 'f', -1, 64))
				}
			case biffRecMulRK:
				if len(payload) >= 10 {
					r := int(binary.LittleEndian.Uint16(payload[0:2])) + 1
					firstCol := int(binary.LittleEndian.Uint16(payload[2:4]))
					count := (len(payload) - 6) / 6
					for i := 0; i < count; i++ {
						rk := binary.LittleEndian.Uint32(payload[6+i*6 : 10+i*6])
						s.set(cellRef{r, firstCol + i + 1}, strconv.FormatFloat(decodeRK(rk), 'f', -1, 64))
					}
				}
			case biffRecLabel:
				if len(payload) >= 9 {
					r := int(binary.LittleEndian.Uint16(payload[0:2])) + 1
					c := int(binary.LittleEndian.Uint16(payload[2:4])) + 1
					cch := int(binary.LittleEndian.Uint16(payload[6:8]))
					flags := payload[8]
					s.set(cellRef{r, c}, decodeBIFFString(payload[9:], cch, flags&0x01 != 0))
				}
			case biffRecBoolErr:
				if len(payload) >= 8 && payload[7] == 0 {
					r := int(binary.LittleEndian.Uint16(payload[0:2])) + 1
					c := int(binary.LittleEndian.Uint16(payload[2:4])) + 1
					if payload[6] != 0 {
						s.set(cellRef{r, c}, "TRUE")
					} else {
						s.set(cellRef{r, c}, "FALSE")
					}
				}
			case biffRecEOF:
				goto nextSheet
			}
		}
	nextSheet:
		sheets = append(sheets, s)
	}
	return sheets, nil
}

func decodeBIFFString(b []byte, cch int, utf16le bool) string {
	if utf16le {
		if len(b) < cch*2 {
			cch = len(b) / 2
		}
		u16 := make([]uint16, cch)
		for i := range u16 {
			u16[i] = binary.LittleEndian.Uint16(b[i*2 : i*2+2])
		}
		return string(utf16.Decode(u16))
	}
	if len(b) < cch {
		cch = len(b)
	}
	r := make([]rune, cch)
	for i := 0; i < cch; i++ {
		r[i] = rune(b[i])
	}
	return string(r)
}

func parseBIFFSST(chunks [][]byte) []string {
	if len(chunks) == 0 || len(chunks[0]) < 8 {
		return nil
	}
	unique := int(binary.LittleEndian.Uint32(chunks[0][4:8]))
	ci, off := 0, 8

	readBytes := func(n int) ([]byte, bool) {
		for ci < len(chunks) && off >= len(chunks[ci]) {
			ci++
			off = 0
		}
		if ci >= len(chunks) || off+n > len(chunks[ci]) {
			return nil, false
		}
		out := chunks[ci][off : off+n]
		off += n
		return out, true
	}

	out := make([]string, 0, unique)
	for len(out) < unique {
		hdr, ok := readBytes(3)
		if !ok {
			break
		}
		cch := int(binary.LittleEndian.Uint16(hdr[0:2]))
		flags := hdr[2]
		utf16le := flags&0x01 != 0
		var rtRuns, extBytes int
		if flags&0x08 != 0 {
			if b, ok := readBytes(2); ok {
				rtRuns = int(binary.LittleEndian.Uint16(b))
			}
		}
		if flags&0x04 != 0 {
			if b, ok := readBytes(4); ok {
				extBytes = int(binary.LittleEndian.Uint32(b))
			}
		}
		u16 := make([]uint16, 0, cch)
		for len(u16) < cch {
			if ci >= len(chunks) {
				break
			}
			if off >= len(chunks[ci]) {
				ci++
				off = 0
				if ci >= len(chunks) || len(chunks[ci]) == 0 {
					break
				}
				utf16le = chunks[ci][0]&0x01 != 0
				off = 1
			}
			if utf16le {
				if off+2 > len(chunks[ci]) {
					off = len(chunks[ci])
					continue
				}
				u16 = append(u16, binary.LittleEndian.Uint16(chunks[ci][off:off+2]))
				off += 2
			} else {
				u16 = append(u16, uint16(chunks[ci][off]))
				off++
			}
		}
		// Skip rich-text runs and phonetic data if present.
		skip := rtRuns*4 + extBytes
		for skip > 0 && ci < len(chunks) {
			avail := len(chunks[ci]) - off
			if avail <= 0 {
				ci++
				off = 0
				continue
			}
			step := min(skip, avail)
			off += step
			skip -= step
		}
		out = append(out, string(utf16.Decode(u16)))
	}
	return out
}

func decodeRK(rk uint32) float64 {
	var v float64
	if rk&0x02 != 0 {
		v = float64(int32(rk) >> 2)
	} else {
		bits := uint64(rk&0xFFFFFFFC) << 32
		v = math.Float64frombits(bits)
	}
	if rk&0x01 != 0 {
		v /= 100
	}
	return v
}
