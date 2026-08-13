package sqlite

import (
	"fmt"
	"io"
	"os"
)

type Inspector struct {
	path     string
	file     *os.File
	dbHeader *DBHeader
}

func Open(path string) (*Inspector, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}

	buf := make([]byte, 100)
	_, err = f.ReadAt(buf, 0)
	if err != nil {
		return nil, err
	}

	header, err := parseHeader(buf)
	if err != nil {
		_ = f.Close()
		return nil, err
	}

	return &Inspector{
		path:     path,
		file:     f,
		dbHeader: header,
	}, nil
}

func (i *Inspector) Close() error {
	return i.file.Close()
}

func (i *Inspector) readPage(number uint32) ([]byte, error) {
	if i == nil || i.file == nil {
		return nil, fmt.Errorf("inspector is not open")
	}
	if i.dbHeader == nil {
		return nil, fmt.Errorf("database header is not loaded")
	}
	if number == 0 {
		return nil, fmt.Errorf("page number must be >= 1")
	}
	if i.dbHeader.DatabasePageCount != 0 && number > i.dbHeader.DatabasePageCount {
		return nil, fmt.Errorf("page number %d out of range (page count: %d)", number, i.dbHeader.DatabasePageCount)
	}

	pageSize := i.dbHeader.PageSize
	if pageSize == 0 {
		return nil, fmt.Errorf("invalid page size: 0")
	}

	offset := uint64(number-1) * uint64(pageSize)
	buf := make([]byte, pageSize)
	n, err := i.file.ReadAt(buf, int64(offset))
	if err != nil {
		if err == io.EOF {
			return nil, fmt.Errorf("page %d is truncated: read %d of %d bytes", number, n, pageSize)
		}
		return nil, fmt.Errorf("read page %d at offset %d: %w", number, offset, err)
	}

	return buf, nil
}

type MetadataInspection struct {
	Path          string
	DBHeader      DBHeader
	SchemaRecords []Row
	// Skipped 记录遍历 sqlite_schema 树时无法解析的页或 cell，便于观测降级行为，
	// 不影响已成功解析的记录。与 PageWalk.Skipped 语义一致。
	Skipped []SkippedPage
}

func (i *Inspector) InspectDatabaseMetadata() (*MetadataInspection, error) {
	definition, err := ParseSchemaDefinitionSQL(sqliteSchemaTableSQL)
	if err != nil {
		return nil, err
	}

	// sqlite_schema 是以页 1 为根的 table b-tree。schema 较大时页 1 会变成 interior 页，
	// 真正的记录散落在子页里，所以必须遍历整棵树收集所有叶子 cell，而不是只看页 1。
	sources, skipped, err := i.collectTableLeafCells(1)
	if err != nil {
		return nil, err
	}

	schemaRecords := make([]Row, 0, len(sources))
	for idx, source := range sources {
		if source.cell.ParsedPayload == nil {
			skipped = append(skipped, SkippedPage{Page: source.page.PageNumber, Reason: fmt.Sprintf("sqlite_schema cell %d payload is missing", idx)})
			continue
		}

		// 重组完整 payload（含溢出页），再用完整字节解码记录。
		fullPayload, err := i.assembleTableLeafPayload(source.cell, source.page)
		if err != nil {
			skipped = append(skipped, SkippedPage{Page: source.page.PageNumber, Reason: fmt.Sprintf("sqlite_schema cell %d payload assembly: %v", idx, err)})
			continue
		}

		payload, err := parseRecordPayload(fullPayload, source.page.PageNumber, i.dbHeader.PageSize, int(source.cell.Meta.StartOffset))
		if err != nil {
			skipped = append(skipped, SkippedPage{Page: source.page.PageNumber, Reason: fmt.Sprintf("sqlite_schema cell %d record decode: %v", idx, err)})
			continue
		}

		record, err := ParseRecord(payload, definition)
		if err != nil {
			skipped = append(skipped, SkippedPage{Page: source.page.PageNumber, Reason: fmt.Sprintf("sqlite_schema cell %d projection: %v", idx, err)})
			continue
		}
		schemaRecords = append(schemaRecords, record)
	}

	return &MetadataInspection{
		Path:          i.path,
		DBHeader:      *i.dbHeader,
		SchemaRecords: schemaRecords,
		Skipped:       skipped,
	}, nil
}

// tableLeafSource 把一个 table leaf cell 与它所在的页 inspection 配对，
// 以便后续从 page.BTreePage.Raw 重组溢出 payload。
type tableLeafSource struct {
	cell TableLeafCell
	page *PageInspection
}

// collectTableLeafCells 遍历以 root 为根的 table b-tree，收集所有叶子页上的 TableLeafCell。
// 遍历骨架与 walkBTree 一致：visited 防环、坏子页降级为 SkippedPage 而非硬失败。
// root 自身解析失败为硬错误。index 页不应出现在 sqlite_schema 树中，遇到则记为 skipped 并跳过。
func (i *Inspector) collectTableLeafCells(root uint32) ([]tableLeafSource, []SkippedPage, error) {
	rootInspection, err := i.InspectPage(root)
	if err != nil {
		return nil, nil, err
	}

	var sources []tableLeafSource
	var skipped []SkippedPage
	visited := map[uint32]bool{root: true}
	i.gatherTableLeafCells(rootInspection, &sources, &skipped, visited)
	return sources, skipped, nil
}

func (i *Inspector) gatherTableLeafCells(inspection *PageInspection, sources *[]tableLeafSource, skipped *[]SkippedPage, visited map[uint32]bool) {
	header := inspection.BTreePage.PageHeader
	switch header.PageKind.Value {
	case LeafTableBTreePage:
		for idx := range inspection.BTreePage.TableLeafCells {
			*sources = append(*sources, tableLeafSource{
				cell: inspection.BTreePage.TableLeafCells[idx],
				page: inspection,
			})
		}
		return
	case InteriorTableBTreePage:
		// 递归到每个子页。
	default:
		*skipped = append(*skipped, SkippedPage{
			Page:   inspection.PageNumber,
			Reason: fmt.Sprintf("unexpected page kind 0x%02x in table b-tree", header.PageKind.Value),
		})
		return
	}

	parent := inspection.PageNumber
	children := make([]uint32, 0, len(inspection.BTreePage.TableInteriorCells)+1)
	for _, cell := range inspection.BTreePage.TableInteriorCells {
		children = append(children, cell.LeftChildPage.Value)
	}
	if header.RightMostPointer != nil {
		children = append(children, header.RightMostPointer.Value)
	}

	for _, child := range children {
		if child == 0 || visited[child] {
			continue
		}
		visited[child] = true

		childInspection, err := i.InspectPage(child)
		if err != nil {
			*skipped = append(*skipped, SkippedPage{
				Page:   child,
				Parent: parent,
				Reason: err.Error(),
			})
			continue
		}
		i.gatherTableLeafCells(childInspection, sources, skipped, visited)
	}
}

type PageInspection struct {
	PageNumber uint32
	DBHeader   *DBHeader
	BTreePage  BTreePage
}

func (i *Inspector) InspectPage(number uint32) (*PageInspection, error) {
	page, err := i.readPage(number)
	if err != nil {
		return nil, err
	}
	if i == nil || i.dbHeader == nil {
		return nil, fmt.Errorf("database header is not loaded")
	}

	btreePage, err := parseBTreePage(page, number, i.dbHeader.ReservedBytesPerPage)
	if err != nil {
		return nil, err
	}

	inspection := &PageInspection{
		PageNumber: number,
		BTreePage:  *btreePage,
	}
	if number == 1 {
		inspection.DBHeader = i.dbHeader
	}

	return inspection, nil
}
