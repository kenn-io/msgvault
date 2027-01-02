//go:build ignore

// Command gen generates strictly synthetic PST test fixtures (sample.pst and
// 32-bit.pst) using only RFC-reserved example domains so no third-party mail
// or personal data is committed to the repository.
//
// Run from the repository root:
//
//	go run ./internal/pst/testdata/gen.go
package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf16"

	pstlib "github.com/mooijtech/go-pst/v6/pkg"
)

func main() {
	outDir := filepath.Join("internal", "pst", "testdata")
	if err := os.WriteFile(filepath.Join(outDir, "sample.pst"), buildSampleUnicodePST(), 0o644); err != nil {
		log.Fatalf("write sample.pst: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outDir, "32-bit.pst"), buildEmptyANSI32PST(), 0o644); err != nil {
		log.Fatalf("write 32-bit.pst: %v", err)
	}
	fmt.Println("generated synthetic PST fixtures in", outDir)
}

// MS-PST compressible encryption substitution table (forward encoding, inverse
// of go-pst's DecodeCompressibleEncryption).
var encodePermute = func() [256]byte {
	var inv [256]byte
	alpha := make([]byte, 256)
	for i := range alpha {
		alpha[i] = byte(i)
	}
	dec := new(pstlib.HeapOnNodeReader).DecodeCompressibleEncryption(alpha)
	for encByte, plainByte := range dec {
		inv[plainByte] = byte(encByte)
	}
	return inv
}()

func permuteBytes(src []byte) []byte {
	out := make([]byte, len(src))
	for i, b := range src {
		out[i] = encodePermute[b]
	}
	return out
}

func utf16LE(s string) []byte {
	u := utf16.Encode([]rune(s))
	buf := make([]byte, len(u)*2)
	for i, v := range u {
		binary.LittleEndian.PutUint16(buf[i*2:], v)
	}
	return buf
}

// toFiletime converts UTC time to Windows FILETIME (100-ns intervals since 1601-01-01).
func toFiletime(t time.Time) uint64 {
	const epochDiffSeconds = 11644473600
	secs := t.UTC().Unix() + epochDiffSeconds
	return uint64(secs)*10_000_000 + uint64(t.UTC().Nanosecond()/100)
}

// ---------- Heap-on-Node / PC / TC builders ----------

type hnBuilder struct {
	clientSig byte
	allocs    [][]byte
}

func newHN(clientSig byte) *hnBuilder {
	return &hnBuilder{clientSig: clientSig}
}

// alloc adds a heap allocation and returns its 1-based HID ((index << 5) | 0).
func (h *hnBuilder) alloc(data []byte) uint32 {
	h.allocs = append(h.allocs, append([]byte(nil), data...))
	idx := uint32(len(h.allocs))
	return idx << 5
}

func (h *hnBuilder) bytes() []byte {
	var buf bytes.Buffer
	// 12-byte HN header: ibHnpm(2), bSig(1)=0xEC, bClientSig(1), hidUserRoot(4), rgbFillLevel(4)
	buf.Write(make([]byte, 12))
	offsets := make([]uint16, len(h.allocs)+1)
	for i, a := range h.allocs {
		offsets[i] = uint16(buf.Len())
		buf.Write(a)
	}
	offsets[len(h.allocs)] = uint16(buf.Len())
	pageMapOff := uint16(buf.Len())

	// HNPAGEMAP: cAlloc(2), cFree(2), rgibAlloc[cAlloc+1](2 each)
	var pm bytes.Buffer
	_ = binary.Write(&pm, binary.LittleEndian, uint16(len(h.allocs)))
	_ = binary.Write(&pm, binary.LittleEndian, uint16(0))
	for _, off := range offsets {
		_ = binary.Write(&pm, binary.LittleEndian, off)
	}
	buf.Write(pm.Bytes())

	out := buf.Bytes()
	if len(out) > 8176 {
		panic(fmt.Sprintf("HN block exceeds 8176 bytes: %d", len(out)))
	}
	binary.LittleEndian.PutUint16(out[0:2], pageMapOff)
	out[2] = 0xEC
	out[3] = h.clientSig
	binary.LittleEndian.PutUint32(out[4:8], 0x20) // hidUserRoot = alloc 1
	return out
}

type propSpec struct {
	id   uint16
	typ  pstlib.PropertyType
	val  []byte // raw bytes: inline for <=4 fixed types, else stored in HN or subnode
	hnid uint32 // optional pre-assigned external/subnode HNID
}

func propString(id uint16, s string) propSpec {
	return propSpec{id: id, typ: pstlib.PropertyTypeString, val: utf16LE(s)}
}

func propBinary(id uint16, b []byte) propSpec {
	return propSpec{id: id, typ: pstlib.PropertyTypeBinary, val: b}
}

func propInt32(id uint16, v int32) propSpec {
	b := make([]byte, 4)
	binary.LittleEndian.PutUint32(b, uint32(v))
	return propSpec{id: id, typ: pstlib.PropertyTypeInteger32, val: b}
}

func propTime(id uint16, t time.Time) propSpec {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint64(b, toFiletime(t))
	return propSpec{id: id, typ: pstlib.PropertyTypeTime, val: b}
}

func buildPC(props []propSpec) []byte {
	hn := newHN(0xBC)
	// Alloc 1 (0x20): BTHHEADER (8 bytes), pointing to Alloc 2 (0x40)
	bthHdr := []byte{0xB5, 2, 6, 0, 0x40, 0, 0, 0}
	hn.alloc(bthHdr)
	// Reserve Alloc 2 (0x40) for the BTH records
	hn.alloc(nil)

	sorted := append([]propSpec(nil), props...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].id < sorted[j].id })

	var recs bytes.Buffer
	for _, p := range sorted {
		var rec [8]byte
		binary.LittleEndian.PutUint16(rec[0:2], p.id)
		binary.LittleEndian.PutUint16(rec[2:4], uint16(p.typ))
		sz := p.typ.GetDataSize()
		switch {
		case p.hnid != 0:
			binary.LittleEndian.PutUint32(rec[4:8], p.hnid)
		case sz != -1 && sz <= 4:
			copy(rec[4:8], p.val)
		default:
			hid := hn.alloc(p.val)
			binary.LittleEndian.PutUint32(rec[4:8], hid)
		}
		recs.Write(rec[:])
	}
	hn.allocs[1] = recs.Bytes()
	return hn.bytes()
}

type tcCol struct {
	id   uint16
	typ  pstlib.PropertyType
	size uint8 // cell bytes in row (4 for int32/HNID, 1 for bool)
}

type tcCell struct {
	present bool
	inline  []byte // for fixed <= 8 bytes
	varData []byte // allocated on HN; cell stores HID
}

func buildTC(cols []tcCol, rows [][]tcCell) []byte {
	hn := newHN(0x7C)
	// Alloc 1 (0x20): TCINFO
	hn.alloc(nil)
	// Alloc 2 (0x40): Row Matrix
	hn.alloc(nil)

	// Compute column offsets within a row: 4-byte cols first, then 1-byte cols, then CEB.
	var dataOff uint16
	offsets := make([]uint16, len(cols))
	for i, c := range cols {
		offsets[i] = dataOff
		dataOff += uint16(c.size)
	}
	cebOff := dataOff
	cebSize := uint16((len(cols) + 7) / 8)
	rowSize := cebOff + cebSize

	var matrix bytes.Buffer
	for _, row := range rows {
		rowBuf := make([]byte, rowSize)
		for ci, col := range cols {
			cell := row[ci]
			if !cell.present {
				continue
			}
			// Set CEB bit (MSB-first within byte)
			rowBuf[cebOff+uint16(ci/8)] |= 1 << (7 - uint(ci%8))
			if col.typ.GetDataSize() != -1 && col.size <= 8 {
				copy(rowBuf[offsets[ci]:offsets[ci]+uint16(col.size)], cell.inline)
			} else {
				hid := hn.alloc(cell.varData)
				binary.LittleEndian.PutUint32(rowBuf[offsets[ci]:offsets[ci]+4], hid)
			}
		}
		matrix.Write(rowBuf)
	}
	hn.allocs[1] = matrix.Bytes()

	var info bytes.Buffer
	info.WriteByte(0x7C)
	info.WriteByte(uint8(len(cols)))
	_ = binary.Write(&info, binary.LittleEndian, uint16(0))       // TCI_4b
	_ = binary.Write(&info, binary.LittleEndian, uint16(0))       // TCI_2b
	_ = binary.Write(&info, binary.LittleEndian, cebOff)          // TCI_1b (CEB offset)
	_ = binary.Write(&info, binary.LittleEndian, rowSize)         // TCI_bm (row size)
	_ = binary.Write(&info, binary.LittleEndian, uint32(0))       // hidRowIndex
	_ = binary.Write(&info, binary.LittleEndian, uint32(0x00040)) // hnidRows = Alloc 2
	_ = binary.Write(&info, binary.LittleEndian, uint32(0))       // hidIndex
	for i, c := range cols {
		_ = binary.Write(&info, binary.LittleEndian, uint16(c.typ))
		_ = binary.Write(&info, binary.LittleEndian, c.id)
		_ = binary.Write(&info, binary.LittleEndian, offsets[i])
		info.WriteByte(c.size)
		info.WriteByte(uint8(i)) // iBit
	}
	hn.allocs[0] = info.Bytes()
	return hn.bytes()
}

// ---------- Unicode 64-bit PST writer ----------

type bbtEntry struct {
	bid  uint64
	ib   uint64
	size uint16
}

type nbtEntry struct {
	nid       uint64
	bidData   uint64
	bidSub    uint64
	nidParent uint32
}

type subnodeEntry struct {
	nid     uint64
	bidData uint64
	bidSub  uint64
}

type pstWriter struct {
	buf     bytes.Buffer
	nextBID uint64
	bbt     []bbtEntry
	nbt     []nbtEntry
}

func newPSTWriter() *pstWriter {
	w := &pstWriter{nextBID: 4}
	// Reserve 4096 bytes for the header (pstArchiveFingerprint hashes first 4 KiB).
	w.buf.Write(make([]byte, 4096))
	return w
}

func (w *pstWriter) align(n int) {
	if rem := w.buf.Len() % n; rem != 0 {
		w.buf.Write(make([]byte, n-rem))
	}
}

func (w *pstWriter) addDataBlock(raw []byte) uint64 {
	w.align(64)
	bid := w.nextBID
	w.nextBID += 4 // bit 1 = 0 (external data block)
	ib := uint64(w.buf.Len())
	w.buf.Write(permuteBytes(raw))
	// 16-byte Unicode block trailer (zeros are fine; go-pst doesn't check CRC)
	w.buf.Write(make([]byte, 16))
	w.bbt = append(w.bbt, bbtEntry{bid: bid, ib: ib, size: uint16(len(raw))})
	return bid
}

func (w *pstWriter) addInternalBlock(raw []byte) uint64 {
	w.align(64)
	bid := w.nextBID | 2 // bit 1 = 1 (internal block: SLBLOCK / XBLOCK)
	w.nextBID += 4
	ib := uint64(w.buf.Len())
	w.buf.Write(raw) // internal blocks are NOT encrypted
	w.buf.Write(make([]byte, 16))
	w.bbt = append(w.bbt, bbtEntry{bid: bid, ib: ib, size: uint16(len(raw))})
	return bid
}

func (w *pstWriter) addSLBlock(entries []subnodeEntry) uint64 {
	var b bytes.Buffer
	b.WriteByte(2) // btype SLBLOCK
	b.WriteByte(0) // cLevel = 0
	_ = binary.Write(&b, binary.LittleEndian, uint16(len(entries)))
	_ = binary.Write(&b, binary.LittleEndian, uint32(0)) // padding
	for _, e := range entries {
		_ = binary.Write(&b, binary.LittleEndian, e.nid)
		_ = binary.Write(&b, binary.LittleEndian, e.bidData)
		_ = binary.Write(&b, binary.LittleEndian, e.bidSub)
	}
	return w.addInternalBlock(b.Bytes())
}

func (w *pstWriter) addNode(nid, bidData, bidSub uint64, parent uint32) {
	w.nbt = append(w.nbt, nbtEntry{nid: nid, bidData: bidData, bidSub: bidSub, nidParent: parent})
}

func (w *pstWriter) writeBTreePages(entries [][]byte, entrySize uint8, keyOf func([]byte) uint64) uint64 {
	maxPerLeaf := 488 / int(entrySize)
	type pageRef struct {
		key uint64
		ib  uint64
	}
	var leaves []pageRef
	for i := 0; i < len(entries); i += maxPerLeaf {
		end := min(i+maxPerLeaf, len(entries))
		chunk := entries[i:end]
		w.align(512)
		ib := uint64(w.buf.Len())
		page := make([]byte, 512)
		for j, e := range chunk {
			copy(page[j*int(entrySize):], e)
		}
		page[488] = uint8(len(chunk))
		page[489] = uint8(maxPerLeaf)
		page[490] = entrySize
		page[491] = 0 // leaf
		w.buf.Write(page)
		leaves = append(leaves, pageRef{key: keyOf(chunk[0]), ib: ib})
	}
	if len(leaves) == 1 {
		return leaves[0].ib
	}
	// Single branch level (supports up to 20 leaf pages = 300+ entries).
	if len(leaves) > 20 {
		panic(fmt.Sprintf("too many leaf pages: %d", len(leaves)))
	}
	w.align(512)
	rootIB := uint64(w.buf.Len())
	page := make([]byte, 512)
	for i, lf := range leaves {
		off := i * 24
		binary.LittleEndian.PutUint64(page[off:off+8], lf.key)
		binary.LittleEndian.PutUint64(page[off+8:off+16], 0)
		binary.LittleEndian.PutUint64(page[off+16:off+24], lf.ib)
	}
	page[488] = uint8(len(leaves))
	page[489] = 20
	page[490] = 24
	page[491] = 1 // branch level 1
	w.buf.Write(page)
	return rootIB
}

func (w *pstWriter) finalize() []byte {
	sort.Slice(w.nbt, func(i, j int) bool { return w.nbt[i].nid < w.nbt[j].nid })
	sort.Slice(w.bbt, func(i, j int) bool { return w.bbt[i].bid < w.bbt[j].bid })

	nbtRaw := make([][]byte, len(w.nbt))
	for i, e := range w.nbt {
		b := make([]byte, 32)
		binary.LittleEndian.PutUint64(b[0:8], e.nid)
		binary.LittleEndian.PutUint64(b[8:16], e.bidData)
		binary.LittleEndian.PutUint64(b[16:24], e.bidSub)
		binary.LittleEndian.PutUint32(b[24:28], e.nidParent)
		nbtRaw[i] = b
	}
	bbtRaw := make([][]byte, len(w.bbt))
	for i, e := range w.bbt {
		b := make([]byte, 24)
		binary.LittleEndian.PutUint64(b[0:8], e.bid)
		binary.LittleEndian.PutUint64(b[8:16], e.ib)
		binary.LittleEndian.PutUint16(b[16:18], e.size)
		binary.LittleEndian.PutUint16(b[18:20], 2)
		bbtRaw[i] = b
	}

	nbtRoot := w.writeBTreePages(nbtRaw, 32, func(b []byte) uint64 { return binary.LittleEndian.Uint64(b[0:8]) })
	bbtRoot := w.writeBTreePages(bbtRaw, 24, func(b []byte) uint64 { return binary.LittleEndian.Uint64(b[0:8]) })

	out := w.buf.Bytes()
	copy(out[0:4], "!BDN")
	copy(out[8:10], "SM")
	binary.LittleEndian.PutUint16(out[10:12], 23) // Unicode 64-bit
	binary.LittleEndian.PutUint32(out[40:44], 1)  // dwUnique
	binary.LittleEndian.PutUint64(out[224:232], nbtRoot)
	binary.LittleEndian.PutUint64(out[240:248], bbtRoot)
	out[513] = 1 // EncryptionTypePermute
	return out
}

// ---------- Synthetic sample.pst contents ----------

type synthRecipient struct {
	kind  int32 // 1=To, 2=Cc, 3=Bcc
	name  string
	email string
}

type synthAttachment struct {
	filename  string
	mimeType  string
	contentID string
	content   []byte
}

type synthMessage struct {
	nid         uint64
	subject     string
	senderName  string
	senderEmail string
	displayTo   string
	toHeader    string
	sentAt      time.Time
	messageID   string
	bodyText    string
	bodyHTML    string
	recipients  []synthRecipient
	attachments []synthAttachment
}

func makeHTML(title, detail string) string {
	var b strings.Builder
	b.WriteString("<!DOCTYPE html><html><head><meta charset=\"utf-8\"><title>")
	b.WriteString(title)
	b.WriteString("</title></head><body><h1>")
	b.WriteString(title)
	b.WriteString("</h1><p>")
	b.WriteString(detail)
	b.WriteString("</p>")
	// Pad beyond 512 bytes so MaxBodyBytes(512) triggers on every HTML message,
	// while keeping every non-attachment message well below 8192 bytes.
	for i := range 6 {
		fmt.Fprintf(&b, "<p>Synthetic test paragraph %d for archive parser and importer verification on example.com.</p>", i+1)
	}
	b.WriteString("</body></html>")
	return b.String()
}

func addFolderNode(w *pstWriter, folderNID uint64, name string, subFolders []subFolderRow, msgNIDs []uint64) {
	// Folder PC
	pc := buildPC([]propSpec{
		propString(12289, name),
		propInt32(13826, int32(len(msgNIDs))),
	})
	w.addNode(folderNID, w.addDataBlock(pc), 0, 0)

	// Subfolder hierarchy table (folderNID + 11)
	if len(subFolders) > 0 {
		cols := []tcCol{
			{id: 12289, typ: pstlib.PropertyTypeString, size: 4},
			{id: 26610, typ: pstlib.PropertyTypeInteger32, size: 4},
			{id: 13826, typ: pstlib.PropertyTypeInteger32, size: 4},
			{id: 13834, typ: pstlib.PropertyTypeBoolean, size: 1},
		}
		rows := make([][]tcCell, len(subFolders))
		for i, sf := range subFolders {
			nidBytes := make([]byte, 4)
			binary.LittleEndian.PutUint32(nidBytes, uint32(sf.nid))
			cntBytes := make([]byte, 4)
			binary.LittleEndian.PutUint32(cntBytes, uint32(sf.msgCount))
			var hasSub byte
			if sf.hasSubFolders {
				hasSub = 1
			}
			rows[i] = []tcCell{
				{present: true, varData: utf16LE(sf.name)},
				{present: true, inline: nidBytes},
				{present: true, inline: cntBytes},
				{present: true, inline: []byte{hasSub}},
			}
		}
		w.addNode(folderNID+11, w.addDataBlock(buildTC(cols, rows)), 0, 0)
	}

	// Contents table (folderNID + 12)
	if len(msgNIDs) > 0 {
		cols := []tcCol{{id: 26610, typ: pstlib.PropertyTypeInteger32, size: 4}}
		rows := make([][]tcCell, len(msgNIDs))
		for i, mnid := range msgNIDs {
			b := make([]byte, 4)
			binary.LittleEndian.PutUint32(b, uint32(mnid))
			rows[i] = []tcCell{{present: true, inline: b}}
		}
		w.addNode(folderNID+12, w.addDataBlock(buildTC(cols, rows)), 0, 0)
	}
}

type subFolderRow struct {
	nid           uint64
	name          string
	msgCount      int32
	hasSubFolders bool
}

func addMessageNode(w *pstWriter, m synthMessage) {
	headers := fmt.Sprintf(
		"From: %s <%s>\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n",
		m.senderName, m.senderEmail, m.toHeader, m.subject,
		m.sentAt.UTC().Format(time.RFC1123Z), m.messageID,
	)

	var flags int32 = 1 // MSGFLAG_READ
	if len(m.attachments) > 0 {
		flags |= 0x10 // MSGFLAG_HASATTACH
	}

	props := []propSpec{
		propString(26, "IPM.Note"),
		propString(55, m.subject),
		propTime(57, m.sentAt),
		propString(125, headers),
		propString(3098, m.senderName),
		propString(3102, "SMTP"),
		propString(3103, m.senderEmail),
		propString(3588, m.displayTo),
		propTime(3590, m.sentAt),
		propInt32(3591, flags),
		propString(4149, m.messageID),
		propTime(12295, m.sentAt),
		propInt32(16350, 65001),
	}
	if m.bodyText != "" {
		props = append(props, propString(4096, m.bodyText))
	}
	if m.bodyHTML != "" {
		props = append(props, propBinary(4115, []byte(m.bodyHTML)))
	}

	var subnodes []subnodeEntry

	// Recipient table subnode (0x692)
	if len(m.recipients) > 0 {
		rcols := []tcCol{
			{id: 0x0C15, typ: pstlib.PropertyTypeInteger32, size: 4},
			{id: 0x3001, typ: pstlib.PropertyTypeString, size: 4},
			{id: 0x39FE, typ: pstlib.PropertyTypeString, size: 4},
			{id: 0x3003, typ: pstlib.PropertyTypeString, size: 4},
		}
		rrows := make([][]tcCell, len(m.recipients))
		for i, r := range m.recipients {
			kb := make([]byte, 4)
			binary.LittleEndian.PutUint32(kb, uint32(r.kind))
			rrows[i] = []tcCell{
				{present: true, inline: kb},
				{present: true, varData: utf16LE(r.name)},
				{present: true, varData: utf16LE(r.email)},
				{present: true, varData: utf16LE(r.email)},
			}
		}
		subnodes = append(subnodes, subnodeEntry{
			nid:     0x692,
			bidData: w.addDataBlock(buildTC(rcols, rrows)),
		})
	}

	// Attachment table subnode (0x671 = 1649) + attachment object subnodes
	if len(m.attachments) > 0 {
		acols := []tcCol{{id: 26610, typ: pstlib.PropertyTypeInteger32, size: 4}}
		arows := make([][]tcCell, len(m.attachments))
		for i, a := range m.attachments {
			attNID := uint64(((i + 1) << 5) | 5) // IdentifierTypeAttachment = 5
			b := make([]byte, 4)
			binary.LittleEndian.PutUint32(b, uint32(attNID))
			arows[i] = []tcCell{{present: true, inline: b}}

			// Store attachment binary payload in a subnode so the attachment PC stays small.
			const dataSubNID uint32 = 0x00010001
			attSubBID := w.addSLBlock([]subnodeEntry{{
				nid:     uint64(dataSubNID),
				bidData: w.addDataBlock(a.content),
			}})
			attPC := buildPC([]propSpec{
				propInt32(3616, int32(len(a.content))),
				{id: 14081, typ: pstlib.PropertyTypeBinary, hnid: dataSubNID},
				propString(14084, a.filename),
				propInt32(14085, 1), // ATTACH_BY_VALUE
				propString(14087, a.filename),
				propString(14094, a.mimeType),
				propString(14098, a.contentID),
			})
			subnodes = append(subnodes, subnodeEntry{
				nid:     attNID,
				bidData: w.addDataBlock(attPC),
				bidSub:  attSubBID,
			})
		}
		subnodes = append(subnodes, subnodeEntry{
			nid:     1649,
			bidData: w.addDataBlock(buildTC(acols, arows)),
		})
	}

	var bidSub uint64
	if len(subnodes) > 0 {
		bidSub = w.addSLBlock(subnodes)
	}
	w.addNode(m.nid, w.addDataBlock(buildPC(props)), bidSub, 0)
}

func buildSampleUnicodePST() []byte {
	w := newPSTWriter()

	// Special nodes required by go-pst: MessageStore (33) and NameToIDMap (97).
	w.addNode(33, w.addDataBlock(buildPC([]propSpec{
		propString(12289, "Synthetic Archive"),
	})), 0, 0)
	w.addNode(97, w.addDataBlock(buildPC([]propSpec{
		propBinary(2, nil),
		propBinary(3, nil),
		propBinary(4, nil),
	})), 0, 0)

	baseTime := time.Date(2024, 3, 6, 16, 19, 13, 0, time.UTC)

	drafts := []synthMessage{
		{
			nid:         2097188,
			subject:     "Quarterly roadmap review",
			senderName:  "Support Team",
			senderEmail: "support@example.com",
			displayTo:   "Team",
			toHeader:    "Team <team@example.org>",
			sentAt:      baseTime,
			messageID:   "<draft-1@example.com>",
			bodyHTML:    makeHTML("Quarterly roadmap review", "Draft notes for the quarterly roadmap review."),
			recipients: []synthRecipient{
				{kind: 1, name: "Team", email: "team@example.org"},
			},
		},
		{
			nid:         2097220,
			subject:     "",
			senderName:  "Support Team",
			senderEmail: "support@example.com",
			displayTo:   "Team",
			toHeader:    "Team <team@example.org>",
			sentAt:      baseTime.Add(1 * time.Hour),
			messageID:   "<draft-2@example.com>",
			bodyHTML:    makeHTML("Untitled draft", "Draft body without a subject line."),
			recipients: []synthRecipient{
				{kind: 1, name: "Team", email: "team@example.org"},
			},
		},
		{
			nid:         2097252,
			subject:     "Release 2.5.0",
			senderName:  "Support Team",
			senderEmail: "support@example.com",
			displayTo:   "Team",
			toHeader:    "Team <team@example.org>",
			sentAt:      baseTime.Add(2 * time.Hour),
			messageID:   "<draft-3@example.com>",
			bodyHTML:    makeHTML("Release 2.5.0", "Draft release announcement for version 2.5.0."),
			recipients: []synthRecipient{
				{kind: 1, name: "Team", email: "team@example.org"},
			},
		},
		{
			nid:         2097284,
			subject:     "[TEST] Release 2.5.0",
			senderName:  "Support Team",
			senderEmail: "support@example.com",
			displayTo:   "QA List",
			toHeader:    "QA List <qa@example.org>",
			sentAt:      baseTime.Add(3 * time.Hour),
			messageID:   "<draft-4@example.com>",
			bodyHTML:    makeHTML("[TEST] Release 2.5.0", "Test draft of the 2.5.0 release announcement."),
			recipients: []synthRecipient{
				{kind: 1, name: "QA List", email: "qa@example.org"},
			},
		},
		{
			nid:         2097316,
			subject:     "",
			senderName:  "Support Team",
			senderEmail: "support@example.com",
			displayTo:   "Team",
			toHeader:    "Team <team@example.org>",
			sentAt:      baseTime.Add(4 * time.Hour),
			messageID:   "<draft-5@example.com>",
			bodyHTML:    makeHTML("Second untitled draft", "Second synthetic untitled draft body."),
			recipients: []synthRecipient{
				{kind: 1, name: "Team", email: "team@example.org"},
			},
		},
		{
			nid:         2097348,
			subject:     "",
			senderName:  "Support Team",
			senderEmail: "support@example.com",
			displayTo:   "Team",
			toHeader:    "Team <team@example.org>",
			sentAt:      baseTime.Add(5 * time.Hour),
			messageID:   "<draft-6@example.com>",
			bodyHTML:    makeHTML("Third untitled draft", "Third synthetic untitled draft body."),
			recipients: []synthRecipient{
				{kind: 1, name: "Team", email: "team@example.org"},
			},
		},
	}

	sentSubjects := []struct {
		nid     uint64
		subject string
	}{
		{2097380, "Quarterly roadmap review"},
		{2097412, "Release 2.5.0"},
		{2097444, "[TEST] Release 2.5.0"},
		{2097476, "Release 2.4.1"},
		{2097508, "Status update"},
		{2097540, "Scheduled maintenance notice"},
		{2097572, "Account checklist"},
		{2097604, "Release 2.4.0 HOTFIX"},
		{2097636, "Release 2.4.0"},
		{2097668, "Release 2.3.9"},
		{2097700, "test"},
	}

	var sent []synthMessage
	for i, s := range sentSubjects {
		msg := synthMessage{
			nid:         s.nid,
			subject:     s.subject,
			senderName:  "Support Team",
			senderEmail: "support@example.com",
			displayTo:   "Team",
			toHeader:    "Team <team@example.org>",
			sentAt:      baseTime.Add(time.Duration(10+i) * time.Hour),
			messageID:   fmt.Sprintf("<sent-%d@example.com>", i+1),
			recipients: []synthRecipient{
				{kind: 1, name: "Team", email: "team@example.org"},
			},
		}
		switch s.nid {
		case 2097540:
			// Keep the HTML body under 2000 bytes so ExtractMessage succeeds and
			// ReadAttachments runs under MaxMessageBytes=2000, while headers plus
			// MIME framing push the built message over 2000 bytes (and attachments
			// push it over onlyImportantTooLarge=8192).
			msg.bodyHTML = makeHTML(s.subject, strings.Repeat("Scheduled maintenance window notice with inline diagrams for example.com. ", 14))
			// Include a Bcc recipient whose UTF-16LE address is 46 bytes (23 chars)
			// so String8 recipient-table tests can patch it in place.
			msg.recipients = append(msg.recipients, synthRecipient{
				kind:  3,
				name:  "Audit Copy",
				email: "archive-bcc@example.org",
			})
			msg.attachments = []synthAttachment{
				{
					filename:  "banner.png",
					mimeType:  "image/png",
					contentID: "banner@example.com",
					content:   bytes.Repeat([]byte("SYNTHETIC-PNG-BANNER-DATA-"), 150), // 3900 bytes
				},
				{
					filename:  "diagram.png",
					mimeType:  "image/png",
					contentID: "diagram@example.com",
					content:   bytes.Repeat([]byte("SYNTHETIC-PNG-DIAGRAM-DATA"), 150), // 3900 bytes
				},
			}
		case 2097668:
			// Unique named recipient without '@' in DisplayTo so tests that pick
			// the last such message find exactly one hit.
			msg.displayTo = "Jordan Lee"
			msg.toHeader = "Jordan Lee <jordan@example.org>"
			msg.recipients = []synthRecipient{
				{kind: 1, name: "Jordan Lee", email: "jordan@example.org"},
			}
			msg.bodyHTML = makeHTML(s.subject, fmt.Sprintf("Synthetic sent message #%d for PST import testing.", i+1))
		case 2097700:
			msg.displayTo = "sam@example.org"
			msg.toHeader = "sam@example.org"
			msg.bodyText = "hello\n"
			msg.recipients = []synthRecipient{
				{kind: 1, name: "Sam", email: "sam@example.org"},
			}
		default:
			msg.bodyHTML = makeHTML(s.subject, fmt.Sprintf("Synthetic sent message #%d for PST import testing.", i+1))
		}
		sent = append(sent, msg)
	}

	var draftNIDs, sentNIDs []uint64
	for _, m := range drafts {
		addMessageNode(w, m)
		draftNIDs = append(draftNIDs, m.nid)
	}
	for _, m := range sent {
		addMessageNode(w, m)
		sentNIDs = append(sentNIDs, m.nid)
	}

	const (
		rootNID   uint64 = 290   // IdentifierRootFolder
		topNID    uint64 = 32802 // Top of Personal Folders
		searchNID uint64 = 32834 // Search Root
		draftsNID uint64 = 33058 // Drafts
		sentNID   uint64 = 33346 // Sent Messages
		spamNID   uint64 = 8739  // IdentifierTypeSearchFolder (8739 & 0x1F == 3)
	)

	addFolderNode(w, draftsNID, "Drafts", nil, draftNIDs)
	addFolderNode(w, sentNID, "Sent Messages", nil, sentNIDs)
	addFolderNode(w, topNID, "Top of Personal Folders", []subFolderRow{
		{nid: draftsNID, name: "Drafts", msgCount: int32(len(draftNIDs)), hasSubFolders: false},
		{nid: sentNID, name: "Sent Messages", msgCount: int32(len(sentNIDs)), hasSubFolders: false},
	}, nil)
	addFolderNode(w, searchNID, "Search Root", nil, nil)
	addFolderNode(w, spamNID, "SPAM Search Folder 2", nil, nil)
	addFolderNode(w, rootNID, "ROOT_FOLDER", []subFolderRow{
		{nid: topNID, name: "Top of Personal Folders", msgCount: 0, hasSubFolders: true},
		{nid: searchNID, name: "Search Root", msgCount: 0, hasSubFolders: false},
		{nid: spamNID, name: "SPAM Search Folder 2", msgCount: 0, hasSubFolders: false},
	}, nil)

	return w.finalize()
}

// ---------- Synthetic 32-bit ANSI PST writer ----------

func buildEmptyANSI32PST() []byte {
	var buf bytes.Buffer
	buf.Write(make([]byte, 4096))

	type ansiBBT struct {
		bid  uint32
		ib   uint32
		size uint16
	}
	type ansiNBT struct {
		nid     uint32
		bidData uint32
	}
	var bbt []ansiBBT
	var nbt []ansiNBT
	nextBID := uint32(4)

	addBlock := func(raw []byte) uint32 {
		if rem := buf.Len() % 64; rem != 0 {
			buf.Write(make([]byte, 64-rem))
		}
		bid := nextBID
		nextBID += 4
		ib := uint32(buf.Len())
		buf.Write(permuteBytes(raw))
		buf.Write(make([]byte, 12)) // ANSI block trailer
		bbt = append(bbt, ansiBBT{bid: bid, ib: ib, size: uint16(len(raw))})
		return bid
	}

	// Add a 2-row ANSI subfolder hierarchy table (290 + 11 = 301) using
	// PropertyTypeString8 folder names, matching real 32-bit ANSI PST files
	// where go-pst's Unicode GetString fails per subfolder row.
	ansiSubCols := []tcCol{
		{id: 12289, typ: pstlib.PropertyTypeString8, size: 4},
		{id: 26610, typ: pstlib.PropertyTypeInteger32, size: 4},
		{id: 13826, typ: pstlib.PropertyTypeInteger32, size: 4},
		{id: 13834, typ: pstlib.PropertyTypeBoolean, size: 1},
	}
	makeSubRow := func(nid uint32, name string) []tcCell {
		nidB := make([]byte, 4)
		binary.LittleEndian.PutUint32(nidB, nid)
		cntB := make([]byte, 4)
		return []tcCell{
			{present: true, varData: []byte(name)},
			{present: true, inline: nidB},
			{present: true, inline: cntB},
			{present: true, inline: []byte{0}},
		}
	}
	ansiSubTable := buildTC(ansiSubCols, [][]tcCell{
		makeSubRow(32802, "Top of Personal Folders"),
		makeSubRow(32834, "Search Root"),
	})

	nbt = append(nbt,
		ansiNBT{nid: 33, bidData: addBlock(buildPC([]propSpec{propString(12289, "Synthetic 32-bit Archive")}))},
		ansiNBT{nid: 97, bidData: addBlock(buildPC([]propSpec{propBinary(2, nil), propBinary(3, nil), propBinary(4, nil)}))},
		ansiNBT{nid: 290, bidData: addBlock(buildPC([]propSpec{propString(12289, "ROOT_FOLDER")}))},
		ansiNBT{nid: 301, bidData: addBlock(ansiSubTable)},
	)

	align512 := func() {
		if rem := buf.Len() % 512; rem != 0 {
			buf.Write(make([]byte, 512-rem))
		}
	}

	// NBT leaf page (entry size 16 bytes)
	align512()
	nbtOff := uint32(buf.Len())
	nbtPage := make([]byte, 512)
	for i, e := range nbt {
		off := i * 16
		binary.LittleEndian.PutUint32(nbtPage[off:off+4], e.nid)
		binary.LittleEndian.PutUint32(nbtPage[off+4:off+8], e.bidData)
	}
	nbtPage[496] = uint8(len(nbt))
	nbtPage[497] = 31
	nbtPage[498] = 16
	nbtPage[499] = 0
	buf.Write(nbtPage)

	// BBT leaf page (entry size 12 bytes)
	align512()
	bbtOff := uint32(buf.Len())
	bbtPage := make([]byte, 512)
	for i, e := range bbt {
		off := i * 12
		binary.LittleEndian.PutUint32(bbtPage[off:off+4], e.bid)
		binary.LittleEndian.PutUint32(bbtPage[off+4:off+8], e.ib)
		binary.LittleEndian.PutUint16(bbtPage[off+8:off+10], e.size)
		binary.LittleEndian.PutUint16(bbtPage[off+10:off+12], 2)
	}
	bbtPage[496] = uint8(len(bbt))
	bbtPage[497] = 41
	bbtPage[498] = 12
	bbtPage[499] = 0
	buf.Write(bbtPage)

	out := buf.Bytes()
	copy(out[0:4], "!BDN")
	copy(out[8:10], "SM")
	binary.LittleEndian.PutUint16(out[10:12], 14) // ANSI 32-bit
	binary.LittleEndian.PutUint32(out[40:44], 1)
	binary.LittleEndian.PutUint32(out[188:192], nbtOff)
	binary.LittleEndian.PutUint32(out[196:200], bbtOff)
	out[461] = 1 // EncryptionTypePermute
	return out
}
