package sqlite

import (
	"encoding/binary"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestInspectDatabaseMetadataIncludesSchemaRecords(t *testing.T) {
	t.Parallel()

	t.Run("sample_db", func(t *testing.T) {
		t.Parallel()

		inspector, err := Open(fixturePath("sample.db"))
		if err != nil {
			t.Fatalf("Open returned error: %v", err)
		}
		defer inspector.Close()

		metadata, err := inspector.InspectDatabaseMetadata()
		if err != nil {
			t.Fatalf("InspectDatabaseMetadata returned error: %v", err)
		}

		if metadata.Path != fixturePath("sample.db") {
			t.Fatalf("Path = %q, want %q", metadata.Path, fixturePath("sample.db"))
		}
		if len(metadata.SchemaRecords) != 3 {
			t.Fatalf("len(SchemaRecords) = %d, want 3", len(metadata.SchemaRecords))
		}

		assertSchemaRecord(t, metadata.SchemaRecords[0], "table", "apples", "apples")
		assertSchemaRecord(t, metadata.SchemaRecords[1], "table", "sqlite_sequence", "sqlite_sequence")
		assertSchemaRecord(t, metadata.SchemaRecords[2], "table", "oranges", "oranges")
	})

	t.Run("companies_db", func(t *testing.T) {
		t.Parallel()

		inspector, err := Open(fixturePath("companies.db"))
		if err != nil {
			t.Fatalf("Open returned error: %v", err)
		}
		defer inspector.Close()

		metadata, err := inspector.InspectDatabaseMetadata()
		if err != nil {
			t.Fatalf("InspectDatabaseMetadata returned error: %v", err)
		}

		if len(metadata.SchemaRecords) != 3 {
			t.Fatalf("len(SchemaRecords) = %d, want 3", len(metadata.SchemaRecords))
		}

		assertSchemaRecord(t, metadata.SchemaRecords[0], "table", "companies", "companies")
		assertSchemaRecord(t, metadata.SchemaRecords[1], "table", "sqlite_sequence", "sqlite_sequence")
		assertSchemaRecord(t, metadata.SchemaRecords[2], "index", "idx_companies_country", "companies")
	})
}

func assertSchemaRecord(t *testing.T, got Row, wantType string, wantName string, wantTableName string) {
	t.Helper()

	recordType, ok := got["type"].(string)
	if !ok {
		t.Fatalf("type = %T, want string", got["type"])
	}
	if recordType != wantType {
		t.Fatalf("type = %q, want %q", recordType, wantType)
	}

	name, ok := got["name"].(string)
	if !ok {
		t.Fatalf("name = %T, want string", got["name"])
	}
	if name != wantName {
		t.Fatalf("name = %q, want %q", name, wantName)
	}

	tableName, ok := got["tbl_name"].(string)
	if !ok {
		t.Fatalf("tbl_name = %T, want string", got["tbl_name"])
	}
	if tableName != wantTableName {
		t.Fatalf("tbl_name = %q, want %q", tableName, wantTableName)
	}

	sqlValue, exists := got["sql"]
	if !exists {
		t.Fatal(`sql field missing`)
	}
	sql, ok := sqlValue.(string)
	if !ok {
		t.Fatalf("sql = %T, want string", sqlValue)
	}
	if sql == "" {
		t.Fatal("sql = empty string, want non-empty SQL text")
	}
}

// schemaRecordPayload 构造一条 sqlite_schema 行记录的完整 payload 字节。
// 五列依次为 type / name / tbl_name / rootpage(int8) / sql，均按 SQLite 序列类型编码。
func schemaRecordPayload(recordType, name, tableName string, rootPage int64, sqlText string) []byte {
	textSerial := func(s string) []byte {
		st := uint64(13 + 2*len(s))
		return encodeVarint(st)
	}
	serials := [][]byte{
		textSerial(recordType),
		textSerial(name),
		textSerial(tableName),
		encodeVarint(1), // int8 rootpage
		textSerial(sqlText),
	}

	headerSize := 1 // headerSize varint 自身占 1 字节（这里 header 总长 < 128）
	for _, s := range serials {
		headerSize += len(s)
	}
	header := encodeVarint(uint64(headerSize))
	for _, s := range serials {
		header = append(header, s...)
	}

	body := make([]byte, 0, len(sqlText)+1)
	body = append(body, []byte(recordType)...)
	body = append(body, []byte(name)...)
	body = append(body, []byte(tableName)...)
	body = append(body, byte(rootPage))
	body = append(body, []byte(sqlText)...)

	return append(header, body...)
}

// tableLeafCell 编码一个 table leaf cell（payloadSize varint + rowid varint + payload）。
func tableLeafCell(rowID uint64, payload []byte) []byte {
	cell := encodeVarint(uint64(len(payload)))
	cell = append(cell, encodeVarint(rowID)...)
	cell = append(cell, payload...)
	return cell
}

// writeLeafTablePage 把若干 cell 写入一个 leaf table 页（页头在 headerOffset）。
// cellContentArea 从 page 末尾向前排布，cell 指针数组紧随页头。
func writeLeafTablePage(page []byte, headerOffset int, cells [][]byte) {
	page[headerOffset] = byte(LeafTableBTreePage)
	binary.BigEndian.PutUint16(page[headerOffset+3:headerOffset+5], uint16(len(cells)))

	// cell 内容从页末向前放置；跳过页 1 的库头区域。
	contentEnd := len(page)
	if headerOffset == 100 {
		// 页 1 仍以 4096 为页大小，内容可放在 100 之后到页末
		contentEnd = len(page)
	}
	pointers := make([]uint16, 0, len(cells))
	for _, cell := range cells {
		contentEnd -= len(cell)
		copy(page[contentEnd:contentEnd+len(cell)], cell)
		pointers = append(pointers, uint16(contentEnd))
	}
	// cell 指针数组紧跟页头
	ptrStart := headerOffset + 8
	for idx, ptr := range pointers {
		binary.BigEndian.PutUint16(page[ptrStart+idx*2:ptrStart+idx*2+2], ptr)
	}
	binary.BigEndian.PutUint16(page[headerOffset+5:headerOffset+7], uint16(contentEnd))
}

// TestInspectDatabaseMetadataMultiLevelSchema 验证 sqlite_schema 的 b-tree 超过一页、
// 页 1 变成 interior table 页时，元数据仍能完整读出所有 schema 行。
func TestInspectDatabaseMetadataMultiLevelSchema(t *testing.T) {
	t.Parallel()

	const pageSize = 4096
	const pageCount = 3

	// 两条 schema 行分别落在页 2、页 3（leaf），页 1 是 interior 指向它们。
	pages := make(map[uint32][]byte)
	page1 := make([]byte, pageSize)
	page2 := make([]byte, pageSize)
	page3 := make([]byte, pageSize)

	payload2 := schemaRecordPayload("table", "apples", "apples", 2, "CREATE TABLE apples (id INTEGER PRIMARY KEY)")
	payload3 := schemaRecordPayload("index", "idx_apples", "apples", 3, "CREATE INDEX idx_apples ON apples(id)")

	writeLeafTablePage(page2, 0, [][]byte{tableLeafCell(1, payload2)})
	writeLeafTablePage(page3, 0, [][]byte{tableLeafCell(1, payload3)})

	// 页 1：interior table，headerOffset=100。interior 页头 12 字节（100..112），
	// cell 指针数组从 112 开始。右指针指向页 3，另有一个 interior cell 指向页 2。
	page1[100] = byte(InteriorTableBTreePage)
	binary.BigEndian.PutUint16(page1[103:105], 1)             // cell count = 1
	binary.BigEndian.PutUint16(page1[105:107], uint16(pageSize)) // cell content area offset（页末）
	binary.BigEndian.PutUint32(page1[108:112], 3)             // right-most pointer -> page 3

	// interior cell：leftChildPage(4, big-endian) + rowid varint，放在页末。
	cell := make([]byte, 0, 5)
	cell = append(cell, 0, 0, 0, 2) // left child -> page 2
	cell = append(cell, encodeVarint(1)...)
	cellOffset := pageSize - len(cell)
	copy(page1[cellOffset:], cell)
	// cell 指针数组第一项（offset 112..114）指向该 cell。
	binary.BigEndian.PutUint16(page1[112:114], uint16(cellOffset))

	pages[1] = page1
	pages[2] = page2
	pages[3] = page3

	inspector := writeSyntheticDB(t, pageSize, pageCount, pages)
	metadata, err := inspector.InspectDatabaseMetadata()
	if err != nil {
		t.Fatalf("InspectDatabaseMetadata returned error: %v", err)
	}
	if len(metadata.SchemaRecords) != 2 {
		t.Fatalf("len(SchemaRecords) = %d, want 2 (records=%v skipped=%v)",
			len(metadata.SchemaRecords), metadata.SchemaRecords, metadata.Skipped)
	}
	if len(metadata.Skipped) != 0 {
		t.Fatalf("unexpected skipped pages: %+v", metadata.Skipped)
	}

	assertSchemaRecord(t, metadata.SchemaRecords[0], "table", "apples", "apples")
	assertSchemaRecord(t, metadata.SchemaRecords[1], "index", "idx_apples", "apples")
}

// TestInspectDatabaseMetadataOverflowRecord 验证某条 schema 行的 payload 溢出到溢出页时，
// 仍能重组完整 payload 并还原长 sql 文本。
func TestInspectDatabaseMetadataOverflowRecord(t *testing.T) {
	t.Parallel()

	const pageSize = 4096
	const pageCount = 2

	// 构造一条 sql 足够长、必然溢出的 schema 行。usable=4096，table leaf 本地 payload 上限约
	// usable-35=4061 字节；这里 sql 远超之。
	longSQL := "CREATE TABLE wide (" + strings.Repeat("c", 6000) + ")"
	payload := schemaRecordPayload("table", "wide", "wide", 2, longSQL)

	// 计算 table leaf 本地 payload 字节数，决定溢出页链长度。
	usable := uint16(pageSize)
	localBytes, err := localPayloadBytes(LeafTableBTreePage, uint64(len(payload)), usable)
	if err != nil {
		t.Fatalf("localPayloadBytes returned error: %v", err)
	}
	remaining := uint64(len(payload)) - localBytes

	// 页 1：leaf table，一个 cell，本地 payload + 溢出指针指向页 2。
	page1 := make([]byte, pageSize)
	cellPrefix := append(encodeVarint(uint64(len(payload))), encodeVarint(1)...) // payloadSize + rowid=1
	local := payload[:localBytes]
	cell := append(cellPrefix, local...)
	cell = append(cell, 0, 0, 0, 2) // overflow first page -> 2
	copy(page1[pageSize-len(cell):], cell)
	page1[100] = byte(LeafTableBTreePage)
	binary.BigEndian.PutUint16(page1[103:105], 1)
	binary.BigEndian.PutUint16(page1[105:107], uint16(pageSize-len(cell)))
	binary.BigEndian.PutUint16(page1[108:110], uint16(pageSize-len(cell)))

	// 页 2：溢出页，前 4 字节 next=0，其余为剩余 payload。
	page2 := make([]byte, pageSize)
	binary.BigEndian.PutUint32(page2[0:4], 0)
	overflowChunk := payload[localBytes:]
	if uint64(len(overflowChunk)) != remaining {
		t.Fatalf("overflow chunk len %d != remaining %d", len(overflowChunk), remaining)
	}
	copy(page2[4:4+len(overflowChunk)], overflowChunk)

	pages := map[uint32][]byte{1: page1, 2: page2}
	inspector := writeSyntheticDB(t, pageSize, pageCount, pages)

	metadata, err := inspector.InspectDatabaseMetadata()
	if err != nil {
		t.Fatalf("InspectDatabaseMetadata returned error: %v", err)
	}
	if len(metadata.SchemaRecords) != 1 {
		t.Fatalf("len(SchemaRecords) = %d, want 1 (skipped=%v)", len(metadata.SchemaRecords), metadata.Skipped)
	}
	if len(metadata.Skipped) != 0 {
		t.Fatalf("unexpected skipped pages: %+v", metadata.Skipped)
	}

	sql, ok := metadata.SchemaRecords[0]["sql"].(string)
	if !ok {
		t.Fatalf("sql = %T, want string", metadata.SchemaRecords[0]["sql"])
	}
	if sql != longSQL {
		t.Fatalf("sql not fully recovered: got len %d (head=%q tail=%q), want len %d",
			len(sql), sql[:min(20, len(sql))], sql[len(sql)-min(20, len(sql)):], len(longSQL))
	}
}

// TestInspectDatabaseMetadataLargeSchemaEndToEnd 用真实 sqlite3 CLI 生成一个 schema 很大的库，
// 端到端验证页 1 为 interior 时元数据完整。CI 无 sqlite3 时跳过。
func TestInspectDatabaseMetadataLargeSchemaEndToEnd(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 CLI not available")
	}

	dbPath := filepath.Join(t.TempDir(), "large.db")
	createSQL := strings.Builder{}
	for i := 0; i < 400; i++ {
		createSQL.WriteString("CREATE TABLE t_")
		createSQL.WriteString(zeropad(i, 4))
		createSQL.WriteString(" (id INTEGER PRIMARY KEY, name TEXT);\n")
	}

	cmd := exec.Command("sqlite3", dbPath)
	cmd.Stdin = strings.NewReader(createSQL.String())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sqlite3 create failed: %v\n%s", err, out)
	}

	inspector, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	defer inspector.Close()

	// 确认页 1 确实是 interior（0x05），否则测试失去意义。
	page1, err := inspector.readPage(1)
	if err != nil {
		t.Fatalf("readPage(1) returned error: %v", err)
	}
	if PageKindType(page1[100]) != InteriorTableBTreePage {
		t.Skipf("page 1 kind = 0x%02x, not interior; fixture too small to exercise the bug", page1[100])
	}

	metadata, err := inspector.InspectDatabaseMetadata()
	if err != nil {
		t.Fatalf("InspectDatabaseMetadata returned error: %v", err)
	}

	var tableCount int
	for _, row := range metadata.SchemaRecords {
		if typ, _ := row["type"].(string); typ == "table" {
			tableCount++
		}
	}
	if tableCount != 400 {
		t.Fatalf("table count = %d, want 400 (skipped=%v)", tableCount, metadata.Skipped)
	}
}

func zeropad(n, width int) string {
	s := []byte{}
	str := []byte{}
	for n > 0 {
		str = append([]byte{byte('0' + n%10)}, str...)
		n /= 10
	}
	for i := len(str); i < width; i++ {
		s = append(s, '0')
	}
	return string(append(s, str...))
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
